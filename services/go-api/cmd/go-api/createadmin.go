package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"time"

	"github.com/google/uuid"

	"github.com/dmitrycham/llm-gateway/services/go-api/internal/adminauth"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/config"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/password"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/store"
)

const (
	createAdminCommand = "create-admin"
	createAdminTimeout = 10 * time.Second
)

// adminCreator stores a new administrator; *store.Store in production.
type adminCreator interface {
	CreateAdmin(ctx context.Context, email, passwordHash string, workspaceID uuid.UUID, role string) (uuid.UUID, error)
}

// createAdmin runs `go-api create-admin --email <email> --workspace-id <uuid> [--role <role>]`: it
// creates an administrator with a role in an existing workspace. The password is generated, because
// one given as an argument would stay in the shell history and the process list. It goes to stdout
// and is never shown again (only its hash is stored); everything else goes to stderr.
func createAdmin(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet(createAdminCommand, flag.ContinueOnError)
	fs.SetOutput(stderr)
	emailFlag := fs.String("email", "", "email of the new administrator (required)")
	workspace := fs.String("workspace-id", "", "UUID of an existing workspace (required)")
	role := fs.String("role", store.RoleOwner, "role in the workspace: owner or editor")
	if err := fs.Parse(args); err != nil {
		return err //nolint:wrapcheck // flag already printed it
	}
	if fs.NArg() > 0 {
		// Not quoted: somebody may have added a password.
		return errors.New("unexpected arguments: want only --email, --workspace-id and --role")
	}
	if *emailFlag == "" {
		return errors.New("--email is required")
	}
	email, ok := adminauth.NormalizeEmail(*emailFlag)
	if !ok {
		return errors.New("--email: want an email address of 3 to 254 ASCII characters")
	}
	if *workspace == "" {
		return errors.New("--workspace-id is required")
	}
	workspaceID, err := uuid.Parse(*workspace)
	if err != nil {
		return fmt.Errorf("--workspace-id: want a UUID, got %q", *workspace)
	}
	if *role != store.RoleOwner && *role != store.RoleEditor {
		return fmt.Errorf("--role: want %s or %s, got %q", store.RoleOwner, store.RoleEditor, *role)
	}

	cfg, err := config.Load(getenv)
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	if cfg.DatabaseURL == "" {
		return errors.New(config.Prefix + "DATABASE_URL is not set")
	}
	ctx, cancel := context.WithTimeout(ctx, createAdminTimeout)
	defer cancel()
	db, err := store.Open(ctx, cfg.DatabaseURL, 1)
	if err != nil {
		return err //nolint:wrapcheck // already prefixed
	}
	defer db.Close()
	return addAdmin(ctx, db, email, workspaceID, *role, stdout, stderr)
}

// addAdmin creates the administrator with a new password, then prints it.
func addAdmin(ctx context.Context, db adminCreator, email string, workspaceID uuid.UUID, role string,
	stdout, stderr io.Writer,
) error {
	generated := password.Generate()
	hash, err := password.Hash(generated)
	if err != nil {
		return err //nolint:wrapcheck // already prefixed
	}
	userID, err := db.CreateAdmin(ctx, email, hash, workspaceID, role)
	switch {
	case errors.Is(err, store.ErrEmailTaken):
		return errors.New("an administrator with this email already exists")
	case errors.Is(err, store.ErrWorkspaceNotFound):
		return fmt.Errorf("workspace %s does not exist or is deleted", workspaceID)
	case err != nil:
		return err //nolint:wrapcheck // already prefixed
	}
	_, _ = fmt.Fprintf(stderr, "user_id=%s workspace_id=%s role=%s\n", userID, workspaceID, role)
	_, _ = fmt.Fprintln(stderr, "The password is shown once and cannot be recovered:")
	if _, err := fmt.Fprintln(stdout, generated); err != nil {
		// The user is committed: running the command again would only say that the email is taken.
		return fmt.Errorf("print password: %w: the administrator exists with user_id %s, but the password is lost: "+
			"delete the user (README of go-api) and create it again", err, userID)
	}
	return nil
}
