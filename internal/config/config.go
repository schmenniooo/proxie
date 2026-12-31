// Package config holds the proxie configuration.
//
// Config doubles as the Kong flag set of the CLI: every setting is a flag
// that falls back to its PROXIE_* environment variable and then to its
// default (see the struct tags). Kong only parses the values; Complete then
// loads the tenants and validates everything, reporting all problems at once.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/alecthomas/kong"
	"github.com/schmenniooo/proxie/internal/audit"
)

// DefaultKeyHeaders is the header allow-list used for the cache key when
// PROXIE_KEY_HEADERS is unset. It must match the default tag of KeyHeaders.
var DefaultKeyHeaders = []string{"content-type", "anthropic-version", "anthropic-beta"}

const (
	apiKeyPrefix      = "PROXIE_API_KEY_"
	upstreamURLPrefix = "PROXIE_UPSTREAM_URL_"
)

// tenantName is the allowed form of a tenant suffix in env var names.
var tenantName = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// Config is the complete proxie configuration.
//
// Tenants are not flags: their env var names carry the tenant name, and keys
// on a command line would be visible in the process list.
type Config struct {
	UpstreamURL   URL    `name:"upstream-url" env:"PROXIE_UPSTREAM_URL" placeholder:"URL" help:"Default upstream base URL for tenants without their own PROXIE_UPSTREAM_URL_<TENANT>. When set, it overrides the built-in provider hosts. Optional: without it, /v1/openai, /v1/anthropic and /v1/gemini use those hosts."`
	RedisURL      URL    `name:"redis-url" env:"PROXIE_REDIS_URL" placeholder:"URL" help:"Redis URL (rediss:// for TLS). Required when the cache is enabled."`
	RedisPassword string `name:"redis-password" env:"PROXIE_REDIS_PASSWORD" placeholder:"PASSWORD" help:"Redis password. Prefer the env var, flags show up in the process list. Ignored when the cache is disabled."`

	CacheEnabled bool          `name:"cache-enabled" env:"PROXIE_CACHE_ENABLED" default:"true" help:"Store complete responses in Redis. On by default; set false to run without Redis."`
	CacheTTL     time.Duration `name:"cache-ttl" env:"PROXIE_CACHE_TTL" default:"1h" help:"Entry lifetime. Ignored when the cache is disabled."`
	IgnoreFields []string      `name:"ignore-fields" env:"PROXIE_IGNORE_FIELDS" placeholder:"FIELD" help:"Body fields excluded from the cache key."`
	KeyHeaders   []string      `name:"key-headers" env:"PROXIE_KEY_HEADERS" default:"content-type,anthropic-version,anthropic-beta" placeholder:"HEADER" help:"Header allow-list for the cache key. Set but empty means no headers."`

	MaxRequestBytes int64 `name:"max-request-bytes" env:"PROXIE_MAX_REQUEST_BYTES" default:"10485760" help:"Max request body."`
	MaxEntryBytes   int64 `name:"max-entry-bytes" env:"PROXIE_MAX_ENTRY_BYTES" default:"10485760" help:"Max stored response. Ignored when the cache is disabled."`

	Addr      string `name:"addr" env:"PROXIE_ADDR" default:":8080" placeholder:"HOST:PORT" help:"Proxy listen address."`
	AdminAddr string `name:"admin-addr" env:"PROXIE_ADMIN_ADDR" default:":9090" placeholder:"HOST:PORT" help:"Admin listen address (/healthz, /readyz, /metrics, /config, /tenants). Requires PROXIE_ADMIN_API_TOKEN; do not expose it publicly."`

	// TenantStoreURL is the dedicated Postgres database of organisations and
	// caller apps. Required when audit is enabled. Unused when audit is off.
	TenantStoreURL URL `name:"tenant-store-url" env:"PROXIE_TENANT_STORE_URL" placeholder:"URL" help:"Postgres URL of the read-only caller directory, including username and password. Required when audit is enabled."`

	// AdminAPIToken is the credential for the admin listener
	// (PROXIE_ADMIN_API_TOKEN). It is not a tenant key: it authorizes every
	// admin endpoint. Env only, so it never appears on the command line.
	AdminAPIToken string `kong:"-"`

	UpstreamTimeout        time.Duration `name:"upstream-timeout" env:"PROXIE_UPSTREAM_TIMEOUT" default:"120s" help:"Upstream, non-streaming, total."`
	StreamFirstByteTimeout time.Duration `name:"stream-first-byte-timeout" env:"PROXIE_STREAM_FIRST_BYTE_TIMEOUT" default:"30s" help:"Upstream, streaming, time to first piece."`
	StreamIdleTimeout      time.Duration `name:"stream-idle-timeout" env:"PROXIE_STREAM_IDLE_TIMEOUT" default:"30s" help:"Upstream, streaming, max silence between pieces."`
	RedisTimeout           time.Duration `name:"redis-timeout" env:"PROXIE_REDIS_TIMEOUT" default:"200ms" help:"Redis operation. Ignored when the cache is disabled."`
	ShutdownTimeout        time.Duration `name:"shutdown-timeout" env:"PROXIE_SHUTDOWN_TIMEOUT" default:"25s" help:"Time in-flight requests get to finish on SIGINT/SIGTERM."`

	Log Log `embed:"" prefix:"log-" group:"Logging"`

	Audit Audit `embed:"" prefix:"audit-" group:"Audit"`

	// Tenants maps the lowercased tenant name to its settings. Complete
	// fills it from the PROXIE_API_KEY_<TENANT> variables when audit is
	// off. When audit is on, Complete leaves it empty and callers come
	// from the tenant store.
	Tenants map[string]Tenant `kong:"-"`
}

// Log configures logging.
type Log struct {
	Level  slog.Level `name:"level" env:"PROXIE_LOG_LEVEL" default:"info" help:"debug, info, warn or error."`
	Format string     `name:"format" env:"PROXIE_LOG_FORMAT" default:"json" help:"json or text."`

	// File is an optional log file path. Logs always go to stdout as well.
	File           string `name:"file" env:"PROXIE_LOG_FILE" placeholder:"PATH" help:"Optional log file, written in addition to stdout."`
	FileMaxMB      int    `name:"file-max-mb" env:"PROXIE_LOG_FILE_MAX_MB" default:"100" help:"Rotate the log file at this size."`
	FileMaxBackups int    `name:"file-max-backups" env:"PROXIE_LOG_FILE_MAX_BACKUPS" default:"5" help:"Rotated log files to keep (0 keeps all)."`
	FileMaxAgeDays int    `name:"file-max-age-days" env:"PROXIE_LOG_FILE_MAX_AGE_DAYS" default:"14" help:"Delete rotated log files older than this (0 keeps them)."`
}

// Audit configures the audit events and the backend they are sent to.
type Audit struct {
	// Enabled turns on the audit backend settings and the Postgres
	// caller directory. When false, the other settings here and
	// Config.TenantStoreURL may stay unset, and callers come from the environment.
	Enabled bool `name:"enabled" env:"PROXIE_AUDIT_ENABLED" default:"false" help:"Require the audit backend URL, its API token and tenant store URL."`

	// BackendURL is the ingest endpoint of the audit backend.
	BackendURL URL `name:"backend-url" env:"PROXIE_AUDIT_BACKEND_URL" placeholder:"URL" help:"Audit backend base URL (http/https). Required when audit is enabled."`

	// BackendAPIToken authenticates this process to the audit backend.
	// Env only, so it never appears on the command line.
	BackendAPIToken string `kong:"-"`

	// HostKeyFile is the path of the Ed25519 host private key.
	// The file must be mode 0600. The key itself is never logged.
	HostKeyFile string `name:"host-key-file" env:"PROXIE_AUDIT_HOST_KEY_FILE" placeholder:"PATH" help:"File holding the Ed25519 audit host private key (mode 0600). Required when audit is enabled unless PROXIE_AUDIT_HOST_KEY or the systemd credential audit-host-key is set."`

	// HostKey is the Ed25519 host private key (hex seed, hex key,
	// base64 or PEM). Env only, so it never appears on the command line.
	HostKey string `kong:"-"`

	// HostKeyCredential is set when the host key comes from the systemd
	// credential audit-host-key instead of the two settings above.
	HostKeyCredential bool `kong:"-"`

	// RegisterToken is an optional one-time token for host key
	// registration. Env only.
	RegisterToken string `kong:"-"`

	// BufferSize is the ring buffer capacity. Overflow drops the
	// oldest event and records a gap instead of blocking.
	BufferSize int `name:"buffer-size" env:"PROXIE_AUDIT_BUFFER_SIZE" default:"1024" help:"Audit ring buffer capacity. Overflow drops events and records a gap."`

	// BatchSize is how many events one signed batch holds.
	BatchSize int `name:"batch-size" env:"PROXIE_AUDIT_BATCH_SIZE" default:"32" help:"Max events in one signed audit batch."`

	// HeartbeatInterval is how often a signed heartbeat is sent.
	HeartbeatInterval time.Duration `name:"heartbeat-interval" env:"PROXIE_AUDIT_HEARTBEAT_INTERVAL" default:"15s" help:"Interval between signed audit heartbeats."`
}

// Tenant is one caller of proxie, identified by its proxie keys.
type Tenant struct {
	Name string
	// OrganisationID and CallerAppID are set for store callers. Empty for
	// environment tenants, whose Name is both identity fields.
	OrganisationID string
	CallerAppID    string
	// Keys are the accepted proxie keys. Several allow key rotation.
	Keys []string
	// UpstreamURL is the optional custom upstream. When set, every proxied
	// request goes there after the path prefix is stripped. When unset,
	// /v1/openai, /v1/anthropic and /v1/gemini use the built-in provider
	// hosts, and /v1/upstream has no destination.
	UpstreamURL *url.URL
}

// URL is a URL setting. Decoding never fails, so Kong never repeats the value
// (which may hold a password) in an error message; Complete reports invalid
// URLs instead. A nil URL means unset.
type URL struct {
	*url.URL

	invalid bool
}

// Decode implements kong.MapperValue.
func (u *URL) Decode(ctx *kong.DecodeContext) error {
	var raw string
	if err := ctx.Scan.PopValueInto("url", &raw); err != nil {
		return err
	}
	*u = parseURL(raw)
	return nil
}

func parseURL(raw string) URL {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return URL{}
	}
	u, err := url.Parse(raw)
	if err != nil {
		return URL{invalid: true}
	}
	return URL{URL: u}
}

// LogValue renders the tenant for logging without its keys.
func (t Tenant) LogValue() slog.Value {
	return slog.GroupValue(
		slog.Int("keys", len(t.Keys)),
		slog.String("upstream_url", redactURL(t.UpstreamURL)),
	)
}

// LogValue renders the config for logging with secrets masked.
func (c Config) LogValue() slog.Value {
	tenants := make([]slog.Attr, 0, len(c.Tenants))
	for _, name := range slices.Sorted(maps.Keys(c.Tenants)) {
		tenants = append(tenants, slog.Any(name, c.Tenants[name]))
	}
	return slog.GroupValue(
		slog.Attr{Key: "tenants", Value: slog.GroupValue(tenants...)},
		slog.String("redis_url", redactURL(c.RedisURL.URL)),
		slog.Bool("redis_password_set", c.RedisPassword != ""),
		slog.Bool("cache_enabled", c.CacheEnabled),
		slog.String("cache_ttl", c.CacheTTL.String()),
		slog.Any("ignore_fields", c.IgnoreFields),
		slog.Any("key_headers", c.KeyHeaders),
		slog.Int64("max_request_bytes", c.MaxRequestBytes),
		slog.Int64("max_entry_bytes", c.MaxEntryBytes),
		slog.String("addr", c.Addr),
		slog.String("admin_addr", c.AdminAddr),
		slog.String("tenant_store_url", redactURL(c.TenantStoreURL.URL)),
		slog.Bool("admin_api_token_set", c.AdminAPIToken != ""),
		slog.Bool("audit_enabled", c.Audit.Enabled),
		slog.String("audit_backend_url", redactURL(c.Audit.BackendURL.URL)),
		slog.Bool("audit_backend_api_token_set", c.Audit.BackendAPIToken != ""),
		slog.String("audit_host_key_file", c.Audit.HostKeyFile),
		slog.Bool("audit_host_key_set", c.Audit.HostKey != "" || c.Audit.HostKeyFile != "" || c.Audit.HostKeyCredential),
		slog.Bool("audit_register_token_set", c.Audit.RegisterToken != ""),
		slog.Int("audit_buffer_size", c.Audit.BufferSize),
		slog.Int("audit_batch_size", c.Audit.BatchSize),
		slog.String("audit_heartbeat_interval", c.Audit.HeartbeatInterval.String()),
		slog.String("upstream_timeout", c.UpstreamTimeout.String()),
		slog.String("stream_first_byte_timeout", c.StreamFirstByteTimeout.String()),
		slog.String("stream_idle_timeout", c.StreamIdleTimeout.String()),
		slog.String("redis_timeout", c.RedisTimeout.String()),
		slog.String("shutdown_timeout", c.ShutdownTimeout.String()),
		slog.String("log_level", c.Log.Level.String()),
		slog.String("log_format", c.Log.Format),
		slog.String("log_file", c.Log.File),
	)
}

// WriteMaskedJSON writes the resolved config as indented JSON with secrets
// masked, the same document `proxie config --json` and GET /config serve.
func (c Config) WriteMaskedJSON(w io.Writer) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(slogToJSON(c.LogValue()))
}

// slogToJSON converts v into values encoding/json can marshal.
func slogToJSON(v slog.Value) any {
	v = v.Resolve()
	switch v.Kind() {
	case slog.KindGroup:
		m := map[string]any{}
		for _, a := range v.Group() {
			m[a.Key] = slogToJSON(a.Value)
		}
		return m
	case slog.KindBool, slog.KindInt64, slog.KindUint64, slog.KindFloat64, slog.KindAny:
		return v.Any()
	default:
		return v.String()
	}
}

// RedactURL masks the password and drops the query and fragment, which can
// carry credentials (for example ?key=). It returns "" for nil.
func RedactURL(u *url.URL) string { return redactURL(u) }

func redactURL(u *url.URL) string {
	if u == nil {
		return ""
	}
	safe := *u
	safe.RawQuery = ""
	safe.Fragment = ""
	return safe.Redacted()
}

// Complete loads the tenants from environ, which is normally os.Environ()
// (KEY=value entries), normalizes the lists and validates every setting. All
// invalid or missing settings are reported together.
func (c *Config) Complete(environ []string) error {
	vars := make(map[string]string, len(environ))
	for _, kv := range environ {
		if k, v, ok := strings.Cut(kv, "="); ok {
			vars[k] = v
		}
	}
	v := &validator{vars: vars}

	if c.Audit.Enabled {
		c.Tenants = map[string]Tenant{}
		v.requiredWhenAudit("TenantStoreURL", c.TenantStoreURL, "postgres", "postgresql")
	} else {
		c.Tenants = v.tenants(c.UpstreamURL)
	}
	v.adminToken(c)
	v.audit(c)
	if c.CacheEnabled {
		v.requiredURL("RedisURL", c.RedisURL, "redis", "rediss")
	}

	c.IgnoreFields = cleanList(c.IgnoreFields, false)
	c.KeyHeaders = cleanList(c.KeyHeaders, true)

	durations := map[string]time.Duration{
		"UpstreamTimeout":         c.UpstreamTimeout,
		"StreamFirstByteTimeout":  c.StreamFirstByteTimeout,
		"StreamIdleTimeout":       c.StreamIdleTimeout,
		"ShutdownTimeout":         c.ShutdownTimeout,
		"Audit.HeartbeatInterval": c.Audit.HeartbeatInterval,
	}
	if c.CacheEnabled {
		durations["CacheTTL"] = c.CacheTTL
		durations["RedisTimeout"] = c.RedisTimeout
	}
	for field, d := range durations {
		if d <= 0 {
			v.fail(label(field), "must be a positive duration like 30s, got %s", d)
		}
	}
	v.minimum("MaxRequestBytes", c.MaxRequestBytes, 1)
	v.minimum("Audit.BufferSize", int64(c.Audit.BufferSize), 1)
	v.minimum("Audit.BatchSize", int64(c.Audit.BatchSize), 1)
	if c.CacheEnabled {
		v.minimum("MaxEntryBytes", c.MaxEntryBytes, 1)
	}
	v.addr("Addr", c.Addr)
	v.addr("AdminAddr", c.AdminAddr)
	if !c.Audit.Enabled && (c.TenantStoreURL.URL != nil || c.TenantStoreURL.invalid) {
		v.checkURL(label("TenantStoreURL"), c.TenantStoreURL, "postgres", "postgresql")
	}

	c.Log.Format = strings.ToLower(strings.TrimSpace(c.Log.Format))
	if c.Log.Format != "json" && c.Log.Format != "text" {
		v.fail(label("Log.Format"), "must be json or text, got %q", c.Log.Format)
	}
	c.Log.File = strings.TrimSpace(c.Log.File)
	v.minimum("Log.FileMaxMB", int64(c.Log.FileMaxMB), 1)
	v.minimum("Log.FileMaxBackups", int64(c.Log.FileMaxBackups), 0)
	v.minimum("Log.FileMaxAgeDays", int64(c.Log.FileMaxAgeDays), 0)

	// Sorted, so the message does not depend on map iteration order.
	slices.SortFunc(v.errs, func(a, b error) int { return strings.Compare(a.Error(), b.Error()) })
	return errors.Join(v.errs...)
}

// label names a setting in error messages by its flag and env var, for
// example "--cache-ttl ($PROXIE_CACHE_TTL)". field is a Config field name,
// with "Log." for the nested logging fields.
func label(field string) string {
	t, prefix := reflect.TypeFor[Config](), ""
	if name, ok := strings.CutPrefix(field, "Log."); ok {
		t, prefix, field = reflect.TypeFor[Log](), "log-", name
	} else if name, ok := strings.CutPrefix(field, "Audit."); ok {
		t, prefix, field = reflect.TypeFor[Audit](), "audit-", name
	}
	f, ok := t.FieldByName(field)
	if !ok {
		panic("config: no field " + field)
	}
	return fmt.Sprintf("--%s%s ($%s)", prefix, f.Tag.Get("name"), f.Tag.Get("env"))
}

// validator collects every error instead of stopping at the first one.
type validator struct {
	vars map[string]string
	errs []error
}

func (v *validator) fail(name, format string, args ...any) {
	v.errs = append(v.errs, fmt.Errorf("%s: %s", name, fmt.Sprintf(format, args...)))
}

func (v *validator) minimum(field string, n, minimum int64) {
	if n < minimum {
		v.fail(label(field), "must be an integer >= %d, got %d", minimum, n)
	}
}

func (v *validator) addr(field, addr string) {
	if _, _, err := net.SplitHostPort(addr); err != nil {
		v.fail(label(field), "must be host:port like :8080, got %q", addr)
	}
}

// requiredURL checks that the URL setting field is set and valid.
func (v *validator) requiredURL(field string, u URL, schemes ...string) {
	if u.URL == nil && !u.invalid {
		v.fail(label(field), "required")
		return
	}
	v.checkURL(label(field), u, schemes...)
}

// requiredWhenAudit checks a URL that audit mode requires.
func (v *validator) requiredWhenAudit(field string, u URL, schemes ...string) {
	if u.URL == nil && !u.invalid {
		v.fail(label(field), "required when audit is enabled")
		return
	}
	v.checkURL(label(field), u, schemes...)
}

// checkURL checks a set URL. Messages never repeat the URL, which may hold
// a password.
func (v *validator) checkURL(name string, u URL, schemes ...string) bool {
	if u.invalid {
		v.fail(name, "not a valid URL")
		return false
	}
	if !slices.Contains(schemes, u.Scheme) || u.Host == "" {
		v.fail(name, "must be an absolute %s URL", strings.Join(schemes, " or "))
		return false
	}
	return true
}

// audit loads the audit settings. They are required together when audit is
// enabled, and Complete reports every missing or invalid one at once. The
// backend API token is environment only. Errors never repeat a key or a URL.
func (v *validator) audit(c *Config) {
	c.Audit.BackendAPIToken = strings.TrimSpace(v.vars["PROXIE_AUDIT_BACKEND_API_TOKEN"])
	c.Audit.HostKey = strings.TrimSpace(v.vars["PROXIE_AUDIT_HOST_KEY"])
	c.Audit.RegisterToken = strings.TrimSpace(v.vars["PROXIE_AUDIT_REGISTER_TOKEN"])
	c.Audit.HostKeyFile = strings.TrimSpace(c.Audit.HostKeyFile)
	if !c.Audit.Enabled {
		if c.Audit.BackendURL.URL != nil || c.Audit.BackendURL.invalid {
			v.checkURL(label("Audit.BackendURL"), c.Audit.BackendURL, "http", "https")
		}
		return
	}
	if c.Audit.BackendURL.URL == nil && !c.Audit.BackendURL.invalid {
		v.fail(label("Audit.BackendURL"), "required when audit is enabled")
	} else {
		v.checkURL(label("Audit.BackendURL"), c.Audit.BackendURL, "http", "https")
	}
	const token = "PROXIE_AUDIT_BACKEND_API_TOKEN"
	if c.Audit.BackendAPIToken == "" {
		v.fail(token, "required when audit is enabled")
	}
	if c.Audit.HostKey == "" && c.Audit.HostKeyFile == "" {
		c.Audit.HostKeyCredential = audit.HasHostKeyCredential(v.vars["CREDENTIALS_DIRECTORY"])
	}
	// Only a check: serve loads the key again. The errors never contain it.
	const hostKey = "PROXIE_AUDIT_HOST_KEY"
	switch {
	case c.Audit.HostKeyFile != "":
		if _, err := audit.LoadHostKey(c.Audit.HostKeyFile, ""); err != nil {
			v.fail(label("Audit.HostKeyFile"), "%v", err)
		}
	case c.Audit.HostKey != "":
		if _, err := audit.LoadHostKey("", c.Audit.HostKey); err != nil {
			v.fail(hostKey, "%v", err)
		}
	case c.Audit.HostKeyCredential:
		if _, err := audit.LoadHostKeyCredential(v.vars["CREDENTIALS_DIRECTORY"]); err != nil {
			v.fail("systemd credential audit-host-key", "%v", err)
		}
	default:
		v.fail(hostKey, "required when audit is enabled (or set --audit-host-key-file, or the systemd credential audit-host-key)")
	}
	if c.Audit.BackendAPIToken == "" {
		return
	}
	if c.Audit.BackendAPIToken == c.AdminAPIToken && c.AdminAPIToken != "" {
		v.fail(token, "must not be the admin token")
	}
	for _, tenant := range slices.Sorted(maps.Keys(c.Tenants)) {
		for _, key := range c.Tenants[tenant].Keys {
			if key == c.Audit.BackendAPIToken {
				v.fail(token, "must not be a key of tenant %q", tenant)
				return
			}
		}
	}
}

// adminToken loads PROXIE_ADMIN_API_TOKEN. It is required and must not
// equal a tenant key. The error never repeats the token.
func (v *validator) adminToken(c *Config) {
	const name = "PROXIE_ADMIN_API_TOKEN"
	c.AdminAPIToken = strings.TrimSpace(v.vars[name])
	if c.AdminAPIToken == "" {
		v.fail(name, "required")
		return
	}
	for _, tenant := range slices.Sorted(maps.Keys(c.Tenants)) {
		for _, key := range c.Tenants[tenant].Keys {
			if key == c.AdminAPIToken {
				v.fail(name, "must not be a key of tenant %q", tenant)
				return
			}
		}
	}
}

// tenants builds the tenants from the PROXIE_API_KEY_<TENANT> and
// PROXIE_UPSTREAM_URL_<TENANT> variables, with def as the default upstream.
func (v *validator) tenants(def URL) map[string]Tenant {
	tenants := map[string]Tenant{}
	keyVars := map[string]string{} // tenant -> its PROXIE_API_KEY_ variable
	owners := map[string]string{}  // key -> tenant, to reject shared keys
	urlVars := map[string]string{} // tenant -> its PROXIE_UPSTREAM_URL_ variable

	for _, name := range slices.Sorted(maps.Keys(v.vars)) {
		if suffix, ok := strings.CutPrefix(name, upstreamURLPrefix); ok {
			if tenant, ok := v.tenantSuffix(name, suffix); ok {
				if prev, dup := urlVars[tenant]; dup {
					v.fail(name, "same tenant as %s", prev)
					continue
				}
				urlVars[tenant] = name
			}
			continue
		}
		suffix, ok := strings.CutPrefix(name, apiKeyPrefix)
		if !ok {
			continue
		}
		tenant, ok := v.tenantSuffix(name, suffix)
		if !ok {
			continue
		}
		if prev, dup := keyVars[tenant]; dup {
			v.fail(name, "same tenant as %s", prev)
			continue
		}
		keyVars[tenant] = name

		keys := cleanList(strings.Split(v.vars[name], ","), false)
		if len(keys) == 0 {
			v.fail(name, "must hold at least one key")
			continue
		}
		for _, key := range keys {
			if owner, dup := owners[key]; dup {
				// Never repeat the key itself.
				v.fail(name, "a key is also used by tenant %q", owner)
				continue
			}
			owners[key] = tenant
		}
		tenants[tenant] = Tenant{Name: tenant, Keys: keys}
	}

	if len(keyVars) == 0 {
		v.fail(apiKeyPrefix+"<TENANT>", "at least one tenant required")
	}

	defName := label("UpstreamURL")
	defValid := def.URL != nil && v.checkURL(defName, def, "http", "https")
	for _, tenant := range slices.Sorted(maps.Keys(urlVars)) {
		if _, ok := keyVars[tenant]; !ok {
			v.fail(urlVars[tenant], "no %s<TENANT> variable for tenant %q", apiKeyPrefix, tenant)
		}
	}
	for _, tenant := range slices.Sorted(maps.Keys(tenants)) {
		t := tenants[tenant]
		switch name, ok := urlVars[tenant]; {
		case ok:
			u := parseURL(v.vars[name])
			if u.URL == nil && !u.invalid {
				v.fail(name, "must not be empty")
			} else if v.checkURL(name, u, "http", "https") {
				t.UpstreamURL = u.URL
			}
		case defValid:
			t.UpstreamURL = def.URL
		}
		tenants[tenant] = t
	}
	return tenants
}

// tenantSuffix validates the tenant part of an env var name and returns it
// lowercased.
func (v *validator) tenantSuffix(name, suffix string) (string, bool) {
	if !tenantName.MatchString(suffix) {
		v.fail(name, "tenant name may only contain letters, digits, - and _")
		return "", false
	}
	return strings.ToLower(suffix), true
}

// cleanList trims the items, optionally lowercases them and drops empty
// ones. It never returns nil.
func cleanList(items []string, lower bool) []string {
	out := []string{}
	for _, item := range items {
		item = strings.TrimSpace(item)
		if lower {
			item = strings.ToLower(item)
		}
		if item != "" {
			out = append(out, item)
		}
	}
	return out
}
