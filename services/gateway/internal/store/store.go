// Package store is the gateway's PostgreSQL access: the gateway.* schema only, as the
// gateway_service role (spec §8.4).
package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/catalog"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/pii"
)

// Values of gateway.applications.data_policy (migration 000007).
const (
	DataPolicyCloudAllowed = "cloud_allowed"
	DataPolicyLocalOnly    = "local_only"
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
	// Policy is the application's data policy: data_policy and allowed_providers.
	Policy catalog.Policy
}

// Outcome values of gateway.llm_usage_events; OutcomeUnknown (budget.go) is the reaper's.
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
	// SiteID is the site the call was made for, also for a local model; invalid (NULL) for a
	// call without one.
	SiteID    uuid.NullUUID
	RequestID string
	Operation string
	Provider  string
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
	// Token counts as the provider reported them (migration 000006). InputTokens excludes
	// the cache tokens: the total input is InputTokens + CacheWriteTokens + CacheReadTokens
	// (spec §6.3). A failed attempt stores zeros.
	InputTokens      int32
	OutputTokens     int32
	CacheWriteTokens int32
	CacheReadTokens  int32
	// UsageSource is provider, estimated or unknown (ADR-013); empty is stored as unknown,
	// and zeros with unknown mean "not reported", never a count.
	UsageSource string
	// ReservationID is the attempt's budget reservation; invalid (NULL) when it had none (a
	// local model). RecordAttempt settles it in the same transaction as the usage row.
	ReservationID uuid.NullUUID
	// ChargeReserved charges the reserved amount instead of the reported usage
	// (budget.ChargeReserved): the attempt may have been billed, but its usage is unknown.
	// It applies only with a reservation.
	ChargeReserved bool
}

// UsageSourceUnknown is the stored usage_source of an attempt without reported counts.
const UsageSourceUnknown = "unknown"

// ClampTokens converts a token count to the int32 of the usage columns: negative values
// become 0 and values above MaxInt32 are clamped, never wrapped.
func ClampTokens(n int) int32 {
	return int32(min(max(n, 0), math.MaxInt32)) //nolint:gosec // clamped to the int32 range
}

// OutcomeBlocked marks a request that a policy refused before any provider attempt. It
// exists only in gateway.audit_events: a blocked request has no usage row.
const OutcomeBlocked = "blocked"

// AuditEvent is one row of the append-only gateway.audit_events: a provider attempt or a
// request that a policy blocked. It never holds message text. The row of an attempt also
// references its usage row (usage_event_id), which RecordAttempt sets.
type AuditEvent struct {
	WorkspaceID uuid.UUID
	// ApplicationID is invalid (NULL) for internal calls, which have no application.
	ApplicationID uuid.NullUUID
	RequestID     string
	Operation     string
	// ModelAlias is the catalog alias the client asked for; Provider and Model are where
	// it was routed.
	ModelAlias string
	// Locality is catalog.LocalityLocal or catalog.LocalityCloud.
	Locality string
	Provider string
	Model    string
	// Attempt is zero (NULL) for a blocked request, which made no attempt.
	Attempt int16
	// PIIMode is the application's policy, also where it did not apply.
	PIIMode pii.Mode
	// LocalOnly is the data policy in force: true for local_only (migration 000007). It is
	// always written; only rows from before the migration hold NULL.
	LocalOnly bool
	Outcome   string
	// ErrorCode is empty for a success and required otherwise (a table CHECK).
	ErrorCode string
	// PromptSHA256 is the hash of the messages as sent; nil (NULL) for a blocked request.
	PromptSHA256 []byte
}

// execer runs one statement: the pool, or a transaction.
type execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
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
		p          Principal
		mode       string
		dataPolicy string
		providers  []string
	)
	err := s.pool.QueryRow(ctx, `
		SELECT k.id, a.id, a.workspace_id, a.pii_mode, a.data_policy, a.allowed_providers
		FROM gateway.api_keys k
		JOIN gateway.applications a ON a.id = k.application_id
		WHERE k.key_hash = $1
		  AND k.revoked_at IS NULL
		  AND a.disabled_at IS NULL`,
		keyHash,
	).Scan(&p.KeyID, &p.ApplicationID, &p.WorkspaceID, &mode, &dataPolicy, &providers)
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
	// Fails closed in the same way: an unknown data policy never counts as cloud_allowed.
	switch dataPolicy {
	case DataPolicyLocalOnly:
		p.Policy.LocalOnly = true
	case DataPolicyCloudAllowed:
	default:
		return Principal{}, fmt.Errorf("store: lookup key: unknown data_policy %q", dataPolicy)
	}
	// NULL scans as nil: every provider. The CHECK rejects an empty array.
	p.Policy.AllowedProviders = providers
	return p, nil
}

// CreateApplication inserts an application with its personal-data policy and its data
// policy, and returns its ID. The provider names must already be valid
// (catalog.ParseProviders); the column CHECK is the last line. A nil AllowedProviders is
// stored as NULL: every provider.
func (s *Store) CreateApplication(ctx context.Context, workspaceID uuid.UUID, name string, piiMode pii.Mode,
	policy catalog.Policy,
) (uuid.UUID, error) {
	id := newID()
	dataPolicy := DataPolicyCloudAllowed
	if policy.LocalOnly {
		dataPolicy = DataPolicyLocalOnly
	}
	var providers any
	if policy.AllowedProviders != nil {
		providers = policy.AllowedProviders
	}
	if _, err := s.pool.Exec(ctx, `
		INSERT INTO gateway.applications (id, workspace_id, name, pii_mode, data_policy, allowed_providers)
		VALUES ($1, $2, $3, $4, $5, $6)`,
		id, workspaceID, name, string(piiMode), dataPolicy, providers,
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

// InsertUsageEvent records one provider attempt without an audit event, priced and
// settled as RecordAttempt does, and returns the row's ID.
func (s *Store) InsertUsageEvent(ctx context.Context, e UsageEvent) (uuid.UUID, error) {
	var id uuid.UUID
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var err error
		id, err = settleAndInsertUsage(ctx, tx, e)
		return err
	})
	if err != nil {
		return uuid.Nil, fmt.Errorf("store: insert usage event: %w", err)
	}
	return id, nil
}

// RecordAttempt stores the usage row and the audit event of one provider attempt in one
// transaction, so each attempt has both rows or neither. The audit event references the
// usage row by its ID: request_id and attempt alone do not identify it. The usage row gets
// the attempt's price and cost, and the attempt's budget reservation, if any, is settled
// in the same transaction (settleAndInsertUsage).
func (s *Store) RecordAttempt(ctx context.Context, u UsageEvent, a AuditEvent) error {
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		return recordAttempt(ctx, tx, u, a)
	})
	if err != nil {
		return fmt.Errorf("store: record attempt: %w", err)
	}
	return nil
}

// recordAttempt is the body of RecordAttempt inside tx; FinishGeneration shares it.
func recordAttempt(ctx context.Context, tx pgx.Tx, u UsageEvent, a AuditEvent) error {
	usageID, err := settleAndInsertUsage(ctx, tx, u)
	if err != nil {
		return err
	}
	return insertAuditEvent(ctx, tx, a, uuid.NullUUID{UUID: usageID, Valid: true})
}

// InsertAuditEvent stores an audit event without a usage row: a request that a policy
// blocked before any provider attempt. The table rejects any other outcome without a
// usage row (migration 000005): an attempt goes through RecordAttempt.
func (s *Store) InsertAuditEvent(ctx context.Context, a AuditEvent) error {
	return insertAuditEvent(ctx, s.pool, a, uuid.NullUUID{})
}

// insertAuditEvent stores a; usageEventID is the attempt's usage row, invalid (NULL) for a
// blocked request.
func insertAuditEvent(ctx context.Context, db execer, a AuditEvent, usageEventID uuid.NullUUID) error {
	var attempt *int16
	if a.Attempt != 0 {
		attempt = &a.Attempt
	}
	if _, err := db.Exec(ctx, `
		INSERT INTO gateway.audit_events
			(id, workspace_id, application_id, request_id, operation, model_alias, locality,
			 provider, model, attempt, pii_mode, outcome, error_code, prompt_sha256, usage_event_id,
			 local_only)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16)`,
		newID(), a.WorkspaceID, a.ApplicationID, a.RequestID, a.Operation, a.ModelAlias, a.Locality,
		a.Provider, a.Model, attempt, string(a.PIIMode), a.Outcome, nullable(a.ErrorCode), a.PromptSHA256,
		usageEventID, a.LocalOnly,
	); err != nil {
		return fmt.Errorf("store: insert audit event: %w", err)
	}
	return nil
}

// nullable maps an empty string to SQL NULL.
func nullable(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// insertUsageEvent stores e with its cost (decimal text; nil is NULL, an unknown price) and
// the price it was computed with (invalid: NULL).
func insertUsageEvent(ctx context.Context, db execer, e UsageEvent, cost *string, priceID uuid.NullUUID,
) (uuid.UUID, error) {
	id := newID()
	errorCode := nullable(e.ErrorCode)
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
	source := e.UsageSource
	if source == "" {
		source = UsageSourceUnknown
	}
	if _, err := db.Exec(ctx, `
		INSERT INTO gateway.llm_usage_events
			(id, workspace_id, application_id, request_id, operation, provider, model,
			 attempt, latency_ms, outcome, error_code, pii_redactions,
			 input_tokens, output_tokens, cache_write_tokens, cache_read_tokens, usage_source,
			 estimated_cost_usd, price_id, site_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12::jsonb, $13, $14, $15, $16, $17,
			$18::text::numeric, $19, $20)`,
		id, e.WorkspaceID, e.ApplicationID, e.RequestID, e.Operation, e.Provider, e.Model,
		e.Attempt, e.LatencyMs, e.Outcome, errorCode, redactions,
		e.InputTokens, e.OutputTokens, e.CacheWriteTokens, e.CacheReadTokens, source,
		cost, priceID, e.SiteID,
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
