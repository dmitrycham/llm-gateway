package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// GenerationTTL is how long a generation record lives: the same as the Go API's idempotency
// key (ADR-009). A takeover does not extend it.
const GenerationTTL = 24 * time.Hour

// Values of gateway.generation_requests.state.
const (
	GenerationProcessing = "processing"
	GenerationCompleted  = "completed"
	GenerationFailed     = "failed"
)

var (
	// ErrIdempotencyKeyReuse means the key's record belongs to another request hash.
	ErrIdempotencyKeyReuse = errors.New("store: idempotency key reused with another request")
	// ErrGenerationNotFound means the key has no record that a lookup may return: none, an
	// expired one, one whose lease has ended, or a retryable failure.
	ErrGenerationNotFound = errors.New("store: generation not found")
)

// GenerationKey identifies a record; both hashes are 32 raw bytes, decoded from the headers.
type GenerationKey struct {
	WorkspaceID uuid.UUID
	IdemHash    []byte
	RequestHash []byte
}

// GenerationLease is the right to finish a record: the key and the fencing token.
type GenerationLease struct {
	Key   GenerationKey
	Token uuid.UUID
}

// Generation is a record as a caller with the same request hash may see it.
type Generation struct {
	// State is GenerationProcessing, GenerationCompleted or GenerationFailed.
	State string
	// Retryable is set on a failure that the next claim takes over.
	Retryable bool
	// Result and ClientMetadata belong to a completed record; ClientMetadata is nil when the
	// caller sent none.
	Result         json.RawMessage
	ClientMetadata json.RawMessage
	// ErrorCode belongs to a failed record.
	ErrorCode string
	// LeaseLeft is the time left of the lease, for a processing record only; 0 when the lease
	// has ended.
	LeaseLeft time.Duration
}

// GenerationOutcome is how a claimed generation ended: a Result with its ClientMetadata, or,
// when Result is nil, a failure with ErrorCode and Retryable.
type GenerationOutcome struct {
	Result         json.RawMessage
	ClientMetadata json.RawMessage
	ErrorCode      string
	Retryable      bool
}

// AttemptRecord is what one provider attempt leaves behind: its usage row and audit event.
type AttemptRecord struct {
	Usage UsageEvent
	Audit AuditEvent
}

// ClaimGeneration claims the key for one generation, which lease bounds, in one transaction
// (ADR-009). It creates the record, or takes over one that is expired, a retryable failure
// or left by a holder whose lease has ended; the new lease token then fences off the old
// holder. Exactly one of the lease and the existing record is set when err is nil: existing
// is completed, a final failure, or processing with a live lease. A record of another
// request hash is ErrIdempotencyKeyReuse, whatever its state.
//
// An expired record counts as absent, also for another request hash, unless it has a live
// lease: expiry must not depend on when DeleteExpiredGenerations runs. A takeover of a
// record that has not expired keeps its expires_at.
func (s *Store) ClaimGeneration(ctx context.Context, key GenerationKey, lease time.Duration,
) (*GenerationLease, *Generation, error) {
	if lease <= 0 {
		return nil, nil, fmt.Errorf("store: claim generation: lease must be above 0, got %s", lease)
	}
	var (
		claimed  *GenerationLease
		existing *Generation
	)
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var token uuid.UUID
		err := tx.QueryRow(ctx, `
			INSERT INTO gateway.generation_requests AS g
				(workspace_id, idem_hash, request_hash, state, lease_token, lease_until, attempts, expires_at)
			VALUES ($1, $2, $3, 'processing', gen_random_uuid(),
				now() + $4::double precision * interval '1 millisecond', 1,
				now() + $5::double precision * interval '1 millisecond')
			ON CONFLICT (workspace_id, idem_hash) DO UPDATE
			SET request_hash    = EXCLUDED.request_hash,
				state           = 'processing',
				retryable       = false,
				lease_token     = EXCLUDED.lease_token,
				lease_until     = EXCLUDED.lease_until,
				result          = NULL,
				client_metadata = NULL,
				error_code      = NULL,
				attempts        = CASE WHEN g.expires_at <= now() THEN 1 ELSE g.attempts + 1 END,
				created_at      = CASE WHEN g.expires_at <= now() THEN now() ELSE g.created_at END,
				expires_at      = CASE WHEN g.expires_at <= now() THEN EXCLUDED.expires_at ELSE g.expires_at END
			WHERE (g.state <> 'processing' OR g.lease_until <= now())
				AND (g.expires_at <= now()
					OR (g.request_hash = EXCLUDED.request_hash
						AND (g.state = 'processing' OR (g.state = 'failed' AND g.retryable))))
			RETURNING lease_token`,
			key.WorkspaceID, key.IdemHash, key.RequestHash, lease.Milliseconds(), GenerationTTL.Milliseconds(),
		).Scan(&token)
		if err == nil {
			claimed = &GenerationLease{Key: key, Token: token}
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("claim: %w", err)
		}
		// Not claimable. ON CONFLICT DO UPDATE locks the row even when its WHERE is false, so
		// until this transaction ends the record cannot change or disappear.
		rec, err := readGeneration(ctx, tx, key)
		if err != nil {
			return err
		}
		if !rec.sameRequest {
			return ErrIdempotencyKeyReuse
		}
		existing = &rec.Generation
		return nil
	})
	if errors.Is(err, ErrIdempotencyKeyReuse) {
		return nil, nil, ErrIdempotencyKeyReuse
	}
	if err != nil {
		return nil, nil, fmt.Errorf("store: claim generation: %w", err)
	}
	return claimed, existing, nil
}

// LookupGeneration returns the record of the key when a caller can use it: completed, a
// final failure, or processing with a live lease. It takes no lock and changes nothing.
// Otherwise it is ErrGenerationNotFound, or ErrIdempotencyKeyReuse for a record of another
// request hash, checked before the state. An expired record without a live lease counts as
// absent, as in ClaimGeneration.
func (s *Store) LookupGeneration(ctx context.Context, key GenerationKey) (Generation, error) {
	rec, err := readGeneration(ctx, s.pool, key)
	if errors.Is(err, pgx.ErrNoRows) {
		return Generation{}, ErrGenerationNotFound
	}
	if err != nil {
		return Generation{}, fmt.Errorf("store: lookup generation: %w", err)
	}
	live := rec.State == GenerationProcessing && rec.LeaseLeft > 0
	switch {
	case rec.expired && !live:
		return Generation{}, ErrGenerationNotFound
	case !rec.sameRequest:
		return Generation{}, ErrIdempotencyKeyReuse
	case rec.State == GenerationProcessing && !live, rec.State == GenerationFailed && rec.Retryable:
		return Generation{}, ErrGenerationNotFound
	}
	return rec.Generation, nil
}

// generationRow is a record with what decides whether the caller may see it.
type generationRow struct {
	Generation

	sameRequest bool
	expired     bool
}

// rowQuerier reads one row: the pool, or a transaction.
type rowQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// readGeneration reads the record of the key, whatever its state and request hash. No
// record is pgx.ErrNoRows, wrapped.
func readGeneration(ctx context.Context, db rowQuerier, key GenerationKey) (generationRow, error) {
	var (
		rec                         generationRow
		result, metadata, errorCode *string
		leaseSeconds                float64
	)
	if err := db.QueryRow(ctx, `
		SELECT request_hash = $3, expires_at <= now(), state, retryable, result::text, client_metadata::text,
			error_code, GREATEST(COALESCE(extract(epoch FROM lease_until - now()), 0), 0)::double precision
		FROM gateway.generation_requests
		WHERE workspace_id = $1 AND idem_hash = $2`,
		key.WorkspaceID, key.IdemHash, key.RequestHash,
	).Scan(&rec.sameRequest, &rec.expired, &rec.State, &rec.Retryable, &result, &metadata,
		&errorCode, &leaseSeconds); err != nil {
		return generationRow{}, fmt.Errorf("read record: %w", err)
	}
	if result != nil {
		rec.Result = json.RawMessage(*result)
	}
	if metadata != nil {
		rec.ClientMetadata = json.RawMessage(*metadata)
	}
	rec.ErrorCode = deref(errorCode)
	rec.LeaseLeft = time.Duration(leaseSeconds * float64(time.Second))
	return rec, nil
}

// FinishGeneration stores the outcome of a claimed generation together with its last
// provider attempt (nil when there is none to record), in one transaction: the usage row,
// the budget settlement and the audit event as RecordAttempt writes them, and the record.
//
// The record changes only while the lease still holds it (fencing). When another holder has
// taken it over, committed is false and the outcome is dropped, but the transaction still
// commits: the attempt happened and may be billed, so its usage and settlement stay.
func (s *Store) FinishGeneration(ctx context.Context, l GenerationLease, o GenerationOutcome, attempt *AttemptRecord,
) (committed bool, err error) {
	state := GenerationCompleted
	if o.Result == nil {
		state = GenerationFailed
	}
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if attempt != nil {
			if err := recordAttempt(ctx, tx, attempt.Usage, attempt.Audit); err != nil {
				return err
			}
		}
		// The JSON goes as text, so the driver never encodes it again.
		tag, err := tx.Exec(ctx, `
			UPDATE gateway.generation_requests
			SET state = $4, retryable = $5, result = $6::text::json, client_metadata = $7::text::json,
				error_code = $8, lease_token = NULL, lease_until = NULL
			WHERE workspace_id = $1 AND idem_hash = $2 AND lease_token = $3 AND state = 'processing'`,
			l.Key.WorkspaceID, l.Key.IdemHash, l.Token,
			state, o.Retryable, jsonText(o.Result), jsonText(o.ClientMetadata), nullable(o.ErrorCode),
		)
		if err != nil {
			return fmt.Errorf("record: %w", err)
		}
		committed = tag.RowsAffected() == 1
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("store: finish generation: %w", err)
	}
	return committed, nil
}

// jsonText maps nil to SQL NULL and any other JSON to its text.
func jsonText(v json.RawMessage) *string {
	if v == nil {
		return nil
	}
	s := string(v)
	return &s
}

// DeleteExpiredGenerations deletes up to limit expired records and returns how many it
// deleted. It never deletes a record with a live lease: a takeover keeps expires_at, so
// such a record can expire during its provider call, and without it the next retry would pay
// again. FOR UPDATE SKIP LOCKED lets several replicas clean up at once, and skips a record
// that is being claimed or finished.
func (s *Store) DeleteExpiredGenerations(ctx context.Context, limit int) (int, error) {
	if limit < 1 {
		return 0, nil
	}
	tag, err := s.pool.Exec(ctx, `
		WITH expired AS (
			SELECT workspace_id, idem_hash FROM gateway.generation_requests
			WHERE expires_at <= now() AND (state <> 'processing' OR lease_until <= now())
			ORDER BY expires_at
			LIMIT $1
			FOR UPDATE SKIP LOCKED
		)
		DELETE FROM gateway.generation_requests g USING expired
		WHERE g.workspace_id = expired.workspace_id AND g.idem_hash = expired.idem_hash`,
		limit,
	)
	if err != nil {
		return 0, fmt.Errorf("store: delete expired generations: %w", err)
	}
	return int(tag.RowsAffected()), nil
}
