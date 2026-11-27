// Package openai exposes a small OpenAI-compatible facade over Airlock model slots.
// External HTTP authorization remains the responsibility of Airlock's ingress.
// In particular, the internal runtime token is never a client BYOK key.
package openai

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/airlockrun/agentsdk"
	goaierrors "github.com/airlockrun/goai/errors"
	"github.com/airlockrun/goai/message"
	"github.com/airlockrun/goai/model"
	"github.com/airlockrun/goai/stream"
	"github.com/airlockrun/goai/tool"
	"github.com/google/uuid"
)

const maxJSON = 2 << 20
const maxAudio = 25 << 20
const maxOutput = 8 << 20

// Model declares an external stable alias and its Airlock model slot. Slot
// defaults to ID. The concrete provider/model is selected in Airlock.
type Model struct {
	ID          string
	Slot        string
	Capability  agentsdk.ModelCapability
	Description string
}

// Register installs authenticated OpenAI-compatible routes and the model
// slots they consume. Call it during app definition, before Serve.
// Duplicate slot/route declarations are rejected by the SDK.
func Register(a *agentsdk.Agent, models ...Model) error {
	return register(a, "", models)
}

func register(a *agentsdk.Agent, service string, models []Model) error {
	if a == nil {
		return errors.New("agent is required")
	}
	h, err := newAdapter(sdkBackend{a}, models)
	if err != nil {
		return err
	}
	for _, m := range h.models {
		a.RegisterModel(&agentsdk.ModelSlot{Slug: m.Slot, Capability: m.Capability, Description: m.Description})
	}
	for _, r := range []struct {
		method, path, description string
		handler                   http.HandlerFunc
	}{
		{"GET", "/v1/models", "List configured OpenAI-compatible model aliases", h.list},
		{"POST", "/v1/chat/completions", "Generate chat completions", h.chat},
		{"POST", "/v1/embeddings", "Generate text embeddings", h.embed},
		{"POST", "/v1/audio/transcriptions", "Transcribe uploaded audio", h.transcribe},
	} {
		handler := r.handler
		a.RegisterRoute(&agentsdk.Route{Method: r.method, Path: r.path, Access: agentsdk.AccessUser,
			Description: r.description, Logging: agentsdk.LoggingOff,
			Handler: func(w http.ResponseWriter, req *http.Request) error {
				// Do not inspect forwarded Authorization: it is the internal
				// runtime credential, not the user's external bearer token.
				if _, ok := agentsdk.CallerFromContext(req.Context()).User(); !ok {
					fail(w, http.StatusForbidden, "user_required", "A human Airlock user is required")
					return nil
				}
				handler(w, req)
				return nil
			}})
	}
	if service != "" {
		registerService(a, service, h)
	}
	return nil
}

type backend interface {
	chat(context.Context, string, *stream.CallOptions) (<-chan stream.Event, error)
	embed(context.Context, string, model.EmbedCallOptions) (*model.EmbedResult, error)
	transcribe(context.Context, string, model.TranscribeCallOptions) (*model.TranscriptionResult, error)
}
type sdkBackend struct{ a *agentsdk.Agent }

func (b sdkBackend) chat(ctx context.Context, slot string, opts *stream.CallOptions) (<-chan stream.Event, error) {
	return b.a.LLM(ctx, slot).Stream(ctx, opts)
}
func (b sdkBackend) embed(ctx context.Context, slot string, opts model.EmbedCallOptions) (*model.EmbedResult, error) {
	return b.a.EmbeddingModel(ctx, slot).Embed(ctx, opts)
}
func (b sdkBackend) transcribe(ctx context.Context, slot string, opts model.TranscribeCallOptions) (*model.TranscriptionResult, error) {
	return b.a.TranscriptionModel(ctx, slot).Transcribe(ctx, opts)
}

type adapter struct {
	backend backend
	models  []Model
	byID    map[string]Model
}

var slotPattern = regexp.MustCompile(`^[a-z][a-z0-9]*(?:_[a-z0-9]+)*$`)
var functionPattern = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

func newAdapter(b backend, models []Model) (*adapter, error) {
	if b == nil || len(models) == 0 {
		return nil, errors.New("at least one model alias is required")
	}
	h := &adapter{backend: b, byID: map[string]Model{}}
	slots := map[string]bool{}
	for _, m := range models {
		if m.ID == "" || len(m.ID) > 128 || strings.TrimSpace(m.ID) != m.ID || strings.ContainsAny(m.ID, "\r\n\t ") {
			return nil, errors.New("invalid model alias")
		}
		if m.Slot == "" {
			m.Slot = m.ID
		}
		if len(m.Slot) > 63 || !slotPattern.MatchString(m.Slot) {
			return nil, errors.New("invalid Airlock model slot slug")
		}
		if strings.TrimSpace(m.Description) == "" {
			m.Description = "OpenAI-compatible " + m.ID
		}
		switch m.Capability {
		case agentsdk.CapText, agentsdk.CapEmbedding, agentsdk.CapTranscription:
		default:
			return nil, errors.New("unsupported model capability")
		}
		if _, ok := h.byID[m.ID]; ok || slots[m.Slot] {
			return nil, errors.New("duplicate alias or slot")
		}
		slots[m.Slot] = true
		h.byID[m.ID] = m
		h.models = append(h.models, m)
	}
	return h, nil
}
func (h *adapter) selectModel(w http.ResponseWriter, id string, cap agentsdk.ModelCapability) (Model, bool) {
	m, ok := h.byID[id]
	if !ok || m.Capability != cap {
		fail(w, http.StatusNotFound, "model_not_found", "Unknown model or incompatible endpoint")
		return Model{}, false
	}
	return m, true
}
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
func errorBody(code, msg string) map[string]any {
	return map[string]any{"error": map[string]any{"message": msg, "type": "invalid_request_error", "code": code}}
}
func fail(w http.ResponseWriter, status int, code, msg string) {
	b := errorBody(code, msg)
	e := b["error"].(map[string]any)
	if status == 429 {
		e["type"] = "rate_limit_error"
	} else if status >= 500 {
		e["type"] = "server_error"
	} else if status == 401 || status == 403 {
		e["type"] = "authentication_error"
	}
	writeJSON(w, status, b)
}
func upstreamStatus(err error) (int, string, string) {
	if errors.Is(err, context.DeadlineExceeded) {
		return 504, "upstream_timeout", "Model request timed out"
	}
	status := 0
	var call *goaierrors.APICallError
	var api *goaierrors.APIError
	if errors.As(err, &call) {
		status = call.StatusCode
	} else if errors.As(err, &api) {
		status = api.StatusCode
	}
	switch status {
	case 400, 422:
		return status, "invalid_model_request", "Model rejected the request"
	case 401:
		return 401, "upstream_authentication_required", "Model authentication is required"
	case 403:
		return 403, "model_access_denied", "Model access denied"
	case 404:
		return 404, "model_unavailable", "Model is unavailable"
	case 429:
		return 429, "rate_limit_exceeded", "Model rate limit exceeded"
	case 408, 504:
		return 504, "upstream_timeout", "Model request timed out"
	case 503:
		return 503, "model_unavailable", "Model service unavailable"
	default:
		return 502, "upstream_error", "Model request failed"
	}
}
func upstream(w http.ResponseWriter, err error) {
	// Never disclose provider errors: they may include credentials or prompts.
	status, code, msg := upstreamStatus(err)
	fail(w, status, code, msg)
}

func decode(w http.ResponseWriter, r *http.Request, dst any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxJSON)
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if err := d.Decode(dst); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			fail(w, 413, "request_too_large", "Request exceeds size limit")
		} else {
			fail(w, 400, "invalid_request", "Invalid or unsupported JSON request")
		}
		return false
	}
	if err := d.Decode(new(any)); err != io.EOF {
		fail(w, 400, "invalid_request", "Expected exactly one JSON object")
		return false
	}
	return true
}
func (h *adapter) list(w http.ResponseWriter, r *http.Request) {
	data := make([]map[string]any, 0, len(h.models))
	for _, m := range h.models {
		data = append(data, map[string]any{"id": m.ID, "object": "model", "created": 0, "owned_by": "airlock"})
	}
	writeJSON(w, 200, map[string]any{"object": "list", "data": data})
}

type function struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
	Arguments   string          `json:"arguments,omitempty"`
	Strict      *bool           `json:"strict,omitempty"`
}
type functionTool struct {
	Type     string   `json:"type"`
	Function function `json:"function"`
}
type functionCall struct {
	ID       string   `json:"id"`
	Type     string   `json:"type"`
	Function function `json:"function"`
}
type chatMessage struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content"`
	Name       string          `json:"name,omitempty"`
	ToolCalls  []functionCall  `json:"tool_calls,omitempty"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
}
type chatRequest struct {
	Model         string        `json:"model"`
	Messages      []chatMessage `json:"messages"`
	Stream        bool          `json:"stream"`
	StreamOptions *struct {
		IncludeUsage bool `json:"include_usage"`
	} `json:"stream_options"`
	Temperature         *float64        `json:"temperature"`
	TopP                *float64        `json:"top_p"`
	PresencePenalty     *float64        `json:"presence_penalty"`
	FrequencyPenalty    *float64        `json:"frequency_penalty"`
	Seed                *int            `json:"seed"`
	MaxTokens           *int            `json:"max_tokens"`
	MaxCompletionTokens *int            `json:"max_completion_tokens"`
	Stop                json.RawMessage `json:"stop"`
	N                   *int            `json:"n"`
	User                string          `json:"user,omitempty"`
	Tools               []functionTool  `json:"tools"`
	ToolChoice          json.RawMessage `json:"tool_choice"`
	ParallelToolCalls   *bool           `json:"parallel_tool_calls"`
	ResponseFormat      *struct {
		Type       string `json:"type"`
		JSONSchema *struct {
			Name        string          `json:"name"`
			Description string          `json:"description,omitempty"`
			Schema      json.RawMessage `json:"schema"`
			Strict      *bool           `json:"strict,omitempty"`
		} `json:"json_schema,omitempty"`
	} `json:"response_format"`
	ReasoningEffort string `json:"reasoning_effort"`
}

func textContent(raw json.RawMessage) (string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", nil
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s, nil
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &parts); err != nil {
		return "", err
	}
	var out strings.Builder
	for _, p := range parts {
		if p.Type != "text" {
			return "", errors.New("only text content is supported")
		}
		out.WriteString(p.Text)
	}
	return out.String(), nil
}
func objectJSON(raw json.RawMessage) bool {
	var v map[string]json.RawMessage
	return len(raw) > 0 && json.Unmarshal(raw, &v) == nil && v != nil
}
func chatOptions(q chatRequest) (*stream.CallOptions, error) {
	invalid := func() (*stream.CallOptions, error) { return nil, errors.New("invalid or unsupported chat parameters") }
	if len(q.Messages) == 0 || len(q.Messages) > 256 || (q.N != nil && *q.N != 1) || (q.MaxTokens != nil && q.MaxCompletionTokens != nil) || (q.StreamOptions != nil && !q.Stream) || (q.ParallelToolCalls != nil && !*q.ParallelToolCalls) {
		return invalid()
	}
	max := q.MaxTokens
	if q.MaxCompletionTokens != nil {
		max = q.MaxCompletionTokens
	}
	if max != nil && (*max <= 0 || *max > 1000000) {
		return invalid()
	}
	within := func(x *float64, min, max float64) bool { return x == nil || (*x >= min && *x <= max) }
	if !within(q.Temperature, 0, 2) || !within(q.TopP, 0, 1) || !within(q.PresencePenalty, -2, 2) || !within(q.FrequencyPenalty, -2, 2) {
		return invalid()
	}
	opts := &stream.CallOptions{Temperature: q.Temperature, TopP: q.TopP, PresencePenalty: q.PresencePenalty, FrequencyPenalty: q.FrequencyPenalty, Seed: q.Seed, MaxOutputTokens: max}
	switch q.ReasoningEffort {
	case "", "none", "minimal", "low", "medium", "high", "xhigh":
		opts.Reasoning = stream.ReasoningEffort(q.ReasoningEffort)
	default:
		return invalid()
	}
	if len(q.Stop) > 0 && string(q.Stop) != "null" {
		var s string
		if json.Unmarshal(q.Stop, &s) == nil {
			opts.StopSequences = []string{s}
		} else if json.Unmarshal(q.Stop, &opts.StopSequences) != nil {
			return invalid()
		}
		if len(opts.StopSequences) > 4 {
			return invalid()
		}
	}
	names := map[string]bool{}
	if len(q.Tools) > 128 {
		return invalid()
	}
	for _, t := range q.Tools {
		if t.Type != "function" || !functionPattern.MatchString(t.Function.Name) || names[t.Function.Name] || (t.Function.Strict != nil && *t.Function.Strict) {
			return invalid()
		}
		params := t.Function.Parameters
		if len(params) == 0 {
			params = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		if !objectJSON(params) {
			return invalid()
		}
		names[t.Function.Name] = true
		// These definitions are sent to the provider; client tools are never
		// executed inside Airlock by this facade.
		opts.Tools = append(opts.Tools, tool.Tool{Name: t.Function.Name, Description: t.Function.Description, InputSchema: params})
	}
	if len(q.ToolChoice) > 0 && string(q.ToolChoice) != "null" {
		var choice string
		if json.Unmarshal(q.ToolChoice, &choice) == nil {
			if choice != "auto" && choice != "none" && choice != "required" {
				return invalid()
			}
			opts.ToolChoice = choice
		} else {
			var t functionTool
			if json.Unmarshal(q.ToolChoice, &t) != nil || t.Type != "function" || !names[t.Function.Name] {
				return invalid()
			}
			opts.ToolChoice = t.Function.Name
		}
	}
	calls := map[string]string{}
	for _, m := range q.Messages {
		text, err := textContent(m.Content)
		if err != nil {
			return invalid()
		}
		switch m.Role {
		case "system", "developer", "user":
			if len(m.ToolCalls) > 0 || m.ToolCallID != "" {
				return invalid()
			}
			if m.Role == "user" {
				opts.Messages = append(opts.Messages, message.NewUserMessage(text))
			} else {
				opts.Messages = append(opts.Messages, message.NewSystemMessage(text))
			}
		case "assistant":
			if m.ToolCallID != "" {
				return invalid()
			}
			if len(m.ToolCalls) == 0 {
				opts.Messages = append(opts.Messages, message.NewAssistantMessage(text))
				continue
			}
			parts := []message.Part{}
			if text != "" {
				parts = append(parts, message.TextPart{Text: text})
			}
			for _, c := range m.ToolCalls {
				raw := json.RawMessage(c.Function.Arguments)
				if c.Type != "function" || c.ID == "" || !functionPattern.MatchString(c.Function.Name) || calls[c.ID] != "" || !objectJSON(raw) {
					return invalid()
				}
				calls[c.ID] = c.Function.Name
				parts = append(parts, message.ToolCallPart{ID: c.ID, Name: c.Function.Name, Input: raw})
			}
			opts.Messages = append(opts.Messages, message.NewAssistantMessageWithParts(parts...))
		case "tool":
			name := calls[m.ToolCallID]
			if name == "" || len(m.ToolCalls) > 0 {
				return invalid()
			}
			opts.Messages = append(opts.Messages, message.NewToolResultText(m.ToolCallID, name, text))
			delete(calls, m.ToolCallID)
		default:
			return invalid()
		}
	}
	if len(calls) > 0 {
		return invalid()
	}
	if q.ResponseFormat != nil {
		f := q.ResponseFormat
		switch f.Type {
		case "text":
		case "json_object":
			opts.ResponseFormat = &stream.ResponseFormat{Type: "json"}
		case "json_schema":
			if f.JSONSchema == nil || f.JSONSchema.Name == "" || !objectJSON(f.JSONSchema.Schema) || (f.JSONSchema.Strict != nil && *f.JSONSchema.Strict) {
				return invalid()
			}
			opts.ResponseFormat = &stream.ResponseFormat{Type: "json", Schema: f.JSONSchema.Schema, Name: f.JSONSchema.Name, Description: f.JSONSchema.Description}
		default:
			return invalid()
		}
	}
	return opts, nil
}
func usage(u stream.Usage) any {
	if u.InputTokens.Total == nil || u.OutputTokens.Total == nil {
		return nil
	}
	p, c := *u.InputTokens.Total, *u.OutputTokens.Total
	if p < 0 || c < 0 || p > math.MaxInt-c {
		return nil
	}
	return map[string]int{"prompt_tokens": p, "completion_tokens": c, "total_tokens": p + c}
}
func finishReason(reason stream.FinishReason) string {
	switch reason {
	case stream.FinishReasonStop:
		return "stop"
	case stream.FinishReasonLength:
		return "length"
	case stream.FinishReasonContentFilter:
		return "content_filter"
	case stream.FinishReasonToolCalls:
		return "tool_calls"
	default:
		return ""
	}
}
func (h *adapter) chat(w http.ResponseWriter, r *http.Request) {
	var q chatRequest
	if !decode(w, r, &q) {
		return
	}
	m, ok := h.selectModel(w, q.Model, agentsdk.CapText)
	if !ok {
		return
	}
	opts, err := chatOptions(q)
	if err != nil {
		fail(w, 400, "invalid_request", "Invalid or unsupported chat parameters")
		return
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	opts.AbortSignal = ctx
	events, err := h.backend.chat(ctx, m.Slot, opts)
	if err != nil || events == nil {
		upstream(w, err)
		return
	}
	id := "chatcmpl-" + uuid.NewString()
	created := time.Now().Unix()
	base := func(object string) map[string]any {
		return map[string]any{"id": id, "object": object, "created": created, "model": q.Model}
	}
	send := func(v any) error {
		data, e := json.Marshal(v)
		if e != nil {
			return e
		}
		if _, e = fmt.Fprintf(w, "data: %s\n\n", data); e != nil {
			return e
		}
		return http.NewResponseController(w).Flush()
	}
	chunk := func(delta map[string]any, finish any) error {
		v := base("chat.completion.chunk")
		v["choices"] = []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}
		if q.StreamOptions != nil && q.StreamOptions.IncludeUsage {
			v["usage"] = nil
		}
		return send(v)
	}
	started := false
	startStream := func() error {
		if !q.Stream || started {
			return nil
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache, no-store")
		w.Header().Set("X-Accel-Buffering", "no")
		started = true
		return chunk(map[string]any{"role": "assistant"}, nil)
	}
	streamError := func(err error) {
		if started {
			_, code, msg := upstreamStatus(err)
			_ = send(errorBody(code, msg))
		} else {
			upstream(w, err)
		}
	}
	var text strings.Builder
	outputBytes := 0
	var toolCalls []map[string]any
	callIDs := map[string]bool{}
	for {
		select {
		case <-ctx.Done():
			return
		case event, open := <-events:
			if !open {
				streamError(nil)
				return
			}
			switch e := event.Data.(type) {
			case stream.TextDeltaEvent:
				outputBytes += len(e.Text)
				if outputBytes > maxOutput {
					streamError(nil)
					return
				}
				if q.Stream {
					if startStream() != nil {
						return
					}
					if chunk(map[string]any{"content": e.Text}, nil) != nil {
						return
					}
				} else {
					text.WriteString(e.Text)
				}
			case stream.ToolCallEvent:
				outputBytes += len(e.Input)
				if outputBytes > maxOutput || e.ProviderExecuted || e.ToolCallID == "" || e.ToolName == "" || callIDs[e.ToolCallID] || !objectJSON(e.Input) {
					streamError(nil)
					return
				}
				callIDs[e.ToolCallID] = true
				call := map[string]any{"id": e.ToolCallID, "type": "function", "function": map[string]any{"name": e.ToolName, "arguments": string(e.Input)}}
				if q.Stream {
					if startStream() != nil {
						return
					}
					d := map[string]any{"index": len(toolCalls), "id": e.ToolCallID, "type": "function", "function": call["function"]}
					if chunk(map[string]any{"tool_calls": []any{d}}, nil) != nil {
						return
					}
				}
				toolCalls = append(toolCalls, call)
			case stream.ErrorEvent:
				streamError(e.Error)
				return
			case stream.FinishEvent:
				reason := finishReason(e.FinishReason)
				if reason == "" || (reason == "tool_calls" && len(toolCalls) == 0) {
					streamError(nil)
					return
				}
				u := usage(e.Usage)
				if q.Stream {
					if startStream() != nil {
						return
					}
					if chunk(map[string]any{}, reason) != nil {
						return
					}
					if q.StreamOptions != nil && q.StreamOptions.IncludeUsage && u != nil {
						v := base("chat.completion.chunk")
						v["choices"] = []any{}
						v["usage"] = u
						if send(v) != nil {
							return
						}
					}
					_, _ = io.WriteString(w, "data: [DONE]\n\n")
					_ = http.NewResponseController(w).Flush()
				} else {
					v := base("chat.completion")
					msg := map[string]any{"role": "assistant", "content": text.String()}
					if len(toolCalls) > 0 {
						msg["tool_calls"] = toolCalls
						if text.Len() == 0 {
							msg["content"] = nil
						}
					}
					v["choices"] = []any{map[string]any{"index": 0, "message": msg, "finish_reason": reason}}
					if u != nil {
						v["usage"] = u
					}
					writeJSON(w, 200, v)
				}
				return
			}
		}
	}
}

type embeddingRequest struct {
	Model          string          `json:"model"`
	Input          json.RawMessage `json:"input"`
	Dimensions     *int            `json:"dimensions"`
	EncodingFormat string          `json:"encoding_format"`
	User           string          `json:"user,omitempty"`
}

func (h *adapter) embed(w http.ResponseWriter, r *http.Request) {
	var q embeddingRequest
	if !decode(w, r, &q) {
		return
	}
	m, ok := h.selectModel(w, q.Model, agentsdk.CapEmbedding)
	if !ok {
		return
	}
	var s string
	var values []string
	if len(q.Input) > 0 && q.Input[0] == '"' && json.Unmarshal(q.Input, &s) == nil {
		values = []string{s}
	} else if json.Unmarshal(q.Input, &values) != nil {
		fail(w, 400, "invalid_request", "Input must be a string or array of strings")
		return
	}
	if len(values) == 0 || len(values) > 100 || (q.Dimensions != nil && (*q.Dimensions < 1 || *q.Dimensions > 16384)) || (q.EncodingFormat != "" && q.EncodingFormat != "float" && q.EncodingFormat != "base64") {
		fail(w, 400, "invalid_request", "Invalid embedding parameters")
		return
	}
	for _, v := range values {
		if v == "" {
			fail(w, 400, "invalid_request", "Empty embedding input")
			return
		}
	}
	result, err := h.backend.embed(r.Context(), m.Slot, model.EmbedCallOptions{Values: values, Dimensions: q.Dimensions})
	if err != nil || result == nil || len(result.Embeddings) != len(values) {
		upstream(w, err)
		return
	}
	data := make([]any, len(values))
	dim := 0
	for _, e := range result.Embeddings {
		if e.Index < 0 || e.Index >= len(data) || data[e.Index] != nil || len(e.Values) == 0 || len(e.Values) > 16384 || (q.Dimensions != nil && len(e.Values) != *q.Dimensions) || (dim != 0 && dim != len(e.Values)) {
			upstream(w, nil)
			return
		}
		dim = len(e.Values)
		for _, v := range e.Values {
			if math.IsNaN(v) || math.IsInf(v, 0) || math.Abs(v) > math.MaxFloat32 {
				upstream(w, nil)
				return
			}
		}
		var vector any = e.Values
		if q.EncodingFormat == "base64" {
			raw := make([]byte, 4*dim)
			for i, v := range e.Values {
				binary.LittleEndian.PutUint32(raw[i*4:], math.Float32bits(float32(v)))
			}
			vector = base64.StdEncoding.EncodeToString(raw)
		}
		data[e.Index] = map[string]any{"object": "embedding", "index": e.Index, "embedding": vector}
	}
	v := map[string]any{"object": "list", "model": q.Model, "data": data}
	if result.Usage.Tokens >= 0 {
		v["usage"] = map[string]int{"prompt_tokens": result.Usage.Tokens, "total_tokens": result.Usage.Tokens}
	}
	writeJSON(w, 200, v)
}

func (h *adapter) transcribe(w http.ResponseWriter, r *http.Request) {
	if r.URL.RawQuery != "" {
		fail(w, 400, "invalid_request", "Query parameters are not supported")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxAudio+(1<<20))
	if err := r.ParseMultipartForm(1 << 20); err != nil {
		if r.MultipartForm != nil {
			_ = r.MultipartForm.RemoveAll()
		}
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			fail(w, 413, "request_too_large", "Audio exceeds size limit")
		} else {
			fail(w, 400, "invalid_request", "Expected bounded multipart audio upload")
		}
		return
	}
	defer r.MultipartForm.RemoveAll()
	for k, v := range r.MultipartForm.Value {
		if len(v) != 1 {
			fail(w, 400, "invalid_request", "Duplicate form field")
			return
		}
		switch k {
		case "model", "language", "prompt", "response_format":
		default:
			fail(w, 400, "invalid_request", "Unsupported transcription parameter")
			return
		}
	}
	if len(r.MultipartForm.File) != 1 || len(r.MultipartForm.File["file"]) != 1 {
		fail(w, 400, "invalid_request", "Exactly one audio file is required")
		return
	}
	m, ok := h.selectModel(w, r.FormValue("model"), agentsdk.CapTranscription)
	if !ok {
		return
	}
	format := r.FormValue("response_format")
	if format != "" && format != "json" && format != "text" {
		fail(w, 400, "invalid_request", "Only json and text transcription formats are supported")
		return
	}
	f, header, err := r.FormFile("file")
	if err != nil {
		fail(w, 400, "invalid_request", "Audio file is required")
		return
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxAudio+1))
	if err != nil || len(data) == 0 {
		fail(w, 400, "invalid_request", "Invalid audio file")
		return
	}
	if len(data) > maxAudio {
		fail(w, 413, "request_too_large", "Audio exceeds 25 MiB")
		return
	}
	filename := filepath.Base(header.Filename)
	typ, _, _ := mime.ParseMediaType(header.Header.Get("Content-Type"))
	if typ == "" || typ == "application/octet-stream" {
		typ = mime.TypeByExtension(strings.ToLower(filepath.Ext(filename)))
		typ, _, _ = mime.ParseMediaType(typ)
	}
	if !strings.HasPrefix(typ, "audio/") && typ != "video/mp4" && typ != "video/webm" && typ != "application/ogg" {
		fail(w, 400, "invalid_request", "Unsupported audio media type")
		return
	}
	out, err := h.backend.transcribe(r.Context(), m.Slot, model.TranscribeCallOptions{Audio: data, MimeType: typ, Filename: filename, Language: r.FormValue("language"), Prompt: r.FormValue("prompt")})
	if err != nil || out == nil {
		upstream(w, err)
		return
	}
	if format == "text" {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = io.WriteString(w, out.Text)
		return
	}
	writeJSON(w, 200, map[string]string{"text": out.Text})
}
