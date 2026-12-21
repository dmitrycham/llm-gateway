package widget_test

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/dmitrycham/llm-gateway/services/go-api/internal/store"
)

const embedPath = "/embed/demo"

var (
	scriptElement = regexp.MustCompile(`(?s)<script>(.*?)</script>`)
	styleElement  = regexp.MustCompile(`(?s)<style>(.*?)</style>`)
)

// getDocument reads the page. It is HTML, so the helper do, which expects JSON, cannot.
func getDocument(t *testing.T, h *harness, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, http.NoBody)
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s = %d: %s", path, rec.Code, rec.Body.String())
	}
	return rec
}

// content returns the bytes between the tags of the only element that matches.
func content(t *testing.T, document string, element *regexp.Regexp, opening string) string {
	t.Helper()
	matches := element.FindAllStringSubmatch(document, -1)
	if len(matches) != 1 || strings.Count(strings.ToLower(document), opening) != 1 {
		t.Fatalf("want exactly one %s element, got %d", opening, len(matches))
	}
	return matches[0][1]
}

func hashSource(s string) string {
	sum := sha256.Sum256([]byte(s))
	return "'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"
}

// checkPolicy compares the whole Content-Security-Policy, with the hashes computed here from
// the body.
func checkPolicy(t *testing.T, rec *httptest.ResponseRecorder, ancestors string) {
	t.Helper()
	document := rec.Body.String()
	want := "default-src 'none'; script-src " + hashSource(content(t, document, scriptElement, "<script")) +
		"; style-src " + hashSource(content(t, document, styleElement, "<style")) +
		"; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors " + ancestors
	if got := rec.Header().Values("Content-Security-Policy"); len(got) != 1 || got[0] != want {
		t.Errorf("Content-Security-Policy = %q, want %q", got, want)
	}
}

func warnings(t *testing.T, logs string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for line := range strings.Lines(logs) {
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("log line is not JSON: %q: %v", line, err)
		}
		if entry["level"] == "WARN" {
			out = append(out, entry)
		}
	}
	return out
}

func TestEmbed(t *testing.T) {
	h := newHarness(t, defaultConfig)
	sessions := len(h.store.sessions)
	rec := getDocument(t, h, embedPath)

	for name, want := range map[string]string{
		"Content-Type":           "text/html; charset=utf-8",
		"Cache-Control":          "no-cache",
		"X-Content-Type-Options": "nosniff",
	} {
		if got := rec.Header().Values(name); len(got) != 1 || got[0] != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	checkPolicy(t, rec, "'none'")
	for _, name := range []string{"X-Frame-Options", "Etag", "Set-Cookie"} {
		if got := rec.Header().Values(name); len(got) != 0 {
			t.Errorf("%s = %q, want none", name, got)
		}
	}
	if !strings.HasPrefix(strings.ToLower(rec.Body.String()), "<!doctype html>") {
		t.Error("the body is not an HTML document")
	}
	if len(h.store.created) != 0 || len(h.store.sessions) != sessions {
		t.Error("a page view created a session")
	}
	if len(h.ai.requests()) != 0 {
		t.Error("a page view called ai-service")
	}
	if got := warnings(t, h.logs.String()); len(got) != 0 {
		t.Errorf("warnings = %v", got)
	}
}

func TestEmbedFrameAncestors(t *testing.T) {
	cases := []struct {
		name    string
		origins []string
		want    string
		ignored int
	}{
		{"empty list", nil, "'none'", 0},
		{"one origin", []string{"https://a.example"}, "https://a.example", 0},
		{
			"several in their stored order",
			[]string{"https://z.example", "http://a.example", "https://m.sub-domain.example"},
			"https://z.example http://a.example https://m.sub-domain.example", 0,
		},
		{"port", []string{"https://a.example:8443"}, "https://a.example:8443", 0},
		{
			"IPv4 and localhost",
			[]string{"http://192.168.0.10", "http://127.0.0.1:3000", "http://localhost:5173"},
			"http://192.168.0.10 http://127.0.0.1:3000 http://localhost:5173", 0,
		},
		{"only invalid entries", []string{"*", "", "a.example"}, "'none'", 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, defaultConfig)
			h.store.setOrigins("demo", tc.origins...)
			checkPolicy(t, getDocument(t, h, embedPath), tc.want)
			got := warnings(t, h.logs.String())
			if tc.ignored == 0 {
				if len(got) != 0 {
					t.Errorf("warnings = %v", got)
				}
				return
			}
			if len(got) != 1 || got[0]["site_key"] != "demo" || got[0]["ignored"] != float64(tc.ignored) {
				t.Errorf("warnings = %v, want one with %d ignored", got, tc.ignored)
			}
		})
	}
}

func TestEmbedInvalidOrigins(t *testing.T) {
	cases := []struct{ name, origin string }{
		{"empty", ""},
		{"any origin", "*"},
		{"wildcard host", "https://*.example.org"},
		{"wildcard port", "https://a.example:*"},
		{"keyword", "'self'"},
		{"path", "https://a.example/path"},
		{"trailing slash", "https://a.example/"},
		{"query", "https://a.example?x=1"},
		{"second directive", "https://a.example; script-src *"},
		{"semicolon", "https://a.example;"},
		{"two origins", "https://a.example https://b.example"},
		{"comma", "https://a.example,x"},
		{"quote", `https://a.example"`},
		{"leading space", " https://a.example"},
		{"trailing space", "https://a.example "},
		{"trailing newline", "https://a.example\n"},
		{"new header line", "https://a.example\r\nX-Injected: 1"},
		{"javascript", "javascript:alert(1)"},
		{"data", "data:text/html,x"},
		{"other scheme", "ftp://a.example"},
		{"no scheme", "a.example"},
		{"scheme only", "https:"},
		{"no host", "https://"},
		{"user", "https://user@a.example"},
		{"upper case host", "https://A.example"},
		{"upper case scheme", "HTTPS://a.example"},
		{"empty port", "https://a.example:"},
		{"port not a number", "https://a.example:http"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, defaultConfig)
			h.store.setOrigins("demo", "https://first.test", tc.origin, "https://last.test")
			rec := getDocument(t, h, embedPath)
			// The exact value: one script-src, one frame-ancestors, the valid neighbours.
			checkPolicy(t, rec, "https://first.test https://last.test")
			if got := rec.Header().Get("X-Injected"); got != "" {
				t.Error("a stored value added a header")
			}
			got := warnings(t, h.logs.String())
			if len(got) != 1 || got[0]["site_key"] != "demo" || got[0]["ignored"] != float64(1) {
				t.Fatalf("warnings = %v, want one with 1 ignored", got)
			}
			// "*" and "" are too short to search for.
			if text := strings.TrimSpace(tc.origin); len(text) > 1 && strings.Contains(h.logs.String(), text) {
				t.Errorf("the log holds the ignored entry %q", text)
			}
		})
	}
}

func TestEmbedDocument(t *testing.T) {
	h := newHarness(t, defaultConfig)
	rec := getDocument(t, h, embedPath)
	document := rec.Body.String()
	script := content(t, document, scriptElement, "<script")
	styles := content(t, document, styleElement, "<style")
	markup := styleElement.ReplaceAllString(scriptElement.ReplaceAllString(document, ""), "")

	t.Run("the hashes allow the inline script and styles", func(t *testing.T) {
		if strings.TrimSpace(script) == "" || strings.TrimSpace(styles) == "" {
			t.Fatal("empty script or styles")
		}
		checkPolicy(t, rec, "'none'")
		// The browser turns CR LF into LF before it hashes.
		if strings.Contains(document, "\r") {
			t.Error("the document holds a carriage return")
		}
	})
	t.Run("nothing ends an element early", func(t *testing.T) {
		for _, inner := range []string{script, styles} {
			for _, text := range []string{"</script", "</style", "<!--"} {
				if strings.Contains(strings.ToLower(inner), text) {
					t.Errorf("an inline element holds %q", text)
				}
			}
		}
	})
	t.Run("no marker is left", func(t *testing.T) {
		for _, marker := range []string{"{{styles}}", "{{script}}"} {
			if strings.Contains(document, marker) {
				t.Errorf("%s is left", marker)
			}
		}
	})
	t.Run("nothing is loaded from another address", func(t *testing.T) {
		for _, pattern := range []string{`(?i)https?://`, `//[^\s/*]`, `(?i)@import`, `(?i)url\(`} {
			if found := regexp.MustCompile(pattern).FindString(document); found != "" {
				t.Errorf("the document holds %q", found)
			}
		}
		for _, pattern := range []string{`(?i)\s(src|href|action)\s*=`, `(?i)<(link|img|iframe|object|base)\b`} {
			if found := regexp.MustCompile(pattern).FindString(markup); found != "" {
				t.Errorf("the markup holds %q", found)
			}
		}
	})
	t.Run("no handler or style attribute", func(t *testing.T) {
		if found := regexp.MustCompile(`(?i)[\s/"'](on[a-z]+|style)\s*=`).FindString(markup); found != "" {
			t.Errorf("the markup holds %q", found)
		}
	})
	// A guard for the rules "text only" and "the token stays in a variable": no test runs the
	// script.
	t.Run("the script avoids HTML, storage, messages and the console", func(t *testing.T) {
		for _, text := range []string{
			"innerHTML", "outerHTML", "insertAdjacentHTML", "document.write", "eval(", "localStorage",
			"sessionStorage", "document.cookie", "postMessage", "console.",
		} {
			if strings.Contains(script, text) {
				t.Errorf("the script holds %q", text)
			}
		}
	})
}

func TestEmbedSites(t *testing.T) {
	h := newHarness(t, defaultConfig)
	h.store.setOrigins("demo", "https://a.example")
	h.store.setOrigins("other-site", "https://b.example")
	first := getDocument(t, h, embedPath)
	other := getDocument(t, h, "/embed/other-site")
	checkPolicy(t, first, "https://a.example")
	checkPolicy(t, other, "https://b.example")
	if first.Body.String() != other.Body.String() {
		t.Error("two sites got different documents")
	}

	h.store.setOrigins("demo", "https://c.example")
	checkPolicy(t, getDocument(t, h, embedPath), "https://c.example")
	h.store.setOrigins("demo")
	checkPolicy(t, getDocument(t, h, embedPath), "'none'")
}

func TestEmbedSiteKeyLengths(t *testing.T) {
	for _, key := range []string{"abc", "0-9", strings.Repeat("a", 63)} {
		t.Run(key, func(t *testing.T) {
			h := newHarness(t, defaultConfig)
			h.store.setOrigins(key)
			getDocument(t, h, "/embed/"+key)
		})
	}
}

func TestEmbedErrors(t *testing.T) {
	// A malformed key must not reach the store: there it would be a 503 here.
	called := errors.New("the store was called")
	cases := []struct {
		name, path string
		err        error
		status     int
		code       string
		retryable  bool
	}{
		{"unknown site", "/embed/no-such-site", nil, 404, "not_found", false},
		{"site not found by the store", embedPath, store.ErrSiteNotFound, 404, "not_found", false},
		{"database error", embedPath, errors.New("DB-MARKER"), 503, "dependency_unavailable", true},
		{"upper case", "/embed/Demo", called, 404, "not_found", false},
		{"too short", "/embed/ab", called, 404, "not_found", false},
		{"too long", "/embed/" + strings.Repeat("a", 64), called, 404, "not_found", false},
		{"leading dash", "/embed/-demo", called, 404, "not_found", false},
		{"underscore", "/embed/de_mo", called, 404, "not_found", false},
		{"encoded newline", "/embed/demo%0A", called, 404, "not_found", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, defaultConfig)
			h.store.fail["AllowedOrigins"] = tc.err
			rep := do(t.Context(), t, h.handler, http.MethodGet, tc.path, nil, "")
			if rep.code != tc.status || rep.errorCode() != tc.code || rep.errorObject()["retryable"] != tc.retryable {
				t.Errorf("got %d %s", rep.code, rep.raw)
			}
			if rep.header.Get("Content-Type") != "application/json" || rep.body["request_id"] == "" {
				t.Errorf("headers %v, body %s", rep.header, rep.raw)
			}
			if tc.status == 503 && rep.details()["dependency"] != "postgres" {
				t.Errorf("details = %v", rep.details())
			}
			if strings.Contains(rep.raw, "DB-MARKER") {
				t.Error("the answer holds the database error")
			}
		})
	}
}
