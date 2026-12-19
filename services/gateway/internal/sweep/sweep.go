// Package sweep runs the gateway's periodic database jobs: settling expired budget
// reservations (budget.RunReaper) and deleting expired generation records (cmd/gateway).
package sweep

import (
	"context"
	"log/slog"
	"time"
)

// Job is one periodic job.
type Job struct {
	// Interval is the time between passes; it must be above 0.
	Interval time.Duration
	// Batch is the most rows one Do call handles.
	Batch int
	// Do handles up to limit rows and returns how many it handled.
	Do func(ctx context.Context, limit int) (int, error)
	// DoneMsg is logged with the count of a batch that handled any row, ErrorMsg with an
	// error of Do.
	DoneMsg, ErrorMsg string
	Logger            *slog.Logger
}

// Run makes a pass at once and then every Interval, until ctx ends. A pass calls Do while a
// batch comes back full. It logs a count that is not 0, and every error; an error ends the
// pass, and the next interval tries again, so a database that is down only fills the log.
func Run(ctx context.Context, j Job) {
	ticker := time.NewTicker(j.Interval)
	defer ticker.Stop()
	for {
		j.pass(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// pass runs batches until one comes back short, ctx ends or a batch fails.
func (j Job) pass(ctx context.Context) {
	for ctx.Err() == nil {
		n, err := j.Do(ctx, j.Batch)
		if err != nil {
			if ctx.Err() == nil {
				j.Logger.ErrorContext(ctx, j.ErrorMsg, "error", err)
			}
			return
		}
		if n > 0 {
			j.Logger.InfoContext(ctx, j.DoneMsg, "count", n)
		}
		if n < j.Batch {
			return
		}
	}
}
