package tenants_test

import (
	"crypto/sha256"
	"database/sql"
	"os"
	"testing"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/schmenniooo/proxie/internal/tenants"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testStoreURL(t *testing.T) string {
	t.Helper()
	raw := os.Getenv("PROXIE_TEST_TENANT_STORE_URL")
	if raw == "" {
		t.Skip("PROXIE_TEST_TENANT_STORE_URL not set")
	}
	return raw
}

func openStore(t *testing.T) *tenants.Postgres {
	t.Helper()
	lockTenantStore(t)
	store, err := tenants.OpenPostgres(t.Context(), testStoreURL(t))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func lockTenantStore(t *testing.T) {
	t.Helper()
	db, err := sql.Open("pgx", testStoreURL(t))
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `SELECT pg_advisory_lock(8742301)`)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `
		CREATE TABLE IF NOT EXISTS tenants (
			name TEXT PRIMARY KEY,
			key_hash BYTEA NOT NULL,
			upstream_url TEXT NOT NULL
		)`)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `DELETE FROM tenants`)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = db.ExecContext(t.Context(), `SELECT pg_advisory_unlock(8742301)`)
		_ = db.Close()
	})
}

func TestPostgresPersistsHashedKeysAcrossReopen(t *testing.T) {
	sum := sha256.Sum256([]byte("plain-secret-key"))
	store := openStore(t)
	require.NoError(t, store.Create(t.Context(), tenants.Record{
		Name:        "beta",
		KeyHash:     sum[:],
		UpstreamURL: "https://api.example.com",
	}))
	require.NoError(t, store.Close())

	reopened, err := tenants.OpenPostgres(t.Context(), testStoreURL(t))
	require.NoError(t, err)
	t.Cleanup(func() { _ = reopened.Close() })

	got, err := reopened.List(t.Context())
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "beta", got[0].Name)
	assert.Equal(t, sum[:], got[0].KeyHash)
	assert.Equal(t, "https://api.example.com", got[0].UpstreamURL)

	db, err := sql.Open("pgx", testStoreURL(t))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	var stored []byte
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT key_hash FROM tenants WHERE name = $1`, "beta").Scan(&stored))
	assert.Equal(t, sum[:], stored)
	assert.NotEqual(t, []byte("plain-secret-key"), stored)

	var raw string
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT name || upstream_url FROM tenants WHERE name = $1`, "beta").Scan(&raw))
	assert.NotContains(t, raw, "plain-secret-key")
}

func TestPostgresRejectsDuplicateAndMissingTenants(t *testing.T) {
	store := openStore(t)

	rec := tenants.Record{Name: "beta", KeyHash: make([]byte, 32), UpstreamURL: "https://api.example.com"}
	require.NoError(t, store.Create(t.Context(), rec))
	err := store.Create(t.Context(), rec)
	require.ErrorIs(t, err, tenants.ErrExists)

	require.ErrorIs(t, store.Delete(t.Context(), "missing"), tenants.ErrNotFound)
	require.ErrorIs(t, store.UpdateKey(t.Context(), "missing", make([]byte, 32)), tenants.ErrNotFound)
}

func TestPostgresRotateAndDelete(t *testing.T) {
	store := openStore(t)

	first := sha256.Sum256([]byte("first"))
	second := sha256.Sum256([]byte("second"))
	require.NoError(t, store.Create(t.Context(), tenants.Record{
		Name: "beta", KeyHash: first[:], UpstreamURL: "https://api.example.com",
	}))
	require.NoError(t, store.UpdateKey(t.Context(), "beta", second[:]))

	got, err := store.Get(t.Context(), "beta")
	require.NoError(t, err)
	assert.Equal(t, second[:], got.KeyHash)

	require.NoError(t, store.Delete(t.Context(), "beta"))
	_, err = store.Get(t.Context(), "beta")
	require.ErrorIs(t, err, tenants.ErrNotFound)
}

func TestOpenPostgresHidesDSNOnFailure(t *testing.T) {
	_, err := tenants.OpenPostgres(t.Context(), "postgres://proxie:supersecret@127.0.0.1:1/proxie?sslmode=disable")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "supersecret")
}
