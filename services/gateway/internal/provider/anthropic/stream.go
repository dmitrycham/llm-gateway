package anthropic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	sdk "github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/packages/ssestream"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
)

var errClosed = errors.New("anthropic: stream closed")

// Claude stream event and delta types.
const (
	eventMessageStart      = "message_start"
	eventMessageDelta      = "message_delta"
	eventMessageStop       = "message_stop"
	eventContentBlockStart = "content_block_start"
	eventContentBlockDelta = "content_block_delta"
	eventContentBlockStop  = "content_block_stop"
	deltaText              = "text_delta"
	deltaThinking          = "thinking_delta"
	deltaSignature         = "signature_delta"
)

// stream is an open Claude event stream. It is complete only when message_stop follows a
// message_delta with a stop reason the gateway maps; any other end is a broken stream
// (spec §6.5). The SDK skips ping events.
type stream struct {
	adapter   *Adapter
	ctx       context.Context //nolint:containedctx // cancelled by Close; lives within one request
	cancel    context.CancelFunc
	events    *ssestream.Stream[sdk.MessageStreamEventUnion]
	model     string
	start     time.Time
	content   strings.Builder
	finish    string
	usage     provider.Usage
	hasUsage  bool
	sent      bool // a text delta has been returned
	worked    bool // the provider produced output: a content block or delta, thinking included
	err       error
	done      bool
	closed    bool
	closeOnce sync.Once
	res       provider.ChatResult
}

// awaitStart reads the first event, which must be message_start. An HTTP error status or
// a failed connection is classified as for Generate; anything else that goes wrong here
// is a broken stream that sent no content yet, an error event the SDK cannot decode
// (its data is not JSON) included.
func (s *stream) awaitStart() error {
	if s.events.Next() {
		ev := s.events.Current()
		if ev.Type != eventMessageStart {
			return s.fail(fmt.Errorf("stream started with %q, not message_start", ev.Type))
		}
		s.takeStartUsage(ev)
		return nil
	}
	err := s.events.Err()
	if apiErr, ok := errors.AsType[*sdk.Error](err); ok && apiErr.StatusCode >= http.StatusBadRequest {
		return s.adapter.classify(s.ctx, err)
	}
	if err != nil && !isEventError(err) && !isDecodeError(err) && !isRawEventError(err) {
		return s.adapter.classify(s.ctx, err)
	}
	return s.fail(err)
}

func (s *stream) Recv() (string, error) {
	switch {
	case s.closed:
		return "", errClosed
	case s.done:
		return "", io.EOF
	case s.err != nil:
		return "", s.err
	}
	for {
		if !s.events.Next() {
			return "", s.fail(s.events.Err())
		}
		ev := s.events.Current()
		if ev.Type == eventContentBlockStart || ev.Type == eventContentBlockDelta {
			s.worked = true
		}
		switch ev.Type {
		case eventMessageStart:
			s.takeStartUsage(ev)
		case eventContentBlockStart:
			switch ev.ContentBlock.Type {
			case blockText:
				if ev.ContentBlock.Text != "" {
					return s.text(ev.ContentBlock.Text), nil
				}
			case blockThinking, blockRedactedThinking:
			default:
				return "", s.fail(fmt.Errorf("unexpected content block %q", ev.ContentBlock.Type))
			}
		case eventContentBlockDelta:
			switch ev.Delta.Type {
			case deltaText:
				if ev.Delta.Text != "" {
					return s.text(ev.Delta.Text), nil
				}
			case deltaThinking, deltaSignature:
			default:
				return "", s.fail(fmt.Errorf("unexpected content delta %q", ev.Delta.Type))
			}
		case eventContentBlockStop:
		case eventMessageDelta:
			if ev.Delta.StopReason != "" {
				finish, err := mapStop(string(ev.Delta.StopReason))
				if err != nil {
					return "", s.fail(err)
				}
				s.finish = finish
			}
			s.takeDeltaUsage(ev)
		case eventMessageStop:
			if s.finish == "" {
				return "", s.fail(errors.New("message_stop without a stop reason"))
			}
			s.complete()
			return "", io.EOF
		default:
			// The Claude API may add event types; unknown ones are skipped, as its
			// versioning policy asks.
		}
	}
}

func (s *stream) text(t string) string {
	s.sent = true
	s.content.WriteString(t)
	return t
}

// takeStartUsage takes the input and cache counts of message_start.
func (s *stream) takeStartUsage(ev sdk.MessageStreamEventUnion) {
	if !ev.Message.JSON.Usage.Valid() {
		return
	}
	u := ev.Message.Usage
	s.hasUsage = true
	s.usage = provider.Usage{
		InputTokens:      toInt(u.InputTokens),
		OutputTokens:     toInt(u.OutputTokens),
		CacheWriteTokens: toInt(u.CacheCreationInputTokens),
		CacheReadTokens:  toInt(u.CacheReadInputTokens),
	}
}

// takeDeltaUsage takes the counts of message_delta. They are cumulative, so each one that
// is present replaces the earlier value.
func (s *stream) takeDeltaUsage(ev sdk.MessageStreamEventUnion) {
	if !ev.JSON.Usage.Valid() {
		return
	}
	u := ev.Usage
	if u.JSON.InputTokens.Valid() {
		s.usage.InputTokens = toInt(u.InputTokens)
	}
	if u.JSON.OutputTokens.Valid() {
		s.usage.OutputTokens = toInt(u.OutputTokens)
		s.hasUsage = true
	}
	if u.JSON.CacheCreationInputTokens.Valid() {
		s.usage.CacheWriteTokens = toInt(u.CacheCreationInputTokens)
	}
	if u.JSON.CacheReadInputTokens.Valid() {
		s.usage.CacheReadTokens = toInt(u.CacheReadInputTokens)
	}
}

// fail ends the stream with an error that wraps provider.ErrStreamBroken, and keeps it
// for later Recv calls. Before the first text delta an error event is classified by its
// type (so the route answers with the right status, and LGW-57 can retry), except one
// whose data is not JSON, which has no type and is a malformed stream; NotSent holds
// only while the provider has produced no output at all, thinking included. After the
// first text delta the stream is broken and never retryable. A nil cause means the body ended early.
func (s *stream) fail(cause error) error {
	if cause == nil {
		cause = errors.New("stream ended before message_stop")
	}
	safe := s.safeCause(cause)
	var err *provider.Error
	switch {
	case s.sent:
		err = provider.Broken(s.ctx, name, safe)
	default:
		if e := provider.FromContext(s.ctx, name); e != nil {
			err = e
		} else if apiErr, ok := errors.AsType[*sdk.Error](cause); ok && !isRawEventError(cause) {
			err = s.adapter.fromAPIError(apiErr, statusForType(string(apiErr.Type())))
			if s.worked {
				// The model already produced output (thinking, which the client never
				// sees), so the provider did work and may bill it: an overload or a rate
				// limit now is not a refusal before any work.
				err.NotSent = false
			}
		} else {
			err = malformed(safe)
		}
		err.Err = fmt.Errorf("%w: %w", provider.ErrStreamBroken, safe)
	}
	s.err = err
	return err
}

// safeCause returns cause in a form that may be printed: an SDK API error holds the
// request and the raw body, so it becomes its description; an error event whose data is
// not JSON (see isRawEventError) holds the raw data, so it becomes a fixed text.
func (s *stream) safeCause(cause error) error {
	if isRawEventError(cause) {
		// Not wrapped: the cause holds the raw event data.
		return errors.New("error event: invalid JSON")
	}
	if apiErr, ok := errors.AsType[*sdk.Error](cause); ok {
		status := apiErr.StatusCode
		if status < http.StatusBadRequest {
			status = statusForType(string(apiErr.Type()))
		}
		var requestID string
		if apiErr.Response != nil {
			requestID = apiErr.Response.Header.Get("request-id")
		}
		return errors.New("error event: " + s.adapter.describe(status, string(apiErr.Type()), requestID, apiErr.Message))
	}
	if isDecodeError(cause) {
		return errors.New("decode event: invalid JSON")
	}
	if pe, ok := errors.AsType[*provider.Error](cause); ok && pe.Err != nil {
		// A mapping error (stop reason, block type): only its reason, not a second prefix.
		return pe.Err
	}
	return cause
}

func (s *stream) complete() {
	s.done = true
	s.res = provider.ChatResult{
		Content:      s.content.String(),
		Provider:     name,
		Model:        s.model,
		Latency:      time.Since(s.start),
		FinishReason: s.finish,
		UsageSource:  provider.UsageUnknown,
	}
	if s.hasUsage {
		s.res.Usage, s.res.UsageSource = s.usage, provider.UsageFromProvider
	}
}

func (s *stream) Result() provider.ChatResult { return s.res }

// Close cancels the request, which stops a model that is still generating, and releases
// the connection.
func (s *stream) Close() error {
	s.closeOnce.Do(func() {
		s.closed = true
		s.cancel()
		_ = s.events.Close() // the request is already cancelled; nothing to report
	})
	return nil
}

// isEventError reports an error event of the stream: the SDK returns it as an API error
// with the stream's own (2xx) status.
func isEventError(err error) bool {
	apiErr, ok := errors.AsType[*sdk.Error](err)
	return ok && apiErr.StatusCode < http.StatusBadRequest
}

// sdkEventErrorPrefix starts the plain error the SDK (v2.21.0, packages/ssestream) returns
// for an SSE error event it cannot turn into an *anthropic.Error; its text holds the raw
// event data, which must never be printed.
const sdkEventErrorPrefix = "received error while streaming: "

// isRawEventError reports an error event whose data is not valid JSON. SDK v2.21.0 returns
// it as an API error with the stream's own (2xx) status, no type and the raw data in
// RawJSON (apierror.Error.UnmarshalJSON accepts invalid JSON); without a response it
// returns a plain error that starts with sdkEventErrorPrefix. Both hold the raw data.
func isRawEventError(err error) bool {
	if err == nil {
		return false
	}
	if apiErr, ok := errors.AsType[*sdk.Error](err); ok {
		return apiErr.StatusCode < http.StatusBadRequest && !json.Valid([]byte(apiErr.RawJSON()))
	}
	return strings.HasPrefix(err.Error(), sdkEventErrorPrefix)
}

func isDecodeError(err error) bool {
	var syntaxErr *json.SyntaxError
	var typeErr *json.UnmarshalTypeError
	return errors.As(err, &syntaxErr) || errors.As(err, &typeErr)
}
