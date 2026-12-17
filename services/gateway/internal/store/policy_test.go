package store_test

import (
	"reflect"
	"testing"

	"github.com/google/uuid"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/apikey"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/catalog"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/pii"
)

// The data policy an application was created with is what LookupKey returns (LGW-58).
func TestApplicationPolicyRoundTrip(t *testing.T) {
	db := openStore(t)
	cases := map[string]catalog.Policy{
		"cloud allowed, all providers": {},
		"local only":                   {LocalOnly: true},
		"providers":                    {AllowedProviders: []string{"ollama", "anthropic"}},
		"both":                         {LocalOnly: true, AllowedProviders: []string{"ollama", "openai", "mock"}},
	}
	for name, policy := range cases {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			appID, err := db.CreateApplication(ctx, uuid.Must(uuid.NewV7()), "policy-test", pii.ModeRedact, policy)
			if err != nil {
				t.Fatal(err)
			}
			key, prefix, hash := apikey.Generate()
			if _, err := db.CreateKey(ctx, appID, prefix, hash); err != nil {
				t.Fatal(err)
			}
			p, err := db.LookupKey(ctx, apikey.Hash(key))
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(p.Policy, policy) {
				t.Errorf("policy = %#v, want %#v", p.Policy, policy)
			}
		})
	}
}

// An application written without the new columns keeps the behaviour from before 000007.
func TestApplicationPolicyDefaults(t *testing.T) {
	db := openStore(t)
	conn := rawConn(t)
	ctx := t.Context()
	appID := uuid.Must(uuid.NewV7())
	if _, err := conn.Exec(ctx, `INSERT INTO gateway.applications (id, workspace_id, name) VALUES ($1, $2, $3)`,
		appID, uuid.Must(uuid.NewV7()), "policy-default"); err != nil {
		t.Fatal(err)
	}
	key, prefix, hash := apikey.Generate()
	if _, err := db.CreateKey(ctx, appID, prefix, hash); err != nil {
		t.Fatal(err)
	}
	p, err := db.LookupKey(ctx, apikey.Hash(key))
	if err != nil {
		t.Fatal(err)
	}
	if p.Policy.LocalOnly || p.Policy.AllowedProviders != nil {
		t.Errorf("policy = %#v, want cloud_allowed with every provider", p.Policy)
	}
}

func TestApplicationPolicyRejected(t *testing.T) {
	db := openStore(t)
	conn := rawConn(t)
	k := issueKey(t, db)
	cases := map[string]string{
		"unknown data_policy":    `data_policy = 'cloud'`,
		"NULL data_policy":       `data_policy = NULL`,
		"empty array":            `allowed_providers = '{}'`,
		"NULL element":           `allowed_providers = ARRAY['ollama', NULL]`,
		"two dimensions":         `allowed_providers = '{{ollama}}'`,
		"unknown provider":       `allowed_providers = ARRAY['azure']`,
		"one unknown of several": `allowed_providers = ARRAY['ollama', 'azure']`,
	}
	for name, set := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := conn.Exec(t.Context(), `UPDATE gateway.applications SET `+set+` WHERE id = $1`, k.appID)
			if err == nil {
				t.Fatalf("UPDATE SET %s succeeded", set)
			}
			// 23514 check_violation, 23502 not_null_violation.
			want := "23514"
			if name == "NULL data_policy" {
				want = "23502"
			}
			wantSQLState(t, err, want)
		})
	}
}

// local_only is stored on every new audit row, true or false, never NULL.
func TestAuditLocalOnly(t *testing.T) {
	db := openStore(t)
	conn := rawConn(t)
	k := issueKey(t, db)
	for name, localOnly := range map[string]bool{"true": true, "false": false} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			requestID := uuid.Must(uuid.NewV7()).String()
			u, a := attemptEvents(k, requestID)
			a.LocalOnly = localOnly
			if err := db.RecordAttempt(ctx, u, a); err != nil {
				t.Fatal(err)
			}
			blocked := a
			blocked.RequestID = uuid.Must(uuid.NewV7()).String()
			blocked.Outcome, blocked.ErrorCode, blocked.Attempt, blocked.PromptSHA256 = "blocked", "pii_detected", 0, nil
			if err := db.InsertAuditEvent(ctx, blocked); err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{requestID, blocked.RequestID} {
				var got *bool
				if err := conn.QueryRow(ctx, `SELECT local_only FROM gateway.audit_events WHERE request_id = $1`, id).
					Scan(&got); err != nil {
					t.Fatal(err)
				}
				if got == nil || *got != localOnly {
					t.Errorf("local_only of %s = %v, want %v", id, got, localOnly)
				}
			}
		})
	}
}
