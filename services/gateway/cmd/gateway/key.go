package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"strconv"
	"text/tabwriter"
	"time"

	"github.com/google/uuid"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/config"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/store"
)

const (
	keyCommand = "key"
	keyTimeout = 10 * time.Second
	// quotaDefault is the --per-minute value that gives a key the gateway's default quota.
	quotaDefault = "default"
)

// keyStore lists and changes API keys; *store.Store in production.
type keyStore interface {
	ListKeys(ctx context.Context, workspaceID uuid.NullUUID) ([]store.KeyInfo, error)
	RevokeKey(ctx context.Context, keyID uuid.UUID) (revokedAt time.Time, changed bool, err error)
	SetKeyQuota(ctx context.Context, keyID uuid.UUID, perMinute *int) error
}

const keyUsage = "usage: gateway key list [--workspace-id <uuid>]\n" +
	"       gateway key revoke --key-id <uuid>\n" +
	"       gateway key quota --key-id <uuid> --per-minute <n>|default\n" +
	"--key-id is the KEY_ID of the list, never the key itself."

// keyCmd runs `gateway key list|revoke|quota` against the database of GATEWAY_DATABASE_URL.
//
// No error or output repeats an argument that is not valid: an operator may have pasted the
// key itself there.
func keyCmd(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) error {
	if len(args) == 0 || !slices.Contains([]string{"list", "revoke", "quota"}, args[0]) {
		_, _ = fmt.Fprintln(stderr, keyUsage)
		return errors.New("want a subcommand: list, revoke or quota")
	}
	cmd, err := parseKeyArgs(args[0], args[1:], stderr)
	if err != nil {
		return err
	}
	cfg, err := config.Load(getenv)
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, keyTimeout)
	defer cancel()
	db, err := store.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return err //nolint:wrapcheck // already prefixed
	}
	defer db.Close()
	return cmd.run(ctx, db, cfg.KeyRequestsPerMinute, stdout)
}

// keyArgs is a parsed `gateway key` command.
type keyArgs struct {
	sub string
	// workspaceID filters list; invalid lists every key.
	workspaceID uuid.NullUUID
	// keyID is the key of revoke and quota.
	keyID uuid.UUID
	// perMinute is the new quota; nil is the gateway's default.
	perMinute *int
}

// parseKeyArgs parses the flags of subcommand sub (list, revoke or quota).
func parseKeyArgs(sub string, args []string, stderr io.Writer) (keyArgs, error) {
	fs := flag.NewFlagSet(keyCommand+" "+sub, flag.ContinueOnError)
	// The messages of flag quote the arguments, so only the usage is printed.
	fs.SetOutput(io.Discard)
	fs.Usage = func() { _, _ = fmt.Fprintln(stderr, keyUsage) }
	var workspaceID, keyID, perMinute string
	if sub == "list" {
		fs.StringVar(&workspaceID, "workspace-id", "", "")
	} else {
		fs.StringVar(&keyID, "key-id", "", "")
	}
	if sub == "quota" {
		fs.StringVar(&perMinute, "per-minute", "", "")
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return keyArgs{}, err //nolint:wrapcheck // holds no argument
		}
		return keyArgs{}, errors.New("unknown flag, or a flag without a value")
	}
	if fs.NArg() > 0 {
		return keyArgs{}, fmt.Errorf("unexpected arguments: %d", fs.NArg())
	}

	a := keyArgs{sub: sub}
	if sub == "list" {
		if workspaceID != "" {
			id, ok := parseFullUUID(workspaceID)
			if !ok {
				return keyArgs{}, errors.New("--workspace-id: want a UUID")
			}
			a.workspaceID = uuid.NullUUID{UUID: id, Valid: true}
		}
		return a, nil
	}
	id, ok := parseFullUUID(keyID)
	if !ok {
		return keyArgs{}, errors.New("--key-id: want the UUID of a key (KEY_ID of `gateway key list`), not the key itself")
	}
	a.keyID = id
	if sub == "quota" && perMinute != quotaDefault {
		n, err := strconv.Atoi(perMinute)
		if err != nil || n < 1 || n > config.MaxKeyRequestsPerMinute {
			return keyArgs{}, fmt.Errorf("--per-minute: want a whole number from 1 to %d, or %s",
				config.MaxKeyRequestsPerMinute, quotaDefault)
		}
		a.perMinute = &n
	}
	return a, nil
}

// parseFullUUID accepts only the 36-character form; uuid.Parse alone takes others too.
func parseFullUUID(s string) (uuid.UUID, bool) {
	id, err := uuid.Parse(s)
	return id, err == nil && len(s) == 36
}

// run executes the command. defaultPerMinute is the quota of a key without its own, for the
// output only.
func (a keyArgs) run(ctx context.Context, db keyStore, defaultPerMinute int, stdout io.Writer) error {
	switch a.sub {
	case "list":
		keys, err := db.ListKeys(ctx, a.workspaceID)
		if err != nil {
			return err //nolint:wrapcheck // already prefixed
		}
		return printKeys(stdout, keys, defaultPerMinute)
	case "revoke":
		revokedAt, changed, err := db.RevokeKey(ctx, a.keyID)
		if err != nil {
			return keyError(err)
		}
		status := "revoked"
		if !changed {
			status = "already revoked"
		}
		return printLines(stdout, "key_id", a.keyID.String(), "status", status, "revoked_at", utcTime(&revokedAt))
	default:
		if err := db.SetKeyQuota(ctx, a.keyID, a.perMinute); err != nil {
			return keyError(err)
		}
		return printLines(stdout, "key_id", a.keyID.String(),
			"requests_per_minute", perMinuteName(a.perMinute, defaultPerMinute))
	}
}

// keyError words the errors an operator can fix; any other is already prefixed.
func keyError(err error) error {
	switch {
	case errors.Is(err, store.ErrUnknownKeyID):
		return errors.New("no API key has this ID (see `gateway key list`)")
	case errors.Is(err, store.ErrKeyRevoked):
		return errors.New("the API key is revoked, so its quota cannot change")
	default:
		return err
	}
}

// printKeys prints a table with a header and one line per key. The application name is free
// text, so it is quoted: a line break or a control character cannot change the table.
func printKeys(w io.Writer, keys []store.KeyInfo, defaultPerMinute int) error {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	// Write errors of a tabwriter come back from Flush.
	_, _ = fmt.Fprintln(tw, "KEY_ID\tPREFIX\tAPPLICATION\tAPPLICATION_ID\tWORKSPACE_ID\tPER_MINUTE\tCREATED\tLAST_USED\tSTATUS")
	for _, k := range keys {
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%q\t%s\t%s\t%s\t%s\t%s\t%s\n",
			k.KeyID, k.Prefix, k.ApplicationName, k.ApplicationID, k.WorkspaceID,
			perMinuteName(k.RequestsPerMinute, defaultPerMinute),
			utcTime(&k.CreatedAt), utcTime(k.LastUsedAt), keyStatus(k))
	}
	if err := tw.Flush(); err != nil {
		return fmt.Errorf("print: %w", err)
	}
	return nil
}

// keyStatus is the STATUS column; a revoked key of a disabled application is revoked.
func keyStatus(k store.KeyInfo) string {
	switch {
	case k.RevokedAt != nil:
		return "revoked"
	case k.ApplicationDisabled:
		return "application disabled"
	default:
		return "active"
	}
}

// perMinuteName is a key's quota for the output, such as "100" or "60 (default)".
func perMinuteName(perMinute *int, defaultPerMinute int) string {
	if perMinute == nil {
		return fmt.Sprintf("%d (default)", defaultPerMinute)
	}
	return strconv.Itoa(*perMinute)
}

// utcTime is a time in UTC as RFC 3339; nil is "never".
func utcTime(t *time.Time) string {
	if t == nil {
		return "never"
	}
	return t.UTC().Format(time.RFC3339)
}
