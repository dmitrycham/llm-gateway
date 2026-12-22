package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Actions of gateway.key_events.
const (
	KeyActionRevoked  = "key_revoked"
	KeyActionQuotaSet = "key_quota_set"
)

var (
	// ErrUnknownKeyID means no API key, active or revoked, has the ID.
	ErrUnknownKeyID = errors.New("store: no api key has this ID")
	// ErrKeyRevoked is SetKeyQuota's error for a revoked key.
	ErrKeyRevoked = errors.New("store: api key is revoked")
)

// The quota of a key is a token bucket: keyQuota requests at once, then one more per
// keyQuotaStep. Its state is quota_full_at, the time when the bucket is full again, so a
// request moves it one step ahead and fits while it stays within a whole bucket from now
// (keyQuotaNext <= keyQuotaLimit). $2 is the default for a key without its own quota.
//
// greatest ignores NULL, a full bucket. The integer division is on purpose: interval
// '1 minute' / 7 rounds up, so 7 steps would be longer than a minute, and the seventh request
// would be refused.
const (
	keyQuota      = `coalesce(requests_per_minute, $2::int)`
	keyQuotaStep  = `((60000000 / ` + keyQuota + `) * interval '1 microsecond')`
	keyQuotaNext  = `(greatest(quota_full_at, now()) + ` + keyQuotaStep + `)`
	keyQuotaLimit = `(now() + ` + keyQuota + ` * ` + keyQuotaStep + `)`
)

// TakeKeyRequest takes one request from the quota of the active key keyID and sets its
// last_used_at. defaultPerMinute applies to a key without a quota of its own. Zero means that
// the request may run; otherwise nothing changed, and retryAfter, at least a second, is the
// wait for the next request. A key that is not active, for example revoked since its lookup,
// is ErrKeyNotFound.
//
// One UPDATE checks and takes, so parallel requests, also those of other replicas, never get
// more than the quota: each waits for the row lock of the one before it, and PostgreSQL then
// evaluates the statement again on the new version of the row. That covers only the updated
// row, so the quota must not come from a join or a subquery, which would keep the old value.
// now() is the start of the statement's transaction, so a request that waited counts with a
// slightly older time, which can only refuse more.
func (s *Store) TakeKeyRequest(ctx context.Context, keyID uuid.UUID, defaultPerMinute int) (retryAfter time.Duration, err error) {
	tag, err := s.pool.Exec(ctx, `
		UPDATE gateway.api_keys
		SET quota_full_at = `+keyQuotaNext+`,
			last_used_at = greatest(last_used_at, now())
		WHERE id = $1 AND revoked_at IS NULL
			AND `+keyQuotaNext+` <= `+keyQuotaLimit,
		keyID, defaultPerMinute,
	)
	if err != nil {
		return 0, fmt.Errorf("store: take key request: %w", err)
	}
	if tag.RowsAffected() > 0 {
		return 0, nil
	}
	var micros int64
	err = s.pool.QueryRow(ctx, `
		SELECT (extract(epoch FROM `+keyQuotaNext+` - `+keyQuotaLimit+`) * 1000000)::bigint
		FROM gateway.api_keys
		WHERE id = $1 AND revoked_at IS NULL`,
		keyID, defaultPerMinute,
	).Scan(&micros)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrKeyNotFound
	}
	if err != nil {
		return 0, fmt.Errorf("store: read key quota: %w", err)
	}
	// The bucket may have regained a request since the UPDATE: the wait is then 0 or less, but
	// this request was still refused.
	return max(time.Duration(micros)*time.Microsecond, time.Second), nil
}

// KeyInfo is an API key as an operator sees it: never the key or its hash.
type KeyInfo struct {
	KeyID uuid.UUID
	// Prefix is the non-secret start of the key.
	Prefix          string
	ApplicationID   uuid.UUID
	ApplicationName string
	WorkspaceID     uuid.UUID
	// RequestsPerMinute is the key's own quota; nil is the gateway's default.
	RequestsPerMinute *int
	CreatedAt         time.Time
	// LastUsedAt is the last request that the quota let through; nil is never.
	LastUsedAt *time.Time
	// RevokedAt is nil for a key that is not revoked.
	RevokedAt *time.Time
	// ApplicationDisabled means that no key of the application works.
	ApplicationDisabled bool
}

// ListKeys returns the keys of one workspace, or all keys when workspaceID is invalid, oldest
// first.
func (s *Store) ListKeys(ctx context.Context, workspaceID uuid.NullUUID) ([]KeyInfo, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT k.id, k.key_prefix, a.id, a.name, a.workspace_id, k.requests_per_minute,
			k.created_at, k.last_used_at, k.revoked_at, a.disabled_at IS NOT NULL
		FROM gateway.api_keys k
		JOIN gateway.applications a ON a.id = k.application_id
		WHERE $1::uuid IS NULL OR a.workspace_id = $1::uuid
		ORDER BY k.created_at, k.id`,
		workspaceID,
	)
	if err != nil {
		return nil, fmt.Errorf("store: list keys: %w", err)
	}
	keys, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (KeyInfo, error) {
		var k KeyInfo
		err := row.Scan(&k.KeyID, &k.Prefix, &k.ApplicationID, &k.ApplicationName, &k.WorkspaceID,
			&k.RequestsPerMinute, &k.CreatedAt, &k.LastUsedAt, &k.RevokedAt, &k.ApplicationDisabled)
		return k, err //nolint:wrapcheck // wrapped below
	})
	if err != nil {
		return nil, fmt.Errorf("store: list keys: %w", err)
	}
	return keys, nil
}

// RevokeKey revokes the key keyID and records the event, in one transaction. New requests
// with the key then get 401; a running one ends normally. For a key that is already revoked
// it changes and records nothing: changed is false and revokedAt is the first time. An unknown
// ID is ErrUnknownKeyID.
func (s *Store) RevokeKey(ctx context.Context, keyID uuid.UUID) (revokedAt time.Time, changed bool, err error) {
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `
			UPDATE gateway.api_keys SET revoked_at = now()
			WHERE id = $1 AND revoked_at IS NULL
			RETURNING revoked_at`,
			keyID,
		).Scan(&revokedAt)
		if err == nil {
			changed = true
			return insertKeyEvent(ctx, tx, keyID, KeyActionRevoked, nil)
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("update: %w", err)
		}
		// A statement of its own, so it also sees a revoke that the UPDATE waited for.
		err = tx.QueryRow(ctx, `SELECT revoked_at FROM gateway.api_keys WHERE id = $1`, keyID).Scan(&revokedAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrUnknownKeyID
		}
		if err != nil {
			return fmt.Errorf("read: %w", err)
		}
		return nil
	})
	if errors.Is(err, ErrUnknownKeyID) {
		return time.Time{}, false, ErrUnknownKeyID
	}
	if err != nil {
		return time.Time{}, false, fmt.Errorf("store: revoke key: %w", err)
	}
	return revokedAt, changed, nil
}

// SetKeyQuota sets the requests per minute of the key keyID and records the event, in one
// transaction; nil is the gateway's default. The value the key already has changes and records
// nothing. An unknown ID is ErrUnknownKeyID, a revoked key ErrKeyRevoked.
//
// quota_full_at stays: the next request counts with the new quota, and a bucket is full again
// after at most one minute anyway.
func (s *Store) SetKeyQuota(ctx context.Context, keyID uuid.UUID, perMinute *int) error {
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var (
			current *int
			revoked bool
		)
		err := tx.QueryRow(ctx, `
			SELECT requests_per_minute, revoked_at IS NOT NULL FROM gateway.api_keys
			WHERE id = $1
			FOR NO KEY UPDATE`,
			keyID,
		).Scan(&current, &revoked)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return ErrUnknownKeyID
		case err != nil:
			return fmt.Errorf("read: %w", err)
		case revoked:
			return ErrKeyRevoked
		case current == nil && perMinute == nil,
			current != nil && perMinute != nil && *current == *perMinute:
			return nil
		}
		if _, err := tx.Exec(ctx, `UPDATE gateway.api_keys SET requests_per_minute = $2 WHERE id = $1`,
			keyID, perMinute,
		); err != nil {
			return fmt.Errorf("update: %w", err)
		}
		return insertKeyEvent(ctx, tx, keyID, KeyActionQuotaSet, perMinute)
	})
	for _, known := range []error{ErrUnknownKeyID, ErrKeyRevoked} {
		if errors.Is(err, known) {
			return known
		}
	}
	if err != nil {
		return fmt.Errorf("store: set key quota: %w", err)
	}
	return nil
}

// insertKeyEvent records an operator's change of an existing key inside its transaction.
// perMinute is the new quota of KeyActionQuotaSet, nil for the default and for other actions.
func insertKeyEvent(ctx context.Context, tx pgx.Tx, keyID uuid.UUID, action string, perMinute *int) error {
	if _, err := tx.Exec(ctx, `
		INSERT INTO gateway.key_events (id, workspace_id, application_id, key_id, action, requests_per_minute)
		SELECT $1::uuid, a.workspace_id, a.id, k.id, $3::text, $4::integer
		FROM gateway.api_keys k
		JOIN gateway.applications a ON a.id = k.application_id
		WHERE k.id = $2`,
		newID(), keyID, action, perMinute,
	); err != nil {
		return fmt.Errorf("event: %w", err)
	}
	return nil
}
