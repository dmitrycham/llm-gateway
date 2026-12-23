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

// States of app.idempotency_keys.
const (
	keyInProgress      = "in_progress"
	keyCompleted       = "completed"
	keyFailedRetryable = "failed_retryable"
	keyFailedFinal     = "failed_final"
)

// ErrLeaseLost means that the run no longer holds its key: the lease ended and another run took the
// key over.
var ErrLeaseLost = errors.New("store: idempotency lease lost")

// NewClaim is what ClaimKey needs.
type NewClaim struct {
	WorkspaceID uuid.UUID
	// KeyHash and RequestHash are 32 bytes each.
	KeyHash     []byte
	RequestHash []byte
	// LockFor is how long the run holds the key.
	LockFor time.Duration
	// Lifetime is how long the key is known, from the start of this run.
	Lifetime time.Duration
}

// ClaimState is what ClaimKey decided.
type ClaimState int

const (
	// ClaimRun: the caller holds the key until the lease ends, and has to finish the run with
	// CompleteKey or FailKey.
	ClaimRun ClaimState = iota + 1
	// ClaimStored: the key has an answer (Claim.Response).
	ClaimStored
	// ClaimInProgress: another run holds the key for Claim.LockLeft.
	ClaimInProgress
	// ClaimReused: the key belongs to another request.
	ClaimReused
)

// Claim is the result of ClaimKey.
type Claim struct {
	State ClaimState
	// Run is set for ClaimRun.
	Run KeyRun
	// Response is set for ClaimStored.
	Response StoredResponse
	// LockLeft is set for ClaimInProgress. It is never negative.
	LockLeft time.Duration
}

// KeyRun names one run of a key. The lease token keeps a run that lost its lease from writing its
// outcome over the one of the next run.
type KeyRun struct {
	WorkspaceID uuid.UUID
	KeyHash     []byte
	LeaseToken  uuid.UUID
}

// StoredResponse is the answer that a retry gets again. Body is a JSON object.
type StoredResponse struct {
	Status int
	Body   json.RawMessage
}

// ClaimKey gives the key to the caller when it is new or has expired, or when its last run failed
// with a retryable error or lost its lease. An expired key with a live lease is still in use.
func (s *Store) ClaimKey(ctx context.Context, c NewClaim) (Claim, error) {
	var claim Claim
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var err error
		claim, err = claimKey(ctx, tx, c)
		return err
	})
	if err != nil {
		return Claim{}, fmt.Errorf("store: claim key: %w", err)
	}
	return claim, nil
}

func claimKey(ctx context.Context, tx pgx.Tx, c NewClaim) (Claim, error) {
	run := KeyRun{WorkspaceID: c.WorkspaceID, KeyHash: c.KeyHash}
	err := tx.QueryRow(ctx, `
		INSERT INTO app.idempotency_keys AS k
			(workspace_id, key_hash, request_hash, state, lease_token, locked_until, expires_at)
		VALUES ($1, $2, $3, 'in_progress', gen_random_uuid(),
			clock_timestamp() + make_interval(secs => $4::double precision),
			clock_timestamp() + make_interval(secs => $5::double precision))
		ON CONFLICT (workspace_id, key_hash) DO UPDATE
		SET request_hash = EXCLUDED.request_hash, state = 'in_progress', lease_token = EXCLUDED.lease_token,
			locked_until = EXCLUDED.locked_until, expires_at = EXCLUDED.expires_at,
			response_status = NULL, response = NULL
		WHERE (k.state <> 'in_progress' OR k.locked_until <= clock_timestamp())
			AND (k.expires_at <= clock_timestamp()
				OR (k.request_hash = EXCLUDED.request_hash AND k.state IN ('in_progress', 'failed_retryable')))
		RETURNING lease_token`,
		c.WorkspaceID, c.KeyHash, c.RequestHash, seconds(c.LockFor), seconds(c.Lifetime),
	).Scan(&run.LeaseToken)
	if err == nil {
		return Claim{State: ClaimRun, Run: run}, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return Claim{}, fmt.Errorf("upsert: %w", err)
	}

	// Somebody else has the key. The conflict has locked the row, so it cannot change or go before
	// this statement reads it.
	var (
		sameRequest bool
		state       string
		status      *int16
		response    []byte
		lockLeft    float64
	)
	if err := tx.QueryRow(ctx, `
		SELECT request_hash = $3, state, response_status, response,
			GREATEST(COALESCE(extract(epoch FROM locked_until - clock_timestamp()), 0), 0)::double precision
		FROM app.idempotency_keys
		WHERE workspace_id = $1 AND key_hash = $2`,
		c.WorkspaceID, c.KeyHash, c.RequestHash,
	).Scan(&sameRequest, &state, &status, &response, &lockLeft); err != nil {
		return Claim{}, fmt.Errorf("read: %w", err)
	}
	switch {
	case !sameRequest:
		return Claim{State: ClaimReused}, nil
	case state == keyCompleted, state == keyFailedFinal:
		return Claim{State: ClaimStored, Response: StoredResponse{Status: int(deref(status)), Body: response}}, nil
	}
	return Claim{State: ClaimInProgress, LockLeft: time.Duration(lockLeft * float64(time.Second))}, nil
}

// CompleteKey stores the answer of the run and its audit event in one transaction, so a stored
// answer always has its audit row. ErrLeaseLost means that nothing was written.
func (s *Store) CompleteKey(ctx context.Context, run KeyRun, response StoredResponse, e AuditEvent) error {
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		updated, err := finishKey(ctx, tx, run, keyCompleted, &response)
		if err != nil {
			return err
		}
		if !updated {
			return ErrLeaseLost
		}
		return insertAudit(ctx, tx, e)
	})
	if errors.Is(err, ErrLeaseLost) {
		return ErrLeaseLost
	}
	if err != nil {
		return fmt.Errorf("store: complete key: %w", err)
	}
	return nil
}

// FailKey ends a run without a result. With a final answer the same key gets it again; with nil the
// same key runs again. A run that lost its lease changes nothing, which is not an error.
func (s *Store) FailKey(ctx context.Context, run KeyRun, final *StoredResponse) error {
	state := keyFailedRetryable
	if final != nil {
		state = keyFailedFinal
	}
	if _, err := finishKey(ctx, s.pool, run, state, final); err != nil {
		return fmt.Errorf("store: fail key: %w", err)
	}
	return nil
}

// finishKey ends the run and reports whether it still held the key.
func finishKey(ctx context.Context, db execer, run KeyRun, state string, response *StoredResponse) (bool, error) {
	var (
		status *int
		body   *string
	)
	if response != nil {
		text := string(response.Body)
		status, body = &response.Status, &text
	}
	tag, err := db.Exec(ctx, `
		UPDATE app.idempotency_keys
		SET state = $4, lease_token = NULL, locked_until = NULL,
			response_status = $5::smallint, response = $6::text::jsonb
		WHERE workspace_id = $1 AND key_hash = $2 AND lease_token = $3 AND state = $7`,
		run.WorkspaceID, run.KeyHash, run.LeaseToken, state, status, body, keyInProgress)
	if err != nil {
		return false, fmt.Errorf("finish: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// DeleteExpiredKeys removes at most 100 expired keys, of any workspace. A run adds at most one row,
// so the table cannot grow without end.
//
// It is a statement of its own and never part of the transaction of a claim: two claims that each
// delete the row that the other one wants would deadlock.
func (s *Store) DeleteExpiredKeys(ctx context.Context) error {
	if _, err := s.pool.Exec(ctx, `
		DELETE FROM app.idempotency_keys
		WHERE (workspace_id, key_hash) IN (
			SELECT workspace_id, key_hash FROM app.idempotency_keys
			WHERE expires_at <= now() AND (state <> 'in_progress' OR locked_until <= now())
			ORDER BY expires_at
			LIMIT 100
			FOR UPDATE SKIP LOCKED)`,
	); err != nil {
		return fmt.Errorf("store: delete expired keys: %w", err)
	}
	return nil
}
