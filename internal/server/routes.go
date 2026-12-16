package server

import (
	"log/slog"

	"github.com/gin-gonic/gin"
)

// upstreamPrefix is where the proxy lives. Everything after it is forwarded
// to the tenant's upstream, so a caller sets its SDK base URL to
// http://<proxie>/v1/upstream. The version comes first, so later routes of
// proxie's own API sit next to it under /v1 (and a /v2 can follow).
const upstreamPrefix = "/v1/upstream"

// registerRoutes maps endpoints to handlers.
func registerRoutes(r *gin.Engine, proxy gin.HandlerFunc) {
	r.Any(upstreamPrefix+"/*path", proxy)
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
