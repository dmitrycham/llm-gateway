package provider

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"syscall"
	"testing"
	"time"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/catalog"
)

func TestFromStatus(t *testing.T) {
	cases := []struct {
		status     int
		retryAfter string
		class      Class
		retryable  bool
		wait       time.Duration
		notSent    bool
	}{
		// A 429 is a refusal before any work: it is never billed.
		{http.StatusTooManyRequests, "7", ClassRateLimited, true, 7 * time.Second, true},
		{http.StatusTooManyRequests, "Wed, 21 Oct 2026 07:28:00 GMT", ClassRateLimited, true, 0, true},
		{http.StatusServiceUnavailable, "", ClassProviderError, true, 0, false},
		{http.StatusNotFound, "", ClassProviderError, false, 0, false},
		{http.StatusBadRequest, "3", ClassProviderError, false, 0, false},
	}
	for _, c := range cases {
		e := FromStatus("p", c.status, c.retryAfter, "msg")
		if e.Class != c.class || e.Retryable != c.retryable || e.RetryAfter != c.wait || e.Status != c.status || e.NotSent != c.notSent {
			t.Errorf("FromStatus(%d, %q) = %+v", c.status, c.retryAfter, e)
		}
	}
}

func TestFromTransport(t *testing.T) {
	errDial := errors.New("connection refused")
	if e := FromTransport(t.Context(), "p", errDial); e.Class != ClassProviderUnavailable || !e.Retryable || !errors.Is(e, errDial) {
		t.Errorf("live context: %+v", e)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 0)
	defer cancel()
	<-ctx.Done()
	if e := FromTransport(ctx, "p", errDial); e.Class != ClassTimeout || !e.Retryable {
		t.Errorf("deadline: %+v", e)
	}

	ctx, cancel = context.WithCancel(t.Context())
	cancel()
	if e := FromTransport(ctx, "p", errDial); e.Class != ClassCancelled || e.Retryable {
		t.Errorf("cancelled: %+v", e)
	}
}

// Only a failed dial proves the request never reached the provider.
func TestFromTransportNotSent(t *testing.T) {
	dial := &url.Error{Op: "Post", URL: "http://p/api/chat", Err: &net.OpError{
		Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED,
	}}
	cases := map[string]struct {
		err     error
		notSent bool
	}{
		"dial refused":         {dial, true},
		"dial wrapped again":   {fmt.Errorf("ollama: %w", dial), true},
		"bare dial op error":   {&net.OpError{Op: "dial", Net: "tcp", Err: errors.New("no such host")}, true},
		"read after connect":   {&url.Error{Op: "Post", URL: "http://p", Err: &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}}, false},
		"write after connect":  {&url.Error{Op: "Post", URL: "http://p", Err: &net.OpError{Op: "write", Net: "tcp", Err: syscall.EPIPE}}, false},
		"connection reset":     {syscall.ECONNRESET, false},
		"plain error":          {errors.New("unexpected EOF"), false},
		"url error without op": {&url.Error{Op: "Post", URL: "http://p", Err: errors.New("EOF")}, false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			e := FromTransport(t.Context(), "p", tc.err)
			if e.Class != ClassProviderUnavailable || !e.Retryable || e.NotSent != tc.notSent || !errors.Is(e, tc.err) {
				t.Errorf("FromTransport = %+v, want provider_unavailable, retryable, NotSent %v", e, tc.notSent)
			}
		})
	}

	// The context's own error still wins over a failed dial.
	ctx, cancel := context.WithTimeout(t.Context(), 0)
	defer cancel()
	<-ctx.Done()
	if e := FromTransport(ctx, "p", dial); e.Class != ClassTimeout || !errors.Is(e, dial) {
		t.Errorf("dial after the deadline = %+v, want timeout", e)
	}
}

func TestBroken(t *testing.T) {
	cause := errors.New("eof")
	e := Broken(t.Context(), "p", cause)
	if e.Class != ClassProviderError || e.Retryable || !errors.Is(e, ErrStreamBroken) || !errors.Is(e, cause) {
		t.Errorf("Broken = %+v", e)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 0)
	defer cancel()
	<-ctx.Done()
	if e := Broken(ctx, "p", nil); e.Class != ClassTimeout || e.Retryable || !errors.Is(e, ErrStreamBroken) {
		t.Errorf("Broken after the deadline = %+v, want a non-retryable timeout", e)
	}
	if got := Broken(t.Context(), "ollama", cause).Error(); got != "ollama: provider_error: stream broken: eof" {
		t.Errorf("Error() = %q", got)
	}
}

type nopProvider struct{ ChatProvider }

func TestRegistry(t *testing.T) {
	cat, err := catalog.Parse([]byte(`{"models":[
		{"alias":"a","provider":"mock","provider_model":"echo","capabilities":[]},
		{"alias":"b","provider":"ollama","provider_model":"m","capabilities":["seed"]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	m, o := nopProvider{}, nopProvider{}
	reg, err := NewRegistry(cat, map[string]ChatProvider{"mock": m, "ollama": o})
	if err != nil {
		t.Fatal(err)
	}
	rt, err := reg.Resolve("b")
	if err != nil || rt.Entry.ProviderModel != "m" || !rt.Entry.Supports("seed") {
		t.Errorf("Resolve(b) = %+v, %v", rt, err)
	}
	if _, err := reg.Resolve("c"); !errors.Is(err, ErrUnknownModel) {
		t.Errorf("Resolve(c) = %v, want ErrUnknownModel", err)
	}
	if got := reg.Aliases(); len(got) != 2 || got[0] != "a" {
		t.Errorf("Aliases() = %v", got)
	}

	if _, err := NewRegistry(cat, map[string]ChatProvider{"mock": m}); err == nil {
		t.Error("NewRegistry without an ollama adapter succeeded")
	}
}
