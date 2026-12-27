package tenants_test

import (
	"crypto/sha256"
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/schmenniooo/proxie/internal/tenants"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	_ "modernc.org/sqlite"
)

func TestSQLitePersistsHashedKeysAcrossReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tenants.db")
	sum := sha256.Sum256([]byte("plain-secret-key"))

	store, err := tenants.OpenSQLite(path)
	require.NoError(t, err)
	require.NoError(t, store.Create(t.Context(), tenants.Record{
		Name:        "beta",
		KeyHash:     sum[:],
		UpstreamURL: "https://api.example.com",
	}))
	require.NoError(t, store.Close())

	reopened, err := tenants.OpenSQLite(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reopened.Close() })

	got, err := reopened.List(t.Context())
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "beta", got[0].Name)
	assert.Equal(t, sum[:], got[0].KeyHash)
	assert.Equal(t, "https://api.example.com", got[0].UpstreamURL)

	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "plain-secret-key")

	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	var stored []byte
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT key_hash FROM tenants WHERE name = ?`, "beta").Scan(&stored))
	assert.Equal(t, sum[:], stored)
	assert.NotEqual(t, []byte("plain-secret-key"), stored)
}

func TestSQLiteRejectsDuplicateAndMissingTenants(t *testing.T) {
	store, err := tenants.OpenSQLite(filepath.Join(t.TempDir(), "tenants.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	rec := tenants.Record{Name: "beta", KeyHash: make([]byte, 32), UpstreamURL: "https://api.example.com"}
	require.NoError(t, store.Create(t.Context(), rec))
	err = store.Create(t.Context(), rec)
	require.ErrorIs(t, err, tenants.ErrExists)

	require.ErrorIs(t, store.Delete(t.Context(), "missing"), tenants.ErrNotFound)
	require.ErrorIs(t, store.UpdateKey(t.Context(), "missing", make([]byte, 32)), tenants.ErrNotFound)
}

func TestSQLiteRotateAndDelete(t *testing.T) {
	store, err := tenants.OpenSQLite(filepath.Join(t.TempDir(), "tenants.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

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
