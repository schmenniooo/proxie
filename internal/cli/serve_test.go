package cli_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/schmenniooo/proxie/internal/audit"
	"github.com/schmenniooo/proxie/internal/auth"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestServeStartsAndStops(t *testing.T) {
	mr := miniredis.RunT(t)
	env := validEnv(mr.Addr())
	env["PROXIE_ADDR"] = "127.0.0.1:0"
	env["PROXIE_ADMIN_ADDR"] = "127.0.0.1:0"
	setEnv(t, env)
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()

	code, stdout, _ := run(ctx, "serve", "--log-format", "text")

	assert.Equal(t, 0, code)
	assert.Contains(t, stdout, "msg=listening")
	assert.Contains(t, stdout, "admin_addr=")
	assert.Contains(t, stdout, `msg="proxie stopped"`)
	assert.NotContains(t, stdout, "key-secret")
	assert.NotContains(t, stdout, "admin-secret")
}

func TestServeStartsWithoutRedisWhenCacheDisabled(t *testing.T) {
	env := map[string]string{
		"PROXIE_CACHE_ENABLED":   "false",
		"PROXIE_UPSTREAM_URL":    "https://api.example.com",
		"PROXIE_API_KEY_ACME":    "key-secret",
		"PROXIE_ADMIN_API_TOKEN": "admin-secret",
		"PROXIE_ADDR":            "127.0.0.1:0",
		"PROXIE_ADMIN_ADDR":      "127.0.0.1:0",
	}
	setEnv(t, env)
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()

	code, stdout, _ := run(ctx, "serve", "--log-format", "text")

	assert.Equal(t, 0, code)
	assert.Contains(t, stdout, "msg=listening")
	assert.Contains(t, stdout, `msg="proxie stopped"`)
	assert.NotContains(t, stdout, "redis unreachable")
	assert.NotContains(t, stdout, "redis setup failed")
}

func TestServeExitsWhenCacheEnabledAndRedisUnreachable(t *testing.T) {
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())

	env := validEnv(addr)
	env["PROXIE_ADDR"] = "127.0.0.1:0"
	env["PROXIE_ADMIN_ADDR"] = "127.0.0.1:0"
	setEnv(t, env)

	code, stdout, _ := run(t.Context(), "serve", "--log-format", "text")

	assert.Equal(t, 1, code)
	assert.Contains(t, stdout, "redis unreachable")
	assert.NotContains(t, stdout, "msg=listening")
}

func TestServeAdminListenErrorReleasesProxyPort(t *testing.T) {
	mr := miniredis.RunT(t)
	setEnv(t, validEnv(mr.Addr()))

	proxyLn, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	proxyAddr := proxyLn.Addr().String()
	require.NoError(t, proxyLn.Close())

	adminLn, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = adminLn.Close() })

	code, stdout, _ := run(t.Context(), "serve", "--addr", proxyAddr, "--admin-addr", adminLn.Addr().String())

	assert.Equal(t, 1, code)
	assert.Contains(t, stdout, "listen failed")
	assert.NotContains(t, stdout, "proxie stopped")

	again, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", proxyAddr)
	require.NoError(t, err)
	require.NoError(t, again.Close())
}

func TestServeAuditModeFailsWhenStoreUnreachable(t *testing.T) {
	env := map[string]string{
		"PROXIE_CACHE_ENABLED":           "false",
		"PROXIE_UPSTREAM_URL":            "https://api.example.com",
		"PROXIE_ADMIN_API_TOKEN":         "admin-secret",
		"PROXIE_AUDIT_ENABLED":           "true",
		"PROXIE_AUDIT_BACKEND_URL":       "https://audit.example.com",
		"PROXIE_AUDIT_BACKEND_API_TOKEN": "ingest-secret",
		"PROXIE_AUDIT_HOST_KEY":          "9d61b19deffd5a60ba844af492ec2cc44449c5697b326919703bac031cae7f60",
		"PROXIE_TENANT_STORE_URL":        "postgres://proxie:storesecret@127.0.0.1:1/proxie?sslmode=disable",
		"PROXIE_ADDR":                    "127.0.0.1:0",
		"PROXIE_ADMIN_ADDR":              "127.0.0.1:0",
	}
	setEnv(t, env)

	code, stdout, stderr := run(t.Context(), "serve", "--log-format", "text")

	assert.Equal(t, 1, code)
	assert.Contains(t, stderr+stdout, "tenant store unreachable")
	assert.NotContains(t, stdout, "storesecret")
	assert.NotContains(t, stderr, "storesecret")
	assert.NotContains(t, stdout, "msg=listening")
}

// seedCaller makes the test tenant store hold one caller, org-1/app-1 with key
// "store-key", and returns the URL of the store. The lock keeps tests of other
// packages from changing the table meanwhile.
func seedCaller(t *testing.T, upstream string) string {
	t.Helper()
	raw := os.Getenv("PROXIE_TEST_TENANT_STORE_URL")
	if raw == "" {
		t.Skip("PROXIE_TEST_TENANT_STORE_URL not set")
	}
	db, err := sql.Open("pgx", raw)
	require.NoError(t, err)
	db.SetMaxOpenConns(1) // the lock belongs to the connection
	t.Cleanup(func() { _ = db.Close() })
	exec := func(query string, args ...any) {
		t.Helper()
		_, err := db.ExecContext(t.Context(), query, args...)
		require.NoError(t, err)
	}
	exec(`SELECT pg_advisory_lock(8742301)`)
	exec(`
		CREATE TABLE IF NOT EXISTS caller_apps (
			organisation_id TEXT NOT NULL,
			caller_app_id TEXT NOT NULL,
			key_hash BYTEA NOT NULL UNIQUE,
			upstream_url TEXT NOT NULL DEFAULT '',
			revoked BOOLEAN NOT NULL DEFAULT false
		)`)
	exec(`DELETE FROM caller_apps`)
	sum := sha256.Sum256([]byte("store-key"))
	exec(`
		INSERT INTO caller_apps (organisation_id, caller_app_id, key_hash, upstream_url, revoked)
		VALUES ('org-1', 'app-1', $1, $2, false)`, sum[:], upstream)
	return raw
}

// freeAddr returns a local address that no one listens on.
func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = ln.Close() }()
	return ln.Addr().String()
}

func TestServeSendsAuditEventsToTheBackend(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"usage":{"input_tokens":3,"output_tokens":4}}`)
	}))
	t.Cleanup(upstream.Close)
	batches := make(chan audit.Batch, 8)
	backend := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		var b audit.Batch
		if r.URL.Path == "/v1/batches" && json.NewDecoder(r.Body).Decode(&b) == nil {
			batches <- b
		}
	}))
	t.Cleanup(backend.Close)
	storeURL := seedCaller(t, upstream.URL)
	addr, adminAddr := freeAddr(t), freeAddr(t)
	setEnv(t, map[string]string{
		"PROXIE_CACHE_ENABLED":           "false",
		"PROXIE_ADMIN_API_TOKEN":         "admin-secret",
		"PROXIE_AUDIT_ENABLED":           "true",
		"PROXIE_AUDIT_BACKEND_URL":       backend.URL,
		"PROXIE_AUDIT_BACKEND_API_TOKEN": "ingest-secret",
		"PROXIE_AUDIT_HOST_KEY":          "9d61b19deffd5a60ba844af492ec2cc44449c5697b326919703bac031cae7f60",
		"PROXIE_TENANT_STORE_URL":        storeURL,
		"PROXIE_ADDR":                    addr,
		"PROXIE_ADMIN_ADDR":              adminAddr,
	})
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	exited := make(chan int, 1)
	go func() {
		code, _, _ := run(ctx, "serve")
		exited <- code
	}()

	require.Eventually(t, func() bool {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://"+addr+"/v1/upstream/v1/messages", nil)
		if err != nil {
			return false
		}
		req.Header.Set(auth.Header, "store-key")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return false // not listening yet
		}
		_ = resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}, 10*time.Second, 20*time.Millisecond)
	admin := func(path string) string {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+adminAddr+path, nil)
		require.NoError(t, err)
		req.Header.Set(auth.AdminHeader, "admin-secret")
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		return string(body)
	}
	assert.JSONEq(t, `{"status":"ok","redis":"disabled","audit":"up"}`, admin("/readyz"))
	assert.Contains(t, admin("/metrics"), `proxie_audit_events_dropped_total{tenant="org-1"} 0`)
	stop() // the shutdown sends what is still queued

	assert.Equal(t, 0, <-exited)
	require.Len(t, batches, 1)
	events := (<-batches).Events
	require.Len(t, events, 1)
	assert.Equal(t, "org-1", events[0].TenantID)
	assert.Equal(t, "app-1", events[0].AgentID)
	assert.Equal(t, http.StatusOK, events[0].Meta.Status)
	assert.Equal(t, audit.TokenUsage{Input: 3, Output: 4, Total: 7, Reported: true}, events[0].Meta.Tokens)
}

func TestServeInvalidConfig(t *testing.T) {
	setEnv(t, map[string]string{"PROXIE_LOG_FORMAT": "xml"})

	code, stdout, stderr := run(t.Context(), "serve")

	assert.Equal(t, 1, code)
	assert.Empty(t, stdout)
	assert.Contains(t, stderr, "PROXIE_API_KEY_<TENANT>: at least one tenant required")
	assert.Contains(t, stderr, "--log-format ($PROXIE_LOG_FORMAT): must be json or text")
}

func TestServeListenError(t *testing.T) {
	mr := miniredis.RunT(t)
	setEnv(t, validEnv(mr.Addr()))

	// The Redis port is already taken.
	code, stdout, _ := run(t.Context(), "serve", "--addr", mr.Addr())

	assert.Equal(t, 1, code)
	assert.Contains(t, stdout, "listen failed")
}
