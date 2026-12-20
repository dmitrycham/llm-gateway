package store_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/budget"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/catalog"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/store"
)

// LGW-68: Reserve returns the reservation ID together with the error when the COMMIT failed,
// because the reservation may exist. These tests lose the reply of a real COMMIT with a small
// TCP proxy between the store and PostgreSQL. They skip without GATEWAY_TEST_DATABASE_URL, or
// when its DSN is not a postgres:// URL with sslmode=disable (the proxy must read the COMMIT).
// The DSN holds a password: no message here prints it.

// commitQuery is the simple query message pgx sends for COMMIT.
var commitQuery = []byte("Q\x00\x00\x00\x0bcommit\x00")

type commitMode int

const (
	// dropReply forwards the first COMMIT, waits for the server's reply, drops it and closes
	// the client's connection.
	dropReply commitMode = iota
	// silentReply forwards the first COMMIT and drops the server's reply, but keeps the
	// client's connection open: the client waits for a reply that never comes.
	silentReply
	// holdCommit keeps the first COMMIT back until releaseOnce is called, then forwards it.
	holdCommit
)

// commitProxy forwards bytes between the store and PostgreSQL and acts on the first COMMIT
// only: a release through the same store commits too, and must go through.
type commitProxy struct {
	target string
	mode   commitMode
	ln     net.Listener

	acted atomic.Bool
	// replied is closed when the server answered the first COMMIT; held when holdCommit
	// kept it back.
	replied, held         chan struct{}
	markReplied, markHeld func()
	release               chan struct{}
	releaseOnce           func()
	done                  chan struct{}

	mu    sync.Mutex
	conns []net.Conn
}

// newCommitProxy starts a proxy to the database of the test DSN, and returns it with a DSN
// that points at the proxy.
func newCommitProxy(t *testing.T, mode commitMode) (*commitProxy, string) {
	t.Helper()
	u, err := url.Parse(testDSN(t))
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") || u.Hostname() == "" {
		t.Skip("the test DSN is not a postgres:// URL")
	}
	if u.Query().Get("sslmode") != "disable" {
		t.Skip("the test DSN needs sslmode=disable: the proxy must read the COMMIT")
	}
	port := u.Port()
	if port == "" {
		port = "5432"
	}
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	p := &commitProxy{
		target: net.JoinHostPort(u.Hostname(), port), mode: mode, ln: ln,
		replied: make(chan struct{}), held: make(chan struct{}), release: make(chan struct{}), done: make(chan struct{}),
	}
	p.markReplied = sync.OnceFunc(func() { close(p.replied) })
	p.markHeld = sync.OnceFunc(func() { close(p.held) })
	p.releaseOnce = sync.OnceFunc(func() { close(p.release) })
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				p.serve(c)
			}()
		}
	}()
	t.Cleanup(func() {
		close(p.done)
		_ = ln.Close()
		p.mu.Lock()
		for _, c := range p.conns {
			_ = c.Close()
		}
		p.mu.Unlock()
		wg.Wait()
	})
	u.Host = ln.Addr().String()
	return p, u.String()
}

// openProxied is a store that reaches the database through the proxy. The proxy is cleaned up
// after the store (cleanups run last in, first out), so closing the pool never waits on it.
func openProxied(t *testing.T, mode commitMode) (*commitProxy, *store.Store) {
	t.Helper()
	p, dsn := newCommitProxy(t, mode)
	db, err := store.Open(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	return p, db
}

func (p *commitProxy) track(cs ...net.Conn) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.conns = append(p.conns, cs...)
}

func (p *commitProxy) serve(client net.Conn) {
	server, err := (&net.Dialer{}).DialContext(context.Background(), "tcp", p.target)
	if err != nil {
		_ = client.Close()
		return
	}
	p.track(client, server)
	closeBoth := sync.OnceFunc(func() {
		_ = client.Close()
		_ = server.Close()
	})
	defer closeBoth()
	// awaiting is set before the first COMMIT goes to the server, so its reply is never
	// forwarded.
	var awaiting atomic.Bool

	go func() { // server -> client
		defer closeBoth()
		buf := make([]byte, 32<<10)
		for {
			n, err := server.Read(buf)
			if n > 0 {
				if awaiting.Load() {
					p.markReplied()
					if p.mode != silentReply {
						return
					}
				} else if _, werr := client.Write(buf[:n]); werr != nil {
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()

	buf := make([]byte, 32<<10) // client -> server
	for {
		n, err := client.Read(buf)
		if n > 0 {
			chunk := buf[:n]
			forwardedHeld := false
			if bytes.Contains(chunk, commitQuery) && p.acted.CompareAndSwap(false, true) {
				if p.mode == holdCommit {
					p.markHeld()
					select {
					case <-p.release:
					case <-p.done:
						return
					}
					forwardedHeld = true
				}
				awaiting.Store(true)
			}
			if _, werr := server.Write(chunk); werr != nil {
				return
			}
			if forwardedHeld {
				// The client is gone by now. Keep the server side open until PostgreSQL
				// answered: it has committed by then.
				select {
				case <-p.replied:
				case <-p.done:
				}
				return
			}
		}
		if err != nil {
			return
		}
	}
}

// waitClosed waits for a proxy signal.
func waitClosed(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(20 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

type reserveResult struct {
	id  uuid.UUID
	err error
}

// reserveAsync runs Reserve in a goroutine.
func reserveAsync(ctx context.Context, db *store.Store, r store.ReserveRequest, d store.Limits) <-chan reserveResult {
	ch := make(chan reserveResult, 1)
	go func() {
		id, err := db.Reserve(ctx, r, d)
		ch <- reserveResult{id, err}
	}()
	return ch
}

func waitResult(t *testing.T, ch <-chan reserveResult) reserveResult {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(20 * time.Second):
		t.Fatal("timed out waiting for Reserve")
		return reserveResult{}
	}
}

// lostFixture is a workspace and a site that already hold one reservation of 0.03 USD and
// 1000 tokens, made without the proxy; the reservation under test adds 0.06 USD and 2000.
type lostFixture struct {
	direct   *store.Store
	conn     *pgx.Conn
	prov     string
	ws, site uuid.UUID
	limits   store.Limits
}

func newLostFixture(t *testing.T) lostFixture {
	t.Helper()
	f := lostFixture{
		direct: openStore(t), conn: rawConn(t), ws: newWorkspace(), site: newSite(), limits: store.Limits{USD: "10"},
	}
	f.prov = exactProvider(t, f.conn)
	mustReserve(t, f.direct, siteReq(f.ws, f.site, f.prov, 0, 1000, f.limits), f.limits)
	f.wantAmounts(t, "0.03", 1000)
	return f
}

// request is the reservation under test.
func (f lostFixture) request() store.ReserveRequest {
	return siteReq(f.ws, f.site, f.prov, 0, 2000, f.limits)
}

// wantAmounts checks that the workspace's period and the site's hold the same reserved
// amounts and nothing spent.
func (f lostFixture) wantAmounts(t *testing.T, reservedUSD string, reservedTokens int64) {
	t.Helper()
	wantScopePeriod(t, f.direct, f.conn, store.ScopeWorkspace, f.ws, reservedUSD, "0", reservedTokens, 0)
	wantScopePeriod(t, f.direct, f.conn, store.ScopeSite, f.site, reservedUSD, "0", reservedTokens, 0)
}

// wantReleased checks the state after a successful release of the reservation under test:
// the amounts are back, the row is gone and no usage row was written.
func (f lostFixture) wantReleased(t *testing.T, id uuid.UUID, requestID string) {
	t.Helper()
	if _, found := readReservation(t, f.conn, id); found {
		t.Error("the reservation is still there after the release")
	}
	f.wantAmounts(t, "0.03", 1000)
	if rows := usageCostRows(t, f.conn, requestID); len(rows) != 0 {
		t.Errorf("usage rows = %+v, want none", rows)
	}
}

// Cases 10 and 11 of the plan: the COMMIT took effect, but the client never saw the reply
// (the connection broke, or the context ended while it waited). Reserve returns the ID with
// the error, the reservation exists, and releasing it undoes everything without a charge.
func TestReserveLostCommitReturnsID(t *testing.T) {
	cases := map[string]struct {
		mode commitMode
		// cancelAfterReply ends the context once the server has answered the COMMIT.
		cancelAfterReply bool
	}{
		"connection lost":     {mode: dropReply},
		"context ended after": {mode: silentReply, cancelAfterReply: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newLostFixture(t)
			p, proxied := openProxied(t, tc.mode)
			req := f.request()

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			res := reserveAsync(ctx, proxied, req, f.limits)
			if tc.cancelAfterReply {
				waitClosed(t, p.replied, "the server's reply to COMMIT")
				cancel()
			}
			r := waitResult(t, res)
			if r.err == nil {
				t.Fatal("Reserve = nil error, want the lost COMMIT")
			}
			if _, refused := errors.AsType[*store.BudgetExceededError](r.err); refused {
				t.Fatalf("Reserve error = %v, want a failure that is not a refusal", r.err)
			}
			if r.id == uuid.Nil {
				t.Fatal("Reserve returned uuid.Nil with a lost COMMIT, want the reservation ID")
			}
			waitClosed(t, p.replied, "the server's reply to COMMIT")

			if _, found := readReservation(t, f.conn, r.id); !found {
				t.Fatal("the reservation does not exist, but its COMMIT took effect")
			}
			f.wantAmounts(t, "0.09", 3000)

			if err := f.direct.ReleaseReservation(t.Context(), r.id); err != nil {
				t.Fatalf("ReleaseReservation = %v", err)
			}
			f.wantReleased(t, r.id, req.RequestID)
		})
	}
}

// Acceptance 1 as a whole: the gate over a store that loses the COMMIT reply, on a cloud entry
// with a site, gives the budget back before Admit returns.
func TestGateReleasesLostCommit(t *testing.T) {
	f := newLostFixture(t)
	p, proxied := openProxied(t, dropReply)
	req := f.request()
	g := budget.NewGate(budget.Request{
		Reserver: proxied, Defaults: f.limits, TTL: time.Minute,
		Logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
		WorkspaceID: f.ws, SiteID: uuid.NullUUID{UUID: f.site, Valid: true}, SiteDefaults: f.limits,
		RequestID: req.RequestID, Operation: req.Operation,
	})
	entry := catalog.Entry{Alias: "c", Provider: f.prov, ProviderModel: "m", Locality: catalog.LocalityCloud}

	err := g.Admit(t.Context(), 1, entry, 2000)
	if _, ok := errors.AsType[*budget.UnavailableError](err); !ok {
		t.Fatalf("Admit = %v, want *budget.UnavailableError", err)
	}
	waitClosed(t, p.replied, "the server's reply to COMMIT")
	if g.Reservation().Valid {
		t.Errorf("Reservation = %+v, want none", g.Reservation())
	}
	if n := countReservations(t, f.conn, `request_id = $1`, req.RequestID); n != 0 {
		t.Errorf("reservations of the request = %d, want none", n)
	}
	f.wantAmounts(t, "0.03", 1000)
	if rows := usageCostRows(t, f.conn, req.RequestID); len(rows) != 0 {
		t.Errorf("usage rows = %+v, want none", rows)
	}
}

// Case 13, decision 3: a COMMIT that takes effect after the release is not seen by it. The
// release finds no row; the reservation then appears and the reaper settles it as before.
func TestReserveCommitAfterReleaseGoesToReaper(t *testing.T) {
	f := newLostFixture(t)
	p, proxied := openProxied(t, holdCommit)
	req := f.request()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	res := reserveAsync(ctx, proxied, req, f.limits)
	waitClosed(t, p.held, "the held COMMIT")
	cancel()
	r := waitResult(t, res)
	if r.err == nil || r.id == uuid.Nil {
		t.Fatalf("Reserve = (%s, %v), want the ID with an error", r.id, r.err)
	}

	// The release cannot see the uncommitted row: it succeeds and changes nothing.
	if err := f.direct.ReleaseReservation(t.Context(), r.id); err != nil {
		t.Fatalf("ReleaseReservation = %v", err)
	}
	if _, found := readReservation(t, f.conn, r.id); found {
		t.Fatal("the reservation is visible before its COMMIT")
	}
	f.wantAmounts(t, "0.03", 1000)

	p.releaseOnce()
	waitClosed(t, p.replied, "the server's reply to the held COMMIT")
	if _, found := readReservation(t, f.conn, r.id); !found {
		t.Fatal("the reservation does not exist after its COMMIT took effect")
	}
	f.wantAmounts(t, "0.09", 3000)

	expire(t, f.conn, r.id)
	if _, err := f.direct.ReapExpiredReservations(t.Context(), 1000); err != nil {
		t.Fatal(err)
	}
	if _, found := readReservation(t, f.conn, r.id); found {
		t.Error("the reaper left the expired reservation")
	}
	rows := usageCostRows(t, f.conn, req.RequestID)
	if len(rows) != 1 {
		t.Fatalf("usage rows = %+v, want exactly one", rows)
	}
	if u := rows[0]; u.outcome != store.OutcomeUnknown || u.errorCode == nil || *u.errorCode != store.ErrorReservationExpired {
		t.Errorf("usage row = %+v, want unknown / %s", u, store.ErrorReservationExpired)
	}
	wantScopePeriod(t, f.direct, f.conn, store.ScopeWorkspace, f.ws, "0.03", "0.06", 1000, 2000)
	wantScopePeriod(t, f.direct, f.conn, store.ScopeSite, f.site, "0.03", "0.06", 1000, 2000)
}

// Case 14: a failure before COMMIT, and a refusal, return uuid.Nil: nothing can exist.
func TestReserveFailureBeforeCommitReturnsNil(t *testing.T) {
	db, conn := openStore(t), rawConn(t)
	prov := exactProvider(t, conn)
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()

	cases := map[string]struct {
		ctx     context.Context
		mutate  func(r *store.ReserveRequest)
		refusal string // the scope of the expected refusal, if any
	}{
		"cancelled context": {ctx: cancelled},
		"negative input":    {mutate: func(r *store.ReserveRequest) { r.InputTokens = -1 }},
		"negative output":   {mutate: func(r *store.ReserveRequest) { r.OutputTokens = -1 }},
		"zero ttl":          {mutate: func(r *store.ReserveRequest) { r.TTL = 0 }},
		"site outside the workspace scope": {mutate: func(r *store.ReserveRequest) {
			r.Scope = store.ScopeIndexing
		}},
		// The workspace limit below is 0.1 USD: 1M output tokens cost 30.
		"workspace refusal": {
			mutate:  func(r *store.ReserveRequest) { r.OutputTokens = 1_000_000 },
			refusal: store.ScopeWorkspace,
		},
		"site refusal": {
			mutate: func(r *store.ReserveRequest) {
				r.Site = &store.SiteBudget{ID: r.Site.ID, Defaults: store.Limits{USD: "0.01"}}
			},
			refusal: store.ScopeSite,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			req := siteReq(newWorkspace(), newSite(), prov, 0, 1000, store.Limits{USD: "10"})
			if tc.mutate != nil {
				tc.mutate(&req)
			}
			ctx := tc.ctx
			if ctx == nil {
				ctx = t.Context()
			}
			id, err := db.Reserve(ctx, req, store.Limits{USD: "0.1"})
			if err == nil {
				t.Fatalf("Reserve = (%s, nil), want an error", id)
			}
			if id != uuid.Nil {
				t.Errorf("Reserve id = %s with error %v, want uuid.Nil", id, err)
			}
			if tc.refusal != "" {
				wantScopeExceeded(t, err, tc.refusal)
			}
			if n := countReservations(t, conn, `request_id = $1`, req.RequestID); n != 0 {
				t.Errorf("reservations = %d, want none", n)
			}
		})
	}
}
