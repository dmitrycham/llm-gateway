package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/apikey"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/store"
)

const testKeyID = "0193a1f0-9d12-7c33-a1b2-6f8e9d0c1b2b"

// noEnv fails the test when the environment is read: argument errors come before config.Load.
func noEnv(t *testing.T) func(string) string {
	return func(k string) string {
		t.Errorf("getenv(%q) called: config loaded despite bad arguments", k)
		return ""
	}
}

func TestKeyCmdRejectsBadArgs(t *testing.T) {
	quota := func(v string) []string { return []string{"quota", "--key-id", testKeyID, "--per-minute", v} }
	cases := map[string]struct {
		args    []string
		wantErr string
	}{
		"no subcommand":           {nil, "list, revoke or quota"},
		"unknown subcommand":      {[]string{"delete"}, "list, revoke or quota"},
		"list: extra argument":    {[]string{"list", "x"}, "unexpected arguments"},
		"list: unknown flag":      {[]string{"list", "--key-id", testKeyID}, "unknown flag"},
		"list: bad workspace":     {[]string{"list", "--workspace-id", "nope"}, "--workspace-id"},
		"list: urn workspace":     {[]string{"list", "--workspace-id", "urn:uuid:" + testKeyID}, "--workspace-id"},
		"list: flag w/o value":    {[]string{"list", "--workspace-id"}, "without a value"},
		"revoke: no key id":       {[]string{"revoke"}, "--key-id"},
		"revoke: empty key id":    {[]string{"revoke", "--key-id", ""}, "--key-id"},
		"revoke: bad key id":      {[]string{"revoke", "--key-id", "nope"}, "--key-id"},
		"revoke: braced key id":   {[]string{"revoke", "--key-id", "{" + testKeyID + "}"}, "--key-id"},
		"revoke: compact key id":  {[]string{"revoke", "--key-id", strings.ReplaceAll(testKeyID, "-", "")}, "--key-id"},
		"revoke: quota flag":      {[]string{"revoke", "--key-id", testKeyID, "--per-minute", "1"}, "unknown flag"},
		"revoke: extra argument":  {[]string{"revoke", "--key-id", testKeyID, "x"}, "unexpected arguments"},
		"quota: no key id":        {[]string{"quota", "--per-minute", "5"}, "--key-id"},
		"quota: no per minute":    {[]string{"quota", "--key-id", testKeyID}, "--per-minute"},
		"quota: zero":             {quota("0"), "--per-minute"},
		"quota: negative":         {quota("-1"), "--per-minute"},
		"quota: too large":        {quota("100001"), "--per-minute"},
		"quota: off":              {quota("off"), "--per-minute"},
		"quota: empty":            {quota(""), "--per-minute"},
		"quota: fraction":         {quota("1.5"), "--per-minute"},
		"quota: upper-case value": {quota("DEFAULT"), "--per-minute"},
		"quota: extra argument":   {append(quota("5"), "x"), "unexpected arguments"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			err := keyCmd(t.Context(), tc.args, noEnv(t), &stdout, &stderr)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("keyCmd(%q) = %v, want an error containing %q", tc.args, err, tc.wantErr)
			}
			if stdout.Len() != 0 {
				t.Errorf("stdout = %q, want empty", stdout.String())
			}
		})
	}
}

// Criterion 6: an operator may paste the key anywhere; nothing may repeat it.
func TestKeyCmdNeverRepeatsAKey(t *testing.T) {
	key, _, _ := apikey.Generate()
	cases := map[string][]string{
		"as subcommand":       {key},
		"as key id":           {"revoke", "--key-id", key},
		"as key id with =":    {"revoke", "--key-id=" + key},
		"as quota key id":     {"quota", "--key-id", key, "--per-minute", "5"},
		"as workspace id":     {"list", "--workspace-id", key},
		"as per minute":       {"quota", "--key-id", testKeyID, "--per-minute", key},
		"as extra argument":   {"revoke", "--key-id", testKeyID, key},
		"as list argument":    {"list", key},
		"as flag name":        {"revoke", "--" + key},
		"as value of unknown": {"list", "--key=" + key},
		"as bad flag syntax":  {"list", "---" + key},
		"with help":           {"revoke", "-h", key},
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			err := keyCmd(t.Context(), args, noEnv(t), &stdout, &stderr)
			if err == nil {
				t.Fatal("keyCmd accepted the arguments")
			}
			if out := err.Error() + stdout.String() + stderr.String(); strings.Contains(out, key[len(apikey.Prefix):]) {
				t.Error("the output repeats the key")
			}
		})
	}
}

func TestKeyCmdHelp(t *testing.T) {
	var stdout, stderr bytes.Buffer
	err := keyCmd(t.Context(), []string{"revoke", "-h"}, noEnv(t), &stdout, &stderr)
	if !errors.Is(err, flag.ErrHelp) {
		t.Errorf("keyCmd(revoke -h) = %v, want flag.ErrHelp", err)
	}
	if !strings.Contains(stderr.String(), "--key-id") {
		t.Errorf("help %q does not describe --key-id", stderr.String())
	}
}

func TestKeyCmdRejectsBadConfig(t *testing.T) {
	cases := map[string]map[string]string{
		"database URL":  {"GATEWAY_DATABASE_URL": "postgres://u:secretpw@h:bad-port/db"},
		"default quota": {"GATEWAY_KEY_REQUESTS_PER_MINUTE": "0"},
	}
	for name, env := range cases {
		t.Run(name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			err := keyCmd(t.Context(), []string{"list"}, func(k string) string { return env[k] }, &stdout, &stderr)
			if err == nil || !strings.Contains(err.Error(), "config") {
				t.Fatalf("keyCmd = %v, want a config error", err)
			}
			if strings.Contains(err.Error()+stdout.String()+stderr.String(), "secretpw") {
				t.Error("the database password leaked")
			}
		})
	}
}

func TestParseKeyArgs(t *testing.T) {
	id := uuid.MustParse(testKeyID)
	cases := map[string]struct {
		sub           string
		args          []string
		wantWorkspace uuid.NullUUID
		wantKey       uuid.UUID
		wantPerMinute int // 0 is nil
	}{
		"list all":           {sub: "list"},
		"list, empty filter": {sub: "list", args: []string{"--workspace-id", ""}},
		"list one workspace": {
			sub: "list", args: []string{"--workspace-id", testKeyID}, wantWorkspace: uuid.NullUUID{UUID: id, Valid: true},
		},
		"revoke":            {sub: "revoke", args: []string{"--key-id", testKeyID}, wantKey: id},
		"upper-case key id": {sub: "revoke", args: []string{"--key-id", strings.ToUpper(testKeyID)}, wantKey: id},
		"quota default": {
			sub: "quota", args: []string{"--key-id", testKeyID, "--per-minute", "default"}, wantKey: id,
		},
		"quota minimum": {
			sub: "quota", args: []string{"--key-id", testKeyID, "--per-minute", "1"}, wantKey: id, wantPerMinute: 1,
		},
		"quota maximum": {
			sub: "quota", args: []string{"--key-id", testKeyID, "--per-minute=100000"}, wantKey: id, wantPerMinute: 100_000,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			a, err := parseKeyArgs(tc.sub, tc.args, &bytes.Buffer{})
			if err != nil {
				t.Fatal(err)
			}
			if a.workspaceID != tc.wantWorkspace || a.keyID != tc.wantKey {
				t.Errorf("workspace %v key %s, want %v %s", a.workspaceID, a.keyID, tc.wantWorkspace, tc.wantKey)
			}
			got := 0
			if a.perMinute != nil {
				got = *a.perMinute
			}
			if got != tc.wantPerMinute {
				t.Errorf("perMinute = %d, want %d", got, tc.wantPerMinute)
			}
		})
	}
}

// fakeKeyStore answers with its fields and records what it was asked.
type fakeKeyStore struct {
	keys      []store.KeyInfo
	revokedAt time.Time
	changed   bool
	err       error

	workspaceID uuid.NullUUID
	keyID       uuid.UUID
	perMinute   *int
}

func (f *fakeKeyStore) ListKeys(_ context.Context, workspaceID uuid.NullUUID) ([]store.KeyInfo, error) {
	f.workspaceID = workspaceID
	return f.keys, f.err
}

func (f *fakeKeyStore) RevokeKey(_ context.Context, keyID uuid.UUID) (time.Time, bool, error) {
	f.keyID = keyID
	return f.revokedAt, f.changed, f.err
}

func (f *fakeKeyStore) SetKeyQuota(_ context.Context, keyID uuid.UUID, perMinute *int) error {
	f.keyID, f.perMinute = keyID, perMinute
	return f.err
}

func runKey(t *testing.T, db keyStore, a keyArgs) (string, error) {
	t.Helper()
	var out bytes.Buffer
	err := a.run(t.Context(), db, 60, &out)
	return out.String(), err
}

func TestKeyList(t *testing.T) {
	const header = "KEY_ID PREFIX APPLICATION APPLICATION_ID WORKSPACE_ID PER_MINUTE CREATED LAST_USED STATUS"
	t.Run("empty", func(t *testing.T) {
		out, err := runKey(t, &fakeKeyStore{}, keyArgs{sub: "list"})
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(strings.Fields(out), " "); got != header || strings.Count(out, "\n") != 1 {
			t.Errorf("output = %q, want only the header", out)
		}
	})
	t.Run("all states", func(t *testing.T) {
		// A zone other than UTC: the output must be in UTC.
		at := time.Date(2026, 3, 4, 7, 6, 7, 0, time.FixedZone("x", 2*60*60))
		own := 100
		app, ws := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
		info := func(name string) store.KeyInfo {
			return store.KeyInfo{
				KeyID: uuid.Must(uuid.NewV7()), Prefix: "lgw_abcd1234", ApplicationName: name,
				ApplicationID: app, WorkspaceID: ws, CreatedAt: at,
			}
		}
		active := info("evil\nname\t\x1b[2J")
		active.RequestsPerMinute, active.LastUsedAt = &own, &at
		revoked := info("b")
		revoked.RevokedAt, revoked.ApplicationDisabled = &at, true
		disabled := info("c")
		disabled.ApplicationDisabled = true

		db := &fakeKeyStore{keys: []store.KeyInfo{active, revoked, disabled}}
		filter := uuid.NullUUID{UUID: ws, Valid: true}
		out, err := runKey(t, db, keyArgs{sub: "list", workspaceID: filter})
		if err != nil {
			t.Fatal(err)
		}
		if db.workspaceID != filter {
			t.Errorf("ListKeys got filter %v, want %v", db.workspaceID, filter)
		}
		if strings.ContainsAny(out, "\t\x1b") {
			t.Errorf("a control character of the name reached the output: %q", out)
		}
		lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
		if len(lines) != 4 {
			t.Fatalf("output has %d lines, want a header and 3 keys:\n%s", len(lines), out)
		}
		const utc = "2026-03-04T05:06:07Z"
		ids := app.String() + " " + ws.String()
		for i, want := range []string{
			active.KeyID.String() + ` lgw_abcd1234 "evil\nname\t\x1b[2J" ` + ids + " 100 " + utc + " " + utc + " active",
			revoked.KeyID.String() + ` lgw_abcd1234 "b" ` + ids + " 60 (default) " + utc + " never revoked",
			disabled.KeyID.String() + ` lgw_abcd1234 "c" ` + ids + " 60 (default) " + utc + " never application disabled",
		} {
			if got := strings.Join(strings.Fields(lines[i+1]), " "); got != want {
				t.Errorf("line %d = %q, want %q", i+1, got, want)
			}
		}
	})
}

func TestKeyRevokeAndQuotaOutput(t *testing.T) {
	id := uuid.MustParse(testKeyID)
	at := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	own := 100
	const revokedAt = "2026-03-04T05:06:07Z"
	cases := map[string]struct {
		db   *fakeKeyStore
		args keyArgs
		want []string // the output, as words
	}{
		"first revoke": {
			&fakeKeyStore{revokedAt: at, changed: true}, keyArgs{sub: "revoke", keyID: id},
			[]string{"key_id", testKeyID, "status", "revoked", "revoked_at", revokedAt},
		},
		"repeated revoke": {
			&fakeKeyStore{revokedAt: at}, keyArgs{sub: "revoke", keyID: id},
			[]string{"key_id", testKeyID, "status", "already", "revoked", "revoked_at", revokedAt},
		},
		"quota": {
			&fakeKeyStore{}, keyArgs{sub: "quota", keyID: id, perMinute: &own},
			[]string{"key_id", testKeyID, "requests_per_minute", "100"},
		},
		"quota default": {
			&fakeKeyStore{}, keyArgs{sub: "quota", keyID: id},
			[]string{"key_id", testKeyID, "requests_per_minute", "60", "(default)"},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			out, err := runKey(t, tc.db, tc.args)
			if err != nil {
				t.Fatal(err)
			}
			// The separators of printLines are not part of the criteria.
			words := strings.Fields(strings.NewReplacer(":", " ", "=", " ").Replace(out))
			want := strings.Fields(strings.ReplaceAll(strings.Join(tc.want, " "), ":", " "))
			if got := strings.Join(words, " "); got != strings.Join(want, " ") {
				t.Errorf("output = %q, want the words %q", out, tc.want)
			}
			if tc.db.keyID != id || tc.db.perMinute != tc.args.perMinute {
				t.Errorf("store got key %s quota %v", tc.db.keyID, tc.db.perMinute)
			}
		})
	}
}

func TestKeyCommandStoreErrors(t *testing.T) {
	dbErr := errors.New("store: connection refused")
	cases := map[string]struct {
		sub     string
		err     error
		wantErr string
	}{
		"revoke unknown":    {"revoke", store.ErrUnknownKeyID, "no API key has this ID"},
		"quota unknown":     {"quota", store.ErrUnknownKeyID, "no API key has this ID"},
		"quota revoked":     {"quota", store.ErrKeyRevoked, "revoked, so its quota cannot change"},
		"revoke db failure": {"revoke", dbErr, "connection refused"},
		"quota db failure":  {"quota", dbErr, "connection refused"},
		"list db failure":   {"list", dbErr, "connection refused"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			out, err := runKey(t, &fakeKeyStore{err: tc.err}, keyArgs{sub: tc.sub, keyID: uuid.MustParse(testKeyID)})
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("run = %v, want an error containing %q", err, tc.wantErr)
			}
			if out != "" {
				t.Errorf("output = %q, want empty", out)
			}
		})
	}
}
