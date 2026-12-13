package server

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/schmenniooo/proxie/internal/cache"
	"github.com/schmenniooo/proxie/internal/config"
	"github.com/schmenniooo/proxie/internal/proxy"
)

// Handlers are the starting point of business logic.

// proxyHandler serves the request from the cache or the tenant's upstream
// and copies the response back. Upstream failures become 502, upstream
// timeouts 504. Errors are logged without the URL, headers or body.
func proxyHandler(logger *slog.Logger, layer *cache.Layer, maxRequestBytes int64, m *Metrics) gin.HandlerFunc {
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

		res, err := layer.RoundTrip(ctx, tenant, withoutPrefix(c.Request), body.Bytes, body.Oversize)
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

// Pinger checks that Redis is reachable. *cache.Redis implements it.
type Pinger interface {
	Ping(context.Context) error
}

func healthz(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{"status": "ok"})
}

// readyz pings Redis within timeout. proxie fails open, so an unreachable
// Redis stays 200 with redis "down": a cache outage must not take every
// replica out of the load balancer. The ping error can repeat a Redis URL,
// so it is neither returned nor logged.
func readyz(logger *slog.Logger, p Pinger, timeout time.Duration) gin.HandlerFunc {
	return func(c *gin.Context) {
		ctx, cancel := context.WithTimeout(c.Request.Context(), timeout)
		defer cancel()

		status, redis := "ok", "up"
		if err := p.Ping(ctx); err != nil {
			status, redis = "degraded", "down"
			// err can repeat the Redis URL, which may hold a password.
			logger.WarnContext(c.Request.Context(), "redis unreachable", slog.String("check", "readyz"))
		}
		c.JSON(http.StatusOK, gin.H{"status": status, "redis": redis})
	}
}

func configHandler(cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Content-Type", "application/json; charset=utf-8")
		if err := cfg.WriteMaskedJSON(c.Writer); err != nil && !c.Writer.Written() {
			c.AbortWithStatus(http.StatusInternalServerError)
		}
	}
}

// tenantView is one tenant on GET /tenants. Keys is a count. The key
// material and its hash are not fields.
type tenantView struct {
	Name        string `json:"name"`
	Keys        int    `json:"keys"`
	UpstreamURL string `json:"upstream_url"`
}

func tenantsHandler(cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		names := slices.Sorted(maps.Keys(cfg.Tenants))
		out := make([]tenantView, 0, len(names))
		for _, name := range names {
			t := cfg.Tenants[name]
			out = append(out, tenantView{
				Name:        name,
				Keys:        len(t.Keys),
				UpstreamURL: config.RedactURL(t.UpstreamURL),
			})
		}
		c.JSON(http.StatusOK, out)
	}
}

func logUpstreamError(c *gin.Context, logger *slog.Logger, tenant string, err error) {
	logger.WarnContext(c.Request.Context(), "upstream request failed",
		slog.String("tenant", tenant),
		slog.String("path", c.Request.URL.Path),
		slog.Any("error", err),
	)
}
