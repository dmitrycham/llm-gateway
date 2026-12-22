package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// The roles in app.workspace_members. Package permission has what each of them may do.
const (
	RoleOwner  = "owner"
	RoleEditor = "editor"
)

var (
	// ErrEmailTaken means that a user with the email exists, also a disabled one.
	ErrEmailTaken = errors.New("store: email is taken")
	// ErrWorkspaceNotFound means that no workspace has the ID, or that it is deleted.
	ErrWorkspaceNotFound = errors.New("store: workspace not found")
	// ErrAdminNotFound means that no user has the email or the ID, or that the user is disabled.
	ErrAdminNotFound = errors.New("store: administrator not found")
	// ErrAdminSessionNotFound means that no session has the token hash, or that its user is
	// disabled.
	ErrAdminSessionNotFound = errors.New("store: admin session not found")
)

// AdminCredentials is what a login checks.
type AdminCredentials struct {
	UserID       uuid.UUID
	PasswordHash string
}

// Membership is a workspace of an administrator with the role in it.
type Membership struct {
	WorkspaceID uuid.UUID
	Name        string
	Role        string
}

// AdminSession is the login session of a token.
type AdminSession struct {
	ID        uuid.UUID
	UserID    uuid.UUID
	Email     string
	ExpiresAt time.Time
	Expired   bool
	// Memberships has no deleted workspace. It is empty, not nil, without any.
	Memberships []Membership
}

// CreateAdmin creates a user with the role in an existing workspace, and its audit event, in one
// transaction. The email has to be in lowercase.
func (s *Store) CreateAdmin(ctx context.Context, email, passwordHash string, workspaceID uuid.UUID, role string,
) (uuid.UUID, error) {
	userID := newID()
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// The lock keeps the workspace from being deleted until the member exists.
		var found uuid.UUID
		err := tx.QueryRow(ctx,
			`SELECT id FROM app.workspaces WHERE id = $1 AND deleted_at IS NULL FOR SHARE`, workspaceID,
		).Scan(&found)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrWorkspaceNotFound
		}
		if err != nil {
			return fmt.Errorf("lock workspace: %w", err)
		}
		// DO NOTHING, not a unique violation: PostgreSQL would log its detail, which holds the email.
		tag, err := tx.Exec(ctx, `
			INSERT INTO app.users (id, email, password_hash) VALUES ($1, $2, $3)
			ON CONFLICT (email) DO NOTHING`,
			userID, email, passwordHash)
		if err != nil {
			return fmt.Errorf("insert user: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return ErrEmailTaken
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO app.workspace_members (workspace_id, user_id, role) VALUES ($1, $2, $3)`,
			workspaceID, userID, role,
		); err != nil {
			return fmt.Errorf("insert member: %w", err)
		}
		// Without an actor and a request ID: an operator runs the command.
		return insertAudit(ctx, tx, AuditEvent{
			WorkspaceID: workspaceID,
			Action:      ActionAdminCreated,
			TargetType:  TargetUser,
			TargetID:    userID,
		})
	})
	switch {
	case errors.Is(err, ErrWorkspaceNotFound):
		return uuid.Nil, ErrWorkspaceNotFound
	case errors.Is(err, ErrEmailTaken):
		return uuid.Nil, ErrEmailTaken
	case err != nil:
		return uuid.Nil, fmt.Errorf("store: create admin: %w", err)
	}
	return userID, nil
}

// AdminByEmail returns the credentials of the user with the email, which has to be in lowercase.
// A disabled user is ErrAdminNotFound.
func (s *Store) AdminByEmail(ctx context.Context, email string) (AdminCredentials, error) {
	var admin AdminCredentials
	err := s.pool.QueryRow(ctx,
		`SELECT id, password_hash FROM app.users WHERE email = $1 AND disabled_at IS NULL`, email,
	).Scan(&admin.UserID, &admin.PasswordHash)
	if errors.Is(err, pgx.ErrNoRows) {
		return AdminCredentials{}, ErrAdminNotFound
	}
	if err != nil {
		return AdminCredentials{}, fmt.Errorf("store: admin by email: %w", err)
	}
	return admin, nil
}

// CreateAdminSession creates a session of the user for ttl and deletes the expired ones, in one
// transaction. The table gets only the hash of the token. A user that was disabled since
// AdminByEmail is ErrAdminNotFound.
func (s *Store) CreateAdminSession(ctx context.Context, userID uuid.UUID, tokenHash []byte, ttl time.Duration,
) (AdminSession, error) {
	var session AdminSession
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx,
			`DELETE FROM app.admin_sessions WHERE user_id = $1 AND expires_at <= now()`, userID,
		); err != nil {
			return fmt.Errorf("delete expired sessions: %w", err)
		}
		tag, err := tx.Exec(ctx, `
			INSERT INTO app.admin_sessions (id, user_id, token_hash, expires_at)
			SELECT $1::uuid, u.id, $3::bytea, now() + make_interval(secs => $4::double precision)
			FROM app.users u
			WHERE u.id = $2 AND u.disabled_at IS NULL`,
			newID(), userID, tokenHash, seconds(ttl))
		if err != nil {
			return fmt.Errorf("insert session: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return ErrAdminNotFound
		}
		session, err = readAdminSession(ctx, tx, tokenHash)
		return err
	})
	switch {
	case errors.Is(err, ErrAdminNotFound), errors.Is(err, ErrAdminSessionNotFound):
		// The second one: disabled between the two statements.
		return AdminSession{}, ErrAdminNotFound
	case err != nil:
		return AdminSession{}, fmt.Errorf("store: create admin session: %w", err)
	}
	return session, nil
}

// AdminSessionByTokenHash returns the session whose token has the hash, also an expired one.
func (s *Store) AdminSessionByTokenHash(ctx context.Context, tokenHash []byte) (AdminSession, error) {
	session, err := readAdminSession(ctx, s.pool, tokenHash)
	if errors.Is(err, ErrAdminSessionNotFound) {
		return AdminSession{}, ErrAdminSessionNotFound
	}
	if err != nil {
		return AdminSession{}, fmt.Errorf("store: admin session by token: %w", err)
	}
	return session, nil
}

// DeleteAdminSession ends a session. One that is already gone is not an error: a parallel logout
// was faster.
func (s *Store) DeleteAdminSession(ctx context.Context, sessionID uuid.UUID) error {
	if _, err := s.pool.Exec(ctx, `DELETE FROM app.admin_sessions WHERE id = $1`, sessionID); err != nil {
		return fmt.Errorf("store: delete admin session: %w", err)
	}
	return nil
}

// rowsQuerier reads several rows: the pool, or a transaction.
type rowsQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// readAdminSession reads a session with its user and memberships in one statement, so all are of
// one moment: one row per membership, or a single row without any.
func readAdminSession(ctx context.Context, db rowsQuerier, tokenHash []byte) (AdminSession, error) {
	rows, err := db.Query(ctx, `
		SELECT s.id, u.id, u.email, s.expires_at, s.expires_at <= now(), w.id, w.name, m.role
		FROM app.admin_sessions s
		JOIN app.users u ON u.id = s.user_id AND u.disabled_at IS NULL
		LEFT JOIN (app.workspace_members m
			JOIN app.workspaces w ON w.id = m.workspace_id AND w.deleted_at IS NULL)
			ON m.user_id = u.id
		WHERE s.token_hash = $1
		ORDER BY w.name, w.id`,
		tokenHash)
	if err != nil {
		return AdminSession{}, fmt.Errorf("read session: %w", err)
	}
	defer rows.Close()

	session := AdminSession{Memberships: []Membership{}}
	found := false
	for rows.Next() {
		var (
			workspaceID uuid.NullUUID
			name, role  *string
		)
		if err := rows.Scan(&session.ID, &session.UserID, &session.Email, &session.ExpiresAt, &session.Expired,
			&workspaceID, &name, &role); err != nil {
			return AdminSession{}, fmt.Errorf("scan session: %w", err)
		}
		found = true
		if workspaceID.Valid {
			session.Memberships = append(session.Memberships,
				Membership{WorkspaceID: workspaceID.UUID, Name: deref(name), Role: deref(role)})
		}
	}
	if err := rows.Err(); err != nil {
		return AdminSession{}, fmt.Errorf("read session: %w", err)
	}
	if !found {
		return AdminSession{}, ErrAdminSessionNotFound
	}
	return session, nil
}
