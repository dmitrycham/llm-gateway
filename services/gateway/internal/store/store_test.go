package store_test

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/apikey"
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
	ctx := t.Context()
	k := issued{workspaceID: uuid.Must(uuid.NewV7())}
	var err error
	if k.appID, err = db.CreateApplication(ctx, k.workspaceID, "store-test"); err != nil {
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
	want := store.Principal{KeyID: k.keyID, ApplicationID: k.appID, WorkspaceID: k.workspaceID}
	if p != want {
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
