package tenants

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"

	"github.com/schmenniooo/proxie/internal/auth"
	"github.com/schmenniooo/proxie/internal/config"
)

// Info is one caller as the admin API lists it.
type Info struct {
	Name        string `json:"name"`
	Keys        int    `json:"keys"`
	UpstreamURL string `json:"upstream_url"`
	Source      string `json:"source"`
}

// Directory resolves callers from the environment or from the read-only
// store. Store mode ignores environment tenants.
type Directory struct {
	env             map[string]config.Tenant
	auth            *auth.Authenticator
	store           Store
	defaultUpstream *url.URL
}

// NewDirectory indexes env tenants when store is nil. When store is set,
// callers are read from the store on each request and env is ignored.
// Startup fails if the store cannot be listed. Errors never repeat a key.
func NewDirectory(ctx context.Context, env map[string]config.Tenant, store Store, defaultUpstream *url.URL) (*Directory, error) {
	d := &Directory{
		env:             maps.Clone(env),
		store:           store,
		defaultUpstream: defaultUpstream,
	}
	if store != nil {
		if _, err := store.List(ctx); err != nil {
			return nil, fmt.Errorf("load tenant store: %w", err)
		}
		return d, nil
	}
	if d.env == nil {
		d.env = map[string]config.Tenant{}
	}
	authenticator, err := auth.New(d.env)
	if err != nil {
		return nil, err
	}
	d.auth = authenticator
	return d, nil
}

// Resolve returns the caller that owns key. A missing or unknown key is
// not an error. A store failure is returned so auth can fail closed.
func (d *Directory) Resolve(ctx context.Context, key string) (config.Tenant, auth.Identity, bool, error) {
	if d == nil || key == "" {
		return config.Tenant{}, auth.Identity{}, false, nil
	}
	if d.store == nil {
		tenant, ok := d.auth.Lookup(key)
		if !ok {
			return config.Tenant{}, auth.Identity{}, false, nil
		}
		id, ok := d.auth.Identity(key)
		if !ok {
			return config.Tenant{}, auth.Identity{}, false, nil
		}
		return tenant, id, true, nil
	}

	rec, err := d.store.LookupHash(ctx, hashOf(key))
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return config.Tenant{}, auth.Identity{}, false, nil
		}
		return config.Tenant{}, auth.Identity{}, false, err
	}
	tenant, err := d.tenantFromRecord(rec)
	if err != nil {
		return config.Tenant{}, auth.Identity{}, false, err
	}
	return tenant, auth.Identity{TenantID: rec.OrganisationID, AgentID: rec.CallerAppID}, true, nil
}

// List returns the current callers. Environment mode uses the startup
// snapshot. Store mode reads Postgres.
func (d *Directory) List(ctx context.Context) ([]Info, error) {
	if d == nil {
		return nil, nil
	}
	if d.store == nil {
		out := make([]Info, 0, len(d.env))
		for _, name := range slices.Sorted(maps.Keys(d.env)) {
			t := d.env[name]
			out = append(out, Info{
				Name:        name,
				Keys:        len(t.Keys),
				UpstreamURL: config.RedactURL(t.UpstreamURL),
				Source:      "env",
			})
		}
		return out, nil
	}
	recs, err := d.store.List(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Info, 0, len(recs))
	for _, rec := range recs {
		u, _ := parseOptionalUpstream(rec.UpstreamURL)
		if u == nil {
			u = d.defaultUpstream
		}
		out = append(out, Info{
			Name:        rec.CallerAppID,
			Keys:        1,
			UpstreamURL: config.RedactURL(u),
			Source:      "store",
		})
	}
	slices.SortFunc(out, func(a, b Info) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

// Close closes the store, if any.
func (d *Directory) Close() error {
	if d == nil || d.store == nil {
		return nil
	}
	return d.store.Close()
}

func (d *Directory) tenantFromRecord(rec Record) (config.Tenant, error) {
	u, err := parseOptionalUpstream(rec.UpstreamURL)
	if err != nil {
		return config.Tenant{}, fmt.Errorf("stored caller %q has an invalid upstream URL", rec.CallerAppID)
	}
	if u == nil {
		u = d.defaultUpstream
	}
	return config.Tenant{
		Name:           rec.OrganisationID,
		OrganisationID: rec.OrganisationID,
		CallerAppID:    rec.CallerAppID,
		UpstreamURL:    u,
	}, nil
}

func hashOf(key string) []byte {
	sum := auth.HashKey(key)
	return sum[:]
}

func parseOptionalUpstream(raw string) (*url.URL, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	return parseUpstream(raw)
}

func parseUpstream(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, fmt.Errorf("upstream_url must be an absolute http or https URL")
	}
	return u, nil
}
