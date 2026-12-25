// Package server wires up the HTTP server.
package server

import (
	"log/slog"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/schmenniooo/proxie/internal/auth"
	"github.com/schmenniooo/proxie/internal/cache"
	"github.com/schmenniooo/proxie/internal/config"
)

// New returns a Gin engine with middleware and all routes registered. Every
// route requires a valid proxie key. After the key check, IdentityFrom
// holds the mapped tenant_id and agent_id for a later audit event. Requests
// under /v1/upstream are served by layer, which answers from the cache or
// the tenant's upstream. Request bodies above maxRequestBytes are streamed
// through and not cached. metrics records those requests; nil records
// nothing.
func New(logger *slog.Logger, a *auth.Authenticator, layer *cache.Layer, maxRequestBytes int64, metrics *Metrics) *gin.Engine {
	r := gin.New()
	r.Use(accessLog(logger), recovery(logger), defaultCacheStatus(), requireProxieKey(a))
	registerRoutes(r, proxyHandler(logger, layer, maxRequestBytes, metrics))
	return r
}

// AdminOptions configures the admin listener. Every request needs Token.
// Do not publish the listener.
type AdminOptions struct {
	// Config is the resolved configuration. /config and /tenants mask secrets.
	Config *config.Config
	// Token is PROXIE_ADMIN_API_TOKEN. It is not a tenant key.
	Token *auth.AdminToken
	// Pinger checks Redis for /readyz. *cache.Redis implements it.
	Pinger Pinger
	// RedisTimeout bounds the readiness ping (PROXIE_REDIS_TIMEOUT).
	RedisTimeout time.Duration
	// Metrics is the Prometheus registry shared with the proxy.
	Metrics *Metrics
}

// NewAdmin returns the engine for the admin listener. It uses the same
// access log and recovery middleware as the proxy. It checks the admin
// token instead of a proxie key.
func NewAdmin(logger *slog.Logger, opts AdminOptions) *gin.Engine {
	r := gin.New()
	r.Use(accessLog(logger), recovery(logger), requireAdminToken(opts.Token))
	registerAdminRoutes(r, logger, opts)
	return r
}
