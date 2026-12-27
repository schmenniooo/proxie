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

func lockTenantStore(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("pgx", testStoreURL(t))
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `SELECT pg_advisory_lock(8742301)`)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `
		CREATE TABLE IF NOT EXISTS caller_apps (
			organisation_id TEXT NOT NULL,
			caller_app_id TEXT NOT NULL,
			key_hash BYTEA NOT NULL UNIQUE,
			upstream_url TEXT NOT NULL DEFAULT '',
			revoked BOOLEAN NOT NULL DEFAULT false
		)`)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `DELETE FROM caller_apps`)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = db.ExecContext(t.Context(), `SELECT pg_advisory_unlock(8742301)`)
		_ = db.Close()
	})
	return db
}

func insertCaller(t *testing.T, db *sql.DB, org, app, key, upstream string, revoked bool) {
	t.Helper()
	sum := sha256.Sum256([]byte(key))
	_, err := db.ExecContext(t.Context(), `
		INSERT INTO caller_apps (organisation_id, caller_app_id, key_hash, upstream_url, revoked)
		VALUES ($1, $2, $3, $4, $5)`, org, app, sum[:], upstream, revoked)
	require.NoError(t, err)
}

func TestPostgresLooksUpCallerByKeyHash(t *testing.T) {
	db := lockTenantStore(t)
	insertCaller(t, db, "org-1", "app-1", "plain-secret-key", "https://api.example.com", false)

	store, err := tenants.OpenPostgres(t.Context(), testStoreURL(t))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	sum := sha256.Sum256([]byte("plain-secret-key"))
	got, err := store.LookupHash(t.Context(), sum[:])
	require.NoError(t, err)
	assert.Equal(t, "org-1", got.OrganisationID)
	assert.Equal(t, "app-1", got.CallerAppID)
	assert.Equal(t, "https://api.example.com", got.UpstreamURL)
	assert.Equal(t, sum[:], got.KeyHash)

	_, err = store.LookupHash(t.Context(), sha256.New().Sum(nil))
	require.ErrorIs(t, err, tenants.ErrNotFound)

	var stored []byte
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT key_hash FROM caller_apps WHERE caller_app_id = $1`, "app-1").Scan(&stored))
	assert.Equal(t, sum[:], stored)
	assert.NotEqual(t, []byte("plain-secret-key"), stored)
}

func TestPostgresSkipsRevokedCallers(t *testing.T) {
	db := lockTenantStore(t)
	insertCaller(t, db, "org-1", "app-1", "plain-secret-key", "", true)

	store, err := tenants.OpenPostgres(t.Context(), testStoreURL(t))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	sum := sha256.Sum256([]byte("plain-secret-key"))
	_, err = store.LookupHash(t.Context(), sum[:])
	require.ErrorIs(t, err, tenants.ErrNotFound)

	listed, err := store.List(t.Context())
	require.NoError(t, err)
	assert.Empty(t, listed)
}

func TestPostgresListReturnsActiveCallers(t *testing.T) {
	db := lockTenantStore(t)
	insertCaller(t, db, "org-1", "app-1", "key-one", "https://api.example.com", false)
	insertCaller(t, db, "org-2", "app-2", "key-two", "", false)
	insertCaller(t, db, "org-3", "app-3", "key-three", "", true)

	store, err := tenants.OpenPostgres(t.Context(), testStoreURL(t))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	got, err := store.List(t.Context())
	require.NoError(t, err)
	require.Len(t, got, 2)
	ids := []string{got[0].CallerAppID, got[1].CallerAppID}
	assert.ElementsMatch(t, []string{"app-1", "app-2"}, ids)
}

func TestOpenPostgresDoesNotCreateSchema(t *testing.T) {
	db, err := sql.Open("pgx", testStoreURL(t))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	_, err = db.ExecContext(t.Context(), `SELECT pg_advisory_lock(8742301)`)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = db.ExecContext(t.Context(), `SELECT pg_advisory_unlock(8742301)`)
	})
	_, err = db.ExecContext(t.Context(), `DROP TABLE IF EXISTS caller_apps`)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `DROP TABLE IF EXISTS tenants`)
	require.NoError(t, err)

	store, err := tenants.OpenPostgres(t.Context(), testStoreURL(t))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	_, err = store.List(t.Context())
	require.Error(t, err)

	var n int
	require.NoError(t, db.QueryRowContext(t.Context(), `
		SELECT COUNT(*) FROM information_schema.tables
		WHERE table_schema = 'public' AND table_name IN ('caller_apps', 'tenants')`).Scan(&n))
	assert.Equal(t, 0, n)
}

func TestOpenPostgresHidesDSNOnFailure(t *testing.T) {
	_, err := tenants.OpenPostgres(t.Context(), "postgres://proxie:supersecret@127.0.0.1:1/proxie?sslmode=disable")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "supersecret")
}
