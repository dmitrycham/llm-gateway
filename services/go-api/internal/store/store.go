// Package store is the PostgreSQL access of the Go API: the app.* schema only, as the
// app_service role (spec §8.4).
//
// The database clock decides every expiry and lock, so replicas with different clocks agree.
// clock_timestamp() instead of now() where a statement may have waited for a row lock: now()
// is the start of the transaction, before the wait.
package store

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Store runs the queries on a connection pool.
type Store struct {
	pool *pgxpool.Pool
}

// ParseDSN validates dsn without connecting. Settings missing from it, such as the password,
// come from the PG* environment variables (libpq rules).
func ParseDSN(dsn string) error {
	_, err := pgxpool.ParseConfig(dsn)
	return err //nolint:wrapcheck // the caller names the variable
}

// Open creates a pool of at most maxConns connections. It does not connect: connections open
// on first use, so go-api starts while PostgreSQL is still down, and readiness reports it.
func Open(ctx context.Context, dsn string, maxConns int32) (*Store, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("store: parse dsn: %w", err)
	}
	cfg.MaxConns = maxConns
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("store: create pool: %w", err)
	}
	return &Store{pool: pool}, nil
}

// Close closes every connection of the pool.
func (s *Store) Close() {
	s.pool.Close()
}

// Ping reports whether the database answers.
func (s *Store) Ping(ctx context.Context) error {
	if err := s.pool.Ping(ctx); err != nil {
		return fmt.Errorf("store: ping: %w", err)
	}
	return nil
}

// newID returns a UUIDv7: time-ordered IDs keep the rows of one period close together.
func newID() uuid.UUID {
	// NewV7 fails only when crypto/rand fails, which crashes the program since Go 1.24.
	return uuid.Must(uuid.NewV7())
}

// seconds converts a duration to the argument of make_interval(secs => ...).
func seconds(d time.Duration) float64 {
	return d.Seconds()
}

// deref maps a NULL column to the zero value.
func deref[T any](p *T) T {
	if p == nil {
		var zero T
		return zero
	}
	return *p
}
