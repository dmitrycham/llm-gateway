package store_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/apikey"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/catalog"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/pii"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/store"
)

// The request quotas and the revocation of API keys (LGW-80). No test sleeps: a bucket is
// refilled by moving quota_full_at back with SQL.

const keyQuotaCheck = "api_keys_requests_per_minute_check"

func intp(n int) *int { return &n }

func take(t *testing.T, db *store.Store, keyID uuid.UUID, defaultPerMinute int) time.Duration {
	t.Helper()
	wait, err := db.TakeKeyRequest(t.Context(), keyID, defaultPerMinute)
	if err != nil {
		t.Fatalf("TakeKeyRequest = %v", err)
	}
	return wait
}

// allowed takes requests until one is refused and returns how many ran and the wait of the
// refused one.
func allowed(t *testing.T, db *store.Store, keyID uuid.UUID, defaultPerMinute int) (int, time.Duration) {
	t.Helper()
	for n := range 200 {
		if wait := take(t, db, keyID, defaultPerMinute); wait != 0 {
			return n, wait
		}
	}
	t.Fatal("200 requests allowed, none refused")
	return 0, 0
}

func execSQL(t *testing.T, conn *pgx.Conn, sql string, args ...any) {
	t.Helper()
	if _, err := conn.Exec(t.Context(), sql, args...); err != nil {
		t.Fatal(err)
	}
}

type keyState struct {
	quotaFullAt, lastUsedAt, revokedAt *time.Time
	perMinute                          *int
}

func readKey(t *testing.T, conn *pgx.Conn, keyID uuid.UUID) keyState {
	t.Helper()
	var s keyState
	if err := conn.QueryRow(t.Context(), `
		SELECT quota_full_at, last_used_at, revoked_at, requests_per_minute
		FROM gateway.api_keys WHERE id = $1`, keyID,
	).Scan(&s.quotaFullAt, &s.lastUsedAt, &s.revokedAt, &s.perMinute); err != nil {
		t.Fatal(err)
	}
	return s
}

type keyEvent struct {
	WorkspaceID, ApplicationID, KeyID uuid.UUID
	Action                            string
	PerMinute                         *int
}

// keyEvents are the events of a key, oldest first. Each must have a UUIDv7 id.
func keyEvents(t *testing.T, conn *pgx.Conn, keyID uuid.UUID) []keyEvent {
	t.Helper()
	rows, err := conn.Query(t.Context(), `
		SELECT id, workspace_id, application_id, key_id, action, requests_per_minute
		FROM gateway.key_events WHERE key_id = $1 ORDER BY created_at, id`, keyID)
	if err != nil {
		t.Fatal(err)
	}
	var (
		out []keyEvent
		e   keyEvent
		id  uuid.UUID
	)
	_, err = pgx.ForEachRow(rows,
		[]any{&id, &e.WorkspaceID, &e.ApplicationID, &e.KeyID, &e.Action, &e.PerMinute},
		func() error {
			if id.Version() != 7 {
				t.Errorf("event id = %v, want a UUIDv7", id)
			}
			row := e
			if e.PerMinute != nil {
				row.PerMinute = intp(*e.PerMinute)
			}
			out = append(out, row)
			return nil
		})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func eventOf(k issued, action string, perMinute *int) keyEvent {
	return keyEvent{
		WorkspaceID: k.workspaceID, ApplicationID: k.appID, KeyID: k.keyID, Action: action, PerMinute: perMinute,
	}
}

// secondKey issues one more key for the application of k.
func secondKey(t *testing.T, db *store.Store, k issued) issued {
	t.Helper()
	out := k
	out.key, out.prefix, out.hash = apikey.Generate()
	var err error
	if out.keyID, err = db.CreateKey(t.Context(), k.appID, out.prefix, out.hash); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestTakeKeyRequestLimit(t *testing.T) {
	db := openStore(t)
	conn := rawConn(t)
	// 7 does not divide a minute: the integer division must still allow the seventh.
	for _, limit := range []int{1, 3, 7} {
		t.Run(fmt.Sprint(limit), func(t *testing.T) {
			k := issueKey(t, db)
			n, wait := allowed(t, db, k.keyID, limit)
			if n != limit {
				t.Errorf("allowed %d requests, want %d", n, limit)
			}
			if step := time.Minute / time.Duration(limit); wait < time.Second || wait > step {
				t.Errorf("wait = %v, want 1s to %v", wait, step)
			}
			// A refused request takes nothing.
			before := readKey(t, conn, k.keyID)
			take(t, db, k.keyID, limit)
			if after := readKey(t, conn, k.keyID); !reflect.DeepEqual(after, before) {
				t.Errorf("a refused request changed the key: %+v, was %+v", after, before)
			}
		})
	}
}

func TestTakeKeyRequestOwnQuota(t *testing.T) {
	db := openStore(t)
	conn := rawConn(t)
	ctx := t.Context()
	for name, own := range map[string]int{"below the default": 2, "above the default": 8} {
		t.Run(name, func(t *testing.T) {
			k := issueKey(t, db)
			if err := db.SetKeyQuota(ctx, k.keyID, &own); err != nil {
				t.Fatal(err)
			}
			if n, _ := allowed(t, db, k.keyID, 4); n != own {
				t.Errorf("allowed %d with an own quota of %d", n, own)
			}
			if err := db.SetKeyQuota(ctx, k.keyID, nil); err != nil {
				t.Fatal(err)
			}
			execSQL(t, conn, `UPDATE gateway.api_keys SET quota_full_at = NULL WHERE id = $1`, k.keyID)
			if n, _ := allowed(t, db, k.keyID, 4); n != 4 {
				t.Errorf("allowed %d after the reset, want the default 4", n)
			}
		})
	}
	// Criterion 4: a used-up key runs again once the higher quota refills it, without a new key.
	t.Run("a change applies to the next request", func(t *testing.T) {
		k := issueKey(t, db)
		if n, _ := allowed(t, db, k.keyID, 2); n != 2 {
			t.Fatalf("allowed %d, want 2", n)
		}
		if err := db.SetKeyQuota(ctx, k.keyID, intp(100_000)); err != nil {
			t.Fatal(err)
		}
		// The used-up bucket refills at the new speed: the wait is now under a second, not the 30 s
		// of the old quota.
		if wait := take(t, db, k.keyID, 2); wait > time.Second {
			t.Errorf("wait with the new quota = %v, want at most 1s", wait)
		}
	})
}

func TestTakeKeyRequestRefill(t *testing.T) {
	db := openStore(t)
	conn := rawConn(t)

	for name, set := range map[string]string{
		"NULL":              `NULL`,
		"an hour ago":       `now() - interval '1 hour'`,
		"a little time ago": `now() - interval '1 second'`,
	} {
		t.Run("full bucket, quota_full_at "+name, func(t *testing.T) {
			k := issueKey(t, db)
			execSQL(t, conn, `UPDATE gateway.api_keys SET quota_full_at = `+set+` WHERE id = $1`, k.keyID)
			if n, _ := allowed(t, db, k.keyID, 6); n != 6 {
				t.Errorf("allowed %d, want the whole bucket of 6 and no more", n)
			}
		})
	}
	t.Run("one step back gives one request", func(t *testing.T) {
		k := issueKey(t, db)
		if n, _ := allowed(t, db, k.keyID, 6); n != 6 {
			t.Fatalf("allowed %d, want 6", n)
		}
		execSQL(t, conn, `UPDATE gateway.api_keys SET quota_full_at = quota_full_at - interval '10 seconds'
			WHERE id = $1`, k.keyID)
		if n, _ := allowed(t, db, k.keyID, 6); n != 1 {
			t.Errorf("allowed %d after one step, want 1", n)
		}
	})
}

// Criterion 5: parallel requests on two replicas never get more than the quota.
func TestTakeKeyRequestParallel(t *testing.T) {
	stores := []*store.Store{openStore(t), openStore(t)}
	k := issueKey(t, stores[0])
	const calls, limit = 50, 10

	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		granted int
	)
	start := time.Now()
	for i := range calls {
		wg.Go(func() {
			wait, err := stores[i%len(stores)].TakeKeyRequest(t.Context(), k.keyID, limit)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err != nil:
				t.Errorf("TakeKeyRequest = %v", err)
			case wait == 0:
				granted++
			}
		})
	}
	wg.Wait()
	if d := time.Since(start); d >= time.Minute/limit {
		t.Fatalf("the calls took %v, so the bucket refilled and the count says nothing", d)
	}
	if granted != limit {
		t.Errorf("allowed %d of %d parallel calls, want %d", granted, calls, limit)
	}
}

func TestTakeKeyRequestKeysAreSeparate(t *testing.T) {
	db := openStore(t)
	first := issueKey(t, db)
	second := secondKey(t, db, first)
	if n, _ := allowed(t, db, first.keyID, 2); n != 2 {
		t.Fatalf("allowed %d, want 2", n)
	}
	if n, _ := allowed(t, db, second.keyID, 2); n != 2 {
		t.Errorf("the other key of the application allowed %d, want 2", n)
	}
}

func TestTakeKeyRequestLastUsed(t *testing.T) {
	db := openStore(t)
	conn := rawConn(t)
	k := issueKey(t, db)
	if got := readKey(t, conn, k.keyID).lastUsedAt; got != nil {
		t.Fatalf("last_used_at of a new key = %v, want NULL", got)
	}
	take(t, db, k.keyID, 1)
	used := readKey(t, conn, k.keyID).lastUsedAt
	if used == nil || time.Since(*used).Abs() > time.Minute {
		t.Fatalf("last_used_at = %v, want about now", used)
	}
	execSQL(t, conn, `UPDATE gateway.api_keys SET last_used_at = now() - interval '1 day' WHERE id = $1`, k.keyID)
	old := readKey(t, conn, k.keyID).lastUsedAt
	if wait := take(t, db, k.keyID, 1); wait == 0 {
		t.Fatal("second request allowed, want refused")
	}
	if got := readKey(t, conn, k.keyID).lastUsedAt; got == nil || !got.Equal(*old) {
		t.Errorf("a refused request set last_used_at to %v, was %v", got, old)
	}
}

func TestTakeKeyRequestInactiveKey(t *testing.T) {
	db := openStore(t)
	revoked := issueKey(t, db)
	if _, _, err := db.RevokeKey(t.Context(), revoked.keyID); err != nil {
		t.Fatal(err)
	}
	for name, id := range map[string]uuid.UUID{"revoked": revoked.keyID, "unknown": uuid.Must(uuid.NewV7())} {
		t.Run(name, func(t *testing.T) {
			if _, err := db.TakeKeyRequest(t.Context(), id, 60); !errors.Is(err, store.ErrKeyNotFound) {
				t.Errorf("TakeKeyRequest = %v, want ErrKeyNotFound", err)
			}
		})
	}
}

func TestRevokeKey(t *testing.T) {
	db := openStore(t)
	conn := rawConn(t)
	ctx := t.Context()
	k := issueKey(t, db)
	other := secondKey(t, db, k)

	at, changed, err := db.RevokeKey(ctx, k.keyID)
	if err != nil || !changed || time.Since(at).Abs() > time.Minute {
		t.Fatalf("RevokeKey = %v, %v, %v; want about now, true, nil", at, changed, err)
	}
	if _, err := db.LookupKey(ctx, k.hash); !errors.Is(err, store.ErrKeyNotFound) {
		t.Errorf("LookupKey of the revoked key = %v, want ErrKeyNotFound", err)
	}
	if _, err := db.LookupKey(ctx, other.hash); err != nil {
		t.Errorf("LookupKey of the other key = %v, want it to work", err)
	}
	want := []keyEvent{eventOf(k, store.KeyActionRevoked, nil)}
	if got := keyEvents(t, conn, k.keyID); !reflect.DeepEqual(got, want) {
		t.Errorf("events = %+v, want %+v", got, want)
	}

	again, changed, err := db.RevokeKey(ctx, k.keyID)
	if err != nil || changed || !again.Equal(at) {
		t.Errorf("second RevokeKey = %v, %v, %v; want %v, false, nil", again, changed, err, at)
	}
	if got := keyEvents(t, conn, k.keyID); len(got) != 1 {
		t.Errorf("events after the repeat = %+v, want one", got)
	}
	if got := keyEvents(t, conn, other.keyID); len(got) != 0 {
		t.Errorf("events of the other key = %+v, want none", got)
	}
}

func TestRevokeKeyParallel(t *testing.T) {
	db := openStore(t)
	conn := rawConn(t)
	k := issueKey(t, db)

	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		changes int
		times   []time.Time
	)
	for range 10 {
		wg.Go(func() {
			at, changed, err := db.RevokeKey(t.Context(), k.keyID)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				t.Errorf("RevokeKey = %v", err)
				return
			}
			if changed {
				changes++
			}
			times = append(times, at)
		})
	}
	wg.Wait()
	if changes != 1 {
		t.Errorf("%d calls changed the key, want 1", changes)
	}
	if slices.ContainsFunc(times, func(at time.Time) bool { return !at.Equal(times[0]) }) {
		t.Errorf("revoke times differ: %v", times)
	}
	if got := keyEvents(t, conn, k.keyID); len(got) != 1 {
		t.Errorf("events = %+v, want one", got)
	}
}

func TestRevokeKeyUnknown(t *testing.T) {
	db := openStore(t)
	conn := rawConn(t)
	id := uuid.Must(uuid.NewV7())
	at, changed, err := db.RevokeKey(t.Context(), id)
	if !errors.Is(err, store.ErrUnknownKeyID) || changed || !at.IsZero() {
		t.Errorf("RevokeKey = %v, %v, %v; want zero, false, ErrUnknownKeyID", at, changed, err)
	}
	if got := keyEvents(t, conn, id); len(got) != 0 {
		t.Errorf("events = %+v, want none", got)
	}
}

func TestSetKeyQuota(t *testing.T) {
	db := openStore(t)
	conn := rawConn(t)
	ctx := t.Context()
	k := issueKey(t, db)

	var want []keyEvent
	steps := []struct {
		name    string
		value   *int
		changes bool
	}{
		{"default on a default key", nil, false},
		{"the minimum", intp(1), true},
		{"the same value", intp(1), false},
		{"the maximum", intp(100_000), true},
		{"back to the default", nil, true},
		{"the default again", nil, false},
	}
	for _, s := range steps {
		if err := db.SetKeyQuota(ctx, k.keyID, s.value); err != nil {
			t.Fatalf("%s: SetKeyQuota = %v", s.name, err)
		}
		if s.changes {
			want = append(want, eventOf(k, store.KeyActionQuotaSet, s.value))
		}
		if got := readKey(t, conn, k.keyID).perMinute; !reflect.DeepEqual(got, s.value) {
			t.Errorf("%s: requests_per_minute = %v, want %v", s.name, got, s.value)
		}
		if got := keyEvents(t, conn, k.keyID); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: events = %+v, want %+v", s.name, got, want)
		}
	}

	for _, v := range []int{0, -1, 100_001} {
		t.Run(fmt.Sprint("out of range ", v), func(t *testing.T) {
			wantConstraint(t, db.SetKeyQuota(ctx, k.keyID, &v), sqlstateCheck, keyQuotaCheck)
			if got := keyEvents(t, conn, k.keyID); len(got) != len(want) {
				t.Errorf("a refused value wrote an event: %+v", got)
			}
		})
	}
}

func TestSetKeyQuotaRefused(t *testing.T) {
	db := openStore(t)
	conn := rawConn(t)
	ctx := t.Context()
	revoked := issueKey(t, db)
	if _, _, err := db.RevokeKey(ctx, revoked.keyID); err != nil {
		t.Fatal(err)
	}
	cases := map[string]struct {
		id     uuid.UUID
		want   error
		events int
	}{
		"revoked": {revoked.keyID, store.ErrKeyRevoked, 1},
		"unknown": {uuid.Must(uuid.NewV7()), store.ErrUnknownKeyID, 0},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if err := db.SetKeyQuota(ctx, tc.id, intp(5)); !errors.Is(err, tc.want) {
				t.Errorf("SetKeyQuota = %v, want %v", err, tc.want)
			}
			if got := keyEvents(t, conn, tc.id); len(got) != tc.events {
				t.Errorf("events = %+v, want %d", got, tc.events)
			}
		})
	}
}

func TestListKeys(t *testing.T) {
	db := openStore(t)
	conn := rawConn(t)
	ctx := t.Context()

	active := issueKey(t, db)
	revoked := secondKey(t, db, active)
	disabledApp, err := db.CreateApplication(ctx, active.workspaceID, "disabled app", pii.ModeRedact, catalog.Policy{})
	if err != nil {
		t.Fatal(err)
	}
	disabled := secondKey(t, db, issued{workspaceID: active.workspaceID, appID: disabledApp})
	elsewhere := issueKey(t, db)

	if err := db.SetKeyQuota(ctx, active.keyID, intp(100)); err != nil {
		t.Fatal(err)
	}
	take(t, db, active.keyID, 60)
	revokedAt, _, err := db.RevokeKey(ctx, revoked.keyID)
	if err != nil {
		t.Fatal(err)
	}
	execSQL(t, conn, `UPDATE gateway.applications SET disabled_at = now() WHERE id = $1`, disabledApp)
	// The order is by created_at, not by ID: the newest ID becomes the oldest key.
	execSQL(t, conn, `UPDATE gateway.api_keys SET created_at = now() - interval '1 day' WHERE id = $1`, disabled.keyID)

	keys, err := db.ListKeys(ctx, uuid.NullUUID{UUID: active.workspaceID, Valid: true})
	if err != nil {
		t.Fatal(err)
	}
	var ids []uuid.UUID
	for _, k := range keys {
		ids = append(ids, k.KeyID)
	}
	if want := []uuid.UUID{disabled.keyID, active.keyID, revoked.keyID}; !slices.Equal(ids, want) {
		t.Fatalf("keys of the workspace = %v, want %v", ids, want)
	}
	d, a, r := keys[0], keys[1], keys[2]
	if a.Prefix != active.prefix || a.ApplicationID != active.appID || a.ApplicationName != "store-test" ||
		a.WorkspaceID != active.workspaceID || a.CreatedAt.IsZero() {
		t.Errorf("active key = %+v", a)
	}
	if a.RequestsPerMinute == nil || *a.RequestsPerMinute != 100 || a.LastUsedAt == nil || a.RevokedAt != nil ||
		a.ApplicationDisabled {
		t.Errorf("active key = %+v, want its own quota 100, used, not revoked, not disabled", a)
	}
	if r.RequestsPerMinute != nil || r.LastUsedAt != nil || r.RevokedAt == nil || !r.RevokedAt.Equal(revokedAt) {
		t.Errorf("revoked key = %+v, want the default quota, never used, revoked at %v", r, revokedAt)
	}
	if !d.ApplicationDisabled || d.ApplicationName != "disabled app" || d.RevokedAt != nil {
		t.Errorf("key of the disabled application = %+v", d)
	}

	all, err := db.ListKeys(ctx, uuid.NullUUID{})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []uuid.UUID{active.keyID, revoked.keyID, disabled.keyID, elsewhere.keyID} {
		if !slices.ContainsFunc(all, func(k store.KeyInfo) bool { return k.KeyID == id }) {
			t.Errorf("list of all keys lacks %s", id)
		}
	}
	if !slices.IsSortedFunc(all, func(x, y store.KeyInfo) int { return x.CreatedAt.Compare(y.CreatedAt) }) {
		t.Error("list of all keys is not ordered by created_at")
	}

	none, err := db.ListKeys(ctx, uuid.NullUUID{UUID: uuid.Must(uuid.NewV7()), Valid: true})
	if err != nil || len(none) != 0 {
		t.Errorf("keys of an empty workspace = %+v, %v; want none", none, err)
	}
}

// keyEventStatements change gateway.key_events: each runs against the event of keyID or
// against no row at all.
func keyEventStatements(keyID uuid.UUID) map[string]changeStmt {
	missing := uuid.Must(uuid.NewV7())
	const (
		update = `UPDATE gateway.key_events SET created_at = now() WHERE key_id = $1`
		del    = `DELETE FROM gateway.key_events WHERE key_id = $1`
	)
	return map[string]changeStmt{
		"UPDATE of an existing row": {update, []any{keyID}, "UPDATE"},
		"UPDATE matching nothing":   {update, []any{missing}, "UPDATE"},
		"DELETE of an existing row": {del, []any{keyID}, "DELETE"},
		"DELETE matching nothing":   {del, []any{missing}, "DELETE"},
		"TRUNCATE":                  {`TRUNCATE gateway.key_events`, nil, "TRUNCATE"},
	}
}

func revokedKeyWithEvent(ctx context.Context, t *testing.T, db *store.Store) issued {
	t.Helper()
	k := issueKey(t, db)
	if _, _, err := db.RevokeKey(ctx, k.keyID); err != nil {
		t.Fatal(err)
	}
	return k
}

func TestKeyEventsAppendOnlyForService(t *testing.T) {
	db := openStore(t)
	conn := rawConn(t)
	k := revokedKeyWithEvent(t.Context(), t, db)
	for name, s := range keyEventStatements(k.keyID) {
		t.Run(name, func(t *testing.T) {
			wantSQLState(t, runRolledBack(t, conn, s.sql, s.args...), sqlstateInsufficientPriv)
		})
	}
	if got := keyEvents(t, conn, k.keyID); len(got) != 1 {
		t.Errorf("events after = %+v, want one", got)
	}
}

func TestKeyEventsAppendOnlyForOwner(t *testing.T) {
	owner := migratorConn(t)
	db := openStore(t)
	conn := rawConn(t)
	k := revokedKeyWithEvent(t.Context(), t, db)
	for name, s := range keyEventStatements(k.keyID) {
		t.Run(name, func(t *testing.T) {
			msg := wantSQLState(t, runRolledBack(t, owner, s.sql, s.args...), sqlstateRestrict)
			if want := "gateway.key_events is append-only: " + s.op + " is not allowed"; msg != want {
				t.Errorf("message = %q, want %q", msg, want)
			}
		})
	}
	if got := keyEvents(t, conn, k.keyID); len(got) != 1 {
		t.Errorf("events after = %+v, want one", got)
	}
}
