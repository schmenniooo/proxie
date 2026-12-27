// Package auth checks proxie keys and resolves the tenant they belong to.
//
// The tenants themselves are loaded from PROXIE_API_KEY_<TENANT> by
// internal/config. Keys are environment only and never logged.
//
// One proxie key identifies one caller. That caller is the agent: the
// mapping cannot be set or overridden by a request header. Looking up the
// key resolves the tenant that owns it. Audit events copy TenantID and
// AgentID from Identity.
package auth

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/schmenniooo/proxie/internal/config"
)

// Header carries the proxie key of a request. It is removed before the
// request is forwarded.
const Header = "X-Proxie-Key"

// AdminHeader carries PROXIE_ADMIN_API_TOKEN. It is not a tenant key: one
// token authorizes every admin endpoint, which covers all tenants.
const AdminHeader = "X-Proxie-Admin-Token"

// keyHash is the SHA-256 hash of a proxie key.
type keyHash [sha256.Size]byte

func hashKey(key string) keyHash { return sha256.Sum256([]byte(key)) }

// HashKey returns the SHA-256 of key. Callers store and compare hashes,
// never the raw key.
func HashKey(key string) [sha256.Size]byte { return hashKey(key) }

// Identity is the generic metadata of an authenticated caller. For an
// environment tenant, TenantID and AgentID are that tenant's name. For a
// store caller, TenantID is the organisation id and AgentID is the caller
// app id. Audit events copy these two fields so the backend can keep a
// separate hash chain per tenant and agent. The request path does not
// affect them.
type Identity struct {
	TenantID string
	AgentID  string
}

// Meta returns the identity as generic event metadata.
func (id Identity) Meta() map[string]string {
	return map[string]string{
		"tenant_id": id.TenantID,
		"agent_id":  id.AgentID,
	}
}

// Authenticator answers "which tenant owns this key?".
//
// config.Tenant lists keys per tenant, which is the wrong direction for a
// request: finding the owner would mean looping over every tenant and
// comparing raw keys. byKey is the inverted index of the same data: the
// hash of every key points to the tenant that owns it. A request key is
// hashed once and looked up, so the cost does not grow with the number of
// keys and the raw key is never compared: lookup timing can only depend on
// the hash, which reveals nothing usable about the key.
//
// Replace rebuilds the index so tenants created, rotated or revoked at
// runtime (the admin listener) take effect without a restart. Environment
// tenants are loaded once and passed in the same map.
type Authenticator struct {
	mu    sync.RWMutex
	byKey map[keyHash]config.Tenant
}

// New indexes the configured tenants by key hash. New fails if a key
// belongs to more than one tenant (config already rejects this; New
// checks again so it is safe to call with any input). Errors never
// repeat a key.
func New(tenants map[string]config.Tenant) (*Authenticator, error) {
	byKey, err := indexTenants(tenants)
	if err != nil {
		return nil, err
	}
	return &Authenticator{byKey: byKey}, nil
}

// Replace swaps in a new tenant set. A failed Replace leaves the previous
// index in place. Call it after the admin listener creates, rotates or
// revokes a tenant so Lookup and Identity see the change at once.
func (a *Authenticator) Replace(tenants map[string]config.Tenant) error {
	byKey, err := indexTenants(tenants)
	if err != nil {
		return err
	}
	a.mu.Lock()
	a.byKey = byKey
	a.mu.Unlock()
	return nil
}

func indexTenants(tenants map[string]config.Tenant) (map[keyHash]config.Tenant, error) {
	byKey := make(map[keyHash]config.Tenant)
	for _, name := range slices.Sorted(maps.Keys(tenants)) {
		tenant := tenants[name]
		for _, key := range tenant.Keys {
			if key == "" {
				return nil, fmt.Errorf("tenant %q has an empty key", tenant.Name)
			}
			h := hashKey(key)
			if owner, taken := byKey[h]; taken && owner.Name != tenant.Name {
				return nil, fmt.Errorf("tenant %q shares a key with tenant %q", tenant.Name, owner.Name)
			}
			byKey[h] = tenant
		}
	}
	return byKey, nil
}

// AdminToken is the credential for the admin listener. The raw token is
// hashed once at startup. A request is checked by hashing the header, so
// the raw token is never compared and lookup timing does not depend on it.
type AdminToken struct {
	sum keyHash
}

// NewAdminToken hashes token. An empty token is rejected.
func NewAdminToken(token string) (*AdminToken, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return nil, errors.New("admin token is empty")
	}
	return &AdminToken{sum: hashKey(token)}, nil
}

// Allows reports whether token is the admin token. An empty value does not
// match. A nil AdminToken allows nothing.
func (t *AdminToken) Allows(token string) bool {
	if t == nil || token == "" {
		return false
	}
	got := hashKey(token)
	return subtle.ConstantTimeCompare(t.sum[:], got[:]) == 1
}

// Lookup returns the tenant that owns key. An empty or unknown key matches
// no tenant.
func (a *Authenticator) Lookup(key string) (config.Tenant, bool) {
	if a == nil || key == "" {
		return config.Tenant{}, false
	}
	return a.LookupHash(hashKey(key))
}

// LookupHash returns the tenant that owns hash.
func (a *Authenticator) LookupHash(hash [sha256.Size]byte) (config.Tenant, bool) {
	if a == nil {
		return config.Tenant{}, false
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	tenant, ok := a.byKey[hash]
	return tenant, ok
}

// Identity returns the tenant_id and agent_id of the caller that owns key.
// The key is hashed and looked up; the tenant that owns it is the
// identity. A missing, unknown or revoked key matches no identity, so a
// later audit event cannot be attributed to another agent.
func (a *Authenticator) Identity(key string) (Identity, bool) {
	tenant, ok := a.Lookup(key)
	if !ok {
		return Identity{}, false
	}
	return IdentityOf(tenant), true
}

// IdentityOf maps a resolved tenant to audit identity. Store callers carry
// organisation and caller-app IDs. Environment tenants use Name for both.
func IdentityOf(tenant config.Tenant) Identity {
	if tenant.OrganisationID != "" || tenant.CallerAppID != "" {
		return Identity{TenantID: tenant.OrganisationID, AgentID: tenant.CallerAppID}
	}
	return Identity{TenantID: tenant.Name, AgentID: tenant.Name}
}

// Resolve looks up key in the in-memory index. It matches Directory.Resolve
// so the proxy can use either source. A missing key is not an error.
func (a *Authenticator) Resolve(_ context.Context, key string) (config.Tenant, Identity, bool, error) {
	tenant, ok := a.Lookup(key)
	if !ok {
		return config.Tenant{}, Identity{}, false, nil
	}
	return tenant, IdentityOf(tenant), true, nil
}

// PutHashed indexes tenant under hashes, replacing any previous hashes of
// the same tenant name. A hash that already belongs to another tenant is
// rejected. Errors never repeat a key.
func (a *Authenticator) PutHashed(tenant config.Tenant, hashes [][sha256.Size]byte) error {
	if a == nil {
		return errors.New("authenticator is nil")
	}
	if tenant.Name == "" {
		return errors.New("tenant name is empty")
	}
	if len(hashes) == 0 {
		return fmt.Errorf("tenant %q has an empty key", tenant.Name)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, h := range hashes {
		if owner, taken := a.byKey[h]; taken && owner.Name != tenant.Name {
			return fmt.Errorf("tenant %q shares a key with tenant %q", tenant.Name, owner.Name)
		}
	}
	for h, owner := range a.byKey {
		if owner.Name == tenant.Name {
			delete(a.byKey, h)
		}
	}
	for _, h := range hashes {
		a.byKey[h] = tenant
	}
	return nil
}

// Remove drops every key of the named tenant.
func (a *Authenticator) Remove(name string) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for h, owner := range a.byKey {
		if owner.Name == name {
			delete(a.byKey, h)
		}
	}
}
