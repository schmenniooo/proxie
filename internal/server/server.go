// Package server wires up the HTTP server.
package server

import (
	"log/slog"

	"github.com/gin-gonic/gin"
	"github.com/schmenniooo/proxie/internal/auth"
	"github.com/schmenniooo/proxie/internal/cache"
)

// New returns a Gin engine with middleware and all routes registered. Every
// route requires a valid proxie key. Requests under /v1/upstream are served
// by layer, which answers from the cache or the tenant's upstream. Request
// bodies above maxRequestBytes are streamed through and not cached.
func New(logger *slog.Logger, a *auth.Authenticator, layer *cache.Layer, maxRequestBytes int64) *gin.Engine {
	r := gin.New()
	r.Use(accessLog(logger), recovery(logger), defaultCacheStatus(), requireProxieKey(a))
	registerRoutes(r, proxyHandler(logger, layer, maxRequestBytes))
	return r
}
