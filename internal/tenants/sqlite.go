// Package tenants persists dynamically managed tenants and keeps the live
// key index in sync with the environment tenants loaded at startup.
package tenants

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	_ "modernc.org/sqlite"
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

// Store is the persistent tenant backend. SQLite is the implementation
// used by serve.
type Store interface {
	List(ctx context.Context) ([]Record, error)
	Get(ctx context.Context, name string) (Record, error)
	Create(ctx context.Context, rec Record) error
	UpdateKey(ctx context.Context, name string, hash []byte) error
	Delete(ctx context.Context, name string) error
	Close() error
}

// SQLite is a Store backed by a SQLite file.
type SQLite struct {
	db *sql.DB
}

// OpenSQLite opens or creates the database at path and ensures the schema.
func OpenSQLite(path string) (*SQLite, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("open tenant store: %w", err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(context.Background(), `
		CREATE TABLE IF NOT EXISTS tenants (
			name TEXT PRIMARY KEY,
			key_hash BLOB NOT NULL,
			upstream_url TEXT NOT NULL
		)`); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("init tenant store: %w", err)
	}
	return &SQLite{db: db}, nil
}

// List returns every stored tenant, unsorted.
func (s *SQLite) List(ctx context.Context) ([]Record, error) {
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
func (s *SQLite) Get(ctx context.Context, name string) (Record, error) {
	var rec Record
	err := s.db.QueryRowContext(ctx, `SELECT name, key_hash, upstream_url FROM tenants WHERE name = ?`, name).
		Scan(&rec.Name, &rec.KeyHash, &rec.UpstreamURL)
	if errors.Is(err, sql.ErrNoRows) {
		return Record{}, ErrNotFound
	}
	return rec, err
}

// Create inserts rec. The name must be unused.
func (s *SQLite) Create(ctx context.Context, rec Record) error {
	if err := checkHash(rec.KeyHash); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO tenants (name, key_hash, upstream_url) VALUES (?, ?, ?)`,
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
func (s *SQLite) UpdateKey(ctx context.Context, name string, hash []byte) error {
	if err := checkHash(hash); err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx, `UPDATE tenants SET key_hash = ? WHERE name = ?`, hash, name)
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
func (s *SQLite) Delete(ctx context.Context, name string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM tenants WHERE name = ?`, name)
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
func (s *SQLite) Close() error {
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
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed")
}
