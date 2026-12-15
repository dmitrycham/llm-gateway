package provider

import "context"

type attemptKey struct{}

// WithAttempt returns ctx carrying the 1-based attempt number of a provider call. The
// retry runner sets it; only the mock adapter reads it, to fail differently per attempt.
func WithAttempt(ctx context.Context, n int) context.Context {
	return context.WithValue(ctx, attemptKey{}, n)
}

// AttemptFromContext returns the attempt number, or 1 when none is set.
func AttemptFromContext(ctx context.Context) int {
	if n, ok := ctx.Value(attemptKey{}).(int); ok && n >= 1 {
		return n
	}
	return 1
}
