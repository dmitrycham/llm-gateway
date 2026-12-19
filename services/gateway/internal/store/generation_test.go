package store_test

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/pii"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/store"
)

// The generation DB tests (LGW-60, ADR-009) use the same database as the others and skip
// without GATEWAY_TEST_DATABASE_URL. Every test uses a fresh workspace and fresh hashes, so
// they are independent and safe to rerun. Time moves by updating the row's timestamps, never
// by waiting.

const genLease = time.Minute

// sha32 is a fresh 32-byte hash.
func sha32() []byte {
	sum := sha256.Sum256([]byte(uuid.NewString()))
	return sum[:]
}

// newGenKey is a key of a new workspace with fresh hashes.
func newGenKey() store.GenerationKey {
	return store.GenerationKey{WorkspaceID: newWorkspace(), IdemHash: sha32(), RequestHash: sha32()}
}

// genRow is a gateway.generation_requests row as the tests read it.
type genRow struct {
	requestHash []byte
	state       string
	retryable   bool
	leaseToken  uuid.NullUUID
	leaseUntil  *time.Time
	attempts    int
	result      *string
	metadata    *string
	errorCode   *string
	createdAt   time.Time
	expiresAt   time.Time
}

// readGenRow reads the row of key; found is false when there is none.
func readGenRow(t *testing.T, conn *pgx.Conn, key store.GenerationKey) (r genRow, found bool) {
	t.Helper()
	err := conn.QueryRow(t.Context(), `
		SELECT request_hash, state, retryable, lease_token, lease_until, attempts, result::text,
			client_metadata::text, error_code, created_at, expires_at
		FROM gateway.generation_requests WHERE workspace_id = $1 AND idem_hash = $2`,
		key.WorkspaceID, key.IdemHash,
	).Scan(&r.requestHash, &r.state, &r.retryable, &r.leaseToken, &r.leaseUntil, &r.attempts, &r.result,
		&r.metadata, &r.errorCode, &r.createdAt, &r.expiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return genRow{}, false
	}
	if err != nil {
		t.Fatal(err)
	}
	return r, true
}

func mustReadGenRow(t *testing.T, conn *pgx.Conn, key store.GenerationKey) genRow {
	t.Helper()
	r, found := readGenRow(t, conn, key)
	if !found {
		t.Fatal("the generation record is missing")
	}
	return r
}

// setGenRow runs UPDATE ... SET set on the row of key; set is SQL written in the test.
func setGenRow(t *testing.T, conn *pgx.Conn, key store.GenerationKey, set string) {
	t.Helper()
	tag, err := conn.Exec(t.Context(),
		`UPDATE gateway.generation_requests SET `+set+` WHERE workspace_id = $1 AND idem_hash = $2`,
		key.WorkspaceID, key.IdemHash)
	if err != nil {
		t.Fatal(err)
	}
	if tag.RowsAffected() != 1 {
		t.Fatalf("UPDATE %s changed %d rows, want 1", set, tag.RowsAffected())
	}
}

// endLease makes the lease of a processing record end a second ago.
func endLease(t *testing.T, conn *pgx.Conn, key store.GenerationKey) {
	t.Helper()
	setGenRow(t, conn, key, `lease_until = now() - interval '1 second'`)
}

// expireGen makes the record expire a second ago; its lease, if any, is left alone.
func expireGen(t *testing.T, conn *pgx.Conn, key store.GenerationKey) {
	t.Helper()
	setGenRow(t, conn, key, `created_at = now() - interval '25 hours', expires_at = now() - interval '1 second'`)
}

func mustClaim(t *testing.T, db *store.Store, key store.GenerationKey) store.GenerationLease {
	t.Helper()
	l, existing, err := db.ClaimGeneration(t.Context(), key, genLease)
	if err != nil {
		t.Fatalf("ClaimGeneration = %v", err)
	}
	if l == nil || existing != nil {
		t.Fatalf("ClaimGeneration = %+v, %+v; want a lease and no record", l, existing)
	}
	return *l
}

func mustFinish(t *testing.T, db *store.Store, l store.GenerationLease, o store.GenerationOutcome, a *store.AttemptRecord) bool {
	t.Helper()
	committed, err := db.FinishGeneration(t.Context(), l, o, a)
	if err != nil {
		t.Fatalf("FinishGeneration = %v", err)
	}
	return committed
}

const (
	genResult   = `{"content":"stored answer","finish_reason":"stop","provider":"ollama","model":"m","usage_source":"provider"}`
	genMetadata = `{"sources":{"S1":{"chunk_id":"c1"}}}`
)

func okOutcome() store.GenerationOutcome {
	return store.GenerationOutcome{Result: json.RawMessage(genResult), ClientMetadata: json.RawMessage(genMetadata)}
}

// genAttempt is the usage row and the audit event of a successful attempt of req.
func genAttempt(u store.UsageEvent) *store.AttemptRecord {
	return &store.AttemptRecord{Usage: u, Audit: store.AuditEvent{
		WorkspaceID: u.WorkspaceID, ApplicationID: u.ApplicationID, RequestID: u.RequestID, Operation: u.Operation,
		ModelAlias: "alias", Locality: "cloud", Provider: u.Provider, Model: u.Model, Attempt: u.Attempt,
		PIIMode: pii.ModeRedact, Outcome: u.Outcome, ErrorCode: u.ErrorCode, PromptSHA256: promptSHA(u.RequestID),
	}}
}

// The states a record can be in for the tests that go through all of them.
const (
	genProcessing      = "processing, live lease"
	genLeaseEnded      = "processing, lease ended"
	genCompleted       = "completed"
	genFinalFailure    = "final failure"
	genRetryableFailed = "retryable failure"
)

var genStates = []string{genProcessing, genLeaseEnded, genCompleted, genFinalFailure, genRetryableFailed}

// prepareGen brings the record of key into state, with the token of its last holder.
func prepareGen(t *testing.T, db *store.Store, conn *pgx.Conn, key store.GenerationKey, state string) store.GenerationLease {
	t.Helper()
	l := mustClaim(t, db, key)
	switch state {
	case genProcessing:
	case genLeaseEnded:
		endLease(t, conn, key)
	case genCompleted:
		mustFinish(t, db, l, okOutcome(), nil)
	case genFinalFailure:
		mustFinish(t, db, l, store.GenerationOutcome{ErrorCode: "provider_error"}, nil)
	case genRetryableFailed:
		mustFinish(t, db, l, store.GenerationOutcome{ErrorCode: "timeout", Retryable: true}, nil)
	default:
		t.Fatalf("unknown state %q", state)
	}
	return l
}

func near(got, want, tolerance time.Duration) bool {
	d := got - want
	return d >= -tolerance && d <= tolerance
}

// A new key creates a processing record with a lease and a TTL.
func TestClaimGenerationCreates(t *testing.T) {
	db, conn := openStore(t), rawConn(t)
	key := newGenKey()
	l := mustClaim(t, db, key)

	row := mustReadGenRow(t, conn, key)
	if row.state != store.GenerationProcessing || row.attempts != 1 || row.retryable ||
		row.leaseToken != (uuid.NullUUID{UUID: l.Token, Valid: true}) || l.Token == uuid.Nil || l.Key.WorkspaceID != key.WorkspaceID {
		t.Errorf("row = %+v, lease %+v; want processing, attempt 1, the lease's token", row, l)
	}
	if string(row.requestHash) != string(key.RequestHash) {
		t.Error("request_hash is not the claim's")
	}
	if row.result != nil || row.metadata != nil || row.errorCode != nil {
		t.Errorf("result, metadata and error = %v, %v, %v; want NULL", row.result, row.metadata, row.errorCode)
	}
	if row.leaseUntil == nil || !near(time.Until(*row.leaseUntil), genLease, 10*time.Second) {
		t.Errorf("lease_until = %v, want about %s from now", row.leaseUntil, genLease)
	}
	if !near(time.Until(row.expiresAt), store.GenerationTTL, time.Minute) {
		t.Errorf("expires_at = %v, want about %s from now", row.expiresAt, store.GenerationTTL)
	}
	if !near(time.Since(row.createdAt), 0, 10*time.Second) {
		t.Errorf("created_at = %v, want now", row.createdAt)
	}
}

func TestClaimGenerationRejectsNoLease(t *testing.T) {
	db := openStore(t)
	for _, d := range []time.Duration{0, -time.Second} {
		if l, rec, err := db.ClaimGeneration(t.Context(), newGenKey(), d); err == nil || l != nil || rec != nil {
			t.Errorf("ClaimGeneration(lease %s) = %+v, %+v, %v; want an error", d, l, rec, err)
		}
	}
}

// Claim on an existing record, by state: what is taken over and what is returned as it is.
func TestClaimGenerationStates(t *testing.T) {
	db, conn := openStore(t), rawConn(t)
	cases := map[string]struct {
		state    string
		takeover bool
		want     store.Generation // when not taken over; LeaseLeft is checked apart
	}{
		"live lease is returned":    {state: genProcessing, want: store.Generation{State: store.GenerationProcessing}},
		"ended lease is taken over": {state: genLeaseEnded, takeover: true},
		"completed is returned": {state: genCompleted, want: store.Generation{
			State: store.GenerationCompleted, Result: json.RawMessage(genResult), ClientMetadata: json.RawMessage(genMetadata),
		}},
		"final failure is returned": {state: genFinalFailure, want: store.Generation{
			State: store.GenerationFailed, ErrorCode: "provider_error",
		}},
		"retryable failure is taken over": {state: genRetryableFailed, takeover: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			key := newGenKey()
			old := prepareGen(t, db, conn, key, tc.state)
			before := mustReadGenRow(t, conn, key)

			l, existing, err := db.ClaimGeneration(t.Context(), key, genLease)
			if err != nil {
				t.Fatalf("ClaimGeneration = %v", err)
			}
			after := mustReadGenRow(t, conn, key)

			if tc.takeover {
				if l == nil || existing != nil || l.Token == old.Token || l.Token == uuid.Nil {
					t.Fatalf("ClaimGeneration = %+v, %+v; want a new lease and no record", l, existing)
				}
				if after.state != store.GenerationProcessing || after.attempts != 2 || after.retryable ||
					after.leaseToken != (uuid.NullUUID{UUID: l.Token, Valid: true}) ||
					after.result != nil || after.metadata != nil || after.errorCode != nil {
					t.Errorf("row after the takeover = %+v, want processing, attempt 2, the new token and no result or error", after)
				}
				// A takeover does not extend the TTL.
				if !after.expiresAt.Equal(before.expiresAt) || !after.createdAt.Equal(before.createdAt) {
					t.Errorf("expires_at %v -> %v, created_at %v -> %v; want both kept",
						before.expiresAt, after.expiresAt, before.createdAt, after.createdAt)
				}
				if after.leaseUntil == nil || !near(time.Until(*after.leaseUntil), genLease, 10*time.Second) {
					t.Errorf("lease_until = %v, want a fresh lease", after.leaseUntil)
				}
				return
			}
			if l != nil || existing == nil {
				t.Fatalf("ClaimGeneration = %+v, %+v; want the record and no lease", l, existing)
			}
			got := *existing
			if tc.state == genProcessing {
				if got.LeaseLeft <= 0 || got.LeaseLeft > genLease {
					t.Errorf("LeaseLeft = %s, want in (0, %s]", got.LeaseLeft, genLease)
				}
				got.LeaseLeft = 0
			}
			if got.State != tc.want.State || got.Retryable != tc.want.Retryable || got.ErrorCode != tc.want.ErrorCode ||
				string(got.Result) != string(tc.want.Result) || string(got.ClientMetadata) != string(tc.want.ClientMetadata) ||
				got.LeaseLeft != 0 {
				t.Errorf("existing = %+v, want %+v", got, tc.want)
			}
			if after.attempts != before.attempts || after.leaseToken != before.leaseToken || after.state != before.state {
				t.Errorf("row changed: %+v -> %+v", before, after)
			}
		})
	}
}

// A different request hash is a reuse of the key in every state, for claim and lookup,
// and changes nothing.
func TestGenerationKeyReuse(t *testing.T) {
	db, conn := openStore(t), rawConn(t)
	for _, state := range genStates {
		t.Run(state, func(t *testing.T) {
			key := newGenKey()
			prepareGen(t, db, conn, key, state)
			before := mustReadGenRow(t, conn, key)
			other := key
			other.RequestHash = sha32()

			if l, rec, err := db.ClaimGeneration(t.Context(), other, genLease); !errors.Is(err, store.ErrIdempotencyKeyReuse) || l != nil || rec != nil {
				t.Errorf("ClaimGeneration = %+v, %+v, %v; want ErrIdempotencyKeyReuse", l, rec, err)
			}
			if _, err := db.LookupGeneration(t.Context(), other); !errors.Is(err, store.ErrIdempotencyKeyReuse) {
				t.Errorf("LookupGeneration = %v, want ErrIdempotencyKeyReuse", err)
			}
			if after := mustReadGenRow(t, conn, key); after.attempts != before.attempts || after.state != before.state ||
				after.leaseToken != before.leaseToken || string(after.requestHash) != string(key.RequestHash) {
				t.Errorf("row changed: %+v -> %+v", before, after)
			}
		})
	}
}

// An expired record counts as absent, with either request hash, unless its lease is live.
func TestClaimGenerationExpired(t *testing.T) {
	db, conn := openStore(t), rawConn(t)
	for _, state := range []string{genLeaseEnded, genCompleted, genFinalFailure, genRetryableFailed} {
		for _, sameHash := range []bool{true, false} {
			name := state + ", same request hash"
			if !sameHash {
				name = state + ", other request hash"
			}
			t.Run(name, func(t *testing.T) {
				key := newGenKey()
				prepareGen(t, db, conn, key, state)
				if state == genLeaseEnded {
					// Two takeovers, so attempts is above 1 before the expiry resets it.
					mustClaim(t, db, key)
					endLease(t, conn, key)
				}
				expireGen(t, conn, key)
				before := mustReadGenRow(t, conn, key)

				claim := key
				if !sameHash {
					claim.RequestHash = sha32()
				}
				if _, err := db.LookupGeneration(t.Context(), claim); !errors.Is(err, store.ErrGenerationNotFound) {
					t.Errorf("LookupGeneration of an expired record = %v, want ErrGenerationNotFound", err)
				}
				l, existing, err := db.ClaimGeneration(t.Context(), claim, genLease)
				if err != nil || l == nil || existing != nil {
					t.Fatalf("ClaimGeneration = %+v, %+v, %v; want a new lease", l, existing, err)
				}
				after := mustReadGenRow(t, conn, key)
				if after.state != store.GenerationProcessing || after.attempts != 1 || after.leaseToken.UUID != l.Token ||
					string(after.requestHash) != string(claim.RequestHash) || after.result != nil || after.errorCode != nil || after.retryable {
					t.Errorf("row = %+v, want a fresh processing record of attempt 1 with the claim's hash", after)
				}
				if !near(time.Until(after.expiresAt), store.GenerationTTL, time.Minute) || !after.expiresAt.After(before.expiresAt) {
					t.Errorf("expires_at = %v (was %v), want a new TTL", after.expiresAt, before.expiresAt)
				}
				if !after.createdAt.After(before.createdAt) {
					t.Errorf("created_at = %v (was %v), want it reset", after.createdAt, before.createdAt)
				}
			})
		}
	}

	// An expired record whose lease is live is not claimable: it is the holder's.
	t.Run("expired with a live lease", func(t *testing.T) {
		key := newGenKey()
		prepareGen(t, db, conn, key, genProcessing)
		expireGen(t, conn, key)

		l, existing, err := db.ClaimGeneration(t.Context(), key, genLease)
		if err != nil || l != nil || existing == nil || existing.State != store.GenerationProcessing || existing.LeaseLeft <= 0 {
			t.Errorf("ClaimGeneration = %+v, %+v, %v; want the processing record", l, existing, err)
		}
		other := key
		other.RequestHash = sha32()
		if _, _, err := db.ClaimGeneration(t.Context(), other, genLease); !errors.Is(err, store.ErrIdempotencyKeyReuse) {
			t.Errorf("ClaimGeneration with another hash = %v, want ErrIdempotencyKeyReuse", err)
		}
		if g, err := db.LookupGeneration(t.Context(), key); err != nil || g.State != store.GenerationProcessing {
			t.Errorf("LookupGeneration = %+v, %v; want the processing record", g, err)
		}
		if _, err := db.LookupGeneration(t.Context(), other); !errors.Is(err, store.ErrIdempotencyKeyReuse) {
			t.Errorf("LookupGeneration with another hash = %v, want ErrIdempotencyKeyReuse", err)
		}
	})
}

// Of many concurrent claims of one key exactly one gets the lease.
func TestClaimGenerationConcurrent(t *testing.T) {
	db := openStore(t)
	key := newGenKey()
	const n = 20
	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		leases   int
		existing int
		failures []error
	)
	start := make(chan struct{})
	for range n {
		wg.Go(func() {
			<-start
			l, rec, err := db.ClaimGeneration(t.Context(), key, genLease)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err != nil:
				failures = append(failures, err)
			case l != nil && rec == nil:
				leases++
			case l == nil && rec != nil && rec.State == store.GenerationProcessing:
				existing++
			default:
				failures = append(failures, errors.New("neither a lease nor a processing record"))
			}
		})
	}
	close(start)
	wg.Wait()
	if len(failures) != 0 || leases != 1 || existing != n-1 {
		t.Errorf("leases %d, processing records %d, failures %v; want 1, %d and none", leases, existing, failures, n-1)
	}
}

// Two workspaces with the same idem_hash have two independent records.
func TestGenerationWorkspaceIsolation(t *testing.T) {
	db, conn := openStore(t), rawConn(t)
	a := newGenKey()
	b := a
	b.WorkspaceID = newWorkspace()
	la, lb := mustClaim(t, db, a), mustClaim(t, db, b)
	if la.Token == lb.Token {
		t.Error("both workspaces got the same token")
	}
	if !mustFinish(t, db, la, okOutcome(), nil) {
		t.Fatal("the first finish did not commit")
	}
	if got := mustReadGenRow(t, conn, a); got.state != store.GenerationCompleted {
		t.Errorf("record of a = %q, want completed", got.state)
	}
	if got := mustReadGenRow(t, conn, b); got.state != store.GenerationProcessing || got.leaseToken.UUID != lb.Token {
		t.Errorf("record of b = %+v, want it still processing under its own lease", got)
	}
	if g, err := db.LookupGeneration(t.Context(), a); err != nil || g.State != store.GenerationCompleted {
		t.Errorf("lookup a = %+v, %v", g, err)
	}
	if g, err := db.LookupGeneration(t.Context(), b); err != nil || g.State != store.GenerationProcessing {
		t.Errorf("lookup b = %+v, %v", g, err)
	}
	other := newGenKey()
	other.IdemHash = a.IdemHash
	if _, err := db.LookupGeneration(t.Context(), other); !errors.Is(err, store.ErrGenerationNotFound) {
		t.Errorf("lookup in a third workspace = %v, want ErrGenerationNotFound", err)
	}
}

// Lookup, by state: what a caller can see, and that nothing is changed.
func TestLookupGeneration(t *testing.T) {
	db, conn := openStore(t), rawConn(t)
	if _, err := db.LookupGeneration(t.Context(), newGenKey()); !errors.Is(err, store.ErrGenerationNotFound) {
		t.Errorf("lookup of no record = %v, want ErrGenerationNotFound", err)
	}
	cases := map[string]struct {
		state    string
		notFound bool
		want     store.Generation
	}{
		"processing, live lease":  {state: genProcessing, want: store.Generation{State: store.GenerationProcessing}},
		"processing, lease ended": {state: genLeaseEnded, notFound: true},
		"completed": {state: genCompleted, want: store.Generation{
			State: store.GenerationCompleted, Result: json.RawMessage(genResult), ClientMetadata: json.RawMessage(genMetadata),
		}},
		"final failure":     {state: genFinalFailure, want: store.Generation{State: store.GenerationFailed, ErrorCode: "provider_error"}},
		"retryable failure": {state: genRetryableFailed, notFound: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			key := newGenKey()
			prepareGen(t, db, conn, key, tc.state)
			before := mustReadGenRow(t, conn, key)

			g, err := db.LookupGeneration(t.Context(), key)
			if tc.notFound {
				if !errors.Is(err, store.ErrGenerationNotFound) {
					t.Errorf("LookupGeneration = %+v, %v; want ErrGenerationNotFound", g, err)
				}
			} else {
				if err != nil {
					t.Fatalf("LookupGeneration = %v", err)
				}
				if tc.state == genProcessing {
					if g.LeaseLeft <= 0 || g.LeaseLeft > genLease {
						t.Errorf("LeaseLeft = %s, want in (0, %s]", g.LeaseLeft, genLease)
					}
					g.LeaseLeft = 0
				}
				if g.State != tc.want.State || g.Retryable != tc.want.Retryable || g.ErrorCode != tc.want.ErrorCode ||
					string(g.Result) != string(tc.want.Result) || string(g.ClientMetadata) != string(tc.want.ClientMetadata) || g.LeaseLeft != 0 {
					t.Errorf("LookupGeneration = %+v, want %+v", g, tc.want)
				}
			}
			after := mustReadGenRow(t, conn, key)
			if after.state != before.state || after.attempts != before.attempts || after.leaseToken != before.leaseToken ||
				!after.expiresAt.Equal(before.expiresAt) || after.retryable != before.retryable {
				t.Errorf("a lookup changed the row: %+v -> %+v", before, after)
			}
		})
	}
}

// \u0000 in the content and the metadata, and a number beyond float64, are stored and read
// back unchanged: they are why result and client_metadata are json, not jsonb.
func TestFinishGenerationJSONFidelity(t *testing.T) {
	db, conn := openStore(t), rawConn(t)
	cases := map[string]struct {
		result, metadata string // metadata "" means absent
	}{
		"NUL in the content":  {result: `{"content":"a\u0000b"}`},
		"NUL in the metadata": {result: `{"content":"x"}`, metadata: `{"k":"\u0000","j":["a\u0000"]}`},
		"number beyond float": {result: `{"content":"x","n":1e400}`, metadata: `{"n":1e400,"m":123456789012345678901234567890}`},
		"duplicate keys kept": {result: `{"content":"x"}`, metadata: `{"k":1,"k":2}`},
		"unicode":             {result: `{"content":"日本 é 😀"}`, metadata: `{"s":"日本"}`},
		"empty metadata":      {result: `{"content":"x"}`, metadata: `{}`},
		"absent metadata":     {result: `{"content":"x"}`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			key := newGenKey()
			l := mustClaim(t, db, key)
			o := store.GenerationOutcome{Result: json.RawMessage(tc.result)}
			if tc.metadata != "" {
				o.ClientMetadata = json.RawMessage(tc.metadata)
			}
			if !mustFinish(t, db, l, o, nil) {
				t.Fatal("the finish did not commit")
			}
			row := mustReadGenRow(t, conn, key)
			if row.state != store.GenerationCompleted || row.leaseToken.Valid || row.leaseUntil != nil {
				t.Errorf("row = %+v, want completed without a lease", row)
			}
			check := func(what string, g store.Generation) {
				if string(g.Result) != tc.result {
					t.Errorf("%s: result = %s, want %s", what, g.Result, tc.result)
				}
				if string(g.ClientMetadata) != tc.metadata {
					t.Errorf("%s: metadata = %q, want %q", what, g.ClientMetadata, tc.metadata)
				}
				if tc.metadata == "" && g.ClientMetadata != nil {
					t.Errorf("%s: metadata = %q, want nil for an absent one", what, g.ClientMetadata)
				}
			}
			g, err := db.LookupGeneration(t.Context(), key)
			if err != nil {
				t.Fatal(err)
			}
			check("lookup", g)
			_, existing, err := db.ClaimGeneration(t.Context(), key, genLease)
			if err != nil || existing == nil {
				t.Fatalf("ClaimGeneration = %+v, %v; want the record", existing, err)
			}
			check("claim", *existing)
		})
	}
}

// A finish of a failure stores its code and flag, and clears the lease.
func TestFinishGenerationFailure(t *testing.T) {
	db, conn := openStore(t), rawConn(t)
	for _, retryable := range []bool{false, true} {
		key := newGenKey()
		l := mustClaim(t, db, key)
		code := "provider_error"
		if retryable {
			code = "rate_limited"
		}
		if !mustFinish(t, db, l, store.GenerationOutcome{ErrorCode: code, Retryable: retryable}, nil) {
			t.Fatal("the finish did not commit")
		}
		row := mustReadGenRow(t, conn, key)
		if row.state != store.GenerationFailed || row.retryable != retryable || row.errorCode == nil || *row.errorCode != code ||
			row.result != nil || row.metadata != nil || row.leaseToken.Valid || row.leaseUntil != nil {
			t.Errorf("retryable %v: row = %+v, want a failed record with code %s and no lease", retryable, row, code)
		}
		// A second finish with the old lease changes nothing.
		if mustFinish(t, db, l, okOutcome(), nil) {
			t.Error("a finish with a spent lease committed")
		}
	}
}

// Fencing: a stale holder cannot overwrite the record, but its attempt is recorded and its
// reservation settled.
func TestFinishGenerationFencing(t *testing.T) {
	db, conn := openStore(t), rawConn(t)
	prov, _ := pricedProvider(t, conn)
	limits := store.Limits{USD: "100"}

	cases := map[string]struct {
		bFinishes bool // B has already completed when A finishes
	}{
		"new holder still running": {bFinishes: false},
		"new holder completed":     {bFinishes: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ws := newWorkspace()
			key := store.GenerationKey{WorkspaceID: ws, IdemHash: sha32(), RequestHash: sha32()}
			a := mustClaim(t, db, key)
			req := newReq(ws, prov, "m", 2_000_000, 1_000_000)
			id := mustReserve(t, db, req, limits)
			endLease(t, conn, key) // A's lease ends, B takes over.
			b := mustClaim(t, db, key)
			if a.Token == b.Token {
				t.Fatal("the takeover kept the token")
			}
			bResult := `{"content":"from B"}`
			if tc.bFinishes {
				if !mustFinish(t, db, b, store.GenerationOutcome{Result: json.RawMessage(bResult)}, nil) {
					t.Fatal("B's finish did not commit")
				}
			}
			before := mustReadGenRow(t, conn, key)

			committed := mustFinish(t, db, a, okOutcome(), genAttempt(attemptOf(req, id)))
			if committed {
				t.Error("a stale lease holder committed its result")
			}

			if after := mustReadGenRow(t, conn, key); after.state != before.state || after.leaseToken != before.leaseToken ||
				after.attempts != before.attempts || !equalStrPtr(after.result, before.result) ||
				!equalStrPtr(after.metadata, before.metadata) || after.retryable != before.retryable {
				t.Errorf("the stale finish changed the record: %+v -> %+v", before, after)
			}
			// The attempt happened and may be billed: usage, audit event and settlement stay.
			if rows := usageCostRows(t, conn, req.RequestID); len(rows) != 1 || rows[0].outcome != store.OutcomeSuccess {
				t.Errorf("usage rows = %+v, want one success", rows)
			}
			var audits int
			if err := conn.QueryRow(t.Context(), `SELECT count(*) FROM gateway.audit_events WHERE request_id = $1`,
				req.RequestID).Scan(&audits); err != nil || audits != 1 {
				t.Errorf("audit events = %d (%v), want 1", audits, err)
			}
			if _, found := readReservation(t, conn, id); found {
				t.Error("the reservation was not settled")
			}
			wantPeriod(t, db, conn, ws, "0", "2.8", 0, 2_100_000)

			// B's own finish still works when it has not committed yet.
			if !tc.bFinishes {
				if !mustFinish(t, db, b, store.GenerationOutcome{Result: json.RawMessage(bResult)}, nil) {
					t.Error("B's finish did not commit after the stale one")
				}
				if got := mustReadGenRow(t, conn, key); got.state != store.GenerationCompleted || got.result == nil || *got.result != bResult {
					t.Errorf("record = %+v, want B's result", got)
				}
			}
		})
	}
}

func equalStrPtr(a, b *string) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// A finish with an attempt is one transaction: when the audit event breaks a CHECK, there is
// no usage row, the reservation is still held and the record is still processing.
func TestFinishGenerationAtomic(t *testing.T) {
	db, conn := openStore(t), rawConn(t)
	prov, _ := pricedProvider(t, conn)
	ws := newWorkspace()
	key := store.GenerationKey{WorkspaceID: ws, IdemHash: sha32(), RequestHash: sha32()}
	l := mustClaim(t, db, key)
	req := newReq(ws, prov, "m", 2_000_000, 1_000_000)
	id := mustReserve(t, db, req, store.Limits{USD: "100"})
	wantPeriod(t, db, conn, ws, "8", "0", 3_000_000, 0)
	before := mustReadGenRow(t, conn, key)

	bad := genAttempt(attemptOf(req, id))
	// A failure needs an error code (a table CHECK of audit_events).
	bad.Audit.Outcome, bad.Audit.ErrorCode = store.OutcomeError, ""
	committed, err := db.FinishGeneration(t.Context(), l, okOutcome(), bad)
	if err == nil || committed {
		t.Fatalf("FinishGeneration = %v, %v; want an error and no commit", committed, err)
	}
	wantViolation(t, err, "23514", "")

	if rows := usageCostRows(t, conn, req.RequestID); len(rows) != 0 {
		t.Errorf("usage rows = %+v, want none after the rollback", rows)
	}
	if _, found := readReservation(t, conn, id); !found {
		t.Error("the reservation was settled by a rolled-back transaction")
	}
	wantPeriod(t, db, conn, ws, "8", "0", 3_000_000, 0)
	after := mustReadGenRow(t, conn, key)
	if after.state != store.GenerationProcessing || after.leaseToken != before.leaseToken || after.result != nil {
		t.Errorf("record = %+v, want it still processing under the same lease", after)
	}

	// The same lease can still finish with a good attempt.
	if !mustFinish(t, db, l, okOutcome(), genAttempt(attemptOf(req, id))) {
		t.Fatal("the retry of the finish did not commit")
	}
	if rows := usageCostRows(t, conn, req.RequestID); len(rows) != 1 {
		t.Errorf("usage rows = %d, want 1", len(rows))
	}
}

// A finish without an attempt writes no usage row, and one with the success of the last
// attempt writes the usage row, the settlement and the record together.
func TestFinishGenerationWithAttempt(t *testing.T) {
	db, conn := openStore(t), rawConn(t)
	prov, priceID := pricedProvider(t, conn)
	ws := newWorkspace()
	key := store.GenerationKey{WorkspaceID: ws, IdemHash: sha32(), RequestHash: sha32()}
	l := mustClaim(t, db, key)
	req := newReq(ws, prov, "m", 2_000_000, 1_000_000)
	id := mustReserve(t, db, req, store.Limits{USD: "100"})

	if !mustFinish(t, db, l, okOutcome(), genAttempt(attemptOf(req, id))) {
		t.Fatal("the finish did not commit")
	}
	rows := usageCostRows(t, conn, req.RequestID)
	if len(rows) != 1 || rows[0].cost == nil || rows[0].priceID != (uuid.NullUUID{UUID: priceID, Valid: true}) {
		t.Fatalf("usage rows = %+v, want one priced with %s", rows, priceID)
	}
	sameNumber(t, conn, "estimated_cost_usd", *rows[0].cost, "2.8")
	wantPeriod(t, db, conn, ws, "0", "2.8", 0, 2_100_000)
	if _, found := readReservation(t, conn, id); found {
		t.Error("the reservation was not settled")
	}
	if row := mustReadGenRow(t, conn, key); row.state != store.GenerationCompleted || row.result == nil || *row.result != genResult {
		t.Errorf("record = %+v, want completed with the result", row)
	}
}

// The cleanup deletes expired records, whatever their state, and keeps the others: also a
// record that expired while its lease is live (a takeover keeps expires_at, ADR-009).
func TestDeleteExpiredGenerations(t *testing.T) {
	db, conn := openStore(t), rawConn(t)
	type item struct {
		state   string
		expired bool
		deleted bool
	}
	items := map[string]item{
		"completed, expired":             {state: genCompleted, expired: true, deleted: true},
		"final failure, expired":         {state: genFinalFailure, expired: true, deleted: true},
		"retryable failure, expired":     {state: genRetryableFailed, expired: true, deleted: true},
		"lease ended, expired":           {state: genLeaseEnded, expired: true, deleted: true},
		"live lease, expired":            {state: genProcessing, expired: true, deleted: false},
		"completed, not expired":         {state: genCompleted},
		"final failure, not expired":     {state: genFinalFailure},
		"lease ended, not expired":       {state: genLeaseEnded},
		"live lease, not expired":        {state: genProcessing},
		"retryable failure, not expired": {state: genRetryableFailed},
	}
	keys := map[string]store.GenerationKey{}
	for name, it := range items {
		key := newGenKey()
		prepareGen(t, db, conn, key, it.state)
		if it.expired {
			expireGen(t, conn, key)
		}
		keys[name] = key
	}

	n, err := db.DeleteExpiredGenerations(t.Context(), 100_000)
	if err != nil {
		t.Fatal(err)
	}
	want := 0
	for name, it := range items {
		_, found := readGenRow(t, conn, keys[name])
		if found == it.deleted {
			t.Errorf("%s: found = %v after the cleanup, want %v", name, found, !it.deleted)
		}
		if it.deleted {
			want++
		}
	}
	if n < want {
		t.Errorf("deleted = %d, want at least %d (other tests' expired rows may add to it)", n, want)
	}

	// Nothing of ours is left to delete, and a limit below 1 deletes nothing.
	if n, err := db.DeleteExpiredGenerations(t.Context(), 0); err != nil || n != 0 {
		t.Errorf("DeleteExpiredGenerations(0) = %d, %v; want 0, nil", n, err)
	}
	if n, err := db.DeleteExpiredGenerations(t.Context(), -5); err != nil || n != 0 {
		t.Errorf("DeleteExpiredGenerations(-5) = %d, %v; want 0, nil", n, err)
	}
}

// The cleanup deletes at most limit records per call.
func TestDeleteExpiredGenerationsLimit(t *testing.T) {
	db, conn := openStore(t), rawConn(t)
	const mine = 5
	var keys []store.GenerationKey
	for range mine {
		key := newGenKey()
		prepareGen(t, db, conn, key, genCompleted)
		expireGen(t, conn, key)
		keys = append(keys, key)
	}
	gone := func() int {
		c := 0
		for _, k := range keys {
			if _, found := readGenRow(t, conn, k); !found {
				c++
			}
		}
		return c
	}

	// At least five expired rows exist, so a limit of 2 deletes exactly 2, of ours or not.
	n, err := db.DeleteExpiredGenerations(t.Context(), 2)
	if err != nil || n != 2 {
		t.Fatalf("DeleteExpiredGenerations(2) = %d, %v; want 2", n, err)
	}
	if g := gone(); g > 2 {
		t.Errorf("%d of our records are gone after a limit of 2", g)
	}
	// Repeated, the cleanup gets through all of them.
	for gone() < mine {
		n, err := db.DeleteExpiredGenerations(t.Context(), 2)
		if err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			t.Fatalf("the cleanup stopped with %d of %d records gone", gone(), mine)
		}
	}
}
