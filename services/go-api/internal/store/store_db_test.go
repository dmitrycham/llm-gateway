package store_test

import (
	"context"
	"crypto/rand"
	"errors"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/dmitrycham/llm-gateway/services/go-api/internal/store"
)

// The DB tests need PostgreSQL with the app migrations (scripts/test-db.sh). They connect as
// app_service and skip without GO_API_TEST_DATABASE_URL. Every test makes its own workspace
// with random IDs and deletes it.

func testDSN(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv("GO_API_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("GO_API_TEST_DATABASE_URL is not set")
	}
	return dsn
}

type fixture struct {
	db              *store.Store
	conn            *pgx.Conn
	workspace, site uuid.UUID
	siteKey         string
}

func execSQL(t *testing.T, conn *pgx.Conn, sql string, args ...any) {
	t.Helper()
	// Also runs in cleanups, after the context of the test is canceled.
	if _, err := conn.Exec(context.WithoutCancel(t.Context()), sql, args...); err != nil {
		t.Fatal(err)
	}
}

func newFixture(t *testing.T, limits string) *fixture {
	t.Helper()
	dsn := testDSN(t)
	db, err := store.Open(t.Context(), dsn, 10)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	conn, err := pgx.Connect(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(context.WithoutCancel(t.Context())) })
	f := &fixture{db: db, conn: conn, workspace: uuid.New(), site: uuid.New()}
	f.siteKey = "t-" + strings.ReplaceAll(f.site.String(), "-", "")
	execSQL(t, conn, `INSERT INTO app.workspaces (id, name) VALUES ($1, 'store-test')`, f.workspace)
	execSQL(t, conn, `INSERT INTO app.sites (id, workspace_id, site_key, session_limits)
		VALUES ($1, $2, $3, $4::text::jsonb)`, f.site, f.workspace, f.siteKey, limits)
	t.Cleanup(func() {
		execSQL(t, conn, `DELETE FROM app.visitor_sessions WHERE workspace_id = $1`, f.workspace)
		execSQL(t, conn, `DELETE FROM app.sites WHERE workspace_id = $1`, f.workspace)
		execSQL(t, conn, `DELETE FROM app.workspaces WHERE id = $1`, f.workspace)
	})
	return f
}

func random32() []byte {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return b
}

func (f *fixture) session(t *testing.T) uuid.UUID {
	t.Helper()
	s, err := f.db.CreateSession(t.Context(), f.siteKey, random32(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	return s.ID
}

func newQuestion(session uuid.UUID, content string) store.NewQuestion {
	return store.NewQuestion{
		SessionID: session, KeyHash: random32(), RequestHash: random32(), Content: content,
		RequestID: uuid.New(), LockFor: time.Minute,
	}
}

func (f *fixture) start(t *testing.T, q store.NewQuestion) store.Start {
	t.Helper()
	s, err := f.db.StartQuestion(t.Context(), q)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func (f *fixture) count(t *testing.T, session uuid.UUID) int {
	t.Helper()
	var n int
	if err := f.conn.QueryRow(t.Context(), `SELECT message_count FROM app.visitor_sessions WHERE id = $1`, session).
		Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (f *fixture) complete(t *testing.T, session, question uuid.UUID, content string) store.Question {
	t.Helper()
	section := "s"
	q, err := f.db.CompleteQuestion(t.Context(), store.NewAnswer{
		SessionID: session, WorkspaceID: f.workspace, QuestionID: question,
		Answer: store.Answer{
			Content: content, Grounding: "cited", ModelProvider: "p", ModelName: "m", RequestID: uuid.New(),
			Sources: []store.Source{{
				Label: "S1", DocumentID: uuid.New(), VersionID: uuid.New(), ChunkID: uuid.New(),
				Title: "t", Section: &section, Available: true,
			}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return q
}

func (f *fixture) fail(t *testing.T, question uuid.UUID, failure store.Failure) {
	t.Helper()
	if err := f.db.FailQuestion(t.Context(), question, failure); err != nil {
		t.Fatal(err)
	}
}

var timedOut = store.Failure{Code: "timeout", Retryable: true, Status: 504}

func TestSession(t *testing.T) {
	f := newFixture(t, `{"max_messages": 3}`)
	ctx := t.Context()
	hash := random32()
	created, err := f.db.CreateSession(ctx, f.siteKey, hash, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if created.MaxMessages != 3 {
		t.Errorf("MaxMessages = %d", created.MaxMessages)
	}
	if d := time.Until(created.ExpiresAt); d < 55*time.Minute || d > 65*time.Minute {
		t.Errorf("expires in %s", d)
	}
	got, err := f.db.SessionByTokenHash(ctx, hash)
	if err != nil {
		t.Fatal(err)
	}
	want := store.Session{ID: created.ID, WorkspaceID: f.workspace, SiteID: f.site}
	if got != want {
		t.Errorf("session = %+v, want %+v", got, want)
	}
	if _, err := f.db.SessionByTokenHash(ctx, random32()); !errors.Is(err, store.ErrSessionNotFound) {
		t.Errorf("unknown hash: %v", err)
	}

	execSQL(t, f.conn, `UPDATE app.visitor_sessions
		SET created_at = now() - interval '2 hours', expires_at = now() - interval '1 hour' WHERE id = $1`, created.ID)
	if got, err = f.db.SessionByTokenHash(ctx, hash); err != nil || !got.Expired {
		t.Errorf("expired session = %+v, %v", got, err)
	}
	if s := f.start(t, newQuestion(created.ID, "q")); s.State != store.StartSessionExpired {
		t.Errorf("state = %d, want expired", s.State)
	}
	if _, err := f.db.StartQuestion(ctx, newQuestion(uuid.New(), "q")); !errors.Is(err, store.ErrSessionNotFound) {
		t.Errorf("unknown session: %v", err)
	}
}

func TestSessionLimitsAndSites(t *testing.T) {
	cases := map[string]int64{
		`{}`: 50, `{"max_messages": 1}`: 1, `{"max_messages": 0}`: 50, `{"max_messages": -2}`: 50,
		`{"max_messages": "5"}`: 50, `{"max_messages": 1.5}`: 50, `{"max_messages": null}`: 50,
	}
	for limits, want := range cases {
		t.Run(limits, func(t *testing.T) {
			f := newFixture(t, limits)
			s, err := f.db.CreateSession(t.Context(), f.siteKey, random32(), time.Hour)
			if err != nil || s.MaxMessages != want {
				t.Errorf("MaxMessages = %d, %v; want %d", s.MaxMessages, err, want)
			}
		})
	}
	t.Run("unknown and deleted", func(t *testing.T) {
		f := newFixture(t, `{}`)
		_, err := f.db.CreateSession(t.Context(), "no-such-site-key", random32(), time.Hour)
		if !errors.Is(err, store.ErrSiteNotFound) {
			t.Errorf("unknown site: %v", err)
		}
		execSQL(t, f.conn, `UPDATE app.workspaces SET deleted_at = now() WHERE id = $1`, f.workspace)
		_, err = f.db.CreateSession(t.Context(), f.siteKey, random32(), time.Hour)
		if !errors.Is(err, store.ErrSiteNotFound) {
			t.Errorf("deleted workspace: %v", err)
		}
	})
}

func TestSiteID(t *testing.T) {
	f := newFixture(t, `{}`)
	if got, err := f.db.SiteID(t.Context(), f.siteKey); err != nil || got != f.site {
		t.Errorf("SiteID = %s, %v; want %s", got, err, f.site)
	}
	if got, err := f.db.SiteID(t.Context(), "no-such-site-key"); !errors.Is(err, store.ErrSiteNotFound) || got != uuid.Nil {
		t.Errorf("unknown site: %s, %v", got, err)
	}
	execSQL(t, f.conn, `UPDATE app.workspaces SET deleted_at = now() WHERE id = $1`, f.workspace)
	if got, err := f.db.SiteID(t.Context(), f.siteKey); !errors.Is(err, store.ErrSiteNotFound) || got != uuid.Nil {
		t.Errorf("deleted workspace: %s, %v", got, err)
	}
}

func TestAllowedOrigins(t *testing.T) {
	cases := []struct {
		name string
		// value is the SQL value of the column; empty keeps the default.
		value string
		want  []string
	}{
		{"default", "", nil},
		{
			"several in their order",
			`'{https://z.example,http://a.example:8080,https://m.example}'`,
			[]string{"https://z.example", "http://a.example:8080", "https://m.example"},
		},
		// Not validated here: the handler leaves invalid entries out.
		{"as stored", `ARRAY['https://a.example; script-src *', '*']`, []string{"https://a.example; script-src *", "*"}},
		{"NULL entry", `ARRAY[NULL, 'https://a.example']`, []string{"", "https://a.example"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, `{}`)
			if tc.value != "" {
				execSQL(t, f.conn, `UPDATE app.sites SET allowed_origins = `+tc.value+` WHERE id = $1`, f.site)
			}
			got, err := f.db.AllowedOrigins(t.Context(), f.siteKey)
			if err != nil || !slices.Equal(got, tc.want) {
				t.Errorf("AllowedOrigins = %q, %v; want %q", got, err, tc.want)
			}
		})
	}
	t.Run("unknown and deleted", func(t *testing.T) {
		f := newFixture(t, `{}`)
		if _, err := f.db.AllowedOrigins(t.Context(), "no-such-site-key"); !errors.Is(err, store.ErrSiteNotFound) {
			t.Errorf("unknown site: %v", err)
		}
		execSQL(t, f.conn, `UPDATE app.workspaces SET deleted_at = now() WHERE id = $1`, f.workspace)
		if _, err := f.db.AllowedOrigins(t.Context(), f.siteKey); !errors.Is(err, store.ErrSiteNotFound) {
			t.Errorf("deleted workspace: %v", err)
		}
	})
}

func TestStartStates(t *testing.T) {
	f := newFixture(t, `{"max_messages": 1}`)
	session := f.session(t)
	q := newQuestion(session, "q")
	first := f.start(t, q)
	if first.State != store.StartRun || first.Question.ID == uuid.Nil || first.Question.RequestID != q.RequestID {
		t.Fatalf("first = %+v", first)
	}
	if s := f.start(t, q); s.State != store.StartInProgress || s.LockLeft <= 0 || s.LockLeft > time.Minute {
		t.Errorf("locked = %+v", s)
	}
	other := q
	other.RequestHash = random32()
	if s := f.start(t, other); s.State != store.StartKeyReused {
		t.Errorf("reused = %+v", s)
	}
	if s := f.start(t, newQuestion(session, "q2")); s.State != store.StartLimitReached {
		t.Errorf("limit = %+v", s)
	}

	execSQL(t, f.conn, `UPDATE app.chat_messages SET locked_until = now() - interval '1 second' WHERE id = $1`,
		first.Question.ID)
	if s := f.start(t, q); s.State != store.StartRun || s.Question.ID != first.Question.ID {
		t.Errorf("takeover of an expired lock = %+v", s)
	}
	f.fail(t, first.Question.ID, timedOut)
	if s := f.start(t, q); s.State != store.StartRun || s.Question.Failure != nil {
		t.Errorf("retry of a retryable failure = %+v", s)
	}
	final := store.Failure{Code: "internal_error", Status: 500}
	f.fail(t, first.Question.ID, final)
	if s := f.start(t, q); s.State != store.StartFailed || s.Question.Failure == nil || *s.Question.Failure != final {
		t.Errorf("final failure = %+v", s)
	}
	if n := f.count(t, session); n != 1 {
		t.Errorf("message_count = %d, want 1", n)
	}
}

// parallel runs n starts at once and counts the states.
func (f *fixture) parallel(t *testing.T, n int, q func() store.NewQuestion) map[store.StartState]int {
	t.Helper()
	var (
		wg     sync.WaitGroup
		mu     sync.Mutex
		states = map[store.StartState]int{}
		begin  = make(chan struct{})
	)
	for range n {
		question := q()
		wg.Go(func() {
			<-begin
			s, err := f.db.StartQuestion(t.Context(), question)
			if err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			states[s.State]++
		})
	}
	close(begin)
	wg.Wait()
	return states
}

func TestStartParallel(t *testing.T) {
	t.Run("same key", func(t *testing.T) {
		f := newFixture(t, `{}`)
		session := f.session(t)
		q := newQuestion(session, "q")
		states := f.parallel(t, 8, func() store.NewQuestion { return q })
		if states[store.StartRun] != 1 || states[store.StartInProgress] != 7 {
			t.Errorf("states = %v", states)
		}
		if n := f.count(t, session); n != 1 {
			t.Errorf("message_count = %d", n)
		}
	})
	t.Run("the limit holds", func(t *testing.T) {
		f := newFixture(t, `{"max_messages": 3}`)
		session := f.session(t)
		states := f.parallel(t, 10, func() store.NewQuestion { return newQuestion(session, "q") })
		if states[store.StartRun] != 3 || states[store.StartLimitReached] != 7 {
			t.Errorf("states = %v", states)
		}
		if n := f.count(t, session); n != 3 {
			t.Errorf("message_count = %d", n)
		}
	})
}

func TestFinish(t *testing.T) {
	// The only question uses up the limit: its replay below still works.
	f := newFixture(t, `{"max_messages": 1}`)
	session := f.session(t)
	q := newQuestion(session, "q")
	id := f.start(t, q).Question.ID

	done := f.complete(t, session, id, "first")
	if done.Status != store.StatusCompleted || done.Answer == nil || done.Answer.Content != "first" ||
		done.Answer.Grounding != "cited" || len(done.Answer.Sources) != 1 || done.Failure != nil {
		t.Fatalf("completed = %+v", done)
	}
	if again := f.complete(t, session, id, "second"); !reflect.DeepEqual(again, done) {
		t.Errorf("second success = %+v, want the first answer", again)
	}
	f.fail(t, id, timedOut)
	got, err := f.db.Question(t.Context(), session, id)
	if err != nil || !reflect.DeepEqual(got, done) {
		t.Errorf("after a late failure = %+v, %v", got, err)
	}
	if s := f.start(t, q); s.State != store.StartCompleted || !reflect.DeepEqual(s.Question, done) {
		t.Errorf("replay = %+v", s)
	}
	if _, err := f.db.Question(t.Context(), f.session(t), id); !errors.Is(err, store.ErrMessageNotFound) {
		t.Errorf("question of another session: %v", err)
	}
	messages, err := f.db.Messages(t.Context(), session)
	if err != nil || len(messages) != 2 {
		t.Fatalf("messages = %+v, %v", messages, err)
	}
	if _, err := f.db.Question(t.Context(), session, messages[1].ID); !errors.Is(err, store.ErrMessageNotFound) {
		t.Errorf("an assistant message ID: %v", err)
	}
}

// A run can succeed after another run of the same question stored a failure. The answer has
// no sources, which the column keeps as an empty list.
func TestSuccessAfterFailure(t *testing.T) {
	f := newFixture(t, `{}`)
	session := f.session(t)
	id := f.start(t, newQuestion(session, "q")).Question.ID
	f.fail(t, id, timedOut)

	done, err := f.db.CompleteQuestion(t.Context(), store.NewAnswer{
		SessionID: session, WorkspaceID: f.workspace, QuestionID: id,
		Answer: store.Answer{
			Content: "none", Grounding: "no_answer", ModelProvider: "p", ModelName: "m", RequestID: uuid.New(),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != store.StatusCompleted || done.Failure != nil || done.Answer == nil ||
		done.Answer.Sources == nil || len(done.Answer.Sources) != 0 {
		t.Fatalf("completed = %+v", done)
	}
	messages, err := f.db.Messages(t.Context(), session)
	if err != nil || len(messages) != 2 {
		t.Fatalf("messages = %+v, %v", messages, err)
	}
	if messages[0].Failure != nil || messages[1].Sources == nil || len(messages[1].Sources) != 0 {
		t.Errorf("messages = %+v", messages)
	}
}

func TestHistoryOrderAndLimit(t *testing.T) {
	f := newFixture(t, `{}`)
	session := f.session(t)
	ask := func(content string) uuid.UUID { return f.start(t, newQuestion(session, content)).Question.ID }
	f.complete(t, session, ask("q1"), "a1")
	f.fail(t, ask("failed"), timedOut)
	f.complete(t, session, ask("q2"), "") // an empty answer is left out
	ask("pending")
	current := ask("current")

	turns := func(limit int) []string {
		got, err := f.db.HistoryBefore(t.Context(), session, current, limit)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, turn := range got {
			out = append(out, turn.Role+":"+turn.Content)
		}
		return out
	}
	if got, want := turns(6), []string{"user:q1", "assistant:a1", "user:q2"}; !reflect.DeepEqual(got, want) {
		t.Errorf("history = %v, want %v", got, want)
	}
	if got, want := turns(2), []string{"assistant:a1", "user:q2"}; !reflect.DeepEqual(got, want) {
		t.Errorf("history of 2 = %v, want %v", got, want)
	}
	if got := turns(0); len(got) != 0 {
		t.Errorf("history of 0 = %v", got)
	}

	messages, err := f.db.Messages(t.Context(), session)
	if err != nil {
		t.Fatal(err)
	}
	var contents []string
	for _, m := range messages {
		contents = append(contents, m.Content)
	}
	if want := []string{"q1", "a1", "failed", "q2", "", "pending", "current"}; !reflect.DeepEqual(contents, want) {
		t.Fatalf("messages = %q, want %q", contents, want)
	}
	if messages[2].Failure == nil || messages[1].Grounding != "cited" || len(messages[1].Sources) != 1 {
		t.Errorf("messages = %+v", messages)
	}
}

func TestMigrationChecks(t *testing.T) {
	f := newFixture(t, `{}`)
	session := f.session(t)
	question := f.start(t, newQuestion(session, "q")).Question.ID
	f.complete(t, session, question, "a")

	const user = `INSERT INTO app.chat_messages
		(id, session_id, workspace_id, role, content, status, request_id, idem_key_hash, request_hash)
		VALUES ($1, $2, $3, 'user', 'x', $4, gen_random_uuid(), $5, $6)`
	const assistant = `INSERT INTO app.chat_messages
		(id, session_id, workspace_id, role, content, status, request_id, reply_to, grounding, sources,
		 model_provider, model_name)
		VALUES ($1, $2, $3, 'assistant', 'x', 'completed', gen_random_uuid(), $4, 'cited', '[]', 'p', 'm')`
	cases := []struct {
		name, sql, code string
		args            []any
	}{
		{"user without hashes", user, "23514", []any{uuid.New(), session, f.workspace, "accepted", nil, nil}},
		{
			"failed without error_code", user, "23514",
			[]any{uuid.New(), session, f.workspace, "failed", random32(), random32()},
		},
		{"short hash", user, "23514", []any{uuid.New(), session, f.workspace, "accepted", []byte("x"), random32()}},
		{"assistant without reply_to", assistant, "23514", []any{uuid.New(), session, f.workspace, nil}},
		{"second reply to a question", assistant, "23505", []any{uuid.New(), session, f.workspace, question}},
		{
			"message of another workspace", user, "23503",
			[]any{uuid.New(), session, uuid.New(), "accepted", random32(), random32()},
		},
		{
			"bad site_key", `INSERT INTO app.sites (id, workspace_id, site_key) VALUES ($1, $2, 'Bad Key')`, "23514",
			[]any{uuid.New(), f.workspace},
		},
		{
			"limits not an object", `INSERT INTO app.sites (id, workspace_id, site_key, session_limits)
				VALUES ($1, $2, $3, '[]')`, "23514", []any{uuid.New(), f.workspace, "x-" + f.siteKey},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := f.conn.Exec(t.Context(), tc.sql, tc.args...)
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != tc.code {
				t.Errorf("error = %v, want SQLSTATE %s", err, tc.code)
			}
		})
	}
}
