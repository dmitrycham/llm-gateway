package provider

import (
	"context"
	"errors"
	"net/http"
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
	}{
		{http.StatusTooManyRequests, "7", ClassRateLimited, true, 7 * time.Second},
		{http.StatusTooManyRequests, "Wed, 21 Oct 2026 07:28:00 GMT", ClassRateLimited, true, 0},
		{http.StatusServiceUnavailable, "", ClassProviderError, true, 0},
		{http.StatusNotFound, "", ClassProviderError, false, 0},
		{http.StatusBadRequest, "3", ClassProviderError, false, 0},
	}
	for _, c := range cases {
		e := FromStatus("p", c.status, c.retryAfter, "msg")
		if e.Class != c.class || e.Retryable != c.retryable || e.RetryAfter != c.wait || e.Status != c.status {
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
