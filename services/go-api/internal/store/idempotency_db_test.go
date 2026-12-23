package store_test

import (
	"encoding/json"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/dmitrycham/llm-gateway/services/go-api/internal/store"
)

func newClaim(workspace uuid.UUID) store.NewClaim {
	return store.NewClaim{
		WorkspaceID: workspace, KeyHash: random32(), RequestHash: random32(),
		LockFor: time.Minute, Lifetime: time.Hour,
	}
}

func (f *fixture) claim(t *testing.T, c store.NewClaim) store.Claim {
	t.Helper()
	got, err := f.db.ClaimKey(t.Context(), c)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// run claims the key and fails the test unless the caller got it.
func (f *fixture) run(t *testing.T, c store.NewClaim) store.KeyRun {
	t.Helper()
	got := f.claim(t, c)
	if got.State != store.ClaimRun || got.Run.LeaseToken == uuid.Nil || got.Run.WorkspaceID != c.WorkspaceID ||
		!reflect.DeepEqual(got.Run.KeyHash, c.KeyHash) {
		t.Fatalf("claim = %+v, want a run", got)
	}
	return got.Run
}

func (f *fixture) failKey(t *testing.T, run store.KeyRun, final *store.StoredResponse) {
	t.Helper()
	if err := f.db.FailKey(t.Context(), run, final); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) completeKey(t *testing.T, run store.KeyRun) {
	t.Helper()
	if err := f.db.CompleteKey(t.Context(), run, acceptedResponse(), uploadedEvent(run.WorkspaceID)); err != nil {
		t.Fatal(err)
	}
}

func acceptedResponse() store.StoredResponse {
	return store.StoredResponse{Status: 202, Body: []byte(`{"job_id": "j", "deduplicated": false}`)}
}

func uploadedEvent(workspace uuid.UUID) store.AuditEvent {
	return store.AuditEvent{
		WorkspaceID: workspace, Action: store.ActionDocumentUploaded, TargetType: store.TargetDocument,
		TargetID: uuid.New(),
	}
}

// sameResponse compares the bodies as JSON: jsonb does not keep their text.
func sameResponse(t *testing.T, got, want store.StoredResponse) {
	t.Helper()
	var a, b any
	if err := json.Unmarshal(got.Body, &a); err != nil {
		t.Fatalf("body %q: %v", got.Body, err)
	}
	if err := json.Unmarshal(want.Body, &b); err != nil {
		t.Fatal(err)
	}
	if got.Status != want.Status || !reflect.DeepEqual(a, b) {
		t.Errorf("response = %d %s, want %d %s", got.Status, got.Body, want.Status, want.Body)
	}
}

const (
	expireKey = `UPDATE app.idempotency_keys SET expires_at = now() - interval '1 second'
		WHERE workspace_id = $1 AND key_hash = $2`
	endLease = `UPDATE app.idempotency_keys SET locked_until = now() - interval '1 second'
		WHERE workspace_id = $1 AND key_hash = $2`
	keyRows    = `SELECT count(*) FROM app.idempotency_keys WHERE workspace_id = $1`
	auditCount = `SELECT count(*) FROM app.audit_log WHERE workspace_id = $1`
)

func TestClaimKeyStates(t *testing.T) {
	f := newFixture(t, `{}`)
	final := store.StoredResponse{Status: 404, Body: []byte(`{"code": "not_found"}`)}
	// Each case ends the first run in its way; same is the state of a retry after it.
	cases := map[string]struct {
		end      func(t *testing.T, run store.KeyRun)
		same     store.ClaimState
		response *store.StoredResponse
	}{
		"in progress": {end: func(*testing.T, store.KeyRun) {}, same: store.ClaimInProgress},
		"completed": {
			end:  func(t *testing.T, run store.KeyRun) { f.completeKey(t, run) },
			same: store.ClaimStored, response: new(acceptedResponse()),
		},
		"failed retryable": {
			end:  func(t *testing.T, run store.KeyRun) { f.failKey(t, run, nil) },
			same: store.ClaimRun,
		},
		"failed final": {
			end:  func(t *testing.T, run store.KeyRun) { f.failKey(t, run, &final) },
			same: store.ClaimStored, response: &final,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			c := newClaim(f.workspace)
			run := f.run(t, c)
			tc.end(t, run)

			other := c
			other.RequestHash = random32()
			if got := f.claim(t, other); got.State != store.ClaimReused {
				t.Errorf("another request = %+v, want reused", got)
			}
			got := f.claim(t, c)
			if got.State != tc.same {
				t.Fatalf("retry = %+v, want state %d", got, tc.same)
			}
			switch got.State {
			case store.ClaimInProgress:
				if got.LockLeft <= 0 || got.LockLeft > time.Minute {
					t.Errorf("time left = %s", got.LockLeft)
				}
			case store.ClaimStored:
				sameResponse(t, got.Response, *tc.response)
			case store.ClaimRun:
				if got.Run.LeaseToken == run.LeaseToken {
					t.Error("the new run has the old token")
				}
			}
		})
	}
}

// A key lives from the start of its last run.
func TestClaimKeyLifetime(t *testing.T) {
	f := newFixture(t, `{}`)
	c := newClaim(f.workspace)
	c.Lifetime = 24 * time.Hour
	const fresh = `SELECT count(*) FROM app.idempotency_keys WHERE workspace_id = $1 AND key_hash = $2
		AND expires_at BETWEEN now() + interval '23 hours 59 minutes' AND now() + interval '24 hours 1 minute'`
	run := f.run(t, c)
	if n := f.rows(t, fresh, c.WorkspaceID, c.KeyHash); n != 1 {
		t.Error("the first run does not set the lifetime")
	}
	f.failKey(t, run, nil)
	execSQL(t, f.conn, `UPDATE app.idempotency_keys SET expires_at = now() + interval '1 hour'
		WHERE workspace_id = $1 AND key_hash = $2`, c.WorkspaceID, c.KeyHash)
	f.run(t, c)
	if n := f.rows(t, fresh, c.WorkspaceID, c.KeyHash); n != 1 {
		t.Error("the second run does not set the lifetime again")
	}
}

func TestClaimKeyParallel(t *testing.T) {
	f := newFixture(t, `{}`)
	second, err := store.Open(t.Context(), testDSN(t), 10)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(second.Close)

	c := newClaim(f.workspace)
	var (
		wg     sync.WaitGroup
		mu     sync.Mutex
		states = map[store.ClaimState]int{}
		begin  = make(chan struct{})
	)
	for i := range 20 {
		db := f.db
		if i%2 == 1 {
			db = second
		}
		wg.Go(func() {
			<-begin
			got, err := db.ClaimKey(t.Context(), c)
			if err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			states[got.State]++
		})
	}
	close(begin)
	wg.Wait()
	if states[store.ClaimRun] != 1 || states[store.ClaimInProgress] != 19 {
		t.Errorf("states = %v, want 1 run and 19 in progress", states)
	}
}

func TestCompleteKey(t *testing.T) {
	f := newFixture(t, `{}`)
	c := newClaim(f.workspace)
	run := f.run(t, c)
	f.completeKey(t, run)

	got := f.claim(t, c)
	if got.State != store.ClaimStored {
		t.Fatalf("claim = %+v", got)
	}
	sameResponse(t, got.Response, acceptedResponse())
	// A run that has finished holds the key no longer.
	err := f.db.CompleteKey(t.Context(), run, acceptedResponse(), uploadedEvent(f.workspace))
	if !errors.Is(err, store.ErrLeaseLost) {
		t.Errorf("second CompleteKey() = %v", err)
	}
	f.failKey(t, run, nil)
	if got := f.claim(t, c); got.State != store.ClaimStored {
		t.Errorf("after a late failure = %+v", got)
	}
	if n := f.rows(t, auditCount, f.workspace); n != 1 {
		t.Errorf("%d audit rows, want 1", n)
	}
}

// The lease fences the runs: one that lost it writes no outcome.
func TestLostLease(t *testing.T) {
	f := newFixture(t, `{}`)
	c := newClaim(f.workspace)
	old := f.run(t, c)
	execSQL(t, f.conn, endLease, c.WorkspaceID, c.KeyHash)
	current := f.run(t, c)
	if current.LeaseToken == old.LeaseToken {
		t.Fatal("the takeover has the old token")
	}

	err := f.db.CompleteKey(t.Context(), old, acceptedResponse(), uploadedEvent(f.workspace))
	if !errors.Is(err, store.ErrLeaseLost) {
		t.Errorf("CompleteKey() of the old run = %v, want ErrLeaseLost", err)
	}
	if n := f.rows(t, auditCount, f.workspace); n != 0 {
		t.Errorf("%d audit rows, want none", n)
	}
	f.failKey(t, old, nil)
	f.failKey(t, old, &store.StoredResponse{Status: 500, Body: []byte(`{"code": "internal_error"}`)})
	if got := f.claim(t, c); got.State != store.ClaimInProgress {
		t.Errorf("after the old run = %+v, want in progress", got)
	}
	f.completeKey(t, current)
	if n := f.rows(t, auditCount, f.workspace); n != 1 {
		t.Errorf("%d audit rows, want 1", n)
	}
}

func TestExpiredKey(t *testing.T) {
	f := newFixture(t, `{}`)
	untouched := func(*testing.T, store.NewClaim, store.KeyRun) {}
	completed := func(t *testing.T, _ store.NewClaim, run store.KeyRun) { f.completeKey(t, run) }
	cases := map[string]struct {
		end       func(t *testing.T, c store.NewClaim, run store.KeyRun)
		otherHash bool
		want      store.ClaimState
	}{
		"completed":                  {end: completed, want: store.ClaimRun},
		"completed, another request": {end: completed, otherHash: true, want: store.ClaimRun},
		"failed final, another request": {
			end: func(t *testing.T, _ store.NewClaim, run store.KeyRun) {
				f.failKey(t, run, &store.StoredResponse{Status: 404, Body: []byte(`{"code": "not_found"}`)})
			},
			otherHash: true, want: store.ClaimRun,
		},
		"ended lease, another request": {
			end: func(t *testing.T, c store.NewClaim, _ store.KeyRun) {
				execSQL(t, f.conn, endLease, c.WorkspaceID, c.KeyHash)
			},
			otherHash: true, want: store.ClaimRun,
		},
		"live lease":                  {end: untouched, want: store.ClaimInProgress},
		"live lease, another request": {end: untouched, otherHash: true, want: store.ClaimReused},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			c := newClaim(f.workspace)
			tc.end(t, c, f.run(t, c))
			execSQL(t, f.conn, expireKey, c.WorkspaceID, c.KeyHash)
			if tc.otherHash {
				c.RequestHash = random32()
			}
			if got := f.claim(t, c); got.State != tc.want {
				t.Errorf("claim = %+v, want state %d", got, tc.want)
			}
		})
	}
}

// The outcome and the audit row are one transaction.
func TestCompleteKeyWithoutAuditRow(t *testing.T) {
	f := newFixture(t, `{}`)
	c := newClaim(f.workspace)
	run := f.run(t, c)
	event := uploadedEvent(f.workspace)
	event.Action = "uploaded" // breaks the CHECK of app.audit_log

	err := f.db.CompleteKey(t.Context(), run, acceptedResponse(), event)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23514" || errors.Is(err, store.ErrLeaseLost) {
		t.Fatalf("CompleteKey() = %v, want a check violation", err)
	}
	if got := f.claim(t, c); got.State != store.ClaimInProgress {
		t.Errorf("claim = %+v, want in progress", got)
	}
	f.completeKey(t, run)
}

func TestDeleteExpiredKeys(t *testing.T) {
	f := newFixture(t, `{}`)
	// Long expired, so these are the first that a removal takes.
	const longExpired = `UPDATE app.idempotency_keys SET expires_at = now() - interval '10 years'
		WHERE workspace_id = $1 AND key_hash = $2`
	exists := func(c store.NewClaim) bool {
		return f.rows(t, `SELECT count(*) FROM app.idempotency_keys WHERE workspace_id = $1 AND key_hash = $2`,
			c.WorkspaceID, c.KeyHash) == 1
	}
	done, abandoned := newClaim(f.workspace), newClaim(f.workspace)
	live, running := newClaim(f.workspace), newClaim(f.workspace)
	f.completeKey(t, f.run(t, done))
	f.run(t, abandoned)
	f.completeKey(t, f.run(t, live))
	f.run(t, running)
	execSQL(t, f.conn, endLease, abandoned.WorkspaceID, abandoned.KeyHash)
	for _, c := range []store.NewClaim{done, abandoned, running} {
		execSQL(t, f.conn, longExpired, c.WorkspaceID, c.KeyHash)
	}

	if err := f.db.DeleteExpiredKeys(t.Context()); err != nil {
		t.Fatal(err)
	}
	if exists(done) || exists(abandoned) {
		t.Error("an expired key is still there")
	}
	if !exists(live) || !exists(running) {
		t.Error("a key that is live, or has a live lease, was removed")
	}
}

// One call removes at most 100 keys. The tests of another package may remove expired keys at the
// same time, so a round in which more than that went is tried again.
func TestDeleteExpiredKeysLimit(t *testing.T) {
	f := newFixture(t, `{}`)
	left := 0
	for range 3 {
		execSQL(t, f.conn, `INSERT INTO app.idempotency_keys
			(workspace_id, key_hash, request_hash, state, expires_at)
			SELECT $1, sha256(gen_random_uuid()::text::bytea), sha256('r'), 'failed_retryable',
				now() - interval '10 years'
			FROM generate_series(1, 105 - $2::int)`, f.workspace, left)
		if err := f.db.DeleteExpiredKeys(t.Context()); err != nil {
			t.Fatal(err)
		}
		if left = f.rows(t, keyRows, f.workspace); left >= 5 {
			break
		}
	}
	if left != 5 {
		t.Errorf("%d of 105 keys left, want 5", left)
	}
}

func TestKeysBelongToTheirWorkspace(t *testing.T) {
	f := newFixture(t, `{}`)
	second := uuid.New()
	execSQL(t, f.conn, `INSERT INTO app.workspaces (id, name) VALUES ($1, 'store-test')`, second)
	t.Cleanup(func() { execSQL(t, f.conn, `DELETE FROM app.workspaces WHERE id = $1`, second) })

	c := newClaim(f.workspace)
	other := c
	other.WorkspaceID = second
	f.run(t, c)
	f.run(t, other)
	if a, b := f.rows(t, keyRows, f.workspace), f.rows(t, keyRows, second); a != 1 || b != 1 {
		t.Errorf("rows = %d and %d, want 1 each", a, b)
	}
	execSQL(t, f.conn, `DELETE FROM app.workspaces WHERE id = $1`, second)
	if a, b := f.rows(t, keyRows, f.workspace), f.rows(t, keyRows, second); a != 1 || b != 0 {
		t.Errorf("rows after the delete = %d and %d, want 1 and 0", a, b)
	}
}

func TestIdempotencyKeyChecks(t *testing.T) {
	f := newFixture(t, `{}`)
	const insert = `INSERT INTO app.idempotency_keys
		(workspace_id, key_hash, request_hash, state, lease_token, locked_until, response_status, response, expires_at)
		VALUES ($1, $2, sha256('r'), $3, $4, $5, $6, $7::text::jsonb, now())`
	token, now, status, object, list := uuid.New(), time.Now(), 202, `{}`, `[]`
	cases := map[string][]any{
		"short key hash":               {[]byte("x"), "failed_retryable", nil, nil, nil, nil},
		"unknown state":                {random32(), "done", nil, nil, nil, nil},
		"in progress without a lease":  {random32(), "in_progress", nil, nil, nil, nil},
		"a token without a time":       {random32(), "in_progress", token, nil, nil, nil},
		"completed with a lease":       {random32(), "completed", token, now, status, object},
		"completed without a response": {random32(), "completed", nil, nil, nil, nil},
		"retryable with a response":    {random32(), "failed_retryable", nil, nil, status, object},
		"response that is no object":   {random32(), "failed_final", nil, nil, status, list},
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := f.conn.Exec(t.Context(), insert, append([]any{f.workspace}, args...)...)
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != "23514" {
				t.Errorf("error = %v, want a check violation", err)
			}
		})
	}
}
