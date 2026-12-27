package tenants_test

import (
	"crypto/sha256"
	"net/url"
	"path/filepath"
	"testing"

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

func TestDirectoryCreateRotateDeleteAndLookup(t *testing.T) {
	store, err := tenants.OpenSQLite(filepath.Join(t.TempDir(), "tenants.db"))
	require.NoError(t, err)
	dir, err := tenants.NewDirectory(t.Context(), envTenants(t), store, mustURL(t, "https://api.example.com"), "admin-secret")
	require.NoError(t, err)
	t.Cleanup(func() { _ = dir.Close() })

	created, err := dir.Create(t.Context(), "Beta", "")
	require.NoError(t, err)
	assert.Equal(t, "beta", created.Name)
	assert.NotEmpty(t, created.APIKey)
	assert.Equal(t, 1, created.Keys)
	assert.Equal(t, "https://api.example.com", created.UpstreamURL)

	tenant, ok := dir.Auth().Lookup(created.APIKey)
	require.True(t, ok)
	assert.Equal(t, "beta", tenant.Name)

	_, ok = dir.Auth().Lookup("acme-key")
	assert.True(t, ok, "environment tenants keep working")

	listed := dir.List()
	require.Len(t, listed, 2)
	assert.Equal(t, "acme", listed[0].Name)
	assert.Equal(t, "beta", listed[1].Name)
	for _, item := range listed {
		assert.Empty(t, item.APIKey)
	}

	rotated, err := dir.Rotate(t.Context(), "beta")
	require.NoError(t, err)
	assert.NotEqual(t, created.APIKey, rotated.APIKey)
	_, ok = dir.Auth().Lookup(created.APIKey)
	assert.False(t, ok)
	_, ok = dir.Auth().Lookup(rotated.APIKey)
	assert.True(t, ok)

	require.NoError(t, dir.Delete(t.Context(), "beta"))
	_, ok = dir.Auth().Lookup(rotated.APIKey)
	assert.False(t, ok)
}

func TestDirectorySurvivesReopenWithoutPlaintext(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tenants.db")
	store, err := tenants.OpenSQLite(path)
	require.NoError(t, err)
	dir, err := tenants.NewDirectory(t.Context(), envTenants(t), store, mustURL(t, "https://api.example.com"), "admin-secret")
	require.NoError(t, err)

	created, err := dir.Create(t.Context(), "beta", "https://api.openai.com")
	require.NoError(t, err)
	require.NoError(t, dir.Close())

	reopenedStore, err := tenants.OpenSQLite(path)
	require.NoError(t, err)
	reopened, err := tenants.NewDirectory(t.Context(), envTenants(t), reopenedStore, mustURL(t, "https://api.example.com"), "admin-secret")
	require.NoError(t, err)
	t.Cleanup(func() { _ = reopened.Close() })

	tenant, ok := reopened.Auth().Lookup(created.APIKey)
	require.True(t, ok)
	assert.Equal(t, "beta", tenant.Name)
	assert.Equal(t, "https://api.openai.com", tenant.UpstreamURL.String())

	recs, err := reopenedStore.List(t.Context())
	require.NoError(t, err)
	require.Len(t, recs, 1)
	sum := sha256.Sum256([]byte(created.APIKey))
	assert.Equal(t, sum[:], recs[0].KeyHash)
	assert.NotContains(t, recs[0].Name+recs[0].UpstreamURL, created.APIKey)
}

func TestDirectoryCreateAllowsMissingUpstream(t *testing.T) {
	store, err := tenants.OpenSQLite(filepath.Join(t.TempDir(), "tenants.db"))
	require.NoError(t, err)
	dir, err := tenants.NewDirectory(t.Context(), envTenants(t), store, nil, "admin-secret")
	require.NoError(t, err)
	t.Cleanup(func() { _ = dir.Close() })

	created, err := dir.Create(t.Context(), "beta", "")
	require.NoError(t, err)
	assert.Empty(t, created.UpstreamURL)

	tenant, ok := dir.Auth().Lookup(created.APIKey)
	require.True(t, ok)
	assert.Nil(t, tenant.UpstreamURL)
}

func TestDirectoryRejectsEnvConflictsAndEnvMutation(t *testing.T) {
	store, err := tenants.OpenSQLite(filepath.Join(t.TempDir(), "tenants.db"))
	require.NoError(t, err)
	dir, err := tenants.NewDirectory(t.Context(), envTenants(t), store, mustURL(t, "https://api.example.com"), "admin-secret")
	require.NoError(t, err)
	t.Cleanup(func() { _ = dir.Close() })

	_, err = dir.Create(t.Context(), "acme", "")
	require.ErrorIs(t, err, tenants.ErrExists)
	_, err = dir.Rotate(t.Context(), "acme")
	require.ErrorIs(t, err, tenants.ErrEnvManaged)
	require.ErrorIs(t, dir.Delete(t.Context(), "acme"), tenants.ErrEnvManaged)
	_, err = dir.Create(t.Context(), "bad.name", "")
	require.Error(t, err)
}

func TestDirectoryRejectsStoredTenantThatCollidesWithEnv(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tenants.db")
	store, err := tenants.OpenSQLite(path)
	require.NoError(t, err)
	sum := sha256.Sum256([]byte("other-key"))
	require.NoError(t, store.Create(t.Context(), tenants.Record{
		Name: "acme", KeyHash: sum[:], UpstreamURL: "https://api.example.com",
	}))
	require.NoError(t, store.Close())

	store, err = tenants.OpenSQLite(path)
	require.NoError(t, err)
	_, err = tenants.NewDirectory(t.Context(), envTenants(t), store, mustURL(t, "https://api.example.com"), "admin-secret")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "acme")
	assert.NotContains(t, err.Error(), "other-key")
	assert.NotContains(t, err.Error(), "acme-key")
}

func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	require.NoError(t, err)
	return u
}
