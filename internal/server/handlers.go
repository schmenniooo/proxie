package server

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/schmenniooo/proxie/internal/cache"
	"github.com/schmenniooo/proxie/internal/config"
	"github.com/schmenniooo/proxie/internal/proxy"
)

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
// timeouts 504. Errors are logged without the URL, headers or body.
func proxyHandler(logger *slog.Logger, trips RoundTripper, maxRequestBytes int64, m *Metrics) gin.HandlerFunc {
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
			c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "could not read request body"})
			return
		}

		res, err := trips.RoundTrip(ctx, tenant, withoutPrefix(c.Request), body.Bytes, body.Oversize)
		status = res.Status
		if res.Status != "" {
			c.Header(cache.Header, res.Status)
		}
		if err != nil {
			failed = true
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
		// WriteResponse closes the body too; closing twice is harmless and
		// keeps the release visible here. The close after a full read is
		// what stores a cacheable response.
		defer func() { _ = res.Response.Body.Close() }()

		if err := proxy.WriteResponse(c.Writer, res.Response); err != nil {
			failed = true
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

// withoutPrefix returns a shallow copy of r whose path no longer starts
// with upstreamPrefix. The caller's encoding (RawPath) is kept. r itself is
// left alone, so the access log still shows the path the caller sent.
func withoutPrefix(r *http.Request) *http.Request {
	u := *r.URL
	u.Path = strings.TrimPrefix(u.Path, upstreamPrefix)
	u.RawPath = strings.TrimPrefix(u.RawPath, upstreamPrefix)
	out := r.WithContext(r.Context())
	out.URL = &u
	return out
}

// notFoundHandler answers paths outside upstreamPrefix. Gin's built-in 404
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
