package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/apikey"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/catalog"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/pii"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/store"
)

// Argument errors are reported before config.Load, so before any database access: the
// getenv passed here fails the test if anything reads the environment.
func TestIssueKeyRejectsBadArgs(t *testing.T) {
	cases := map[string]struct {
		args    []string
		wantErr string
	}{
		"invalid workspace id": {args: []string{"--workspace-id", "not-a-uuid"}, wantErr: "--workspace-id"},
		"empty name":           {args: []string{"--name", ""}, wantErr: "--name"},
		"blank name":           {args: []string{"--name", "   "}, wantErr: "--name"},
		"extra argument":       {args: []string{"extra"}, wantErr: "unexpected arguments"},
		"extra after flags":    {args: []string{"--name", "dev", "extra"}, wantErr: "unexpected arguments"},
		"unknown flag":         {args: []string{"--key", "x"}, wantErr: "not defined"},
		"flag without value":   {args: []string{"--name"}, wantErr: "needs an argument"},
		"unknown pii mode":     {args: []string{"--pii-mode", "strict"}, wantErr: "--pii-mode"},
		"empty pii mode":       {args: []string{"--pii-mode", ""}, wantErr: "--pii-mode"},
		"upper-case pii mode":  {args: []string{"--pii-mode", "BLOCK"}, wantErr: "--pii-mode"},
		"pii mode with others": {
			args:    []string{"--workspace-id", "0193a1f0-9d12-7c33-a1b2-6f8e9d0c1b2a", "--name", "x", "--pii-mode=none"},
			wantErr: "--pii-mode",
		},
		"pii mode without value": {args: []string{"--pii-mode"}, wantErr: "needs an argument"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			getenv := func(k string) string {
				t.Errorf("getenv(%q) called: config loaded despite bad arguments", k)
				return ""
			}
			var stdout, stderr bytes.Buffer
			err := issueKey(t.Context(), tc.args, getenv, &stdout, &stderr)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("issueKey(%q) = %v, want an error containing %q", tc.args, err, tc.wantErr)
			}
			if stdout.Len() != 0 {
				t.Errorf("stdout = %q, want empty", stdout.String())
			}
		})
	}
}

// A bad GATEWAY_DATABASE_URL stops issue-key before it opens the store.
func TestIssueKeyRejectsBadConfig(t *testing.T) {
	getenv := func(k string) string {
		return map[string]string{"GATEWAY_DATABASE_URL": "postgres://u:secretpw@h:bad-port/db"}[k]
	}
	var stdout, stderr bytes.Buffer
	err := issueKey(t.Context(), nil, getenv, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "config") {
		t.Fatalf("issueKey = %v, want a config error", err)
	}
	if strings.Contains(err.Error(), "secretpw") {
		t.Errorf("error leaks the password: %v", err)
	}
	if stdout.Len() != 0 {
		t.Errorf("stdout = %q, want empty", stdout.String())
	}
}

func TestParseWorkspaceID(t *testing.T) {
	const given = "0193a1f0-9d12-7c33-a1b2-6f8e9d0c1b2a"
	id, err := parseWorkspaceID(given)
	if err != nil || id.String() != given {
		t.Errorf("parseWorkspaceID(%q) = %v, %v", given, id, err)
	}

	a, errA := parseWorkspaceID("")
	b, errB := parseWorkspaceID("")
	if errA != nil || errB != nil || a.Version() != 7 || a == b {
		t.Errorf("parseWorkspaceID(\"\") = %v, %v and %v, %v; want two fresh UUIDv7", a, errA, b, errB)
	}

	for _, bad := range []string{"not-a-uuid", "0193a1f0", "0193a1f0-9d12-7c33-a1b2-6f8e9d0c1b2g"} {
		if _, err := parseWorkspaceID(bad); err == nil || !strings.Contains(err.Error(), bad) {
			t.Errorf("parseWorkspaceID(%q) = %v, want an error quoting the value", bad, err)
		}
	}
}

// fakeIssuer records the calls of issue.
type fakeIssuer struct {
	appID, keyID   uuid.UUID
	appErr, keyErr error

	gotWorkspace uuid.UUID
	gotName      string
	gotMode      pii.Mode
	gotPolicy    catalog.Policy
	keyCalled    bool
	gotAppID     uuid.UUID
	gotPrefix    string
	gotHash      []byte
}

func (f *fakeIssuer) CreateApplication(_ context.Context, workspaceID uuid.UUID, name string, piiMode pii.Mode,
	policy catalog.Policy,
) (uuid.UUID, error) {
	f.gotWorkspace, f.gotName, f.gotMode, f.gotPolicy = workspaceID, name, piiMode, policy
	if f.appErr != nil {
		return uuid.Nil, f.appErr
	}
	return f.appID, nil
}

func (f *fakeIssuer) CreateKey(_ context.Context, applicationID uuid.UUID, displayPrefix string, keyHash []byte) (uuid.UUID, error) {
	f.keyCalled = true
	f.gotAppID, f.gotPrefix, f.gotHash = applicationID, displayPrefix, keyHash
	if f.keyErr != nil {
		return uuid.Nil, f.keyErr
	}
	return f.keyID, nil
}

func TestIssue(t *testing.T) {
	f := &fakeIssuer{appID: uuid.Must(uuid.NewV7()), keyID: uuid.Must(uuid.NewV7())}
	workspace := uuid.Must(uuid.NewV7())
	var stdout, stderr bytes.Buffer
	if err := issue(t.Context(), f, workspace, "my-app", pii.ModeBlock, catalog.Policy{}, &stdout, &stderr); err != nil {
		t.Fatalf("issue = %v", err)
	}

	out := stdout.String()
	if !strings.HasSuffix(out, "\n") || strings.Count(out, "\n") != 1 {
		t.Fatalf("stdout = %q, want exactly one line", out)
	}
	key := strings.TrimSuffix(out, "\n")
	if !strings.HasPrefix(key, apikey.Prefix) || strings.ContainsAny(key, " \t") {
		t.Errorf("stdout = %q, want the bare key", key)
	}

	if f.gotWorkspace != workspace || f.gotName != "my-app" || f.gotMode != pii.ModeBlock {
		t.Errorf("CreateApplication(%v, %q, %q), want (%v, %q, %q)",
			f.gotWorkspace, f.gotName, f.gotMode, workspace, "my-app", pii.ModeBlock)
	}
	if f.gotAppID != f.appID {
		t.Errorf("CreateKey application = %v, want the created %v", f.gotAppID, f.appID)
	}
	if !bytes.Equal(f.gotHash, apikey.Hash(key)) {
		t.Errorf("CreateKey hash = %x, want apikey.Hash(key) %x", f.gotHash, apikey.Hash(key))
	}
	if len(key) < apikey.DisplayLen || f.gotPrefix != key[:apikey.DisplayLen] {
		t.Errorf("CreateKey prefix = %q, want the key's first %d characters", f.gotPrefix, apikey.DisplayLen)
	}

	errOut := stderr.String()
	if strings.Contains(errOut, key) || strings.Contains(errOut, strings.TrimPrefix(key, apikey.Prefix)) {
		t.Errorf("stderr contains the key:\n%s", errOut)
	}
	for _, want := range []string{
		"workspace_id=" + workspace.String(),
		"application_id=" + f.appID.String(),
		"key_id=" + f.keyID.String(),
		"key_prefix=" + f.gotPrefix,
		"pii_mode=block\n",
	} {
		if !strings.Contains(errOut, want) {
			t.Errorf("stderr lacks %q:\n%s", want, errOut)
		}
	}
}

func TestIssueErrors(t *testing.T) {
	errDB := errors.New("store: boom")
	cases := map[string]struct {
		f             *fakeIssuer
		wantKeyCalled bool
	}{
		"create application fails": {f: &fakeIssuer{appErr: errDB}},
		"create key fails":         {f: &fakeIssuer{appID: uuid.Must(uuid.NewV7()), keyErr: errDB}, wantKeyCalled: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			err := issue(t.Context(), tc.f, uuid.Must(uuid.NewV7()), "dev", pii.ModeRedact, catalog.Policy{}, &stdout, &stderr)
			if !errors.Is(err, errDB) {
				t.Errorf("issue = %v, want %v", err, errDB)
			}
			if tc.f.keyCalled != tc.wantKeyCalled {
				t.Errorf("CreateKey called = %v, want %v", tc.f.keyCalled, tc.wantKeyCalled)
			}
			if stdout.Len() != 0 {
				t.Errorf("stdout = %q, want empty: no key without a stored hash", stdout.String())
			}
			if strings.Contains(stderr.String(), apikey.Prefix) {
				t.Errorf("stderr = %q, want no key material", stderr.String())
			}
		})
	}
}

type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, errors.New("closed pipe") }

func TestIssueStdoutFailure(t *testing.T) {
	f := &fakeIssuer{appID: uuid.Must(uuid.NewV7()), keyID: uuid.Must(uuid.NewV7())}
	var stderr bytes.Buffer
	err := issue(t.Context(), f, uuid.Must(uuid.NewV7()), "dev", pii.ModeRedact, catalog.Policy{}, failWriter{}, &stderr)
	if err == nil || !strings.Contains(err.Error(), "print key") {
		t.Errorf("issue = %v, want the print error", err)
	}
}

// Without --pii-mode the application gets redact: the help shows the default, and the
// default passes validation (issue-key goes on to load the config).
func TestIssueKeyPIIModeDefault(t *testing.T) {
	t.Run("help shows the default", func(t *testing.T) {
		getenv := func(k string) string {
			t.Errorf("getenv(%q) called for --help", k)
			return ""
		}
		var stdout, stderr bytes.Buffer
		err := issueKey(t.Context(), []string{"-h"}, getenv, &stdout, &stderr)
		if !errors.Is(err, flag.ErrHelp) {
			t.Fatalf("issueKey(-h) = %v, want flag.ErrHelp", err)
		}
		if out := stderr.String(); !strings.Contains(out, "-pii-mode") || !strings.Contains(out, `(default "redact")`) {
			t.Errorf("help lacks the pii-mode flag with default redact:\n%s", out)
		}
	})

	// A bad database URL stops issue-key at the config, after the flags were accepted.
	for _, args := range [][]string{nil, {"--pii-mode", "off"}, {"--pii-mode", "redact"}, {"--pii-mode=block"}} {
		t.Run(fmt.Sprint(args), func(t *testing.T) {
			read := false
			getenv := func(k string) string {
				read = true
				return map[string]string{"GATEWAY_DATABASE_URL": "postgres://u:secretpw@h:bad-port/db"}[k]
			}
			var stdout, stderr bytes.Buffer
			err := issueKey(t.Context(), args, getenv, &stdout, &stderr)
			if err == nil || !strings.Contains(err.Error(), "config") || strings.Contains(err.Error(), "pii") {
				t.Errorf("issueKey(%q) = %v, want the config error, not a --pii-mode one", args, err)
			}
			if !read {
				t.Error("config not loaded: the pii mode was refused")
			}
		})
	}
}

// TestIssueKeyWithStore issues keys on the real store and reads the mode back. It needs
// PostgreSQL with the gateway migrations (scripts/test-db.sh) and skips without
// GATEWAY_TEST_DATABASE_URL.
func TestIssueKeyWithStore(t *testing.T) {
	dsn := os.Getenv("GATEWAY_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("GATEWAY_TEST_DATABASE_URL is not set")
	}
	db, err := store.Open(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)

	cases := map[string]struct {
		args []string
		want pii.Mode
	}{
		"default": {args: nil, want: pii.ModeRedact},
		"off":     {args: []string{"--pii-mode", "off"}, want: pii.ModeOff},
		"block":   {args: []string{"--pii-mode", "block"}, want: pii.ModeBlock},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			getenv := func(k string) string {
				return map[string]string{"GATEWAY_DATABASE_URL": dsn}[k]
			}
			var stdout, stderr bytes.Buffer
			if err := issueKey(t.Context(), append([]string{"--name", "issuekey-test"}, tc.args...),
				getenv, &stdout, &stderr); err != nil {
				t.Fatalf("issueKey = %v; stderr %s", err, stderr.String())
			}
			if want := "pii_mode=" + string(tc.want) + "\n"; !strings.Contains(stderr.String(), want) {
				t.Errorf("stderr lacks %q:\n%s", want, stderr.String())
			}
			p, err := db.LookupKey(t.Context(), apikey.Hash(strings.TrimSpace(stdout.String())))
			if err != nil {
				t.Fatalf("LookupKey = %v", err)
			}
			if p.PIIMode != tc.want {
				t.Errorf("pii_mode = %q, want %q", p.PIIMode, tc.want)
			}
		})
	}
}

// issue passes every mode through unchanged and prints it last on the stderr line.
func TestIssuePIIMode(t *testing.T) {
	for _, mode := range []pii.Mode{pii.ModeOff, pii.ModeRedact, pii.ModeBlock} {
		t.Run(string(mode), func(t *testing.T) {
			f := &fakeIssuer{appID: uuid.Must(uuid.NewV7()), keyID: uuid.Must(uuid.NewV7())}
			var stdout, stderr bytes.Buffer
			if err := issue(t.Context(), f, uuid.Must(uuid.NewV7()), "dev", mode, catalog.Policy{}, &stdout, &stderr); err != nil {
				t.Fatalf("issue = %v", err)
			}
			if f.gotMode != mode {
				t.Errorf("CreateApplication mode = %q, want %q", f.gotMode, mode)
			}
			first, _, _ := strings.Cut(stderr.String(), "\n")
			if !strings.HasSuffix(first, " pii_mode="+string(mode)) {
				t.Errorf("stderr line = %q, want it to end with pii_mode=%s", first, mode)
			}
		})
	}
}
