// Package store is the gateway's PostgreSQL access: the gateway.* schema only, as the
// gateway_service role (spec §8.4).
package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/pii"
)

// ErrKeyNotFound means no active key has the hash: it is unknown or revoked, or its
// application is disabled.
var ErrKeyNotFound = errors.New("store: api key not found")

// Principal is who an API key authenticates.
type Principal struct {
	KeyID         uuid.UUID
	ApplicationID uuid.UUID
	WorkspaceID   uuid.UUID
	// PIIMode is the application's policy for personal data sent to cloud models.
	PIIMode pii.Mode
}

// Outcome values of gateway.llm_usage_events.
const (
	OutcomeSuccess   = "success"
	OutcomeError     = "error"
	OutcomeCancelled = "cancelled"
)

// UsageEvent is one provider attempt (gateway.llm_usage_events).
type UsageEvent struct {
	WorkspaceID uuid.UUID
	// ApplicationID is invalid (NULL) for internal calls, which have no application.
	ApplicationID uuid.NullUUID
	RequestID     string
	Operation     string
	Provider      string
	// Model is the provider's model name, not the catalog alias.
	Model     string
	Attempt   int16
	LatencyMs int32
	Outcome   string
	// ErrorCode is empty for a success and required otherwise (a table CHECK).
	ErrorCode string
	// PIIRedactions are the redaction counts by type; nil (NULL) when redaction did not
	// apply, empty when it applied and found nothing (ADR-016).
	PIIRedactions pii.Counts
}

// Store runs the gateway queries on a connection pool.
type Store struct {
	pool *pgxpool.Pool
}

// ParseDSN validates dsn without connecting. Settings missing from it, such as the
// password, come from the PG* environment variables (libpq rules).
func ParseDSN(dsn string) error {
	_, err := pgxpool.ParseConfig(dsn)
	return err //nolint:wrapcheck // the caller names the variable
}

// Open creates the pool. It does not connect: connections open on first use, so the
// gateway starts while PostgreSQL is still down and readiness reports it.
func Open(ctx context.Context, dsn string) (*Store, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("store: parse dsn: %w", err)
	}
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

// LookupKey returns the principal of the active key whose hash is keyHash.
func (s *Store) LookupKey(ctx context.Context, keyHash []byte) (Principal, error) {
	var (
		p    Principal
		mode string
	)
	err := s.pool.QueryRow(ctx, `
		SELECT k.id, a.id, a.workspace_id, a.pii_mode
		FROM gateway.api_keys k
		JOIN gateway.applications a ON a.id = k.application_id
		WHERE k.key_hash = $1
		  AND k.revoked_at IS NULL
		  AND a.disabled_at IS NULL`,
		keyHash,
	).Scan(&p.KeyID, &p.ApplicationID, &p.WorkspaceID, &mode)
	if errors.Is(err, pgx.ErrNoRows) {
		return Principal{}, ErrKeyNotFound
	}
	if err != nil {
		return Principal{}, fmt.Errorf("store: lookup key: %w", err)
	}
	// The column CHECK allows only valid modes; parsing still fails closed if it changes.
	if p.PIIMode, err = pii.ParseMode(mode); err != nil {
		return Principal{}, fmt.Errorf("store: lookup key: %w", err)
	}
	return p, nil
}

// CreateApplication inserts an application with its personal-data policy and returns
// its ID.
func (s *Store) CreateApplication(ctx context.Context, workspaceID uuid.UUID, name string, piiMode pii.Mode,
) (uuid.UUID, error) {
	id := newID()
	if _, err := s.pool.Exec(ctx,
		`INSERT INTO gateway.applications (id, workspace_id, name, pii_mode) VALUES ($1, $2, $3, $4)`,
		id, workspaceID, name, string(piiMode),
	); err != nil {
		return uuid.Nil, fmt.Errorf("store: create application: %w", err)
	}
	return id, nil
}

// CreateKey stores the hash and display prefix of a new key and returns the key's ID.
func (s *Store) CreateKey(ctx context.Context, applicationID uuid.UUID, displayPrefix string, keyHash []byte) (uuid.UUID, error) {
	id := newID()
	if _, err := s.pool.Exec(ctx,
		`INSERT INTO gateway.api_keys (id, application_id, key_prefix, key_hash) VALUES ($1, $2, $3, $4)`,
		id, applicationID, displayPrefix, keyHash,
	); err != nil {
		return uuid.Nil, fmt.Errorf("store: create key: %w", err)
	}
	return id, nil
}

// InsertUsageEvent records one provider attempt and returns the row's ID.
func (s *Store) InsertUsageEvent(ctx context.Context, e UsageEvent) (uuid.UUID, error) {
	id := newID()
	var errorCode *string
	if e.ErrorCode != "" {
		errorCode = &e.ErrorCode
	}
	// Marshalled here, so a nil map is SQL NULL and an empty one is {}, whatever the
	// driver does with a nil map.
	var redactions *string
	if e.PIIRedactions != nil {
		b, err := json.Marshal(e.PIIRedactions)
		if err != nil {
			return uuid.Nil, fmt.Errorf("store: insert usage event: %w", err)
		}
		js := string(b)
		redactions = &js
	}
	if _, err := s.pool.Exec(ctx, `
		INSERT INTO gateway.llm_usage_events
			(id, workspace_id, application_id, request_id, operation, provider, model,
			 attempt, latency_ms, outcome, error_code, pii_redactions)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12::jsonb)`,
		id, e.WorkspaceID, e.ApplicationID, e.RequestID, e.Operation, e.Provider, e.Model,
		e.Attempt, e.LatencyMs, e.Outcome, errorCode, redactions,
	); err != nil {
		return uuid.Nil, fmt.Errorf("store: insert usage event: %w", err)
	}
	return id, nil
}

// newID returns a UUIDv7 (spec §8: identifiers are generated in the application). NewV7
// fails only when crypto/rand fails, which crashes the program since Go 1.24.
func newID() uuid.UUID {
	return uuid.Must(uuid.NewV7())
}
