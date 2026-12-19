package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"math"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/apikey"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/catalog"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/pii"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/store"
)

// The DB tests need PostgreSQL with the gateway migrations (scripts/test-db.sh). They
// connect as gateway_service and skip without GATEWAY_TEST_DATABASE_URL. Every test uses
// a fresh workspace, so they are independent and safe to rerun on a non-empty database.

func testDSN(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv("GATEWAY_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("GATEWAY_TEST_DATABASE_URL is not set")
	}
	return dsn
}

func openStore(t *testing.T) *store.Store {
	t.Helper()
	db, err := store.Open(t.Context(), testDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	return db
}

// rawConn is a plain connection for the SQL checks the store has no method for.
func rawConn(t *testing.T) *pgx.Conn {
	t.Helper()
	conn, err := pgx.Connect(t.Context(), testDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(context.WithoutCancel(t.Context())) })
	return conn
}

type issued struct {
	workspaceID, appID, keyID uuid.UUID
	key, prefix               string
	hash                      []byte
}

func issueKey(t *testing.T, db *store.Store) issued {
	t.Helper()
	return issueKeyMode(t, db, pii.ModeRedact)
}

// issueKeyMode is issueKey for an application with the given pii_mode.
func issueKeyMode(t *testing.T, db *store.Store, mode pii.Mode) issued {
	t.Helper()
	ctx := t.Context()
	k := issued{workspaceID: uuid.Must(uuid.NewV7())}
	var err error
	if k.appID, err = db.CreateApplication(ctx, k.workspaceID, "store-test", mode, catalog.Policy{}); err != nil {
		t.Fatal(err)
	}
	k.key, k.prefix, k.hash = apikey.Generate()
	if k.keyID, err = db.CreateKey(ctx, k.appID, k.prefix, k.hash); err != nil {
		t.Fatal(err)
	}
	return k
}

func TestOpenInvalidDSN(t *testing.T) {
	_, err := store.Open(t.Context(), "postgres://u:secretpw@h:bad-port/db")
	if err == nil {
		t.Fatal("Open accepted an invalid DSN")
	}
	if store.ParseDSN("postgres://u:secretpw@h:bad-port/db") == nil {
		t.Error("ParseDSN accepted an invalid DSN")
	}
	if err := store.ParseDSN("postgres://gateway_service@postgres:5432/llm_gateway?sslmode=disable"); err != nil {
		t.Errorf("ParseDSN(valid) = %v", err)
	}
}

func TestLookupKey(t *testing.T) {
	db := openStore(t)
	k := issueKey(t, db)

	p, err := db.LookupKey(t.Context(), apikey.Hash(k.key))
	if err != nil {
		t.Fatalf("LookupKey = %v", err)
	}
	want := store.Principal{
		KeyID: k.keyID, ApplicationID: k.appID, WorkspaceID: k.workspaceID, PIIMode: pii.ModeRedact,
	}
	if !reflect.DeepEqual(p, want) {
		t.Errorf("LookupKey = %+v, want %+v", p, want)
	}
}

func TestLookupKeyNotFound(t *testing.T) {
	db := openStore(t)
	conn := rawConn(t)
	ctx := t.Context()

	cases := map[string]func(t *testing.T) []byte{
		"unknown hash": func(*testing.T) []byte {
			unknown, _, _ := apikey.Generate()
			return apikey.Hash(unknown)
		},
		"revoked key": func(t *testing.T) []byte {
			k := issueKey(t, db)
			if _, err := conn.Exec(ctx, `UPDATE gateway.api_keys SET revoked_at = now() WHERE id = $1`, k.keyID); err != nil {
				t.Fatal(err)
			}
			return k.hash
		},
		"disabled application": func(t *testing.T) []byte {
			k := issueKey(t, db)
			if _, err := conn.Exec(ctx, `UPDATE gateway.applications SET disabled_at = now() WHERE id = $1`, k.appID); err != nil {
				t.Fatal(err)
			}
			return k.hash
		},
		"hash of the display prefix": func(t *testing.T) []byte {
			return apikey.Hash(issueKey(t, db).prefix)
		},
		"empty hash": func(*testing.T) []byte { return []byte{} },
	}
	for name, hashOf := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := db.LookupKey(ctx, hashOf(t))
			if !errors.Is(err, store.ErrKeyNotFound) {
				t.Errorf("LookupKey = %v, want ErrKeyNotFound", err)
			}
		})
	}
}

// Only the hash and the display prefix are stored (spec §8.1).
func TestKeyNotStoredInPlain(t *testing.T) {
	db := openStore(t)
	conn := rawConn(t)
	k := issueKey(t, db)

	var row, prefix string
	var hash []byte
	err := conn.QueryRow(t.Context(),
		`SELECT row_to_json(k)::text, k.key_prefix, k.key_hash FROM gateway.api_keys k WHERE k.id = $1`,
		k.keyID).Scan(&row, &prefix, &hash)
	if err != nil {
		t.Fatal(err)
	}
	// The key body is checked too: only its first 8 characters may appear (the prefix).
	body := strings.TrimPrefix(k.key, apikey.Prefix)
	if strings.Contains(row, k.key) || strings.Contains(row, body) || strings.Contains(row, body[:16]) {
		t.Errorf("api_keys row contains the plain key: %s", row)
	}
	if prefix != k.key[:apikey.DisplayLen] {
		t.Errorf("key_prefix = %q, want %q", prefix, k.key[:apikey.DisplayLen])
	}
	if string(hash) != string(apikey.Hash(k.key)) {
		t.Errorf("key_hash = %x, want %x", hash, apikey.Hash(k.key))
	}
}

func TestCreateKeyErrors(t *testing.T) {
	db := openStore(t)
	k := issueKey(t, db)
	ctx := t.Context()

	cases := map[string]struct {
		appID uuid.UUID
		hash  []byte
	}{
		"duplicate hash":      {appID: k.appID, hash: k.hash},
		"unknown application": {appID: uuid.Must(uuid.NewV7()), hash: apikey.Hash(uuid.NewString())},
		"short hash":          {appID: k.appID, hash: []byte("short")},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := db.CreateKey(ctx, tc.appID, "lgw_test0000", tc.hash); err == nil {
				t.Error("CreateKey = nil, want an error")
			}
		})
	}
}

type usageRow struct {
	workspaceID   uuid.UUID
	applicationID uuid.NullUUID
	requestID     string
	operation     string
	provider      string
	model         string
	attempt       int16
	latencyMs     int32
	outcome       string
	errorCode     *string
}

func TestInsertUsageEvent(t *testing.T) {
	db := openStore(t)
	conn := rawConn(t)
	k := issueKey(t, db)
	ctx := t.Context()

	cases := map[string]store.UsageEvent{
		"success with application": {
			WorkspaceID:   k.workspaceID,
			ApplicationID: uuid.NullUUID{UUID: k.appID, Valid: true},
			RequestID:     "0193a1f0-9d12-7c33-a1b2-6f8e9d0c1b2a",
			Operation:     "chat.completions",
			Provider:      "ollama",
			Model:         "qwen3.5:4b",
			Attempt:       1,
			LatencyMs:     1234,
			Outcome:       store.OutcomeSuccess,
		},
		"internal call without application": {
			WorkspaceID: uuid.Must(uuid.NewV7()),
			RequestID:   "01ARZ3NDEKTSV4RRFFQ69G5FAV",
			Operation:   "chat.completions",
			Provider:    "mock",
			Model:       "echo",
			Attempt:     1,
			LatencyMs:   0,
			Outcome:     store.OutcomeSuccess,
		},
		"error with code": {
			WorkspaceID:   k.workspaceID,
			ApplicationID: uuid.NullUUID{UUID: k.appID, Valid: true},
			RequestID:     "0193a1f0-9d12-7c33-a1b2-6f8e9d0c1b2b",
			Operation:     "chat.completions",
			Provider:      "ollama",
			Model:         "qwen3.5:4b",
			Attempt:       2,
			LatencyMs:     30000,
			Outcome:       store.OutcomeError,
			ErrorCode:     "provider_timeout",
		},
		"cancelled with code": {
			WorkspaceID: k.workspaceID,
			RequestID:   "0193a1f0-9d12-7c33-a1b2-6f8e9d0c1b2c",
			Operation:   "chat.completions",
			Provider:    "ollama",
			Model:       "qwen3.5:4b",
			Attempt:     1,
			LatencyMs:   5,
			Outcome:     store.OutcomeCancelled,
			ErrorCode:   "client_cancelled",
		},
	}
	for name, e := range cases {
		t.Run(name, func(t *testing.T) {
			id, err := db.InsertUsageEvent(ctx, e)
			if err != nil {
				t.Fatalf("InsertUsageEvent = %v", err)
			}
			var r usageRow
			err = conn.QueryRow(ctx, `
				SELECT workspace_id, application_id, request_id, operation, provider, model,
				       attempt, latency_ms, outcome, error_code
				FROM gateway.llm_usage_events WHERE id = $1`, id).Scan(
				&r.workspaceID, &r.applicationID, &r.requestID, &r.operation, &r.provider, &r.model,
				&r.attempt, &r.latencyMs, &r.outcome, &r.errorCode)
			if err != nil {
				t.Fatal(err)
			}
			if r.workspaceID != e.WorkspaceID || r.applicationID != e.ApplicationID ||
				r.requestID != e.RequestID || r.operation != e.Operation || r.provider != e.Provider ||
				r.model != e.Model || r.attempt != e.Attempt || r.latencyMs != e.LatencyMs ||
				r.outcome != e.Outcome {
				t.Errorf("row = %+v, want %+v", r, e)
			}
			switch {
			case e.ErrorCode == "" && r.errorCode != nil:
				t.Errorf("error_code = %q, want NULL", *r.errorCode)
			case e.ErrorCode != "" && (r.errorCode == nil || *r.errorCode != e.ErrorCode):
				t.Errorf("error_code = %v, want %q", r.errorCode, e.ErrorCode)
			}
		})
	}
}

// The table CHECKs reject inconsistent rows (migration 000002).
func TestInsertUsageEventRejected(t *testing.T) {
	db := openStore(t)
	ctx := t.Context()
	valid := store.UsageEvent{
		WorkspaceID: uuid.Must(uuid.NewV7()),
		RequestID:   "0193a1f0-9d12-7c33-a1b2-6f8e9d0c1b2a",
		Operation:   "chat.completions",
		Provider:    "mock",
		Model:       "echo",
		Attempt:     1,
		LatencyMs:   1,
		Outcome:     store.OutcomeSuccess,
	}
	cases := map[string]func(e *store.UsageEvent){
		"error without code":     func(e *store.UsageEvent) { e.Outcome = store.OutcomeError },
		"cancelled without code": func(e *store.UsageEvent) { e.Outcome = store.OutcomeCancelled },
		"success with code":      func(e *store.UsageEvent) { e.ErrorCode = "provider_error" },
		"unknown outcome":        func(e *store.UsageEvent) { e.Outcome = "timeout"; e.ErrorCode = "x" },
		"attempt zero":           func(e *store.UsageEvent) { e.Attempt = 0 },
		"negative latency":       func(e *store.UsageEvent) { e.LatencyMs = -1 },
		"unknown application": func(e *store.UsageEvent) {
			e.ApplicationID = uuid.NullUUID{UUID: uuid.Must(uuid.NewV7()), Valid: true}
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			e := valid
			mutate(&e)
			_, err := db.InsertUsageEvent(ctx, e)
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) {
				t.Fatalf("InsertUsageEvent = %v, want a PostgreSQL constraint error", err)
			}
			// 23514 check_violation, 23503 foreign_key_violation.
			if pgErr.Code != "23514" && pgErr.Code != "23503" {
				t.Errorf("SQLSTATE = %s (%s), want a constraint violation", pgErr.Code, pgErr.Message)
			}
		})
	}
}

// An application inserted without a pii_mode gets redact, so a row created by older code
// or by hand never sends raw personal data to a cloud model (migration 000003).
func TestApplicationPIIModeDefault(t *testing.T) {
	db := openStore(t)
	conn := rawConn(t)
	ctx := t.Context()

	appID, workspaceID := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
	if _, err := conn.Exec(ctx,
		`INSERT INTO gateway.applications (id, workspace_id, name) VALUES ($1, $2, $3)`,
		appID, workspaceID, "store-test-default",
	); err != nil {
		t.Fatal(err)
	}
	var mode string
	if err := conn.QueryRow(ctx, `SELECT pii_mode FROM gateway.applications WHERE id = $1`, appID).Scan(&mode); err != nil {
		t.Fatal(err)
	}
	if mode != string(pii.ModeRedact) {
		t.Errorf("pii_mode = %q, want the default redact", mode)
	}

	key, prefix, hash := apikey.Generate()
	if _, err := db.CreateKey(ctx, appID, prefix, hash); err != nil {
		t.Fatal(err)
	}
	p, err := db.LookupKey(ctx, apikey.Hash(key))
	if err != nil {
		t.Fatalf("LookupKey = %v", err)
	}
	if p.PIIMode != pii.ModeRedact {
		t.Errorf("LookupKey PIIMode = %q, want redact", p.PIIMode)
	}
}

// LookupKey returns the pii_mode the application was created with.
func TestLookupKeyPIIMode(t *testing.T) {
	db := openStore(t)
	for _, mode := range []pii.Mode{pii.ModeOff, pii.ModeRedact, pii.ModeBlock} {
		t.Run(string(mode), func(t *testing.T) {
			k := issueKeyMode(t, db, mode)
			p, err := db.LookupKey(t.Context(), apikey.Hash(k.key))
			if err != nil {
				t.Fatalf("LookupKey = %v", err)
			}
			if p.PIIMode != mode || p.ApplicationID != k.appID {
				t.Errorf("LookupKey = %+v, want application %v with pii_mode %q", p, k.appID, mode)
			}
		})
	}
}

// The column CHECK allows only off, redact and block, through the store and by hand.
func TestPIIModeRejected(t *testing.T) {
	db := openStore(t)
	conn := rawConn(t)
	ctx := t.Context()
	k := issueKey(t, db)

	cases := map[string]func() error{
		"CreateApplication unknown mode": func() error {
			_, err := db.CreateApplication(ctx, uuid.Must(uuid.NewV7()), "store-test", pii.Mode("strict"), catalog.Policy{})
			return err
		},
		"CreateApplication empty mode": func() error {
			_, err := db.CreateApplication(ctx, uuid.Must(uuid.NewV7()), "store-test", pii.Mode(""), catalog.Policy{})
			return err
		},
		"CreateApplication upper case": func() error {
			_, err := db.CreateApplication(ctx, uuid.Must(uuid.NewV7()), "store-test", pii.Mode("REDACT"), catalog.Policy{})
			return err
		},
		"UPDATE to unknown mode": func() error {
			_, err := conn.Exec(ctx, `UPDATE gateway.applications SET pii_mode = 'strict' WHERE id = $1`, k.appID)
			return err
		},
		"UPDATE to NULL": func() error {
			_, err := conn.Exec(ctx, `UPDATE gateway.applications SET pii_mode = NULL WHERE id = $1`, k.appID)
			return err
		},
	}
	for name, run := range cases {
		t.Run(name, func(t *testing.T) {
			var pgErr *pgconn.PgError
			if err := run(); !errors.As(err, &pgErr) {
				t.Fatalf("err = %v, want a PostgreSQL constraint error", err)
			}
			// 23514 check_violation, 23502 not_null_violation.
			if pgErr.Code != "23514" && pgErr.Code != "23502" {
				t.Errorf("SQLSTATE = %s (%s), want a constraint violation", pgErr.Code, pgErr.Message)
			}
		})
	}
	// The failed updates left the application as it was.
	p, err := db.LookupKey(ctx, apikey.Hash(k.key))
	if err != nil || p.PIIMode != pii.ModeRedact {
		t.Errorf("LookupKey = %+v, %v; want pii_mode redact", p, err)
	}
}

// pii_redactions is NULL when redaction did not apply, {} when it found nothing, and the
// counts by type otherwise (ADR-016).
func TestInsertUsageEventPIIRedactions(t *testing.T) {
	db := openStore(t)
	conn := rawConn(t)
	k := issueKey(t, db)
	ctx := t.Context()

	cases := map[string]struct {
		counts pii.Counts
		want   map[string]int // nil means SQL NULL
	}{
		"nil is NULL": {counts: nil, want: nil},
		"empty is {}": {counts: pii.Counts{}, want: map[string]int{}},
		"one type":    {counts: pii.Counts{pii.TypeEmail: 2}, want: map[string]int{"email": 2}},
		"several types": {
			counts: pii.Counts{pii.TypeEmail: 1, pii.TypePhone: 2, pii.TypeCard: 3, pii.TypeIBAN: 4},
			want:   map[string]int{"email": 1, "phone": 2, "card": 3, "iban": 4},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			id, err := db.InsertUsageEvent(ctx, store.UsageEvent{
				WorkspaceID:   k.workspaceID,
				ApplicationID: uuid.NullUUID{UUID: k.appID, Valid: true},
				RequestID:     "0193a1f0-9d12-7c33-a1b2-6f8e9d0c1b2d",
				Operation:     "chat.completions",
				Provider:      "mock",
				Model:         "echo",
				Attempt:       1,
				LatencyMs:     1,
				Outcome:       store.OutcomeSuccess,
				PIIRedactions: tc.counts,
			})
			if err != nil {
				t.Fatalf("InsertUsageEvent = %v", err)
			}
			var (
				raw  *string
				kind *string
			)
			if err := conn.QueryRow(ctx,
				`SELECT pii_redactions::text, jsonb_typeof(pii_redactions) FROM gateway.llm_usage_events WHERE id = $1`,
				id).Scan(&raw, &kind); err != nil {
				t.Fatal(err)
			}
			if tc.want == nil {
				if raw != nil {
					t.Errorf("pii_redactions = %s, want NULL", *raw)
				}
				return
			}
			if raw == nil || kind == nil || *kind != "object" {
				t.Fatalf("pii_redactions = %v (type %v), want a JSON object", raw, kind)
			}
			var got map[string]int
			if err := json.Unmarshal([]byte(*raw), &got); err != nil {
				t.Fatalf("pii_redactions %q: %v", *raw, err)
			}
			if !maps.Equal(got, tc.want) {
				t.Errorf("pii_redactions = %v, want %v", got, tc.want)
			}
		})
	}
}

// Token counts fit the integer columns: clamped to [0, MaxInt32], never wrapped. Needs no
// database.
func TestClampTokens(t *testing.T) {
	cases := map[int]int32{
		-5:                0,
		0:                 0,
		42:                42,
		math.MaxInt32:     math.MaxInt32,
		math.MaxInt32 + 1: math.MaxInt32,
		math.MaxInt:       math.MaxInt32,
		math.MinInt:       0,
	}
	for in, want := range cases {
		if got := store.ClampTokens(in); got != want {
			t.Errorf("ClampTokens(%d) = %d, want %d", in, got, want)
		}
	}
}

// tokenRow is what migration 000006 added to gateway.llm_usage_events.
type tokenRow struct {
	input, output, cacheWrite, cacheRead int32
	source                               string
}

func readTokens(t *testing.T, conn *pgx.Conn, id uuid.UUID) tokenRow {
	t.Helper()
	var r tokenRow
	if err := conn.QueryRow(t.Context(), `
		SELECT input_tokens, output_tokens, cache_write_tokens, cache_read_tokens, usage_source
		FROM gateway.llm_usage_events WHERE id = $1`, id).Scan(
		&r.input, &r.output, &r.cacheWrite, &r.cacheRead, &r.source); err != nil {
		t.Fatal(err)
	}
	return r
}

// tokenEvent is a valid usage row for the token tests. Its provider has no price row, so the
// row's cost is NULL: with a priced model (anthropic/claude-opus-5-5 since LGW-59) a negative
// token count gives a negative estimated_cost_usd, and that CHECK fires before the token one.
func tokenEvent() store.UsageEvent {
	return store.UsageEvent{
		WorkspaceID: uuid.Must(uuid.NewV7()),
		RequestID:   "0193a1f0-9d12-7c33-a1b2-6f8e9d0c1b2e",
		Operation:   "chat.completions",
		Provider:    uniq("noprice"),
		Model:       "m",
		Attempt:     1,
		LatencyMs:   1,
		Outcome:     store.OutcomeSuccess,
	}
}

// LGW-56: the store writes the four counts and the source as given, each in its own
// column (cache tokens are not added to input_tokens); an empty source is stored as unknown.
func TestInsertUsageEventTokens(t *testing.T) {
	db := openStore(t)
	conn := rawConn(t)
	cases := map[string]struct {
		input, output, cacheWrite, cacheRead int32
		source                               string
		want                                 tokenRow
	}{
		"provider counts with cache": {11, 13, 5, 7, "provider", tokenRow{11, 13, 5, 7, "provider"}},
		"estimated":                  {7, 7, 0, 0, "estimated", tokenRow{7, 7, 0, 0, "estimated"}},
		"empty source is unknown":    {0, 0, 0, 0, "", tokenRow{0, 0, 0, 0, "unknown"}},
		"explicit unknown":           {0, 0, 0, 0, store.UsageSourceUnknown, tokenRow{0, 0, 0, 0, "unknown"}},
		"int32 limit": {
			math.MaxInt32, math.MaxInt32, math.MaxInt32, math.MaxInt32, "provider",
			tokenRow{math.MaxInt32, math.MaxInt32, math.MaxInt32, math.MaxInt32, "provider"},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			e := tokenEvent()
			e.InputTokens, e.OutputTokens, e.CacheWriteTokens, e.CacheReadTokens = tc.input, tc.output, tc.cacheWrite, tc.cacheRead
			e.UsageSource = tc.source
			id, err := db.InsertUsageEvent(t.Context(), e)
			if err != nil {
				t.Fatalf("InsertUsageEvent = %v", err)
			}
			if got := readTokens(t, conn, id); got != tc.want {
				t.Errorf("token columns = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// A row written without the new columns (older code, or by hand) gets zeros and unknown:
// "not reported", never a count (ADR-013).
func TestUsageTokenColumnDefaults(t *testing.T) {
	conn := rawConn(t)
	id := uuid.Must(uuid.NewV7())
	if _, err := conn.Exec(t.Context(), `
		INSERT INTO gateway.llm_usage_events
			(id, workspace_id, request_id, operation, provider, model, attempt, latency_ms, outcome)
		VALUES ($1, $2, 'req-defaults', 'chat.completions', 'ollama', 'qwen3.5:4b', 1, 1, 'success')`,
		id, uuid.Must(uuid.NewV7())); err != nil {
		t.Fatal(err)
	}
	if got, want := readTokens(t, conn, id), (tokenRow{0, 0, 0, 0, "unknown"}); got != want {
		t.Errorf("token columns = %+v, want the defaults %+v", got, want)
	}
}

// Each named CHECK of migration 000006 rejects its bad value.
func TestUsageTokenColumnsRejected(t *testing.T) {
	db := openStore(t)
	cases := map[string]struct {
		mutate     func(e *store.UsageEvent)
		constraint string
	}{
		"negative input_tokens": {
			func(e *store.UsageEvent) { e.InputTokens = -1 }, "llm_usage_events_input_tokens_check",
		},
		"negative output_tokens": {
			func(e *store.UsageEvent) { e.OutputTokens = -1 }, "llm_usage_events_output_tokens_check",
		},
		"negative cache_write_tokens": {
			func(e *store.UsageEvent) { e.CacheWriteTokens = -1 }, "llm_usage_events_cache_write_tokens_check",
		},
		"negative cache_read_tokens": {
			func(e *store.UsageEvent) { e.CacheReadTokens = -1 }, "llm_usage_events_cache_read_tokens_check",
		},
		"unknown usage_source": {
			func(e *store.UsageEvent) { e.UsageSource = "guessed" }, "llm_usage_events_usage_source_check",
		},
		"upper-case usage_source": {
			func(e *store.UsageEvent) { e.UsageSource = "Provider" }, "llm_usage_events_usage_source_check",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			e := tokenEvent()
			tc.mutate(&e)
			_, err := db.InsertUsageEvent(t.Context(), e)
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) {
				t.Fatalf("InsertUsageEvent = %v, want a PostgreSQL constraint error", err)
			}
			// 23514 check_violation.
			if pgErr.Code != "23514" || pgErr.ConstraintName != tc.constraint {
				t.Errorf("SQLSTATE %s, constraint %q (%s); want 23514 on %s",
					pgErr.Code, pgErr.ConstraintName, pgErr.Message, tc.constraint)
			}
		})
	}
}
