package ollama

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
)

var errClosed = errors.New("ollama: stream closed")

// stream is an open Ollama event stream. It is complete only when a finish reason and
// then [DONE] arrive; any other end is a broken stream (spec §6.5).
type stream struct {
	ctx       context.Context //nolint:containedctx // cancelled by Close; lives within one request
	cancel    context.CancelFunc
	body      io.ReadCloser
	events    *sseReader
	model     string
	start     time.Time
	content   strings.Builder
	finish    string
	usage     *wireUsage
	done      bool
	closed    bool
	closeOnce sync.Once
	res       provider.ChatResult
}

func (s *stream) Recv() (string, error) {
	switch {
	case s.closed:
		return "", errClosed
	case s.done:
		return "", io.EOF
	}
	for {
		data, err := s.events.next()
		if errors.Is(err, io.EOF) {
			return "", provider.Broken(s.ctx, name, errors.New("stream ended without [DONE]"))
		}
		if err != nil {
			return "", provider.Broken(s.ctx, name, err)
		}
		if data == "[DONE]" {
			if s.finish == "" {
				return "", provider.Broken(s.ctx, name, errors.New("[DONE] without a finish reason"))
			}
			s.complete()
			return "", io.EOF
		}

		var ch wireChunk
		if err := json.Unmarshal([]byte(data), &ch); err != nil {
			return "", provider.Broken(s.ctx, name, fmt.Errorf("decode chunk: %w", err))
		}
		if len(ch.Error) > 0 && string(ch.Error) != "null" {
			msg := errorText([]byte(data))
			if msg == "" {
				msg = "error event"
			}
			return "", provider.Broken(s.ctx, name, errors.New(msg))
		}
		if ch.Usage != nil {
			s.usage = ch.Usage
		}
		if len(ch.Choices) == 0 {
			continue // the usage chunk has no choices
		}
		c := ch.Choices[0]
		if c.FinishReason != nil && *c.FinishReason != "" {
			finish, err := mapFinish(*c.FinishReason)
			if err != nil {
				return "", provider.Broken(s.ctx, name, err)
			}
			s.finish = finish
		}
		if c.Delta.Content != "" {
			s.content.WriteString(c.Delta.Content)
			return c.Delta.Content, nil
		}
		// Empty deltas: the role chunk, reasoning-only chunks, the finish chunk.
	}
}

func (s *stream) complete() {
	s.done = true
	s.res = provider.ChatResult{
		Content:      s.content.String(),
		Provider:     name,
		Model:        s.model,
		Latency:      time.Since(s.start),
		FinishReason: s.finish,
	}
	s.res.Usage, s.res.UsageSource = mapUsage(s.usage)
}

func (s *stream) Result() provider.ChatResult { return s.res }

// Close cancels the request, which stops a provider that is still generating, and
// releases the connection.
func (s *stream) Close() error {
	s.closeOnce.Do(func() {
		s.closed = true
		s.cancel()
		_ = s.body.Close() // the request is already cancelled; nothing to report
	})
	return nil
}
