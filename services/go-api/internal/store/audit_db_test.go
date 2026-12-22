package store_test

import (
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/dmitrycham/llm-gateway/services/go-api/internal/store"
)

// Audit rows cannot be deleted, so these tests leave theirs behind, under random IDs.

func TestWriteAudit(t *testing.T) {
	f := newFixture(t, `{}`)
	actor, request := uuid.NullUUID{UUID: uuid.New(), Valid: true}, uuid.NullUUID{UUID: uuid.New(), Valid: true}
	cases := map[string]struct{ actor, request uuid.NullUUID }{
		"with actor and request ID": {actor, request},
		"without them":              {},
		"actor only":                {actor: actor},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			want := store.AuditEvent{
				WorkspaceID: f.workspace, ActorUserID: tc.actor, Action: store.ActionDocumentUploaded,
				TargetType: store.TargetDocument, TargetID: uuid.New(), RequestID: tc.request,
			}
			if err := f.db.WriteAudit(t.Context(), want); err != nil {
				t.Fatal(err)
			}
			var got store.AuditEvent
			if err := f.conn.QueryRow(t.Context(), `SELECT workspace_id, actor_user_id, action, target_type, target_id,
				request_id FROM app.audit_log WHERE target_id = $1`, want.TargetID).
				Scan(&got.WorkspaceID, &got.ActorUserID, &got.Action, &got.TargetType, &got.TargetID, &got.RequestID); err != nil {
				t.Fatal(err)
			}
			if got != want {
				t.Errorf("row = %+v, want %+v", got, want)
			}
		})
	}
}

func TestAuditChecks(t *testing.T) {
	f := newFixture(t, `{}`)
	cases := map[string]func(*store.AuditEvent){
		"action without a dot":      func(e *store.AuditEvent) { e.Action = "uploaded" },
		"action with two dots":      func(e *store.AuditEvent) { e.Action = "a.b.c" },
		"action in upper case":      func(e *store.AuditEvent) { e.Action = "Document.uploaded" },
		"action with a space":       func(e *store.AuditEvent) { e.Action = "document.up loaded" },
		"empty action":              func(e *store.AuditEvent) { e.Action = "" },
		"target type with a dot":    func(e *store.AuditEvent) { e.TargetType = "a.b" },
		"target type in upper case": func(e *store.AuditEvent) { e.TargetType = "Document" },
		"empty target type":         func(e *store.AuditEvent) { e.TargetType = "" },
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			event := store.AuditEvent{WorkspaceID: f.workspace, Action: "a.b", TargetType: "document", TargetID: uuid.New()}
			change(&event)
			err := f.db.WriteAudit(t.Context(), event)
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != "23514" {
				t.Errorf("error = %v, want a check violation", err)
			}
		})
	}
}

// The test connects as app_service, which has no privilege to change the log.
func TestAuditLogIsAppendOnly(t *testing.T) {
	f := newFixture(t, `{}`)
	if err := f.db.WriteAudit(t.Context(), store.AuditEvent{
		WorkspaceID: f.workspace, Action: store.ActionAdminCreated, TargetType: store.TargetUser, TargetID: uuid.New(),
	}); err != nil {
		t.Fatal(err)
	}
	cases := map[string]struct {
		sql  string
		args []any
	}{
		"update":   {`UPDATE app.audit_log SET action = 'a.b' WHERE workspace_id = $1`, []any{f.workspace}},
		"delete":   {`DELETE FROM app.audit_log WHERE workspace_id = $1`, []any{f.workspace}},
		"truncate": {`TRUNCATE app.audit_log`, nil},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := f.conn.Exec(t.Context(), tc.sql, tc.args...)
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
				t.Errorf("error = %v, want insufficient_privilege", err)
			}
		})
	}
	if n := f.rows(t, `SELECT count(*) FROM app.audit_log WHERE workspace_id = $1`, f.workspace); n != 1 {
		t.Errorf("%d rows, want 1", n)
	}
}

// CreateAdmin writes its audit row in its own transaction, so a refused one leaves none.
func TestCreateAdminAudit(t *testing.T) {
	f := newAdminFixture(t)
	ctx := t.Context()
	audited := func(workspace uuid.UUID) int {
		return f.rows(t, `SELECT count(*) FROM app.audit_log WHERE workspace_id = $1`, workspace)
	}
	var email string
	for i, role := range []string{store.RoleOwner, store.RoleEditor} {
		t.Run(role, func(t *testing.T) {
			email = randomEmail()
			id, err := f.db.CreateAdmin(ctx, email, "h", f.workspace, role)
			if err != nil {
				t.Fatal(err)
			}
			if n := f.rows(t, `SELECT count(*) FROM app.workspace_members WHERE user_id = $1 AND role = $2`,
				id, role); n != 1 {
				t.Errorf("%d members with the role, want 1", n)
			}
			if n := f.rows(t, `SELECT count(*) FROM app.audit_log WHERE workspace_id = $1 AND target_id = $2
				AND action = 'admin.created' AND target_type = 'user' AND actor_user_id IS NULL AND request_id IS NULL`,
				f.workspace, id); n != 1 {
				t.Errorf("%d audit rows, want 1", n)
			}
			if n := audited(f.workspace); n != i+1 {
				t.Errorf("%d audit rows in the workspace, want %d", n, i+1)
			}
		})
	}
	t.Run("taken email", func(t *testing.T) {
		if _, err := f.db.CreateAdmin(ctx, email, "h", f.workspace, store.RoleOwner); !errors.Is(err, store.ErrEmailTaken) {
			t.Fatalf("CreateAdmin() = %v", err)
		}
		if n := audited(f.workspace); n != 2 {
			t.Errorf("%d audit rows, want 2", n)
		}
	})
	t.Run("unknown workspace", func(t *testing.T) {
		unknown := uuid.New()
		_, err := f.db.CreateAdmin(ctx, randomEmail(), "h", unknown, store.RoleOwner)
		if !errors.Is(err, store.ErrWorkspaceNotFound) || audited(unknown) != 0 {
			t.Errorf("CreateAdmin() = %v, %d audit rows", err, audited(unknown))
		}
	})
}
