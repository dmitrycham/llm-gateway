package chatapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/retry"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/store"
)

// TTFCSpanAttribute is the span attribute that holds the time from arrival to the first
// flushed SSE chunk, in milliseconds.
const TTFCSpanAttribute = "gateway.time_to_first_chunk_ms"

// chunk is gateway.yaml ChatCompletionChunk.
type chunk struct {
	ID      string        `json:"id"`
	Object  string        `json:"object"`
	Created int64         `json:"created"`
	Model   string        `json:"model"`
	Choices []chunkChoice `json:"choices"`
	// Usage is null on every chunk except the usage chunk of include_usage.
	Usage *usage `json:"usage"`
}

type chunkChoice struct {
	Index        int     `json:"index"`
	Delta        delta   `json:"delta"`
	FinishReason *string `json:"finish_reason"`
}

// delta is empty on the finish chunk. Content is a pointer so the role chunk can send
// the contract's "content": "".
type delta struct {
	Role    string  `json:"role,omitempty"`
	Content *string `json:"content,omitempty"`
}

// chunker builds the chunks of one stream: they share the ID, creation time and model.
type chunker struct {
	id      string
	created int64
	model   string
}

func newChunker(alias string, now time.Time) chunker {
	return chunker{id: newCompletionID(), created: now.Unix(), model: alias}
}

func (c chunker) choice(d delta, finish *string) chunk {
	return chunk{
		ID: c.id, Object: "chat.completion.chunk", Created: c.created, Model: c.model,
		Choices: []chunkChoice{{Delta: d, FinishReason: finish}},
	}
}

func (c chunker) usage(u provider.Usage) chunk {
	nu := newUsage(u)
	return chunk{
		ID: c.id, Object: "chat.completion.chunk", Created: c.created, Model: c.model,
		Choices: []chunkChoice{}, Usage: &nu,
	}
}

// sseWriter sends SSE events, each flushed on its own.
type sseWriter struct {
	w  http.ResponseWriter
	rc *http.ResponseController
	// limit caps every write deadline at the call deadline plus replyWriteTimeout, so a
	// slow reader cannot keep the stream past the shutdown drain (cmd/gateway).
	limit time.Time
	// flushed is called once, after the first successful flush.
	flushed func()
}

// start commits the 200 and the stream headers. The status cannot change after this.
func (s *sseWriter) start() {
	h := s.w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	s.w.WriteHeader(http.StatusOK)
}

// send writes one event and flushes it. The write deadline covers only this write and
// flush and is cleared after it, so a provider that is slow to send the next chunk is
// never blamed on the client. Deadline errors are ignored, as in limitWrite: a writer
// without deadline support just writes without one.
func (s *sseWriter) send(data []byte) error {
	d := time.Now().Add(replyWriteTimeout)
	if !s.limit.IsZero() && d.After(s.limit) {
		d = s.limit
	}
	_ = s.rc.SetWriteDeadline(d)
	event := make([]byte, 0, len(data)+8)
	event = append(event, "data: "...)
	event = append(event, data...)
	event = append(event, "\n\n"...)
	if _, err := s.w.Write(event); err != nil {
		return fmt.Errorf("write event: %w", err)
	}
	if err := s.rc.Flush(); err != nil {
		return fmt.Errorf("flush event: %w", err)
	}
	_ = s.rc.SetWriteDeadline(time.Time{})
	if s.flushed != nil {
		s.flushed()
		s.flushed = nil
	}
	return nil
}

func (s *sseWriter) sendChunk(c chunk) error {
	data, err := json.Marshal(c)
	if err != nil {
		// Our own chunk type always marshals; this guards against a future change.
		return fmt.Errorf("marshal chunk: %w", err)
	}
	return s.send(data)
}

// serveStream answers stream=true (ADR-004, gateway.yaml "Streaming"). Until the first
// byte is sent, a failure is a normal JSON error. After it, a failure just ends the
// stream without [DONE], so the client can tell a broken stream from a finished one.
// The attempt that streams is recorded once, when the stream ends; an attempt that failed
// before its first delta is retried, or falls back to the next candidate, like a plain
// call, and is recorded by the runner's report. After the first delta neither can happen.
// base is the request every attempt sends, with its candidate's model settings.
//
// The budget gate runs before each attempt's Stream call, so a budget refusal is a normal
// JSON error before any byte.
func (h *Handler) serveStream(callCtx context.Context, w http.ResponseWriter, r *http.Request,
	a attempt, in chatInput, cands []provider.Route, base provider.ChatRequest, arrived time.Time,
	rb *requestBudget, gate retry.Gate,
) {
	// Set by the attempt that got its first delta (or io.EOF); relay goes on from there.
	var (
		stream provider.ChatStream
		text   string
		err    error
	)
	run, callErr := h.retry.RunRouteGated(callCtx, breakerKeys(cands), gate, func(at retry.Attempt) error {
		if stream != nil {
			// Defensive: a stream from an earlier attempt is never left open. RunRoute ends at
			// the first success, so this should not happen.
			_ = stream.Close()
			stream, text, err = nil, "", nil
		}
		c := cands[at.Candidate]
		s, serr := c.Adapter.Stream(at.Ctx, candidateRequest(base, c.Entry))
		if serr != nil {
			return serr
		}
		// Wait for the first delta before committing the 200, so a provider that fails
		// before sending anything still gets its proper status, and the attempt can be
		// retried. The attempt timeout covers this wait only.
		t, rerr := s.Recv()
		if rerr == nil && at.Ctx.Err() != nil {
			// The first delta came after the attempt or the budget ended or the client left:
			// nothing is sent yet, so this is still a normal JSON error, not a 200 with no
			// content.
			rerr = provider.FromContext(at.Ctx, c.Entry.Provider)
		}
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			// Stop the provider before the error reply, the usage insert or the next attempt.
			_ = s.Close()
			return rerr
		}
		// Commit point: from here only the request deadline ends the stream. When the
		// attempt timer fired after the check above, the context is cancelled already; the
		// stream cannot be read, so drop it and let Run make it a retryable attempt timeout.
		if !at.Settle() {
			_ = s.Close()
			return provider.FromContext(at.Ctx, c.Entry.Provider)
		}
		stream, text, err = s, t, rerr
		// A success for the runner and the breaker (also as a half-open probe): a stream
		// fault after the first delta is never retried, never falls back and does not count
		// for the breaker (retry.Health); relay records it as this attempt's outcome.
		return nil
	}, h.report(r.Context(), a, cands, rb))
	a.route = cands[run.Candidate]
	a.n = run.Attempt
	a.reservation = rb.gate.Reservation()
	if callErr != nil {
		if stream != nil {
			// Defensive: RunRoute ends at the first success, so a failed run holds no stream.
			_ = stream.Close()
		}
		a.latency, a.err = run.Latency, run.Err
		deadlineHit := errors.Is(callCtx.Err(), context.DeadlineExceeded)
		if run.Attempt == 0 {
			h.notCalled(w, r, a, callErr, deadlineHit, rb.attempted)
			return
		}
		h.fail(w, r, a, callErr, deadlineHit)
		return
	}
	start := run.Start
	// Closed as soon as it is no longer read (below); the defer only covers a panic.
	closeStream := sync.OnceValue(stream.Close)
	defer func() { _ = closeStream() }()

	sw := &sseWriter{w: w, rc: http.NewResponseController(w)}
	if dl, ok := callCtx.Deadline(); ok {
		sw.limit = dl.Add(replyWriteTimeout)
	}
	sw.flushed = func() {
		a.ttfc = time.Since(arrived)
		trace.SpanFromContext(r.Context()).SetAttributes(attribute.Int64(TTFCSpanAttribute, a.ttfc.Milliseconds()))
	}
	sw.start()
	outcome, code, finished, cause := relay(callCtx, sw, newChunker(in.alias, time.Now()), stream, text, err, in.includeUsage)
	// Stop the provider before the usage insert: after a write error the client may
	// still be connected, so nothing else cancels the call yet.
	_ = closeStream()
	a.latency = time.Since(start)
	if finished {
		// The provider did its part, even when the client left before the last events: Result
		// is valid after io.EOF, and the attempt is charged its usage.
		res := stream.Result()
		a.usage, a.usageSource = res.Usage, res.UsageSource
	} else {
		// A stream that broke or was cut off after its first byte may have been billed for more
		// than it reported: it is charged its reserved amount (budget.ChargeReserved).
		a.err = cause
	}

	switch outcome {
	case store.OutcomeCancelled:
		h.logger.DebugContext(r.Context(), "client gone during the stream", "request_id", a.requestID, "error", cause)
	case store.OutcomeError:
		h.logger.WarnContext(r.Context(), "stream ended early",
			"request_id", a.requestID, "provider", a.route.Entry.Provider, "error", cause)
	}
	h.record(r.Context(), a, outcome, code)
}

// relay sends the stream to the client, starting from the first Recv result, and
// returns the usage outcome and error code, and whether the provider finished the stream
// (Recv returned io.EOF, so Result is valid), also when a write to the client failed after
// that. The first cause that ends the stream wins:
// a failed write means the client is gone; a failed Recv keeps the class the provider
// error got when it happened (provider.Broken), not what the context says afterwards.
// Once ctx has ended, no more content is sent: the deadline covers the whole stream,
// even text the provider had already buffered.
func relay(ctx context.Context, sw *sseWriter, ch chunker, stream provider.ChatStream, text string, err error,
	includeUsage bool,
) (outcome, code string, finished bool, cause error) {
	gone := func(werr error) (string, string, bool, error) {
		return store.OutcomeCancelled, string(provider.ClassCancelled), errors.Is(err, io.EOF), werr
	}

	empty := ""
	if werr := sw.sendChunk(ch.choice(delta{Role: provider.RoleAssistant, Content: &empty}, nil)); werr != nil {
		return gone(werr)
	}
	for err == nil {
		if cerr := ctx.Err(); cerr != nil {
			outcome, code = streamFailure(cerr)
			return outcome, code, false, fmt.Errorf("stream budget ended: %w", cerr)
		}
		if text != "" {
			if werr := sw.sendChunk(ch.choice(delta{Content: &text}, nil)); werr != nil {
				return gone(werr)
			}
		}
		text, err = stream.Recv()
	}
	if !errors.Is(err, io.EOF) {
		outcome, code = streamFailure(err)
		return outcome, code, false, err
	}

	res := stream.Result()
	finish := res.FinishReason
	if werr := sw.sendChunk(ch.choice(delta{}, &finish)); werr != nil {
		return gone(werr)
	}
	if includeUsage {
		if werr := sw.sendChunk(ch.usage(res.Usage)); werr != nil {
			return gone(werr)
		}
	}
	if werr := sw.send([]byte("[DONE]")); werr != nil {
		return gone(werr)
	}
	return store.OutcomeSuccess, "", true, nil
}

// streamFailure maps a Recv error after the first byte to the usage outcome and code.
func streamFailure(err error) (outcome, code string) {
	pe, ok := errors.AsType[*provider.Error](err)
	if !ok {
		class := provider.ClassProviderError
		if errors.Is(err, context.DeadlineExceeded) {
			class = provider.ClassTimeout
		}
		pe = &provider.Error{Class: class, Err: err}
	}
	if pe.Class == provider.ClassCancelled || errors.Is(err, context.Canceled) {
		return store.OutcomeCancelled, string(provider.ClassCancelled)
	}
	// deadlineHit is false: the class already says whether the deadline ended the call.
	return store.OutcomeError, string(mapError(pe, false).code)
}
