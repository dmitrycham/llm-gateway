// Package mock is a deterministic chat adapter for development, tests and CI
// (LLM_PROVIDER=mock). It makes no network calls.
//
// The provider model name in the catalog chooses the behaviour, so a test picks a
// failure mode by model alias, the way a real client would pick a model:
//
//   - echo: answers "Mock answer: <last user message>", streamed word by word;
//   - broken-stream: streams two chunks, then fails without a finish reason;
//   - error: fails before the first chunk as an unavailable provider.
package mock

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/catalog"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
)

// Provider model names the adapter understands.
const (
	ModelEcho         = "echo"
	ModelBrokenStream = "broken-stream"
	ModelError        = "error"
)

// brokenAfter is the number of chunks broken-stream sends before it fails.
const brokenAfter = 2

const name = catalog.ProviderMock

var errClosed = errors.New("mock: stream closed")

// Adapter is the mock chat adapter.
type Adapter struct {
	chunkDelay time.Duration
}

// New returns an adapter that waits chunkDelay before each chunk; a plain call waits
// the same total time, so latency looks the same in both modes.
func New(chunkDelay time.Duration) *Adapter {
	return &Adapter{chunkDelay: chunkDelay}
}

// Generate implements provider.ChatProvider.
func (a *Adapter) Generate(ctx context.Context, req provider.ChatRequest) (provider.ChatResult, error) {
	start := time.Now()
	if err := before(ctx, req.Model); err != nil {
		return provider.ChatResult{}, err
	}
	if req.Model == ModelBrokenStream {
		// A plain call has no stream to break; it fails as a whole.
		return provider.ChatResult{}, &provider.Error{
			Class: provider.ClassProviderError, Provider: name, Err: errors.New("simulated provider failure"),
		}
	}
	ans := answerFor(req)
	if err := sleep(ctx, a.chunkDelay*time.Duration(len(ans.chunks))); err != nil {
		return provider.ChatResult{}, err
	}
	return ans.result(req.Model, time.Since(start)), nil
}

// Stream implements provider.ChatProvider.
func (a *Adapter) Stream(ctx context.Context, req provider.ChatRequest) (provider.ChatStream, error) {
	if err := before(ctx, req.Model); err != nil {
		return nil, err
	}
	breakAt := -1
	if req.Model == ModelBrokenStream {
		breakAt = brokenAfter
	}
	return &stream{
		ctx: ctx, delay: a.chunkDelay, ans: answerFor(req), model: req.Model,
		breakAt: breakAt, start: time.Now(),
	}, nil
}

// before runs the checks shared by both modes: a done context, the error model and
// an unknown model name.
func before(ctx context.Context, model string) error {
	if e := provider.FromContext(ctx, name); e != nil {
		return e
	}
	switch model {
	case ModelEcho, ModelBrokenStream:
		return nil
	case ModelError:
		return &provider.Error{
			Class: provider.ClassProviderUnavailable, Retryable: true, Provider: name,
			NotSent: true, Err: errors.New("simulated outage"),
		}
	default:
		return &provider.Error{
			Class: provider.ClassProviderError, Provider: name, Status: 404,
			Err: fmt.Errorf("unknown mock model %q", model),
		}
	}
}

type answer struct {
	chunks []string
	finish string
	input  int
}

// answerFor builds the deterministic answer. Tokens are whitespace-separated words:
// a crude count, so the usage is marked as estimated. Sampling settings and
// ReasoningEffort are ignored: the answer depends on the messages only.
func answerFor(req provider.ChatRequest) answer {
	var last string
	input := 0
	for _, m := range req.Messages {
		input += len(strings.Fields(m.Content))
		if m.Role == provider.RoleUser {
			last = m.Content
		}
	}
	words := strings.Fields("Mock answer: " + last)
	finish := provider.FinishStop
	if req.MaxOutputTokens != nil && *req.MaxOutputTokens < len(words) {
		words = words[:max(*req.MaxOutputTokens, 0)]
		finish = provider.FinishLength
	}
	chunks := make([]string, len(words))
	for i, w := range words {
		if i > 0 {
			w = " " + w
		}
		chunks[i] = w
	}
	return answer{chunks: chunks, finish: finish, input: input}
}

func (a answer) result(model string, latency time.Duration) provider.ChatResult {
	return provider.ChatResult{
		Content:      strings.Join(a.chunks, ""),
		Provider:     name,
		Model:        model,
		Usage:        provider.Usage{InputTokens: a.input, OutputTokens: len(a.chunks)},
		UsageSource:  provider.UsageEstimated,
		Latency:      latency,
		FinishReason: a.finish,
	}
}

type stream struct {
	ctx     context.Context //nolint:containedctx // the stream lives within one request
	delay   time.Duration
	ans     answer
	model   string
	breakAt int
	start   time.Time
	next    int
	done    bool
	closed  bool
	res     provider.ChatResult
}

func (s *stream) Recv() (string, error) {
	switch {
	case s.closed:
		return "", errClosed
	case s.done:
		return "", io.EOF
	case s.next == s.breakAt:
		return "", provider.Broken(s.ctx, name, errors.New("simulated stream failure"))
	}
	if s.next == len(s.ans.chunks) {
		s.done = true
		s.res = s.ans.result(s.model, time.Since(s.start))
		return "", io.EOF
	}
	if err := sleep(s.ctx, s.delay); err != nil {
		return "", provider.Broken(s.ctx, name, err)
	}
	c := s.ans.chunks[s.next]
	s.next++
	return c, nil
}

func (s *stream) Result() provider.ChatResult { return s.res }

func (s *stream) Close() error {
	s.closed = true
	return nil
}

// sleep waits d or until ctx is done, and returns the normalized context error.
func sleep(ctx context.Context, d time.Duration) error {
	if d > 0 {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-ctx.Done():
		case <-t.C:
		}
	}
	if e := provider.FromContext(ctx, name); e != nil {
		return e
	}
	return nil
}
