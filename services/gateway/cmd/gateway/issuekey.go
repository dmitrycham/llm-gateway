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
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/catalog"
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
	CreateApplication(ctx context.Context, workspaceID uuid.UUID, name string, piiMode pii.Mode,
		policy catalog.Policy) (uuid.UUID, error)
	CreateKey(ctx context.Context, applicationID uuid.UUID, displayPrefix string, keyHash []byte) (uuid.UUID, error)
}

// issueKey runs `gateway issue-key [--workspace-id <uuid>] [--name <name>]
// [--pii-mode off|redact|block] [--local-only] [--allowed-providers <list>]`: it creates an
// application with one API key for development. --local-only and --allowed-providers set
// the application's data policy (spec §6.5): local models only, and a comma-separated list
// of providers such as "ollama,anthropic" (default: every provider). The key goes to
// stdout and is never shown again (only its hash is stored); the IDs, the key prefix and
// the policies go to stderr, so `KEY=$(gateway issue-key)` captures the key alone.
func issueKey(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet(issueKeyCommand, flag.ContinueOnError)
	fs.SetOutput(stderr)
	workspace := fs.String("workspace-id", "", "workspace UUID (default: a new UUIDv7)")
	name := fs.String("name", "dev", "application name")
	piiMode := fs.String("pii-mode", string(pii.ModeRedact),
		"personal data sent to cloud models: off, redact or block (ADR-016)")
	localOnly := fs.Bool("local-only", false, "data policy local_only: never call a cloud model")
	allowedProviders := fs.String("allowed-providers", "",
		fmt.Sprintf("comma-separated providers the application may use, of %v (default: all)", catalog.PolicyProviders))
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
	providers, err := catalog.ParseProviders(*allowedProviders)
	if err != nil {
		return fmt.Errorf("--allowed-providers: %w", err)
	}
	policy := catalog.Policy{LocalOnly: *localOnly, AllowedProviders: providers}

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
	return issue(ctx, db, workspaceID, *name, mode, policy, stdout, stderr)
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
	policy catalog.Policy, stdout, stderr io.Writer,
) error {
	appID, err := db.CreateApplication(ctx, workspaceID, name, piiMode, policy)
	if err != nil {
		return err //nolint:wrapcheck // already prefixed
	}
	key, prefix, hash := apikey.Generate()
	keyID, err := db.CreateKey(ctx, appID, prefix, hash)
	if err != nil {
		return err //nolint:wrapcheck // already prefixed
	}
	dataPolicy := store.DataPolicyCloudAllowed
	if policy.LocalOnly {
		dataPolicy = store.DataPolicyLocalOnly
	}
	_, _ = fmt.Fprintf(stderr,
		"workspace_id=%s application_id=%s key_id=%s key_prefix=%s data_policy=%s allowed_providers=%s pii_mode=%s\n",
		workspaceID, appID, keyID, prefix, dataPolicy, policy.ProvidersName(), piiMode)
	_, _ = fmt.Fprintln(stderr, "The key is shown once and cannot be recovered:")
	if _, err := fmt.Fprintln(stdout, key); err != nil {
		return fmt.Errorf("print key: %w", err)
	}
	return nil
}
