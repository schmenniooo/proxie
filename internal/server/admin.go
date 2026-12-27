package server

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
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
		listed := dir.List()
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

const maxAdminBody = 4096

type createTenantRequest struct {
	Name        string `json:"name"`
	UpstreamURL string `json:"upstream_url"`
}

func createTenantHandler(dir *tenants.Directory) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxAdminBody)
		var req createTenantRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid JSON body"})
			return
		}
		created, err := dir.Create(c.Request.Context(), req.Name, req.UpstreamURL)
		if err != nil {
			writeTenantError(c, err)
			return
		}
		c.JSON(http.StatusCreated, created)
	}
}

func deleteTenantHandler(dir *tenants.Directory) gin.HandlerFunc {
	return func(c *gin.Context) {
		if err := dir.Delete(c.Request.Context(), c.Param("id")); err != nil {
			writeTenantError(c, err)
			return
		}
		c.Status(http.StatusNoContent)
	}
}

func rotateTenantHandler(dir *tenants.Directory) gin.HandlerFunc {
	return func(c *gin.Context) {
		rotated, err := dir.Rotate(c.Request.Context(), c.Param("id"))
		if err != nil {
			writeTenantError(c, err)
			return
		}
		c.JSON(http.StatusOK, rotated)
	}
}

func writeTenantError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, tenants.ErrNoStore):
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "tenant store is not configured"})
	case errors.Is(err, tenants.ErrExists), errors.Is(err, tenants.ErrEnvManaged):
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
	case errors.Is(err, tenants.ErrNotFound):
		c.JSON(http.StatusNotFound, gin.H{"error": "tenant not found"})
	default:
		msg := err.Error()
		if strings.Contains(msg, "tenant name") || strings.Contains(msg, "upstream_url") {
			c.JSON(http.StatusBadRequest, gin.H{"error": msg})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": "tenant store error"})
	}
}
