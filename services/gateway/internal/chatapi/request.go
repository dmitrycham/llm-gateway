package chatapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/apierror"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/catalog"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
)

// maxBodyBytes caps the request body. Spec §10 sets no prompt-size limit yet; this only
// stops a client from making the gateway buffer an unbounded body.
const maxBodyBytes = 1 << 20

// Schema limits of gateway.yaml ChatCompletionRequest and ChatMessage.
const (
	maxModelLen = 128
	maxNameLen  = 64
	maxUserLen  = 256
	maxStops    = 4
)

// knownFields are the top-level fields of ChatCompletionRequest. The schema is closed:
// any other field is 400 unsupported_parameter (ADR-013).
var knownFields = []string{
	"model", "messages", "stream", "stream_options", "max_completion_tokens", "max_tokens",
	"temperature", "top_p", "n", "stop", "presence_penalty", "frequency_penalty", "seed",
	"user", "tools", "tool_choice", "parallel_tool_calls", "response_format", "logprobs", "store",
}

// knownMessageFields are the fields of ChatMessage, which is closed too.
var knownMessageFields = []string{"role", "content", "name"}

// capabilityUse is an optional field the request sets. The model must declare the
// capability, or the request never reaches it (ADR-013).
type capabilityUse struct {
	capability string
	param      string
}

// chatInput is a decoded and validated request. Its ChatRequest has no Model,
// ReasoningEffort or Operation yet: they come from routing, never from the client.
type chatInput struct {
	alias string
	req   provider.ChatRequest
	uses  []capabilityUse
	// stream selects the SSE reply; includeUsage adds the usage chunk before [DONE].
	stream       bool
	includeUsage bool
}

// checkCapabilities rejects a request that sets a field the model does not honour.
// It never drops or rewrites the value (ADR-013).
func (in chatInput) checkCapabilities(e catalog.Entry) *apierror.Error {
	for _, u := range in.uses {
		if !e.Supports(u.capability) {
			return unsupported(u.param, fmt.Sprintf("Model '%s' does not support the parameter: %s", in.alias, u.param))
		}
	}
	return nil
}

// decodeRequest reads and validates a ChatCompletionRequest body. Every error is a 400
// with param naming the field.
func decodeRequest(body io.Reader) (chatInput, *apierror.Error) {
	data, err := io.ReadAll(body)
	if err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			return chatInput{}, invalid("", fmt.Sprintf("Request body exceeds %d bytes", maxBodyBytes))
		}
		return chatInput{}, invalid("", "Request body could not be read")
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil || raw == nil {
		return chatInput{}, invalid("", "Request body must be a JSON object")
	}
	if f, ok := firstUnknown(raw, knownFields); ok {
		return chatInput{}, unsupported(f, "")
	}

	var in chatInput
	steps := []func(map[string]json.RawMessage, *chatInput) *apierror.Error{
		decodeModel, decodeMessages, decodeStreaming, decodeTokens, decodeSampling,
		decodeStop, decodeUser, decodeNoOps,
	}
	for _, step := range steps {
		if e := step(raw, &in); e != nil {
			return chatInput{}, e
		}
	}
	return in, nil
}

func decodeModel(raw map[string]json.RawMessage, in *chatInput) *apierror.Error {
	model, e := field[string](raw, "model")
	switch {
	case e != nil:
		return e
	case model == nil:
		return invalid("model", "model is required")
	case *model == "" || utf8.RuneCountInString(*model) > maxModelLen:
		return invalid("model", fmt.Sprintf("model must be 1 to %d characters", maxModelLen))
	}
	in.alias = *model
	return nil
}

func decodeMessages(raw map[string]json.RawMessage, in *chatInput) *apierror.Error {
	items, e := field[[]json.RawMessage](raw, "messages")
	switch {
	case e != nil:
		return e
	case items == nil:
		return invalid("messages", "messages is required")
	case len(*items) == 0:
		return invalid("messages", "messages must not be empty")
	}
	in.req.Messages = make([]provider.Message, len(*items))
	nameUsed := false
	for i, item := range *items {
		m, e := decodeMessage(i, item)
		if e != nil {
			return e
		}
		if m.Name != "" && !nameUsed {
			nameUsed = true
			in.uses = append(in.uses, capabilityUse{"name", fmt.Sprintf("messages[%d].name", i)})
		}
		in.req.Messages[i] = m
	}
	return nil
}

func decodeMessage(i int, item json.RawMessage) (provider.Message, *apierror.Error) {
	prefix := fmt.Sprintf("messages[%d]", i)
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(item, &raw); err != nil || raw == nil {
		return provider.Message{}, invalid(prefix, prefix+" must be an object")
	}
	if f, ok := firstUnknown(raw, knownMessageFields); ok {
		return provider.Message{}, unsupported(prefix+"."+f, "")
	}

	var m provider.Message
	role, e := fieldAt[string](raw, "role", prefix+".role")
	switch {
	case e != nil:
		return provider.Message{}, e
	case role == nil:
		return provider.Message{}, invalid(prefix+".role", prefix+".role is required")
	}
	switch *role {
	case provider.RoleSystem, provider.RoleDeveloper, provider.RoleUser, provider.RoleAssistant:
		m.Role = *role
	case "tool", "function":
		// Real OpenAI roles of tool calling, which the gateway does not support.
		return provider.Message{}, unsupported(prefix+".role", "Unsupported message role: "+*role)
	default:
		return provider.Message{}, invalid(prefix+".role",
			prefix+".role must be one of system, developer, user, assistant")
	}

	content, e := decodeContent(raw["content"], prefix+".content")
	if e != nil {
		return provider.Message{}, e
	}
	m.Content = content

	name, e := fieldAt[string](raw, "name", prefix+".name")
	switch {
	case e != nil:
		return provider.Message{}, e
	case name != nil && (*name == "" || utf8.RuneCountInString(*name) > maxNameLen):
		return provider.Message{}, invalid(prefix+".name", fmt.Sprintf("%s.name must be 1 to %d characters", prefix, maxNameLen))
	case name != nil:
		m.Name = *name
	}
	return m, nil
}

// decodeContent accepts a string or a non-empty list of text parts. Adapters take plain
// text, so the parts are joined with newlines.
func decodeContent(raw json.RawMessage, param string) (string, *apierror.Error) {
	if isNull(raw) {
		return "", invalid(param, param+" is required")
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s, nil
	}
	var parts []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &parts); err != nil {
		return "", invalid(param, param+" must be a string or a list of text parts")
	}
	if len(parts) == 0 {
		return "", invalid(param, param+" must not be empty")
	}
	texts := make([]string, len(parts))
	for j, part := range parts {
		pp := fmt.Sprintf("%s[%d]", param, j)
		typ, e := fieldAt[string](part, "type", pp+".type")
		switch {
		case e != nil:
			return "", e
		case typ == nil:
			return "", invalid(pp+".type", pp+".type is required")
		case *typ != "text":
			// image_url, input_audio, file: real OpenAI parts the gateway does not support.
			return "", unsupported(pp+".type", "Unsupported content part type: "+clip(*typ))
		}
		if f, ok := firstUnknown(part, []string{"type", "text"}); ok {
			return "", unsupported(pp+"."+f, "")
		}
		text, e := fieldAt[string](part, "text", pp+".text")
		switch {
		case e != nil:
			return "", e
		case text == nil:
			return "", invalid(pp+".text", pp+".text is required")
		}
		texts[j] = *text
	}
	return strings.Join(texts, "\n"), nil
}

func decodeStreaming(raw map[string]json.RawMessage, in *chatInput) *apierror.Error {
	stream, e := field[bool](raw, "stream")
	if e != nil {
		return e
	}
	in.stream = stream != nil && *stream
	opts := raw["stream_options"]
	if isNull(opts) {
		return nil
	}
	if !in.stream {
		return invalid("stream_options", "stream_options is only allowed with stream=true")
	}
	var o map[string]json.RawMessage
	if err := json.Unmarshal(opts, &o); err != nil || o == nil {
		return invalid("stream_options", "stream_options must be an object")
	}
	// StreamOptions is closed like the request itself (ADR-013).
	if f, ok := firstUnknown(o, []string{"include_usage"}); ok {
		return unsupported("stream_options."+f, "")
	}
	include, e := fieldAt[bool](o, "include_usage", "stream_options.include_usage")
	if e != nil {
		return e
	}
	in.includeUsage = include != nil && *include
	return nil
}

func decodeTokens(raw map[string]json.RawMessage, in *chatInput) *apierror.Error {
	maxCompletion, e := positiveInt(raw, "max_completion_tokens")
	if e != nil {
		return e
	}
	maxTokens, e := positiveInt(raw, "max_tokens")
	if e != nil {
		return e
	}
	if maxCompletion != nil && maxTokens != nil {
		return invalid("max_tokens", "Send max_completion_tokens or max_tokens, not both")
	}
	in.req.MaxOutputTokens = firstSet(maxCompletion, maxTokens)

	n, e := intField(raw, "n")
	switch {
	case e != nil:
		return e
	case n != nil && *n < 1:
		return invalid("n", "n must be 1")
	case n != nil && *n > 1:
		return unsupported("n", "Only n = 1 is supported")
	}
	return nil
}

func decodeSampling(raw map[string]json.RawMessage, in *chatInput) *apierror.Error {
	ranges := []struct {
		name     string
		min, max float64
		dst      **float64
	}{
		{"temperature", 0, 2, &in.req.Temperature},
		{"top_p", 0, 1, &in.req.TopP},
		{"presence_penalty", -2, 2, &in.req.PresencePenalty},
		{"frequency_penalty", -2, 2, &in.req.FrequencyPenalty},
	}
	for _, r := range ranges {
		v, e := field[float64](raw, r.name)
		switch {
		case e != nil:
			return e
		case v == nil:
			continue
		case *v < r.min || *v > r.max:
			return invalid(r.name, fmt.Sprintf("%s must be between %g and %g", r.name, r.min, r.max))
		}
		*r.dst = v
		in.uses = append(in.uses, capabilityUse{r.name, r.name})
	}

	seed, e := intField(raw, "seed")
	if e != nil {
		return e
	}
	if seed != nil {
		in.req.Seed = seed
		in.uses = append(in.uses, capabilityUse{"seed", "seed"})
	}
	return nil
}

func decodeStop(raw map[string]json.RawMessage, in *chatInput) *apierror.Error {
	v := raw["stop"]
	if isNull(v) {
		return nil
	}
	var stops []string
	var one string
	switch {
	case json.Unmarshal(v, &one) == nil:
		stops = []string{one}
	case json.Unmarshal(v, &stops) == nil:
		if len(stops) == 0 || len(stops) > maxStops {
			return invalid("stop", fmt.Sprintf("stop must have 1 to %d items", maxStops))
		}
	default:
		return invalid("stop", "stop must be a string or a list of strings")
	}
	if slices.Contains(stops, "") {
		return invalid("stop", "stop sequences must not be empty")
	}
	in.req.Stop = stops
	in.uses = append(in.uses, capabilityUse{"stop", "stop"})
	return nil
}

// decodeUser checks user, which is never sent to providers. ADR-013 stores it with usage,
// but gateway.llm_usage_events has no column for it yet, so it is checked and dropped
// until a migration adds one (a follow-up; it is an end-user ID, so retention is part of
// that decision).
func decodeUser(raw map[string]json.RawMessage, _ *chatInput) *apierror.Error {
	user, e := field[string](raw, "user")
	if e != nil {
		return e
	}
	if user != nil && utf8.RuneCountInString(*user) > maxUserLen {
		return invalid("user", fmt.Sprintf("user must be at most %d characters", maxUserLen))
	}
	return nil
}

// decodeNoOps accepts only the no-op values of unsupported features, which many
// OpenAI clients send by default (ADR-013).
func decodeNoOps(raw map[string]json.RawMessage, _ *chatInput) *apierror.Error {
	tools, e := field[[]json.RawMessage](raw, "tools")
	switch {
	case e != nil:
		return e
	case tools != nil && len(*tools) > 0:
		return unsupported("tools", "")
	}

	if v := raw["tool_choice"]; !isNull(v) {
		// A string or an object is a real OpenAI value we do not support; anything else
		// breaks the schema.
		var s string
		var obj map[string]json.RawMessage
		switch {
		case json.Unmarshal(v, &s) == nil:
			if s != "none" {
				return unsupported("tool_choice", "")
			}
		case json.Unmarshal(v, &obj) == nil:
			return unsupported("tool_choice", "")
		default:
			return invalid("tool_choice", "tool_choice has an invalid type or value")
		}
	}

	if _, e := field[bool](raw, "parallel_tool_calls"); e != nil {
		return e
	}

	rf, e := field[map[string]json.RawMessage](raw, "response_format")
	if e != nil {
		return e
	}
	if rf != nil {
		var typ string
		switch tv, ok := (*rf)["type"]; {
		case !ok || isNull(tv):
			return invalid("response_format.type", "response_format.type is required")
		case json.Unmarshal(tv, &typ) != nil:
			return invalid("response_format.type", "response_format.type must be a string")
		case typ != "text":
			// json_object, json_schema: structured output is not supported.
			return unsupported("response_format", "")
		}
		if f, ok := firstUnknown(*rf, []string{"type"}); ok {
			return unsupported("response_format."+f, "")
		}
	}

	for _, name := range []string{"logprobs", "store"} {
		b, e := field[bool](raw, name)
		switch {
		case e != nil:
			return e
		case b != nil && *b:
			return unsupported(name, "")
		}
	}
	return nil
}

func positiveInt(raw map[string]json.RawMessage, name string) (*int, *apierror.Error) {
	v, e := intField(raw, name)
	switch {
	case e != nil:
		return nil, e
	case v == nil:
		return nil, nil
	case *v < 1:
		return nil, invalid(name, name+" must be at least 1")
	}
	n := int(*v) //nolint:gosec // int is 64-bit on every platform the gateway is built for
	return &n, nil
}

// intField decodes an integer field; nil means absent or null. JSON Schema counts 1.0 as
// an integer, and clients that build the body from floats (Python) send it that way.
func intField(raw map[string]json.RawMessage, name string) (*int64, *apierror.Error) {
	v, ok := raw[name]
	if !ok || isNull(v) {
		return nil, nil
	}
	if n, ok := exactInt(string(bytes.TrimSpace(v))); ok {
		return &n, nil
	}
	return nil, invalid(name, name+" must be an integer")
}

// exactInt parses a JSON number that is an integer in int64, such as 7, 1.0 or 1e3.
// It works on the digits, not through float64, which would round 1.0000000000000001 to
// 1 or change a large seed. The exponent is checked before any digits are built, so a
// value like 1e999999999 costs nothing.
func exactInt(s string) (int64, bool) {
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	mant, exp, hasExp := strings.Cut(strings.ToLower(s), "e")
	intPart, frac, _ := strings.Cut(mant, ".")
	digits := intPart + frac
	if intPart == "" || !allDigits(digits) {
		return 0, false
	}
	if hasExp {
		expDigits := exp
		if expDigits != "" && (expDigits[0] == '+' || expDigits[0] == '-') {
			expDigits = expDigits[1:]
		}
		if !allDigits(expDigits) {
			return 0, false
		}
	}
	// value = digits × 10^(shift - len(frac)); trailing zeros move into the exponent.
	digits = strings.TrimLeft(digits, "0")
	trimmed := strings.TrimRight(digits, "0")
	if trimmed == "" {
		return 0, true // zero, whatever the exponent, even one too large for an int
	}
	shift := 0
	if hasExp {
		e, err := strconv.Atoi(exp)
		if err != nil {
			return 0, false // a nonzero value with such an exponent is never an int64
		}
		shift = e
	}
	// The body has at most maxBodyBytes digits, so a larger exponent can never give an
	// int64; the bound also keeps the shift arithmetic below from overflowing.
	if shift > 2*maxBodyBytes || shift < -2*maxBodyBytes {
		return 0, false
	}
	shift += len(digits) - len(trimmed) - len(frac)
	if shift < 0 {
		return 0, false // a fraction
	}
	if len(trimmed)+shift > 19 {
		return 0, false // beyond int64
	}
	if neg {
		trimmed = "-" + trimmed
	}
	n, err := strconv.ParseInt(trimmed+strings.Repeat("0", shift), 10, 64)
	return n, err == nil
}

// allDigits reports whether s is one or more ASCII digits.
func allDigits(s string) bool {
	return s != "" && strings.TrimLeft(s, "0123456789") == ""
}

// field decodes a top-level field. It returns nil when the field is absent or null:
// a null field counts as not set (ADR-013).
func field[T any](raw map[string]json.RawMessage, name string) (*T, *apierror.Error) {
	return fieldAt[T](raw, name, name)
}

// fieldAt is field with param naming the field's path in the request.
func fieldAt[T any](raw map[string]json.RawMessage, name, param string) (*T, *apierror.Error) {
	v, ok := raw[name]
	if !ok || isNull(v) {
		return nil, nil
	}
	var out T
	if err := json.Unmarshal(v, &out); err != nil {
		return nil, invalid(param, param+" has an invalid type or value")
	}
	return &out, nil
}

func isNull(v json.RawMessage) bool {
	return v == nil || bytes.Equal(bytes.TrimSpace(v), []byte("null"))
}

// firstUnknown returns the alphabetically first key that is not in known, so the error
// names the same field on every run, and ok = false when every key is known. The empty
// key is unknown too; it is named `""` so the error still says which field it was.
func firstUnknown(raw map[string]json.RawMessage, known []string) (name string, ok bool) {
	var unknown []string
	for k := range raw {
		if !slices.Contains(known, k) {
			unknown = append(unknown, k)
		}
	}
	if len(unknown) == 0 {
		return "", false
	}
	slices.Sort(unknown)
	if unknown[0] == "" {
		return `""`, true
	}
	return clip(unknown[0]), true
}

// maxEcho bounds the client strings that error messages repeat, so a huge field name
// cannot blow up an error body or a log line.
const maxEcho = 64

func clip(s string) string {
	if r := []rune(s); len(r) > maxEcho {
		return string(r[:maxEcho]) + "…"
	}
	return s
}

func firstSet(a, b *int) *int {
	if a != nil {
		return a
	}
	return b
}

func invalid(param, msg string) *apierror.Error {
	return &apierror.Error{
		Message: msg, Type: apierror.TypeInvalidRequest, Code: apierror.CodeInvalidRequest, Param: paramPtr(param),
	}
}

// unsupported is a field the gateway does not support. An empty msg uses the contract's
// "Unsupported parameter: <param>".
func unsupported(param, msg string) *apierror.Error {
	if msg == "" {
		msg = "Unsupported parameter: " + param
	}
	return &apierror.Error{
		Message: msg, Type: apierror.TypeInvalidRequest, Code: apierror.CodeUnsupportedParameter, Param: paramPtr(param),
	}
}

// paramPtr returns nil for "", which apierror sends as null.
func paramPtr(param string) *string {
	if param == "" {
		return nil
	}
	return &param
}
