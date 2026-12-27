package server

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/schmenniooo/proxie/internal/config"
	"github.com/schmenniooo/proxie/internal/tenants"
)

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
// so it is neither returned nor logged. A nil Pinger means the cache is
// disabled: the response is redis "disabled" and nothing is pinged.
func readyz(logger *slog.Logger, p Pinger, timeout time.Duration) gin.HandlerFunc {
	return func(c *gin.Context) {
		if p == nil {
			c.JSON(http.StatusOK, gin.H{"status": "ok", "redis": "disabled"})
			return
		}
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
