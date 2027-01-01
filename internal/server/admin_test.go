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
	"github.com/schmenniooo/proxie/internal/audit"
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
	backendURL := mustParseURL(t, "https://user:backendsecret@audit.example.com/?key=querysecret")
	storeURL := mustParseURL(t, "postgres://user:storesecret@db:5432/proxie")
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
		TenantStoreURL:         config.URL{URL: storeURL},
		Audit: config.Audit{
			Enabled:         true,
			BackendURL:      config.URL{URL: backendURL},
			BackendAPIToken: "tokensecret",
			HostKey:         "hostkeysecret",
			RegisterToken:   "registersecret",
		},
		Log: config.Log{Level: slog.LevelInfo, Format: "json"},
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
	assert.JSONEq(t, `{"status":"ok","redis":"up","audit":"disabled"}`, w.Body.String())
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
	assert.JSONEq(t, `{"status":"ok","redis":"disabled","audit":"disabled"}`, w.Body.String())
	assert.NotContains(t, buf.String(), "redis unreachable")
}

func TestReadyzDegradedWhenRedisIsDown(t *testing.T) {
	logger, buf := bufferLogger()
	w := adminGet(t, newAdmin(t, logger, nil, pingFunc(func(context.Context) error {
		return errors.New("dial redis://:supersecret@cache:6379: connection refused")
	}), 0), "/readyz?key=querysecret")

	assert.Equal(t, http.StatusOK, w.Code)
	assert.JSONEq(t, `{"status":"degraded","redis":"down","audit":"disabled"}`, w.Body.String())
	assert.Contains(t, buf.String(), "redis unreachable")
	assert.NotContains(t, w.Body.String()+buf.String(), "supersecret")
	assert.NotContains(t, w.Body.String()+buf.String(), "querysecret")
}

// auditDetail is an emitter with a fixed status.
type auditDetail audit.Detail

func (d auditDetail) Detail() audit.Detail       { return audit.Detail(d) }
func (d auditDetail) Ping(context.Context) error { return nil }

// auditPing is an emitter that is up, with a backend check of its own.
type auditPing func(context.Context) error

func (f auditPing) Ping(ctx context.Context) error { return f(ctx) }
func (f auditPing) Detail() audit.Detail {
	return audit.Detail{StatusSnapshot: audit.StatusSnapshot{State: audit.StatusUp}}
}

// newAuditAdmin returns the admin engine with audit on and the cache off.
func newAuditAdmin(t *testing.T, metrics *server.Metrics, status server.AuditStatus) *gin.Engine {
	t.Helper()
	cfg := adminConfig(t)
	token, err := auth.NewAdminToken(cfg.AdminAPIToken)
	require.NoError(t, err)
	return server.NewAdmin(discard(), server.AdminOptions{Config: cfg, Token: token, Metrics: metrics, Audit: status})
}

func TestReadyzReportsAuditAndStaysReady(t *testing.T) {
	for state, want := range map[string]string{
		audit.StatusUp:       `{"status":"ok","redis":"disabled","audit":"up"}`,
		audit.StatusDegraded: `{"status":"degraded","redis":"disabled","audit":"degraded"}`,
	} {
		t.Run(state, func(t *testing.T) {
			status := auditDetail{StatusSnapshot: audit.StatusSnapshot{State: state}}
			w := adminGet(t, newAuditAdmin(t, server.NewMetrics(), status), "/readyz")

			assert.Equal(t, http.StatusOK, w.Code)
			assert.JSONEq(t, want, w.Body.String())
		})
	}
}

func TestReadyzDegradedWhenTheAuditBackendCheckFails(t *testing.T) {
	logger, buf := bufferLogger()
	cfg := adminConfig(t)
	token, err := auth.NewAdminToken(cfg.AdminAPIToken)
	require.NoError(t, err)
	engine := server.NewAdmin(logger, server.AdminOptions{
		Config: cfg, Token: token, Metrics: server.NewMetrics(),
		Audit: auditPing(func(context.Context) error {
			return errors.New("post https://user:backendsecret@audit.example.com: refused")
		}),
	})

	w := adminGet(t, engine, "/readyz")

	assert.Equal(t, http.StatusOK, w.Code)
	assert.JSONEq(t, `{"status":"degraded","redis":"disabled","audit":"degraded"}`, w.Body.String())
	assert.Contains(t, buf.String(), "audit backend check failed")
	assert.NotContains(t, w.Body.String()+buf.String(), "backendsecret")
}

func TestReadyzBoundsTheAuditBackendCheck(t *testing.T) {
	hangs := auditPing(func(ctx context.Context) error {
		if _, ok := ctx.Deadline(); !ok {
			return errors.New("no deadline")
		}
		<-ctx.Done()
		return ctx.Err()
	})
	start := time.Now()
	w := adminGet(t, newAuditAdmin(t, server.NewMetrics(), hangs), "/readyz")

	assert.Contains(t, w.Body.String(), `"audit":"degraded"`)
	elapsed := time.Since(start)
	assert.Greater(t, elapsed, 100*time.Millisecond, "a slow backend still gets time to answer")
	assert.Less(t, elapsed, time.Second, "probes commonly give up after a second")
}

func TestReadyzCheckSurvivesACallerThatLeaves(t *testing.T) {
	state := errors.New("not called")
	status := auditPing(func(ctx context.Context) error {
		state = ctx.Err()
		return state
	})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/readyz", nil)
	req.Header.Set(auth.AdminHeader, adminToken)

	newAuditAdmin(t, server.NewMetrics(), status).ServeHTTP(httptest.NewRecorder(), req)

	assert.NoError(t, state, "a probe that hangs up says nothing about the backend")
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
	assert.JSONEq(t, `{"status":"degraded","redis":"down","audit":"disabled"}`, w.Body.String())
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
	metrics := server.NewMetrics()
	metrics.WatchAudit(auditDetail{StatusSnapshot: audit.StatusSnapshot{State: audit.StatusUp}})
	engine := newAdmin(t, nil, metrics, nil, 0)
	sum := sha256.Sum256([]byte("keysecret1"))
	hash := hex.EncodeToString(sum[:])
	for _, path := range []string{"/config", "/tenants", "/healthz", "/readyz", "/metrics"} {
		body := adminGet(t, engine, path+"?key=querysecret").Body.String()
		for _, secret := range []string{"keysecret1", "keysecret2", "zetasecret", "upstreamsecret", "querysecret", "urlsecret", "envsecret", "backendsecret", "storesecret", "tokensecret", "hostkeysecret", "registersecret", adminToken, hash} {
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
		CREATE TABLE IF NOT EXISTS caller_apps (
			organisation_id TEXT NOT NULL,
			caller_app_id TEXT NOT NULL,
			key_hash BYTEA NOT NULL UNIQUE,
			upstream_url TEXT NOT NULL DEFAULT '',
			revoked BOOLEAN NOT NULL DEFAULT false
		)`)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `DELETE FROM caller_apps`)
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
	dir, err := tenants.NewDirectory(t.Context(), nil, store, u)
	require.NoError(t, err)
	t.Cleanup(func() { _ = dir.Close() })
	token, err := auth.NewAdminToken(cfg.AdminAPIToken)
	require.NoError(t, err)
	cfg.Audit.Enabled = true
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
	return admin, dir, server.New(logger, dir, trips, 10, server.NewMetrics(), nil)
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

func TestAdminWritePathsAreGone(t *testing.T) {
	engine := newAdmin(t, nil, nil, nil, 0)
	for _, tc := range []struct{ method, path string }{
		{http.MethodPost, "/admin/tenants"},
		{http.MethodGet, "/admin/tenants"},
		{http.MethodDelete, "/admin/tenants/beta"},
		{http.MethodPost, "/admin/tenants/beta/rotate-key"},
	} {
		w := adminJSON(t, engine, tc.method, tc.path, `{"name":"beta"}`)
		assert.Equal(t, http.StatusNotFound, w.Code, tc.method+" "+tc.path)
	}
}

func TestAuditModeAuthenticatesStoreCallersAndRejectsEnvKeys(t *testing.T) {
	logger, buf := bufferLogger()
	admin, _, proxy := newAdminWithStore(t, logger)
	raw := os.Getenv("PROXIE_TEST_TENANT_STORE_URL")
	db, err := sql.Open("pgx", raw)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	apiKey := "store-secret-key"
	sum := sha256.Sum256([]byte(apiKey))
	_, err = db.ExecContext(t.Context(), `
		INSERT INTO caller_apps (organisation_id, caller_app_id, key_hash, upstream_url, revoked)
		VALUES ($1, $2, $3, $4, false)`, "org-1", "app-1", sum[:], "")
	require.NoError(t, err)

	listed := adminGet(t, admin, "/tenants")
	require.Equal(t, http.StatusOK, listed.Code)
	assert.Contains(t, listed.Body.String(), `"name":"app-1"`)
	assert.NotContains(t, listed.Body.String(), apiKey)
	assert.NotContains(t, listed.Body.String(), hex.EncodeToString(sum[:]))
	assert.NotContains(t, buf.String(), apiKey)

	w := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/upstream/v1/x", nil)
	req.Header.Set(auth.Header, apiKey)
	proxy.ServeHTTP(w, req)
	assert.NotEqual(t, http.StatusUnauthorized, w.Code)

	envKey := httptest.NewRecorder()
	envReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/upstream/v1/x", nil)
	envReq.Header.Set(auth.Header, "keysecret1")
	proxy.ServeHTTP(envKey, envReq)
	assert.Equal(t, http.StatusUnauthorized, envKey.Code)

	_, err = db.ExecContext(t.Context(), `UPDATE caller_apps SET revoked = true WHERE caller_app_id = $1`, "app-1")
	require.NoError(t, err)
	w = httptest.NewRecorder()
	req = httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/upstream/v1/x", nil)
	req.Header.Set(auth.Header, apiKey)
	proxy.ServeHTTP(w, req)
	assert.Equal(t, http.StatusUnauthorized, w.Code)
}
