package store

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
)

// Actions of app.audit_log and the types of their targets.
const (
	ActionDocumentUploaded = "document.uploaded"
	ActionAdminCreated     = "admin.created"

	TargetDocument = "document"
	TargetUser     = "user"
)

// AuditEvent is one row of app.audit_log. It holds only IDs and fixed words, never an email, a
// title, a file name or content.
type AuditEvent struct {
	WorkspaceID uuid.UUID
	// ActorUserID is not valid for a command of an operator.
	ActorUserID uuid.NullUUID
	Action      string
	TargetType  string
	TargetID    uuid.UUID
	// RequestID is not valid when there was no HTTP request.
	RequestID uuid.NullUUID
}

// WriteAudit adds a row to the audit log. Nothing can change or delete it later.
func (s *Store) WriteAudit(ctx context.Context, e AuditEvent) error {
	if err := insertAudit(ctx, s.pool, e); err != nil {
		return fmt.Errorf("store: write audit: %w", err)
	}
	return nil
}

// execer runs a statement: the pool, or a transaction.
type execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

func insertAudit(ctx context.Context, db execer, e AuditEvent) error {
	if _, err := db.Exec(ctx, `
		INSERT INTO app.audit_log (id, workspace_id, actor_user_id, action, target_type, target_id, request_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`,
		newID(), e.WorkspaceID, e.ActorUserID, e.Action, e.TargetType, e.TargetID, e.RequestID,
	); err != nil {
		return fmt.Errorf("insert audit event: %w", err)
	}
	return nil
}
