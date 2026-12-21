package aiservice_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/dmitrycham/llm-gateway/services/go-api/internal/aiservice"
)

// pipeListener is an in-memory net.Listener built on net.Pipe: no port is bound.
type pipeListener struct {
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}

func (l *pipeListener) Addr() net.Addr { return &net.TCPAddr{} }

func (l *pipeListener) dial(ctx context.Context, _, _ string) (net.Conn, error) {
	server, client := net.Pipe()
	select {
	case l.conns <- server:
		return client, nil
	case <-l.done:
	case <-ctx.Done():
	}
	_ = server.Close()
	_ = client.Close()
	return nil, errors.New("connection refused")
}

func serve(t *testing.T, h http.HandlerFunc) *http.Client {
	t.Helper()
	ln := &pipeListener{conns: make(chan net.Conn), done: make(chan struct{})}
	srv := &http.Server{Handler: h, ReadHeaderTimeout: time.Minute}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return &http.Client{Transport: &http.Transport{DialContext: ln.dial, DisableKeepAlives: true}}
}

func newClient(t *testing.T, margin time.Duration, httpClient *http.Client) *aiservice.Client {
	t.Helper()
	c, err := aiservice.New("http://ai-service:8000", "tok", margin, httpClient)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func respond(w http.ResponseWriter, status int, body string) {
	contentType := "application/json"
	if !strings.HasPrefix(body, "{") {
		contentType = "text/plain"
	}
	w.Header().Set("Content-Type", contentType)
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

const okBody = `{"answer":"a","grounding":"no_answer","citations":[],"provider":"p","model":"m","replayed":true}`

func generate(t *testing.T, c *aiservice.Client, q aiservice.Request) (aiservice.Answer, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	return c.Generate(ctx, q)
}

func TestGenerateSendsDeadlineAndBody(t *testing.T) {
	type seen struct {
		header http.Header
		body   map[string]any
	}
	got := make(chan seen, 1)
	c := newClient(t, 4*time.Second, serve(t, func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		got <- seen{r.Header.Clone(), body}
		respond(w, http.StatusOK, okBody)
	}))
	answer, err := generate(t, c, aiservice.Request{RequestID: uuid.NewString(), Message: "q"})
	if err != nil {
		t.Fatal(err)
	}
	if !answer.Replayed || answer.Text != "a" || answer.Grounding != "no_answer" {
		t.Errorf("answer = %+v", answer)
	}
	req := <-got
	ms, err := strconv.Atoi(req.header.Get("X-Request-Deadline-Ms"))
	if err != nil || ms < 3000 || ms > 6000 {
		t.Errorf("X-Request-Deadline-Ms = %q, want about 10s minus 4s", req.header.Get("X-Request-Deadline-Ms"))
	}
	for _, field := range []string{"workspace_id", "site_id", "session_id", "message", "history"} {
		if _, ok := req.body[field]; !ok {
			t.Errorf("body lacks %s: %v", field, req.body)
		}
	}
	// An empty history is a list, not null.
	if history, ok := req.body["history"].([]any); !ok || len(history) != 0 || len(req.body) != 5 {
		t.Errorf("body = %v, want 5 fields and an empty history", req.body)
	}
}

func TestGenerateWithoutTimeLeftDoesNotCall(t *testing.T) {
	var calls atomic.Int32
	c := newClient(t, time.Minute, serve(t, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		respond(w, http.StatusOK, okBody)
	}))
	if _, err := generate(t, c, aiservice.Request{}); !errors.Is(err, aiservice.ErrDeadline) {
		t.Errorf("error = %v, want ErrDeadline", err)
	}
	if calls.Load() != 0 {
		t.Errorf("calls = %d, want 0", calls.Load())
	}
}

func TestGenerateNeedsADeadline(t *testing.T) {
	c := newClient(t, 0, serve(t, func(w http.ResponseWriter, _ *http.Request) { respond(w, http.StatusOK, okBody) }))
	if _, err := c.Generate(context.Background(), aiservice.Request{}); err == nil {
		t.Error("Generate accepted a context without a deadline")
	}
}

func TestGenerateRemovesNUL(t *testing.T) {
	id := uuid.NewString()
	c := newClient(t, 0, serve(t, func(w http.ResponseWriter, _ *http.Request) {
		respond(w, http.StatusOK, `{"answer":"a\u0000b","grounding":"cited","provider":"p\u0000","model":"m\u0000",`+
			`"citations":[{"label":"S1","document_id":"`+id+`","version_id":"`+id+`","chunk_id":"`+id+`",`+
			`"title_at_generation":"t\u0000t","section":"s\u0000s"}]}`)
	}))
	a, err := generate(t, c, aiservice.Request{})
	if err != nil {
		t.Fatal(err)
	}
	if a.Text != "ab" || a.Provider != "p" || a.Model != "m" || len(a.Citations) != 1 ||
		a.Citations[0].Title != "tt" || a.Citations[0].Section == nil || *a.Citations[0].Section != "ss" {
		t.Errorf("answer = %+v", a)
	}
}

func TestGenerateErrors(t *testing.T) {
	const errBody = `{"error":{"code":"rate_limited","message":"TEXT-OF-AI","retryable":true},"request_id":"r"}`
	limited := &aiservice.Error{Status: 429, Code: "rate_limited", Retryable: true}
	cases := []struct {
		name       string
		status     int
		body       string
		retryAfter string
		want       *aiservice.Error // nil: ErrUnavailable
	}{
		{"error format", 429, errBody, "7", limited},
		{"negative Retry-After", 429, errBody, "-1", limited},
		// The contract has seconds only, and the generated parser refuses anything else.
		{"date Retry-After", 429, errBody, "Wed, 21 Oct 2026 07:28:00 GMT", nil},
		{"500 without the format", 500, `oops`, "", &aiservice.Error{Status: 500}},
		{"401 without the format", 401, `{}`, "", &aiservice.Error{Status: 401}},
		{"409 without the format", 409, `{}`, "", nil},
		{"429 without the format", 429, `{}`, "", nil},
		{"502 without the format", 502, `<html>`, "", nil},
		{"503 without the format", 503, `{}`, "", nil},
		{"200 broken JSON", 200, `{"answer":"SECRET-ANSWER`, "", nil},
		{"200 unknown grounding", 200, `{"answer":"a","grounding":"maybe","citations":[]}`, "", nil},
		{"200 empty object", 200, `{}`, "", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			c := newClient(t, 0, serve(t, func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				if tc.retryAfter != "" {
					w.Header().Set("Retry-After", tc.retryAfter)
				}
				respond(w, tc.status, tc.body)
			}))
			_, err := generate(t, c, aiservice.Request{})
			if err == nil {
				t.Fatal("error = nil")
			}
			if calls.Load() != 1 {
				t.Errorf("calls = %d, want 1", calls.Load())
			}
			if strings.Contains(err.Error(), "TEXT-OF-AI") || strings.Contains(err.Error(), "SECRET-ANSWER") {
				t.Errorf("the error quotes the answer of ai-service: %v", err)
			}
			if tc.want == nil {
				if !errors.Is(err, aiservice.ErrUnavailable) {
					t.Errorf("error = %v, want ErrUnavailable", err)
				}
				return
			}
			var aiErr *aiservice.Error
			if !errors.As(err, &aiErr) {
				t.Fatalf("error = %v, want *Error", err)
			}
			if aiErr.Status != tc.want.Status || aiErr.Code != tc.want.Code || aiErr.Retryable != tc.want.Retryable {
				t.Errorf("error = %+v, want %+v", aiErr, tc.want)
			}
			wantAfter := tc.retryAfter == "7"
			if (aiErr.RetryAfter != nil) != wantAfter || (wantAfter && *aiErr.RetryAfter != 7) {
				t.Errorf("RetryAfter = %v for header %q", aiErr.RetryAfter, tc.retryAfter)
			}
		})
	}
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// deadlineAhead has a deadline whose timer never fires: the moment in which a network operation
// has already failed on the deadline and Err is still nil.
type deadlineAhead struct {
	context.Context
	at time.Time
}

func (c deadlineAhead) Deadline() (time.Time, bool) { return c.at, true }

// dialTimeout returns the error that Go's dialer gives when its own time is up. The deadline of
// the dialer is in the past, so it fails at once and without a network.
func dialTimeout(ctx context.Context) (net.Conn, error) {
	expired := &net.Dialer{Deadline: time.Unix(1, 0)}
	return expired.DialContext(ctx, "tcp", "127.0.0.1:1")
}

func TestGenerateTransportFailures(t *testing.T) {
	t.Run("no connection hides the URL", func(t *testing.T) {
		c, err := aiservice.New("http://user:URLSECRET@ai-service", "tok", 0, &http.Client{
			Transport: roundTripper(func(*http.Request) (*http.Response, error) { return nil, errors.New("refused") }),
		})
		if err != nil {
			t.Fatal(err)
		}
		_, err = generate(t, c, aiservice.Request{})
		if !errors.Is(err, aiservice.ErrUnavailable) || strings.Contains(err.Error(), "URLSECRET") {
			t.Errorf("error = %v", err)
		}
	})
	waiting := roundTripper(func(r *http.Request) (*http.Response, error) {
		<-r.Context().Done()
		return nil, r.Context().Err()
	})
	t.Run("deadline", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		_, err := newClient(t, 0, &http.Client{Transport: waiting}).Generate(ctx, aiservice.Request{})
		if !errors.Is(err, aiservice.ErrDeadline) {
			t.Errorf("error = %v, want ErrDeadline", err)
		}
	})
	t.Run("canceled", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		c := newClient(t, 0, &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
			cancel()
			return waiting(r)
		})})
		if _, err := c.Generate(ctx, aiservice.Request{}); !errors.Is(err, aiservice.ErrCanceled) {
			t.Errorf("error = %v, want ErrCanceled", err)
		}
	})
	// The error of the dialer matches context.DeadlineExceeded whatever the context says.
	t.Run("the dialer times out like a deadline", func(t *testing.T) {
		if _, err := dialTimeout(t.Context()); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("dial error = %v, want one that matches context.DeadlineExceeded", err)
		}
	})
	t.Run("dial timeout with a live context", func(t *testing.T) {
		var dials atomic.Int32
		c := newClient(t, 0, &http.Client{Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				dials.Add(1)
				return dialTimeout(ctx)
			},
		}})
		_, err := generate(t, c, aiservice.Request{})
		if !errors.Is(err, aiservice.ErrUnavailable) || errors.Is(err, aiservice.ErrDeadline) {
			t.Errorf("error = %v, want ErrUnavailable", err)
		}
		if n := dials.Load(); n != 1 {
			t.Errorf("%d dials, want 1", n)
		}
	})
	t.Run("dial timeout after the client left", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		c := newClient(t, 0, &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
			cancel()
			_, err := dialTimeout(context.WithoutCancel(r.Context()))
			return nil, err
		})})
		_, err := c.Generate(ctx, aiservice.Request{})
		if !errors.Is(err, aiservice.ErrCanceled) || errors.Is(err, aiservice.ErrDeadline) {
			t.Errorf("error = %v, want ErrCanceled", err)
		}
	})
	t.Run("deadline passed before the context says so", func(t *testing.T) {
		ctx := deadlineAhead{Context: t.Context(), at: time.Now().Add(200 * time.Millisecond)}
		var calls atomic.Int32
		c := newClient(t, 0, &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
			calls.Add(1)
			<-time.After(time.Until(ctx.at))
			_, err := dialTimeout(r.Context())
			return nil, err
		})})
		_, err := c.Generate(ctx, aiservice.Request{})
		if !errors.Is(err, aiservice.ErrDeadline) {
			t.Errorf("error = %v, want ErrDeadline", err)
		}
		if calls.Load() != 1 || ctx.Err() != nil {
			t.Errorf("calls = %d, context error = %v: not the case under test", calls.Load(), ctx.Err())
		}
	})
}
