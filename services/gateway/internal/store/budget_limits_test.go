package store_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/store"
)

// A limit the change does not set keeps the value in force: the stored one, else the current
// period's, else the default (what Reserve would give the next period). Setting one limit
// never removes the other.
func TestSetBudgetLimitsPartial(t *testing.T) {
	db, conn := openStore(t), rawConn(t)
	ctx := t.Context()
	prov, _ := pricedProvider(t, conn)

	t.Run("keeps the stored limit", func(t *testing.T) {
		ws := newWorkspace()
		mustSet(t, db, ws, both(store.Limits{USD: "10", Tokens: int64p(100)}), store.Limits{USD: "1"})

		wantLimits(t, conn, "usd only", mustSet(t, db, ws, onlyUSD("20"), store.Limits{USD: "1"}), "20", int64p(100))
		wantLimits(t, conn, "tokens only", mustSet(t, db, ws, onlyTokens(int64p(200)), store.Limits{USD: "1"}), "20", int64p(200))
		wantLimits(t, conn, "tokens removed", mustSet(t, db, ws, onlyTokens(nil), store.Limits{USD: "1"}), "20", nil)

		st, err := db.BudgetStatus(ctx, store.ScopeWorkspace, ws)
		if err != nil || st.Limits == nil {
			t.Fatalf("status = %+v, error %v; want a limits row", st, err)
		}
		wantLimits(t, conn, "stored", *st.Limits, "20", nil)
	})

	t.Run("no limits row and no period: the default stays", func(t *testing.T) {
		ws := newWorkspace()
		// The first set with one flag must not drop the USD limit the workspace runs on.
		got := mustSet(t, db, ws, onlyTokens(int64p(5000)), store.Limits{USD: "10"})
		wantLimits(t, conn, "returned", got, "10", int64p(5000))

		st, err := db.BudgetStatus(ctx, store.ScopeWorkspace, ws)
		if err != nil || st.Limits == nil {
			t.Fatalf("status = %+v, error %v; want a limits row", st, err)
		}
		wantLimits(t, conn, "stored", *st.Limits, "10", int64p(5000))

		mustReserve(t, db, newReq(ws, prov, "m", 1, 1), store.Limits{USD: "99"})
		wantLimits(t, conn, "the next period", mustPeriod(t, db, ws).Limits, "10", int64p(5000))
	})

	t.Run("no limits row and no period: the default's tokens stay", func(t *testing.T) {
		ws := newWorkspace()
		got := mustSet(t, db, ws, onlyUSD("2"), store.Limits{USD: "10", Tokens: int64p(9)})
		wantLimits(t, conn, "returned", got, "2", int64p(9))
	})

	t.Run("no limits row: the current period's limit stays", func(t *testing.T) {
		ws := newWorkspace()
		mustReserve(t, db, newReq(ws, prov, "m", 1, 1), store.Limits{USD: "7"})
		// The default changed since (a new env value); the period in force is what counts.
		got := mustSet(t, db, ws, onlyTokens(int64p(500)), store.Limits{USD: "99"})
		wantLimits(t, conn, "returned", got, "7", int64p(500))
		wantLimits(t, conn, "period", mustPeriod(t, db, ws).Limits, "7", int64p(500))
	})

	t.Run("the other limit can be removed", func(t *testing.T) {
		ws := newWorkspace()
		got := mustSet(t, db, ws, onlyUSD(""), store.Limits{USD: "10", Tokens: int64p(5)})
		wantLimits(t, conn, "returned", got, "", int64p(5))
	})

	t.Run("a change that leaves no limit is refused and writes nothing", func(t *testing.T) {
		cases := map[string]struct {
			stored   *store.Limits // set first, both flags
			change   store.LimitsChange
			defaults store.Limits
		}{
			"usd removed, only usd stored":       {&store.Limits{USD: "10"}, onlyUSD(""), store.Limits{USD: "1"}},
			"tokens removed, only tokens stored": {&store.Limits{Tokens: int64p(100)}, onlyTokens(nil), store.Limits{USD: "1"}},
			"usd removed, only the default usd":  {nil, onlyUSD(""), store.Limits{USD: "10"}},
			"both removed":                       {&store.Limits{USD: "10"}, both(store.Limits{}), store.Limits{USD: "1"}},
		}
		for name, tc := range cases {
			t.Run(name, func(t *testing.T) {
				ws := newWorkspace()
				if tc.stored != nil {
					mustSet(t, db, ws, both(*tc.stored), tc.defaults)
				}
				_, err := db.SetBudgetLimits(ctx, store.ScopeWorkspace, ws, tc.change, tc.defaults)
				if !errors.Is(err, store.ErrNoLimit) {
					t.Fatalf("SetBudgetLimits = %v, want ErrNoLimit", err)
				}
				st, err := db.BudgetStatus(ctx, store.ScopeWorkspace, ws)
				if err != nil {
					t.Fatal(err)
				}
				if tc.stored == nil {
					if st.Limits != nil {
						t.Errorf("limits row = %+v, want none written", st.Limits)
					}
					return
				}
				if st.Limits == nil {
					t.Fatal("the stored limits row is gone")
				}
				wantLimits(t, conn, "stored", *st.Limits, tc.stored.USD, tc.stored.Tokens)
			})
		}
	})
}

// Two partial changes of one scope at once both land: each merges into the other's result, so
// no change is lost (the old read-then-write lost one of them).
func TestSetBudgetLimitsConcurrentPartial(t *testing.T) {
	db, conn := openStore(t), rawConn(t)
	ctx := t.Context()
	const rounds = 20

	cases := map[string]bool{"with a limits row": true, "without a limits row": false}
	for name, withRow := range cases {
		t.Run(name, func(t *testing.T) {
			for range rounds {
				ws := newWorkspace()
				defaults := store.Limits{USD: "10"}
				if withRow {
					mustSet(t, db, ws, both(store.Limits{USD: "10", Tokens: int64p(100)}), defaults)
				}
				var (
					wg   sync.WaitGroup
					errs [2]error
				)
				start := make(chan struct{})
				for i, c := range []store.LimitsChange{onlyUSD("20"), onlyTokens(int64p(200))} {
					wg.Add(1)
					go func() {
						defer wg.Done()
						<-start
						_, errs[i] = db.SetBudgetLimits(ctx, store.ScopeWorkspace, ws, c, defaults)
					}()
				}
				close(start)
				wg.Wait()
				if errs[0] != nil || errs[1] != nil {
					t.Fatalf("SetBudgetLimits errors = %v", errs)
				}
				st, err := db.BudgetStatus(ctx, store.ScopeWorkspace, ws)
				if err != nil || st.Limits == nil {
					t.Fatalf("status = %+v, error %v; want a limits row", st, err)
				}
				wantLimits(t, conn, "stored", *st.Limits, "20", int64p(200))
			}
		})
	}
}

// The new limit also reaches the periods that start after the current month began, and leaves
// earlier months alone.
func TestSetBudgetLimitsPeriods(t *testing.T) {
	db, conn := openStore(t), rawConn(t)
	ctx := t.Context()
	prov, _ := pricedProvider(t, conn)
	ws := newWorkspace()

	insert := func(shift string) {
		t.Helper()
		if _, err := conn.Exec(ctx, `
			INSERT INTO gateway.budget_periods (id, scope_type, scope_id, period_start, limit_usd)
			VALUES ($1, 'workspace', $2, (date_trunc('month', now() AT TIME ZONE 'UTC') + $3::text::interval)::date, 50)`,
			uuid.Must(uuid.NewV7()), ws, shift); err != nil {
			t.Fatal(err)
		}
	}
	insert("-1 month")
	insert("1 month")
	mustReserve(t, db, newReq(ws, prov, "m", 1, 1), store.Limits{USD: "10", Tokens: int64p(1000)})

	mustSet(t, db, ws, both(store.Limits{USD: "1", Tokens: int64p(10)}), store.Limits{USD: "10"})

	rows, err := conn.Query(ctx, `
		SELECT period_start < date_trunc('month', now() AT TIME ZONE 'UTC')::date,
			period_start > date_trunc('month', now() AT TIME ZONE 'UTC')::date, limit_usd::text, limit_tokens
		FROM gateway.budget_periods WHERE scope_type = 'workspace' AND scope_id = $1 ORDER BY period_start`, ws)
	if err != nil {
		t.Fatal(err)
	}
	type row struct {
		before, after bool
		usd           *string
		tokens        *int64
	}
	got, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (row, error) {
		var x row
		err := r.Scan(&x.before, &x.after, &x.usd, &x.tokens)
		return x, err //nolint:wrapcheck // test helper
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || !got[0].before || got[1].before || got[1].after || !got[2].after {
		t.Fatalf("periods = %+v, want the previous, the current and the next month", got)
	}
	if got[0].usd == nil || got[0].tokens != nil {
		t.Errorf("previous month = %v / %v, want its own 50 USD and no tokens", got[0].usd, got[0].tokens)
	} else {
		sameNumber(t, conn, "previous month limit_usd", *got[0].usd, "50")
	}
	for _, i := range []int{1, 2} {
		if got[i].usd == nil || got[i].tokens == nil || *got[i].tokens != 10 {
			t.Errorf("period %d = %v / %v, want the new limits 1 USD and 10 tokens", i, got[i].usd, got[i].tokens)
			continue
		}
		sameNumber(t, conn, "limit_usd", *got[i].usd, "1")
	}
}

// waitBlockedBy polls until a backend waits for the backend blocker and returns its PID. It
// reads the lock graph of the server, so it needs no sleep and no knowledge of what is locked.
func waitBlockedBy(t *testing.T, watch *pgx.Conn, blocker int32) int32 {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		var pid int32
		err := watch.QueryRow(ctx,
			`SELECT pid FROM pg_stat_activity WHERE $1::int = ANY(pg_blocking_pids(pid)) LIMIT 1`, blocker).Scan(&pid)
		if err == nil {
			return pid
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("watch the lock graph: %v", err)
		}
		select {
		case <-ctx.Done():
			t.Fatalf("no backend is blocked by backend %d", blocker)
		case <-tick.C:
		}
	}
}

// A period insert that another transaction has not committed yet must not make
// SetBudgetLimits miss it: the first Reserve of a month inserts the period, and a limit set
// meanwhile has to reach it (acceptance 8: a new limit applies to the current period at once).
//
// The order, with three connections: (1) a raw transaction inserts the period and stays open;
// (2) Reserve takes its shared limits lock and waits for that insert; (3) SetBudgetLimits starts
// and has to wait for Reserve; (4) the raw transaction ends, Reserve finishes, and only then the
// change runs and finds the period. A raw insert alone takes no advisory lock, so it is Reserve
// that has to be in the middle.
func TestSetBudgetLimitsWaitsForReserve(t *testing.T) {
	db, conn := openStore(t), rawConn(t)
	ctx := t.Context()
	prov, _ := pricedProvider(t, conn)

	cases := map[string]bool{"insert rolled back": false, "insert committed": true}
	for name, commit := range cases {
		t.Run(name, func(t *testing.T) {
			ws := newWorkspace()
			holder, watch := rawConn(t), rawConn(t)
			tx, err := holder.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = tx.Rollback(context.WithoutCancel(ctx)) })
			if _, err := tx.Exec(ctx, `
				INSERT INTO gateway.budget_periods (id, scope_type, scope_id, period_start, limit_usd)
				VALUES ($1, 'workspace', $2, date_trunc('month', now() AT TIME ZONE 'UTC')::date, 100)`,
				uuid.Must(uuid.NewV7()), ws); err != nil {
				t.Fatal(err)
			}
			var holderPID int32
			if err := tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&holderPID); err != nil {
				t.Fatal(err)
			}

			reserved := make(chan error, 1)
			go func() {
				_, err := db.Reserve(ctx, newReq(ws, prov, "m", 1, 1), store.Limits{USD: "10"})
				reserved <- err
			}()
			reservePID := waitBlockedBy(t, watch, holderPID)

			type setResult struct {
				limits store.Limits
				err    error
			}
			set := make(chan setResult, 1)
			go func() {
				l, err := db.SetBudgetLimits(ctx, store.ScopeWorkspace, ws, onlyUSD("1"), store.Limits{USD: "10"})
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

			p := mustPeriod(t, db, ws)
			wantLimits(t, conn, "the period", p.Limits, "1", nil)
			if p.ReservedTokens != 2 {
				t.Errorf("reserved_tokens = %d, want the 2 of the waiting Reserve", p.ReservedTokens)
			}
		})
	}
}

// ReleaseReservation gives back the amounts of a reservation whose attempt never started:
// nothing is spent and no usage row is written.
func TestReleaseReservation(t *testing.T) {
	db, conn := openStore(t), rawConn(t)
	ctx := t.Context()
	prov, _ := pricedProvider(t, conn)

	// 1000 input tokens at the worst price 3 + 2000 output at 2 = 0.007 USD, 3000 tokens.
	reserve := func(t *testing.T, ws uuid.UUID, d store.Limits) (store.ReserveRequest, uuid.UUID) {
		t.Helper()
		req := newReq(ws, prov, "m", 1000, 2000)
		return req, mustReserve(t, db, req, d)
	}

	t.Run("restores the amounts and writes no usage row", func(t *testing.T) {
		ws := newWorkspace()
		req, id := reserve(t, ws, store.Limits{USD: "100"})
		wantPeriod(t, db, conn, ws, "0.007", "0", 3000, 0)
		if err := db.ReleaseReservation(ctx, id); err != nil {
			t.Fatalf("ReleaseReservation = %v", err)
		}
		wantPeriod(t, db, conn, ws, "0", "0", 0, 0)
		if _, found := readReservation(t, conn, id); found {
			t.Error("the reservation is still there")
		}
		if rows := usageCostRows(t, conn, req.RequestID); len(rows) != 0 {
			t.Errorf("usage rows = %+v, want none", rows)
		}
	})

	t.Run("the room is free again", func(t *testing.T) {
		ws := newWorkspace()
		d := store.Limits{USD: "0.007"} // exactly one reservation fits
		_, id := reserve(t, ws, d)
		_, err := db.Reserve(ctx, newReq(ws, prov, "m", 1000, 2000), d)
		wantExceeded(t, err)
		if err := db.ReleaseReservation(ctx, id); err != nil {
			t.Fatal(err)
		}
		mustReserve(t, db, newReq(ws, prov, "m", 1000, 2000), d)
		wantPeriod(t, db, conn, ws, "0.007", "0", 3000, 0)
	})

	t.Run("an unpriced reservation gives back its tokens", func(t *testing.T) {
		ws := newWorkspace()
		id := mustReserve(t, db, newReq(ws, uniq("noprice"), "m", 10, 20), store.Limits{Tokens: int64p(1000)})
		wantPeriod(t, db, conn, ws, "0", "0", 30, 0)
		if err := db.ReleaseReservation(ctx, id); err != nil {
			t.Fatal(err)
		}
		wantPeriod(t, db, conn, ws, "0", "0", 0, 0)
	})

	t.Run("the other reservations of the period stay", func(t *testing.T) {
		ws := newWorkspace()
		d := store.Limits{USD: "100"}
		_, first := reserve(t, ws, d)
		_, second := reserve(t, ws, d)
		if err := db.ReleaseReservation(ctx, first); err != nil {
			t.Fatal(err)
		}
		if _, found := readReservation(t, conn, second); !found {
			t.Error("the other reservation was released too")
		}
		wantPeriod(t, db, conn, ws, "0.007", "0", 3000, 0)
	})

	t.Run("an unknown ID changes nothing", func(t *testing.T) {
		ws := newWorkspace()
		reserve(t, ws, store.Limits{USD: "100"})
		if err := db.ReleaseReservation(ctx, uuid.New()); err != nil {
			t.Errorf("ReleaseReservation(unknown) = %v, want nil", err)
		}
		wantPeriod(t, db, conn, ws, "0.007", "0", 3000, 0)
	})

	t.Run("a second release changes nothing", func(t *testing.T) {
		ws := newWorkspace()
		_, id := reserve(t, ws, store.Limits{USD: "100"})
		for range 2 {
			if err := db.ReleaseReservation(ctx, id); err != nil {
				t.Fatalf("ReleaseReservation = %v", err)
			}
		}
		wantPeriod(t, db, conn, ws, "0", "0", 0, 0)
	})

	t.Run("after the reaper took it nothing changes", func(t *testing.T) {
		ws := newWorkspace()
		_, id := reserve(t, ws, store.Limits{USD: "100"})
		expire(t, conn, id)
		if n, err := db.ReapExpiredReservations(ctx, 1000); err != nil || n < 1 {
			t.Fatalf("reaped %d, error %v; want at least 1", n, err)
		}
		wantPeriod(t, db, conn, ws, "0", "0.007", 0, 3000)
		if err := db.ReleaseReservation(ctx, id); err != nil {
			t.Fatalf("ReleaseReservation = %v", err)
		}
		wantPeriod(t, db, conn, ws, "0", "0.007", 0, 3000)
	})
}
