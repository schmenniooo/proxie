package tenants_test

import (
	"crypto/sha256"
	"net/url"
	"testing"

	"github.com/schmenniooo/proxie/internal/auth"
	"github.com/schmenniooo/proxie/internal/config"
	"github.com/schmenniooo/proxie/internal/tenants"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func envTenants(t *testing.T) map[string]config.Tenant {
	t.Helper()
	u, err := url.Parse("https://api.example.com")
	require.NoError(t, err)
	return map[string]config.Tenant{
		"acme": {Name: "acme", Keys: []string{"acme-key"}, UpstreamURL: u},
	}
}

func TestDirectoryEnvLookupKeepsTenantNameIdentity(t *testing.T) {
	dir, err := tenants.NewDirectory(t.Context(), envTenants(t), nil, mustURL(t, "https://api.example.com"))
	require.NoError(t, err)

	tenant, id, ok, err := dir.Resolve(t.Context(), "acme-key")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "acme", tenant.Name)
	assert.Equal(t, auth.Identity{TenantID: "acme", AgentID: "acme"}, id)

	_, _, ok, err = dir.Resolve(t.Context(), "missing")
	require.NoError(t, err)
	assert.False(t, ok)
}

func TestDirectoryStoreLookupUsesOrganisationAndCallerApp(t *testing.T) {
	db := lockTenantStore(t)
	insertCaller(t, db, "org-9", "app-9", "db-key", "https://api.openai.com", false)

	store, err := tenants.OpenPostgres(t.Context(), testStoreURL(t))
	require.NoError(t, err)
	dir, err := tenants.NewDirectory(t.Context(), envTenants(t), store, mustURL(t, "https://api.example.com"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = dir.Close() })

	_, _, ok, err := dir.Resolve(t.Context(), "acme-key")
	require.NoError(t, err)
	assert.False(t, ok, "audit mode ignores environment keys")

	tenant, id, ok, err := dir.Resolve(t.Context(), "db-key")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "org-9", tenant.Name)
	assert.Equal(t, "https://api.openai.com", tenant.UpstreamURL.String())
	assert.Equal(t, auth.Identity{TenantID: "org-9", AgentID: "app-9"}, id)
}

func TestDirectoryStoreLookupSeesInsertAndRevokeImmediately(t *testing.T) {
	db := lockTenantStore(t)
	store, err := tenants.OpenPostgres(t.Context(), testStoreURL(t))
	require.NoError(t, err)
	dir, err := tenants.NewDirectory(t.Context(), nil, store, mustURL(t, "https://api.example.com"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = dir.Close() })

	_, _, ok, err := dir.Resolve(t.Context(), "later-key")
	require.NoError(t, err)
	assert.False(t, ok)

	insertCaller(t, db, "org-1", "app-1", "later-key", "", false)
	_, id, ok, err := dir.Resolve(t.Context(), "later-key")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, auth.Identity{TenantID: "org-1", AgentID: "app-1"}, id)

	_, err = db.ExecContext(t.Context(), `UPDATE caller_apps SET revoked = true WHERE caller_app_id = $1`, "app-1")
	require.NoError(t, err)
	_, _, ok, err = dir.Resolve(t.Context(), "later-key")
	require.NoError(t, err)
	assert.False(t, ok)
}

func TestDirectoryStoreOutageDoesNotUseAPreviousCaller(t *testing.T) {
	db := lockTenantStore(t)
	insertCaller(t, db, "org-1", "app-1", "db-key", "", false)

	store, err := tenants.OpenPostgres(t.Context(), testStoreURL(t))
	require.NoError(t, err)
	dir, err := tenants.NewDirectory(t.Context(), nil, store, nil)
	require.NoError(t, err)

	_, _, ok, err := dir.Resolve(t.Context(), "db-key")
	require.NoError(t, err)
	require.True(t, ok)

	require.NoError(t, store.Close())
	_, _, ok, err = dir.Resolve(t.Context(), "db-key")
	require.Error(t, err)
	assert.False(t, ok)
	assert.NotContains(t, err.Error(), "db-key")
}

func TestDirectoryListReadsTheLiveStore(t *testing.T) {
	db := lockTenantStore(t)
	insertCaller(t, db, "org-1", "app-1", "db-key", "https://user:secret@api.example.com/v1?key=q", false)

	store, err := tenants.OpenPostgres(t.Context(), testStoreURL(t))
	require.NoError(t, err)
	dir, err := tenants.NewDirectory(t.Context(), envTenants(t), store, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = dir.Close() })

	listed, err := dir.List(t.Context())
	require.NoError(t, err)
	require.Len(t, listed, 1)
	assert.Equal(t, "app-1", listed[0].Name)
	assert.Equal(t, 1, listed[0].Keys)
	assert.Equal(t, "https://user:xxxxx@api.example.com/v1", listed[0].UpstreamURL)
	assert.NotContains(t, listed[0].UpstreamURL, "secret")
	sum := sha256.Sum256([]byte("db-key"))
	assert.NotContains(t, listed[0].Name+listed[0].UpstreamURL, "db-key")
	assert.NotEqual(t, sum[:], []byte(listed[0].Name))
}

func TestDirectoryAllowsEmptyStore(t *testing.T) {
	lockTenantStore(t)
	store, err := tenants.OpenPostgres(t.Context(), testStoreURL(t))
	require.NoError(t, err)
	dir, err := tenants.NewDirectory(t.Context(), nil, store, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = dir.Close() })

	listed, err := dir.List(t.Context())
	require.NoError(t, err)
	assert.Empty(t, listed)
}

func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	require.NoError(t, err)
	return u
}
