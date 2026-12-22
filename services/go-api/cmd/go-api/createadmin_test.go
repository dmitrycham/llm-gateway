package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/dmitrycham/llm-gateway/services/go-api/internal/password"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/store"
)

const (
	adminEmail     = "marker@example.org"
	adminWorkspace = "0193a1f0-9d12-7c33-a1b2-6f8e9d0c1b2a"
)

// Argument errors are reported before config.Load, so before any database access: the getenv
// passed here fails the test if anything reads the environment.
func TestCreateAdminRejectsBadArgs(t *testing.T) {
	email := []string{"--email", adminEmail}
	workspace := []string{"--workspace-id", adminWorkspace}
	both := append(append([]string{}, email...), workspace...)
	cases := map[string]struct {
		args    []string
		wantErr string
	}{
		"nothing":              {nil, "--email is required"},
		"no email":             {workspace, "--email is required"},
		"empty email":          {[]string{"--email", "", "--workspace-id", adminWorkspace}, "--email is required"},
		"bad email":            {[]string{"--email", "SECRETMARKER", "--workspace-id", adminWorkspace}, "--email"},
		"display name":         {[]string{"--email", "SECRETMARKER <a@b.org>"}, "--email"},
		"no workspace":         {email, "--workspace-id is required"},
		"bad workspace":        {append([]string{"--workspace-id", "nope"}, email...), "--workspace-id"},
		"extra argument":       {append(append([]string{}, both...), "SECRETMARKER"), "unexpected arguments"},
		"password flag":        {[]string{"--password", "SECRETMARKER"}, "not defined"},
		"flag without a value": {[]string{"--email"}, "needs an argument"},
		"unknown role":         {append([]string{"--role", "admin"}, both...), `--role: want owner or editor, got "admin"`},
		"empty role":           {append([]string{"--role", ""}, both...), "--role"},
		"upper-case role":      {append([]string{"--role", "Editor"}, both...), "--role"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			getenv := func(k string) string {
				t.Errorf("getenv(%q) called: config loaded despite bad arguments", k)
				return ""
			}
			var stdout, stderr bytes.Buffer
			err := createAdmin(t.Context(), tc.args, getenv, &stdout, &stderr)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("createAdmin(%q) = %v, want an error containing %q", tc.args, err, tc.wantErr)
			}
			if strings.Contains(err.Error(), "SECRETMARKER") {
				t.Errorf("the error quotes the argument: %v", err)
			}
			if stdout.Len() != 0 {
				t.Errorf("stdout = %q, want empty", stdout.String())
			}
		})
	}
}

func TestCreateAdminHelp(t *testing.T) {
	var stdout, stderr bytes.Buffer
	err := createAdmin(t.Context(), []string{"-h"}, func(string) string { return "" }, &stdout, &stderr)
	if !errors.Is(err, flag.ErrHelp) || stdout.Len() != 0 || !strings.Contains(stderr.String(), "-workspace-id") {
		t.Errorf("createAdmin(-h) = %v, stdout %q, stderr %q", err, stdout.String(), stderr.String())
	}
}

func TestCreateAdminRejectsBadConfig(t *testing.T) {
	cases := map[string]struct {
		vars    map[string]string
		wantErr string
	}{
		"no database URL": {nil, "GO_API_DATABASE_URL is not set"},
		"bad database URL": {
			map[string]string{"GO_API_DATABASE_URL": "postgres://u:secretpw@h:bad-port/db"}, "config",
		},
		"unreachable database": {
			map[string]string{"GO_API_DATABASE_URL": "postgres://u:secretpw@127.0.0.1:1/db?connect_timeout=1"}, "store:",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			err := createAdmin(t.Context(), []string{"--email", adminEmail, "--workspace-id", adminWorkspace},
				func(k string) string { return tc.vars[k] }, &stdout, &stderr)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("createAdmin() = %v, want an error containing %q", err, tc.wantErr)
			}
			if strings.Contains(err.Error(), "secretpw") || strings.Contains(err.Error(), adminEmail) {
				t.Errorf("the error holds a secret or the email: %v", err)
			}
			if stdout.Len() != 0 {
				t.Errorf("stdout = %q, want empty", stdout.String())
			}
		})
	}
}

// Each valid role, and none, gets past the argument checks to the database settings.
func TestCreateAdminAcceptsRoles(t *testing.T) {
	for name, role := range map[string][]string{
		"default": nil, "owner": {"--role", "owner"}, "editor": {"--role", "editor"},
	} {
		t.Run(name, func(t *testing.T) {
			args := append([]string{"--email", adminEmail, "--workspace-id", adminWorkspace}, role...)
			var stdout, stderr bytes.Buffer
			err := createAdmin(t.Context(), args, func(string) string { return "" }, &stdout, &stderr)
			if err == nil || !strings.Contains(err.Error(), "GO_API_DATABASE_URL is not set") {
				t.Errorf("createAdmin(%q) = %v, want it to reach the database settings", args, err)
			}
		})
	}
}

type fakeCreator struct {
	id          uuid.UUID
	err         error
	email, hash string
	workspace   uuid.UUID
	role        string
}

func (f *fakeCreator) CreateAdmin(_ context.Context, email, hash string, workspace uuid.UUID, role string,
) (uuid.UUID, error) {
	f.email, f.hash, f.workspace, f.role = email, hash, workspace, role
	if f.err != nil {
		return uuid.Nil, f.err
	}
	return f.id, nil
}

func TestAddAdmin(t *testing.T) {
	for _, role := range []string{store.RoleOwner, store.RoleEditor} {
		t.Run(role, func(t *testing.T) { checkAddAdmin(t, role) })
	}
}

func checkAddAdmin(t *testing.T, role string) {
	t.Helper()
	f := &fakeCreator{id: uuid.New()}
	workspace := uuid.New()
	var stdout, stderr bytes.Buffer
	if err := addAdmin(t.Context(), f, adminEmail, workspace, role, &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	out := stdout.String()
	given := strings.TrimSuffix(out, "\n")
	if !strings.HasSuffix(out, "\n") || len(given) != 32 || strings.ContainsAny(given, " \n\t") {
		t.Fatalf("stdout = %q, want the bare password on one line", out)
	}
	if ok, err := password.Verify(given, f.hash); err != nil || !ok {
		t.Errorf("the printed password does not match the stored hash: %v, %v", ok, err)
	}
	if f.email != adminEmail || f.workspace != workspace || f.role != role {
		t.Errorf("CreateAdmin(%q, %v, %q)", f.email, f.workspace, f.role)
	}
	errOut := stderr.String()
	for _, want := range []string{
		"user_id=" + f.id.String(), "workspace_id=" + workspace.String(), "role=" + role,
		"The password is shown once and cannot be recovered:",
	} {
		if !strings.Contains(errOut, want) {
			t.Errorf("stderr lacks %q: %s", want, errOut)
		}
	}
	if strings.Contains(errOut, given) || strings.Contains(errOut, f.hash) {
		t.Errorf("stderr holds the password or its hash: %s", errOut)
	}
}

func TestAddAdminErrors(t *testing.T) {
	errDB := errors.New("store: boom")
	workspace := uuid.New()
	cases := map[string]struct {
		err  error
		want string
	}{
		"taken email":       {store.ErrEmailTaken, "an administrator with this email already exists"},
		"unknown workspace": {store.ErrWorkspaceNotFound, "workspace " + workspace.String() + " does not exist or is deleted"},
		"database":          {errDB, "store: boom"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			err := addAdmin(t.Context(), &fakeCreator{err: tc.err}, adminEmail, workspace, "owner", &stdout, &stderr)
			if err == nil || err.Error() != tc.want {
				t.Errorf("addAdmin() = %v, want %q", err, tc.want)
			}
			if stdout.Len() != 0 || stderr.Len() != 0 {
				t.Errorf("output despite the error: %q %q", stdout.String(), stderr.String())
			}
		})
	}
}

type closedWriter struct{}

func (closedWriter) Write([]byte) (int, error) { return 0, errors.New("closed pipe") }

// The administrator is committed by then: the error must say so and name the user to delete.
func TestAddAdminStdoutFailure(t *testing.T) {
	var stderr bytes.Buffer
	f := &fakeCreator{id: uuid.New()}
	err := addAdmin(t.Context(), f, adminEmail, uuid.New(), "owner", closedWriter{}, &stderr)
	if err == nil {
		t.Fatal("addAdmin() = nil, want the print error")
	}
	for _, want := range []string{
		"print password", "closed pipe", "the administrator exists", "user_id " + f.id.String(), "password is lost",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error lacks %q: %v", want, err)
		}
	}
	if strings.Contains(err.Error(), adminEmail) || strings.Contains(err.Error(), f.hash) {
		t.Errorf("the error holds the email or the hash: %v", err)
	}
}

func TestRunCommand(t *testing.T) {
	cases := map[string]struct {
		args    []string
		wantErr string
	}{
		"unknown":          {[]string{"serve"}, `unknown command "serve"`},
		"a flag":           {[]string{"--help"}, "unknown command"},
		"create-admin":     {[]string{"create-admin"}, "create-admin: --email is required"},
		"the email is low": {[]string{"create-admin", "--email", "bad"}, "create-admin: --email"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			err := runCommand(t.Context(), tc.args, func(string) string { return "" }, &stdout, &stderr)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("runCommand(%q) = %v, want %q", tc.args, err, tc.wantErr)
			}
			if stdout.Len() != 0 {
				t.Errorf("stdout = %q", stdout.String())
			}
		})
	}
}

// TestCreateAdminWithStore runs the command on the real store. It needs PostgreSQL with the app
// migrations (scripts/test-db.sh) and skips without GO_API_TEST_DATABASE_URL.
func TestCreateAdminWithStore(t *testing.T) {
	dsn := os.Getenv("GO_API_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("GO_API_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	workspace := uuid.New()
	email := "t-" + uuid.NewString() + "@example.org"
	t.Cleanup(func() {
		done := context.WithoutCancel(ctx)
		if _, err := conn.Exec(done, `DELETE FROM app.users WHERE email = $1`, email); err != nil {
			t.Error(err)
		}
		if _, err := conn.Exec(done, `DELETE FROM app.workspaces WHERE id = $1`, workspace); err != nil {
			t.Error(err)
		}
		_ = conn.Close(done)
	})
	if _, err := conn.Exec(ctx, `INSERT INTO app.workspaces (id, name) VALUES ($1, 'cmd-test')`, workspace); err != nil {
		t.Fatal(err)
	}
	getenv := func(k string) string { return map[string]string{"GO_API_DATABASE_URL": dsn}[k] }
	run := func(email string, workspace uuid.UUID, extra ...string) (string, error) {
		var stdout, stderr bytes.Buffer
		args := append([]string{"--email", email, "--workspace-id", workspace.String()}, extra...)
		err := createAdmin(ctx, args, getenv, &stdout, &stderr)
		return stdout.String(), err
	}

	// The upper-case email is stored in lowercase.
	out, err := run(strings.ToUpper(email), workspace)
	if err != nil {
		t.Fatal(err)
	}
	var hash string
	if err := conn.QueryRow(ctx, `SELECT u.password_hash FROM app.users u
		JOIN app.workspace_members m ON m.user_id = u.id AND m.role = 'owner'
		WHERE u.email = $1 AND m.workspace_id = $2`, email, workspace).Scan(&hash); err != nil {
		t.Fatal(err)
	}
	if ok, err := password.Verify(strings.TrimSuffix(out, "\n"), hash); err != nil || !ok {
		t.Errorf("the printed password does not match the stored hash: %v, %v", ok, err)
	}

	// --role editor, and one audit row per administrator. Audit rows stay: they cannot be deleted.
	editor := "e-" + email
	t.Cleanup(func() {
		if _, err := conn.Exec(context.WithoutCancel(ctx), `DELETE FROM app.users WHERE email = $1`, editor); err != nil {
			t.Error(err)
		}
	})
	// This cleanup runs before the one that closes conn.
	if _, err := run(editor, workspace, "--role", "editor"); err != nil {
		t.Fatal(err)
	}
	var editors, audited int
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM app.users u
		JOIN app.workspace_members m ON m.user_id = u.id AND m.role = 'editor'
		WHERE u.email = $1 AND m.workspace_id = $2`, editor, workspace).Scan(&editors); err != nil || editors != 1 {
		t.Errorf("%d editors, %v; want 1", editors, err)
	}
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM app.audit_log
		WHERE workspace_id = $1 AND action = 'admin.created'`, workspace).Scan(&audited); err != nil || audited != 2 {
		t.Errorf("%d audit rows, %v; want 2", audited, err)
	}

	for name, tc := range map[string]struct {
		email     string
		workspace uuid.UUID
		want      string
	}{
		"taken email":       {email, workspace, "already exists"},
		"unknown workspace": {"x-" + email, uuid.New(), "does not exist"},
	} {
		t.Run(name, func(t *testing.T) {
			out, err := run(tc.email, tc.workspace)
			if err == nil || !strings.Contains(err.Error(), tc.want) || out != "" {
				t.Errorf("createAdmin() = %v, stdout %q; want %q and no password", err, out, tc.want)
			}
			var n int
			if err := conn.QueryRow(ctx, `SELECT count(*) FROM app.users WHERE email LIKE '%' || $1`, email).
				Scan(&n); err != nil || n != 2 {
				t.Errorf("%d users, %v; want 2", n, err)
			}
		})
	}
}
