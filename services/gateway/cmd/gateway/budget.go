package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/config"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/store"
)

const (
	budgetCommand = "budget"
	budgetTimeout = 10 * time.Second
)

// budgetStore reads and sets budget limits; *store.Store in production.
type budgetStore interface {
	SetBudgetLimits(ctx context.Context, scope string, scopeID uuid.UUID, c store.LimitsChange,
		defaults store.Limits) (store.Limits, error)
	BudgetStatus(ctx context.Context, scope string, scopeID uuid.UUID) (store.BudgetStatus, error)
}

const budgetUsage = "usage: gateway budget set --scope workspace|site|indexing --scope-id <uuid> " +
	"[--usd <decimal>|off] [--tokens <n>|off]\n" +
	"       gateway budget show --scope workspace|site|indexing --scope-id <uuid>\n" +
	"The limits are monthly for workspace and indexing, daily for site (UTC)."

// budgetCmd runs `gateway budget set|show` against the database of GATEWAY_DATABASE_URL.
func budgetCmd(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) error {
	if len(args) == 0 || (args[0] != "set" && args[0] != "show") {
		_, _ = fmt.Fprintln(stderr, budgetUsage)
		return errors.New("want a subcommand: set or show")
	}
	cmd, err := parseBudgetArgs(args[0], args[1:], stderr)
	if err != nil {
		return err
	}
	cfg, err := config.Load(getenv)
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, budgetTimeout)
	defer cancel()
	db, err := store.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return err //nolint:wrapcheck // already prefixed
	}
	defer db.Close()
	return cmd.run(ctx, db, scopeDefaults(cfg, cmd.scope), stdout)
}

// scopeDefaults returns the configured default limits of a budget scope.
func scopeDefaults(cfg config.Config, scope string) store.Limits {
	switch scope {
	case store.ScopeSite:
		return cfg.BudgetSite
	case store.ScopeIndexing:
		return cfg.BudgetIndexing
	default:
		return cfg.BudgetWorkspace
	}
}

// budgetArgs is a parsed `gateway budget` command.
type budgetArgs struct {
	sub     string
	scope   string
	scopeID uuid.UUID
	// change holds --usd and --tokens, and which of them were given; set needs one.
	change store.LimitsChange
}

// parseBudgetArgs parses the flags of subcommand sub (set or show). --scope is workspace,
// site or indexing; --scope-id is the site's UUID for site, the workspace's for the others.
// set needs --usd, --tokens or both, with a decimal (USD), a non-negative integer (tokens)
// or off. A flag left out keeps the limit in force, so the store, which knows that limit,
// checks that at least one remains set.
func parseBudgetArgs(sub string, args []string, stderr io.Writer) (budgetArgs, error) {
	fs := flag.NewFlagSet(budgetCommand+" "+sub, flag.ContinueOnError)
	fs.SetOutput(stderr)
	scope := fs.String("scope", "", "budget scope: workspace or indexing (monthly), or site (daily, UTC)")
	scopeID := fs.String("scope-id", "", "UUID of the site for scope site, of the workspace for the others")
	var usd, tokens *string
	if sub == "set" {
		usd = fs.String("usd", "", "USD limit, monthly (daily for a site), a decimal such as 10 or 0.5, or off; left out: unchanged")
		tokens = fs.String("tokens", "", "token limit, monthly (daily for a site), or off; left out: unchanged")
	}
	if err := fs.Parse(args); err != nil {
		return budgetArgs{}, err //nolint:wrapcheck // flag already printed it
	}
	if fs.NArg() > 0 {
		return budgetArgs{}, fmt.Errorf("unexpected arguments: %v", fs.Args())
	}
	a := budgetArgs{sub: sub, scope: *scope}
	if !slices.Contains(store.Scopes, a.scope) {
		return budgetArgs{}, fmt.Errorf("--scope: want one of %v, got %q", store.Scopes, a.scope)
	}
	id, err := uuid.Parse(*scopeID)
	if err != nil || len(*scopeID) != 36 {
		return budgetArgs{}, fmt.Errorf("--scope-id: want a UUID, got %q", *scopeID)
	}
	a.scopeID = id
	if sub != "set" {
		return a, nil
	}
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "usd":
			a.change.SetUSD = true
		case "tokens":
			a.change.SetTokens = true
		}
	})
	if !a.change.SetUSD && !a.change.SetTokens {
		return budgetArgs{}, errors.New("set needs --usd, --tokens or both")
	}
	if a.change.SetUSD {
		if a.change.USD, err = config.ParseBudgetUSD(*usd); err != nil {
			return budgetArgs{}, fmt.Errorf("--usd: %w", err)
		}
	}
	if a.change.SetTokens {
		if a.change.Tokens, err = config.ParseBudgetTokens(*tokens); err != nil {
			return budgetArgs{}, fmt.Errorf("--tokens: %w", err)
		}
	}
	return a, nil
}

// run sets the limits (set) or prints the status (show) of the scope. defaults are the
// configured limits of the scope: set keeps the one whose flag is left out when the scope
// has neither stored limits nor a current period.
func (a budgetArgs) run(ctx context.Context, db budgetStore, defaults store.Limits, stdout io.Writer) error {
	if a.sub == "show" {
		st, err := db.BudgetStatus(ctx, a.scope, a.scopeID)
		if err != nil {
			return err //nolint:wrapcheck // already prefixed
		}
		return printBudgetStatus(stdout, a, st)
	}
	limits, err := db.SetBudgetLimits(ctx, a.scope, a.scopeID, a.change, defaults)
	if errors.Is(err, store.ErrNoLimit) {
		return errors.New("at least one limit (--usd or --tokens) must remain set")
	}
	if err != nil {
		return err //nolint:wrapcheck // already prefixed
	}
	return printLines(stdout,
		"scope", a.scope,
		"scope_id", a.scopeID.String(),
		"limit_usd", limitName(limits.USD),
		"limit_tokens", tokensName(limits.Tokens),
	)
}

// printBudgetStatus prints the stored limits and the current period, one key: value per
// line. A scope without limits of its own shows "default" (the gateway's env defaults
// apply to its next period); a scope without a current period shows "none".
func printBudgetStatus(w io.Writer, a budgetArgs, st store.BudgetStatus) error {
	kv := []string{"scope", a.scope, "scope_id", a.scopeID.String()}
	if st.Limits != nil {
		kv = append(kv, "limit_usd", limitName(st.Limits.USD), "limit_tokens", tokensName(st.Limits.Tokens))
	} else {
		kv = append(kv, "limit_usd", "default", "limit_tokens", "default")
	}
	if p := st.Period; p != nil {
		kv = append(kv,
			"period_start", p.Start,
			"period_limit_usd", limitName(p.Limits.USD),
			"period_limit_tokens", tokensName(p.Limits.Tokens),
			"reserved_usd", p.ReservedUSD,
			"spent_usd", p.SpentUSD,
			"reserved_tokens", strconv.FormatInt(p.ReservedTokens, 10),
			"spent_tokens", strconv.FormatInt(p.SpentTokens, 10),
		)
	} else {
		kv = append(kv, "period_start", "none")
	}
	return printLines(w, kv...)
}

// printLines prints key-value pairs as "key: value" lines.
func printLines(w io.Writer, kv ...string) error {
	for i := 0; i+1 < len(kv); i += 2 {
		if _, err := fmt.Fprintf(w, "%s: %s\n", kv[i], kv[i+1]); err != nil {
			return fmt.Errorf("print: %w", err)
		}
	}
	return nil
}
