package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/apikey"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/config"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/pii"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/store"
)

const (
	issueKeyCommand = "issue-key"
	issueKeyTimeout = 10 * time.Second
)

// keyIssuer stores a new application and its key; *store.Store in production.
type keyIssuer interface {
	CreateApplication(ctx context.Context, workspaceID uuid.UUID, name string, piiMode pii.Mode) (uuid.UUID, error)
	CreateKey(ctx context.Context, applicationID uuid.UUID, displayPrefix string, keyHash []byte) (uuid.UUID, error)
}

// issueKey runs `gateway issue-key [--workspace-id <uuid>] [--name <name>]
// [--pii-mode off|redact|block]`: it creates an application with one API key for
// development. The key goes to stdout and is never
// shown again (only its hash is stored); the IDs and the key prefix go to stderr, so
// `KEY=$(gateway issue-key)` captures the key alone.
func issueKey(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet(issueKeyCommand, flag.ContinueOnError)
	fs.SetOutput(stderr)
	workspace := fs.String("workspace-id", "", "workspace UUID (default: a new UUIDv7)")
	name := fs.String("name", "dev", "application name")
	piiMode := fs.String("pii-mode", string(pii.ModeRedact),
		"personal data sent to cloud models: off, redact or block (ADR-016)")
	if err := fs.Parse(args); err != nil {
		return err //nolint:wrapcheck // flag already printed it
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected arguments: %v", fs.Args())
	}
	workspaceID, err := parseWorkspaceID(*workspace)
	if err != nil {
		return err
	}
	if strings.TrimSpace(*name) == "" {
		return errors.New("--name must not be empty")
	}
	mode, err := pii.ParseMode(*piiMode)
	if err != nil {
		return fmt.Errorf("--pii-mode: %w", err)
	}

	cfg, err := config.Load(getenv)
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, issueKeyTimeout)
	defer cancel()
	db, err := store.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return err //nolint:wrapcheck // already prefixed
	}
	defer db.Close()
	return issue(ctx, db, workspaceID, *name, mode, stdout, stderr)
}

func parseWorkspaceID(s string) (uuid.UUID, error) {
	if s == "" {
		return uuid.NewV7() //nolint:wrapcheck // fails only if crypto/rand does, which crashes first
	}
	id, err := uuid.Parse(s)
	if err != nil {
		return uuid.Nil, fmt.Errorf("--workspace-id: want a UUID, got %q", s)
	}
	return id, nil
}

// issue creates the application and the key, then prints them.
func issue(ctx context.Context, db keyIssuer, workspaceID uuid.UUID, name string, piiMode pii.Mode,
	stdout, stderr io.Writer,
) error {
	appID, err := db.CreateApplication(ctx, workspaceID, name, piiMode)
	if err != nil {
		return err //nolint:wrapcheck // already prefixed
	}
	key, prefix, hash := apikey.Generate()
	keyID, err := db.CreateKey(ctx, appID, prefix, hash)
	if err != nil {
		return err //nolint:wrapcheck // already prefixed
	}
	_, _ = fmt.Fprintf(stderr, "workspace_id=%s application_id=%s key_id=%s key_prefix=%s pii_mode=%s\n",
		workspaceID, appID, keyID, prefix, piiMode)
	_, _ = fmt.Fprintln(stderr, "The key is shown once and cannot be recovered:")
	if _, err := fmt.Fprintln(stdout, key); err != nil {
		return fmt.Errorf("print key: %w", err)
	}
	return nil
}
