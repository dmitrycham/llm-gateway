package store_test

import (
	"cmp"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/pii"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/store"
)

// The budget DB tests use the same database as the others (GATEWAY_TEST_DATABASE_URL, skipped
// without it). Every test uses a fresh workspace and its own provider name, so a price row
// of one test never prices another test's attempts, and they are safe to rerun.
//
// Money is compared in SQL (sameNumber), never as float64, as in the code under test.

func newWorkspace() uuid.UUID { return uuid.Must(uuid.NewV7()) }

func uniq(prefix string) string { return prefix + "-" + uuid.NewString()[:8] }

func int64p(n int64) *int64 { return &n }

// both changes both limits of a scope: an empty USD or nil tokens removes that limit.
func both(l store.Limits) store.LimitsChange {
	return store.LimitsChange{Limits: l, SetUSD: true, SetTokens: true}
}

// onlyUSD changes the USD limit and leaves the token limit as it is.
func onlyUSD(usd string) store.LimitsChange {
	return store.LimitsChange{Limits: store.Limits{USD: usd}, SetUSD: true}
}

// onlyTokens changes the token limit and leaves the USD limit as it is.
func onlyTokens(n *int64) store.LimitsChange {
	return store.LimitsChange{Limits: store.Limits{Tokens: n}, SetTokens: true}
}

// mustSet applies the change and returns the stored limits.
func mustSet(t *testing.T, db *store.Store, ws uuid.UUID, c store.LimitsChange, defaults store.Limits) store.Limits {
	t.Helper()
	l, err := db.SetBudgetLimits(t.Context(), store.ScopeWorkspace, ws, c, defaults)
	if err != nil {
		t.Fatalf("SetBudgetLimits = %v", err)
	}
	return l
}

// wantLimits checks the USD text (as a number; "" is none) and the tokens of limits.
func wantLimits(t *testing.T, conn *pgx.Conn, what string, got store.Limits, usd string, tokens *int64) {
	t.Helper()
	if usd == "" {
		if got.USD != "" {
			t.Errorf("%s: USD limit = %s, want none", what, got.USD)
		}
	} else {
		sameNumber(t, conn, what+": USD limit", got.USD, usd)
	}
	switch {
	case tokens == nil && got.Tokens != nil:
		t.Errorf("%s: token limit = %d, want none", what, *got.Tokens)
	case tokens != nil && (got.Tokens == nil || *got.Tokens != *tokens):
		t.Errorf("%s: token limit = %v, want %d", what, got.Tokens, *tokens)
	}
}

// price is a gateway.model_prices row; USD per 1M tokens as decimal text.
type price struct {
	provider, model             string
	validFrom                   string // timestamptz text; empty is 2020-01-01
	in, out, cacheWrite, cacheR string
	source                      string // empty is list
}

// addPrice inserts p and returns its ID.
func addPrice(t *testing.T, conn *pgx.Conn, p price) uuid.UUID {
	t.Helper()
	id := uuid.Must(uuid.NewV7())
	_, err := conn.Exec(t.Context(), `
		INSERT INTO gateway.model_prices
			(id, provider, model, valid_from, input_per_1m_usd, output_per_1m_usd,
			 cache_write_per_1m_usd, cache_read_per_1m_usd, pricing_source)
		VALUES ($1, $2, $3, $4::text::timestamptz, $5::text::numeric, $6::text::numeric,
			$7::text::numeric, $8::text::numeric, $9)`,
		id, p.provider, cmp.Or(p.model, "*"), cmp.Or(p.validFrom, "2020-01-01 00:00:00+00"),
		p.in, p.out, p.cacheWrite, p.cacheR, cmp.Or(p.source, "list"))
	if err != nil {
		t.Fatalf("insert price: %v", err)
	}
	return id
}

// pricedProvider adds a '*' price of a fresh provider: input 1, output 2, cache write 3 and
// cache read 0.5 USD per 1M tokens, all different so a mixed-up price shows in the cost.
func pricedProvider(t *testing.T, conn *pgx.Conn) (provider string, priceID uuid.UUID) {
	t.Helper()
	provider = uniq("priced")
	return provider, addPrice(t, conn, price{provider: provider, in: "1", out: "2", cacheWrite: "3", cacheR: "0.5"})
}

func newReq(ws uuid.UUID, provider, model string, in, out int64) store.ReserveRequest {
	return store.ReserveRequest{
		Scope: store.ScopeWorkspace, ScopeID: ws, WorkspaceID: ws, RequestID: "req-" + uuid.NewString(),
		Operation: "chat.completions", Provider: provider, Model: model, Attempt: 1,
		InputTokens: in, OutputTokens: out, TTL: time.Minute,
	}
}

func mustReserve(t *testing.T, db *store.Store, r store.ReserveRequest, d store.Limits) uuid.UUID {
	t.Helper()
	id, err := db.Reserve(t.Context(), r, d)
	if err != nil {
		t.Fatalf("Reserve = %v", err)
	}
	return id
}

// wantExceeded checks that err is a refusal of the workspace scope.
func wantExceeded(t *testing.T, err error) {
	t.Helper()
	be, ok := errors.AsType[*store.BudgetExceededError](err)
	if !ok || be.Scope != store.ScopeWorkspace {
		t.Errorf("error = %v, want *BudgetExceededError of scope workspace", err)
	}
}

// sameNumber checks that two decimal texts are the same numeric value.
func sameNumber(t *testing.T, conn *pgx.Conn, what, got, want string) {
	t.Helper()
	if got == "" {
		t.Errorf("%s is NULL, want %s", what, want)
		return
	}
	var eq bool
	if err := conn.QueryRow(t.Context(), `SELECT $1::text::numeric = $2::text::numeric`, got, want).Scan(&eq); err != nil {
		t.Fatal(err)
	}
	if !eq {
		t.Errorf("%s = %s, want %s", what, got, want)
	}
}

func mustPeriod(t *testing.T, db *store.Store, ws uuid.UUID) store.BudgetPeriod {
	t.Helper()
	st, err := db.BudgetStatus(t.Context(), store.ScopeWorkspace, ws)
	if err != nil {
		t.Fatal(err)
	}
	if st.Period == nil {
		t.Fatal("no current period")
	}
	return *st.Period
}

// wantPeriod checks the amounts of the current period.
func wantPeriod(t *testing.T, db *store.Store, conn *pgx.Conn, ws uuid.UUID, reservedUSD, spentUSD string, reservedTokens, spentTokens int64) {
	t.Helper()
	p := mustPeriod(t, db, ws)
	sameNumber(t, conn, "reserved_usd", p.ReservedUSD, reservedUSD)
	sameNumber(t, conn, "spent_usd", p.SpentUSD, spentUSD)
	if p.ReservedTokens != reservedTokens || p.SpentTokens != spentTokens {
		t.Errorf("tokens reserved %d, spent %d; want %d, %d", p.ReservedTokens, p.SpentTokens, reservedTokens, spentTokens)
	}
}

// reservation is a gateway.budget_reservations row.
type reservation struct {
	priceID                   uuid.NullUUID
	amountUSD                 *string
	amountTokens              int64
	inputTokens, outputTokens int64
	ttlOK                     bool // expires about a minute from now
}

func readReservation(t *testing.T, conn *pgx.Conn, id uuid.UUID) (r reservation, found bool) {
	t.Helper()
	err := conn.QueryRow(t.Context(), `
		SELECT price_id, amount_usd::text, amount_tokens, input_tokens, output_tokens,
			expires_at BETWEEN now() + interval '30 seconds' AND now() + interval '90 seconds'
		FROM gateway.budget_reservations WHERE id = $1`, id,
	).Scan(&r.priceID, &r.amountUSD, &r.amountTokens, &r.inputTokens, &r.outputTokens, &r.ttlOK)
	if errors.Is(err, pgx.ErrNoRows) {
		return reservation{}, false
	}
	if err != nil {
		t.Fatal(err)
	}
	return r, true
}

// usageCost is the price and cost columns (migration 000009) and the outcome of a usage row.
type usageCostRow struct {
	cost        *string
	priceID     uuid.NullUUID
	outcome     string
	errorCode   *string
	usageSource string
	input, out  int32
	cacheTokens int32
	latencyMs   int32
	attempt     int16
	operation   string
	provider    string
	model       string
	application uuid.NullUUID
}

func usageCostRows(t *testing.T, conn *pgx.Conn, requestID string) []usageCostRow {
	t.Helper()
	rows, err := conn.Query(t.Context(), `
		SELECT estimated_cost_usd::text, price_id, outcome, error_code, usage_source, input_tokens, output_tokens,
			cache_write_tokens + cache_read_tokens, latency_ms, attempt, operation, provider, model, application_id
		FROM gateway.llm_usage_events WHERE request_id = $1 ORDER BY outcome`, requestID)
	if err != nil {
		t.Fatal(err)
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (usageCostRow, error) {
		var u usageCostRow
		err := r.Scan(&u.cost, &u.priceID, &u.outcome, &u.errorCode, &u.usageSource, &u.input, &u.out,
			&u.cacheTokens, &u.latencyMs, &u.attempt, &u.operation, &u.provider, &u.model, &u.application)
		return u, err //nolint:wrapcheck // test helper
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// record stores the attempt u and a matching audit event with RecordAttempt.
func record(t *testing.T, db *store.Store, u store.UsageEvent) {
	t.Helper()
	a := store.AuditEvent{
		WorkspaceID: u.WorkspaceID, ApplicationID: u.ApplicationID, RequestID: u.RequestID, Operation: u.Operation,
		ModelAlias: "alias", Locality: "cloud", Provider: u.Provider, Model: u.Model, Attempt: u.Attempt,
		PIIMode: pii.ModeRedact, Outcome: u.Outcome, ErrorCode: u.ErrorCode, PromptSHA256: promptSHA(u.RequestID),
	}
	if err := db.RecordAttempt(t.Context(), u, a); err != nil {
		t.Fatalf("RecordAttempt = %v", err)
	}
}

// attemptOf is a successful attempt that used the reservation of r with the given tokens.
func attemptOf(r store.ReserveRequest, id uuid.UUID) store.UsageEvent {
	return store.UsageEvent{
		WorkspaceID: r.WorkspaceID, ApplicationID: r.ApplicationID, RequestID: r.RequestID, Operation: r.Operation,
		Provider: r.Provider, Model: r.Model, Attempt: r.Attempt, LatencyMs: 5, Outcome: store.OutcomeSuccess,
		InputTokens: 1_000_000, OutputTokens: 500_000, CacheWriteTokens: 200_000, CacheReadTokens: 400_000,
		UsageSource:   "provider",
		ReservationID: uuid.NullUUID{UUID: id, Valid: true},
	}
}

// A new period copies the scope's budget_limits row when it has one, else the defaults
// the caller passes; the period starts on the first day of the current UTC month.
func TestReserveCreatesPeriod(t *testing.T) {
	db, conn := openStore(t), rawConn(t)
	prov, _ := pricedProvider(t, conn)

	t.Run("from the defaults", func(t *testing.T) {
		ws := newWorkspace()
		mustReserve(t, db, newReq(ws, prov, "m", 100, 100), store.Limits{USD: "10", Tokens: int64p(5000)})
		st, err := db.BudgetStatus(t.Context(), store.ScopeWorkspace, ws)
		if err != nil {
			t.Fatal(err)
		}
		if st.Limits != nil {
			t.Errorf("limits row = %+v, want none", st.Limits)
		}
		p := mustPeriod(t, db, ws)
		sameNumber(t, conn, "limit_usd", p.Limits.USD, "10")
		if p.Limits.Tokens == nil || *p.Limits.Tokens != 5000 {
			t.Errorf("limit_tokens = %v, want 5000", p.Limits.Tokens)
		}
		var want string
		if err := conn.QueryRow(t.Context(), `SELECT date_trunc('month', now() AT TIME ZONE 'UTC')::date::text`).Scan(&want); err != nil {
			t.Fatal(err)
		}
		if p.Start != want {
			t.Errorf("period start = %s, want %s", p.Start, want)
		}
	})

	t.Run("from the limits row", func(t *testing.T) {
		ws := newWorkspace()
		mustSet(t, db, ws, both(store.Limits{USD: "2.5"}), store.Limits{USD: "99", Tokens: int64p(77)})
		mustReserve(t, db, newReq(ws, prov, "m", 100, 100), store.Limits{USD: "99", Tokens: int64p(77)})
		p := mustPeriod(t, db, ws)
		sameNumber(t, conn, "limit_usd", p.Limits.USD, "2.5")
		if p.Limits.Tokens != nil {
			t.Errorf("limit_tokens = %d, want none (the row has none, the defaults must not mix in)", *p.Limits.Tokens)
		}
	})

	t.Run("limits row with tokens only", func(t *testing.T) {
		ws := newWorkspace()
		mustSet(t, db, ws, both(store.Limits{Tokens: int64p(400)}), store.Limits{USD: "99"})
		mustReserve(t, db, newReq(ws, prov, "m", 100, 100), store.Limits{USD: "99"})
		p := mustPeriod(t, db, ws)
		if p.Limits.USD != "" || p.Limits.Tokens == nil || *p.Limits.Tokens != 400 {
			t.Errorf("period limits = %+v, want tokens 400 and no USD", p.Limits)
		}
	})

	t.Run("a second reserve reuses the period", func(t *testing.T) {
		ws := newWorkspace()
		d := store.Limits{USD: "10"}
		mustReserve(t, db, newReq(ws, prov, "m", 100, 100), d)
		mustReserve(t, db, newReq(ws, prov, "m", 100, 100), store.Limits{USD: "99"})
		sameNumber(t, conn, "limit_usd", mustPeriod(t, db, ws).Limits.USD, "10")
		var n int
		if err := conn.QueryRow(t.Context(),
			`SELECT count(*) FROM gateway.budget_periods WHERE scope_type = 'workspace' AND scope_id = $1`, ws).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 1 {
			t.Errorf("periods = %d, want 1", n)
		}
	})
}

// Acceptance 1: parallel reservations of one period never go over the limit; exactly those
// that fit succeed, and the amounts of the successful ones are what the period holds.
func TestReserveConcurrent(t *testing.T) {
	const (
		workers = 50
		fit     = 33 // 33 x 0.03 = 0.99 <= 1.00 < 34 x 0.03
	)
	cases := map[string]store.Limits{
		"usd limit":   {USD: "1.00"},
		"token limit": {Tokens: int64p(fit * 1000)},
	}
	for name, limits := range cases {
		t.Run(name, func(t *testing.T) {
			db, conn := openStore(t), rawConn(t)
			// 1000 output tokens at 30 USD per 1M tokens: exactly 0.03 USD, 1000 tokens.
			prov := uniq("exact")
			addPrice(t, conn, price{provider: prov, in: "0", out: "30", cacheWrite: "0", cacheR: "0"})
			ws := newWorkspace()

			errs := make([]error, workers)
			var wg sync.WaitGroup
			for i := range workers {
				wg.Add(1)
				go func() {
					defer wg.Done()
					_, errs[i] = db.Reserve(t.Context(), newReq(ws, prov, "m", 0, 1000), limits)
				}()
			}
			wg.Wait()

			ok := 0
			for _, err := range errs {
				if err == nil {
					ok++
					continue
				}
				wantExceeded(t, err)
			}
			if ok != fit {
				t.Errorf("successful reservations = %d, want %d", ok, fit)
			}
			wantPeriod(t, db, conn, ws, "0.99", "0", fit*1000, 0)
			var n int
			if err := conn.QueryRow(t.Context(), `
				SELECT count(*) FROM gateway.budget_reservations r
				JOIN gateway.budget_periods p ON p.id = r.budget_period_id WHERE p.scope_id = $1`, ws).Scan(&n); err != nil {
				t.Fatal(err)
			}
			if n != fit {
				t.Errorf("reservation rows = %d, want %d (a refusal writes none)", n, fit)
			}
		})
	}
}

// A refusal leaves the period as it was; the limit is inclusive.
func TestReserveLimitBoundary(t *testing.T) {
	db, conn := openStore(t), rawConn(t)
	prov := uniq("exact")
	addPrice(t, conn, price{provider: prov, in: "0", out: "30", cacheWrite: "0", cacheR: "0"})
	ws := newWorkspace()
	d := store.Limits{USD: "0.06"}
	mustReserve(t, db, newReq(ws, prov, "m", 0, 1000), d)
	mustReserve(t, db, newReq(ws, prov, "m", 0, 1000), d) // 0.06 = the limit: allowed
	_, err := db.Reserve(t.Context(), newReq(ws, prov, "m", 0, 1), d)
	if err == nil {
		t.Fatal("a reservation over the limit was accepted")
	}
	wantExceeded(t, err)
	wantPeriod(t, db, conn, ws, "0.06", "0", 2000, 0)
}

// An attempt of a model without a price row is bounded by the token limit only; a period
// without one refuses it, so an unpriced paid call is never unbounded (spec §6.4).
func TestReserveUnknownPrice(t *testing.T) {
	db, conn := openStore(t), rawConn(t)
	prov := uniq("noprice")

	t.Run("token limit applies", func(t *testing.T) {
		ws := newWorkspace()
		d := store.Limits{Tokens: int64p(1000)}
		id := mustReserve(t, db, newReq(ws, prov, "m", 10, 20), d)
		r, found := readReservation(t, conn, id)
		if !found || r.amountUSD != nil || r.priceID.Valid || r.amountTokens != 30 {
			t.Errorf("reservation = %+v (found %v), want 30 tokens, no USD amount, no price", r, found)
		}
		wantPeriod(t, db, conn, ws, "0", "0", 30, 0)
		if _, err := db.Reserve(t.Context(), newReq(ws, prov, "m", 500, 500), d); err == nil {
			t.Error("1000 more tokens on top of 30 were accepted under a limit of 1000")
		} else {
			wantExceeded(t, err)
		}
		wantPeriod(t, db, conn, ws, "0", "0", 30, 0)
		mustReserve(t, db, newReq(ws, prov, "m", 485, 485), d) // 30 + 970 = the limit
		wantPeriod(t, db, conn, ws, "0", "0", 1000, 0)
	})

	t.Run("no token limit refuses", func(t *testing.T) {
		ws := newWorkspace()
		_, err := db.Reserve(t.Context(), newReq(ws, prov, "m", 1, 1), store.Limits{USD: "1000"})
		wantExceeded(t, err)
		st, err := db.BudgetStatus(t.Context(), store.ScopeWorkspace, ws)
		if err != nil {
			t.Fatal(err)
		}
		if st.Period != nil {
			t.Errorf("period = %+v, want none: a refused reserve rolls back its period insert", st.Period)
		}
	})
}

// The price of an attempt: the exact model row beats the provider's '*' row, a row that is
// not valid yet is ignored, and of the valid rows the latest valid_from wins. The input is
// priced at the highest of the input, cache write and cache read prices.
func TestReservePriceLookup(t *testing.T) {
	db, conn := openStore(t), rawConn(t)
	prov := uniq("lookup")
	star := addPrice(t, conn, price{provider: prov, in: "1", out: "1", cacheWrite: "1", cacheR: "1"})
	exact := addPrice(t, conn, price{provider: prov, model: "exact", in: "2", out: "2", cacheWrite: "2", cacheR: "2"})
	// "future" has no valid row at all but the star: its only exact row starts in 2999.
	addPrice(t, conn, price{
		provider: prov, model: "future", validFrom: "2999-01-01 00:00:00+00", in: "100", out: "100", cacheWrite: "100", cacheR: "100",
	})
	addPrice(t, conn, price{provider: prov, model: "changed", validFrom: "2020-01-01 00:00:00+00", in: "3", out: "3", cacheWrite: "3", cacheR: "3"})
	newer := addPrice(t, conn, price{provider: prov, model: "changed", validFrom: "2021-01-01 00:00:00+00", in: "4", out: "4", cacheWrite: "4", cacheR: "4"})

	cases := map[string]struct {
		model string
		want  uuid.UUID
	}{
		"exact model beats *":          {"exact", exact},
		"other model uses *":           {"anything", star},
		"future price is ignored":      {"future", star},
		"latest valid price wins":      {"changed", newer},
		"model name is case sensitive": {"Exact", star},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ws := newWorkspace()
			id := mustReserve(t, db, newReq(ws, prov, tc.model, 10, 10), store.Limits{USD: "1000000"})
			r, found := readReservation(t, conn, id)
			if !found || r.priceID != (uuid.NullUUID{UUID: tc.want, Valid: true}) {
				t.Errorf("price_id = %+v (found %v), want %s", r.priceID, found, tc.want)
			}
		})
	}

	t.Run("worst-case input price", func(t *testing.T) {
		p := uniq("worst")
		addPrice(t, conn, price{provider: p, in: "1", out: "20", cacheWrite: "5", cacheR: "0.2"})
		ws := newWorkspace()
		id := mustReserve(t, db, newReq(ws, p, "m", 1_000_000, 500_000), store.Limits{USD: "1000"})
		r, _ := readReservation(t, conn, id)
		// 1M input tokens at the cache write price 5, 0.5M output tokens at 20: 5 + 10.
		if r.amountUSD == nil {
			t.Fatal("amount_usd is NULL")
		}
		sameNumber(t, conn, "amount_usd", *r.amountUSD, "15")
		if r.amountTokens != 1_500_000 || r.inputTokens != 1_000_000 || r.outputTokens != 500_000 || !r.ttlOK {
			t.Errorf("reservation = %+v, want 1.5M tokens (1M in, 0.5M out) expiring in about a minute", r)
		}
		wantPeriod(t, db, conn, ws, "15", "0", 1_500_000, 0)
	})
}

// Reserve rejects a request that cannot be a reservation before it touches the database.
func TestReserveInvalidRequest(t *testing.T) {
	db := openStore(t)
	cases := map[string]func(r *store.ReserveRequest){
		"negative input":  func(r *store.ReserveRequest) { r.InputTokens = -1 },
		"negative output": func(r *store.ReserveRequest) { r.OutputTokens = -1 },
		"zero ttl":        func(r *store.ReserveRequest) { r.TTL = 0 },
		"negative ttl":    func(r *store.ReserveRequest) { r.TTL = -time.Second },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			r := newReq(newWorkspace(), "mock", "echo", 1, 1)
			mutate(&r)
			_, err := db.Reserve(t.Context(), r, store.Limits{USD: "1"})
			if err == nil {
				t.Fatal("Reserve = nil, want an error")
			}
			if _, ok := errors.AsType[*store.BudgetExceededError](err); ok {
				t.Errorf("error = %v, want a plain error, not a budget refusal", err)
			}
		})
	}
}

// Acceptance 5 and 6: a settled attempt returns its reservation and adds its cost to spent,
// with each token kind at its own price, in the transaction of its usage row.
func TestRecordAttemptSettlesReservation(t *testing.T) {
	db, conn := openStore(t), rawConn(t)
	// Reserved: 2M input tokens at the worst input price 3 + 1M output at 2 = 8 USD, 3M tokens.
	// Used: 1M input at 1, 0.5M output at 2, 0.2M cache write at 3, 0.4M cache read at 0.5
	// = 1 + 1 + 0.6 + 0.2 = 2.8 USD, 2.1M tokens.
	cases := map[string]struct {
		priced       bool
		charge       bool
		mutate       func(u *store.UsageEvent)
		wantCost     string // empty: NULL
		wantSpent    string
		wantSpentTok int64
	}{
		"priced success":                   {priced: true, wantCost: "2.8", wantSpent: "2.8", wantSpentTok: 2_100_000},
		"priced, reserved amount charged":  {priced: true, charge: true, mutate: failedAttempt, wantCost: "8", wantSpent: "8", wantSpentTok: 3_000_000},
		"priced success without usage":     {priced: true, charge: true, mutate: noUsage, wantCost: "8", wantSpent: "8", wantSpentTok: 3_000_000},
		"unpriced success":                 {wantSpent: "0", wantSpentTok: 2_100_000},
		"unpriced, reserved amount charge": {charge: true, mutate: failedAttempt, wantSpent: "0", wantSpentTok: 3_000_000},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var (
				prov    string
				priceID uuid.UUID
				d       store.Limits
				keep    string // the amount that stays reserved
			)
			if tc.priced {
				prov, priceID = pricedProvider(t, conn)
				d, keep = store.Limits{USD: "100"}, "0.005"
			} else {
				prov = uniq("noprice")
				d, keep = store.Limits{Tokens: int64p(10_000_000)}, "0"
			}
			ws := newWorkspace()
			bystander := newReq(ws, prov, "m", 1000, 1000) // 0.005 USD, 2000 tokens
			mustReserve(t, db, bystander, d)
			req := newReq(ws, prov, "m", 2_000_000, 1_000_000)
			id := mustReserve(t, db, req, d)
			wantUSDBefore := "8.005"
			if !tc.priced {
				wantUSDBefore = "0"
			}
			wantPeriod(t, db, conn, ws, wantUSDBefore, "0", 3_002_000, 0)

			u := attemptOf(req, id)
			u.ChargeReserved = tc.charge
			if tc.mutate != nil {
				tc.mutate(&u)
			}
			record(t, db, u)

			wantPeriod(t, db, conn, ws, keep, tc.wantSpent, 2000, tc.wantSpentTok)
			if _, found := readReservation(t, conn, id); found {
				t.Error("the reservation is still there after the attempt settled it")
			}
			rows := usageCostRows(t, conn, req.RequestID)
			if len(rows) != 1 {
				t.Fatalf("usage rows = %d, want 1", len(rows))
			}
			if tc.wantCost == "" {
				if rows[0].cost != nil || rows[0].priceID.Valid {
					t.Errorf("cost %v, price %+v; want NULL, NULL", rows[0].cost, rows[0].priceID)
				}
			} else {
				if rows[0].cost == nil {
					t.Fatal("estimated_cost_usd is NULL")
				}
				sameNumber(t, conn, "estimated_cost_usd", *rows[0].cost, tc.wantCost)
			}
			if tc.priced && rows[0].priceID != (uuid.NullUUID{UUID: priceID, Valid: true}) {
				t.Errorf("price_id = %+v, want %s", rows[0].priceID, priceID)
			}
			if !tc.priced && rows[0].priceID.Valid {
				t.Errorf("price_id = %+v, want NULL for an unknown price", rows[0].priceID)
			}
		})
	}
}

func failedAttempt(u *store.UsageEvent) {
	u.Outcome, u.ErrorCode = store.OutcomeError, "provider_timeout"
	u.InputTokens, u.OutputTokens, u.CacheWriteTokens, u.CacheReadTokens, u.UsageSource = 0, 0, 0, 0, ""
}

func noUsage(u *store.UsageEvent) {
	u.InputTokens, u.OutputTokens, u.CacheWriteTokens, u.CacheReadTokens, u.UsageSource = 0, 0, 0, 0, ""
}

// An attempt without a reservation (a local model, embeddings) is priced by lookup from
// its reported usage; ChargeReserved changes nothing, and no period is touched.
func TestRecordAttemptWithoutReservation(t *testing.T) {
	db, conn := openStore(t), rawConn(t)
	prov, priceID := pricedProvider(t, conn)
	var mockID, ollamaID uuid.UUID
	for provider, dst := range map[string]*uuid.UUID{"mock": &mockID, "ollama": &ollamaID} {
		if err := conn.QueryRow(t.Context(),
			`SELECT id FROM gateway.model_prices WHERE provider = $1 AND model = '*'`, provider).Scan(dst); err != nil {
			t.Fatalf("seed price of %s: %v", provider, err)
		}
	}
	cases := map[string]struct {
		provider, model string
		charge          bool
		wantCost        string // empty: NULL
		wantPrice       uuid.UUID
	}{
		"mock is free":                      {"mock", "echo", false, "0", mockID},
		"ollama is free":                    {"ollama", "qwen3.5:4b", false, "0", ollamaID},
		"priced provider":                   {prov, "m", false, "2.8", priceID},
		"ChargeReserved is ignored":         {prov, "m", true, "2.8", priceID},
		"provider without any price (NULL)": {uniq("noprice"), "m", false, "", uuid.Nil},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ws := newWorkspace()
			req := newReq(ws, tc.provider, tc.model, 0, 0)
			u := attemptOf(req, uuid.Nil)
			u.ReservationID = uuid.NullUUID{}
			u.ChargeReserved = tc.charge
			record(t, db, u)

			rows := usageCostRows(t, conn, req.RequestID)
			if len(rows) != 1 {
				t.Fatalf("usage rows = %d, want 1", len(rows))
			}
			if tc.wantCost == "" {
				if rows[0].cost != nil || rows[0].priceID.Valid {
					t.Errorf("cost %v, price %+v; want NULL, NULL", rows[0].cost, rows[0].priceID)
				}
			} else {
				if rows[0].cost == nil {
					t.Fatal("estimated_cost_usd is NULL")
				}
				sameNumber(t, conn, "estimated_cost_usd", *rows[0].cost, tc.wantCost)
				if rows[0].priceID != (uuid.NullUUID{UUID: tc.wantPrice, Valid: true}) {
					t.Errorf("price_id = %+v, want %s", rows[0].priceID, tc.wantPrice)
				}
			}
			st, err := db.BudgetStatus(t.Context(), store.ScopeWorkspace, ws)
			if err != nil {
				t.Fatal(err)
			}
			if st.Period != nil {
				t.Errorf("period = %+v, want none: nothing was reserved", st.Period)
			}
		})
	}
}

// expire makes the reservation old enough for the reaper: created 10 minutes ago, expired 5.
func expire(t *testing.T, conn *pgx.Conn, id uuid.UUID) {
	t.Helper()
	if _, err := conn.Exec(t.Context(), `
		UPDATE gateway.budget_reservations
		SET created_at = now() - interval '10 minutes', expires_at = now() - interval '5 minutes'
		WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
}

// Acceptance 4: the reaper settles the reservation of a killed request: the amount moves
// from reserved to spent, the reservation goes, and an 'unknown' usage row records the
// attempt with its estimate. A reservation that has not expired is left alone.
func TestReapExpiredReservations(t *testing.T) {
	db, conn := openStore(t), rawConn(t)
	k := issueKey(t, db)
	prov, priceID := pricedProvider(t, conn)
	app := uuid.NullUUID{UUID: k.appID, Valid: true}
	d := store.Limits{USD: "100"}

	// 1000 input tokens at the worst price 3 + 2000 output at 2 = 0.007 USD, 3000 tokens.
	dead := newReq(k.workspaceID, prov, "m", 1000, 2000)
	dead.ApplicationID, dead.Attempt, dead.Operation = app, 2, "generate"
	deadID := mustReserve(t, db, dead, d)
	live := newReq(k.workspaceID, prov, "m", 1000, 2000)
	liveID := mustReserve(t, db, live, d)
	expire(t, conn, deadID)
	wantPeriod(t, db, conn, k.workspaceID, "0.014", "0", 6000, 0)

	n, err := db.ReapExpiredReservations(t.Context(), 1000)
	if err != nil {
		t.Fatal(err)
	}
	if n < 1 {
		t.Fatalf("reaped = %d, want at least 1", n)
	}
	if _, found := readReservation(t, conn, deadID); found {
		t.Error("the expired reservation is still there")
	}
	if _, found := readReservation(t, conn, liveID); !found {
		t.Error("a reservation that has not expired was reaped")
	}
	wantPeriod(t, db, conn, k.workspaceID, "0.007", "0.007", 3000, 3000)

	rows := usageCostRows(t, conn, dead.RequestID)
	if len(rows) != 1 {
		t.Fatalf("usage rows = %d, want 1", len(rows))
	}
	u := rows[0]
	if u.outcome != store.OutcomeUnknown || u.errorCode == nil || *u.errorCode != store.ErrorReservationExpired ||
		u.usageSource != "estimated" || u.input != 1000 || u.out != 2000 || u.cacheTokens != 0 ||
		u.attempt != 2 || u.operation != "generate" || u.provider != prov || u.model != "m" || u.application != app {
		t.Errorf("usage row = %+v", u)
	}
	if u.latencyMs < 10*60*1000 {
		t.Errorf("latency_ms = %d, want at least the 10 minutes since the reservation was made", u.latencyMs)
	}
	if u.cost == nil || u.priceID != (uuid.NullUUID{UUID: priceID, Valid: true}) {
		t.Fatalf("cost %v, price %+v; want the reservation's amount and price", u.cost, u.priceID)
	}
	sameNumber(t, conn, "estimated_cost_usd", *u.cost, "0.007")
	var audits int
	if err := conn.QueryRow(t.Context(), `SELECT count(*) FROM gateway.audit_events WHERE request_id = $1`, dead.RequestID).Scan(&audits); err != nil {
		t.Fatal(err)
	}
	if audits != 0 {
		t.Errorf("audit events = %d, want none for a reaped attempt", audits)
	}
	if rows := usageCostRows(t, conn, live.RequestID); len(rows) != 0 {
		t.Errorf("the live reservation got usage rows %+v", rows)
	}

	// A second pass finds nothing of ours: nothing is charged twice.
	if _, err := db.ReapExpiredReservations(t.Context(), 1000); err != nil {
		t.Fatal(err)
	}
	wantPeriod(t, db, conn, k.workspaceID, "0.007", "0.007", 3000, 3000)
	if rows := usageCostRows(t, conn, dead.RequestID); len(rows) != 1 {
		t.Errorf("usage rows after a second pass = %d, want 1", len(rows))
	}
}

// An unpriced reservation is reaped at its token amount, with no cost and no price.
func TestReapUnpricedReservation(t *testing.T) {
	db, conn := openStore(t), rawConn(t)
	ws := newWorkspace()
	req := newReq(ws, uniq("noprice"), "m", 10, 20)
	id := mustReserve(t, db, req, store.Limits{Tokens: int64p(1000)})
	expire(t, conn, id)
	if n, err := db.ReapExpiredReservations(t.Context(), 1000); err != nil || n < 1 {
		t.Fatalf("reaped %d, error %v; want at least 1", n, err)
	}
	wantPeriod(t, db, conn, ws, "0", "0", 0, 30)
	rows := usageCostRows(t, conn, req.RequestID)
	if len(rows) != 1 || rows[0].cost != nil || rows[0].priceID.Valid || rows[0].outcome != store.OutcomeUnknown {
		t.Errorf("usage rows = %+v, want one unknown row with NULL cost and price", rows)
	}
}

// limit caps the batch, the oldest reservations go first, and a limit below 1 reaps nothing.
func TestReapLimit(t *testing.T) {
	db, conn := openStore(t), rawConn(t)
	prov, _ := pricedProvider(t, conn)
	reqs := make([]store.ReserveRequest, 3)
	ids := make([]uuid.UUID, 3)
	for i := range reqs {
		reqs[i] = newReq(newWorkspace(), prov, "m", 10, 10)
		ids[i] = mustReserve(t, db, reqs[i], store.Limits{USD: "100"})
		// Far in the past and in order, so these sort before any other expired row.
		if _, err := conn.Exec(t.Context(),
			`UPDATE gateway.budget_reservations SET expires_at = $2 WHERE id = $1`,
			ids[i], time.Date(2000, 1, 1, 0, 0, i, 0, time.UTC)); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := db.ReapExpiredReservations(t.Context(), 0); err != nil || n != 0 {
		t.Errorf("limit 0: reaped %d, error %v; want 0, nil", n, err)
	}
	if _, found := readReservation(t, conn, ids[0]); !found {
		t.Fatal("limit 0 reaped a reservation")
	}
	n, err := db.ReapExpiredReservations(t.Context(), 2)
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Errorf("reaped = %d, want 2", n)
	}
	for i, wantFound := range []bool{false, false, true} {
		if _, found := readReservation(t, conn, ids[i]); found != wantFound {
			t.Errorf("reservation %d found = %v, want %v", i, found, wantFound)
		}
	}
	if n, err := db.ReapExpiredReservations(t.Context(), 1000); err != nil || n < 1 {
		t.Errorf("last pass: reaped %d, error %v; want at least 1", n, err)
	}
	if _, found := readReservation(t, conn, ids[2]); found {
		t.Error("the last reservation is still there")
	}
}

// RecordAttempt after the reaper settled the reservation writes the usage row at its real
// cost and changes no period: the reaper already charged the reserved amount.
func TestRecordAttemptAfterReaper(t *testing.T) {
	db, conn := openStore(t), rawConn(t)
	prov, priceID := pricedProvider(t, conn)
	ws := newWorkspace()
	req := newReq(ws, prov, "m", 1000, 1000) // 0.005 USD, 2000 tokens
	id := mustReserve(t, db, req, store.Limits{USD: "100"})
	expire(t, conn, id)
	if n, err := db.ReapExpiredReservations(t.Context(), 1000); err != nil || n < 1 {
		t.Fatalf("reaped %d, error %v; want at least 1", n, err)
	}
	wantPeriod(t, db, conn, ws, "0", "0.005", 0, 2000)

	u := attemptOf(req, id)
	u.InputTokens, u.OutputTokens, u.CacheWriteTokens, u.CacheReadTokens = 1000, 1000, 0, 0
	record(t, db, u)

	wantPeriod(t, db, conn, ws, "0", "0.005", 0, 2000)
	rows := usageCostRows(t, conn, req.RequestID) // ordered by outcome: success, unknown
	if len(rows) != 2 || rows[0].outcome != store.OutcomeSuccess || rows[1].outcome != store.OutcomeUnknown {
		t.Fatalf("usage rows = %+v, want a success row and the reaper's unknown row", rows)
	}
	if rows[0].cost == nil || rows[0].priceID != (uuid.NullUUID{UUID: priceID, Valid: true}) {
		t.Fatalf("success row cost %v, price %+v; want a priced cost", rows[0].cost, rows[0].priceID)
	}
	sameNumber(t, conn, "estimated_cost_usd", *rows[0].cost, "0.003") // 1000 x 1 + 1000 x 2 per 1M
}

// SetBudgetLimits stores the limits and applies them to the current period at once; both
// limits unset is an error before any SQL.
func TestSetBudgetLimits(t *testing.T) {
	db, conn := openStore(t), rawConn(t)
	ctx := t.Context()
	prov, _ := pricedProvider(t, conn)

	t.Run("both unset", func(t *testing.T) {
		ws := newWorkspace()
		_, err := db.SetBudgetLimits(ctx, store.ScopeWorkspace, ws, both(store.Limits{}), store.Limits{USD: "10"})
		if !errors.Is(err, store.ErrNoLimit) {
			t.Errorf("SetBudgetLimits = %v, want ErrNoLimit", err)
		}
		if st, err := db.BudgetStatus(ctx, store.ScopeWorkspace, ws); err != nil || st.Limits != nil {
			t.Errorf("status = %+v, error %v; want no limits row written", st, err)
		}
	})

	t.Run("applies to the current period", func(t *testing.T) {
		ws := newWorkspace()
		got := mustSet(t, db, ws, both(store.Limits{USD: "5", Tokens: int64p(100)}), store.Limits{USD: "1"})
		wantLimits(t, conn, "returned", got, "5", int64p(100))
		st, err := db.BudgetStatus(ctx, store.ScopeWorkspace, ws)
		if err != nil {
			t.Fatal(err)
		}
		if st.Limits == nil || st.Limits.Tokens == nil || *st.Limits.Tokens != 100 || st.Period != nil {
			t.Fatalf("status = %+v / %+v, want the limits row and no period yet", st.Limits, st.Period)
		}
		sameNumber(t, conn, "limit_usd", st.Limits.USD, "5")

		mustReserve(t, db, newReq(ws, prov, "m", 1, 1), store.Limits{USD: "1"}) // 0.000005 USD, 2 tokens
		p := mustPeriod(t, db, ws)
		sameNumber(t, conn, "period limit_usd", p.Limits.USD, "5")
		if p.Limits.Tokens == nil || *p.Limits.Tokens != 100 {
			t.Errorf("period limit_tokens = %v, want 100", p.Limits.Tokens)
		}

		// A tiny USD limit and no token limit: the reservation already held stays, the next
		// one is refused at once.
		mustSet(t, db, ws, both(store.Limits{USD: "0.000001"}), store.Limits{USD: "1"})
		p = mustPeriod(t, db, ws)
		sameNumber(t, conn, "new period limit_usd", p.Limits.USD, "0.000001")
		if p.Limits.Tokens != nil {
			t.Errorf("period limit_tokens = %d, want none after the update", *p.Limits.Tokens)
		}
		if p.ReservedTokens != 2 {
			t.Errorf("reserved_tokens = %d, want 2: the update must not touch the amounts", p.ReservedTokens)
		}
		_, err = db.Reserve(ctx, newReq(ws, prov, "m", 1, 1), store.Limits{USD: "1000"})
		wantExceeded(t, err)

		// Raising it again lets reservations through.
		mustSet(t, db, ws, both(store.Limits{Tokens: int64p(1_000_000)}), store.Limits{USD: "1"})
		mustReserve(t, db, newReq(ws, prov, "m", 1, 1), store.Limits{USD: "1000"})
		if p := mustPeriod(t, db, ws); p.Limits.USD != "" || p.ReservedTokens != 4 {
			t.Errorf("period = %+v, want no USD limit and 4 reserved tokens", p)
		}
	})

	t.Run("scopes are separate", func(t *testing.T) {
		ws := newWorkspace()
		if _, err := db.SetBudgetLimits(ctx, store.ScopeIndexing, ws, both(store.Limits{USD: "3"}), store.Limits{USD: "1"}); err != nil {
			t.Fatal(err)
		}
		st, err := db.BudgetStatus(ctx, store.ScopeWorkspace, ws)
		if err != nil {
			t.Fatal(err)
		}
		if st.Limits != nil || st.Period != nil {
			t.Errorf("workspace status = %+v / %+v, want empty: only the indexing scope was set", st.Limits, st.Period)
		}
		st, err = db.BudgetStatus(ctx, store.ScopeIndexing, ws)
		if err != nil || st.Limits == nil {
			t.Fatalf("indexing status = %+v, error %v; want a limits row", st, err)
		}
	})
}

// wantViolation checks the SQLSTATE of a rejected statement, and the constraint name when
// the test knows it.
func wantViolation(t *testing.T, err error, code, constraint string) {
	t.Helper()
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	if !ok {
		t.Fatalf("error = %v, want a PostgreSQL error", err)
	}
	if pgErr.Code != code || (constraint != "" && pgErr.ConstraintName != constraint) {
		t.Errorf("SQLSTATE %s, constraint %q (%s); want %s %s", pgErr.Code, pgErr.ConstraintName, pgErr.Message, code, constraint)
	}
}

// The CHECKs, foreign keys and unique keys of migrations 000008-000010 reject bad rows.
func TestBudgetMigrationConstraints(t *testing.T) {
	db, conn := openStore(t), rawConn(t)
	ctx := t.Context()
	const (
		check  = "23514"
		fk     = "23503"
		unique = "23505"
	)

	t.Run("budget_limits", func(t *testing.T) {
		cases := map[string]struct{ sql string }{
			"neither limit":   {`INSERT INTO gateway.budget_limits (scope_type, scope_id) VALUES ('workspace', $1)`},
			"negative usd":    {`INSERT INTO gateway.budget_limits (scope_type, scope_id, limit_usd) VALUES ('workspace', $1, -1)`},
			"negative tokens": {`INSERT INTO gateway.budget_limits (scope_type, scope_id, limit_tokens) VALUES ('workspace', $1, -1)`},
			"unknown scope":   {`INSERT INTO gateway.budget_limits (scope_type, scope_id, limit_usd) VALUES ('team', $1, 1)`},
		}
		for name, tc := range cases {
			t.Run(name, func(t *testing.T) {
				_, err := conn.Exec(ctx, tc.sql, newWorkspace())
				wantViolation(t, err, check, "")
			})
		}
		t.Run("site scope is in the schema", func(t *testing.T) {
			if _, err := conn.Exec(ctx,
				`INSERT INTO gateway.budget_limits (scope_type, scope_id, limit_usd) VALUES ('site', $1, 1)`, newWorkspace()); err != nil {
				t.Errorf("site limits row = %v, want it accepted", err)
			}
		})
	})

	t.Run("budget_periods", func(t *testing.T) {
		cases := map[string]string{
			"neither limit":   `reserved_usd) VALUES ($1, 'workspace', $2, '2026-01-01', 0`,
			"negative limit":  `limit_usd) VALUES ($1, 'workspace', $2, '2026-01-01', -1`,
			"negative spent":  `limit_usd, spent_usd) VALUES ($1, 'workspace', $2, '2026-01-01', 1, -1`,
			"negative tokens": `limit_tokens, reserved_tokens) VALUES ($1, 'workspace', $2, '2026-01-01', 1, -1`,
		}
		for name, tail := range cases {
			t.Run(name, func(t *testing.T) {
				_, err := conn.Exec(ctx, `INSERT INTO gateway.budget_periods (id, scope_type, scope_id, period_start, `+tail+`)`,
					uuid.Must(uuid.NewV7()), newWorkspace())
				wantViolation(t, err, check, "")
			})
		}
		t.Run("one period per scope and month", func(t *testing.T) {
			ws := newWorkspace()
			q := `INSERT INTO gateway.budget_periods (id, scope_type, scope_id, period_start, limit_usd) VALUES ($1, 'workspace', $2, '2026-01-01', 1)`
			if _, err := conn.Exec(ctx, q, uuid.Must(uuid.NewV7()), ws); err != nil {
				t.Fatal(err)
			}
			_, err := conn.Exec(ctx, q, uuid.Must(uuid.NewV7()), ws)
			wantViolation(t, err, unique, "")
		})
	})

	t.Run("model_prices", func(t *testing.T) {
		good := price{in: "1", out: "1", cacheWrite: "1", cacheR: "1"}
		cases := map[string]func(p *price){
			"negative input":         func(p *price) { p.in = "-1" },
			"negative output":        func(p *price) { p.out = "-0.000001" },
			"negative cache write":   func(p *price) { p.cacheWrite = "-1" },
			"negative cache read":    func(p *price) { p.cacheR = "-1" },
			"unknown source":         func(p *price) { p.source = "guess" },
			"local price not zero":   func(p *price) { p.source = "local" },
			"local cache read not 0": func(p *price) { p.source, p.in, p.out, p.cacheWrite = "local", "0", "0", "0" },
		}
		for name, mutate := range cases {
			t.Run(name, func(t *testing.T) {
				p := good
				p.provider = uniq("bad")
				mutate(&p)
				_, err := conn.Exec(ctx, `
					INSERT INTO gateway.model_prices
						(id, provider, model, valid_from, input_per_1m_usd, output_per_1m_usd,
						 cache_write_per_1m_usd, cache_read_per_1m_usd, pricing_source)
					VALUES ($1, $2, '*', now(), $3::text::numeric, $4::text::numeric, $5::text::numeric, $6::text::numeric, $7)`,
					uuid.Must(uuid.NewV7()), p.provider, p.in, p.out, p.cacheWrite, p.cacheR, cmp.Or(p.source, "list"))
				wantViolation(t, err, check, "")
			})
		}
		t.Run("local price of zero is accepted", func(t *testing.T) {
			addPrice(t, conn, price{provider: uniq("local"), in: "0", out: "0", cacheWrite: "0", cacheR: "0", source: "local"})
		})
		t.Run("one price per provider, model and start", func(t *testing.T) {
			p := price{provider: uniq("dup"), validFrom: "2024-01-01 00:00:00+00", in: "1", out: "1", cacheWrite: "1", cacheR: "1"}
			addPrice(t, conn, p)
			_, err := conn.Exec(ctx, `
				INSERT INTO gateway.model_prices
					(id, provider, model, valid_from, input_per_1m_usd, output_per_1m_usd,
					 cache_write_per_1m_usd, cache_read_per_1m_usd, pricing_source)
				VALUES ($1, $2, '*', '2024-01-01 00:00:00+00', 1, 1, 1, 1, 'list')`,
				uuid.Must(uuid.NewV7()), p.provider)
			wantViolation(t, err, unique, "")
		})
	})

	t.Run("budget_reservations", func(t *testing.T) {
		prov, _ := pricedProvider(t, conn)
		ws := newWorkspace()
		mustReserve(t, db, newReq(ws, prov, "m", 1, 1), store.Limits{USD: "10"})
		var periodID uuid.UUID
		if err := conn.QueryRow(ctx, `SELECT id FROM gateway.budget_periods WHERE scope_id = $1`, ws).Scan(&periodID); err != nil {
			t.Fatal(err)
		}
		cases := map[string]struct {
			attempt      int
			inputTokens  int
			amountTokens int
			amountUSD    string
		}{
			"attempt zero":           {0, 1, 1, "1"},
			"negative input tokens":  {1, -1, 1, "1"},
			"negative amount tokens": {1, 1, -1, "1"},
			"negative amount usd":    {1, 1, 1, "-1"},
		}
		for name, tc := range cases {
			t.Run(name, func(t *testing.T) {
				_, err := conn.Exec(ctx, `
					INSERT INTO gateway.budget_reservations
						(id, budget_period_id, workspace_id, request_id, operation, provider, model, attempt,
						 input_tokens, output_tokens, amount_tokens, amount_usd, expires_at)
					VALUES ($1, $2, $3, 'r', 'chat.completions', 'p', 'm', $4, $5, 0, $6, $7::text::numeric, now())`,
					uuid.Must(uuid.NewV7()), periodID, ws, tc.attempt, tc.inputTokens, tc.amountTokens, tc.amountUSD)
				wantViolation(t, err, check, "")
			})
		}
		t.Run("period must exist", func(t *testing.T) {
			_, err := conn.Exec(ctx, `
				INSERT INTO gateway.budget_reservations
					(id, budget_period_id, workspace_id, request_id, operation, provider, model, attempt,
					 input_tokens, output_tokens, amount_tokens, expires_at)
				VALUES ($1, $2, $3, 'r', 'chat.completions', 'p', 'm', 1, 0, 0, 0, now())`,
				uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7()), ws)
			wantViolation(t, err, fk, "")
		})
	})

	t.Run("llm_usage_events", func(t *testing.T) {
		base := store.UsageEvent{
			WorkspaceID: newWorkspace(), RequestID: "req-" + uuid.NewString(), Operation: "chat.completions",
			Provider: "mock", Model: "echo", Attempt: 1, LatencyMs: 1,
		}
		t.Run("outcome unknown is allowed", func(t *testing.T) {
			e := base
			e.Outcome, e.ErrorCode = store.OutcomeUnknown, store.ErrorReservationExpired
			if _, err := db.InsertUsageEvent(ctx, e); err != nil {
				t.Errorf("InsertUsageEvent = %v, want the unknown outcome accepted", err)
			}
		})
		t.Run("unknown outcome still needs an error code", func(t *testing.T) {
			e := base
			e.Outcome = store.OutcomeUnknown
			_, err := db.InsertUsageEvent(ctx, e)
			wantViolation(t, err, check, "")
		})
		t.Run("negative cost", func(t *testing.T) {
			_, err := conn.Exec(ctx, `
				INSERT INTO gateway.llm_usage_events
					(id, workspace_id, request_id, operation, provider, model, attempt, latency_ms, outcome, estimated_cost_usd)
				VALUES ($1, $2, 'req-neg', 'chat.completions', 'mock', 'echo', 1, 1, 'success', -0.000000001)`,
				uuid.Must(uuid.NewV7()), newWorkspace())
			wantViolation(t, err, check, "llm_usage_events_estimated_cost_usd_check")
		})
		t.Run("price must exist", func(t *testing.T) {
			_, err := conn.Exec(ctx, `
				INSERT INTO gateway.llm_usage_events
					(id, workspace_id, request_id, operation, provider, model, attempt, latency_ms, outcome, price_id)
				VALUES ($1, $2, 'req-fk', 'chat.completions', 'mock', 'echo', 1, 1, 'success', $3)`,
				uuid.Must(uuid.NewV7()), newWorkspace(), uuid.Must(uuid.NewV7()))
			wantViolation(t, err, fk, "")
		})
		t.Run("a row inserted without a cost keeps NULL", func(t *testing.T) {
			// Rows written by older code, and by hand, have no price: the columns are nullable.
			id := uuid.Must(uuid.NewV7())
			if _, err := conn.Exec(ctx, `
				INSERT INTO gateway.llm_usage_events
					(id, workspace_id, request_id, operation, provider, model, attempt, latency_ms, outcome)
				VALUES ($1, $2, 'req-null', 'chat.completions', 'mock', 'echo', 1, 1, 'success')`,
				id, newWorkspace()); err != nil {
				t.Fatal(err)
			}
			var cost *string
			var priceID uuid.NullUUID
			if err := conn.QueryRow(ctx, `SELECT estimated_cost_usd::text, price_id FROM gateway.llm_usage_events WHERE id = $1`, id).Scan(&cost, &priceID); err != nil {
				t.Fatal(err)
			}
			if cost != nil || priceID.Valid {
				t.Errorf("cost %v, price %+v; want NULL, NULL", cost, priceID)
			}
		})
	})
}
