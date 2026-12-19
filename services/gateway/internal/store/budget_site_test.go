package store_test

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/store"
)

// LGW-67: daily site budgets. The DB tests of the site periods, as the others in this
// package: GATEWAY_TEST_DATABASE_URL, skipped without it, a fresh workspace and a fresh site
// in every test, and money compared in SQL. Dates come from SQL, never from the test clock.

func newSite() uuid.UUID { return uuid.Must(uuid.NewV7()) }

// siteReq is newReq with the site's budget; defaults are the limits of a new site period.
func siteReq(ws, site uuid.UUID, provider string, in, out int64, defaults store.Limits) store.ReserveRequest {
	r := newReq(ws, provider, "m", in, out)
	r.Site = &store.SiteBudget{ID: site, Defaults: defaults}
	return r
}

// exactProvider is a provider that prices 1000 output tokens at exactly 0.03 USD.
func exactProvider(t *testing.T, conn *pgx.Conn) string {
	t.Helper()
	prov := uniq("exact")
	addPrice(t, conn, price{provider: prov, in: "0", out: "30", cacheWrite: "0", cacheR: "0"})
	return prov
}

// wantScopeExceeded checks that err is a refusal of the given scope.
func wantScopeExceeded(t *testing.T, err error, scope string) {
	t.Helper()
	be, ok := errors.AsType[*store.BudgetExceededError](err)
	if !ok || be.Scope != scope {
		t.Errorf("error = %v, want *BudgetExceededError of scope %s", err, scope)
	}
}

// wantScopePeriod checks the amounts of the current period of any scope.
func wantScopePeriod(t *testing.T, db *store.Store, conn *pgx.Conn, scope string, id uuid.UUID,
	reservedUSD, spentUSD string, reservedTokens, spentTokens int64,
) {
	t.Helper()
	st, err := db.BudgetStatus(t.Context(), scope, id)
	if err != nil {
		t.Fatal(err)
	}
	if st.Period == nil {
		t.Fatalf("%s %s has no current period", scope, id)
	}
	p := st.Period
	sameNumber(t, conn, scope+" reserved_usd", p.ReservedUSD, reservedUSD)
	sameNumber(t, conn, scope+" spent_usd", p.SpentUSD, spentUSD)
	if p.ReservedTokens != reservedTokens || p.SpentTokens != spentTokens {
		t.Errorf("%s tokens reserved %d, spent %d; want %d, %d", scope, p.ReservedTokens, p.SpentTokens, reservedTokens, spentTokens)
	}
}

// wantNoPeriod checks that the scope has no current period.
func wantNoPeriod(t *testing.T, db *store.Store, scope string, id uuid.UUID) {
	t.Helper()
	st, err := db.BudgetStatus(t.Context(), scope, id)
	if err != nil {
		t.Fatal(err)
	}
	if st.Period != nil {
		t.Errorf("%s %s has a period %+v, want none", scope, id, *st.Period)
	}
}

// periodRow is a gateway.budget_periods row.
type periodRow struct {
	start                         string
	reservedUSD, spentUSD         string
	reservedTokens, spentTokens   int64
	limitUSD                      *string
	limitTokens                   *int64
	scopeType                     string
	startIsToday, startIsMonthDay bool // the start is today (UTC) / the first day of the month (UTC)
}

func periodByID(t *testing.T, conn *pgx.Conn, id uuid.UUID) periodRow {
	t.Helper()
	var p periodRow
	err := conn.QueryRow(t.Context(), `
		SELECT period_start::text, reserved_usd::text, spent_usd::text, reserved_tokens, spent_tokens,
			limit_usd::text, limit_tokens, scope_type,
			period_start = (now() AT TIME ZONE 'UTC')::date,
			period_start = date_trunc('month', now() AT TIME ZONE 'UTC')::date
		FROM gateway.budget_periods WHERE id = $1`, id,
	).Scan(&p.start, &p.reservedUSD, &p.spentUSD, &p.reservedTokens, &p.spentTokens, &p.limitUSD, &p.limitTokens,
		&p.scopeType, &p.startIsToday, &p.startIsMonthDay)
	if err != nil {
		t.Fatalf("period %s: %v", id, err)
	}
	return p
}

// resPeriods are the period columns of a reservation row.
type resPeriods struct {
	period, sitePeriod uuid.NullUUID
	site               uuid.NullUUID
}

func readResPeriods(t *testing.T, conn *pgx.Conn, id uuid.UUID) resPeriods {
	t.Helper()
	var r resPeriods
	if err := conn.QueryRow(t.Context(), `
		SELECT budget_period_id, site_period_id, site_id FROM gateway.budget_reservations WHERE id = $1`, id,
	).Scan(&r.period, &r.sitePeriod, &r.site); err != nil {
		t.Fatalf("reservation %s: %v", id, err)
	}
	return r
}

// usageSites returns the site_id of every usage row of the request.
func usageSites(t *testing.T, conn *pgx.Conn, requestID string) []uuid.NullUUID {
	t.Helper()
	rows, err := conn.Query(t.Context(), `SELECT site_id FROM gateway.llm_usage_events WHERE request_id = $1`, requestID)
	if err != nil {
		t.Fatal(err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowTo[uuid.NullUUID])
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func countReservations(t *testing.T, conn *pgx.Conn, where string, args ...any) int {
	t.Helper()
	var n int
	if err := conn.QueryRow(t.Context(), `SELECT count(*) FROM gateway.budget_reservations WHERE `+where, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// Acceptance 1: parallel reservations of one workspace and one site never go over either
// limit, in USD and in tokens. Exactly the fitting number succeeds, every refusal names the
// scope whose limit is the smaller one, and both periods hold the same amounts.
func TestSiteReserveConcurrent(t *testing.T) {
	const (
		workers = 50
		fit     = 33 // 33 x 0.03 = 0.99 <= 1.00 < 34 x 0.03; and 33 x 1000 tokens
	)
	cases := map[string]struct {
		workspace, site store.Limits
		wantScope       string
	}{
		"site usd smaller":         {store.Limits{USD: "10"}, store.Limits{USD: "1.00"}, store.ScopeSite},
		"workspace usd smaller":    {store.Limits{USD: "1.00"}, store.Limits{USD: "10"}, store.ScopeWorkspace},
		"site tokens smaller":      {store.Limits{Tokens: int64p(100_000)}, store.Limits{Tokens: int64p(fit * 1000)}, store.ScopeSite},
		"workspace tokens smaller": {store.Limits{Tokens: int64p(fit * 1000)}, store.Limits{Tokens: int64p(100_000)}, store.ScopeWorkspace},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			db, conn := openStore(t), rawConn(t)
			prov := exactProvider(t, conn)
			ws, site := newWorkspace(), newSite()

			errs := make([]error, workers)
			var wg sync.WaitGroup
			for i := range workers {
				wg.Add(1)
				go func() {
					defer wg.Done()
					_, errs[i] = db.Reserve(t.Context(), siteReq(ws, site, prov, 0, 1000, tc.site), tc.workspace)
				}()
			}
			wg.Wait()

			ok := 0
			for _, err := range errs {
				if err == nil {
					ok++
					continue
				}
				wantScopeExceeded(t, err, tc.wantScope)
			}
			if ok != fit {
				t.Errorf("successful reservations = %d, want %d", ok, fit)
			}
			wantScopePeriod(t, db, conn, store.ScopeWorkspace, ws, "0.99", "0", fit*1000, 0)
			wantScopePeriod(t, db, conn, store.ScopeSite, site, "0.99", "0", fit*1000, 0)
			if n := countReservations(t, conn, `site_id = $1`, site); n != fit {
				t.Errorf("reservation rows = %d, want %d (a refusal writes none)", n, fit)
			}
		})
	}
}

// Two sites of one workspace in parallel: each stays within its own limit and together they
// stay within the workspace's.
func TestSiteReserveTwoSitesConcurrent(t *testing.T) {
	const perSite, fitWorkspace, fitSite = 25, 33, 20 // workspace 1.00 USD, each site 0.60 USD
	db, conn := openStore(t), rawConn(t)
	prov := exactProvider(t, conn)
	ws := newWorkspace()
	sites := [2]uuid.UUID{newSite(), newSite()}

	errs := make([]error, 2*perSite)
	var wg sync.WaitGroup
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			site := sites[i%2]
			_, errs[i] = db.Reserve(t.Context(), siteReq(ws, site, prov, 0, 1000, store.Limits{USD: "0.60"}), store.Limits{USD: "1.00"})
		}()
	}
	wg.Wait()

	ok := [2]int{}
	for i, err := range errs {
		if err == nil {
			ok[i%2]++
			continue
		}
		if be, isBE := errors.AsType[*store.BudgetExceededError](err); !isBE ||
			(be.Scope != store.ScopeWorkspace && be.Scope != store.ScopeSite) {
			t.Errorf("error = %v, want a refusal of the workspace or the site", err)
		}
	}
	if ok[0] > fitSite || ok[1] > fitSite {
		t.Errorf("successes per site = %v, want at most %d each", ok, fitSite)
	}
	if ok[0]+ok[1] != fitWorkspace {
		t.Errorf("successes = %d, want %d: the workspace limit is the binding one", ok[0]+ok[1], fitWorkspace)
	}
	wantScopePeriod(t, db, conn, store.ScopeWorkspace, ws, "0.99", "0", fitWorkspace*1000, 0)
	for i, site := range sites {
		tokens := int64(ok[i] * 1000)
		wantScopePeriod(t, db, conn, store.ScopeSite, site, decimal(ok[i]), "0", tokens, 0)
	}
}

// decimal is n x 0.03 USD as text.
func decimal(n int) string {
	cents := n * 3
	return fmt.Sprintf("%d.%02d", cents/100, cents%100)
}

// A refusal by the site writes nothing: no reservation, the workspace period as it was, and
// no period created by the attempt. With both exhausted the workspace refuses first.
func TestSiteRefusalWritesNothing(t *testing.T) {
	db, conn := openStore(t), rawConn(t)
	prov := exactProvider(t, conn)

	t.Run("an existing workspace period is unchanged", func(t *testing.T) {
		ws, site := newWorkspace(), newSite()
		d := store.Limits{USD: "10"}
		mustReserve(t, db, newReq(ws, prov, "m", 0, 1000), d)
		req := siteReq(ws, site, prov, 0, 1000, store.Limits{USD: "0.01"})
		_, err := db.Reserve(t.Context(), req, d)
		wantScopeExceeded(t, err, store.ScopeSite)
		wantScopePeriod(t, db, conn, store.ScopeWorkspace, ws, "0.03", "0", 1000, 0)
		wantNoPeriod(t, db, store.ScopeSite, site)
		if n := countReservations(t, conn, `request_id = $1`, req.RequestID); n != 0 {
			t.Errorf("reservations = %d, want none", n)
		}
	})
	t.Run("a missing workspace period is not created", func(t *testing.T) {
		ws, site := newWorkspace(), newSite()
		_, err := db.Reserve(t.Context(), siteReq(ws, site, prov, 0, 1000, store.Limits{USD: "0.01"}), store.Limits{USD: "10"})
		wantScopeExceeded(t, err, store.ScopeSite)
		wantNoPeriod(t, db, store.ScopeWorkspace, ws)
		wantNoPeriod(t, db, store.ScopeSite, site)
	})
	t.Run("a zero site limit refuses everything", func(t *testing.T) {
		ws, site := newWorkspace(), newSite()
		_, err := db.Reserve(t.Context(), siteReq(ws, site, prov, 0, 1, store.Limits{USD: "0"}), store.Limits{USD: "10"})
		wantScopeExceeded(t, err, store.ScopeSite)
		wantNoPeriod(t, db, store.ScopeWorkspace, ws)
	})
	t.Run("both exhausted: the workspace refuses", func(t *testing.T) {
		ws, site := newWorkspace(), newSite()
		_, err := db.Reserve(t.Context(), siteReq(ws, site, prov, 0, 1000, store.Limits{USD: "0.01"}), store.Limits{USD: "0.01"})
		wantScopeExceeded(t, err, store.ScopeWorkspace)
		wantNoPeriod(t, db, store.ScopeSite, site)
	})
	t.Run("the site is full, another site of the workspace is not", func(t *testing.T) {
		ws, full, free := newWorkspace(), newSite(), newSite()
		d := store.Limits{USD: "10"}
		mustReserve(t, db, siteReq(ws, full, prov, 0, 1000, store.Limits{USD: "0.03"}), d)
		_, err := db.Reserve(t.Context(), siteReq(ws, full, prov, 0, 1000, store.Limits{USD: "0.03"}), d)
		wantScopeExceeded(t, err, store.ScopeSite)
		mustReserve(t, db, siteReq(ws, free, prov, 0, 1000, store.Limits{USD: "0.03"}), d)
		wantScopePeriod(t, db, conn, store.ScopeWorkspace, ws, "0.06", "0", 2000, 0)
	})
}

// The workspace's period starts on the first day of the month, the site's on the current UTC
// day; the reservation row references both. A full period of yesterday does not refuse today.
func TestSitePeriodStarts(t *testing.T) {
	db, conn := openStore(t), rawConn(t)
	prov := exactProvider(t, conn)

	t.Run("the periods of one reservation", func(t *testing.T) {
		ws, site := newWorkspace(), newSite()
		id := mustReserve(t, db, siteReq(ws, site, prov, 0, 1000, store.Limits{USD: "1"}), store.Limits{USD: "10"})
		rp := readResPeriods(t, conn, id)
		if !rp.period.Valid || !rp.sitePeriod.Valid || rp.site != (uuid.NullUUID{UUID: site, Valid: true}) {
			t.Fatalf("reservation columns = %+v, want both periods and the site", rp)
		}
		wsP, siteP := periodByID(t, conn, rp.period.UUID), periodByID(t, conn, rp.sitePeriod.UUID)
		if wsP.scopeType != store.ScopeWorkspace || !wsP.startIsMonthDay {
			t.Errorf("workspace period = %+v, want the workspace scope starting on the first of the month", wsP)
		}
		if siteP.scopeType != store.ScopeSite || !siteP.startIsToday {
			t.Errorf("site period = %+v, want the site scope starting today (UTC)", siteP)
		}
		sameNumber(t, conn, "workspace limit_usd", *wsP.limitUSD, "10")
		sameNumber(t, conn, "site limit_usd", *siteP.limitUSD, "1")
		// BudgetStatus finds the same rows.
		if st, err := db.BudgetStatus(t.Context(), store.ScopeSite, site); err != nil || st.Period == nil || st.Period.Start != siteP.start {
			t.Errorf("BudgetStatus(site) = %+v, %v; want the period starting %s", st, err, siteP.start)
		}
	})

	t.Run("a full period of yesterday does not refuse today", func(t *testing.T) {
		ws, site := newWorkspace(), newSite()
		yesterday := uuid.Must(uuid.NewV7())
		if _, err := conn.Exec(t.Context(), `
			INSERT INTO gateway.budget_periods (id, scope_type, scope_id, period_start, limit_usd, spent_usd)
			VALUES ($1, 'site', $2, (now() AT TIME ZONE 'UTC')::date - 1, 1, 1)`, yesterday, site); err != nil {
			t.Fatal(err)
		}
		id := mustReserve(t, db, siteReq(ws, site, prov, 0, 1000, store.Limits{USD: "1"}), store.Limits{USD: "10"})
		if got := readResPeriods(t, conn, id).sitePeriod.UUID; got == yesterday {
			t.Fatal("the reservation used yesterday's period")
		}
		wantScopePeriod(t, db, conn, store.ScopeSite, site, "0.03", "0", 1000, 0)
		y := periodByID(t, conn, yesterday)
		sameNumber(t, conn, "yesterday spent_usd", y.spentUSD, "1")
		sameNumber(t, conn, "yesterday reserved_usd", y.reservedUSD, "0")
	})

	t.Run("a site with stored limits uses them, not the defaults", func(t *testing.T) {
		ws, site := newWorkspace(), newSite()
		if _, err := db.SetBudgetLimits(t.Context(), store.ScopeSite, site, both(store.Limits{USD: "2.5"}), store.Limits{USD: "99"}); err != nil {
			t.Fatal(err)
		}
		id := mustReserve(t, db, siteReq(ws, site, prov, 0, 1000, store.Limits{USD: "99", Tokens: int64p(7)}), store.Limits{USD: "10"})
		p := periodByID(t, conn, readResPeriods(t, conn, id).sitePeriod.UUID)
		sameNumber(t, conn, "site limit_usd", *p.limitUSD, "2.5")
		if p.limitTokens != nil {
			t.Errorf("site limit_tokens = %d, want none: the defaults must not mix in", *p.limitTokens)
		}
	})
}

// Without a site nothing changes: both site columns are NULL and no site period is created.
// A site together with the indexing scope is an error that writes nothing.
func TestSiteWithoutSite(t *testing.T) {
	db, conn := openStore(t), rawConn(t)
	prov := exactProvider(t, conn)

	t.Run("no site", func(t *testing.T) {
		ws := newWorkspace()
		id := mustReserve(t, db, newReq(ws, prov, "m", 0, 1000), store.Limits{USD: "10"})
		rp := readResPeriods(t, conn, id)
		if !rp.period.Valid || rp.sitePeriod.Valid || rp.site.Valid {
			t.Errorf("reservation columns = %+v, want a workspace period and NULL site columns", rp)
		}
		var n int
		if err := conn.QueryRow(t.Context(), `
			SELECT count(*) FROM gateway.budget_periods p
			WHERE p.scope_type = 'site' AND p.id IN (SELECT site_period_id FROM gateway.budget_reservations WHERE workspace_id = $1)`, ws,
		).Scan(&n); err != nil || n != 0 {
			t.Errorf("site periods of the workspace's reservations = %d, %v; want 0", n, err)
		}
	})
	t.Run("a site with the indexing scope", func(t *testing.T) {
		ws, site := newWorkspace(), newSite()
		req := siteReq(ws, site, prov, 1, 1, store.Limits{USD: "1"})
		req.Scope = store.ScopeIndexing
		_, err := db.Reserve(t.Context(), req, store.Limits{USD: "10"})
		if err == nil {
			t.Fatal("Reserve accepted a site with the indexing scope")
		}
		if _, isBE := errors.AsType[*store.BudgetExceededError](err); isBE {
			t.Errorf("error = %v, want a plain error, not a budget refusal", err)
		}
		wantNoPeriod(t, db, store.ScopeIndexing, ws)
		wantNoPeriod(t, db, store.ScopeWorkspace, ws)
		wantNoPeriod(t, db, store.ScopeSite, site)
		if n := countReservations(t, conn, `request_id = $1`, req.RequestID); n != 0 {
			t.Errorf("reservations = %d, want none", n)
		}
	})
}

// settleCases are the settlements of TestSiteSettlement. Reserved: 2M input tokens at the worst
// input price 3 + 1M output at 2 = 8 USD, 3M tokens. Used: 1M input at 1, 0.5M output at 2,
// 0.2M cache write at 3, 0.4M cache read at 0.5 = 2.8 USD, 2.1M tokens.
var settleCases = map[string]struct {
	priced       bool
	charge       bool
	mutate       func(u *store.UsageEvent)
	wantSpent    string
	wantSpentTok int64
}{
	"reported usage":                    {priced: true, wantSpent: "2.8", wantSpentTok: 2_100_000},
	"the reserved amount is charged":    {priced: true, charge: true, mutate: failedAttempt, wantSpent: "8", wantSpentTok: 3_000_000},
	"no usage, the reservation charged": {priced: true, charge: true, mutate: noUsage, wantSpent: "8", wantSpentTok: 3_000_000},
	"unpriced: tokens only":             {wantSpent: "0", wantSpentTok: 2_100_000},
	"unpriced, charged":                 {charge: true, mutate: failedAttempt, wantSpent: "0", wantSpentTok: 3_000_000},
}

// siteSettlementFixture reserves a bystander and the attempt in a workspace and a site, and
// returns what the settlement needs.
func siteSettlementFixture(t *testing.T, db *store.Store, conn *pgx.Conn, priced bool) (
	ws, site uuid.UUID, req store.ReserveRequest, id uuid.UUID, keep string,
) {
	t.Helper()
	var (
		prov string
		d    store.Limits
	)
	if priced {
		prov, _ = pricedProvider(t, conn)
		d, keep = store.Limits{USD: "100"}, "0.005"
	} else {
		prov = uniq("noprice")
		d, keep = store.Limits{Tokens: int64p(10_000_000)}, "0"
	}
	ws, site = newWorkspace(), newSite()
	mustReserve(t, db, siteReq(ws, site, prov, 1000, 1000, d), d) // 0.005 USD, 2000 tokens
	req = siteReq(ws, site, prov, 2_000_000, 1_000_000, d)
	id = mustReserve(t, db, req, d)
	return ws, site, req, id, keep
}

// Acceptance 4 and 5: the settlement changes both periods by the same amounts, in the same
// transaction as the usage row, which has the site_id.
func TestSiteSettlement(t *testing.T) {
	db, conn := openStore(t), rawConn(t)
	for name, tc := range settleCases {
		t.Run(name, func(t *testing.T) {
			ws, site, req, id, keep := siteSettlementFixture(t, db, conn, tc.priced)
			wantBefore := "8.005"
			if !tc.priced {
				wantBefore = "0"
			}
			wantScopePeriod(t, db, conn, store.ScopeWorkspace, ws, wantBefore, "0", 3_002_000, 0)
			wantScopePeriod(t, db, conn, store.ScopeSite, site, wantBefore, "0", 3_002_000, 0)

			u := attemptOf(req, id)
			u.SiteID = uuid.NullUUID{UUID: site, Valid: true}
			u.ChargeReserved = tc.charge
			if tc.mutate != nil {
				tc.mutate(&u)
			}
			record(t, db, u)

			wantScopePeriod(t, db, conn, store.ScopeWorkspace, ws, keep, tc.wantSpent, 2000, tc.wantSpentTok)
			wantScopePeriod(t, db, conn, store.ScopeSite, site, keep, tc.wantSpent, 2000, tc.wantSpentTok)
			if _, found := readReservation(t, conn, id); found {
				t.Error("the reservation is still there after the attempt settled it")
			}
			if got := usageSites(t, conn, req.RequestID); len(got) != 1 || got[0] != (uuid.NullUUID{UUID: site, Valid: true}) {
				t.Errorf("usage rows' site_id = %v, want one row with %s", got, site)
			}
		})
	}

	t.Run("through FinishGeneration", func(t *testing.T) {
		for name, tc := range settleCases {
			t.Run(name, func(t *testing.T) {
				ws, site, req, id, keep := siteSettlementFixture(t, db, conn, tc.priced)
				u := attemptOf(req, id)
				u.SiteID = uuid.NullUUID{UUID: site, Valid: true}
				u.ChargeReserved = tc.charge
				if tc.mutate != nil {
					tc.mutate(&u)
				}
				key := store.GenerationKey{WorkspaceID: ws, IdemHash: sha32(), RequestHash: sha32()}
				l := mustClaim(t, db, key)
				if !mustFinish(t, db, l, okOutcome(), genAttempt(u)) {
					t.Fatal("FinishGeneration did not commit")
				}
				wantScopePeriod(t, db, conn, store.ScopeWorkspace, ws, keep, tc.wantSpent, 2000, tc.wantSpentTok)
				wantScopePeriod(t, db, conn, store.ScopeSite, site, keep, tc.wantSpent, 2000, tc.wantSpentTok)
				if got := usageSites(t, conn, req.RequestID); len(got) != 1 || got[0] != (uuid.NullUUID{UUID: site, Valid: true}) {
					t.Errorf("usage rows' site_id = %v, want one row with %s", got, site)
				}
			})
		}
	})

	t.Run("through InsertUsageEvent", func(t *testing.T) {
		ws, site, req, id, keep := siteSettlementFixture(t, db, conn, true)
		u := attemptOf(req, id)
		u.SiteID = uuid.NullUUID{UUID: site, Valid: true}
		if _, err := db.InsertUsageEvent(t.Context(), u); err != nil {
			t.Fatal(err)
		}
		wantScopePeriod(t, db, conn, store.ScopeWorkspace, ws, keep, "2.8", 2000, 2_100_000)
		wantScopePeriod(t, db, conn, store.ScopeSite, site, keep, "2.8", 2000, 2_100_000)
	})
}

// A usage row of a call with a site keeps the site_id, one without keeps NULL; this holds for
// a local attempt, which reserves nothing.
func TestInsertUsageEventSiteID(t *testing.T) {
	db, conn := openStore(t), rawConn(t)
	base := store.UsageEvent{
		WorkspaceID: newWorkspace(), Operation: "chat.completions", Provider: "mock", Model: "echo", Attempt: 1,
		LatencyMs: 1, Outcome: store.OutcomeSuccess,
	}
	site := newSite()
	for name, want := range map[string]uuid.NullUUID{"with a site": {UUID: site, Valid: true}, "without a site": {}} {
		t.Run(name, func(t *testing.T) {
			e := base
			e.RequestID, e.SiteID = "req-"+uuid.NewString(), want
			id, err := db.InsertUsageEvent(t.Context(), e)
			if err != nil {
				t.Fatal(err)
			}
			var got uuid.NullUUID
			if err := conn.QueryRow(t.Context(), `SELECT site_id FROM gateway.llm_usage_events WHERE id = $1`, id).Scan(&got); err != nil {
				t.Fatal(err)
			}
			if got != want {
				t.Errorf("site_id = %v, want %v", got, want)
			}
		})
	}
}

// A reservation settles in the periods it reserved, also after they ended: the day or the
// month changed, and the period of today or this month must not be touched.
func TestSiteSettlesInItsOwnPeriods(t *testing.T) {
	db, conn := openStore(t), rawConn(t)
	prov, _ := pricedProvider(t, conn)
	ws, site := newWorkspace(), newSite()
	d := store.Limits{USD: "100"}

	req := siteReq(ws, site, prov, 1000, 1000, d) // 0.005 USD, 2000 tokens
	id := mustReserve(t, db, req, d)
	rp := readResPeriods(t, conn, id)

	// Midnight passes: the periods of the reservation become yesterday's and last month's.
	if _, err := conn.Exec(t.Context(), `UPDATE gateway.budget_periods SET period_start = period_start - 1 WHERE id = $1`, rp.sitePeriod.UUID); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(t.Context(),
		`UPDATE gateway.budget_periods SET period_start = (period_start - interval '1 month')::date WHERE id = $1`, rp.period.UUID); err != nil {
		t.Fatal(err)
	}
	// A later reservation opens today's and this month's periods.
	mustReserve(t, db, siteReq(ws, site, prov, 1000, 1000, d), d)
	wantScopePeriod(t, db, conn, store.ScopeSite, site, "0.005", "0", 2000, 0)
	wantScopePeriod(t, db, conn, store.ScopeWorkspace, ws, "0.005", "0", 2000, 0)

	u := attemptOf(req, id)
	u.SiteID = uuid.NullUUID{UUID: site, Valid: true}
	u.InputTokens, u.OutputTokens, u.CacheWriteTokens, u.CacheReadTokens = 1000, 1000, 0, 0 // 0.003 USD
	record(t, db, u)

	for what, pid := range map[string]uuid.UUID{"site": rp.sitePeriod.UUID, "workspace": rp.period.UUID} {
		p := periodByID(t, conn, pid)
		sameNumber(t, conn, "ended "+what+" period reserved_usd", p.reservedUSD, "0")
		sameNumber(t, conn, "ended "+what+" period spent_usd", p.spentUSD, "0.003")
		if p.reservedTokens != 0 || p.spentTokens != 2000 {
			t.Errorf("ended %s period tokens reserved %d, spent %d; want 0, 2000", what, p.reservedTokens, p.spentTokens)
		}
	}
	// Today's periods are as the later reservation left them.
	wantScopePeriod(t, db, conn, store.ScopeSite, site, "0.005", "0", 2000, 0)
	wantScopePeriod(t, db, conn, store.ScopeWorkspace, ws, "0.005", "0", 2000, 0)
}

// ReleaseReservation gives both periods back, charges nothing and writes no usage row; a
// second release changes nothing.
func TestSiteRelease(t *testing.T) {
	db, conn := openStore(t), rawConn(t)
	prov, _ := pricedProvider(t, conn)
	ws, site := newWorkspace(), newSite()
	d := store.Limits{USD: "100"}
	mustReserve(t, db, siteReq(ws, site, prov, 1000, 1000, d), d) // bystander: 0.005 USD, 2000 tokens
	req := siteReq(ws, site, prov, 2_000_000, 1_000_000, d)
	id := mustReserve(t, db, req, d)
	wantScopePeriod(t, db, conn, store.ScopeWorkspace, ws, "8.005", "0", 3_002_000, 0)
	wantScopePeriod(t, db, conn, store.ScopeSite, site, "8.005", "0", 3_002_000, 0)

	for i := range 2 {
		if err := db.ReleaseReservation(t.Context(), id); err != nil {
			t.Fatalf("release %d = %v", i+1, err)
		}
		wantScopePeriod(t, db, conn, store.ScopeWorkspace, ws, "0.005", "0", 2000, 0)
		wantScopePeriod(t, db, conn, store.ScopeSite, site, "0.005", "0", 2000, 0)
	}
	if _, found := readReservation(t, conn, id); found {
		t.Error("the reservation is still there")
	}
	if got := usageSites(t, conn, req.RequestID); len(got) != 0 {
		t.Errorf("usage rows = %v, want none", got)
	}
}

// Acceptance 3: the reaper settles expired reservations in both periods and writes exactly
// one usage row for each, with its site_id (NULL for a reservation without a site), over
// several workspaces and sites in one batch. A reservation that has not expired stays.
func TestSiteReapBatch(t *testing.T) {
	db, conn := openStore(t), rawConn(t)
	prov, _ := pricedProvider(t, conn)
	ws1, ws2 := newWorkspace(), newWorkspace()
	s1, s2 := newSite(), newSite()
	d := store.Limits{USD: "100"}

	type entry struct {
		ws   uuid.UUID
		site *uuid.UUID
		live bool
		req  store.ReserveRequest
		id   uuid.UUID
	}
	entries := []*entry{
		{ws: ws1, site: &s1}, {ws: ws1, site: &s1}, {ws: ws1, site: &s2}, {ws: ws2, site: &s1},
		{ws: ws2}, {ws: ws1}, {ws: ws2, site: &s2}, {ws: ws1, site: &s1, live: true},
	}
	for _, e := range entries {
		// 1000 input tokens at the worst price 3 + 2000 output at 2 = 0.007 USD, 3000 tokens.
		if e.site != nil {
			e.req = siteReq(e.ws, *e.site, prov, 1000, 2000, d)
		} else {
			e.req = newReq(e.ws, prov, "m", 1000, 2000)
		}
		e.id = mustReserve(t, db, e.req, d)
		if !e.live {
			expire(t, conn, e.id)
		}
	}
	wantScopePeriod(t, db, conn, store.ScopeWorkspace, ws1, "0.035", "0", 15_000, 0)
	wantScopePeriod(t, db, conn, store.ScopeSite, s1, "0.028", "0", 12_000, 0)

	n, err := db.ReapExpiredReservations(t.Context(), 10_000)
	if err != nil {
		t.Fatal(err)
	}
	if n < 7 {
		t.Fatalf("reaped = %d, want at least 7", n)
	}
	// ws1: 4 settled + the live one; ws2: 3 settled. s1: 3 settled + live; s2: 2 settled.
	wantScopePeriod(t, db, conn, store.ScopeWorkspace, ws1, "0.007", "0.028", 3000, 12_000)
	wantScopePeriod(t, db, conn, store.ScopeWorkspace, ws2, "0", "0.021", 0, 9000)
	wantScopePeriod(t, db, conn, store.ScopeSite, s1, "0.007", "0.021", 3000, 9000)
	wantScopePeriod(t, db, conn, store.ScopeSite, s2, "0", "0.014", 0, 6000)

	check := func(t *testing.T) {
		t.Helper()
		for i, e := range entries {
			_, found := readReservation(t, conn, e.id)
			if found != e.live {
				t.Errorf("entry %d: reservation found = %v, want %v", i, found, e.live)
			}
			got := usageSites(t, conn, e.req.RequestID)
			if e.live {
				if len(got) != 0 {
					t.Errorf("entry %d (live): usage rows %v, want none", i, got)
				}
				continue
			}
			want := uuid.NullUUID{}
			if e.site != nil {
				want = uuid.NullUUID{UUID: *e.site, Valid: true}
			}
			if len(got) != 1 || got[0] != want {
				t.Errorf("entry %d: usage rows' site_id = %v, want exactly one with %v", i, got, want)
			}
			rows := usageCostRows(t, conn, e.req.RequestID)
			if len(rows) != 1 || rows[0].outcome != store.OutcomeUnknown {
				t.Errorf("entry %d: usage rows = %+v, want one with outcome unknown", i, rows)
			}
		}
	}
	check(t)

	// A second pass charges nothing twice and writes no second row.
	if _, err := db.ReapExpiredReservations(t.Context(), 10_000); err != nil {
		t.Fatal(err)
	}
	wantScopePeriod(t, db, conn, store.ScopeWorkspace, ws1, "0.007", "0.028", 3000, 12_000)
	wantScopePeriod(t, db, conn, store.ScopeSite, s1, "0.007", "0.021", 3000, 9000)
	check(t)
}

// After the reaper the attempt's own record writes its row at the real cost and changes
// neither period, as for a workspace alone.
func TestSiteRecordAttemptAfterReaper(t *testing.T) {
	db, conn := openStore(t), rawConn(t)
	prov, _ := pricedProvider(t, conn)
	ws, site := newWorkspace(), newSite()
	req := siteReq(ws, site, prov, 1000, 1000, store.Limits{USD: "100"}) // 0.005 USD, 2000 tokens
	id := mustReserve(t, db, req, store.Limits{USD: "100"})
	expire(t, conn, id)
	if n, err := db.ReapExpiredReservations(t.Context(), 10_000); err != nil || n < 1 {
		t.Fatalf("reaped %d, error %v; want at least 1", n, err)
	}
	u := attemptOf(req, id)
	u.SiteID = uuid.NullUUID{UUID: site, Valid: true}
	u.InputTokens, u.OutputTokens, u.CacheWriteTokens, u.CacheReadTokens = 1000, 1000, 0, 0
	record(t, db, u)

	wantScopePeriod(t, db, conn, store.ScopeWorkspace, ws, "0", "0.005", 0, 2000)
	wantScopePeriod(t, db, conn, store.ScopeSite, site, "0", "0.005", 0, 2000)
	got := usageSites(t, conn, req.RequestID)
	if len(got) != 2 || got[0] != (uuid.NullUUID{UUID: site, Valid: true}) || got[1] != got[0] {
		t.Errorf("usage rows' site_id = %v, want two rows with %s (the reaper's and the attempt's)", got, site)
	}
}

// Test case 10: reservations, settlements, releases and reaper passes in parallel over two
// workspaces and two shared sites never deadlock, whatever the order they take the periods in.
// Every call ends without an error, and nothing stays reserved at the end.
func TestSiteNoDeadlock(t *testing.T) {
	const workers, rounds = 8, 25
	db, conn := openStore(t), rawConn(t)
	ctx := t.Context()
	prov := exactProvider(t, conn)
	wss := [2]uuid.UUID{newWorkspace(), newWorkspace()}
	sites := [2]uuid.UUID{newSite(), newSite()}
	big := store.Limits{USD: "1000000"}
	conns := make([]*pgx.Conn, workers) // pgx.Conn is not safe for concurrent use: one per worker
	for i := range conns {
		conns[i] = rawConn(t)
	}

	errs := make(chan error, workers*rounds*3)
	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rng := rand.New(rand.NewPCG(uint64(w), 67))
			for range rounds {
				ws := wss[rng.IntN(2)]
				req := newReq(ws, prov, "m", 0, 1000)
				u := store.UsageEvent{
					WorkspaceID: ws, RequestID: req.RequestID, Operation: req.Operation, Provider: prov, Model: "m",
					Attempt: 1, LatencyMs: 1, Outcome: store.OutcomeSuccess, OutputTokens: 500, UsageSource: "provider",
				}
				switch k := rng.IntN(3); k { // no site, or one of the two
				case 1, 2:
					req.Site = &store.SiteBudget{ID: sites[k-1], Defaults: big}
					u.SiteID = uuid.NullUUID{UUID: sites[k-1], Valid: true}
				}
				id, err := db.Reserve(ctx, req, big)
				if err != nil {
					errs <- err
					continue
				}
				u.ReservationID = uuid.NullUUID{UUID: id, Valid: true}
				switch rng.IntN(4) {
				case 0:
					_, err = db.InsertUsageEvent(ctx, u)
				case 1:
					u.ChargeReserved = true
					_, err = db.InsertUsageEvent(ctx, u)
				case 2:
					err = db.ReleaseReservation(ctx, id)
				default:
					_, err = conns[w].Exec(ctx, `
						UPDATE gateway.budget_reservations
						SET created_at = now() - interval '10 minutes', expires_at = now() - interval '5 minutes'
						WHERE id = $1`, id)
					if err == nil {
						_, err = db.ReapExpiredReservations(ctx, 50)
					}
				}
				if err != nil {
					errs <- err
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("a call failed: %v", err)
	}

	// Whatever the reaper left, settle it now: nothing may stay reserved.
	const mine = `workspace_id IN ($1, $2)`
	for range 20 {
		if _, err := conn.Exec(ctx, `
			UPDATE gateway.budget_reservations
			SET created_at = now() - interval '10 minutes', expires_at = now() - interval '5 minutes'
			WHERE `+mine, wss[0], wss[1]); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ReapExpiredReservations(ctx, 10_000); err != nil {
			t.Fatal(err)
		}
		if countReservations(t, conn, mine, wss[0], wss[1]) == 0 {
			break
		}
	}
	if left := countReservations(t, conn, mine, wss[0], wss[1]); left != 0 {
		t.Errorf("reservations left = %d, want 0", left)
	}
	for _, ws := range wss {
		wantNothingReserved(t, db, conn, store.ScopeWorkspace, ws)
	}
	for _, site := range sites {
		wantNothingReserved(t, db, conn, store.ScopeSite, site)
	}
}

func wantNothingReserved(t *testing.T, db *store.Store, conn *pgx.Conn, scope string, id uuid.UUID) {
	t.Helper()
	st, err := db.BudgetStatus(t.Context(), scope, id)
	if err != nil {
		t.Fatal(err)
	}
	if st.Period == nil {
		return // the scope never got a reservation through
	}
	sameNumber(t, conn, scope+" reserved_usd", st.Period.ReservedUSD, "0")
	if st.Period.ReservedTokens != 0 {
		t.Errorf("%s reserved_tokens = %d, want 0", scope, st.Period.ReservedTokens)
	}
}

// A model without a price is bounded by a token limit in each period: one without it refuses,
// and the workspace is checked before the site.
func TestSiteUnpricedModel(t *testing.T) {
	db, conn := openStore(t), rawConn(t)
	cases := map[string]struct {
		workspace, site store.Limits
		wantScope       string // empty: reserved
	}{
		"only the workspace has a token limit": {store.Limits{Tokens: int64p(1000)}, store.Limits{USD: "10"}, store.ScopeSite},
		"only the site has a token limit":      {store.Limits{USD: "10"}, store.Limits{Tokens: int64p(1000)}, store.ScopeWorkspace},
		"neither has one":                      {store.Limits{USD: "10"}, store.Limits{USD: "10"}, store.ScopeWorkspace},
		"both have one":                        {store.Limits{Tokens: int64p(1000)}, store.Limits{Tokens: int64p(1000)}, ""},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ws, site := newWorkspace(), newSite()
			_, err := db.Reserve(t.Context(), siteReq(ws, site, uniq("noprice"), 10, 10, tc.site), tc.workspace)
			if tc.wantScope == "" {
				if err != nil {
					t.Fatalf("Reserve = %v", err)
				}
				wantScopePeriod(t, db, conn, store.ScopeWorkspace, ws, "0", "0", 20, 0)
				wantScopePeriod(t, db, conn, store.ScopeSite, site, "0", "0", 20, 0)
				return
			}
			wantScopeExceeded(t, err, tc.wantScope)
			wantNoPeriod(t, db, store.ScopeWorkspace, ws)
			wantNoPeriod(t, db, store.ScopeSite, site)
		})
	}
}

// Acceptance 8: SetBudgetLimits and BudgetStatus work for the site scope. A new limit applies
// to today's period at once and not to yesterday's, the workspace's limits are untouched, and
// the next day's period starts from the stored limits.
func TestSiteSetBudgetLimits(t *testing.T) {
	db, conn := openStore(t), rawConn(t)
	ctx := t.Context()
	prov := exactProvider(t, conn)
	ws, site := newWorkspace(), newSite()
	siteDefaults := store.Limits{USD: "1", Tokens: int64p(500)}

	yesterday := uuid.Must(uuid.NewV7())
	if _, err := conn.Exec(ctx, `
		INSERT INTO gateway.budget_periods (id, scope_type, scope_id, period_start, limit_usd)
		VALUES ($1, 'site', $2, (now() AT TIME ZONE 'UTC')::date - 1, 1)`, yesterday, site); err != nil {
		t.Fatal(err)
	}
	id := mustReserve(t, db, siteReq(ws, site, prov, 0, 100, siteDefaults), store.Limits{USD: "10"})
	today := readResPeriods(t, conn, id).sitePeriod.UUID

	t.Run("the first set keeps the limit of today's period that it leaves out", func(t *testing.T) {
		got, err := db.SetBudgetLimits(ctx, store.ScopeSite, site, onlyUSD("5"), siteDefaults)
		if err != nil {
			t.Fatal(err)
		}
		wantLimits(t, conn, "returned", got, "5", int64p(500))
		p := periodByID(t, conn, today)
		wantLimits(t, conn, "today's period", store.Limits{USD: deref(p.limitUSD), Tokens: p.limitTokens}, "5", int64p(500))
		y := periodByID(t, conn, yesterday)
		wantLimits(t, conn, "yesterday's period", store.Limits{USD: deref(y.limitUSD), Tokens: y.limitTokens}, "1", nil)
	})
	t.Run("the workspace is untouched", func(t *testing.T) {
		st, err := db.BudgetStatus(ctx, store.ScopeWorkspace, ws)
		if err != nil {
			t.Fatal(err)
		}
		if st.Limits != nil {
			t.Errorf("workspace limits row = %+v, want none", st.Limits)
		}
		if st.Period == nil {
			t.Fatal("no workspace period")
		}
		wantLimits(t, conn, "workspace period", st.Period.Limits, "10", nil)
	})
	t.Run("status shows the limits row and today's period", func(t *testing.T) {
		st, err := db.BudgetStatus(ctx, store.ScopeSite, site)
		if err != nil || st.Limits == nil || st.Period == nil {
			t.Fatalf("BudgetStatus = %+v, %v; want both", st, err)
		}
		wantLimits(t, conn, "limits row", *st.Limits, "5", int64p(500))
		if st.Period.ReservedTokens != 100 {
			t.Errorf("period reserved_tokens = %d, want 100", st.Period.ReservedTokens)
		}
	})
	t.Run("the next day starts a period with the stored limits", func(t *testing.T) {
		// Today's period becomes yesterday's (the day passed); a new reservation opens a new one.
		if _, err := conn.Exec(ctx, `UPDATE gateway.budget_periods SET period_start = period_start - 2 WHERE id = $1`, yesterday); err != nil {
			t.Fatal(err)
		}
		if _, err := conn.Exec(ctx, `UPDATE gateway.budget_periods SET period_start = period_start - 1 WHERE id = $1`, today); err != nil {
			t.Fatal(err)
		}
		id := mustReserve(t, db, siteReq(ws, site, prov, 0, 10, store.Limits{USD: "99"}), store.Limits{USD: "10"})
		p := periodByID(t, conn, readResPeriods(t, conn, id).sitePeriod.UUID)
		if !p.startIsToday || p.reservedTokens != 10 {
			t.Errorf("new period = %+v, want today's, holding only the new reservation", p)
		}
		wantLimits(t, conn, "new period", store.Limits{USD: deref(p.limitUSD), Tokens: p.limitTokens}, "5", int64p(500))
	})
	t.Run("the site and a workspace with the same ID have separate limits", func(t *testing.T) {
		same := newSite()
		if _, err := db.SetBudgetLimits(ctx, store.ScopeSite, same, both(store.Limits{USD: "3"}), siteDefaults); err != nil {
			t.Fatal(err)
		}
		st, err := db.BudgetStatus(ctx, store.ScopeWorkspace, same)
		if err != nil || st.Limits != nil {
			t.Errorf("workspace status = %+v, %v; want no limits row", st, err)
		}
	})
	t.Run("both limits off is refused", func(t *testing.T) {
		_, err := db.SetBudgetLimits(ctx, store.ScopeSite, site, both(store.Limits{}), siteDefaults)
		if !errors.Is(err, store.ErrNoLimit) {
			t.Errorf("SetBudgetLimits = %v, want ErrNoLimit", err)
		}
	})
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// A period insert that another transaction has not committed yet must not make SetBudgetLimits
// miss it, for a site's day as for a workspace's month: the first reservation of a day inserts
// the period, and a limit set meanwhile has to reach it. The order is that of
// TestSetBudgetLimitsWaitsForReserve, with the site's period held by the raw transaction.
func TestSiteSetBudgetLimitsWaitsForReserve(t *testing.T) {
	db, conn := openStore(t), rawConn(t)
	ctx := t.Context()
	prov, _ := pricedProvider(t, conn)

	for name, commit := range map[string]bool{"insert rolled back": false, "insert committed": true} {
		t.Run(name, func(t *testing.T) {
			ws, site := newWorkspace(), newSite()
			holder, watch := rawConn(t), rawConn(t)
			tx, err := holder.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = tx.Rollback(context.WithoutCancel(ctx)) })
			if _, err := tx.Exec(ctx, `
				INSERT INTO gateway.budget_periods (id, scope_type, scope_id, period_start, limit_usd)
				VALUES ($1, 'site', $2, (now() AT TIME ZONE 'UTC')::date, 100)`,
				uuid.Must(uuid.NewV7()), site); err != nil {
				t.Fatal(err)
			}
			var holderPID int32
			if err := tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&holderPID); err != nil {
				t.Fatal(err)
			}

			reserved := make(chan error, 1)
			go func() {
				_, err := db.Reserve(ctx, siteReq(ws, site, prov, 1, 1, store.Limits{USD: "10"}), store.Limits{USD: "10"})
				reserved <- err
			}()
			reservePID := waitBlockedBy(t, watch, holderPID)

			type setResult struct {
				limits store.Limits
				err    error
			}
			set := make(chan setResult, 1)
			go func() {
				l, err := db.SetBudgetLimits(ctx, store.ScopeSite, site, onlyUSD("1"), store.Limits{USD: "10"})
				set <- setResult{l, err}
			}()
			waitBlockedBy(t, watch, reservePID)

			select {
			case r := <-set:
				t.Fatalf("SetBudgetLimits returned (%+v, %v) while Reserve was still running", r.limits, r.err)
			default:
			}

			if commit {
				err = tx.Commit(ctx)
			} else {
				err = tx.Rollback(ctx)
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := <-reserved; err != nil {
				t.Fatalf("Reserve = %v", err)
			}
			r := <-set
			if r.err != nil {
				t.Fatalf("SetBudgetLimits = %v", r.err)
			}
			wantLimits(t, conn, "returned", r.limits, "1", nil)

			st, err := db.BudgetStatus(ctx, store.ScopeSite, site)
			if err != nil || st.Period == nil {
				t.Fatalf("BudgetStatus = %+v, %v", st, err)
			}
			wantLimits(t, conn, "the period", st.Period.Limits, "1", nil)
			if st.Period.ReservedTokens != 2 {
				t.Errorf("reserved_tokens = %d, want the 2 of the waiting Reserve", st.Period.ReservedTokens)
			}
		})
	}
}

// Migration 000012: the CHECK ties site_id and site_period_id together, the foreign key needs
// a real period, and a reservation row without a site stays valid.
func TestSiteMigrationConstraints(t *testing.T) {
	db, conn := openStore(t), rawConn(t)
	ctx := t.Context()
	const (
		check = "23514"
		fk    = "23503"
	)
	prov, _ := pricedProvider(t, conn)
	ws, site := newWorkspace(), newSite()
	mustReserve(t, db, newReq(ws, prov, "m", 1, 1), store.Limits{USD: "10"})
	var periodID uuid.UUID
	if err := conn.QueryRow(ctx, `SELECT id FROM gateway.budget_periods WHERE scope_id = $1`, ws).Scan(&periodID); err != nil {
		t.Fatal(err)
	}

	insert := func(siteID, sitePeriodID uuid.NullUUID) (uuid.UUID, error) {
		id := uuid.Must(uuid.NewV7())
		_, err := conn.Exec(ctx, `
			INSERT INTO gateway.budget_reservations
				(id, budget_period_id, workspace_id, request_id, operation, provider, model, attempt,
				 input_tokens, output_tokens, amount_tokens, expires_at, site_id, site_period_id)
			VALUES ($1, $2, $3, 'r', 'chat.completions', 'p', 'm', 1, 0, 0, 0, now() + interval '1 hour', $4, $5)`,
			id, periodID, ws, siteID, sitePeriodID)
		if err == nil {
			t.Cleanup(func() {
				_, _ = conn.Exec(context.WithoutCancel(ctx), `DELETE FROM gateway.budget_reservations WHERE id = $1`, id)
			})
		}
		return id, err //nolint:wrapcheck // test helper
	}
	some := func(id uuid.UUID) uuid.NullUUID { return uuid.NullUUID{UUID: id, Valid: true} }

	t.Run("site_id without site_period_id", func(t *testing.T) {
		_, err := insert(some(site), uuid.NullUUID{})
		wantViolation(t, err, check, "budget_reservations_site_check")
	})
	t.Run("site_period_id without site_id", func(t *testing.T) {
		_, err := insert(uuid.NullUUID{}, some(periodID))
		wantViolation(t, err, check, "budget_reservations_site_check")
	})
	t.Run("site_period_id must exist", func(t *testing.T) {
		_, err := insert(some(site), some(uuid.Must(uuid.NewV7())))
		wantViolation(t, err, fk, "")
	})
	t.Run("both NULL is a call without a site", func(t *testing.T) {
		if _, err := insert(uuid.NullUUID{}, uuid.NullUUID{}); err != nil {
			t.Errorf("insert = %v, want it accepted", err)
		}
	})
	t.Run("both set", func(t *testing.T) {
		if _, err := insert(some(site), some(periodID)); err != nil {
			t.Errorf("insert = %v, want it accepted", err)
		}
	})
	t.Run("a period that a reservation references cannot be deleted", func(t *testing.T) {
		s := newSite()
		id := mustReserve(t, db, siteReq(newWorkspace(), s, prov, 1, 1, store.Limits{USD: "1"}), store.Limits{USD: "1"})
		sitePeriod := readResPeriods(t, conn, id).sitePeriod.UUID
		_, err := conn.Exec(ctx, `DELETE FROM gateway.budget_periods WHERE id = $1`, sitePeriod)
		wantViolation(t, err, fk, "")
	})
}
