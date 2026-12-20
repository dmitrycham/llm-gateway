package store

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Budget scopes (gateway.budget_periods.scope_type): workspace and indexing have monthly
// periods, site daily ones. An attempt reserves in the period of its workspace (or of the
// workspace's indexing), and also in its site's when the call has a site.
//
// Lock order of period rows: every transaction locks workspace and indexing periods before
// site periods, and by ID inside each group. Reserve, the settlement, ReleaseReservation and
// ReapExpiredReservations all follow it; nothing else keeps them from deadlocking.
const (
	ScopeWorkspace = "workspace"
	ScopeSite      = "site"
	ScopeIndexing  = "indexing"
)

// Scopes are the scopes the gateway reserves and `gateway budget` manages.
var Scopes = []string{ScopeWorkspace, ScopeSite, ScopeIndexing}

const (
	// OutcomeUnknown is the outcome of an attempt the reaper settled: its request ended
	// without recording it, so whether the provider billed it is unknown (spec §6.4).
	OutcomeUnknown = "unknown"
	// ErrorReservationExpired is the error code of such an attempt.
	ErrorReservationExpired = "reservation_expired"
	// usageSourceEstimated marks the reaper's token counts: the reservation's estimate.
	usageSourceEstimated = "estimated"
)

// periodStart returns the SQL expression of the start of a scope's current period, in UTC:
// today for a site, the first day of the month for any other scope. now() is the
// transaction's start, so every statement of one transaction agrees. It returns one of two
// constants and never puts scope into the SQL text.
func periodStart(scope string) string {
	if scope == ScopeSite {
		return `(now() AT TIME ZONE 'UTC')::date`
	}
	return `date_trunc('month', now() AT TIME ZONE 'UTC')::date`
}

// Limits are a scope's budget limits. USD is decimal text such as "10" or "0.5"; "" means
// no USD limit. Tokens nil means no token limit. Never both unset where a limit is stored.
type Limits struct {
	USD    string
	Tokens *int64
}

// Unset reports that l has neither limit.
func (l Limits) Unset() bool {
	return l.USD == "" && l.Tokens == nil
}

// LimitsChange is a change of a scope's limits: SetUSD and SetTokens tell which of Limits
// to store (an empty one removes that limit); the other one keeps its value.
type LimitsChange struct {
	Limits

	SetUSD, SetTokens bool
}

// The limits lock of scope $1 and scope ID $2, held until the transaction ends.
// SetBudgetLimits takes it exclusively; Reserve takes it shared, so reservations do not
// wait for each other here. Without it, SetBudgetLimits could miss the period that a
// concurrent Reserve has inserted but not committed, and that period would keep the old
// limits until it ends. Two scopes with the same hash only wait for each other.
const (
	limitsLockKey    = `hashtextextended('budget_limits:' || $1::text || ':' || $2::uuid::text, 0)`
	limitsLock       = `SELECT pg_advisory_xact_lock(` + limitsLockKey + `)`
	limitsLockShared = `SELECT pg_advisory_xact_lock_shared(` + limitsLockKey + `)`
)

// ErrNoLimit is SetBudgetLimits' error for limits with neither a USD nor a token limit.
var ErrNoLimit = errors.New("store: a budget needs a USD or a token limit")

// ReserveRequest is the attempt that Reserve reserves the worst-case cost of.
type ReserveRequest struct {
	// Scope is ScopeWorkspace or ScopeIndexing.
	Scope string
	// ScopeID is the workspace ID, for both scopes.
	ScopeID uuid.UUID
	// Site is the site budget that the attempt also reserves in; nil for a call without a
	// site. Only with ScopeWorkspace.
	Site        *SiteBudget
	WorkspaceID uuid.UUID
	// ApplicationID is invalid (NULL) for internal calls.
	ApplicationID uuid.NullUUID
	RequestID     string
	Operation     string
	// Provider and Model are the provider and its own model name, as in the usage row.
	Provider string
	Model    string
	// Attempt is the request-wide 1-based attempt number.
	Attempt int16
	// InputTokens is the upper bound of the input (budget.EstimateChatInput, EstimateTexts).
	InputTokens int64
	// OutputTokens is the attempt's max output tokens.
	OutputTokens int64
	// TTL is how long the reservation lives before the reaper may settle it.
	TTL time.Duration
}

// SiteBudget is a site and the limits of its new daily period when it has no budget_limits
// row.
type SiteBudget struct {
	ID       uuid.UUID
	Defaults Limits
}

// BudgetExceededError is a refusal of Reserve; Scope names the period that refused.
type BudgetExceededError struct {
	Scope string
}

func (e *BudgetExceededError) Error() string {
	return "store: budget exceeded: " + e.Scope
}

// Reserve reserves the worst-case cost of one attempt in the current period of its scope,
// and in that of its site when r.Site is set, in one transaction (spec §6.4), and returns
// the reservation's ID. It first takes the shared limits lock of each scope, before any row
// lock, so a concurrent SetBudgetLimits of either runs entirely before or after it.
//
//  1. The price of the provider model (lookupPrice). Without one the price is unknown: the
//     reservation has no USD amount and only the token limit applies.
//  2. The amounts, in SQL: input + output tokens, and their cost with the input priced at
//     the highest of the input, cache write and cache read prices (spec §6.3).
//  3. The same amounts in each period (reservePeriod): the workspace's (or indexing) first,
//     then the site's, which is the lock order above. So with both exhausted the workspace
//     refuses. A refusal is a *BudgetExceededError with the scope of that period, and
//     nothing is written: a refusal by the site also undoes the workspace's part.
//  4. One reservation row for both periods, which expires after TTL.
//
// An ID returned together with an error means that the outcome of the COMMIT is unknown: the
// reservation may exist, and the caller must release it (ReleaseReservation). Every other
// error returns uuid.Nil, and then no reservation exists.
func (s *Store) Reserve(ctx context.Context, r ReserveRequest, defaults Limits) (uuid.UUID, error) {
	if r.InputTokens < 0 || r.OutputTokens < 0 {
		return uuid.Nil, fmt.Errorf("store: reserve: negative token count (%d, %d)", r.InputTokens, r.OutputTokens)
	}
	if r.TTL <= 0 {
		return uuid.Nil, fmt.Errorf("store: reserve: ttl must be above 0, got %s", r.TTL)
	}
	if r.Site != nil && r.Scope != ScopeWorkspace {
		return uuid.Nil, fmt.Errorf("store: reserve: a site budget needs scope %s, got %q", ScopeWorkspace, r.Scope)
	}
	id := newID()
	// committing is set when only the COMMIT is left to fail.
	committing := false
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, limitsLockShared, r.Scope, r.ScopeID); err != nil {
			return fmt.Errorf("lock limits: %w", err)
		}
		if r.Site != nil {
			if _, err := tx.Exec(ctx, limitsLockShared, ScopeSite, r.Site.ID); err != nil {
				return fmt.Errorf("lock site limits: %w", err)
			}
		}
		var (
			priceID   uuid.NullUUID
			amountUSD *string
		)
		err := tx.QueryRow(ctx, `
			SELECT p.id, round(($1::bigint * GREATEST(p.input_per_1m_usd, p.cache_write_per_1m_usd,
					p.cache_read_per_1m_usd) + $2::bigint * p.output_per_1m_usd) / 1000000, 9)::text
			`+priceLookup(3, 4),
			r.InputTokens, r.OutputTokens, r.Provider, r.Model,
		).Scan(&priceID, &amountUSD)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("price: %w", err)
		}
		amountTokens := r.InputTokens + r.OutputTokens

		periodID, err := reservePeriod(ctx, tx, r.Scope, r.ScopeID, defaults, amountUSD, amountTokens)
		if err != nil {
			return err
		}
		var siteID, sitePeriodID uuid.NullUUID
		if r.Site != nil {
			sitePeriod, err := reservePeriod(ctx, tx, ScopeSite, r.Site.ID, r.Site.Defaults, amountUSD, amountTokens)
			if err != nil {
				return err
			}
			siteID = uuid.NullUUID{UUID: r.Site.ID, Valid: true}
			sitePeriodID = uuid.NullUUID{UUID: sitePeriod, Valid: true}
		}

		if _, err := tx.Exec(ctx, `
			INSERT INTO gateway.budget_reservations
				(id, budget_period_id, workspace_id, application_id, request_id, operation, provider, model,
				 attempt, price_id, input_tokens, output_tokens, amount_tokens, amount_usd, expires_at,
				 site_id, site_period_id)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14::text::numeric,
				now() + $15::double precision * interval '1 millisecond', $16, $17)`,
			id, periodID, r.WorkspaceID, r.ApplicationID, r.RequestID, r.Operation, r.Provider, r.Model,
			r.Attempt, priceID, r.InputTokens, r.OutputTokens, amountTokens, amountUSD, r.TTL.Milliseconds(),
			siteID, sitePeriodID,
		); err != nil {
			return fmt.Errorf("reservation: %w", err)
		}
		committing = true
		return nil
	})
	if err != nil {
		if be, ok := errors.AsType[*BudgetExceededError](err); ok {
			return uuid.Nil, be
		}
		err = fmt.Errorf("store: reserve: %w", err)
		if committing {
			return id, err
		}
		return uuid.Nil, err
	}
	return id, nil
}

// reservePeriod reserves the amounts in the current period of one scope, inside the
// transaction of Reserve, and returns the period's ID. amountUSD is nil for a model without
// a price.
//
//  1. The period row, created when it does not exist yet from the scope's budget_limits
//     row, or from defaults when the scope has none.
//  2. The guarded UPDATE: it adds the amounts only while spent + reserved + amount stays
//     within every limit, and refuses an unpriced attempt in a period without a token
//     limit, so a paid call is never unbounded. The UPDATE locks the period row until
//     commit, which serialises the reservations of one period. Zero rows is a refusal:
//     *BudgetExceededError.
func reservePeriod(ctx context.Context, tx pgx.Tx, scope string, scopeID uuid.UUID, defaults Limits,
	amountUSD *string, amountTokens int64,
) (uuid.UUID, error) {
	if _, err := tx.Exec(ctx, `
		INSERT INTO gateway.budget_periods (id, scope_type, scope_id, period_start, limit_usd, limit_tokens)
		SELECT $1, $2, $3, `+periodStart(scope)+`,
			CASE WHEN l.scope_id IS NULL THEN NULLIF($4::text, '')::numeric ELSE l.limit_usd END,
			CASE WHEN l.scope_id IS NULL THEN $5::bigint ELSE l.limit_tokens END
		FROM (SELECT 1) AS one
		LEFT JOIN gateway.budget_limits l ON l.scope_type = $2 AND l.scope_id = $3
		ON CONFLICT (scope_type, scope_id, period_start) DO NOTHING`,
		newID(), scope, scopeID, defaults.USD, defaults.Tokens,
	); err != nil {
		return uuid.Nil, fmt.Errorf("%s period: %w", scope, err)
	}

	var id uuid.UUID
	err := tx.QueryRow(ctx, `
		UPDATE gateway.budget_periods
		SET reserved_usd = reserved_usd + COALESCE($3::text::numeric, 0),
			reserved_tokens = reserved_tokens + $4::bigint
		WHERE scope_type = $1 AND scope_id = $2 AND period_start = `+periodStart(scope)+`
			AND (limit_usd IS NULL OR $3::text::numeric IS NULL
				OR spent_usd + reserved_usd + $3::text::numeric <= limit_usd)
			AND (limit_tokens IS NULL OR spent_tokens + reserved_tokens + $4::bigint <= limit_tokens)
			AND ($3::text::numeric IS NOT NULL OR limit_tokens IS NOT NULL)
		RETURNING id`,
		scope, scopeID, amountUSD, amountTokens,
	).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, &BudgetExceededError{Scope: scope}
	}
	if err != nil {
		return uuid.Nil, fmt.Errorf("reserve in %s period: %w", scope, err)
	}
	return id, nil
}

// settlement is what one reservation changes in each of its periods when it ends: the
// reserved amounts leave reserved, and the charge goes to spent. USD amounts are decimal
// text; nil counts as 0 (a model without a price).
type settlement struct {
	reservedUSD    *string
	reservedTokens int64
	chargeUSD      *string
	chargeTokens   int64
}

// settlePeriod applies c to one period. It finds the period by ID, so a reservation settles
// where it reserved, also after that period has ended.
func settlePeriod(ctx context.Context, tx pgx.Tx, periodID uuid.UUID, c settlement) error {
	if _, err := tx.Exec(ctx, `
		UPDATE gateway.budget_periods
		SET reserved_usd = reserved_usd - COALESCE($2::text::numeric, 0),
			reserved_tokens = reserved_tokens - $3::bigint,
			spent_usd = spent_usd + COALESCE($4::text::numeric, 0),
			spent_tokens = spent_tokens + $5::bigint
		WHERE id = $1`,
		periodID, c.reservedUSD, c.reservedTokens, c.chargeUSD, c.chargeTokens,
	); err != nil {
		return fmt.Errorf("period: %w", err)
	}
	return nil
}

// settlePeriods applies c to both periods of one reservation in the lock order: periodID,
// then sitePeriodID, which is invalid for a reservation without a site.
func settlePeriods(ctx context.Context, tx pgx.Tx, periodID uuid.UUID, sitePeriodID uuid.NullUUID, c settlement) error {
	if err := settlePeriod(ctx, tx, periodID, c); err != nil {
		return err
	}
	if !sitePeriodID.Valid {
		return nil
	}
	return settlePeriod(ctx, tx, sitePeriodID.UUID, c)
}

// ReleaseReservation removes a reservation whose attempt never started and takes its
// amounts out of reserved in each of its periods, without a charge and without a usage row.
// A reservation that is already gone (the reaper settled it) changes nothing.
func (s *Store) ReleaseReservation(ctx context.Context, id uuid.UUID) error {
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var (
			periodID     uuid.UUID
			sitePeriodID uuid.NullUUID
			amountUSD    *string
			amountTokens int64
		)
		err := tx.QueryRow(ctx, `
			DELETE FROM gateway.budget_reservations WHERE id = $1
			RETURNING budget_period_id, site_period_id, amount_usd::text, amount_tokens`,
			id,
		).Scan(&periodID, &sitePeriodID, &amountUSD, &amountTokens)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("reservation: %w", err)
		}
		return settlePeriods(ctx, tx, periodID, sitePeriodID,
			settlement{reservedUSD: amountUSD, reservedTokens: amountTokens})
	})
	if err != nil {
		return fmt.Errorf("store: release reservation: %w", err)
	}
	return nil
}

// priceLookup is the FROM clause that selects the price row p of the provider and the model
// in the placeholders numbered provider and model: the exact model row over the provider's
// '*' row, then the latest valid_from that is not in the future. Locality plays no part: a
// local model is priced by its provider's row like any other.
func priceLookup(provider, model int) string {
	return fmt.Sprintf(`
	FROM gateway.model_prices p
	WHERE p.provider = $%[1]d AND p.model IN ($%[2]d::text, '*') AND p.valid_from <= now()
	ORDER BY (p.model = $%[2]d::text) DESC, p.valid_from DESC
	LIMIT 1`, provider, model)
}

// usageCost is the cost of reported usage at price row p, rounded to the scale of the cost
// columns: $1 input, $2 output, $3 cache write and $4 cache read tokens, each at its own
// price.
const usageCost = `round(($1::bigint * p.input_per_1m_usd + $2::bigint * p.output_per_1m_usd
	+ $3::bigint * p.cache_write_per_1m_usd + $4::bigint * p.cache_read_per_1m_usd) / 1000000, 9)::text`

// settleAndInsertUsage writes the usage row of attempt e with its price and cost, and
// settles its reservation, inside tx. All money arithmetic is SQL numeric; cost is decimal
// text.
//
//   - With a reservation that still exists: the reservation row is deleted, its amounts
//     leave reserved, and the attempt's cost goes to spent, in each of its periods: the
//     reserved amounts when ChargeReserved is set, otherwise the reported usage at the
//     reservation's price (NULL cost and token-only charge without one). The usage row gets
//     that price.
//   - With a reservation the reaper has already settled: the reaper charged the reserved
//     amount and wrote an 'unknown' usage row, so no period changes here; the attempt gets
//     a second usage row, at its real cost. The reservation TTL outlasts every request, so
//     this is practically impossible.
//   - Without a reservation (a local model, embeddings): the price comes from the lookup
//     and the cost from the reported usage; ChargeReserved is ignored, as nothing was
//     reserved.
func settleAndInsertUsage(ctx context.Context, tx pgx.Tx, e UsageEvent) (uuid.UUID, error) {
	in, out := int64(e.InputTokens), int64(e.OutputTokens)
	cacheWrite, cacheRead := int64(e.CacheWriteTokens), int64(e.CacheReadTokens)
	if e.ReservationID.Valid {
		var (
			periodID     uuid.UUID
			sitePeriodID uuid.NullUUID
			priceID      uuid.NullUUID
			amountUSD    *string
			amountTokens int64
		)
		err := tx.QueryRow(ctx, `
			DELETE FROM gateway.budget_reservations WHERE id = $1
			RETURNING budget_period_id, site_period_id, price_id, amount_usd::text, amount_tokens`,
			e.ReservationID.UUID,
		).Scan(&periodID, &sitePeriodID, &priceID, &amountUSD, &amountTokens)
		switch {
		case err == nil:
			cost, tokens := amountUSD, amountTokens
			if !e.ChargeReserved {
				tokens = in + out + cacheWrite + cacheRead
				cost = nil
				if priceID.Valid {
					if err := tx.QueryRow(ctx, `SELECT `+usageCost+` FROM gateway.model_prices p WHERE p.id = $5`,
						in, out, cacheWrite, cacheRead, priceID.UUID,
					).Scan(&cost); err != nil {
						return uuid.Nil, fmt.Errorf("store: settle reservation: %w", err)
					}
				}
			}
			if err := settlePeriods(ctx, tx, periodID, sitePeriodID, settlement{
				reservedUSD: amountUSD, reservedTokens: amountTokens, chargeUSD: cost, chargeTokens: tokens,
			}); err != nil {
				return uuid.Nil, fmt.Errorf("store: settle reservation: %w", err)
			}
			return insertUsageEvent(ctx, tx, e, cost, priceID)
		case errors.Is(err, pgx.ErrNoRows):
			// The reaper took it; priced below like an attempt without a reservation.
		default:
			return uuid.Nil, fmt.Errorf("store: settle reservation: %w", err)
		}
	}
	var (
		priceID uuid.NullUUID
		cost    *string
	)
	err := tx.QueryRow(ctx, `SELECT p.id, `+usageCost+priceLookup(5, 6),
		in, out, cacheWrite, cacheRead, e.Provider, e.Model,
	).Scan(&priceID, &cost)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, fmt.Errorf("store: price usage: %w", err)
	}
	return insertUsageEvent(ctx, tx, e, cost, priceID)
}

// reaped is a reservation that ReapExpiredReservations removed.
type reaped struct {
	periodID uuid.UUID
	// siteID and sitePeriodID are invalid for a reservation without a site.
	siteID        uuid.NullUUID
	sitePeriodID  uuid.NullUUID
	workspaceID   uuid.UUID
	applicationID uuid.NullUUID
	requestID     string
	operation     string
	provider      string
	model         string
	attempt       int16
	priceID       uuid.NullUUID
	inputTokens   int64
	outputTokens  int64
	amountTokens  int64
	amountUSD     *string
	latencyMs     int32
}

// settlement charges the reserved amounts.
func (r reaped) settlement() settlement {
	return settlement{
		reservedUSD: r.amountUSD, reservedTokens: r.amountTokens, chargeUSD: r.amountUSD, chargeTokens: r.amountTokens,
	}
}

// ReapExpiredReservations settles up to limit expired reservations in one transaction
// (spec §6.4 step 5) and returns how many it settled. Each one left by a request that
// never recorded its attempt (a killed process) is charged its reserved amount: the
// amounts move from reserved to spent in each of its periods, and one usage row with
// outcome unknown, error code reservation_expired and usage_source estimated records the
// attempt with its estimate and its site. No audit event: there is no prompt hash, and the
// attempt's outcome is unknown.
//
// FOR UPDATE SKIP LOCKED lets several replicas reap at once, and skips a reservation that
// RecordAttempt is settling (its DELETE holds the row lock). One batch holds many
// reservations, so it updates their periods in two passes, in the lock order (see the
// scopes above): all workspace and indexing periods by ID, then all site periods by ID.
// Settling one reservation after the other would lock a site period before the next
// workspace period, and could deadlock with a Reserve, a settlement or another reaper.
func (s *Store) ReapExpiredReservations(ctx context.Context, limit int) (int, error) {
	if limit < 1 {
		return 0, nil
	}
	var n int
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			WITH expired AS (
				SELECT id FROM gateway.budget_reservations
				WHERE expires_at < now()
				ORDER BY expires_at
				LIMIT $1
				FOR UPDATE SKIP LOCKED
			)
			DELETE FROM gateway.budget_reservations r USING expired WHERE r.id = expired.id
			RETURNING r.budget_period_id, r.site_id, r.site_period_id,
				r.workspace_id, r.application_id, r.request_id, r.operation,
				r.provider, r.model, r.attempt, r.price_id, r.input_tokens, r.output_tokens,
				r.amount_tokens, r.amount_usd::text,
				LEAST(GREATEST(extract(epoch FROM now() - r.created_at) * 1000, 0), 2147483647)::integer`,
			limit,
		)
		if err != nil {
			return fmt.Errorf("delete: %w", err)
		}
		list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (reaped, error) {
			var r reaped
			err := row.Scan(&r.periodID, &r.siteID, &r.sitePeriodID,
				&r.workspaceID, &r.applicationID, &r.requestID, &r.operation,
				&r.provider, &r.model, &r.attempt, &r.priceID, &r.inputTokens, &r.outputTokens,
				&r.amountTokens, &r.amountUSD, &r.latencyMs)
			return r, err //nolint:wrapcheck // wrapped below
		})
		if err != nil {
			return fmt.Errorf("delete: %w", err)
		}
		slices.SortFunc(list, func(a, b reaped) int { return slices.Compare(a.periodID[:], b.periodID[:]) })
		for _, r := range list {
			if err := settlePeriod(ctx, tx, r.periodID, r.settlement()); err != nil {
				return err
			}
		}
		withSite := slices.DeleteFunc(slices.Clone(list), func(r reaped) bool { return !r.sitePeriodID.Valid })
		slices.SortFunc(withSite, func(a, b reaped) int {
			return slices.Compare(a.sitePeriodID.UUID[:], b.sitePeriodID.UUID[:])
		})
		for _, r := range withSite {
			if err := settlePeriod(ctx, tx, r.sitePeriodID.UUID, r.settlement()); err != nil {
				return fmt.Errorf("site: %w", err)
			}
		}
		for _, r := range list {
			if _, err := insertUsageEvent(ctx, tx, UsageEvent{
				WorkspaceID:   r.workspaceID,
				ApplicationID: r.applicationID,
				SiteID:        r.siteID,
				RequestID:     r.requestID,
				Operation:     r.operation,
				Provider:      r.provider,
				Model:         r.model,
				Attempt:       r.attempt,
				LatencyMs:     r.latencyMs,
				Outcome:       OutcomeUnknown,
				ErrorCode:     ErrorReservationExpired,
				InputTokens:   clampInt64(r.inputTokens),
				OutputTokens:  clampInt64(r.outputTokens),
				UsageSource:   usageSourceEstimated,
			}, r.amountUSD, r.priceID); err != nil {
				return err
			}
		}
		n = len(list)
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("store: reap reservations: %w", err)
	}
	return n, nil
}

// clampInt64 converts a token count to the int32 of the usage columns, as ClampTokens.
func clampInt64(n int64) int32 {
	return int32(min(max(n, 0), math.MaxInt32)) //nolint:gosec // clamped to the int32 range
}

// SetBudgetLimits changes the limits of a scope and applies them to the scope's current
// period, if it exists, in one transaction: a new limit holds at once. A period created
// later copies them. It returns the stored limits.
//
// A limit that c does not set keeps the value in force: the stored one; for a scope without
// stored limits, the one of its current period; without a period, the one of defaults (what
// Reserve would give its next period). So setting one limit never removes the other. A
// result with neither a USD nor a token limit is ErrNoLimit, and nothing is written.
//
// The exclusive limits lock makes concurrent changes of one scope run in turn, so each one
// merges into the result of the other.
func (s *Store) SetBudgetLimits(ctx context.Context, scope string, scopeID uuid.UUID, c LimitsChange,
	defaults Limits,
) (Limits, error) {
	if c.SetUSD && c.SetTokens && c.Unset() {
		return Limits{}, ErrNoLimit
	}
	var stored Limits
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, limitsLock, scope, scopeID); err != nil {
			return fmt.Errorf("lock limits: %w", err)
		}
		l, err := limitsInForce(ctx, tx, scope, scopeID, defaults)
		if err != nil {
			return err
		}
		if c.SetUSD {
			l.USD = c.USD
		}
		if c.SetTokens {
			l.Tokens = c.Tokens
		}
		if l.Unset() {
			return ErrNoLimit
		}
		var usd *string
		if err := tx.QueryRow(ctx, `
			INSERT INTO gateway.budget_limits (scope_type, scope_id, limit_usd, limit_tokens)
			VALUES ($1, $2, NULLIF($3::text, '')::numeric, $4::bigint)
			ON CONFLICT (scope_type, scope_id) DO UPDATE
			SET limit_usd = EXCLUDED.limit_usd, limit_tokens = EXCLUDED.limit_tokens, updated_at = now()
			RETURNING limit_usd::text, limit_tokens`,
			scope, scopeID, l.USD, l.Tokens,
		).Scan(&usd, &stored.Tokens); err != nil {
			return fmt.Errorf("limits: %w", err)
		}
		stored.USD = deref(usd)
		// >=, not =: now() is when this transaction started, and while it waited for the lock
		// a Reserve may have created the period of a new month, or of a site's new day.
		if _, err := tx.Exec(ctx, `
			UPDATE gateway.budget_periods
			SET limit_usd = NULLIF($3::text, '')::numeric, limit_tokens = $4::bigint
			WHERE scope_type = $1 AND scope_id = $2 AND period_start >= `+periodStart(scope),
			scope, scopeID, l.USD, l.Tokens,
		); err != nil {
			return fmt.Errorf("current period: %w", err)
		}
		return nil
	})
	if errors.Is(err, ErrNoLimit) {
		return Limits{}, ErrNoLimit
	}
	if err != nil {
		return Limits{}, fmt.Errorf("store: set budget limits: %w", err)
	}
	return stored, nil
}

// limitsInForce returns the limits a scope has now: its stored ones, else those of its
// current period, else defaults.
func limitsInForce(ctx context.Context, tx pgx.Tx, scope string, scopeID uuid.UUID, defaults Limits) (Limits, error) {
	var (
		l   Limits
		usd *string
	)
	err := tx.QueryRow(ctx, `
		SELECT l.limit_usd::text, l.limit_tokens
		FROM (
			SELECT 1 AS priority, limit_usd, limit_tokens FROM gateway.budget_limits
			WHERE scope_type = $1 AND scope_id = $2
			UNION ALL
			SELECT 2, limit_usd, limit_tokens FROM gateway.budget_periods
			WHERE scope_type = $1 AND scope_id = $2 AND period_start = `+periodStart(scope)+`
		) AS l
		ORDER BY l.priority
		LIMIT 1`,
		scope, scopeID,
	).Scan(&usd, &l.Tokens)
	if errors.Is(err, pgx.ErrNoRows) {
		return defaults, nil
	}
	if err != nil {
		return Limits{}, fmt.Errorf("limits in force: %w", err)
	}
	l.USD = deref(usd)
	return l, nil
}

// BudgetStatus is a scope's stored limits and its current period.
type BudgetStatus struct {
	// Limits is the scope's budget_limits row; nil when it has none (the env defaults
	// apply to its next period).
	Limits *Limits
	// Period is the current period; nil when no attempt has reserved in it yet.
	Period *BudgetPeriod
}

// BudgetPeriod is one period row. USD amounts are decimal text.
type BudgetPeriod struct {
	// Start is the first day of the period (UTC), as YYYY-MM-DD.
	Start          string
	Limits         Limits
	ReservedUSD    string
	SpentUSD       string
	ReservedTokens int64
	SpentTokens    int64
}

// BudgetStatus returns the limits row and the current period of a scope.
func (s *Store) BudgetStatus(ctx context.Context, scope string, scopeID uuid.UUID) (BudgetStatus, error) {
	var (
		st     BudgetStatus
		usd    *string
		tokens *int64
	)
	err := s.pool.QueryRow(ctx, `
		SELECT limit_usd::text, limit_tokens FROM gateway.budget_limits WHERE scope_type = $1 AND scope_id = $2`,
		scope, scopeID,
	).Scan(&usd, &tokens)
	switch {
	case err == nil:
		st.Limits = &Limits{USD: deref(usd), Tokens: tokens}
	case !errors.Is(err, pgx.ErrNoRows):
		return BudgetStatus{}, fmt.Errorf("store: budget status: %w", err)
	}

	var p BudgetPeriod
	err = s.pool.QueryRow(ctx, `
		SELECT period_start::text, limit_usd::text, limit_tokens, reserved_usd::text, spent_usd::text,
			reserved_tokens, spent_tokens
		FROM gateway.budget_periods
		WHERE scope_type = $1 AND scope_id = $2 AND period_start = `+periodStart(scope),
		scope, scopeID,
	).Scan(&p.Start, &usd, &p.Limits.Tokens, &p.ReservedUSD, &p.SpentUSD, &p.ReservedTokens, &p.SpentTokens)
	switch {
	case err == nil:
		p.Limits.USD = deref(usd)
		st.Period = &p
	case !errors.Is(err, pgx.ErrNoRows):
		return BudgetStatus{}, fmt.Errorf("store: budget status: %w", err)
	}
	return st, nil
}

// deref maps a NULL text to "".
func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
