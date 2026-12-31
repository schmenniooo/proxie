package server

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"runtime/debug"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/schmenniooo/proxie/internal/audit"
	"github.com/schmenniooo/proxie/internal/auth"
	"github.com/schmenniooo/proxie/internal/cache"
	"github.com/schmenniooo/proxie/internal/config"
	"github.com/schmenniooo/proxie/internal/usage"
)

// tenantKey is the Gin context key of the authenticated tenant.
const tenantKey = "proxie.tenant"

// identityKey is the Gin context key of the mapped tenant_id and agent_id.
const identityKey = "proxie.identity"

// usageKey is the Gin context key of the response's token and byte counts.
const usageKey = "proxie.usage"

// auditKey is the Gin context key of the *audit.Fields of the request's event.
const auditKey = "proxie.audit"

// accessLog logs one line per request. It logs the path only: query strings
// can carry provider keys (for example ?key=), and headers and bodies carry
// keys and prompts, so none of them are logged.
func accessLog(logger *slog.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		start := time.Now()
		c.Next()

		status := c.Writer.Status()
		level := slog.LevelInfo
		switch {
		case status >= http.StatusInternalServerError:
			level = slog.LevelError
		case status >= http.StatusBadRequest:
			level = slog.LevelWarn
		}
		attrs := []slog.Attr{
			slog.String("method", c.Request.Method),
			slog.String("path", c.Request.URL.Path),
			slog.Int("status", status),
			slog.Float64("latency_ms", float64(time.Since(start).Microseconds())/1000),
			slog.Int("bytes", max(c.Writer.Size(), 0)),
			slog.String("remote_ip", c.RemoteIP()),
		}
		if t, ok := TenantFrom(c); ok {
			attrs = append(attrs, slog.String("tenant", t.Name))
		}
		logger.LogAttrs(c.Request.Context(), level, "request", attrs...)
	}
}

// recovery turns a panic into a 500 and logs it with its stack. Unlike
// gin.Recovery it never dumps request headers.
func recovery(logger *slog.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		defer func() {
			rec := recover()
			if rec == nil {
				return
			}
			// net/http uses this panic to abort a response on purpose.
			if err, ok := rec.(error); ok && errors.Is(err, http.ErrAbortHandler) {
				panic(rec)
			}
			logger.ErrorContext(c.Request.Context(), "panic recovered",
				slog.String("error", fmt.Sprint(rec)),
				slog.String("method", c.Request.Method),
				slog.String("path", c.Request.URL.Path),
				slog.String("stack", string(debug.Stack())),
			)
			if c.Writer.Written() {
				c.Abort()
				return
			}
			c.AbortWithStatus(http.StatusInternalServerError)
		}()
		c.Next()
	}
}

// defaultCacheStatus marks every response BYPASS until the proxy handler
// replaces it with HIT, MISS or BYPASS. It runs before the key check, so a
// 401 or an unknown path still carries the header.
func defaultCacheStatus() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Writer.Header().Set(cache.Header, cache.Bypass)
		c.Next()
	}
}

// requireProxieKey resolves the tenant from the X-Proxie-Key header and
// answers 401 if the key is missing, unknown or sent more than once. A
// store failure answers 503 and does not fall back to a cached caller.
// The header is removed in every case, so it is never forwarded upstream.
// Provider keys (Authorization, x-api-key) are left untouched.
func requireProxieKey(callers CallerResolver) gin.HandlerFunc {
	return func(c *gin.Context) {
		keys := c.Request.Header.Values(auth.Header)
		c.Request.Header.Del(auth.Header)
		// The admin token is not a tenant credential and must not be
		// forwarded to an upstream.
		c.Request.Header.Del(auth.AdminHeader)

		if len(keys) != 1 {
			unauthorized(c)
			return
		}
		t, id, ok, err := callers.Resolve(c.Request.Context(), keys[0])
		if err != nil {
			c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{"error": "tenant store unavailable"})
			return
		}
		if !ok {
			unauthorized(c)
			return
		}
		c.Set(tenantKey, t)
		c.Set(identityKey, id)
		c.Next()
	}
}

// auditMiddleware emits one event per authenticated request. A request without
// an identity has no tenant to attribute it to, so it produces none; the
// access log still has it. The event is emitted in a defer, because the
// handler cuts a broken response with a panic.
func auditMiddleware(logger *slog.Logger, emitter audit.Emitter) gin.HandlerFunc {
	return func(c *gin.Context) {
		id, ok := IdentityFrom(c)
		if !ok {
			c.Next()
			return
		}
		f := &audit.Fields{
			TenantID: id.TenantID,
			AgentID:  id.AgentID,
			Time:     time.Now(),
			Method:   c.Request.Method,
			Path:     c.Request.URL.Path,
		}
		c.Set(auditKey, f)
		returned := false
		defer func() {
			f.Status = c.Writer.Status()
			if !returned && !c.Writer.Written() && f.ErrorClass == "" {
				// An unexpected panic: recovery answers it after this.
				f.Status = http.StatusInternalServerError
			}
			f.Bytes = int64(max(c.Writer.Size(), 0))
			f.Cache = c.Writer.Header().Get(cache.Header)
			f.Duration = time.Since(f.Time)
			if u, ok := UsageFrom(c); ok {
				f.Tokens = tokenUsage(u)
			}
			emitEvent(logger, emitter, *f)
		}()
		c.Next()
		returned = true
	}
}

// emitEvent builds and emits an event. Audit fails open: a panic in it is
// logged and does not reach the request.
func emitEvent(logger *slog.Logger, emitter audit.Emitter, f audit.Fields) {
	defer func() {
		if rec := recover(); rec != nil {
			logger.Error("audit event lost", slog.String("error", fmt.Sprint(rec)))
		}
	}()
	emitter.Emit(audit.NewEvent(f))
}

// tokenUsage converts the counts of a response to their event form.
func tokenUsage(u usage.Usage) audit.TokenUsage {
	return audit.TokenUsage{
		Input:      int(u.InputTokens),
		Output:     int(u.OutputTokens),
		Total:      int(u.TotalTokens),
		Incomplete: u.Incomplete,
		Reported:   u.Reported,
		Repeated:   u.Repeated,
	}
}

// auditFields returns the event fields of the request. ok is false when audit
// is off.
func auditFields(c *gin.Context) (f *audit.Fields, ok bool) {
	v, _ := c.Get(auditKey)
	f, ok = v.(*audit.Fields)
	return f, ok
}

// setErrorClass records why the request failed. The first reason is kept.
func setErrorClass(c *gin.Context, class string) {
	if f, ok := auditFields(c); ok && f.ErrorClass == "" {
		f.ErrorClass = class
	}
}

func unauthorized(c *gin.Context) {
	c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "missing or invalid proxie key"})
}

// requireAdminToken answers 401 unless X-Proxie-Admin-Token is the single
// admin token. A tenant key does not match. The header is removed either
// way, and the token is never logged.
func requireAdminToken(token *auth.AdminToken) gin.HandlerFunc {
	return func(c *gin.Context) {
		got := c.Request.Header.Values(auth.AdminHeader)
		c.Request.Header.Del(auth.AdminHeader)
		if len(got) != 1 || !token.Allows(got[0]) {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "missing or invalid admin token"})
			return
		}
		c.Next()
	}
}

// TenantFrom returns the tenant that requireProxieKey resolved for the
// request.
func TenantFrom(c *gin.Context) (config.Tenant, bool) {
	v, ok := c.Get(tenantKey)
	if !ok {
		return config.Tenant{}, false
	}
	t, ok := v.(config.Tenant)
	return t, ok
}

// IdentityFrom returns the tenant_id and agent_id that requireProxieKey
// mapped for the request. Audit middleware reads this after the key check.
// A missing or foreign key never sets it, so an unauthenticated request
// cannot be attributed to another agent. Request headers other than
// X-Proxie-Key are ignored: the caller cannot choose the identity.
func IdentityFrom(c *gin.Context) (auth.Identity, bool) {
	v, ok := c.Get(identityKey)
	if !ok {
		return auth.Identity{}, false
	}
	id, ok := v.(auth.Identity)
	return id, ok
}

// UsageFrom returns the token and byte counts of the proxied response. The
// proxy handler sets them when it ends, also when it cuts the connection with
// a panic. A request that was answered without asking the cache or an
// upstream has none.
func UsageFrom(c *gin.Context) (usage.Usage, bool) {
	v, ok := c.Get(usageKey)
	if !ok {
		return usage.Usage{}, false
	}
	u, ok := v.(usage.Usage)
	return u, ok
}
