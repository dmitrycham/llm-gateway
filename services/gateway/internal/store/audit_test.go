package store_test

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/pii"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/store"
)

// The gateway.audit_events tests (LGW-31, LGW-48). Each one uses fresh request IDs, so the
// rows of earlier runs, which nobody can delete, never get in the way.

// SQLSTATEs the tests expect.
const (
	sqlstateCheck            = "23514" // check_violation
	sqlstateForeignKey       = "23503" // foreign_key_violation
	sqlstateUnique           = "23505" // unique_violation
	sqlstateRestrict         = "23001" // restrict_violation, raised by the append-only trigger
	sqlstateInsufficientPriv = "42501" // insufficient_privilege
)

// The constraints of migration 000005 on audit_events.usage_event_id.
const (
	usageCheck = "audit_events_usage_event_check"
	// usageFK is the PostgreSQL default name of the column's REFERENCES.
	usageFK    = "audit_events_usage_event_id_fkey"
	usageIndex = "audit_events_usage_event_id_idx"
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
	// usageEventID is the usage row of the attempt, NULL for a blocked request.
	usageEventID uuid.NullUUID
}

// rowOf is the row an audit event must become. Its usageEventID is NULL: the event does not
// know its usage row, so a test of an attempt sets the ID it read back.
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
		       provider, model, attempt, pii_mode, outcome, error_code, prompt_sha256, usage_event_id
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
			&r.promptSHA256, &r.usageEventID); err != nil {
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

// constraintName is the constraint a PostgreSQL error names; empty for any other error.
func constraintName(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.ConstraintName
	}
	return ""
}

// wantConstraint checks that err is a PostgreSQL error with the given SQLSTATE that names
// the given constraint.
func wantConstraint(t *testing.T, err error, code, constraint string) {
	t.Helper()
	wantSQLState(t, err, code)
	if got := constraintName(err); got != constraint {
		t.Errorf("constraint = %q, want %q (err %v)", got, constraint, err)
	}
}

// insertAuditRaw adds an audit row by hand, with any usage_event_id, through conn: the
// columns InsertAuditEvent writes, without the store.
func insertAuditRaw(t *testing.T, conn *pgx.Conn, a store.AuditEvent, usageEventID uuid.NullUUID) error {
	t.Helper()
	var (
		attempt   *int16
		errorCode *string
	)
	if a.Attempt != 0 {
		attempt = &a.Attempt
	}
	if a.ErrorCode != "" {
		errorCode = &a.ErrorCode
	}
	_, err := conn.Exec(t.Context(), `
		INSERT INTO gateway.audit_events
			(id, workspace_id, application_id, request_id, operation, model_alias, locality,
			 provider, model, attempt, pii_mode, outcome, error_code, prompt_sha256, usage_event_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)`,
		uuid.Must(uuid.NewV7()), a.WorkspaceID, a.ApplicationID, a.RequestID, a.Operation, a.ModelAlias,
		a.Locality, a.Provider, a.Model, attempt, string(a.PIIMode), a.Outcome, errorCode, a.PromptSHA256,
		usageEventID)
	return err
}

// recordedUsageID stores one attempt of request requestID with RecordAttempt and returns
// the usage_event_id of its audit row.
func recordedUsageID(t *testing.T, db *store.Store, conn *pgx.Conn, k issued, requestID string) uuid.UUID {
	t.Helper()
	u, a := attemptEvents(k, requestID)
	if err := db.RecordAttempt(t.Context(), u, a); err != nil {
		t.Fatalf("RecordAttempt = %v", err)
	}
	rows := auditRows(t, conn, requestID)
	if len(rows) != 1 || !rows[0].usageEventID.Valid {
		t.Fatalf("audit rows = %+v, want exactly one with a usage_event_id", rows)
	}
	return rows[0].usageEventID.UUID
}

// RecordAttempt writes exactly one usage row and one audit row, every audit field comes
// back as it was written, and the audit row references that usage row (LGW-48).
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
				usageID   uuid.UUID
				outcome   string
				errorCode *string
				appID     uuid.NullUUID
			)
			if err := conn.QueryRow(ctx,
				`SELECT id, outcome, error_code, application_id FROM gateway.llm_usage_events WHERE request_id = $1`, rid,
			).Scan(&usageID, &outcome, &errorCode, &appID); err != nil {
				t.Fatal(err)
			}
			if outcome != u.Outcome || (errorCode == nil) != (u.ErrorCode == "") || appID != u.ApplicationID {
				t.Errorf("usage row: outcome %q, error_code %v, application %v; want %+v", outcome, errorCode, appID, u)
			}

			got := auditRows(t, conn, rid)
			if len(got) != 1 {
				t.Fatalf("audit rows = %+v, want exactly one", got)
			}
			want := rowOf(a)
			want.usageEventID = uuid.NullUUID{UUID: usageID, Valid: true}
			if !reflect.DeepEqual(got[0], want) {
				t.Errorf("audit row = %+v,\nwant %+v", got[0], want)
			}
			if !a.ApplicationID.Valid && got[0].applicationID.Valid {
				t.Errorf("application_id = %v, want NULL", got[0].applicationID)
			}
		})
	}
}

// The client sets X-Request-ID, so two requests can share request_id and attempt. Each
// audit row still references the usage row written with it: the outcome and error code of
// every pair match, and no two audit rows share a usage row (LGW-48).
func TestRecordAttemptSharedRequestID(t *testing.T) {
	db := openStore(t)
	conn := rawConn(t)
	ctx := t.Context()
	k := issueKey(t, db)
	rid := uuid.NewString()

	// Every outcome and error code differs, so a row linked to the wrong usage row shows.
	outcomes := map[string]string{
		store.OutcomeSuccess:   "",
		store.OutcomeError:     "provider_error",
		store.OutcomeCancelled: "cancelled",
	}
	for outcome, code := range outcomes {
		u, a := attemptEvents(k, rid)
		u.Outcome, u.ErrorCode = outcome, code
		a.Outcome, a.ErrorCode = outcome, code
		if err := db.RecordAttempt(ctx, u, a); err != nil {
			t.Fatalf("RecordAttempt(%s) = %v", outcome, err)
		}
	}
	if n := usageCount(t, conn, rid); n != len(outcomes) {
		t.Errorf("usage rows = %d, want %d", n, len(outcomes))
	}

	// LEFT JOIN: an audit row without a usage row comes back too, with NULLs.
	rows, err := conn.Query(ctx, `
		SELECT a.usage_event_id, a.attempt, a.outcome, a.error_code,
		       u.request_id, u.attempt, u.outcome, u.error_code
		FROM gateway.audit_events a
		LEFT JOIN gateway.llm_usage_events u ON u.id = a.usage_event_id
		WHERE a.request_id = $1`, rid)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	usageIDs := map[uuid.UUID]bool{}
	seen := map[string]bool{}
	for rows.Next() {
		var (
			usageID                    uuid.NullUUID
			auditAttempt               *int16
			auditOutcome               string
			auditCode, usageRID        *string
			usageAttempt               *int16
			usageOutcome, usageErrCode *string
		)
		if err := rows.Scan(&usageID, &auditAttempt, &auditOutcome, &auditCode,
			&usageRID, &usageAttempt, &usageOutcome, &usageErrCode); err != nil {
			t.Fatal(err)
		}
		if !usageID.Valid || usageOutcome == nil {
			t.Errorf("audit row %s: usage_event_id %v, want a usage row", auditOutcome, usageID)
			continue
		}
		if usageIDs[usageID.UUID] {
			t.Errorf("usage row %v is referenced twice", usageID.UUID)
		}
		usageIDs[usageID.UUID] = true
		seen[auditOutcome] = true
		if *usageOutcome != auditOutcome || !reflect.DeepEqual(usageErrCode, auditCode) {
			t.Errorf("audit row %s / %v references usage row %s / %v",
				auditOutcome, auditCode, *usageOutcome, usageErrCode)
		}
		if usageRID == nil || *usageRID != rid || !reflect.DeepEqual(usageAttempt, auditAttempt) {
			t.Errorf("audit row %s references request %v attempt %v, want %s attempt %v",
				auditOutcome, usageRID, usageAttempt, rid, auditAttempt)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(seen) != len(outcomes) || len(usageIDs) != len(outcomes) {
		t.Errorf("audit rows of %v with %d usage rows, want one for each of %v", seen, len(usageIDs), outcomes)
	}
}

// RecordAttempt is one transaction: when either insert fails, neither row is left.
func TestRecordAttemptAtomic(t *testing.T) {
	db := openStore(t)
	conn := rawConn(t)
	ctx := t.Context()

	cases := map[string]struct {
		mutate     func(u *store.UsageEvent, a *store.AuditEvent)
		code       string
		constraint string // checked when set
	}{
		// Only the usage_event_id CHECK of 000005 fails: a blocked event has no usage row.
		"audit blocked with a usage row": {
			mutate: func(_ *store.UsageEvent, a *store.AuditEvent) {
				a.Outcome, a.ErrorCode, a.Attempt, a.PromptSHA256 = store.OutcomeBlocked, "pii_detected", 0, nil
			},
			code:       sqlstateCheck,
			constraint: usageCheck,
		},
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
			if c := constraintName(err); tc.constraint != "" && c != tc.constraint {
				t.Errorf("constraint = %q, want %q", c, tc.constraint)
			}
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
	if r.usageEventID.Valid {
		t.Errorf("usage_event_id = %v, want NULL", r.usageEventID.UUID)
	}
	if want := rowOf(a); !reflect.DeepEqual(r, want) {
		t.Errorf("audit row = %+v,\nwant %+v", r, want)
	}
	if n := usageCount(t, conn, rid); n != 0 {
		t.Errorf("usage rows = %d, want 0", n)
	}
}

// InsertAuditEvent writes no usage row, so the usage_event_id CHECK of 000005 rejects every
// outcome but blocked, even an event that is otherwise valid: an attempt goes through
// RecordAttempt.
func TestInsertAuditEventNeedsUsageRow(t *testing.T) {
	db := openStore(t)
	conn := rawConn(t)
	ctx := t.Context()
	k := issueKey(t, db)

	cases := map[string]func(a *store.AuditEvent){
		"success": func(*store.AuditEvent) {},
		"error": func(a *store.AuditEvent) {
			a.Outcome, a.ErrorCode = store.OutcomeError, "provider_error"
		},
		"cancelled": func(a *store.AuditEvent) {
			a.Outcome, a.ErrorCode = store.OutcomeCancelled, "cancelled"
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			rid := uuid.NewString()
			_, a := attemptEvents(k, rid)
			mutate(&a)
			wantConstraint(t, db.InsertAuditEvent(ctx, a), sqlstateCheck, usageCheck)
			if got := auditRows(t, conn, rid); len(got) != 0 {
				t.Errorf("audit rows = %+v, want none", got)
			}
		})
	}
}

// The table CHECKs and foreign keys reject an audit event that does not hold together
// (migration 000004). An attempt is written with RecordAttempt and a blocked request with
// InsertAuditEvent, as the gateway does, so the usage_event_id CHECK of 000005 holds and
// the error must come from another constraint.
func TestAuditEventRejected(t *testing.T) {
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
			u, a := attemptEvents(k, rid)
			tc.mutate(&a)
			var err error
			if a.Outcome == store.OutcomeBlocked {
				err = db.InsertAuditEvent(ctx, a)
			} else {
				err = db.RecordAttempt(ctx, u, a)
			}
			wantSQLState(t, err, tc.code)
			switch c := constraintName(err); c {
			case "", usageCheck, usageFK, usageIndex:
				t.Errorf("constraint = %q, want one of migration 000004", c)
			}
			if got := auditRows(t, conn, rid); len(got) != 0 {
				t.Errorf("audit rows = %+v, want none", got)
			}
			// RecordAttempt rolled back its usage row too.
			if n := usageCount(t, conn, rid); n != 0 {
				t.Errorf("usage rows = %d, want 0", n)
			}
		})
	}
}

// The usage_event_id constraints of 000005 hold for any client, not only for the store: a
// row inserted by hand as gateway_service must reference an existing usage row that no
// other audit row references, and only when it is not blocked.
func TestAuditEventUsageLink(t *testing.T) {
	db := openStore(t)
	conn := rawConn(t)
	ctx := t.Context()
	k := issueKey(t, db)

	// freeUsageID stores a usage row that no audit row references.
	freeUsageID := func(t *testing.T) uuid.NullUUID {
		t.Helper()
		u, _ := attemptEvents(k, uuid.NewString())
		id, err := db.InsertUsageEvent(ctx, u)
		if err != nil {
			t.Fatalf("InsertUsageEvent = %v", err)
		}
		return uuid.NullUUID{UUID: id, Valid: true}
	}
	cases := map[string]struct {
		// event returns the audit event of request rid and the usage_event_id it gets.
		event      func(t *testing.T, rid string) (store.AuditEvent, uuid.NullUUID)
		code       string // empty: the insert succeeds
		constraint string
	}{
		// The control: the hand-written INSERT works with a valid usage_event_id, so the
		// cases after it fail because of usage_event_id alone.
		"success with a free usage row": {
			event: func(t *testing.T, rid string) (store.AuditEvent, uuid.NullUUID) {
				_, a := attemptEvents(k, rid)
				return a, freeUsageID(t)
			},
		},
		"unknown usage row": {
			event: func(_ *testing.T, rid string) (store.AuditEvent, uuid.NullUUID) {
				_, a := attemptEvents(k, rid)
				return a, uuid.NullUUID{UUID: uuid.Must(uuid.NewV7()), Valid: true}
			},
			code: sqlstateForeignKey, constraint: usageFK,
		},
		"usage row of another audit row": {
			event: func(t *testing.T, rid string) (store.AuditEvent, uuid.NullUUID) {
				taken := recordedUsageID(t, db, conn, k, uuid.NewString())
				_, a := attemptEvents(k, rid)
				return a, uuid.NullUUID{UUID: taken, Valid: true}
			},
			code: sqlstateUnique, constraint: usageIndex,
		},
		"blocked with a usage row": {
			event: func(t *testing.T, rid string) (store.AuditEvent, uuid.NullUUID) {
				_, a := attemptEvents(k, rid)
				a.Outcome, a.ErrorCode, a.Attempt, a.PromptSHA256 = store.OutcomeBlocked, "pii_detected", 0, nil
				return a, freeUsageID(t)
			},
			code: sqlstateCheck, constraint: usageCheck,
		},
		"success without a usage row": {
			event: func(_ *testing.T, rid string) (store.AuditEvent, uuid.NullUUID) {
				_, a := attemptEvents(k, rid)
				return a, uuid.NullUUID{}
			},
			code: sqlstateCheck, constraint: usageCheck,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			rid := uuid.NewString()
			a, usageID := tc.event(t, rid)
			err := insertAuditRaw(t, conn, a, usageID)
			got := auditRows(t, conn, rid)
			if tc.code == "" {
				if err != nil {
					t.Fatalf("INSERT = %v, want success", err)
				}
				if len(got) != 1 || got[0].usageEventID != usageID {
					t.Errorf("audit rows = %+v, want one with usage_event_id %v", got, usageID.UUID)
				}
				return
			}
			wantConstraint(t, err, tc.code, tc.constraint)
			if len(got) != 0 {
				t.Errorf("audit rows = %+v, want none", got)
			}
		})
	}
}

// An audit row pins its usage row: the foreign key stops gateway_service from deleting it
// or changing its id, so a retention job for llm_usage_events cannot remove it. Updates of
// other columns, as budget settlement makes, still work, and so does deleting a usage row
// that no audit row references.
func TestReferencedUsageRowKept(t *testing.T) {
	db := openStore(t)
	conn := rawConn(t)
	ctx := t.Context()
	k := issueKey(t, db)
	rid := uuid.NewString()
	usageID := recordedUsageID(t, db, conn, k, rid)
	before := auditRows(t, conn, rid)

	u, _ := attemptEvents(k, uuid.NewString())
	free, err := db.InsertUsageEvent(ctx, u)
	if err != nil {
		t.Fatalf("InsertUsageEvent = %v", err)
	}

	cases := map[string]struct {
		sql        string
		args       []any
		code       string // empty: the statement succeeds
		constraint string
	}{
		"DELETE of the referenced row": {
			sql:  `DELETE FROM gateway.llm_usage_events WHERE id = $1`,
			args: []any{usageID}, code: sqlstateForeignKey, constraint: usageFK,
		},
		"UPDATE of the referenced row's id": {
			sql:  `UPDATE gateway.llm_usage_events SET id = $2 WHERE id = $1`,
			args: []any{usageID, uuid.Must(uuid.NewV7())}, code: sqlstateForeignKey, constraint: usageFK,
		},
		"UPDATE of another column of the referenced row": {
			sql:  `UPDATE gateway.llm_usage_events SET latency_ms = latency_ms + 1 WHERE id = $1`,
			args: []any{usageID},
		},
		"DELETE of an unreferenced row": {
			sql:  `DELETE FROM gateway.llm_usage_events WHERE id = $1`,
			args: []any{free},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			// Rolled back, so a statement that succeeds changes nothing either.
			err := runRolledBack(t, conn, tc.sql, tc.args...)
			if tc.code == "" {
				if err != nil {
					t.Errorf("err = %v, want success", err)
				}
				return
			}
			wantConstraint(t, err, tc.code, tc.constraint)
		})
	}
	if n := usageCount(t, conn, rid); n != 1 {
		t.Errorf("usage rows = %d, want 1", n)
	}
	if after := auditRows(t, conn, rid); !reflect.DeepEqual(after, before) {
		t.Errorf("audit rows after = %+v, want unchanged: %+v", after, before)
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

// insertedAuditRow stores one attempt, its usage row and audit row, and returns the request
// ID and the audit row. RecordAttempt, not InsertAuditEvent: an attempt's audit row needs
// its usage row (migration 000005).
func insertedAuditRow(t *testing.T, db *store.Store, conn *pgx.Conn) (string, auditRow) {
	t.Helper()
	rid := uuid.NewString()
	u, a := attemptEvents(issueKey(t, db), rid)
	if err := db.RecordAttempt(t.Context(), u, a); err != nil {
		t.Fatalf("RecordAttempt = %v", err)
	}
	rows := auditRows(t, conn, rid)
	if len(rows) != 1 {
		t.Fatalf("audit rows = %+v, want exactly one", rows)
	}
	return rid, rows[0]
}

// The usage_event_id CHECK of 000005 is NOT VALID: audit rows written before it have NULL
// even when they are not blocked, and they cannot be updated, so validating it would fail
// on a database with history. test-db migrates an empty table, where a validated CHECK
// passes as well, so only the catalog shows the difference.
func TestUsageEventCheckNotValidated(t *testing.T) {
	conn := rawConn(t)
	var (
		contype   string
		validated bool
	)
	err := conn.QueryRow(t.Context(), `
		SELECT contype::text, convalidated FROM pg_catalog.pg_constraint
		WHERE conrelid = 'gateway.audit_events'::regclass AND conname = $1`, usageCheck,
	).Scan(&contype, &validated)
	if errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("gateway.audit_events has no constraint %s", usageCheck)
	}
	if err != nil {
		t.Fatal(err)
	}
	if contype != "c" {
		t.Errorf("contype = %q, want c (CHECK)", contype)
	}
	if validated {
		t.Errorf("convalidated = true, want false: %s must stay NOT VALID", usageCheck)
	}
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

// LGW-57: the three attempts of one retried request are three usage rows and three audit
// events, each linked to its own usage row.
func TestRecordAttemptRetries(t *testing.T) {
	db := openStore(t)
	conn := rawConn(t)
	ctx := t.Context()
	k := issueKey(t, db)
	rid := uuid.NewString()

	outcomes := []string{store.OutcomeError, store.OutcomeError, store.OutcomeSuccess}
	for i, outcome := range outcomes {
		u, a := attemptEvents(k, rid)
		u.Attempt, a.Attempt = int16(i+1), int16(i+1)
		u.Outcome, a.Outcome = outcome, outcome
		if outcome == store.OutcomeError {
			u.ErrorCode, a.ErrorCode = "provider_unavailable", "provider_unavailable"
		}
		if err := db.RecordAttempt(ctx, u, a); err != nil {
			t.Fatalf("RecordAttempt(%d) = %v", i+1, err)
		}
	}
	if n := usageCount(t, conn, rid); n != len(outcomes) {
		t.Errorf("usage rows = %d, want %d", n, len(outcomes))
	}
	// Read every linked pair back and compare the stored values, not only that the two sides
	// agree: a RecordAttempt that wrote attempt 1 to both tables would still agree.
	rows, err := conn.Query(ctx, `
		SELECT u.id, u.attempt, u.outcome, a.attempt, a.outcome
		FROM gateway.audit_events a
		JOIN gateway.llm_usage_events u ON u.id = a.usage_event_id
		WHERE a.request_id = $1`, rid)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	usageIDs := map[uuid.UUID]bool{}
	var got []string
	for rows.Next() {
		var (
			id                         uuid.UUID
			usageAttempt, auditAttempt int16
			usageOutcome, auditOutcome string
		)
		if err := rows.Scan(&id, &usageAttempt, &usageOutcome, &auditAttempt, &auditOutcome); err != nil {
			t.Fatal(err)
		}
		usageIDs[id] = true
		if usageAttempt != auditAttempt || usageOutcome != auditOutcome {
			t.Errorf("usage row %d/%s is linked to audit event %d/%s", usageAttempt, usageOutcome, auditAttempt, auditOutcome)
		}
		got = append(got, fmt.Sprintf("%d/%s", usageAttempt, usageOutcome))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	slices.Sort(got) // the query has no order
	want := []string{"1/error", "2/error", "3/success"}
	if !slices.Equal(got, want) {
		t.Errorf("linked attempt/outcome pairs = %v, want %v", got, want)
	}
	if len(usageIDs) != len(outcomes) {
		t.Errorf("distinct usage rows linked = %d, want %d: each audit event needs its own", len(usageIDs), len(outcomes))
	}
}
