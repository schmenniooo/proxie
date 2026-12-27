package server_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/schmenniooo/proxie/internal/auth"
	"github.com/schmenniooo/proxie/internal/cache"
	"github.com/schmenniooo/proxie/internal/config"
	"github.com/schmenniooo/proxie/internal/proxy"
	"github.com/schmenniooo/proxie/internal/server"
	"github.com/schmenniooo/proxie/internal/tenants"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const adminToken = "admin-secret"

type pingFunc func(context.Context) error

func (f pingFunc) Ping(ctx context.Context) error { return f(ctx) }

func adminConfig(t *testing.T) *config.Config {
	t.Helper()
	upstream := mustParseURL(t, "https://user:upstreamsecret@api.example.com/v1?key=querysecret")
	zeta := mustParseURL(t, "http://10.0.0.5:8000")
	redisURL := mustParseURL(t, "redis://user:urlsecret@cache:6379/0")
	return &config.Config{
		RedisURL:               config.URL{URL: redisURL},
		RedisPassword:          "envsecret",
		CacheTTL:               time.Hour,
		IgnoreFields:           []string{},
		KeyHeaders:             config.DefaultKeyHeaders,
		MaxRequestBytes:        10,
		MaxEntryBytes:          10,
		Addr:                   ":8080",
		AdminAddr:              ":9090",
		AdminAPIToken:          adminToken,
		UpstreamTimeout:        time.Second,
		StreamFirstByteTimeout: time.Second,
		StreamIdleTimeout:      time.Second,
		RedisTimeout:           200 * time.Millisecond,
		ShutdownTimeout:        time.Second,
		Log:                    config.Log{Level: slog.LevelInfo, Format: "json"},
		Tenants: map[string]config.Tenant{
			"zeta": {Name: "zeta", Keys: []string{"zetasecret"}, UpstreamURL: zeta},
			"acme": {Name: "acme", Keys: []string{"keysecret1", "keysecret2"}, UpstreamURL: upstream},
		},
	}
}

func mustParseURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	require.NoError(t, err)
	return u
}

func newAdmin(t *testing.T, logger *slog.Logger, metrics *server.Metrics, ping server.Pinger, timeout time.Duration) *gin.Engine {
	t.Helper()
	if logger == nil {
		logger = discard()
	}
	if metrics == nil {
		metrics = server.NewMetrics()
	}
	if ping == nil {
		ping = pingFunc(func(context.Context) error { return nil })
	}
	if timeout == 0 {
		timeout = time.Second
	}
	cfg := adminConfig(t)
	token, err := auth.NewAdminToken(cfg.AdminAPIToken)
	require.NoError(t, err)
	return server.NewAdmin(logger, server.AdminOptions{
		Config:       cfg,
		Token:        token,
		Pinger:       ping,
		RedisTimeout: timeout,
		Metrics:      metrics,
	})
}

func adminGet(t *testing.T, engine *gin.Engine, target string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, target, nil)
	req.Header.Set(auth.AdminHeader, adminToken)
	engine.ServeHTTP(w, req)
	return w
}

func TestHealthzIsOpenAndDoesNotCheckRedis(t *testing.T) {
	engine := newAdmin(t, nil, nil, pingFunc(func(context.Context) error {
		t.Fatal("healthz checked redis")
		return nil
	}), 0)
	w := adminGet(t, engine, "/healthz")

	assert.Equal(t, http.StatusOK, w.Code)
	assert.JSONEq(t, `{"status":"ok"}`, w.Body.String())
	assert.Empty(t, w.Header().Get(cache.Header))
}

func TestReadyzReportsRedisUp(t *testing.T) {
	logger, buf := bufferLogger()
	w := adminGet(t, newAdmin(t, logger, nil, nil, 0), "/readyz")

	assert.Equal(t, http.StatusOK, w.Code)
	assert.JSONEq(t, `{"status":"ok","redis":"up"}`, w.Body.String())
	assert.NotContains(t, buf.String(), "redis unreachable")
}

func TestReadyzReportsRedisDisabledWhenPingerIsNil(t *testing.T) {
	logger, buf := bufferLogger()
	cfg := adminConfig(t)
	token, err := auth.NewAdminToken(cfg.AdminAPIToken)
	require.NoError(t, err)
	engine := server.NewAdmin(logger, server.AdminOptions{
		Config:       cfg,
		Token:        token,
		Pinger:       nil,
		RedisTimeout: time.Second,
		Metrics:      server.NewMetrics(),
	})
	w := adminGet(t, engine, "/readyz")

	assert.Equal(t, http.StatusOK, w.Code)
	assert.JSONEq(t, `{"status":"ok","redis":"disabled"}`, w.Body.String())
	assert.NotContains(t, buf.String(), "redis unreachable")
}

func TestReadyzDegradedWhenRedisIsDown(t *testing.T) {
	logger, buf := bufferLogger()
	w := adminGet(t, newAdmin(t, logger, nil, pingFunc(func(context.Context) error {
		return errors.New("dial redis://:supersecret@cache:6379: connection refused")
	}), 0), "/readyz?key=querysecret")

	assert.Equal(t, http.StatusOK, w.Code)
	assert.JSONEq(t, `{"status":"degraded","redis":"down"}`, w.Body.String())
	assert.Contains(t, buf.String(), "redis unreachable")
	assert.NotContains(t, w.Body.String()+buf.String(), "supersecret")
	assert.NotContains(t, w.Body.String()+buf.String(), "querysecret")
}

func TestReadyzBoundsThePing(t *testing.T) {
	const timeout = 80 * time.Millisecond
	var remaining time.Duration
	ping := pingFunc(func(ctx context.Context) error {
		deadline, ok := ctx.Deadline()
		if !ok {
			return errors.New("no deadline")
		}
		remaining = time.Until(deadline)
		<-ctx.Done()
		return ctx.Err()
	})
	start := time.Now()
	w := adminGet(t, newAdmin(t, nil, nil, ping, timeout), "/readyz")

	assert.Equal(t, http.StatusOK, w.Code)
	assert.JSONEq(t, `{"status":"degraded","redis":"down"}`, w.Body.String())
	assert.Less(t, time.Since(start), time.Second)
	assert.Greater(t, remaining, time.Duration(0))
	assert.LessOrEqual(t, remaining, timeout)
}

func TestAdminEndpointsRequireTheAdminToken(t *testing.T) {
	engine := newAdmin(t, nil, nil, nil, 0)
	for _, path := range []string{"/healthz", "/readyz", "/metrics", "/config", "/tenants", "/nope"} {
		t.Run("missing "+path, func(t *testing.T) {
			w := httptest.NewRecorder()
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
			engine.ServeHTTP(w, req)
			assert.Equal(t, http.StatusUnauthorized, w.Code)
			assert.JSONEq(t, `{"error":"missing or invalid admin token"}`, w.Body.String())
		})
		t.Run("tenant key "+path, func(t *testing.T) {
			w := httptest.NewRecorder()
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
			req.Header.Set(auth.Header, "keysecret1")
			engine.ServeHTTP(w, req)
			assert.Equal(t, http.StatusUnauthorized, w.Code)
			assert.NotContains(t, w.Body.String(), "keysecret1")
		})
		t.Run("get "+path, func(t *testing.T) {
			w := adminGet(t, engine, path)
			if path == "/nope" {
				assert.Equal(t, http.StatusNotFound, w.Code)
				return
			}
			assert.Equal(t, http.StatusOK, w.Code)
			assert.NotContains(t, w.Body.String(), adminToken)
		})
		t.Run("post "+path, func(t *testing.T) {
			w := httptest.NewRecorder()
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, strings.NewReader(`{"x":1}`))
			req.Header.Set(auth.AdminHeader, adminToken)
			engine.ServeHTTP(w, req)
			assert.Equal(t, http.StatusNotFound, w.Code)
			assert.NotContains(t, w.Body.String(), `"status":"ok"`)
		})
	}
}

func TestAdminTokenRejectsWrongAndRepeatedValues(t *testing.T) {
	logger, buf := bufferLogger()
	engine := newAdmin(t, logger, nil, nil, 0)
	for _, values := range [][]string{{"wrong-token"}, {adminToken, adminToken}} {
		w := httptest.NewRecorder()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/healthz", nil)
		for _, v := range values {
			req.Header.Add(auth.AdminHeader, v)
		}
		engine.ServeHTTP(w, req)
		assert.Equal(t, http.StatusUnauthorized, w.Code)
	}
	assert.NotContains(t, buf.String(), adminToken)
	assert.NotContains(t, buf.String(), "wrong-token")
}

func TestAdminTokenDoesNotOpenTheProxy(t *testing.T) {
	w := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/healthz", nil)
	req.Header.Set(auth.AdminHeader, adminToken)

	newServer(t, discard()).ServeHTTP(w, req)

	assert.Equal(t, http.StatusUnauthorized, w.Code)
	assert.NotContains(t, w.Body.String(), adminToken)
}

func TestAdminUnknownPathIs404(t *testing.T) {
	w := adminGet(t, newAdmin(t, nil, nil, nil, 0), "/nope")

	assert.Equal(t, http.StatusNotFound, w.Code)
	assert.JSONEq(t, `{"error":"not found"}`, w.Body.String())
}

func TestAdminAccessLogOmitsQuery(t *testing.T) {
	logger, buf := bufferLogger()
	w := adminGet(t, newAdmin(t, logger, nil, nil, 0), "/healthz?key=querysecret")

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, buf.String(), `"path":"/healthz"`)
	assert.Contains(t, buf.String(), `"status":200`)
	assert.NotContains(t, buf.String(), "querysecret")
	assert.NotContains(t, buf.String(), adminToken)
}

func TestAdminRecoveryDoesNotLogHeaders(t *testing.T) {
	logger, buf := bufferLogger()
	engine := newAdmin(t, logger, nil, nil, 0)
	engine.GET("/panic", func(*gin.Context) { panic("boom") })
	w := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/panic", nil)
	req.Header.Set(auth.AdminHeader, adminToken)
	req.Header.Set("X-Api-Key", "apisecret")

	engine.ServeHTTP(w, req)

	assert.Equal(t, http.StatusInternalServerError, w.Code)
	assert.Contains(t, buf.String(), `"msg":"panic recovered"`)
	assert.NotContains(t, buf.String(), "apisecret")
	assert.NotContains(t, buf.String(), adminToken)
}

func TestConfigEndpointMatchesMaskedJSON(t *testing.T) {
	cfg := adminConfig(t)
	token, err := auth.NewAdminToken(cfg.AdminAPIToken)
	require.NoError(t, err)
	engine := server.NewAdmin(discard(), server.AdminOptions{
		Config:       cfg,
		Token:        token,
		Pinger:       pingFunc(func(context.Context) error { return nil }),
		RedisTimeout: time.Second,
		Metrics:      server.NewMetrics(),
	})
	var want bytes.Buffer
	require.NoError(t, cfg.WriteMaskedJSON(&want))

	w := adminGet(t, engine, "/config")

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Header().Get("Content-Type"), "application/json")
	assert.Equal(t, want.String(), w.Body.String())
}

func TestTenantsListsCountsAndRedactedUpstreams(t *testing.T) {
	cfg := adminConfig(t)
	w := adminGet(t, newAdmin(t, nil, nil, nil, 0), "/tenants")

	assert.Equal(t, http.StatusOK, w.Code)
	var got []map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
	assert.Equal(t, []map[string]any{
		{
			"name":         "acme",
			"keys":         float64(2),
			"upstream_url": config.RedactURL(cfg.Tenants["acme"].UpstreamURL),
		},
		{
			"name":         "zeta",
			"keys":         float64(1),
			"upstream_url": config.RedactURL(cfg.Tenants["zeta"].UpstreamURL),
		},
	}, got)
}

func TestAdminConfigAndTenantsHideSecrets(t *testing.T) {
	engine := newAdmin(t, nil, nil, nil, 0)
	sum := sha256.Sum256([]byte("keysecret1"))
	hash := hex.EncodeToString(sum[:])
	for _, path := range []string{"/config", "/tenants", "/admin/tenants", "/healthz", "/readyz", "/metrics"} {
		body := adminGet(t, engine, path+"?key=querysecret").Body.String()
		for _, secret := range []string{"keysecret1", "keysecret2", "zetasecret", "upstreamsecret", "querysecret", "urlsecret", "envsecret", adminToken, hash} {
			assert.NotContains(t, body, secret, path)
		}
	}
}

func lockAdminTenantStore(t *testing.T, raw string) {
	t.Helper()
	db, err := sql.Open("pgx", raw)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `SELECT pg_advisory_lock(8742301)`)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `
		CREATE TABLE IF NOT EXISTS tenants (
			name TEXT PRIMARY KEY,
			key_hash BYTEA NOT NULL,
			upstream_url TEXT NOT NULL
		)`)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `DELETE FROM tenants`)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = db.ExecContext(t.Context(), `SELECT pg_advisory_unlock(8742301)`)
		_ = db.Close()
	})
}

func newAdminWithStore(t *testing.T, logger *slog.Logger) (*gin.Engine, *tenants.Directory, *gin.Engine) {
	t.Helper()
	if logger == nil {
		logger = discard()
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(upstream.Close)
	u, err := url.Parse(upstream.URL)
	require.NoError(t, err)

	cfg := adminConfig(t)
	for name, tenant := range cfg.Tenants {
		tenant.UpstreamURL = u
		cfg.Tenants[name] = tenant
	}
	raw := os.Getenv("PROXIE_TEST_TENANT_STORE_URL")
	if raw == "" {
		t.Skip("PROXIE_TEST_TENANT_STORE_URL not set")
	}
	lockAdminTenantStore(t, raw)
	store, err := tenants.OpenPostgres(t.Context(), raw)
	require.NoError(t, err)
	dir, err := tenants.NewDirectory(t.Context(), cfg.Tenants, store, u, cfg.AdminAPIToken)
	require.NoError(t, err)
	t.Cleanup(func() { _ = dir.Close() })
	token, err := auth.NewAdminToken(cfg.AdminAPIToken)
	require.NoError(t, err)
	admin := server.NewAdmin(logger, server.AdminOptions{
		Config:       cfg,
		Token:        token,
		Pinger:       pingFunc(func(context.Context) error { return nil }),
		RedisTimeout: time.Second,
		Metrics:      server.NewMetrics(),
		Directory:    dir,
	})
	trips := cache.NewLayer(logger, newMemCache(), proxy.New(proxy.Options{Timeout: time.Second}), cache.LayerOptions{
		TTL:           time.Hour,
		MaxEntryBytes: defaultMaxEntryBytes,
		KeyHeaders:    config.DefaultKeyHeaders,
	})
	return admin, dir, server.New(logger, dir.Auth(), trips, 10, server.NewMetrics())
}

func adminJSON(t *testing.T, engine *gin.Engine, method, target, body string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	var rdr *strings.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	} else {
		rdr = strings.NewReader("")
	}
	req := httptest.NewRequestWithContext(t.Context(), method, target, rdr)
	req.Header.Set(auth.AdminHeader, adminToken)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	engine.ServeHTTP(w, req)
	return w
}

func TestAdminTenantEndpointsRequireTheAdminToken(t *testing.T) {
	engine, _, _ := newAdminWithStore(t, nil)
	for _, tc := range []struct{ method, path string }{
		{http.MethodPost, "/admin/tenants"},
		{http.MethodGet, "/admin/tenants"},
		{http.MethodDelete, "/admin/tenants/beta"},
		{http.MethodPost, "/admin/tenants/beta/rotate-key"},
	} {
		w := httptest.NewRecorder()
		req := httptest.NewRequestWithContext(t.Context(), tc.method, tc.path, strings.NewReader(`{"name":"beta"}`))
		engine.ServeHTTP(w, req)
		assert.Equal(t, http.StatusUnauthorized, w.Code, tc.method+" "+tc.path)
		assert.JSONEq(t, `{"error":"missing or invalid admin token"}`, w.Body.String())
	}
}

func TestAdminCreatesListsRotatesAndRevokesTenants(t *testing.T) {
	logger, buf := bufferLogger()
	admin, _, proxy := newAdminWithStore(t, logger)

	created := adminJSON(t, admin, http.MethodPost, "/admin/tenants", `{"name":"beta"}`)
	require.Equal(t, http.StatusCreated, created.Code, created.Body.String())
	var createdBody map[string]any
	require.NoError(t, json.Unmarshal(created.Body.Bytes(), &createdBody))
	apiKey, _ := createdBody["api_key"].(string)
	require.NotEmpty(t, apiKey)
	assert.Equal(t, "beta", createdBody["name"])
	assert.NotContains(t, buf.String(), apiKey)

	listed := adminJSON(t, admin, http.MethodGet, "/admin/tenants", "")
	require.Equal(t, http.StatusOK, listed.Code)
	assert.Contains(t, listed.Body.String(), `"name":"beta"`)
	assert.NotContains(t, listed.Body.String(), apiKey)
	sum := sha256.Sum256([]byte(apiKey))
	assert.NotContains(t, listed.Body.String(), hex.EncodeToString(sum[:]))

	legacy := adminGet(t, admin, "/tenants")
	assert.Contains(t, legacy.Body.String(), `"name":"beta"`)
	assert.NotContains(t, legacy.Body.String(), apiKey)

	w := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/upstream/v1/x", nil)
	req.Header.Set(auth.Header, apiKey)
	proxy.ServeHTTP(w, req)
	assert.NotEqual(t, http.StatusUnauthorized, w.Code)

	rotated := adminJSON(t, admin, http.MethodPost, "/admin/tenants/beta/rotate-key", "")
	require.Equal(t, http.StatusOK, rotated.Code, rotated.Body.String())
	var rotatedBody map[string]any
	require.NoError(t, json.Unmarshal(rotated.Body.Bytes(), &rotatedBody))
	newKey, _ := rotatedBody["api_key"].(string)
	require.NotEmpty(t, newKey)
	assert.NotEqual(t, apiKey, newKey)
	assert.NotContains(t, buf.String(), newKey)

	w = httptest.NewRecorder()
	req = httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/upstream/v1/x", nil)
	req.Header.Set(auth.Header, apiKey)
	proxy.ServeHTTP(w, req)
	assert.Equal(t, http.StatusUnauthorized, w.Code)

	w = httptest.NewRecorder()
	req = httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/upstream/v1/x", nil)
	req.Header.Set(auth.Header, newKey)
	proxy.ServeHTTP(w, req)
	assert.NotEqual(t, http.StatusUnauthorized, w.Code)

	deleted := adminJSON(t, admin, http.MethodDelete, "/admin/tenants/beta", "")
	assert.Equal(t, http.StatusNoContent, deleted.Code)

	w = httptest.NewRecorder()
	req = httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/upstream/v1/x", nil)
	req.Header.Set(auth.Header, newKey)
	proxy.ServeHTTP(w, req)
	assert.Equal(t, http.StatusUnauthorized, w.Code)

	envKey := httptest.NewRecorder()
	envReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/upstream/v1/x", nil)
	envReq.Header.Set(auth.Header, "keysecret1")
	proxy.ServeHTTP(envKey, envReq)
	assert.NotEqual(t, http.StatusUnauthorized, envKey.Code)
}

func TestAdminRejectsMutatingEnvironmentTenants(t *testing.T) {
	admin, _, _ := newAdminWithStore(t, nil)
	rotated := adminJSON(t, admin, http.MethodPost, "/admin/tenants/acme/rotate-key", "")
	assert.Equal(t, http.StatusConflict, rotated.Code)
	deleted := adminJSON(t, admin, http.MethodDelete, "/admin/tenants/acme", "")
	assert.Equal(t, http.StatusConflict, deleted.Code)
}
