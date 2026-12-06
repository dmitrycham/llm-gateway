package store_test

import (
	"context"
	"crypto/sha256"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/pii"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/store"
)

// The gateway.audit_events tests (LGW-31). Each one uses fresh request IDs, so the rows of
// earlier runs, which nobody can delete, never get in the way.

// SQLSTATEs the tests expect.
const (
	sqlstateCheck            = "23514" // check_violation
	sqlstateForeignKey       = "23503" // foreign_key_violation
	sqlstateRestrict         = "23001" // restrict_violation, raised by the append-only trigger
	sqlstateInsufficientPriv = "42501" // insufficient_privilege
)

// migratorConn connects as migrator, the owner of the gateway schema. The URL has no
// password: PGPASSWORD holds the gateway_service one, so the migrator password comes from
// its own variable (scripts/test-db.sh). Without GATEWAY_TEST_DATABASE_URL the test skips
// like every DB test; with it, a missing migrator variable fails the test, so a DB run
// cannot pass without checking the owner.
func migratorConn(t *testing.T) *pgx.Conn {
	t.Helper()
	testDSN(t)
	dsn := os.Getenv("GATEWAY_TEST_MIGRATOR_DATABASE_URL")
	password := os.Getenv("GATEWAY_TEST_MIGRATOR_PASSWORD")
	if dsn == "" || password == "" {
		t.Fatal("GATEWAY_TEST_DATABASE_URL is set, but GATEWAY_TEST_MIGRATOR_DATABASE_URL or " +
			"GATEWAY_TEST_MIGRATOR_PASSWORD is not (scripts/test-db.sh sets all three)")
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse GATEWAY_TEST_MIGRATOR_DATABASE_URL: %v", err)
	}
	cfg.Password = password
	conn, err := pgx.ConnectConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(context.WithoutCancel(t.Context())) })
	return conn
}

func promptSHA(s string) []byte {
	sum := sha256.Sum256([]byte(s))
	return sum[:]
}

// attemptEvents are a valid usage row and audit event of one successful attempt.
func attemptEvents(k issued, requestID string) (store.UsageEvent, store.AuditEvent) {
	app := uuid.NullUUID{UUID: k.appID, Valid: true}
	u := store.UsageEvent{
		WorkspaceID: k.workspaceID, ApplicationID: app, RequestID: requestID, Operation: "chat.completions",
		Provider: "ollama", Model: "qwen3.5:4b", Attempt: 1, LatencyMs: 12, Outcome: store.OutcomeSuccess,
	}
	a := store.AuditEvent{
		WorkspaceID: k.workspaceID, ApplicationID: app, RequestID: requestID, Operation: "chat.completions",
		ModelAlias: "default-chat", Locality: "local", Provider: "ollama", Model: "qwen3.5:4b", Attempt: 1,
		PIIMode: pii.ModeRedact, Outcome: store.OutcomeSuccess, PromptSHA256: promptSHA(requestID),
	}
	return u, a
}

// auditRow is a gateway.audit_events row without its id and created_at.
type auditRow struct {
	workspaceID   uuid.UUID
	applicationID uuid.NullUUID
	requestID     string
	operation     string
	modelAlias    string
	locality      string
	provider      string
	model         string
	attempt       *int16
	piiMode       string
	outcome       string
	errorCode     *string
	promptSHA256  []byte
}

// rowOf is the row an audit event must become.
func rowOf(a store.AuditEvent) auditRow {
	r := auditRow{
		workspaceID: a.WorkspaceID, applicationID: a.ApplicationID, requestID: a.RequestID, operation: a.Operation,
		modelAlias: a.ModelAlias, locality: a.Locality, provider: a.Provider, model: a.Model,
		piiMode: string(a.PIIMode), outcome: a.Outcome, promptSHA256: a.PromptSHA256,
	}
	if a.Attempt != 0 {
		r.attempt = &a.Attempt
	}
	if a.ErrorCode != "" {
		r.errorCode = &a.ErrorCode
	}
	return r
}

// auditRows reads the audit rows of a request. Every row must have a UUIDv7 id and a
// created_at of about now.
func auditRows(t *testing.T, conn *pgx.Conn, requestID string) []auditRow {
	t.Helper()
	rows, err := conn.Query(t.Context(), `
		SELECT id, created_at, workspace_id, application_id, request_id, operation, model_alias, locality,
		       provider, model, attempt, pii_mode, outcome, error_code, prompt_sha256
		FROM gateway.audit_events WHERE request_id = $1 ORDER BY id`, requestID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []auditRow
	for rows.Next() {
		var (
			r       auditRow
			id      uuid.UUID
			created time.Time
		)
		if err := rows.Scan(&id, &created, &r.workspaceID, &r.applicationID, &r.requestID, &r.operation,
			&r.modelAlias, &r.locality, &r.provider, &r.model, &r.attempt, &r.piiMode, &r.outcome, &r.errorCode,
			&r.promptSHA256); err != nil {
			t.Fatal(err)
		}
		if id.Version() != 7 {
			t.Errorf("id = %v, want a UUIDv7", id)
		}
		if d := time.Since(created); d < -time.Minute || d > time.Hour {
			t.Errorf("created_at = %v, want about now", created)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// usageCount is the number of usage rows of a request.
func usageCount(t *testing.T, conn *pgx.Conn, requestID string) int {
	t.Helper()
	var n int
	if err := conn.QueryRow(t.Context(),
		`SELECT count(*) FROM gateway.llm_usage_events WHERE request_id = $1`, requestID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// wantSQLState checks that err is a PostgreSQL error with the given SQLSTATE and returns
// its message.
func wantSQLState(t *testing.T, err error, code string) string {
	t.Helper()
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		t.Fatalf("err = %v, want a PostgreSQL error %s", err, code)
	}
	if pgErr.Code != code {
		t.Errorf("SQLSTATE = %s (%s), want %s", pgErr.Code, pgErr.Message, code)
	}
	return pgErr.Message
}

// RecordAttempt writes exactly one usage row and one audit row, and every audit field
// comes back as it was written.
func TestRecordAttempt(t *testing.T) {
	db := openStore(t)
	conn := rawConn(t)
	ctx := t.Context()

	cases := map[string]func(u *store.UsageEvent, a *store.AuditEvent){
		"success, local": func(*store.UsageEvent, *store.AuditEvent) {},
		"success, cloud with redactions": func(u *store.UsageEvent, a *store.AuditEvent) {
			u.PIIRedactions = pii.Counts{pii.TypeEmail: 1}
			a.Locality, a.ModelAlias, a.Provider, a.Model = "cloud", "mock-cloud", "mock", "echo"
			u.Provider, u.Model = "mock", "echo"
		},
		"error with code, mode off": func(u *store.UsageEvent, a *store.AuditEvent) {
			u.Outcome, u.ErrorCode = store.OutcomeError, "provider_error"
			a.Outcome, a.ErrorCode, a.PIIMode = store.OutcomeError, "provider_error", pii.ModeOff
		},
		"cancelled, mode block, second attempt": func(u *store.UsageEvent, a *store.AuditEvent) {
			u.Outcome, u.ErrorCode, u.Attempt = store.OutcomeCancelled, "cancelled", 2
			a.Outcome, a.ErrorCode, a.Attempt, a.PIIMode = store.OutcomeCancelled, "cancelled", 2, pii.ModeBlock
		},
		"internal call without application": func(u *store.UsageEvent, a *store.AuditEvent) {
			u.ApplicationID = uuid.NullUUID{}
			a.ApplicationID = uuid.NullUUID{}
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			k := issueKey(t, db)
			rid := uuid.NewString()
			u, a := attemptEvents(k, rid)
			mutate(&u, &a)
			if err := db.RecordAttempt(ctx, u, a); err != nil {
				t.Fatalf("RecordAttempt = %v", err)
			}

			if n := usageCount(t, conn, rid); n != 1 {
				t.Errorf("usage rows = %d, want 1", n)
			}
			var (
				outcome   string
				errorCode *string
				appID     uuid.NullUUID
			)
			if err := conn.QueryRow(ctx,
				`SELECT outcome, error_code, application_id FROM gateway.llm_usage_events WHERE request_id = $1`, rid,
			).Scan(&outcome, &errorCode, &appID); err != nil {
				t.Fatal(err)
			}
			if outcome != u.Outcome || (errorCode == nil) != (u.ErrorCode == "") || appID != u.ApplicationID {
				t.Errorf("usage row: outcome %q, error_code %v, application %v; want %+v", outcome, errorCode, appID, u)
			}

			got := auditRows(t, conn, rid)
			if len(got) != 1 {
				t.Fatalf("audit rows = %+v, want exactly one", got)
			}
			if want := rowOf(a); !reflect.DeepEqual(got[0], want) {
				t.Errorf("audit row = %+v,\nwant %+v", got[0], want)
			}
			if !a.ApplicationID.Valid && got[0].applicationID.Valid {
				t.Errorf("application_id = %v, want NULL", got[0].applicationID)
			}
		})
	}
}

// RecordAttempt is one transaction: when either insert fails, neither row is left.
func TestRecordAttemptAtomic(t *testing.T) {
	db := openStore(t)
	conn := rawConn(t)
	ctx := t.Context()

	cases := map[string]struct {
		mutate func(u *store.UsageEvent, a *store.AuditEvent)
		code   string
	}{
		"audit hash of 31 bytes": {
			mutate: func(_ *store.UsageEvent, a *store.AuditEvent) { a.PromptSHA256 = a.PromptSHA256[:31] },
			code:   sqlstateCheck,
		},
		"audit unknown locality": {
			mutate: func(_ *store.UsageEvent, a *store.AuditEvent) { a.Locality = "edge" },
			code:   sqlstateCheck,
		},
		"audit unknown application": {
			mutate: func(_ *store.UsageEvent, a *store.AuditEvent) {
				a.ApplicationID = uuid.NullUUID{UUID: uuid.Must(uuid.NewV7()), Valid: true}
			},
			code: sqlstateForeignKey,
		},
		// The usage insert runs first; its failure must not leave the audit row either.
		"usage success with code": {
			mutate: func(u *store.UsageEvent, _ *store.AuditEvent) { u.ErrorCode = "provider_error" },
			code:   sqlstateCheck,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			k := issueKey(t, db)
			rid := uuid.NewString()
			u, a := attemptEvents(k, rid)
			tc.mutate(&u, &a)
			err := db.RecordAttempt(ctx, u, a)
			wantSQLState(t, err, tc.code)
			if err != nil && !strings.Contains(err.Error(), "store: record attempt") {
				t.Errorf("err = %v, want it wrapped as store: record attempt", err)
			}
			if n := usageCount(t, conn, rid); n != 0 {
				t.Errorf("usage rows = %d, want 0", n)
			}
			if got := auditRows(t, conn, rid); len(got) != 0 {
				t.Errorf("audit rows = %+v, want none", got)
			}
		})
	}
}

// A blocked request has an audit row with no attempt and no hash, and no usage row.
func TestInsertAuditEventBlocked(t *testing.T) {
	db := openStore(t)
	conn := rawConn(t)
	ctx := t.Context()
	k := issueKeyMode(t, db, pii.ModeBlock)
	rid := uuid.NewString()

	a := store.AuditEvent{
		WorkspaceID: k.workspaceID, ApplicationID: uuid.NullUUID{UUID: k.appID, Valid: true}, RequestID: rid,
		Operation: "chat.completions", ModelAlias: "mock-cloud", Locality: "cloud", Provider: "mock", Model: "echo",
		PIIMode: pii.ModeBlock, Outcome: store.OutcomeBlocked, ErrorCode: "pii_detected",
	}
	if err := db.InsertAuditEvent(ctx, a); err != nil {
		t.Fatalf("InsertAuditEvent = %v", err)
	}
	got := auditRows(t, conn, rid)
	if len(got) != 1 {
		t.Fatalf("audit rows = %+v, want exactly one", got)
	}
	r := got[0]
	if r.attempt != nil || r.promptSHA256 != nil {
		t.Errorf("attempt %v, prompt_sha256 %x; want both NULL", r.attempt, r.promptSHA256)
	}
	if r.errorCode == nil || *r.errorCode != "pii_detected" || r.outcome != store.OutcomeBlocked {
		t.Errorf("outcome %q, error_code %v; want blocked / pii_detected", r.outcome, r.errorCode)
	}
	if want := rowOf(a); !reflect.DeepEqual(r, want) {
		t.Errorf("audit row = %+v,\nwant %+v", r, want)
	}
	if n := usageCount(t, conn, rid); n != 0 {
		t.Errorf("usage rows = %d, want 0", n)
	}
}

// The table CHECKs reject an audit event that does not hold together (migration 000004).
func TestInsertAuditEventRejected(t *testing.T) {
	db := openStore(t)
	conn := rawConn(t)
	ctx := t.Context()
	k := issueKey(t, db)

	blocked := func(a *store.AuditEvent) {
		a.Outcome, a.ErrorCode, a.Attempt, a.PromptSHA256 = store.OutcomeBlocked, "pii_detected", 0, nil
	}
	cases := map[string]struct {
		mutate func(a *store.AuditEvent)
		code   string
	}{
		"success with error code": {func(a *store.AuditEvent) { a.ErrorCode = "provider_error" }, sqlstateCheck},
		"error without code":      {func(a *store.AuditEvent) { a.Outcome = store.OutcomeError }, sqlstateCheck},
		"cancelled without code":  {func(a *store.AuditEvent) { a.Outcome = store.OutcomeCancelled }, sqlstateCheck},
		"blocked without code":    {func(a *store.AuditEvent) { blocked(a); a.ErrorCode = "" }, sqlstateCheck},
		"blocked with hash": {
			func(a *store.AuditEvent) { blocked(a); a.PromptSHA256 = promptSHA("x") }, sqlstateCheck,
		},
		"blocked with attempt": {func(a *store.AuditEvent) { blocked(a); a.Attempt = 1 }, sqlstateCheck},
		"success without hash": {func(a *store.AuditEvent) { a.PromptSHA256 = nil }, sqlstateCheck},
		"error without hash": {
			func(a *store.AuditEvent) { a.Outcome, a.ErrorCode, a.PromptSHA256 = store.OutcomeError, "timeout", nil },
			sqlstateCheck,
		},
		"success without attempt": {func(a *store.AuditEvent) { a.Attempt = 0 }, sqlstateCheck},
		"negative attempt":        {func(a *store.AuditEvent) { a.Attempt = -1 }, sqlstateCheck},
		"hash of 31 bytes":        {func(a *store.AuditEvent) { a.PromptSHA256 = a.PromptSHA256[:31] }, sqlstateCheck},
		"hash of 33 bytes": {
			func(a *store.AuditEvent) { a.PromptSHA256 = append(promptSHA("x"), 0) }, sqlstateCheck,
		},
		"empty hash":       {func(a *store.AuditEvent) { a.PromptSHA256 = []byte{} }, sqlstateCheck},
		"unknown locality": {func(a *store.AuditEvent) { a.Locality = "edge" }, sqlstateCheck},
		"empty locality":   {func(a *store.AuditEvent) { a.Locality = "" }, sqlstateCheck},
		"unknown outcome":  {func(a *store.AuditEvent) { a.Outcome, a.ErrorCode = "timeout", "timeout" }, sqlstateCheck},
		"unknown pii_mode": {func(a *store.AuditEvent) { a.PIIMode = "strict" }, sqlstateCheck},
		"empty pii_mode":   {func(a *store.AuditEvent) { a.PIIMode = "" }, sqlstateCheck},
		"upper-case pii_mode": {
			func(a *store.AuditEvent) { a.PIIMode = "REDACT" }, sqlstateCheck,
		},
		"unknown application": {
			func(a *store.AuditEvent) { a.ApplicationID = uuid.NullUUID{UUID: uuid.Must(uuid.NewV7()), Valid: true} },
			sqlstateForeignKey,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			rid := uuid.NewString()
			_, a := attemptEvents(k, rid)
			tc.mutate(&a)
			wantSQLState(t, db.InsertAuditEvent(ctx, a), tc.code)
			if got := auditRows(t, conn, rid); len(got) != 0 {
				t.Errorf("audit rows = %+v, want none", got)
			}
		})
	}
}

// changeStmt is a statement that changes gateway.audit_events; op is the TG_OP the
// trigger names.
type changeStmt struct {
	sql  string
	args []any
	op   string
}

// appendOnlyStatements change gateway.audit_events: each runs against the row of
// requestID or against no row at all.
func appendOnlyStatements(requestID string) map[string]changeStmt {
	missing := "no-such-request-" + uuid.NewString()
	return map[string]changeStmt{
		"UPDATE of an existing row": {
			`UPDATE gateway.audit_events SET outcome = 'error', error_code = 'x' WHERE request_id = $1`,
			[]any{requestID}, "UPDATE",
		},
		"UPDATE matching nothing": {
			`UPDATE gateway.audit_events SET outcome = 'error', error_code = 'x' WHERE request_id = $1`,
			[]any{missing}, "UPDATE",
		},
		"DELETE of an existing row": {`DELETE FROM gateway.audit_events WHERE request_id = $1`, []any{requestID}, "DELETE"},
		"DELETE matching nothing":   {`DELETE FROM gateway.audit_events WHERE request_id = $1`, []any{missing}, "DELETE"},
		"TRUNCATE":                  {`TRUNCATE gateway.audit_events`, nil, "TRUNCATE"},
	}
}

// runRolledBack runs one statement in a transaction that is always rolled back, so a
// statement that wrongly succeeds still changes nothing.
func runRolledBack(t *testing.T, conn *pgx.Conn, sql string, args ...any) error {
	t.Helper()
	tx, err := conn.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(t.Context()) }()
	_, err = tx.Exec(t.Context(), sql, args...)
	return err
}

// insertedAuditRow stores the audit event of one attempt and returns its request ID and
// row.
func insertedAuditRow(t *testing.T, db *store.Store, conn *pgx.Conn) (string, auditRow) {
	t.Helper()
	rid := uuid.NewString()
	_, a := attemptEvents(issueKey(t, db), rid)
	if err := db.InsertAuditEvent(t.Context(), a); err != nil {
		t.Fatalf("InsertAuditEvent = %v", err)
	}
	rows := auditRows(t, conn, rid)
	if len(rows) != 1 {
		t.Fatalf("audit rows = %+v, want exactly one", rows)
	}
	return rid, rows[0]
}

// gateway_service, the role of the gateway, may only add and read audit rows: UPDATE,
// DELETE and TRUNCATE are not granted, whether or not a row matches.
func TestAuditEventsAppendOnlyForService(t *testing.T) {
	db := openStore(t)
	conn := rawConn(t)
	rid, before := insertedAuditRow(t, db, conn)

	for name, s := range appendOnlyStatements(rid) {
		t.Run(name, func(t *testing.T) {
			wantSQLState(t, runRolledBack(t, conn, s.sql, s.args...), sqlstateInsufficientPriv)
		})
	}
	if after := auditRows(t, conn, rid); len(after) != 1 || !reflect.DeepEqual(after[0], before) {
		t.Errorf("audit rows after = %+v, want the row unchanged: %+v", after, before)
	}
}

// The trigger stops the owner too: migrator, who holds every privilege on the table,
// gets the append-only exception for UPDATE, DELETE and TRUNCATE, even when no row
// matches, and the row stays.
func TestAuditEventsAppendOnlyForOwner(t *testing.T) {
	owner := migratorConn(t)
	db := openStore(t)
	conn := rawConn(t)
	rid, before := insertedAuditRow(t, db, conn)

	for name, s := range appendOnlyStatements(rid) {
		t.Run(name, func(t *testing.T) {
			msg := wantSQLState(t, runRolledBack(t, owner, s.sql, s.args...), sqlstateRestrict)
			if want := "gateway.audit_events is append-only: " + s.op + " is not allowed"; msg != want {
				t.Errorf("message = %q, want %q", msg, want)
			}
		})
	}
	if after := auditRows(t, conn, rid); len(after) != 1 || !reflect.DeepEqual(after[0], before) {
		t.Errorf("audit rows after = %+v, want the row unchanged: %+v", after, before)
	}
	// The owner can still read the row.
	var n int
	if err := owner.QueryRow(t.Context(),
		`SELECT count(*) FROM gateway.audit_events WHERE request_id = $1`, rid).Scan(&n); err != nil || n != 1 {
		t.Errorf("rows the owner sees = %d, %v; want 1", n, err)
	}
}
