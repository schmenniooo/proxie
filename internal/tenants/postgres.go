// Package tenants persists dynamically managed tenants and keeps the live
// key index in sync with the environment tenants loaded at startup.
package tenants

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgconn"
	_ "github.com/jackc/pgx/v5/stdlib"
)

// HashSize is the length of a stored key hash (SHA-256).
const HashSize = 32

var (
	// ErrNotFound is returned when a store tenant does not exist.
	ErrNotFound = errors.New("tenant not found")
	// ErrExists is returned when a tenant name is already taken.
	ErrExists = errors.New("tenant already exists")
	// ErrEnvManaged is returned when a write targets an environment tenant.
	ErrEnvManaged = errors.New("tenant is managed by the environment")
	// ErrNoStore is returned when a write is attempted without a store.
	ErrNoStore = errors.New("tenant store is not configured")
)

// Record is one persisted tenant. KeyHash is the SHA-256 of the API key;
// the plaintext key is never stored.
type Record struct {
	Name        string
	KeyHash     []byte
	UpstreamURL string
}

// Store is the persistent tenant backend. Postgres is the implementation
// used by serve.
type Store interface {
	List(ctx context.Context) ([]Record, error)
	Get(ctx context.Context, name string) (Record, error)
	Create(ctx context.Context, rec Record) error
	UpdateKey(ctx context.Context, name string, hash []byte) error
	Delete(ctx context.Context, name string) error
	Close() error
}

// Postgres is a Store backed by a dedicated Postgres database.
type Postgres struct {
	db *sql.DB
}

// OpenPostgres connects to dsn and ensures the schema. Errors never repeat
// the DSN, which may hold a password.
func OpenPostgres(ctx context.Context, dsn string) (*Postgres, error) {
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, errors.New("open tenant store")
	}
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, errors.New("tenant store unreachable")
	}
	if _, err := db.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS tenants (
			name TEXT PRIMARY KEY,
			key_hash BYTEA NOT NULL,
			upstream_url TEXT NOT NULL
		)`); err != nil {
		_ = db.Close()
		return nil, errors.New("init tenant store")
	}
	return &Postgres{db: db}, nil
}

// List returns every stored tenant, unsorted.
func (s *Postgres) List(ctx context.Context) ([]Record, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT name, key_hash, upstream_url FROM tenants`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []Record
	for rows.Next() {
		var rec Record
		if err := rows.Scan(&rec.Name, &rec.KeyHash, &rec.UpstreamURL); err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// Get returns one stored tenant.
func (s *Postgres) Get(ctx context.Context, name string) (Record, error) {
	var rec Record
	err := s.db.QueryRowContext(ctx, `SELECT name, key_hash, upstream_url FROM tenants WHERE name = $1`, name).
		Scan(&rec.Name, &rec.KeyHash, &rec.UpstreamURL)
	if errors.Is(err, sql.ErrNoRows) {
		return Record{}, ErrNotFound
	}
	return rec, err
}

// Create inserts rec. The name must be unused.
func (s *Postgres) Create(ctx context.Context, rec Record) error {
	if err := checkHash(rec.KeyHash); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO tenants (name, key_hash, upstream_url) VALUES ($1, $2, $3)`,
		rec.Name, rec.KeyHash, rec.UpstreamURL)
	if err != nil {
		if isUnique(err) {
			return ErrExists
		}
		return err
	}
	return nil
}

// UpdateKey replaces the stored hash of name.
func (s *Postgres) UpdateKey(ctx context.Context, name string, hash []byte) error {
	if err := checkHash(hash); err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx, `UPDATE tenants SET key_hash = $1 WHERE name = $2`, hash, name)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// Delete removes name from the store.
func (s *Postgres) Delete(ctx context.Context, name string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM tenants WHERE name = $1`, name)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// Close closes the database.
func (s *Postgres) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

func checkHash(hash []byte) error {
	if len(hash) != HashSize {
		return fmt.Errorf("key hash must be %d bytes", HashSize)
	}
	return nil
}

func isUnique(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}
