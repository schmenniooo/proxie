// Package tenants reads the caller directory. Environment tenants stay
// in memory. When audit is enabled, each request looks the key hash up
// in the dedicated Postgres database that Ephor writes.
package tenants

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
)

// HashSize is the length of a stored key hash (SHA-256).
const HashSize = 32

// LookupTimeout bounds one Postgres read on the request path.
const LookupTimeout = 200 * time.Millisecond

// ErrNotFound is returned when no active caller owns the key hash.
var ErrNotFound = errors.New("caller not found")

// Record is one caller app as proxie reads it. KeyHash is the SHA-256 of
// the API key; the plaintext key is never stored.
type Record struct {
	OrganisationID string
	CallerAppID    string
	KeyHash        []byte
	UpstreamURL    string
}

// Store is the read-only caller backend. Postgres is the implementation
// used by serve.
type Store interface {
	LookupHash(ctx context.Context, hash []byte) (Record, error)
	List(ctx context.Context) ([]Record, error)
	Close() error
}

// Postgres is a Store backed by a dedicated Postgres database.
type Postgres struct {
	db *sql.DB
}

// OpenPostgres connects to dsn and pings it. It does not create or migrate
// schema. Errors never repeat the DSN, which may hold a password.
func OpenPostgres(ctx context.Context, dsn string) (*Postgres, error) {
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, errors.New("open tenant store")
	}
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, errors.New("tenant store unreachable")
	}
	return &Postgres{db: db}, nil
}

// LookupHash returns the active caller that owns hash.
func (s *Postgres) LookupHash(ctx context.Context, hash []byte) (Record, error) {
	if err := checkHash(hash); err != nil {
		return Record{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, LookupTimeout)
	defer cancel()

	var rec Record
	err := s.db.QueryRowContext(ctx, `
		SELECT organisation_id, caller_app_id, key_hash, upstream_url
		FROM caller_apps
		WHERE key_hash = $1 AND NOT revoked`, hash).
		Scan(&rec.OrganisationID, &rec.CallerAppID, &rec.KeyHash, &rec.UpstreamURL)
	if errors.Is(err, sql.ErrNoRows) {
		return Record{}, ErrNotFound
	}
	if err != nil {
		return Record{}, errors.New("tenant store lookup failed")
	}
	return rec, nil
}

// List returns every active caller, unsorted.
func (s *Postgres) List(ctx context.Context) ([]Record, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT organisation_id, caller_app_id, key_hash, upstream_url
		FROM caller_apps
		WHERE NOT revoked`)
	if err != nil {
		return nil, errors.New("tenant store lookup failed")
	}
	defer func() { _ = rows.Close() }()

	var out []Record
	for rows.Next() {
		var rec Record
		if err := rows.Scan(&rec.OrganisationID, &rec.CallerAppID, &rec.KeyHash, &rec.UpstreamURL); err != nil {
			return nil, errors.New("tenant store lookup failed")
		}
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, errors.New("tenant store lookup failed")
	}
	return out, nil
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
