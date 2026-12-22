package store_test

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/dmitrycham/llm-gateway/services/go-api/internal/store"
)

// newAdminFixture is a fixture whose cleanup also deletes the administrators of its workspace.
func newAdminFixture(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t, `{}`)
	t.Cleanup(func() {
		execSQL(t, f.conn, `DELETE FROM app.users WHERE id IN
			(SELECT user_id FROM app.workspace_members WHERE workspace_id = $1)`, f.workspace)
	})
	return f
}

func randomEmail() string {
	return "t-" + uuid.NewString() + "@example.org"
}

func (f *fixture) admin(t *testing.T) (id uuid.UUID, email string) {
	t.Helper()
	email = randomEmail()
	id, err := f.db.CreateAdmin(t.Context(), email, "hash-"+email, f.workspace, store.RoleOwner)
	if err != nil {
		t.Fatal(err)
	}
	return id, email
}

func (f *fixture) rows(t *testing.T, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := f.conn.QueryRow(t.Context(), sql, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestAdminTableChecks(t *testing.T) {
	f := newAdminFixture(t)
	user, _ := f.admin(t)
	insertUser := `INSERT INTO app.users (id, email, password_hash) VALUES ($1, $2, 'h')`
	insertSession := `INSERT INTO app.admin_sessions (id, user_id, token_hash, expires_at)
		VALUES ($1, $2, $3, now() + make_interval(secs => $4::double precision))`
	cases := map[string]struct {
		sql  string
		args []any
	}{
		"upper-case email":  {insertUser, []any{uuid.New(), "A-" + randomEmail()}},
		"space in email":    {insertUser, []any{uuid.New(), "a b-" + randomEmail()}},
		"email of 2":        {insertUser, []any{uuid.New(), "a@"}},
		"non-ASCII email":   {insertUser, []any{uuid.New(), "é-" + randomEmail()}},
		"short token hash":  {insertSession, []any{uuid.New(), user, random32()[:31], 60.0}},
		"expiry in advance": {insertSession, []any{uuid.New(), user, random32(), -60.0}},
		"unknown role": {
			`UPDATE app.workspace_members SET role = 'admin' WHERE user_id = $1`, []any{user},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := f.conn.Exec(t.Context(), tc.sql, tc.args...)
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != "23514" {
				t.Errorf("error = %v, want a check violation", err)
			}
		})
	}
}

func TestCreateAdmin(t *testing.T) {
	f := newAdminFixture(t)
	ctx := t.Context()
	id, email := f.admin(t)

	got, err := f.db.AdminByEmail(ctx, email)
	if want := (store.AdminCredentials{UserID: id, PasswordHash: "hash-" + email}); err != nil || got != want {
		t.Errorf("AdminByEmail() = %+v, %v; want %+v", got, err, want)
	}
	if n := f.rows(t, `SELECT count(*) FROM app.workspace_members
		WHERE workspace_id = $1 AND user_id = $2 AND role = 'owner'`, f.workspace, id); n != 1 {
		t.Errorf("%d owner rows, want 1", n)
	}
	if _, err := f.db.AdminByEmail(ctx, randomEmail()); !errors.Is(err, store.ErrAdminNotFound) {
		t.Errorf("unknown email: %v", err)
	}

	t.Run("taken email", func(t *testing.T) {
		other, err := f.db.CreateAdmin(ctx, email, "h", f.workspace, store.RoleOwner)
		if !errors.Is(err, store.ErrEmailTaken) || other != uuid.Nil {
			t.Fatalf("CreateAdmin() = %v, %v; want ErrEmailTaken", other, err)
		}
		if strings.Contains(err.Error(), email) {
			t.Errorf("the error holds the email: %v", err)
		}
		if n := f.rows(t, `SELECT count(*) FROM app.workspace_members WHERE workspace_id = $1`, f.workspace); n != 1 {
			t.Errorf("%d members, want 1", n)
		}
	})

	deleted := uuid.New()
	execSQL(t, f.conn, `INSERT INTO app.workspaces (id, name, deleted_at) VALUES ($1, 'gone', now())`, deleted)
	t.Cleanup(func() { execSQL(t, f.conn, `DELETE FROM app.workspaces WHERE id = $1`, deleted) })
	for name, workspace := range map[string]uuid.UUID{"unknown": uuid.New(), "deleted": deleted} {
		t.Run(name+" workspace", func(t *testing.T) {
			newEmail := randomEmail()
			if _, err := f.db.CreateAdmin(ctx, newEmail, "h", workspace, store.RoleOwner); !errors.Is(err, store.ErrWorkspaceNotFound) {
				t.Fatalf("CreateAdmin() = %v, want ErrWorkspaceNotFound", err)
			}
			if n := f.rows(t, `SELECT count(*) FROM app.users WHERE email = $1`, newEmail); n != 0 {
				t.Errorf("%d users left behind", n)
			}
		})
	}
}

func TestAdminSession(t *testing.T) {
	f := newAdminFixture(t)
	ctx := t.Context()
	user, email := f.admin(t)
	hash := random32()

	created, err := f.db.CreateAdminSession(ctx, user, hash, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	wantMemberships := []store.Membership{{WorkspaceID: f.workspace, Name: "store-test", Role: "owner"}}
	if created.UserID != user || created.Email != email || created.Expired || created.ID == uuid.Nil ||
		!reflect.DeepEqual(created.Memberships, wantMemberships) {
		t.Errorf("session = %+v", created)
	}
	if d := time.Until(created.ExpiresAt); d < 55*time.Minute || d > 65*time.Minute {
		t.Errorf("expires in %s", d)
	}
	got, err := f.db.AdminSessionByTokenHash(ctx, hash)
	if err != nil || got.ID != created.ID || !got.ExpiresAt.Equal(created.ExpiresAt) ||
		!reflect.DeepEqual(got.Memberships, wantMemberships) {
		t.Errorf("lookup = %+v, %v; want %+v", got, err, created)
	}
	if _, err := f.db.AdminSessionByTokenHash(ctx, random32()); !errors.Is(err, store.ErrAdminSessionNotFound) {
		t.Errorf("unknown hash: %v", err)
	}
	if _, err := f.db.CreateAdminSession(ctx, uuid.New(), random32(), time.Hour); !errors.Is(err, store.ErrAdminNotFound) {
		t.Errorf("unknown user: %v", err)
	}

	// Deleting twice is fine.
	for range 2 {
		if err := f.db.DeleteAdminSession(ctx, created.ID); err != nil {
			t.Errorf("DeleteAdminSession() = %v", err)
		}
	}
	if _, err := f.db.AdminSessionByTokenHash(ctx, hash); !errors.Is(err, store.ErrAdminSessionNotFound) {
		t.Errorf("deleted session: %v", err)
	}
}

func TestAdminSessionExpiryAndCleanup(t *testing.T) {
	f := newAdminFixture(t)
	ctx := t.Context()
	user, _ := f.admin(t)
	otherUser, _ := f.admin(t)
	session := func(user uuid.UUID) (uuid.UUID, []byte) {
		hash := random32()
		s, err := f.db.CreateAdminSession(ctx, user, hash, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		return s.ID, hash
	}
	expire := func(id uuid.UUID) {
		execSQL(t, f.conn, `UPDATE app.admin_sessions
			SET created_at = now() - interval '2 hours', expires_at = now() - interval '1 hour' WHERE id = $1`, id)
	}
	old, oldHash := session(user)
	_, liveHash := session(user)
	foreign, foreignHash := session(otherUser)
	expire(old)
	expire(foreign)

	if got, err := f.db.AdminSessionByTokenHash(ctx, oldHash); err != nil || !got.Expired {
		t.Errorf("expired session = %+v, %v", got, err)
	}
	session(user) // a new login

	if _, err := f.db.AdminSessionByTokenHash(ctx, oldHash); !errors.Is(err, store.ErrAdminSessionNotFound) {
		t.Errorf("the expired session of the user stayed: %v", err)
	}
	if got, err := f.db.AdminSessionByTokenHash(ctx, liveHash); err != nil || got.Expired {
		t.Errorf("the live session of the user: %+v, %v", got, err)
	}
	if got, err := f.db.AdminSessionByTokenHash(ctx, foreignHash); err != nil || !got.Expired {
		t.Errorf("the session of another user was touched: %+v, %v", got, err)
	}
}

func TestDisabledAdmin(t *testing.T) {
	f := newAdminFixture(t)
	ctx := t.Context()
	user, email := f.admin(t)
	hash := random32()
	if _, err := f.db.CreateAdminSession(ctx, user, hash, time.Hour); err != nil {
		t.Fatal(err)
	}
	execSQL(t, f.conn, `UPDATE app.users SET disabled_at = now() WHERE id = $1`, user)

	if _, err := f.db.AdminByEmail(ctx, email); !errors.Is(err, store.ErrAdminNotFound) {
		t.Errorf("AdminByEmail() = %v", err)
	}
	if _, err := f.db.CreateAdminSession(ctx, user, random32(), time.Hour); !errors.Is(err, store.ErrAdminNotFound) {
		t.Errorf("CreateAdminSession() = %v", err)
	}
	if _, err := f.db.AdminSessionByTokenHash(ctx, hash); !errors.Is(err, store.ErrAdminSessionNotFound) {
		t.Errorf("AdminSessionByTokenHash() = %v", err)
	}
	if _, err := f.db.CreateAdmin(ctx, email, "h", f.workspace, store.RoleOwner); !errors.Is(err, store.ErrEmailTaken) {
		t.Errorf("the email of a disabled user is free: %v", err)
	}
}

func TestAdminMemberships(t *testing.T) {
	f := newAdminFixture(t)
	ctx := t.Context()
	user, _ := f.admin(t)
	// The same name twice is ordered by ID. "zz-gone" is deleted.
	ids := []uuid.UUID{uuid.New(), uuid.New(), uuid.New()}
	slices.SortFunc(ids, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
	gone := uuid.New()
	for id, name := range map[uuid.UUID]string{ids[0]: "b", ids[1]: "b", ids[2]: "a", gone: "zz-gone"} {
		execSQL(t, f.conn, `INSERT INTO app.workspaces (id, name) VALUES ($1, $2)`, id, name)
		execSQL(t, f.conn, `INSERT INTO app.workspace_members (workspace_id, user_id, role) VALUES ($1, $2, 'editor')`,
			id, user)
		t.Cleanup(func() {
			execSQL(t, f.conn, `DELETE FROM app.workspace_members WHERE workspace_id = $1`, id)
			execSQL(t, f.conn, `DELETE FROM app.workspaces WHERE id = $1`, id)
		})
	}
	execSQL(t, f.conn, `UPDATE app.workspaces SET deleted_at = now() WHERE id = $1`, gone)

	session, err := f.db.CreateAdminSession(ctx, user, random32(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	want := []store.Membership{
		{WorkspaceID: ids[2], Name: "a", Role: "editor"},
		{WorkspaceID: ids[0], Name: "b", Role: "editor"},
		{WorkspaceID: ids[1], Name: "b", Role: "editor"},
		{WorkspaceID: f.workspace, Name: "store-test", Role: "owner"},
	}
	if !reflect.DeepEqual(session.Memberships, want) {
		t.Errorf("memberships = %+v, want %+v", session.Memberships, want)
	}
}

func TestAdminWithoutMembershipsAndDeletedUser(t *testing.T) {
	f := newAdminFixture(t)
	ctx := t.Context()
	user, _ := f.admin(t)
	hash := random32()
	if _, err := f.db.CreateAdminSession(ctx, user, hash, time.Hour); err != nil {
		t.Fatal(err)
	}
	// The cleanup of the fixture finds users by membership, so this one deletes its own.
	t.Cleanup(func() {
		execSQL(t, f.conn, `DELETE FROM app.users WHERE id = $1`, user)
	})
	execSQL(t, f.conn, `DELETE FROM app.workspace_members WHERE user_id = $1`, user)

	got, err := f.db.AdminSessionByTokenHash(context.WithoutCancel(ctx), hash)
	if err != nil || got.Memberships == nil || len(got.Memberships) != 0 {
		t.Errorf("session = %+v, %v; want an empty, not nil, list", got, err)
	}

	execSQL(t, f.conn, `INSERT INTO app.workspace_members (workspace_id, user_id, role) VALUES ($1, $2, 'owner')`,
		f.workspace, user)
	execSQL(t, f.conn, `DELETE FROM app.users WHERE id = $1`, user)
	for _, table := range []string{"app.admin_sessions", "app.workspace_members"} {
		if n := f.rows(t, `SELECT count(*) FROM `+table+` WHERE user_id = $1`, user); n != 0 {
			t.Errorf("%s has %d rows of the deleted user", table, n)
		}
	}
}
