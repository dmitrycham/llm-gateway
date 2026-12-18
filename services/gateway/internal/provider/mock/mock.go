// Package mock is a deterministic chat adapter for development, tests and CI
// (LLM_PROVIDER=mock). It makes no network calls.
//
// The provider model name in the catalog chooses the behaviour, so a test picks a
// failure mode by model alias, the way a real client would pick a model:
//
//   - echo: answers "Mock answer: <last user message>", streamed word by word;
//   - broken-stream: streams two chunks, then fails without a finish reason;
//   - error: fails before the first chunk as an unavailable provider.
//
// Fault injection, for retry tests: a last user message to echo, or a first text to embed
// with any model but error, of the form "mock:fault <steps>" fails per attempt
// (provider.AttemptFromContext).
// Steps are comma-separated, such as "mock:fault 429,500,ok"; attempt n uses step n, and
// the last step repeats for later attempts:
//
//   - ok: the normal answer;
//   - 429: rate_limited, never billed, with Retry-After FaultRetryAfter;
//   - 500: a retryable provider_error;
//   - 529: provider_unavailable, never sent (an overloaded provider);
//   - timeout: waits until the context ends;
//   - slow: the normal answer, every chunk after FaultSlowDelay.
//
// Faults happen before any chunk. An empty or unknown step list fails with a
// non-retryable 400 provider_error, so a typo is never retried. In chat, broken-stream
// and error ignore the directive; in embeddings, only error does (Embed applies it with
// broken-stream as with any other model).
package mock

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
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

// Fault injection: the directive prefix and the step names.
const (
	FaultPrefix  = "mock:fault"
	FaultOK      = "ok"
	Fault429     = "429"
	Fault500     = "500"
	Fault529     = "529"
	FaultTimeout = "timeout"
	FaultSlow    = "slow"
)

const (
	// FaultRetryAfter is the Retry-After of the 429 step.
	FaultRetryAfter = time.Second
	// FaultSlowDelay is the delay before each chunk of the slow step.
	FaultSlowDelay = time.Second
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
	delay, err := a.chatFault(ctx, req)
	if err != nil {
		return provider.ChatResult{}, err
	}
	ans := answerFor(req)
	if err := sleep(ctx, delay*time.Duration(len(ans.chunks))); err != nil {
		return provider.ChatResult{}, err
	}
	return ans.result(req.Model, time.Since(start)), nil
}

// Stream implements provider.ChatProvider.
func (a *Adapter) Stream(ctx context.Context, req provider.ChatRequest) (provider.ChatStream, error) {
	if err := before(ctx, req.Model); err != nil {
		return nil, err
	}
	delay, err := a.chatFault(ctx, req)
	if err != nil {
		return nil, err
	}
	breakAt := -1
	if req.Model == ModelBrokenStream {
		breakAt = brokenAfter
	}
	return &stream{
		ctx: ctx, delay: delay, ans: answerFor(req), model: req.Model,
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

// chatFault applies the fault directive of an echo request (package comment) and returns
// the chunk delay of the answer, or the error of the step.
func (a *Adapter) chatFault(ctx context.Context, req provider.ChatRequest) (time.Duration, error) {
	if req.Model != ModelEcho {
		return a.chunkDelay, nil
	}
	return a.fault(ctx, lastUserMessage(req.Messages))
}

// fault applies the fault directive in text, if it has one, for the attempt in ctx. It
// returns the chunk delay of a normal answer, or the error of the step. No error quotes
// the text.
func (a *Adapter) fault(ctx context.Context, text string) (time.Duration, error) {
	steps, ok := faultSteps(text)
	if !ok {
		return a.chunkDelay, nil
	}
	if len(steps) == 0 {
		return 0, &provider.Error{
			Class: provider.ClassProviderError, Provider: name, Status: http.StatusBadRequest,
			Err: errors.New("unknown mock fault step"),
		}
	}
	switch steps[min(provider.AttemptFromContext(ctx), len(steps))-1] {
	case Fault429:
		return 0, &provider.Error{
			Class: provider.ClassRateLimited, Retryable: true, NotSent: true, Provider: name,
			Status: http.StatusTooManyRequests, RetryAfter: FaultRetryAfter, Err: errors.New("simulated rate limit"),
		}
	case Fault500:
		return 0, &provider.Error{
			Class: provider.ClassProviderError, Retryable: true, Provider: name, Status: http.StatusInternalServerError,
			Err: errors.New("simulated server error"),
		}
	case Fault529:
		return 0, &provider.Error{
			Class: provider.ClassProviderUnavailable, Retryable: true, NotSent: true, Provider: name,
			Status: statusOverloaded, Err: errors.New("simulated overload"),
		}
	case FaultTimeout:
		<-ctx.Done()
		return 0, provider.FromContext(ctx, name)
	case FaultSlow:
		return FaultSlowDelay, nil
	default: // FaultOK
		return a.chunkDelay, nil
	}
}

// statusOverloaded is Claude's 529 overloaded_error, which net/http has no name for.
const statusOverloaded = 529

// faultSteps parses a fault directive. ok is false when text has none; steps is empty
// when the directive has no steps or an unknown one.
func faultSteps(text string) (steps []string, ok bool) {
	rest, ok := strings.CutPrefix(strings.TrimSpace(text), FaultPrefix)
	if !ok {
		return nil, false
	}
	if rest == "" {
		return nil, true
	}
	if rest[0] != ' ' {
		// Such as "mock:faulty": not the directive.
		return nil, false
	}
	for step := range strings.SplitSeq(strings.TrimSpace(rest), ",") {
		step = strings.TrimSpace(step)
		switch step {
		case FaultOK, Fault429, Fault500, Fault529, FaultTimeout, FaultSlow:
			steps = append(steps, step)
		default:
			return nil, true
		}
	}
	return steps, true
}

// lastUserMessage is the content of the last user message, or "".
func lastUserMessage(msgs []provider.Message) string {
	var last string
	for _, m := range msgs {
		if m.Role == provider.RoleUser {
			last = m.Content
		}
	}
	return last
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

// Embed implements provider.EmbeddingProvider. It returns one deterministic unit vector
// per input text, in input order, of length req.Dimensions. ModelError fails as an
// unavailable provider before any work is done. The first text may hold a fault directive
// (package comment); slow waits FaultSlowDelay once.
func (a *Adapter) Embed(ctx context.Context, req provider.EmbeddingRequest) (provider.EmbeddingResult, error) {
	start := time.Now()
	if e := provider.FromContext(ctx, name); e != nil {
		return provider.EmbeddingResult{}, e
	}
	if req.Model == ModelError {
		return provider.EmbeddingResult{}, &provider.Error{
			Class: provider.ClassProviderUnavailable, Retryable: true, Provider: name,
			NotSent: true, Err: errors.New("simulated outage"),
		}
	}
	if req.Dimensions < 1 {
		return provider.EmbeddingResult{}, &provider.Error{
			Class: provider.ClassProviderError, Provider: name,
			Err: fmt.Errorf("invalid embedding dimensions %d", req.Dimensions),
		}
	}
	delay := a.chunkDelay
	if len(req.Texts) > 0 {
		d, err := a.fault(ctx, req.Texts[0])
		if err != nil {
			return provider.EmbeddingResult{}, err
		}
		delay = d
	}
	if err := sleep(ctx, delay); err != nil {
		return provider.EmbeddingResult{}, err
	}

	vectors := make([][]float64, len(req.Texts))
	inputTokens := 0
	for i, text := range req.Texts {
		vectors[i] = deterministicVector(text, req.Dimensions)
		inputTokens += len(strings.Fields(text))
	}
	return provider.EmbeddingResult{
		Vectors:     vectors,
		Provider:    name,
		Model:       req.Model,
		Dimensions:  req.Dimensions,
		Usage:       provider.Usage{InputTokens: inputTokens},
		UsageSource: provider.UsageEstimated,
		Latency:     time.Since(start),
	}, nil
}

// deterministicVector builds a unit-length vector of length dims from SHA-256 blocks of
// text, so identical texts always produce the same vector and distinct texts diverge.
func deterministicVector(text string, dims int) []float64 {
	vec := make([]float64, dims)
	var sumSq float64
	var counter [4]byte
	for i := 0; i < dims; {
		binary.BigEndian.PutUint32(counter[:], uint32(i/8)) //nolint:gosec // i >= 0
		h := sha256.New()
		h.Write(counter[:])
		h.Write([]byte(text))
		sum := h.Sum(nil)
		for off := 0; off < len(sum) && i < dims; off += 4 {
			u := binary.BigEndian.Uint32(sum[off : off+4])
			// Map [0, 2^32-1] to [-1, 1].
			v := (float64(u)/math.MaxUint32)*2 - 1
			vec[i] = v
			sumSq += v * v
			i++
		}
	}
	if norm := math.Sqrt(sumSq); norm > 0 {
		for i := range vec {
			vec[i] /= norm
		}
	}
	return vec
}
