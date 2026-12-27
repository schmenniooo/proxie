package server

import (
	"log/slog"

	"github.com/gin-gonic/gin"
)

// upstreamPrefix is the original proxy path. Everything after it is
// forwarded to the tenant's upstream, so a caller sets its SDK base URL to
// http://<proxie>/v1/upstream. The version comes first, so later routes of
// proxie's own API sit next to it under /v1 (and a /v2 can follow).
const upstreamPrefix = "/v1/upstream"

// proxyPrefixes are the path prefixes the proxy accepts. Provider prefixes
// select a built-in host when the tenant has no upstream of its own. A
// configured tenant upstream still wins, and the prefix is stripped either
// way.
var proxyPrefixes = []string{
	upstreamPrefix,
	"/v1/openai",
	"/v1/anthropic",
	"/v1/gemini",
}

// registerRoutes maps endpoints to handlers.
func registerRoutes(r *gin.Engine, proxy gin.HandlerFunc) {
	for _, prefix := range proxyPrefixes {
		r.Any(prefix+"/*path", proxy)
	}
	r.NoRoute(notFoundHandler)
}

// registerAdminRoutes maps the read-only admin endpoints. They are GET
// only, so a write is a 404.
func registerAdminRoutes(r *gin.Engine, logger *slog.Logger, opts AdminOptions) {
	r.GET("/healthz", healthz)
	r.GET("/readyz", readyz(logger, opts.Pinger, opts.RedisTimeout))
	r.GET("/metrics", gin.WrapH(opts.Metrics.handler()))
	r.GET("/config", configHandler(opts.Config))
	r.GET("/tenants", tenantsHandler(opts.Config))
	r.NoRoute(notFoundHandler)
}
