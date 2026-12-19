package internalapi_test

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/store"
)

// fakeRecord is one record of fakeGenerations, with the columns the handlers can see.
type fakeRecord struct {
	requestHash string // hex; testRequestHash when empty in seed
	state       string
	retryable   bool
	token       uuid.UUID
	leaseUntil  time.Time
	result      json.RawMessage
	metadata    json.RawMessage
	errorCode   string
	attempts    int
}

// fakeFinish is one FinishGeneration call.
type fakeFinish struct {
	lease     store.GenerationLease
	outcome   store.GenerationOutcome
	attempt   *store.AttemptRecord
	committed bool
	// ctxErr is the error of the finish's context when it was called.
	ctxErr error
}

// fakeGenerations is the in-memory GenerationStore of the handler tests. It follows the rules
// of store.Store (ADR-009) except the 24 h expiry, which the DB tests cover.
type fakeGenerations struct {
	mu       sync.Mutex
	recs     map[string]*fakeRecord
	leases   []time.Duration // the lease argument of every claim
	claims   int
	lookups  int
	finishes []fakeFinish

	// Errors to return; claimErr and lookupErr come before any state check.
	claimErr, lookupErr, finishErr error
	// afterClaim runs after a claim that returned a lease, outside the lock.
	afterClaim func()
	// beforeFinish runs at the start of every finish, outside the lock.
	beforeFinish func()
	// onClaim runs at the start of every claim, outside the lock; a non-nil result is the
	// claim's error.
	onClaim func(ctx context.Context) error
	// onLookup runs at the start of every lookup, outside the lock; a non-nil result is the
	// lookup's error.
	onLookup func(ctx context.Context) error
}

var _ interface {
	ClaimGeneration(ctx context.Context, key store.GenerationKey, lease time.Duration,
	) (*store.GenerationLease, *store.Generation, error)
	LookupGeneration(ctx context.Context, key store.GenerationKey) (store.Generation, error)
	FinishGeneration(ctx context.Context, l store.GenerationLease, o store.GenerationOutcome,
		attempt *store.AttemptRecord) (bool, error)
} = (*fakeGenerations)(nil)

func recordID(workspaceID uuid.UUID, idemHash []byte) string {
	return workspaceID.String() + "/" + hex.EncodeToString(idemHash)
}

// generation is the record as store.Generation shows it.
func (r *fakeRecord) generation(now time.Time) store.Generation {
	g := store.Generation{
		State: r.state, Retryable: r.retryable, Result: r.result, ClientMetadata: r.metadata, ErrorCode: r.errorCode,
	}
	if r.state == store.GenerationProcessing {
		g.LeaseLeft = max(r.leaseUntil.Sub(now), 0)
	}
	return g
}

func (r *fakeRecord) leaseLive(now time.Time) bool {
	return r.state == store.GenerationProcessing && r.leaseUntil.After(now)
}

func (f *fakeGenerations) ClaimGeneration(ctx context.Context, key store.GenerationKey, lease time.Duration,
) (*store.GenerationLease, *store.Generation, error) {
	f.mu.Lock()
	hook := f.onClaim
	f.mu.Unlock()
	if hook != nil {
		if err := hook(ctx); err != nil {
			return nil, nil, err
		}
	}
	f.mu.Lock()
	f.claims++
	f.leases = append(f.leases, lease)
	if f.claimErr != nil {
		defer f.mu.Unlock()
		return nil, nil, f.claimErr
	}
	if f.recs == nil {
		f.recs = map[string]*fakeRecord{}
	}
	id, now := recordID(key.WorkspaceID, key.IdemHash), time.Now()
	rec, ok := f.recs[id]
	hash := hex.EncodeToString(key.RequestHash)
	if ok {
		switch {
		case rec.requestHash != hash:
			f.mu.Unlock()
			return nil, nil, store.ErrIdempotencyKeyReuse
		case rec.state == store.GenerationCompleted,
			rec.state == store.GenerationFailed && !rec.retryable,
			rec.leaseLive(now):
			g := rec.generation(now)
			f.mu.Unlock()
			return nil, &g, nil
		}
		// An ended lease or a retryable failure: taken over below.
	}
	attempts := 1
	if ok {
		attempts = rec.attempts + 1
	}
	token := uuid.Must(uuid.NewV7())
	f.recs[id] = &fakeRecord{
		requestHash: hash, state: store.GenerationProcessing, token: token,
		leaseUntil: now.Add(lease), attempts: attempts,
	}
	after := f.afterClaim
	f.mu.Unlock()
	if after != nil {
		after()
	}
	return &store.GenerationLease{Key: key, Token: token}, nil, nil
}

func (f *fakeGenerations) LookupGeneration(ctx context.Context, key store.GenerationKey) (store.Generation, error) {
	f.mu.Lock()
	f.lookups++
	hook, err := f.onLookup, f.lookupErr
	f.mu.Unlock()
	if hook != nil {
		if err := hook(ctx); err != nil {
			return store.Generation{}, err
		}
	}
	if err != nil {
		return store.Generation{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	now := time.Now()
	rec, ok := f.recs[recordID(key.WorkspaceID, key.IdemHash)]
	switch {
	case !ok:
		return store.Generation{}, store.ErrGenerationNotFound
	case rec.requestHash != hex.EncodeToString(key.RequestHash):
		return store.Generation{}, store.ErrIdempotencyKeyReuse
	case rec.state == store.GenerationProcessing && !rec.leaseLive(now),
		rec.state == store.GenerationFailed && rec.retryable:
		return store.Generation{}, store.ErrGenerationNotFound
	}
	return rec.generation(now), nil
}

func (f *fakeGenerations) FinishGeneration(ctx context.Context, l store.GenerationLease, o store.GenerationOutcome,
	attempt *store.AttemptRecord,
) (bool, error) {
	f.mu.Lock()
	before := f.beforeFinish
	f.mu.Unlock()
	if before != nil {
		before()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	fin := fakeFinish{lease: l, outcome: o, attempt: attempt, ctxErr: ctx.Err()}
	if f.finishErr != nil {
		f.finishes = append(f.finishes, fin)
		return false, f.finishErr
	}
	rec, ok := f.recs[recordID(l.Key.WorkspaceID, l.Key.IdemHash)]
	if ok && rec.token == l.Token && rec.state == store.GenerationProcessing {
		state := store.GenerationCompleted
		if o.Result == nil {
			state = store.GenerationFailed
		}
		rec.state, rec.retryable, rec.result, rec.metadata, rec.errorCode = state, o.Retryable, o.Result, o.ClientMetadata, o.ErrorCode
		rec.token, rec.leaseUntil = uuid.Nil, time.Time{}
		fin.committed = true
	}
	f.finishes = append(f.finishes, fin)
	return fin.committed, nil
}

// seed puts a record under the test key and workspace.
func (f *fakeGenerations) seed(r fakeRecord) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.recs == nil {
		f.recs = map[string]*fakeRecord{}
	}
	if r.requestHash == "" {
		r.requestHash = testRequestHash
	}
	if r.attempts == 0 {
		r.attempts = 1
	}
	f.recs[testRecordID()] = &r
}

func testRecordID() string {
	key, _ := hex.DecodeString(testKeyHash)
	return recordID(uuid.MustParse(testWorkspaceID), key)
}

// get returns a copy of the record under the test key.
func (f *fakeGenerations) get() (fakeRecord, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.recs[testRecordID()]
	if !ok {
		return fakeRecord{}, false
	}
	return *r, true
}

// remove deletes the record under the test key.
func (f *fakeGenerations) remove() {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.recs, testRecordID())
}

// update changes the record under the test key, as another holder would.
func (f *fakeGenerations) update(fn func(r *fakeRecord)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f.recs[testRecordID()])
}

func (f *fakeGenerations) finishCalls() []fakeFinish {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeFinish(nil), f.finishes...)
}

func (f *fakeGenerations) claimCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.claims
}

func (f *fakeGenerations) lookupCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lookups
}

func (f *fakeGenerations) claimLeases() []time.Duration {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]time.Duration(nil), f.leases...)
}
