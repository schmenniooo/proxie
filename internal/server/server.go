// Package server wires up the HTTP server.
package server

import (
	"context"
	"log/slog"
	"net/url"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/schmenniooo/proxie/internal/audit"
	"github.com/schmenniooo/proxie/internal/auth"
	"github.com/schmenniooo/proxie/internal/config"
	"github.com/schmenniooo/proxie/internal/tenants"
)

// CallerResolver finds the tenant and identity that own a proxie key.
// *auth.Authenticator and *tenants.Directory implement it.
type CallerResolver interface {
	Resolve(ctx context.Context, key string) (config.Tenant, auth.Identity, bool, error)
}

// New returns a Gin engine with middleware and all routes registered. Every
// route requires a valid proxie key. After the key check, IdentityFrom
// holds the tenant and agent resolved from that key. Requests under
// /v1/upstream and the provider prefixes are served by trips, which
// answers from the cache or the resolved upstream. Request bodies above
// maxRequestBytes are streamed through and not cached. metrics records
// those requests; nil records nothing. emitter receives one audit event per
// authenticated request; nil means audit is off.
func New(logger *slog.Logger, callers CallerResolver, trips RoundTripper, maxRequestBytes int64, metrics *Metrics, emitter audit.Emitter) *gin.Engine {
	return NewWithBuiltIns(logger, callers, trips, maxRequestBytes, metrics, emitter, nil)
}

// NewWithBuiltIns is New with the built-in provider base URLs replaced. A
// nil map uses the defaults. Tests point the prefixes at local servers.
func NewWithBuiltIns(logger *slog.Logger, callers CallerResolver, trips RoundTripper, maxRequestBytes int64, metrics *Metrics, emitter audit.Emitter, builtIns map[string]*url.URL) *gin.Engine {
	r := gin.New()
	r.Use(accessLog(logger), recovery(logger), defaultCacheStatus(), requireProxieKey(callers))
	if emitter != nil {
		// After the key check, so the tenant and agent are known.
		r.Use(auditMiddleware(logger, emitter))
	}
	registerRoutes(r, proxyHandler(logger, trips, maxRequestBytes, metrics, emitter, builtIns))
	return r
}

// AdminOptions configures the admin listener. Every request needs Token.
// Do not publish the listener.
type AdminOptions struct {
	// Config is the resolved configuration. /config and /tenants mask secrets.
	Config *config.Config
	// Token is PROXIE_ADMIN_API_TOKEN. It is not a tenant key.
	Token *auth.AdminToken
	// Pinger checks Redis for /readyz. Nil means the cache is disabled:
	// /readyz reports redis "disabled" and does not ping.
	Pinger Pinger
	// RedisTimeout bounds the readiness ping (PROXIE_REDIS_TIMEOUT).
	RedisTimeout time.Duration
	// Metrics is the Prometheus registry shared with the proxy.
	Metrics *Metrics
	// Audit is the emitter whose state /readyz reports. Nil means audit is off.
	Audit AuditStatus
	// Directory is the live tenant set. Nil builds one from Config.Tenants
	// with no persistent store, so existing read-only admin tests keep working.
	Directory *tenants.Directory
}

// NewAdmin returns the engine for the admin listener. It uses the same
// access log and recovery middleware as the proxy. It checks the admin
// token instead of a proxie key.
func NewAdmin(logger *slog.Logger, opts AdminOptions) *gin.Engine {
	if opts.Directory == nil && opts.Config != nil {
		dir, err := tenants.NewDirectory(context.Background(), opts.Config.Tenants, nil, opts.Config.UpstreamURL.URL)
		if err != nil {
			panic(err)
		}
		opts.Directory = dir
	}
	r := gin.New()
	r.Use(accessLog(logger), recovery(logger), requireAdminToken(opts.Token))
	registerAdminRoutes(r, logger, opts)
	return r
}
