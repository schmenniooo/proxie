// Package doctor runs health checks on the proxie config and its
// dependencies, using the same code paths as the server.
package doctor

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/schmenniooo/proxie/internal/audit"
	"github.com/schmenniooo/proxie/internal/cache"
	"github.com/schmenniooo/proxie/internal/config"
	"github.com/schmenniooo/proxie/internal/logging"
	"github.com/schmenniooo/proxie/internal/tenants"
)

// upstreamTimeout bounds each upstream check (DNS, TLS and HTTP together).
const upstreamTimeout = 10 * time.Second

// auditTimeout bounds the audit backend check.
const auditTimeout = 5 * time.Second

// wantPolicy is the Redis eviction policy proxie needs (see docs/design.md).
const wantPolicy = "allkeys-lru"

// Outcomes of a check, in Result.Status.
const (
	Pass = "pass"
	Warn = "warn"
	Fail = "fail"
)

// Result is the outcome of one check. Detail never holds secrets, prompts,
// bodies or keys.
type Result struct {
	Check  string `json:"check"`
	Status string `json:"status"` // Pass, Warn or Fail
	Detail string `json:"detail,omitempty"`
}

// Run runs every check. loadErr is the error from completing cfg; when it is
// set, only the failed config check is returned, because the other checks
// need a valid config.
func Run(ctx context.Context, cfg config.Config, loadErr error) []Result {
	if loadErr != nil {
		return []Result{{Check: "config", Status: Fail, Detail: loadErr.Error()}}
	}
	results := []Result{{
		Check:  "config",
		Status: Pass,
		Detail: fmt.Sprintf("%d tenant(s)", len(cfg.Tenants)),
	}}
	if cfg.Log.File != "" {
		results = append(results, checkLogFile(cfg.Log))
	}
	stored, storeResult := checkTenantStore(ctx, cfg)
	if storeResult != nil {
		results = append(results, *storeResult)
	}
	if cfg.Audit.Enabled && cfg.Audit.BackendURL.URL != nil {
		results = append(results, checkAuditBackend(ctx, cfg.Audit))
	}
	if cfg.CacheEnabled {
		results = append(results, checkRedis(ctx, cfg)...)
	}
	merged := maps.Clone(cfg.Tenants)
	if merged == nil {
		merged = map[string]config.Tenant{}
	}
	for _, t := range stored {
		merged[t.Name] = t
	}
	results[0].Detail = fmt.Sprintf("%d tenant(s)", len(merged))
	for _, u := range upstreams(merged) {
		results = append(results, checkUpstream(ctx, u))
	}
	return results
}

func checkTenantStore(ctx context.Context, cfg config.Config) ([]config.Tenant, *Result) {
	if !cfg.Audit.Enabled || cfg.TenantStoreURL.URL == nil {
		return nil, nil
	}
	safe := config.RedactURL(cfg.TenantStoreURL.URL)
	r := Result{Check: "tenant store", Status: Pass, Detail: safe}
	store, err := tenants.OpenPostgres(ctx, cfg.TenantStoreURL.String())
	if err != nil {
		r.Status, r.Detail = Fail, "cannot open tenant store"
		return nil, &r
	}
	defer func() { _ = store.Close() }()
	recs, err := store.List(ctx)
	if err != nil {
		r.Status, r.Detail = Fail, "cannot read tenant store"
		return nil, &r
	}
	out := make([]config.Tenant, 0, len(recs))
	for _, rec := range recs {
		var u *url.URL
		if rec.UpstreamURL != "" {
			parsed, err := url.Parse(rec.UpstreamURL)
			if err != nil {
				r.Status, r.Detail = Fail, "stored tenant has an invalid upstream URL"
				return nil, &r
			}
			u = parsed
		}
		out = append(out, config.Tenant{Name: rec.CallerAppID, UpstreamURL: u})
	}
	r.Detail = fmt.Sprintf("%s (%d stored caller(s))", safe, len(out))
	return out, &r
}

// checkAuditBackend sends the audit backend a signed heartbeat, like GET /readyz
// does, so it proves the URL, the API token and the host key together. A
// backend that never saw the host key refuses it: only serve registers it.
func checkAuditBackend(ctx context.Context, cfg config.Audit) Result {
	r := Result{Check: "audit backend", Status: Fail}
	priv, err := audit.LoadHostKey(cfg.HostKeyFile, cfg.HostKey)
	if err != nil {
		r.Detail = err.Error()
		return r
	}
	signer, err := audit.NewSigner(priv)
	if err != nil {
		r.Detail = err.Error()
		return r
	}
	safe := config.RedactURL(cfg.BackendURL.URL)
	client := audit.NewClient(cfg.BackendURL.URL, cfg.BackendAPIToken, auditTimeout)
	start := time.Now()
	err = audit.CheckBackend(ctx, client, signer)
	switch {
	case err == nil:
		r.Status = Pass
		r.Detail = fmt.Sprintf("%s heartbeat accepted in %s", safe, roundDuration(time.Since(start)))
	case errors.Is(err, audit.ErrUnauthorized):
		r.Detail = safe + " is reachable, but it did not accept the API token or the host key. " +
			"If this host key is new, start proxie once to register it"
	default:
		r.Detail = fmt.Sprintf("%s: %v", safe, withoutURL(err))
	}
	return r
}

// withoutURL removes the URL that a *url.Error repeats, because it may hold a
// password or a key in its query.
func withoutURL(err error) error {
	if ue := (*url.Error)(nil); errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

// Failed reports whether any check failed.
func Failed(results []Result) bool {
	return slices.ContainsFunc(results, func(r Result) bool { return r.Status == Fail })
}

// WriteTable writes the results as a human-readable table.
func WriteTable(w io.Writer, results []Result) error {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "STATUS\tCHECK\tDETAIL")
	for _, r := range results {
		// Multi-line details (several config errors) get one row per line.
		for i, line := range strings.Split(r.Detail, "\n") {
			if i == 0 {
				_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\n", r.Status, r.Check, line)
			} else {
				_, _ = fmt.Fprintf(tw, "\t\t%s\n", line)
			}
		}
	}
	return tw.Flush()
}

// WriteJSON writes the results as a JSON array.
func WriteJSON(w io.Writer, results []Result) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(results)
}

// checkLogFile opens the log file the way the server does.
func checkLogFile(cfg config.Log) Result {
	r := Result{Check: "log file", Status: Pass, Detail: cfg.File + " is writable"}
	_, closer, err := logging.New(cfg, io.Discard)
	if err != nil {
		r.Status, r.Detail = Fail, err.Error()
		return r
	}
	_ = closer.Close()
	return r
}

// checkRedis pings Redis and checks its eviction policy.
func checkRedis(ctx context.Context, cfg config.Config) []Result {
	ping := Result{Check: "redis", Status: Pass}
	c, err := cache.NewRedis(cache.RedisOptions{
		URL:      cfg.RedisURL.URL,
		Password: cfg.RedisPassword,
		Timeout:  cfg.RedisTimeout,
	})
	if err != nil {
		ping.Status, ping.Detail = Fail, err.Error()
		return []Result{ping}
	}
	defer func() { _ = c.Close() }()

	start := time.Now()
	if err := c.Ping(ctx); err != nil {
		ping.Status, ping.Detail = Fail, fmt.Sprintf("%s: %v", config.RedactURL(cfg.RedisURL.URL), err)
		return []Result{ping}
	}
	ping.Detail = fmt.Sprintf("%s PING in %s", config.RedactURL(cfg.RedisURL.URL), roundDuration(time.Since(start)))

	policy := Result{Check: "redis maxmemory-policy", Status: Pass, Detail: wantPolicy}
	got, err := c.MaxMemoryPolicy(ctx)
	switch {
	case err != nil:
		policy.Status = Warn
		policy.Detail = fmt.Sprintf("cannot read it (managed Redis may block CONFIG), make sure it is %s: %v", wantPolicy, err)
	case got != wantPolicy:
		policy.Status = Warn
		policy.Detail = fmt.Sprintf("is %s, want %s so Redis evicts old entries when full", got, wantPolicy)
	}
	return []Result{ping, policy}
}

// upstreams returns the distinct upstream URLs of the tenants.
func upstreams(tenants map[string]config.Tenant) []*url.URL {
	seen := map[string]*url.URL{}
	for _, t := range tenants {
		if t.UpstreamURL != nil {
			seen[t.UpstreamURL.String()] = t.UpstreamURL
		}
	}
	urls := []*url.URL{}
	for _, k := range slices.Sorted(maps.Keys(seen)) {
		urls = append(urls, seen[k])
	}
	return urls
}

// checkUpstream resolves the upstream host, does a TLS handshake for https
// and sends an unauthenticated GET to the base URL. proxie holds no provider
// keys (callers send their own), so the check proves the upstream is
// reachable, not that a key works. Any HTTP response counts as a pass;
// 401 and 403 are the expected answer and are reported as such.
func checkUpstream(ctx context.Context, u *url.URL) Result {
	r := Result{Check: "upstream " + config.RedactURL(u), Status: Pass}
	ctx, cancel := context.WithTimeout(ctx, upstreamTimeout)
	defer cancel()

	host := u.Hostname()
	if _, err := net.DefaultResolver.LookupHost(ctx, host); err != nil {
		r.Status, r.Detail = Fail, "DNS: "+err.Error()
		return r
	}

	if u.Scheme == "https" {
		port := u.Port()
		if port == "" {
			port = "443"
		}
		d := &tls.Dialer{Config: &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}}
		conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(host, port))
		if err != nil {
			r.Status, r.Detail = Fail, "TLS: "+err.Error()
			return r
		}
		_ = conn.Close()
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		r.Status, r.Detail = Fail, "HTTP: invalid request"
		return r
	}
	client := &http.Client{
		// The status of the base URL itself is what matters.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	start := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		r.Status, r.Detail = Fail, "HTTP: "+withoutURL(err).Error()
		return r
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	_ = resp.Body.Close()
	r.Detail = fmt.Sprintf("HTTP %d in %s", resp.StatusCode, roundDuration(time.Since(start)))
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		r.Detail = "reachable, auth required: " + r.Detail
	}
	return r
}

func roundDuration(d time.Duration) time.Duration {
	if d < time.Millisecond {
		return d.Round(time.Microsecond)
	}
	return d.Round(100 * time.Microsecond)
}
