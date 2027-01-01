package server

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/schmenniooo/proxie/internal/audit"
	"github.com/schmenniooo/proxie/internal/config"
	"github.com/schmenniooo/proxie/internal/tenants"
)

// Pinger checks that Redis is reachable. *cache.Redis implements it.
type Pinger interface {
	Ping(context.Context) error
}

// auditPingWait is how long /readyz waits for a busy emitter before it reports
// the last known audit state. The check itself then takes up to 500ms. With the
// default Redis timeout the answer stays below a second, after which many
// probes give up and would take proxie out of the load balancer.
const auditPingWait = 250 * time.Millisecond

// AuditStatus reports the state of the audit path. Detail returns what is known
// already, Ping asks the backend and waits for its turn until the context is
// done. *audit.BatchEmitter implements it.
type AuditStatus interface {
	Detail() audit.Detail
	Ping(context.Context) error
}

func healthz(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{"status": "ok"})
}

// readyz reports the state of Redis and of the audit path. proxie fails open
// for both, so it always answers 200: an outage of either must not take every
// replica out of the load balancer. Redis is pinged within timeout. The ping
// error can repeat a Redis URL, so it is neither returned nor logged. A nil
// Pinger means the cache is disabled and nothing is pinged. A nil AuditStatus
// means audit is off. With audit on the backend is asked. Audit is degraded when
// that fails, and also while events or gaps cannot be delivered although the
// backend answers.
func readyz(logger *slog.Logger, p Pinger, timeout time.Duration, a AuditStatus) gin.HandlerFunc {
	return func(c *gin.Context) {
		status, redis, auditState := "ok", "disabled", audit.StatusDisabled
		if p != nil {
			ctx, cancel := context.WithTimeout(c.Request.Context(), timeout)
			defer cancel()
			redis = "up"
			if err := p.Ping(ctx); err != nil {
				status, redis = "degraded", "down"
				// err can repeat the Redis URL, which may hold a password.
				logger.WarnContext(c.Request.Context(), "redis unreachable", slog.String("check", "readyz"))
			}
		}
		if a != nil {
			// A caller that hangs up must not look like a failing backend.
			ctx, cancel := context.WithTimeout(context.WithoutCancel(c.Request.Context()), auditPingWait)
			defer cancel()
			err := a.Ping(ctx)
			auditState = a.Detail().State
			if err != nil {
				auditState = audit.StatusDegraded
				// err can repeat the backend URL, which may hold a password.
				logger.WarnContext(c.Request.Context(), "audit backend check failed", slog.String("check", "readyz"))
			}
			if auditState == audit.StatusDegraded {
				status = "degraded"
			}
		}
		c.JSON(http.StatusOK, gin.H{"status": status, "redis": redis, "audit": auditState})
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

func tenantsHandler(dir *tenants.Directory) gin.HandlerFunc {
	return func(c *gin.Context) {
		listed, err := dir.List(c.Request.Context())
		if err != nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "tenant store unavailable"})
			return
		}
		out := make([]tenantView, 0, len(listed))
		for _, t := range listed {
			out = append(out, tenantView{
				Name:        t.Name,
				Keys:        t.Keys,
				UpstreamURL: t.UpstreamURL,
			})
		}
		c.JSON(http.StatusOK, out)
	}
}
