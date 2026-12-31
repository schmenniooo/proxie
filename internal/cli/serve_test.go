package cli_test

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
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
