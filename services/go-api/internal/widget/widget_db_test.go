package widget_test

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/dmitrycham/llm-gateway/services/go-api/internal/server"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/store"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/widget"
)

// TestFullRunWithDatabase needs PostgreSQL with the app migrations (scripts/test-db.sh).
func TestFullRunWithDatabase(t *testing.T) {
	dsn := os.Getenv("GO_API_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("GO_API_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	db, err := store.Open(ctx, dsn, 4)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	workspace, site := uuid.New(), uuid.New()
	siteKey := "w-" + strings.ReplaceAll(site.String(), "-", "")
	t.Cleanup(func() {
		done := context.WithoutCancel(ctx)
		for _, sql := range []string{
			`DELETE FROM app.visitor_sessions WHERE workspace_id = $1`,
			`DELETE FROM app.sites WHERE workspace_id = $1`,
			`DELETE FROM app.workspaces WHERE id = $1`,
		} {
			if _, err := conn.Exec(done, sql, workspace); err != nil {
				t.Error(err)
			}
		}
		_ = conn.Close(done)
	})
	if _, err := conn.Exec(ctx, `INSERT INTO app.workspaces (id, name) VALUES ($1, 'widget-test')`, workspace); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `INSERT INTO app.sites (id, workspace_id, site_key) VALUES ($1, $2, $3)`,
		site, workspace, siteKey); err != nil {
		t.Fatal(err)
	}

	ai := &fakeAI{}
	logger := slog.New(slog.DiscardHandler)
	router := server.NewRouter(logger, widget.New(db, startAI(t, ai), defaultConfig, logger).Routes)

	created := do(ctx, t, router, http.MethodPost, "/api/v1/sites/"+siteKey+"/sessions", nil, "")
	if created.code != 201 {
		t.Fatalf("got %d %s", created.code, created.raw)
	}
	token, _ := created.body["session_token"].(string)
	sessionID, _ := created.body["session_id"].(string)
	messages := "/api/v1/sessions/" + sessionID + "/messages"
	header := bearer(token)
	header.Set("Idempotency-Key", uuid.NewString())

	first := do(ctx, t, router, http.MethodPost, messages, header, messageBody("q"))
	if first.code != 200 || first.body["status"] != "completed" || first.body["grounding"] != "cited" {
		t.Fatalf("got %d %s", first.code, first.raw)
	}
	replay := do(ctx, t, router, http.MethodPost, messages, header, messageBody("q"))
	if replay.code != 200 || !reflect.DeepEqual(first.body, replay.body) {
		t.Errorf("replay = %d %s, want %s", replay.code, replay.raw, first.raw)
	}
	if n := len(ai.requests()); n != 1 {
		t.Errorf("%d ai-service calls, want 1", n)
	}
	if other := do(ctx, t, router, http.MethodPost, messages, header, messageBody("other")); other.code != 422 {
		t.Errorf("same key, other body: %d %s", other.code, other.raw)
	}
	list := do(ctx, t, router, http.MethodGet, messages, bearer(token), "")
	if got, _ := list.body["messages"].([]any); list.code != 200 || len(got) != 2 {
		t.Errorf("history = %d %s", list.code, list.raw)
	}
	id, _ := first.body["message_id"].(string)
	one := do(ctx, t, router, http.MethodGet, messages+"/"+id, bearer(token), "")
	if one.code != 200 || !reflect.DeepEqual(one.body, first.body) {
		t.Errorf("state = %d %s", one.code, one.raw)
	}
}
