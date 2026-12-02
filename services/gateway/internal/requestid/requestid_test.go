package requestid_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/requestid"
)

const (
	validUUID  = "0193a1f0-9d12-7c33-a1b2-6f8e9d0c1b2a"
	validULID  = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	upperUUID  = "0193A1F0-9D12-7C33-A1B2-6F8E9D0C1B2A"
	lowerULID  = "01arz3ndektsv4rrffq69g5fav"
	nginxStyle = "5f3c1e2a9b7d4c6e8f0a1b2c3d4e5f60"
)

func TestValid(t *testing.T) {
	cases := map[string]bool{
		validUUID:                              true,
		upperUUID:                              true,
		validULID:                              true,
		lowerULID:                              true,
		"":                                     false,
		nginxStyle:                             false,
		"nginx-abc":                            false,
		validUUID + "\n":                       false,
		" " + validUUID:                        false,
		validUUID + "0":                        false,
		"0193a1f0-9d12-7c33-a1b2":              false,
		"81ARZ3NDEKTSV4RRFFQ69G5FAV":           false, // a ULID above the 128-bit range
		"01ARZ3NDEKTSV4RRFFQ69G5FAI":           false, // I is not Crockford base32
		"01ARZ3NDEKTSV4RRFFQ69G5FAU":           false, // U is not Crockford base32
		"01ARZ3NDEKTSV4RRFFQ69G5FA":            false, // 25 characters
		"0193a1f0-9d12-7c33-a1b2-6f8e9d0c1b2g": false,
	}
	for id, want := range cases {
		t.Run(id, func(t *testing.T) {
			if got := requestid.Valid(id); got != want {
				t.Errorf("Valid(%q) = %v, want %v", id, got, want)
			}
		})
	}
}

func TestNew(t *testing.T) {
	a, b := requestid.New(), requestid.New()
	for _, id := range []string{a, b} {
		assertUUIDv7(t, id)
		if !requestid.Valid(id) {
			t.Errorf("Valid(New()) = false for %q", id)
		}
	}
	if a == b {
		t.Errorf("New returned %q twice", a)
	}
}

func TestContext(t *testing.T) {
	if got := requestid.FromContext(t.Context()); got != "" {
		t.Errorf("FromContext(empty) = %q, want \"\"", got)
	}
	ctx := requestid.NewContext(t.Context(), validUUID)
	if got := requestid.FromContext(ctx); got != validUUID {
		t.Errorf("FromContext = %q, want %q", got, validUUID)
	}
}

// seen is what the next handler observed.
type seen struct {
	called    bool
	header    string
	fromCtx   string
	nHeaders  int
	respValue string
}

func serve(t *testing.T, incoming []string) (seen, *httptest.ResponseRecorder) {
	t.Helper()
	var s seen
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.called = true
		s.header = r.Header.Get(requestid.Header)
		s.nHeaders = len(r.Header.Values(requestid.Header))
		s.fromCtx = requestid.FromContext(r.Context())
		s.respValue = w.Header().Get(requestid.Header)
	})
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/models", http.NoBody)
	for _, v := range incoming {
		req.Header.Add(requestid.Header, v)
	}
	rec := httptest.NewRecorder()
	requestid.Middleware(next).ServeHTTP(rec, req)
	return s, rec
}

func TestMiddlewareKeepsValidID(t *testing.T) {
	for name, id := range map[string]string{
		"uuid":       validUUID,
		"upper uuid": upperUUID,
		"ulid":       validULID,
	} {
		t.Run(name, func(t *testing.T) {
			s, rec := serve(t, []string{id})
			if !s.called {
				t.Fatal("next was not called")
			}
			assertSameID(t, s, rec, id)
		})
	}
}

func TestMiddlewareReplacesMissingOrInvalidID(t *testing.T) {
	cases := map[string][]string{
		"missing":       nil,
		"empty":         {""},
		"nginx hex":     {nginxStyle},
		"free text":     {"nginx-abc"},
		"trailing junk": {validUUID + " x"},
	}
	for name, incoming := range cases {
		t.Run(name, func(t *testing.T) {
			s, rec := serve(t, incoming)
			if !s.called {
				t.Fatal("next was not called")
			}
			got := rec.Header().Get(requestid.Header)
			assertUUIDv7(t, got)
			for _, in := range incoming {
				if in != "" && got == in {
					t.Errorf("invalid ID %q was kept", in)
				}
			}
			assertSameID(t, s, rec, got)
		})
	}
}

// The middleware sets (not adds) the request header, so next sees one value.
func TestMiddlewareReplacesRepeatedHeader(t *testing.T) {
	s, rec := serve(t, []string{validUUID, validULID})
	if s.nHeaders != 1 {
		t.Errorf("next saw %d X-Request-ID values, want 1", s.nHeaders)
	}
	assertSameID(t, s, rec, validUUID)
}

func TestMiddlewareSetsSpanAttribute(t *testing.T) {
	for name, incoming := range map[string][]string{"kept": {validULID}, "generated": nil} {
		t.Run(name, func(t *testing.T) {
			rec := tracetest.NewSpanRecorder()
			tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
			t.Cleanup(func() { _ = tp.Shutdown(t.Context()) })
			ctx, span := tp.Tracer("test").Start(t.Context(), "request")

			req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/", http.NoBody)
			for _, v := range incoming {
				req.Header.Set(requestid.Header, v)
			}
			resp := httptest.NewRecorder()
			requestid.Middleware(http.NotFoundHandler()).ServeHTTP(resp, req)
			span.End()

			ended := rec.Ended()
			if len(ended) != 1 {
				t.Fatalf("got %d spans, want 1", len(ended))
			}
			want := resp.Header().Get(requestid.Header)
			var got string
			for _, kv := range ended[0].Attributes() {
				if string(kv.Key) == requestid.SpanAttribute {
					got = kv.Value.AsString()
				}
			}
			if got != want {
				t.Errorf("span %s = %q, want the response ID %q", requestid.SpanAttribute, got, want)
			}
		})
	}
}

func assertSameID(t *testing.T, s seen, rec *httptest.ResponseRecorder, want string) {
	t.Helper()
	if got := rec.Header().Get(requestid.Header); got != want {
		t.Errorf("response header = %q, want %q", got, want)
	}
	if s.header != want {
		t.Errorf("request header seen by next = %q, want %q", s.header, want)
	}
	if s.fromCtx != want {
		t.Errorf("FromContext in next = %q, want %q", s.fromCtx, want)
	}
	if s.respValue != want {
		t.Errorf("response header seen by next = %q, want %q (set before next runs)", s.respValue, want)
	}
}

func assertUUIDv7(t *testing.T, id string) {
	t.Helper()
	parsed, err := uuid.Parse(id)
	if err != nil || parsed.Version() != 7 || parsed.String() != id {
		t.Errorf("ID = %q, want a canonical UUIDv7", id)
	}
}
