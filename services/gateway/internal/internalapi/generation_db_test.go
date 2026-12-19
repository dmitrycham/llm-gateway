package internalapi_test

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"reflect"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/apierror"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/catalog"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/internalapi"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/requestid"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/store"
)

// These tests run the handler on the real store. They need PostgreSQL with the gateway
// migrations (scripts/test-db.sh), connect as gateway_service and skip without
// GATEWAY_TEST_DATABASE_URL. Every test uses a fresh workspace, fresh request IDs and fresh
// hashes, so they are independent and safe to rerun.

func openGenerationDB(t *testing.T) (*store.Store, *pgx.Conn) {
	t.Helper()
	dsn := os.Getenv("GATEWAY_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("GATEWAY_TEST_DATABASE_URL is not set")
	}
	db, err := store.Open(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	conn, err := pgx.Connect(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(context.WithoutCancel(t.Context())) })
	return db, conn
}

// dbRequest is a keyed generate of workspace ws with a fresh request ID.
type dbRequest struct {
	workspace, keyHash, requestHash string
}

func newDBRequest() dbRequest {
	return dbRequest{
		workspace:   uuid.Must(uuid.NewV7()).String(),
		keyHash:     testKeyHash[:32] + uuid.NewString()[:8] + testKeyHash[:24],
		requestHash: testRequestHash,
	}
}

func (d dbRequest) request(t *testing.T, body string) *http.Request {
	t.Helper()
	req := newChatRequest(t.Context(), body)
	req.Header.Set(internalapi.WorkspaceIDHeader, d.workspace)
	req.Header.Set(requestid.Header, uuid.Must(uuid.NewV7()).String())
	req.Header.Set(keyHashHeader, d.keyHash)
	req.Header.Set(requestHashHeader, d.requestHash)
	return req
}

func countRows(t *testing.T, conn *pgx.Conn, query string, args ...any) int {
	t.Helper()
	var n int
	if err := conn.QueryRow(t.Context(), query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// Acceptance 2: a retry 20 minutes after a crash between the provider answer and the
// caller's save replays the stored answer, with its original client_metadata, and does not
// call the provider.
func TestGenerateReplayAfterTwentyMinutes(t *testing.T) {
	db, conn := openGenerationDB(t)
	var calls atomic.Int32
	stub := &stubChat{fn: func(_ context.Context, req provider.ChatRequest) (provider.ChatResult, error) {
		return provider.ChatResult{
			Content: "answer " + strconv.Itoa(int(calls.Add(1))), Provider: catalog.ProviderOllama, Model: req.Model,
			Usage:       provider.Usage{InputTokens: 12, OutputTokens: 4},
			UsageSource: provider.UsageFromProvider, FinishReason: provider.FinishStop,
		}, nil
	}}
	route := provider.Route{Entry: localEntry(), Adapter: stub}
	h := chatChain(internalapi.NewChat(fixedChatConfig(route, route, 10*time.Second), db, &fakeObserver{},
		slog.New(slog.DiscardHandler)).WithGenerations(db))
	d := newDBRequest()

	// NUL and a number beyond float64: both survive the json column.
	const originalMetadata = `{"sources":{"S1":"\u0000 é"},"n":1e400}`
	first := serve(h, d.request(t, internalChatBody("generate", `"client_metadata":`+originalMetadata)))
	got := decodeReply(t, first)
	if got.Replayed || got.Content != "answer 1" {
		t.Fatalf("first = %+v, want a new answer", got)
	}
	if n := countRows(t, conn, `SELECT count(*) FROM gateway.generation_requests WHERE workspace_id = $1 AND state = 'completed'`,
		d.workspace); n != 1 {
		t.Fatalf("completed records = %d, want 1", n)
	}
	// The usage row and the audit event of the last attempt were written with the record.
	if n := countRows(t, conn, `SELECT count(*) FROM gateway.llm_usage_events WHERE workspace_id = $1 AND outcome = 'success'`,
		d.workspace); n != 1 {
		t.Errorf("usage rows = %d, want 1", n)
	}
	if n := countRows(t, conn, `SELECT count(*) FROM gateway.audit_events WHERE workspace_id = $1`, d.workspace); n != 1 {
		t.Errorf("audit events = %d, want 1", n)
	}

	// 20 minutes pass: every timestamp of the record moves back.
	if _, err := conn.Exec(t.Context(), `
		UPDATE gateway.generation_requests
		SET created_at = created_at - interval '20 minutes', expires_at = expires_at - interval '20 minutes'
		WHERE workspace_id = $1`, d.workspace); err != nil {
		t.Fatal(err)
	}

	retry := d.request(t, `{"operation":"generate","max_output_tokens":9,"messages":[{"role":"user","content":"other"}],`+
		`"client_metadata":{"changed":true}}`)
	rr := serve(h, retry)
	replay := decodeReply(t, rr)
	if !replay.Replayed || replay.Content != "answer 1" || replay.Usage.InputTokens != 12 || replay.Usage.OutputTokens != 4 ||
		replay.UsageSource != provider.UsageFromProvider || replay.RequestID != retry.Header.Get(requestid.Header) {
		t.Errorf("replay = %+v, want the first answer with this request's ID", replay)
	}
	if !reflect.DeepEqual(decodeExact(t, replay.ClientMetadata), decodeExact(t, []byte(originalMetadata))) {
		t.Errorf("client_metadata = %s, want the original %s", replay.ClientMetadata, originalMetadata)
	}
	if n := calls.Load(); n != 1 {
		t.Errorf("provider calls = %d, want 1", n)
	}
	if n := countRows(t, conn, `SELECT count(*) FROM gateway.llm_usage_events WHERE workspace_id = $1`, d.workspace); n != 1 {
		t.Errorf("usage rows after the replay = %d, want 1: a replay writes none", n)
	}
	if n := countRows(t, conn, `SELECT count(*) FROM gateway.audit_events WHERE workspace_id = $1`, d.workspace); n != 1 {
		t.Errorf("audit events after the replay = %d, want 1", n)
	}

	// The lookup, on the same store, agrees.
	lookup := chatChain(internalapi.NewLookup(db, 10*time.Second, slog.New(slog.DiscardHandler)))
	lreq := newLookupRequest(t.Context())
	lreq.Header.Set(internalapi.WorkspaceIDHeader, d.workspace)
	lreq.Header.Set(keyHashHeader, d.keyHash)
	if looked := decodeReply(t, serve(lookup, lreq)); !looked.Replayed || looked.Content != "answer 1" {
		t.Errorf("lookup = %+v, want the first answer", looked)
	}
}

// Acceptance 6: with the workspace budget exhausted by the first answer, the retry still
// replays, and a new key is refused.
func TestGenerateReplayWithExhaustedBudget(t *testing.T) {
	db, conn := openGenerationDB(t)
	var calls atomic.Int32
	stub := &stubChat{fn: func(_ context.Context, req provider.ChatRequest) (provider.ChatResult, error) {
		calls.Add(1)
		// More tokens than the limit: the settled usage leaves nothing for another call.
		return provider.ChatResult{
			Content: "paid", Provider: catalog.ProviderOllama, Model: req.Model, FinishReason: provider.FinishStop,
			Usage: provider.Usage{InputTokens: 60, OutputTokens: 60}, UsageSource: provider.UsageFromProvider,
		}, nil
	}}
	tokens := int64(100)
	route := provider.Route{Entry: cloudEntry(), Adapter: stub}
	h := chatChain(internalapi.NewChat(fixedChatConfig(route, route, 10*time.Second), db, &fakeObserver{},
		slog.New(slog.DiscardHandler)).
		WithBudget(db, store.Limits{Tokens: &tokens}, 4*time.Minute).WithGenerations(db))
	d := newDBRequest()

	if first := decodeReply(t, serve(h, d.request(t, internalChatBody("generate", "")))); first.Replayed || first.Content != "paid" {
		t.Fatalf("first = %+v, want a new answer", first)
	}
	// The budget is exhausted: another key is refused before any provider call.
	other := d
	other.keyHash = testKeyHash[:48] + uuid.NewString()[:8] + testKeyHash[:8]
	assertAPIError(t, serve(h, other.request(t, internalChatBody("generate", ""))),
		http.StatusPaymentRequired, apierror.TypeInsufficientQuota, apierror.CodeBudgetExceeded, false, "")
	if n := calls.Load(); n != 1 {
		t.Fatalf("provider calls = %d, want 1 so far", n)
	}
	reservations := countRows(t, conn, `SELECT count(*) FROM gateway.budget_reservations WHERE workspace_id = $1`, d.workspace)

	rr := serve(h, d.request(t, internalChatBody("generate", "")))
	got := decodeReply(t, rr)
	if !got.Replayed || got.Content != "paid" {
		t.Errorf("replay = %+v, want the stored answer", got)
	}
	if n := calls.Load(); n != 1 {
		t.Errorf("provider calls = %d, want 1", n)
	}
	if n := countRows(t, conn, `SELECT count(*) FROM gateway.budget_reservations WHERE workspace_id = $1`, d.workspace); n != reservations {
		t.Errorf("reservations = %d, want %d: a replay reserves nothing", n, reservations)
	}
	if n := countRows(t, conn, `SELECT count(*) FROM gateway.llm_usage_events WHERE workspace_id = $1`, d.workspace); n != 1 {
		t.Errorf("usage rows = %d, want 1: only the first call, and no row for the refusal or the replay", n)
	}
}

// Two concurrent calls with one key make one provider call, on the real store.
func TestGenerateConcurrentOnStore(t *testing.T) {
	db, conn := openGenerationDB(t)
	entered, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	stub := &stubChat{fn: func(context.Context, provider.ChatRequest) (provider.ChatResult, error) {
		if calls.Add(1) == 1 {
			close(entered)
		}
		<-release
		return provider.ChatResult{Content: "slow", FinishReason: provider.FinishStop}, nil
	}}
	route := provider.Route{Entry: localEntry(), Adapter: stub}
	h := chatChain(internalapi.NewChat(fixedChatConfig(route, route, 10*time.Second), db, &fakeObserver{},
		slog.New(slog.DiscardHandler)).WithGenerations(db))
	d := newDBRequest()

	done := make(chan int)
	go func() { done <- serve(h, d.request(t, internalChatBody("generate", ""))).Code }()
	<-entered
	rr := serve(h, d.request(t, internalChatBody("generate", "")))
	assertAPIError(t, rr, http.StatusConflict, apierror.TypeInvalidRequest, apierror.CodeRequestInProgress, true, "")
	if got := rr.Header().Get("Retry-After"); got != "5" {
		t.Errorf("Retry-After = %q, want 5", got)
	}
	close(release)
	if code := <-done; code != http.StatusOK {
		t.Errorf("first status = %d, want 200", code)
	}
	if n := calls.Load(); n != 1 {
		t.Errorf("provider calls = %d, want 1", n)
	}
	if n := countRows(t, conn, `SELECT count(*) FROM gateway.llm_usage_events WHERE workspace_id = $1`, d.workspace); n != 1 {
		t.Errorf("usage rows = %d, want 1", n)
	}
}

// Acceptance 7: a client that disconnects during a keyed call leaves a completed record, on
// the real store.
func TestGenerateDisconnectLeavesCompletedRecord(t *testing.T) {
	db, conn := openGenerationDB(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stub := &stubChat{fn: func(_ context.Context, req provider.ChatRequest) (provider.ChatResult, error) {
		cancel()
		return provider.ChatResult{Content: "kept", Model: req.Model, FinishReason: provider.FinishStop}, nil
	}}
	route := provider.Route{Entry: localEntry(), Adapter: stub}
	h := chatChain(internalapi.NewChat(fixedChatConfig(route, route, 10*time.Second), db, &fakeObserver{},
		slog.New(slog.DiscardHandler)).WithGenerations(db))
	d := newDBRequest()

	req := d.request(t, internalChatBody("generate", "")).WithContext(ctx)
	if rr := serve(h, req); rr.Body.Len() != 0 {
		t.Errorf("body = %q, want nothing for a client that left", rr.Body)
	}
	if n := countRows(t, conn, `SELECT count(*) FROM gateway.generation_requests WHERE workspace_id = $1 AND state = 'completed'`,
		d.workspace); n != 1 {
		t.Errorf("completed records = %d, want 1", n)
	}
	if n := countRows(t, conn, `SELECT count(*) FROM gateway.llm_usage_events WHERE workspace_id = $1`, d.workspace); n != 1 {
		t.Errorf("usage rows = %d, want 1", n)
	}
	if got := decodeReply(t, serve(h, d.request(t, internalChatBody("generate", "")))); !got.Replayed || got.Content != "kept" {
		t.Errorf("retry = %+v, want the replay", got)
	}
}
