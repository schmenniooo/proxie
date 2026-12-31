package config_test

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alecthomas/kong"
	"github.com/schmenniooo/proxie/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// base holds the required variables every test starts from.
var base = map[string]string{
	"PROXIE_UPSTREAM_URL":    "https://api.example.com",
	"PROXIE_REDIS_URL":       "redis://localhost:6379",
	"PROXIE_API_KEY_ACME":    "acme-key",
	"PROXIE_ADMIN_API_TOKEN": "admin-token",
}

// load sets the base variables plus overrides in the process environment
// (an empty override means "set but empty"), removes unset and every other
// PROXIE_ variable, then parses args with Kong and completes the config the
// way the CLI does. Tests using it cannot run in parallel.
func load(t *testing.T, overrides map[string]string, unset []string, args ...string) (config.Config, error) {
	t.Helper()
	for _, kv := range os.Environ() {
		if k, _, _ := strings.Cut(kv, "="); strings.HasPrefix(k, "PROXIE_") {
			t.Setenv(k, "") // restores the variable after the test
			require.NoError(t, os.Unsetenv(k))
		}
	}
	vars := maps.Clone(base)
	maps.Copy(vars, overrides)
	for _, k := range unset {
		delete(vars, k)
	}
	for k, v := range vars {
		t.Setenv(k, v)
	}

	var cfg config.Config
	parser, err := kong.New(&cfg, kong.Exit(func(int) { t.Fatal("kong exited") }))
	require.NoError(t, err)
	if _, err := parser.Parse(args); err != nil {
		return config.Config{}, err
	}
	return cfg, cfg.Complete(os.Environ())
}

func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	require.NoError(t, err)
	return u
}

func TestLoadDefaults(t *testing.T) {
	cfg, err := load(t, nil, nil)
	require.NoError(t, err)

	assert.Equal(t, map[string]config.Tenant{
		"acme": {Name: "acme", Keys: []string{"acme-key"}, UpstreamURL: mustURL(t, "https://api.example.com")},
	}, cfg.Tenants)
	assert.Equal(t, "redis://localhost:6379", cfg.RedisURL.String())
	assert.Empty(t, cfg.RedisPassword)
	assert.True(t, cfg.CacheEnabled)
	assert.Equal(t, time.Hour, cfg.CacheTTL)
	assert.Empty(t, cfg.IgnoreFields)
	assert.Equal(t, config.DefaultKeyHeaders, cfg.KeyHeaders)
	assert.Equal(t, int64(10<<20), cfg.MaxRequestBytes)
	assert.Equal(t, int64(10<<20), cfg.MaxEntryBytes)
	assert.Equal(t, ":8080", cfg.Addr)
	assert.Equal(t, ":9090", cfg.AdminAddr)
	assert.Equal(t, "admin-token", cfg.AdminAPIToken)
	assert.Nil(t, cfg.TenantStoreURL.URL)
	assert.False(t, cfg.Audit.Enabled)
	assert.Nil(t, cfg.Audit.BackendURL.URL)
	assert.Empty(t, cfg.Audit.BackendAPIToken)
	assert.Equal(t, 120*time.Second, cfg.UpstreamTimeout)
	assert.Equal(t, 30*time.Second, cfg.StreamFirstByteTimeout)
	assert.Equal(t, 30*time.Second, cfg.StreamIdleTimeout)
	assert.Equal(t, 200*time.Millisecond, cfg.RedisTimeout)
	assert.Equal(t, 25*time.Second, cfg.ShutdownTimeout)
	assert.Equal(t, config.Log{
		Level:          slog.LevelInfo,
		Format:         "json",
		FileMaxMB:      100,
		FileMaxBackups: 5,
		FileMaxAgeDays: 14,
	}, cfg.Log)
}

func TestLoadOverrides(t *testing.T) {
	cfg, err := load(t, map[string]string{
		"PROXIE_UPSTREAM_URL":              "http://upstream:8000/v1",
		"PROXIE_REDIS_URL":                 "rediss://cache:6380/2",
		"PROXIE_REDIS_PASSWORD":            "hunter2",
		"PROXIE_CACHE_ENABLED":             "true",
		"PROXIE_CACHE_TTL":                 "15m",
		"PROXIE_IGNORE_FIELDS":             " user , metadata ,,",
		"PROXIE_KEY_HEADERS":               "Content-Type, OpenAI-Beta",
		"PROXIE_MAX_REQUEST_BYTES":         "2048",
		"PROXIE_MAX_ENTRY_BYTES":           "4096",
		"PROXIE_ADDR":                      "127.0.0.1:8081",
		"PROXIE_ADMIN_ADDR":                ":9091",
		"PROXIE_TENANT_STORE_URL":          "postgres://proxie:storesecret@db:5432/proxie",
		"PROXIE_UPSTREAM_TIMEOUT":          "1m",
		"PROXIE_STREAM_FIRST_BYTE_TIMEOUT": "10s",
		"PROXIE_STREAM_IDLE_TIMEOUT":       "5s",
		"PROXIE_REDIS_TIMEOUT":             "50ms",
		"PROXIE_SHUTDOWN_TIMEOUT":          "5s",
		"PROXIE_LOG_LEVEL":                 "DEBUG",
		"PROXIE_LOG_FORMAT":                "Text",
		"PROXIE_LOG_FILE":                  "/var/log/proxie/proxie.log",
		"PROXIE_LOG_FILE_MAX_MB":           "10",
		"PROXIE_LOG_FILE_MAX_BACKUPS":      "0",
		"PROXIE_LOG_FILE_MAX_AGE_DAYS":     "0",
		"PROXIE_AUDIT_ENABLED":             "true",
		"PROXIE_AUDIT_BACKEND_URL":         "https://audit.example.com/ingest",
		"PROXIE_AUDIT_BACKEND_API_TOKEN":   "ingest-secret",
		"PROXIE_AUDIT_HOST_KEY":            "9d61b19deffd5a60ba844af492ec2cc44449c5697b326919703bac031cae7f60",
	}, nil)
	require.NoError(t, err)

	assert.Empty(t, cfg.Tenants)
	assert.Equal(t, "http://upstream:8000/v1", cfg.UpstreamURL.String())
	assert.Equal(t, "rediss://cache:6380/2", cfg.RedisURL.String())
	assert.Equal(t, "hunter2", cfg.RedisPassword)
	assert.True(t, cfg.CacheEnabled)
	assert.Equal(t, 15*time.Minute, cfg.CacheTTL)
	assert.Equal(t, []string{"user", "metadata"}, cfg.IgnoreFields)
	assert.Equal(t, []string{"content-type", "openai-beta"}, cfg.KeyHeaders)
	assert.Equal(t, int64(2048), cfg.MaxRequestBytes)
	assert.Equal(t, int64(4096), cfg.MaxEntryBytes)
	assert.Equal(t, "127.0.0.1:8081", cfg.Addr)
	assert.Equal(t, ":9091", cfg.AdminAddr)
	assert.Equal(t, "postgres://proxie:storesecret@db:5432/proxie", cfg.TenantStoreURL.String())
	assert.Equal(t, time.Minute, cfg.UpstreamTimeout)
	assert.Equal(t, 10*time.Second, cfg.StreamFirstByteTimeout)
	assert.Equal(t, 5*time.Second, cfg.StreamIdleTimeout)
	assert.Equal(t, 50*time.Millisecond, cfg.RedisTimeout)
	assert.Equal(t, 5*time.Second, cfg.ShutdownTimeout)
	assert.Equal(t, config.Log{
		Level:          slog.LevelDebug,
		Format:         "text",
		File:           "/var/log/proxie/proxie.log",
		FileMaxMB:      10,
		FileMaxBackups: 0,
		FileMaxAgeDays: 0,
	}, cfg.Log)
	assert.True(t, cfg.Audit.Enabled)
	assert.Equal(t, "https://audit.example.com/ingest", cfg.Audit.BackendURL.String())
	assert.Equal(t, "ingest-secret", cfg.Audit.BackendAPIToken)
}

func TestLoadRequiredVars(t *testing.T) {
	for _, name := range []string{"PROXIE_REDIS_URL"} {
		t.Run("unset "+name, func(t *testing.T) {
			_, err := load(t, map[string]string{"PROXIE_CACHE_ENABLED": "true"}, []string{name})
			require.Error(t, err)
			assert.Contains(t, err.Error(), "--redis-url ($PROXIE_REDIS_URL): required")
		})
		t.Run("empty "+name, func(t *testing.T) {
			_, err := load(t, map[string]string{"PROXIE_CACHE_ENABLED": "true", name: "  "}, nil)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "--redis-url ($PROXIE_REDIS_URL): required")
		})
	}
}

func TestLoadCacheDisabledDoesNotRequireRedis(t *testing.T) {
	cfg, err := load(t, map[string]string{"PROXIE_CACHE_ENABLED": "false"}, []string{"PROXIE_REDIS_URL"})
	require.NoError(t, err)

	assert.False(t, cfg.CacheEnabled)
	assert.Nil(t, cfg.RedisURL.URL)
}

func TestLoadCacheDisabledIgnoresRedisSettings(t *testing.T) {
	cfg, err := load(t, map[string]string{
		"PROXIE_CACHE_ENABLED":   "false",
		"PROXIE_REDIS_URL":       "https://localhost:6379",
		"PROXIE_CACHE_TTL":       "0s",
		"PROXIE_MAX_ENTRY_BYTES": "0",
		"PROXIE_REDIS_TIMEOUT":   "-1s",
	}, nil)
	require.NoError(t, err)

	assert.False(t, cfg.CacheEnabled)
}

func TestLoadCacheEnabledRequiresRedis(t *testing.T) {
	_, err := load(t, map[string]string{"PROXIE_CACHE_ENABLED": "true"}, []string{"PROXIE_REDIS_URL"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--redis-url ($PROXIE_REDIS_URL): required")
}

func TestLoadRejectsInvalidValues(t *testing.T) {
	tests := map[string]string{
		"PROXIE_UPSTREAM_URL":          "ftp://example.com",
		"PROXIE_UPSTREAM_URL_ACME":     "example.com/v1",
		"PROXIE_REDIS_URL":             "https://localhost:6379",
		"PROXIE_CACHE_TTL":             "1 hour",
		"PROXIE_REDIS_TIMEOUT":         "-1s",
		"PROXIE_SHUTDOWN_TIMEOUT":      "0s",
		"PROXIE_MAX_REQUEST_BYTES":     "10MB",
		"PROXIE_MAX_ENTRY_BYTES":       "0",
		"PROXIE_CACHE_ENABLED":         "maybe",
		"PROXIE_ADDR":                  "8080",
		"PROXIE_ADMIN_ADDR":            "localhost",
		"PROXIE_LOG_LEVEL":             "verbose",
		"PROXIE_LOG_FORMAT":            "xml",
		"PROXIE_LOG_FILE_MAX_MB":       "0",
		"PROXIE_LOG_FILE_MAX_BACKUPS":  "-1",
		"PROXIE_LOG_FILE_MAX_AGE_DAYS": "two",
		"PROXIE_AUDIT_ENABLED":         "maybe",
		"PROXIE_AUDIT_BACKEND_URL":     "ftp://audit.example.com",
	}
	for name, value := range tests {
		t.Run(name, func(t *testing.T) {
			overrides := map[string]string{name: value}
			if name == "PROXIE_REDIS_URL" || name == "PROXIE_CACHE_TTL" || name == "PROXIE_REDIS_TIMEOUT" || name == "PROXIE_MAX_ENTRY_BYTES" {
				overrides["PROXIE_CACHE_ENABLED"] = "true"
			}
			_, err := load(t, overrides, nil)
			require.Error(t, err)
			// Both Kong's parse errors and Complete's name the variable.
			assert.Contains(t, err.Error(), name)
		})
	}
}

func TestLoadReportsAllErrors(t *testing.T) {
	_, err := load(t, map[string]string{"PROXIE_CACHE_ENABLED": "true", "PROXIE_CACHE_TTL": "0s"}, []string{"PROXIE_API_KEY_ACME", "PROXIE_REDIS_URL"})
	require.Error(t, err)

	assert.Contains(t, err.Error(), "PROXIE_API_KEY_<TENANT>: at least one tenant required")
	assert.Contains(t, err.Error(), "--redis-url ($PROXIE_REDIS_URL): required")
	assert.Contains(t, err.Error(), "--cache-ttl ($PROXIE_CACHE_TTL): must be a positive duration")
}

func TestLoadAuditEnabledRequiresIdentitySettingsTogether(t *testing.T) {
	_, err := load(t, map[string]string{"PROXIE_AUDIT_ENABLED": "true"}, nil)
	require.Error(t, err)

	assert.Contains(t, err.Error(), "--audit-backend-url ($PROXIE_AUDIT_BACKEND_URL): required when audit is enabled")
	assert.Contains(t, err.Error(), "PROXIE_AUDIT_BACKEND_API_TOKEN: required when audit is enabled")
	assert.Contains(t, err.Error(), "--tenant-store-url ($PROXIE_TENANT_STORE_URL): required when audit is enabled")
	assert.Contains(t, err.Error(), "PROXIE_AUDIT_HOST_KEY: required when audit is enabled")
}

func TestLoadAuditEnabledAcceptsIdentitySettings(t *testing.T) {
	cfg, err := load(t, map[string]string{
		"PROXIE_AUDIT_ENABLED":           "true",
		"PROXIE_AUDIT_BACKEND_URL":       "https://audit.example.com",
		"PROXIE_AUDIT_BACKEND_API_TOKEN": "ingest-key",
		"PROXIE_AUDIT_HOST_KEY":          "9d61b19deffd5a60ba844af492ec2cc44449c5697b326919703bac031cae7f60",
		"PROXIE_TENANT_STORE_URL":        "postgres://proxie:storesecret@db:5432/proxie",
	}, nil)
	require.NoError(t, err)

	assert.True(t, cfg.Audit.Enabled)
	assert.Equal(t, "https://audit.example.com", cfg.Audit.BackendURL.String())
	assert.Equal(t, "ingest-key", cfg.Audit.BackendAPIToken)
	assert.Equal(t, "postgres://proxie:storesecret@db:5432/proxie", cfg.TenantStoreURL.String())
	assert.Empty(t, cfg.Tenants)
}

func TestLoadAuditAcceptsHostKeyFromSystemdCredential(t *testing.T) {
	env := func(dir string) map[string]string {
		return map[string]string{
			"PROXIE_AUDIT_ENABLED":           "true",
			"PROXIE_AUDIT_BACKEND_URL":       "https://audit.example.com",
			"PROXIE_AUDIT_BACKEND_API_TOKEN": "ingest-key",
			"PROXIE_TENANT_STORE_URL":        "postgres://proxie:storesecret@db:5432/proxie",
			"CREDENTIALS_DIRECTORY":          dir,
		}
	}
	dir := t.TempDir()

	_, err := load(t, env(dir), nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "PROXIE_AUDIT_HOST_KEY: required when audit is enabled")

	require.NoError(t, os.WriteFile(filepath.Join(dir, "audit-host-key"), []byte("seed-secret"), 0o600))
	_, err = load(t, env(dir), nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "host key is invalid")
	assert.NotContains(t, err.Error(), "seed-secret")

	const seed = "9d61b19deffd5a60ba844af492ec2cc44449c5697b326919703bac031cae7f60"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "audit-host-key"), []byte(seed), 0o600))
	cfg, err := load(t, env(dir), nil)
	require.NoError(t, err)
	var buf bytes.Buffer
	require.NoError(t, cfg.WriteMaskedJSON(&buf))
	assert.Contains(t, buf.String(), `"audit_host_key_set": true`)
	assert.NotContains(t, buf.String(), seed)
}

func TestLoadReportsAnUnusableHostKeyWithTheOtherErrors(t *testing.T) {
	readable := filepath.Join(t.TempDir(), "host.key")
	require.NoError(t, os.WriteFile(readable, []byte("filesecret"), 0o644))
	for name, tc := range map[string]struct{ env, value, want string }{
		"cut short":     {"PROXIE_AUDIT_HOST_KEY", "9d61b19d", "PROXIE_AUDIT_HOST_KEY: audit: host key is invalid"},
		"readable file": {"PROXIE_AUDIT_HOST_KEY_FILE", readable, "($PROXIE_AUDIT_HOST_KEY_FILE): audit: host key file permissions must be 0600"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := load(t, map[string]string{"PROXIE_AUDIT_ENABLED": "true", tc.env: tc.value}, nil)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
			assert.Contains(t, err.Error(), "PROXIE_AUDIT_BACKEND_API_TOKEN: required")
			assert.NotContains(t, err.Error(), "9d61b19d")
		})
	}
}

func TestLoadAuditEnabledSkipsEnvTenants(t *testing.T) {
	cfg, err := load(t, map[string]string{
		"PROXIE_AUDIT_ENABLED":           "true",
		"PROXIE_AUDIT_BACKEND_URL":       "https://audit.example.com",
		"PROXIE_AUDIT_BACKEND_API_TOKEN": "ingest-key",
		"PROXIE_AUDIT_HOST_KEY":          "9d61b19deffd5a60ba844af492ec2cc44449c5697b326919703bac031cae7f60",
		"PROXIE_TENANT_STORE_URL":        "postgres://proxie:storesecret@db:5432/proxie",
		"PROXIE_API_KEY_ACME":            "acme-key",
	}, nil)
	require.NoError(t, err)

	assert.Empty(t, cfg.Tenants)
}

func TestLoadAuditDisabledIgnoresTenantStoreURL(t *testing.T) {
	cfg, err := load(t, map[string]string{
		"PROXIE_TENANT_STORE_URL": "postgres://proxie:storesecret@db:5432/proxie",
	}, nil)
	require.NoError(t, err)

	assert.False(t, cfg.Audit.Enabled)
	assert.Equal(t, []string{"acme-key"}, cfg.Tenants["acme"].Keys)
}

func TestLoadRejectsAuditBackendAPITokenThatIsTheAdminToken(t *testing.T) {
	_, err := load(t, map[string]string{
		"PROXIE_AUDIT_ENABLED":           "true",
		"PROXIE_AUDIT_BACKEND_URL":       "https://audit.example.com",
		"PROXIE_AUDIT_BACKEND_API_TOKEN": "admin-token",
		"PROXIE_AUDIT_HOST_KEY":          "9d61b19deffd5a60ba844af492ec2cc44449c5697b326919703bac031cae7f60",
		"PROXIE_TENANT_STORE_URL":        "postgres://proxie:storesecret@db:5432/proxie",
	}, nil)
	require.Error(t, err)

	assert.Contains(t, err.Error(), "PROXIE_AUDIT_BACKEND_API_TOKEN: must not be the admin token")
	assert.NotContains(t, err.Error(), "admin-token")
}

func TestLoadAuditDisabledIgnoresMissingIdentitySettings(t *testing.T) {
	cfg, err := load(t, nil, nil)
	require.NoError(t, err)

	assert.False(t, cfg.Audit.Enabled)
}

func TestLoadInvalidURLErrorHidesPassword(t *testing.T) {
	_, err := load(t, map[string]string{"PROXIE_CACHE_ENABLED": "true", "PROXIE_REDIS_URL": "redis://:s3cret@host:bad port"}, nil)
	require.Error(t, err)

	assert.NotContains(t, err.Error(), "s3cret")
}

func TestLoadKeyHeadersSetButEmptyMeansNone(t *testing.T) {
	cfg, err := load(t, map[string]string{"PROXIE_KEY_HEADERS": ""}, nil)
	require.NoError(t, err)

	assert.Empty(t, cfg.KeyHeaders)
	assert.NotNil(t, cfg.KeyHeaders)
}

func TestLoadDoesNotShareDefaultKeyHeaders(t *testing.T) {
	cfg, err := load(t, nil, nil)
	require.NoError(t, err)
	cfg.KeyHeaders[0] = "changed"

	assert.Equal(t, "content-type", config.DefaultKeyHeaders[0])
}

func TestConfigLogValueMasksSecrets(t *testing.T) {
	cfg, err := load(t, map[string]string{
		"PROXIE_UPSTREAM_URL":            "https://user:upstreamsecret@api.example.com/v1?key=querysecret",
		"PROXIE_REDIS_URL":               "redis://user:urlsecret@cache:6379",
		"PROXIE_REDIS_PASSWORD":          "envsecret",
		"PROXIE_API_KEY_ACME":            "keysecret1,keysecret2",
		"PROXIE_ADMIN_API_TOKEN":         "admintokensecret",
		"PROXIE_AUDIT_BACKEND_URL":       "https://user:auditurlsecret@audit.example.com/v1?key=auditquery",
		"PROXIE_AUDIT_BACKEND_API_TOKEN": "ingestsecret",
		"PROXIE_AUDIT_HOST_KEY":          "hostkeysecret9d61b19deffd5a60ba844af492ec2cc44449c5697b326919703bac031cae7f60",
	}, nil)
	require.NoError(t, err)

	var buf bytes.Buffer
	slog.New(slog.NewJSONHandler(&buf, nil)).Info("config", "config", cfg)

	for _, secret := range []string{"upstreamsecret", "querysecret", "urlsecret", "envsecret", "keysecret", "admintokensecret", "auditurlsecret", "auditquery", "ingestsecret", "hostkeysecret"} {
		assert.NotContains(t, buf.String(), secret)
	}
	assert.Contains(t, buf.String(), "api.example.com/v1")
	assert.Contains(t, buf.String(), `"redis_password_set":true`)
	assert.Contains(t, buf.String(), `"admin_api_token_set":true`)
	assert.Contains(t, buf.String(), `"cache_enabled":true`)
	assert.Contains(t, buf.String(), `"audit_backend_api_token_set":true`)
	assert.Contains(t, buf.String(), `"audit_host_key_set":true`)
	assert.Contains(t, buf.String(), "audit.example.com")
	assert.Contains(t, buf.String(), `"tenants":{"acme":{"keys":2,`)
	assert.Contains(t, buf.String(), "cache:6379")
}

func TestWriteMaskedJSONHidesSecrets(t *testing.T) {
	cfg, err := load(t, map[string]string{
		"PROXIE_UPSTREAM_URL":            "https://user:upstreamsecret@api.example.com/v1?key=querysecret",
		"PROXIE_REDIS_URL":               "redis://user:urlsecret@cache:6379",
		"PROXIE_REDIS_PASSWORD":          "envsecret",
		"PROXIE_API_KEY_ACME":            "keysecret1,keysecret2",
		"PROXIE_ADMIN_API_TOKEN":         "admintokensecret",
		"PROXIE_AUDIT_BACKEND_URL":       "https://user:auditurlsecret@audit.example.com/v1?key=auditquery",
		"PROXIE_AUDIT_BACKEND_API_TOKEN": "ingestsecret",
		"PROXIE_AUDIT_HOST_KEY":          "hostkeysecret9d61b19deffd5a60ba844af492ec2cc44449c5697b326919703bac031cae7f60",
	}, nil)
	require.NoError(t, err)

	var buf bytes.Buffer
	require.NoError(t, cfg.WriteMaskedJSON(&buf))

	for _, secret := range []string{"upstreamsecret", "querysecret", "urlsecret", "envsecret", "keysecret", "admintokensecret", "auditurlsecret", "auditquery", "ingestsecret", "hostkeysecret"} {
		assert.NotContains(t, buf.String(), secret)
	}
	var got map[string]any
	require.NoError(t, json.Unmarshal(buf.Bytes(), &got))
	assert.Equal(t, "1h0m0s", got["cache_ttl"])
	assert.True(t, got["cache_enabled"].(bool))
	assert.True(t, got["redis_password_set"].(bool))
	assert.True(t, got["admin_api_token_set"].(bool))
	assert.InDelta(t, 10485760, got["max_request_bytes"], 0)
	tenants, ok := got["tenants"].(map[string]any)
	require.True(t, ok)
	acme, ok := tenants["acme"].(map[string]any)
	require.True(t, ok)
	assert.InDelta(t, 2, acme["keys"], 0)
	assert.Contains(t, acme["upstream_url"], "api.example.com/v1")
	assert.NotContains(t, acme["upstream_url"], "querysecret")
}

func TestLoadRequiresAdminToken(t *testing.T) {
	for _, token := range []string{"", "  "} {
		_, err := load(t, map[string]string{"PROXIE_ADMIN_API_TOKEN": token}, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "PROXIE_ADMIN_API_TOKEN: required")
	}
}

func TestLoadRejectsAdminTokenThatIsATenantKey(t *testing.T) {
	_, err := load(t, map[string]string{"PROXIE_ADMIN_API_TOKEN": "acme-key"}, nil)
	require.Error(t, err)

	assert.Contains(t, err.Error(), `PROXIE_ADMIN_API_TOKEN: must not be a key of tenant "acme"`)
	assert.NotContains(t, err.Error(), "acme-key")
}

func TestConfigLogValueShowsReadableDurations(t *testing.T) {
	cfg, err := load(t, nil, nil)
	require.NoError(t, err)

	var buf bytes.Buffer
	slog.New(slog.NewJSONHandler(&buf, nil)).Info("config", "config", cfg)

	assert.Contains(t, buf.String(), `"cache_ttl":"1h0m0s"`)
	assert.Contains(t, buf.String(), `"redis_timeout":"200ms"`)
}

func TestLoadTenants(t *testing.T) {
	cfg, err := load(t, map[string]string{
		"PROXIE_API_KEY_ACME":            " key-1 , key-2 ,,",
		"PROXIE_API_KEY_Big-Corp_2":      "big-key",
		"PROXIE_UPSTREAM_URL_BIG-CORP_2": "http://vllm.internal:8000/v1",
	}, nil)
	require.NoError(t, err)

	assert.Equal(t, map[string]config.Tenant{
		"acme": {
			Name:        "acme",
			Keys:        []string{"key-1", "key-2"},
			UpstreamURL: mustURL(t, "https://api.example.com"),
		},
		"big-corp_2": {
			Name:        "big-corp_2",
			Keys:        []string{"big-key"},
			UpstreamURL: mustURL(t, "http://vllm.internal:8000/v1"),
		},
	}, cfg.Tenants)
}

func TestLoadDefaultUpstreamOptionalWhenEveryTenantHasOne(t *testing.T) {
	cfg, err := load(t, map[string]string{
		"PROXIE_UPSTREAM_URL_ACME": "https://api.anthropic.com",
	}, []string{"PROXIE_UPSTREAM_URL"})
	require.NoError(t, err)

	assert.Equal(t, "https://api.anthropic.com", cfg.Tenants["acme"].UpstreamURL.String())
}

func TestLoadAllowsTenantWithoutUpstream(t *testing.T) {
	cfg, err := load(t, nil, []string{"PROXIE_UPSTREAM_URL"})
	require.NoError(t, err)

	assert.Nil(t, cfg.Tenants["acme"].UpstreamURL)
}

func TestLoadRejectsInvalidTenants(t *testing.T) {
	tests := map[string]struct {
		vars  map[string]string
		unset []string
		want  string
	}{
		"no tenant": {
			unset: []string{"PROXIE_API_KEY_ACME"},
			want:  "PROXIE_API_KEY_<TENANT>: at least one tenant required",
		},
		"empty key list": {
			vars: map[string]string{"PROXIE_API_KEY_ACME": " , "},
			want: "PROXIE_API_KEY_ACME: must hold at least one key",
		},
		"invalid tenant name": {
			vars: map[string]string{"PROXIE_API_KEY_AC.ME": "k"},
			want: "PROXIE_API_KEY_AC.ME: tenant name may only contain",
		},
		"empty tenant name": {
			vars: map[string]string{"PROXIE_API_KEY_": "k"},
			want: "PROXIE_API_KEY_: tenant name may only contain",
		},
		"same tenant in different case": {
			vars: map[string]string{"PROXIE_API_KEY_acme": "other-key"},
			want: "PROXIE_API_KEY_acme: same tenant as PROXIE_API_KEY_ACME",
		},
		"key shared between tenants": {
			vars: map[string]string{"PROXIE_API_KEY_BETA": "acme-key"},
			want: `PROXIE_API_KEY_BETA: a key is also used by tenant "acme"`,
		},
		"upstream for unknown tenant": {
			vars: map[string]string{"PROXIE_UPSTREAM_URL_ACEM": "https://api.example.com"},
			want: `PROXIE_UPSTREAM_URL_ACEM: no PROXIE_API_KEY_<TENANT> variable for tenant "acem"`,
		},
		"same upstream tenant in different case": {
			vars: map[string]string{
				"PROXIE_UPSTREAM_URL_ACME": "https://a.example.com",
				"PROXIE_UPSTREAM_URL_acme": "https://b.example.com",
			},
			want: "PROXIE_UPSTREAM_URL_acme: same tenant as PROXIE_UPSTREAM_URL_ACME",
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := load(t, tt.vars, tt.unset)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.want)
		})
	}
}

func TestLoadSharedKeyErrorHidesKey(t *testing.T) {
	_, err := load(t, map[string]string{"PROXIE_API_KEY_BETA": "acme-key"}, nil)
	require.Error(t, err)

	assert.NotContains(t, err.Error(), "acme-key")
}

func TestLoadInvalidDefaultUpstreamIsNotReportedAsMissing(t *testing.T) {
	_, err := load(t, map[string]string{"PROXIE_UPSTREAM_URL": "ftp://example.com"}, nil)
	require.Error(t, err)

	assert.Contains(t, err.Error(), "--upstream-url ($PROXIE_UPSTREAM_URL): must be an absolute")
	assert.NotContains(t, err.Error(), "is not set")
}

func TestLoadFlagsOverrideEnv(t *testing.T) {
	cfg, err := load(t, map[string]string{"PROXIE_ADDR": ":8081", "PROXIE_LOG_FORMAT": "text"}, nil,
		"--addr", ":9000", "--cache-ttl", "5m", "--log-format", "json", "--key-headers", "X-A,x-b")
	require.NoError(t, err)

	assert.Equal(t, ":9000", cfg.Addr)
	assert.Equal(t, 5*time.Minute, cfg.CacheTTL)
	assert.Equal(t, "json", cfg.Log.Format)
	assert.Equal(t, []string{"x-a", "x-b"}, cfg.KeyHeaders)
}

func TestLoadFromFlagsOnly(t *testing.T) {
	cfg, err := load(t, map[string]string{"PROXIE_CACHE_ENABLED": "true"}, []string{"PROXIE_UPSTREAM_URL", "PROXIE_REDIS_URL"},
		"--upstream-url", "https://flag.example.com", "--redis-url", "redis://flag:6379")
	require.NoError(t, err)

	assert.Equal(t, "https://flag.example.com", cfg.Tenants["acme"].UpstreamURL.String())
	assert.Equal(t, "redis://flag:6379", cfg.RedisURL.String())
}

func TestLoadParseErrorNamesEnvVar(t *testing.T) {
	_, err := load(t, map[string]string{"PROXIE_CACHE_TTL": "soon"}, nil)
	require.Error(t, err)

	assert.Contains(t, err.Error(), "PROXIE_CACHE_TTL")
}

func TestLoadInvalidURLFlagHidesPassword(t *testing.T) {
	_, err := load(t, map[string]string{"PROXIE_CACHE_ENABLED": "true"}, nil, "--redis-url", "redis://:s3cret@host:bad port")
	require.Error(t, err)

	assert.Contains(t, err.Error(), "--redis-url ($PROXIE_REDIS_URL): not a valid URL")
	assert.NotContains(t, err.Error(), "s3cret")
}

// Proxie keys must never be settable on the command line: argv shows up in
// the process list. Guard against a future flag or env-backed field for them.
func TestAPIKeysAreNotFlags(t *testing.T) {
	var cfg config.Config
	parser, err := kong.New(&cfg)
	require.NoError(t, err)

	for _, group := range parser.Model.AllFlags(false) {
		for _, f := range group {
			assert.NotContains(t, strings.ToLower(f.Name), "api-key", "flag --%s", f.Name)
			for _, env := range f.Envs {
				assert.False(t, strings.HasPrefix(env, "PROXIE_API_KEY"), "flag --%s reads $%s", f.Name, env)
				assert.NotEqual(t, "PROXIE_AUDIT_BACKEND_API_TOKEN", env, "flag --%s", f.Name)
				assert.NotEqual(t, "PROXIE_AUDIT_HOST_KEY", env, "flag --%s", f.Name)
				assert.NotEqual(t, "PROXIE_AUDIT_REGISTER_TOKEN", env, "flag --%s", f.Name)
			}
		}
	}
}
