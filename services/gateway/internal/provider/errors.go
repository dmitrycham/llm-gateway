package provider

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Class is the normalized error class of a failed attempt (spec §6). The values equal
// the gateway.yaml error codes, except Cancelled, which no client ever receives: the
// client that cancelled is gone.
type Class string

// Error classes.
const (
	ClassProviderError       Class = "provider_error"
	ClassProviderUnavailable Class = "provider_unavailable"
	ClassTimeout             Class = "timeout"
	ClassRateLimited         Class = "rate_limited"
	ClassCancelled           Class = "cancelled"
)

// ErrStreamBroken marks a stream that ended without a finish reason: the client must
// not take the received text for a complete answer (spec §6.5).
var ErrStreamBroken = errors.New("stream broken")

// Error is the normalized error every adapter returns.
type Error struct {
	Class     Class
	Retryable bool
	// RetryAfter is the provider's Retry-After hint, or zero.
	RetryAfter time.Duration
	Provider   string
	// Status is the provider's HTTP status, or zero when there was no response.
	Status int
	// NotSent is true when the request certainly never reached the provider (the
	// connection could not be opened), or the provider refused it before doing any work
	// (a 429 rate limit, Claude's 529 overloaded_error), so repeating it cannot cause a
	// second paid call (gateway.yaml ServiceUnavailable, RateLimited). False means the
	// outcome may be unknown.
	NotSent bool
	Err     error
}

func (e *Error) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s: %s", e.Provider, e.Class)
	if e.Status != 0 {
		fmt.Fprintf(&b, " (status %d)", e.Status)
	}
	if e.Err != nil {
		fmt.Fprintf(&b, ": %v", e.Err)
	}
	return b.String()
}

func (e *Error) Unwrap() error { return e.Err }

// FromContext returns the timeout or cancelled error when ctx is done, otherwise nil.
func FromContext(ctx context.Context, provider string) *Error {
	switch err := ctx.Err(); {
	case errors.Is(err, context.DeadlineExceeded):
		return &Error{Class: ClassTimeout, Retryable: true, Provider: provider, Err: err}
	case err != nil:
		return &Error{Class: ClassCancelled, Provider: provider, Err: err}
	}
	return nil
}

// FromTransport classifies an error from sending a request (no response received):
// the context's own error wins, anything else means the provider was not reachable.
func FromTransport(ctx context.Context, provider string, err error) *Error {
	if e := FromContext(ctx, provider); e != nil {
		e.Err = err
		return e
	}
	// A failed dial (refused, DNS, dial timeout) sent nothing. Any later failure, such as
	// a reset, may have reached the provider.
	var opErr *net.OpError
	notSent := errors.As(err, &opErr) && opErr.Op == "dial"
	return &Error{Class: ClassProviderUnavailable, Retryable: true, Provider: provider, NotSent: notSent, Err: err}
}

// FromStatus classifies a non-2xx provider response. retryAfter is the raw Retry-After
// header; msg is a short description that must not contain message content.
func FromStatus(provider string, status int, retryAfter, msg string) *Error {
	e := &Error{Class: ClassProviderError, Provider: provider, Status: status, Err: errors.New(msg)}
	switch {
	case status == http.StatusTooManyRequests:
		// A rate-limited request is refused before any work and is not billed, so a repeat
		// cannot cause a second paid call; NotSent lets the retry runner tell it from a
		// possibly billed attempt.
		e.Class, e.Retryable, e.NotSent = ClassRateLimited, true, true
		e.RetryAfter = parseRetryAfter(retryAfter)
	case status >= http.StatusInternalServerError:
		e.Retryable = true
		e.RetryAfter = parseRetryAfter(retryAfter)
	}
	return e
}

// Broken returns the error for a stream that ended without a finish reason. When ctx
// is done the class is timeout or cancelled, otherwise provider_error; the error
// always wraps ErrStreamBroken. A broken stream is never retryable: content has
// already been sent, and the model is not switched after the first chunk (spec §6.5).
func Broken(ctx context.Context, provider string, cause error) *Error {
	err := ErrStreamBroken
	if cause != nil {
		err = fmt.Errorf("%w: %w", ErrStreamBroken, cause)
	}
	if e := FromContext(ctx, provider); e != nil {
		e.Retryable = false
		e.Err = err
		return e
	}
	return &Error{Class: ClassProviderError, Provider: provider, Err: err}
}

// parseRetryAfter reads the delay-seconds form only; the HTTP-date form is rare in
// provider APIs, and ignoring it just falls back to the gateway's own backoff.
func parseRetryAfter(v string) time.Duration {
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n < 0 {
		return 0
	}
	return time.Duration(n) * time.Second
}
