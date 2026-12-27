package tenants

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/schmenniooo/proxie/internal/auth"
	"github.com/schmenniooo/proxie/internal/config"
)

var tenantName = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// Info is one tenant as the admin API lists it. APIKey is set only on
// create and rotate, and only in that response.
type Info struct {
	Name        string `json:"name"`
	Keys        int    `json:"keys"`
	UpstreamURL string `json:"upstream_url"`
	Source      string `json:"source"`
	APIKey      string `json:"api_key,omitempty"`
}

// Directory is the live tenant set: environment tenants plus the store.
type Directory struct {
	mu              sync.Mutex
	env             map[string]config.Tenant
	stored          map[string]Record
	auth            *auth.Authenticator
	store           Store
	defaultUpstream *url.URL
	adminHash       [32]byte
}

// NewDirectory indexes env tenants and, when store is set, the persisted
// tenants. A stored name or key that collides with the environment fails
// startup. Errors never repeat a key.
func NewDirectory(ctx context.Context, env map[string]config.Tenant, store Store, defaultUpstream *url.URL, adminToken string) (*Directory, error) {
	authenticator, err := auth.New(env)
	if err != nil {
		return nil, err
	}
	d := &Directory{
		env:             maps.Clone(env),
		stored:          map[string]Record{},
		auth:            authenticator,
		store:           store,
		defaultUpstream: defaultUpstream,
		adminHash:       auth.HashKey(adminToken),
	}
	if store == nil {
		return d, nil
	}
	recs, err := store.List(ctx)
	if err != nil {
		return nil, fmt.Errorf("load tenant store: %w", err)
	}
	for _, rec := range recs {
		if err := d.adopt(rec); err != nil {
			return nil, err
		}
	}
	return d, nil
}

func (d *Directory) adopt(rec Record) error {
	if _, exists := d.env[rec.Name]; exists {
		return fmt.Errorf("stored tenant %q conflicts with an environment tenant", rec.Name)
	}
	if len(rec.KeyHash) != HashSize {
		return fmt.Errorf("stored tenant %q has an invalid key hash", rec.Name)
	}
	var hash [32]byte
	copy(hash[:], rec.KeyHash)
	if hash == d.adminHash {
		return fmt.Errorf("stored tenant %q uses the admin token as its key", rec.Name)
	}
	u, err := parseOptionalUpstream(rec.UpstreamURL)
	if err != nil {
		return fmt.Errorf("stored tenant %q has an invalid upstream URL", rec.Name)
	}
	if err := d.auth.PutHashed(config.Tenant{Name: rec.Name, UpstreamURL: u}, [][32]byte{hash}); err != nil {
		return err
	}
	d.stored[rec.Name] = rec
	return nil
}

// Auth is the live key index used by the proxy.
func (d *Directory) Auth() *auth.Authenticator { return d.auth }

// List returns every tenant, environment and stored, sorted by name.
func (d *Directory) List() []Info {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]Info, 0, len(d.env)+len(d.stored))
	for _, name := range slices.Sorted(maps.Keys(d.env)) {
		t := d.env[name]
		out = append(out, Info{
			Name:        name,
			Keys:        len(t.Keys),
			UpstreamURL: config.RedactURL(t.UpstreamURL),
			Source:      "env",
		})
	}
	for _, name := range slices.Sorted(maps.Keys(d.stored)) {
		rec := d.stored[name]
		u, _ := parseOptionalUpstream(rec.UpstreamURL)
		out = append(out, Info{
			Name:        name,
			Keys:        1,
			UpstreamURL: config.RedactURL(u),
			Source:      "store",
		})
	}
	slices.SortFunc(out, func(a, b Info) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// Create persists a new tenant and returns its plaintext API key once.
func (d *Directory) Create(ctx context.Context, name, upstream string) (Info, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.store == nil {
		return Info{}, ErrNoStore
	}
	name, err := normalizeName(name)
	if err != nil {
		return Info{}, err
	}
	if _, exists := d.env[name]; exists {
		return Info{}, ErrExists
	}
	if _, exists := d.stored[name]; exists {
		return Info{}, ErrExists
	}
	u, err := d.resolveUpstream(upstream)
	if err != nil {
		return Info{}, err
	}
	key, hash, err := d.newKey()
	if err != nil {
		return Info{}, err
	}
	upstreamURL := ""
	if u != nil {
		upstreamURL = u.String()
	}
	rec := Record{Name: name, KeyHash: hash[:], UpstreamURL: upstreamURL}
	if err := d.store.Create(ctx, rec); err != nil {
		return Info{}, err
	}
	if err := d.auth.PutHashed(config.Tenant{Name: name, UpstreamURL: u}, [][32]byte{hash}); err != nil {
		_ = d.store.Delete(ctx, name)
		return Info{}, err
	}
	d.stored[name] = rec
	return Info{Name: name, Keys: 1, UpstreamURL: config.RedactURL(u), Source: "store", APIKey: key}, nil
}

// Rotate replaces a stored tenant's API key and returns the new plaintext once.
func (d *Directory) Rotate(ctx context.Context, name string) (Info, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.store == nil {
		return Info{}, ErrNoStore
	}
	name = strings.ToLower(strings.TrimSpace(name))
	if _, env := d.env[name]; env {
		return Info{}, ErrEnvManaged
	}
	rec, ok := d.stored[name]
	if !ok {
		return Info{}, ErrNotFound
	}
	key, hash, err := d.newKey()
	if err != nil {
		return Info{}, err
	}
	if err := d.store.UpdateKey(ctx, name, hash[:]); err != nil {
		return Info{}, err
	}
	u, err := parseOptionalUpstream(rec.UpstreamURL)
	if err != nil {
		return Info{}, err
	}
	if err := d.auth.PutHashed(config.Tenant{Name: name, UpstreamURL: u}, [][32]byte{hash}); err != nil {
		return Info{}, err
	}
	rec.KeyHash = hash[:]
	d.stored[name] = rec
	return Info{Name: name, Keys: 1, UpstreamURL: config.RedactURL(u), Source: "store", APIKey: key}, nil
}

// Delete revokes a stored tenant and its key.
func (d *Directory) Delete(ctx context.Context, name string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.store == nil {
		return ErrNoStore
	}
	name = strings.ToLower(strings.TrimSpace(name))
	if _, env := d.env[name]; env {
		return ErrEnvManaged
	}
	if _, ok := d.stored[name]; !ok {
		return ErrNotFound
	}
	if err := d.store.Delete(ctx, name); err != nil {
		return err
	}
	d.auth.Remove(name)
	delete(d.stored, name)
	return nil
}

// Close closes the store, if any.
func (d *Directory) Close() error {
	if d == nil || d.store == nil {
		return nil
	}
	return d.store.Close()
}

func (d *Directory) resolveUpstream(raw string) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return d.defaultUpstream, nil
	}
	return parseUpstream(raw)
}

func (d *Directory) newKey() (string, [32]byte, error) {
	for range 8 {
		var buf [32]byte
		if _, err := rand.Read(buf[:]); err != nil {
			return "", [32]byte{}, err
		}
		key := hex.EncodeToString(buf[:])
		hash := auth.HashKey(key)
		if hash == d.adminHash {
			continue
		}
		if _, taken := d.auth.LookupHash(hash); taken {
			continue
		}
		return key, hash, nil
	}
	return "", [32]byte{}, fmt.Errorf("could not generate a unique api key")
}

func normalizeName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if !tenantName.MatchString(name) {
		return "", fmt.Errorf("tenant name may only contain letters, digits, - and _")
	}
	return strings.ToLower(name), nil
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
