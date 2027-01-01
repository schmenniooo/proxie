package server

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/schmenniooo/proxie/internal/audit"
	"github.com/schmenniooo/proxie/internal/cache"
	"github.com/schmenniooo/proxie/internal/config"
	"github.com/schmenniooo/proxie/internal/proxy"
	"github.com/schmenniooo/proxie/internal/usage"
)

// defaultBuiltInUpstreams are the hosts used for a provider prefix when the
// tenant has no upstream URL of its own.
var defaultBuiltInUpstreams = map[string]*url.URL{
	"/v1/openai":    parseBuiltIn("https://api.openai.com"),
	"/v1/anthropic": parseBuiltIn("https://api.anthropic.com"),
	"/v1/gemini":    parseBuiltIn("https://generativelanguage.googleapis.com"),
}

func parseBuiltIn(raw string) *url.URL {
	u, err := url.Parse(raw)
	if err != nil {
		panic("server: invalid built-in upstream " + raw)
	}
	return u
}

// Handlers are the starting point of business logic.

// RoundTripper answers a proxied request. *cache.Layer implements it, and
// so does PassThrough when the cache is disabled.
type RoundTripper interface {
	RoundTrip(ctx context.Context, tenant config.Tenant, r *http.Request, body []byte, oversize bool) (cache.Outcome, error)
}

var (
	_ RoundTripper = (*cache.Layer)(nil)
	_ RoundTripper = (*PassThrough)(nil)
)

// PassThrough forwards every request to the tenant's upstream and reports
// Bypass. It never reads or writes a cache.
type PassThrough struct {
	fwd cache.Forwarder
}

// NewPassThrough returns a PassThrough that forwards with fwd.
func NewPassThrough(fwd cache.Forwarder) *PassThrough {
	return &PassThrough{fwd: fwd}
}

// RoundTrip forwards r to the tenant's upstream. body and oversize are
// unused: the request body is already on r, and nothing is stored.
func (p *PassThrough) RoundTrip(ctx context.Context, tenant config.Tenant, r *http.Request, _ []byte, _ bool) (cache.Outcome, error) {
	// The header is proxie's, not the upstream's.
	r.Header.Del(cache.Header)
	resp, err := p.fwd.Forward(ctx, tenant, r) //nolint:bodyclose // caller closes
	if err != nil {
		return cache.Outcome{Status: cache.Bypass}, err
	}
	if resp.Header == nil {
		resp.Header = http.Header{}
	}
	proxy.RemoveHopHeaders(resp.Header)
	resp.Header.Del(cache.Header)
	resp.Header.Set(cache.Header, cache.Bypass)
	return cache.Outcome{Response: resp, Status: cache.Bypass}, nil
}

// proxyHandler serves the request from the cache or the tenant's upstream
// and copies the response back. Upstream failures become 502, upstream
// timeouts 504. Errors are logged without the URL, headers or body. With audit
// on, it adds what it learns about the request to the fields of its event.
func proxyHandler(logger *slog.Logger, trips RoundTripper, maxRequestBytes int64, m *Metrics, emitter audit.Emitter, builtIns map[string]*url.URL) gin.HandlerFunc {
	if builtIns == nil {
		builtIns = defaultBuiltInUpstreams
	}
	return func(c *gin.Context) {
		start := time.Now()
		var (
			tenantName string
			status     string
			failed     bool
		)
		defer func() { m.Observe(tenantName, status, failed, time.Since(start)) }()

		ctx := c.Request.Context()
		tenant, ok := TenantFrom(c)
		if !ok {
			// Unreachable from outside: requireProxieKey answers 401 for a
			// missing or unknown key before this handler runs, so a missing
			// tenant here is a wiring bug, not a bad request.
			failed = true
			c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"error": "no tenant"})
			return
		}
		tenantName = tenant.Name
		body, err := proxy.ReadBody(c.Request, maxRequestBytes)
		if err != nil {
			failed = true
			if ctx.Err() != nil {
				// net/http cancels ctx when reading from the caller fails.
				setErrorClass(c, audit.ErrorCanceled)
				c.AbortWithStatus(http.StatusRequestTimeout)
				return
			}
			setErrorClass(c, audit.ErrorInvalidRequest)
			c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "could not read request body"})
			return
		}

		prefix := matchedPrefix(c.Request.URL.Path)
		routed := tenant
		routed.UpstreamURL = resolveUpstream(tenant, prefix, builtIns)
		tripCtx := ctx
		if f, ok := auditFields(c); ok {
			f.DestHost = audit.DestHost(routed.UpstreamURL)
			f.Provider = audit.Provider(f.Path, f.DestHost)
			f.Model = audit.ModelFromBody(body.Bytes, body.Oversize)
			f.Oversize = body.Oversize
			// A copy: the call may end after this request did.
			tripCtx = cache.OnAbandoned(ctx, abandonedCall(logger, emitter, *f)) //nolint:bodyclose // the replayed body is in memory
		}
		res, err := trips.RoundTrip(tripCtx, routed, withoutPrefix(c.Request, prefix), body.Bytes, body.Oversize)
		status = res.Status
		if res.Status != "" {
			c.Header(cache.Header, res.Status)
		}
		if err != nil {
			failed = true
			c.Set(usageKey, usage.NoBody())
			setErrorClass(c, errorClass(ctx, err))
			switch {
			case errors.Is(err, proxy.ErrInvalidPath):
				c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "invalid request path"})
			case ctx.Err() != nil:
				// The caller is gone; nothing reaches them. The status
				// only keeps the access log truthful (Gin would log 404).
				c.AbortWithStatus(http.StatusRequestTimeout)
			case errors.Is(err, context.DeadlineExceeded):
				logUpstreamError(c, logger, tenant.Name, err)
				c.AbortWithStatusJSON(http.StatusGatewayTimeout, gin.H{"error": "upstream timeout"})
			default:
				logUpstreamError(c, logger, tenant.Name, err)
				c.AbortWithStatusJSON(http.StatusBadGateway, gin.H{"error": "upstream unavailable"})
			}
			return
		}
		// The wrapper sits outside the cache, so hits, misses and bypasses
		// are counted the same way. Only a POST generates tokens: other
		// methods read a stored result, such as a finished batch.
		repeated := res.Status == cache.Hit || res.Shared || c.Request.Method != http.MethodPost
		counted := usage.Wrap(ctx, res.Response.Body, res.Response.Header.Get("Content-Type"))
		res.Response.Body = counted
		defer func() {
			u := counted.Usage()
			if u.Incomplete && ctx.Err() != nil {
				// Cancelling the upstream request can look like a clean end.
				setErrorClass(c, audit.ErrorCanceled)
			}
			if u.Incomplete && res.Body != nil {
				// The caller left, but the call is finished and has its counts.
				u = countAll(bytes.NewReader(res.Body), res.Response.Header)
			}
			u.Repeated = repeated
			c.Set(usageKey, u)
		}()
		// WriteResponse closes the body too; closing twice is harmless and
		// keeps the release visible here. The close after a full read is
		// what stores a cacheable response.
		defer func() { _ = res.Response.Body.Close() }()

		if err := proxy.WriteResponse(c.Writer, res.Response); err != nil {
			failed = true
			setErrorClass(c, errorClass(ctx, err))
			logUpstreamError(c, logger, tenant.Name, err)
			// The status is already sent: cut the connection so the caller
			// sees a broken response instead of a truncated one that looks
			// complete.
			panic(http.ErrAbortHandler)
		}
		// Gin writes the status lazily, on the first body byte. Commit it
		// now, or Gin replaces an empty upstream 404 with its own NoRoute
		// body.
		c.Writer.WriteHeaderNow()
	}
}

// errorClass returns the audit class of an error from the upstream or from
// copying its response. A caller that is gone wins over what its leaving
// broke, except for a path that was never sent.
func errorClass(ctx context.Context, err error) string {
	if ctx.Err() != nil && !errors.Is(err, proxy.ErrInvalidPath) {
		return audit.ErrorCanceled
	}
	return audit.ErrorClass(err)
}

// abandonedCall returns the function that records a provider call whose
// callers all left. f describes the request that started the call; the event
// is attributed to it.
func abandonedCall(logger *slog.Logger, emitter audit.Emitter, f audit.Fields) func(*http.Response) {
	return func(resp *http.Response) {
		u := countAll(resp.Body, resp.Header)
		f.Type = audit.TypeUpstreamCall
		f.Status = resp.StatusCode
		f.Bytes = u.Bytes
		f.Cache = resp.Header.Get(cache.Header)
		f.Duration = time.Since(f.Time)
		f.Tokens = tokenUsage(u)
		emitEvent(logger, emitter, f)
	}
}

// countAll returns the usage of a whole response body that is held in memory.
func countAll(r io.Reader, header http.Header) usage.Usage {
	body := usage.Wrap(context.Background(), io.NopCloser(r), header.Get("Content-Type"))
	_, _ = io.Copy(io.Discard, body)
	return body.Usage()
}

// matchedPrefix returns the proxy prefix of path, or "" when path is not
// under a proxy route.
func matchedPrefix(path string) string {
	for _, prefix := range proxyPrefixes {
		if path == prefix || strings.HasPrefix(path, prefix+"/") {
			return prefix
		}
	}
	return ""
}

// resolveUpstream returns the tenant's configured upstream when it has one.
// That override wins over the built-in host of a provider prefix. Without a
// tenant upstream, a provider prefix uses builtIns; /v1/upstream then has
// nowhere to go.
func resolveUpstream(tenant config.Tenant, prefix string, builtIns map[string]*url.URL) *url.URL {
	if tenant.UpstreamURL != nil {
		return tenant.UpstreamURL
	}
	return builtIns[prefix]
}

// withoutPrefix returns a shallow copy of r whose path no longer starts
// with prefix. The caller's encoding (RawPath) is kept. r itself is
// left alone, so the access log still shows the path the caller sent.
func withoutPrefix(r *http.Request, prefix string) *http.Request {
	u := *r.URL
	u.Path = strings.TrimPrefix(u.Path, prefix)
	u.RawPath = strings.TrimPrefix(u.RawPath, prefix)
	out := r.WithContext(r.Context())
	out.URL = &u
	return out
}

// notFoundHandler answers paths outside the proxy prefixes. Gin's built-in 404
// is written after the middleware chain, so the access log would miss its
// bytes.
func notFoundHandler(c *gin.Context) {
	c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
}

func logUpstreamError(c *gin.Context, logger *slog.Logger, tenant string, err error) {
	logger.WarnContext(c.Request.Context(), "upstream request failed",
		slog.String("tenant", tenant),
		slog.String("path", c.Request.URL.Path),
		slog.Any("error", err),
	)
}
