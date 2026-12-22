package adminauth

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/dmitrycham/llm-gateway/services/go-api/internal/clientip"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/ratelimit"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/store"
)

// noUsers knows no administrator; the other methods are never reached.
type noUsers struct{ Store }

func (noUsers) AdminByEmail(context.Context, string) (store.AdminCredentials, error) {
	return store.AdminCredentials{}, store.ErrAdminNotFound
}

// At most 4 password checks run at once. A login that cannot start one gets 429, also for an
// unknown email, which therefore goes through the same check.
func TestLoginWaitsForAFreeCheck(t *testing.T) {
	cases := []struct {
		name    string
		timeout time.Duration // of the request
		waited  time.Duration
	}{
		{"gives up after 2 s", time.Hour, 2 * time.Second},
		{"the client leaves first", time.Second, time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := New(noUsers{}, ratelimit.NewMemory(100, time.Now), clientip.New(nil), Config{SessionTTL: time.Hour}, slog.New(slog.DiscardHandler))
				if cap(h.checks) != 4 {
					t.Fatalf("%d checks at once, want 4", cap(h.checks))
				}
				for range cap(h.checks) {
					h.checks <- struct{}{}
				}
				ctx, cancel := context.WithTimeout(t.Context(), tc.timeout)
				defer cancel()
				req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/v1/auth/login",
					strings.NewReader(`{"email":"a@example.org","password":"p"}`))
				rec := httptest.NewRecorder()
				start := time.Now()
				h.login(rec, req)
				if got := time.Since(start); got != tc.waited {
					t.Errorf("waited %s, want %s", got, tc.waited)
				}
				if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") != "1" ||
					!strings.Contains(rec.Body.String(), `"code":"rate_limited"`) {
					t.Errorf("got %d %v %s", rec.Code, rec.Header(), rec.Body)
				}
				if len(h.checks) != cap(h.checks) {
					t.Errorf("%d checks held, want %d", len(h.checks), cap(h.checks))
				}
			})
		})
	}
}
