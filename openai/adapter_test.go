package openai

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"strings"
	"testing"

	"github.com/airlockrun/agentsdk"
	goaierrors "github.com/airlockrun/goai/errors"
	"github.com/airlockrun/goai/model"
	"github.com/airlockrun/goai/stream"
)

type fakeBackend struct {
	chatFn       func(context.Context, string, *stream.CallOptions) (<-chan stream.Event, error)
	embedFn      func(context.Context, string, model.EmbedCallOptions) (*model.EmbedResult, error)
	transcribeFn func(context.Context, string, model.TranscribeCallOptions) (*model.TranscriptionResult, error)
}

func (f *fakeBackend) chat(c context.Context, s string, o *stream.CallOptions) (<-chan stream.Event, error) {
	return f.chatFn(c, s, o)
}
func (f *fakeBackend) embed(c context.Context, s string, o model.EmbedCallOptions) (*model.EmbedResult, error) {
	return f.embedFn(c, s, o)
}
func (f *fakeBackend) transcribe(c context.Context, s string, o model.TranscribeCallOptions) (*model.TranscriptionResult, error) {
	return f.transcribeFn(c, s, o)
}
func fixtures() []Model {
	return []Model{
		{ID: "chat", Slot: "chat_slot", Capability: agentsdk.CapText},
		{ID: "embed", Slot: "embed_slot", Capability: agentsdk.CapEmbedding},
		{ID: "stt", Slot: "stt_slot", Capability: agentsdk.CapTranscription},
	}
}
func setup(t *testing.T, f *fakeBackend) *adapter {
	t.Helper()
	h, e := newAdapter(f, fixtures())
	if e != nil {
		t.Fatal(e)
	}
	return h
}
func events(v ...stream.Event) (<-chan stream.Event, error) {
	ch := make(chan stream.Event, len(v))
	for _, e := range v {
		ch <- e
	}
	close(ch)
	return ch, nil
}
func delta(s string) stream.Event {
	return stream.Event{Type: stream.EventTextDelta, Data: stream.TextDeltaEvent{Text: s}}
}
func finish(r stream.FinishReason) stream.Event {
	return stream.Event{Type: stream.EventFinish, Data: stream.FinishEvent{FinishReason: r, Usage: stream.UsageFrom(7, 3)}}
}
func request(t *testing.T, handler http.HandlerFunc, body string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	r := httptest.NewRequest("POST", "/v1/test", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	handler(w, r)
	return w
}
func assertCode(t *testing.T, w *httptest.ResponseRecorder, code int) {
	t.Helper()
	if w.Code != code {
		t.Fatalf("status %d, want %d: %s", w.Code, code, w.Body.String())
	}
}
func obj(t *testing.T, w *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if e := json.Unmarshal(w.Body.Bytes(), &m); e != nil {
		t.Fatal(e)
	}
	return m
}
func TestRegisterManifest(t *testing.T) {
	a := agentsdk.New(agentsdk.Config{Description: "OpenAI compatibility", Icon: "\U0001F916"})
	if err := Register(a, fixtures()...); err != nil {
		t.Fatal(err)
	}
	manifest := a.Manifest()
	if len(manifest.ModelSlots) != 3 || len(manifest.Routes) != 4 {
		t.Fatalf("manifest slots=%d routes=%d", len(manifest.ModelSlots), len(manifest.Routes))
	}
	for _, r := range manifest.Routes {
		if r.Access != "user" {
			t.Fatalf("route not user-protected: %+v", r)
		}
	}
}
func TestModels(t *testing.T) {
	h := setup(t, &fakeBackend{})
	w := httptest.NewRecorder()
	h.list(w, httptest.NewRequest("GET", "/v1/models", nil))
	assertCode(t, w, 200)
	data := obj(t, w)["data"].([]any)
	if len(data) != 3 || data[0].(map[string]any)["id"] != "chat" {
		t.Fatal(data)
	}
	if strings.Contains(w.Body.String(), "chat_slot") {
		t.Fatal("internal slot exposed")
	}
}
func TestConfigRejected(t *testing.T) {
	for _, models := range [][]Model{nil, {{ID: " ", Capability: agentsdk.CapText}}, {{ID: "x", Capability: agentsdk.CapImage}}, {{ID: "a", Slot: "same", Capability: agentsdk.CapText}, {ID: "b", Slot: "same", Capability: agentsdk.CapText}}} {
		if _, err := newAdapter(&fakeBackend{}, models); err == nil {
			t.Fatalf("accepted invalid config: %+v", models)
		}
	}
}
func TestChatAndStreaming(t *testing.T) {
	h := setup(t, &fakeBackend{chatFn: func(ctx context.Context, s string, o *stream.CallOptions) (<-chan stream.Event, error) {
		if s != "chat_slot" || len(o.Messages) != 2 || o.MaxOutputTokens == nil || *o.MaxOutputTokens != 12 || o.AbortSignal != ctx {
			t.Fatal("wrong native call")
		}
		return events(delta("Hel"), delta("lo"), finish(stream.FinishReasonStop))
	}})
	body := `{"model":"chat","messages":[{"role":"system","content":"short"},{"role":"user","content":"Hi"}],"max_completion_tokens":12}`
	w := request(t, h.chat, body)
	assertCode(t, w, 200)
	m := obj(t, w)
	c := m["choices"].([]any)[0].(map[string]any)
	if c["message"].(map[string]any)["content"] != "Hello" || c["finish_reason"] != "stop" || m["usage"].(map[string]any)["total_tokens"] != float64(10) {
		t.Fatal(m)
	}
	w = request(t, h.chat, strings.TrimSuffix(body, "}")+`,"stream":true,"stream_options":{"include_usage":true}}`)
	assertCode(t, w, 200)
	if w.Header().Get("Content-Type") != "text/event-stream" || !w.Flushed || !strings.Contains(w.Body.String(), `"content":"Hel"`) || !strings.Contains(w.Body.String(), `"total_tokens":10`) || !strings.HasSuffix(w.Body.String(), "data: [DONE]\n\n") {
		t.Fatal(w.Body.String())
	}
}
func TestChatClientToolsAreNotExecuted(t *testing.T) {
	h := setup(t, &fakeBackend{chatFn: func(_ context.Context, _ string, o *stream.CallOptions) (<-chan stream.Event, error) {
		if len(o.Tools) != 1 || o.Tools[0].Execute != nil || o.Tools[0].Name != "lookup" || len(o.Messages) != 4 {
			t.Fatal("incorrect tool translation")
		}
		return events(stream.Event{Type: stream.EventToolCall, Data: stream.ToolCallEvent{ToolCallID: "call_2", ToolName: "lookup", Input: json.RawMessage(`{"query":"fixture"}`)}}, finish(stream.FinishReasonToolCalls))
	}})
	body := `{"model":"chat","messages":[{"role":"user","content":"Hi"},{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{}"}}]},{"role":"tool","tool_call_id":"call_1","content":"result"},{"role":"user","content":"Again"}],"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}]}`
	w := request(t, h.chat, body)
	assertCode(t, w, 200)
	if !strings.Contains(w.Body.String(), `"finish_reason":"tool_calls"`) || !strings.Contains(w.Body.String(), `"id":"call_2"`) {
		t.Fatal(w.Body.String())
	}
	w = request(t, h.chat, strings.TrimSuffix(body, "}")+`,"stream":true}`)
	assertCode(t, w, 200)
	if !strings.Contains(w.Body.String(), `"tool_calls":[{"function":`) || !strings.HasSuffix(w.Body.String(), "data: [DONE]\n\n") {
		t.Fatal(w.Body.String())
	}
}
func TestInvalidChatRejectedBeforeProvider(t *testing.T) {
	h := setup(t, &fakeBackend{})
	for _, body := range []string{
		`{"model":"chat","messages":[]}`,
		`{"model":"chat","messages":[{"role":"user","content":[{"type":"image_url"}]}]}`,
		`{"model":"chat","messages":[{"role":"tool","content":"oops","tool_call_id":"missing"}]}`,
		`{"model":"chat","messages":[{"role":"user","content":"hello"}],"n":2}`,
		`{"model":"chat","messages":[{"role":"user","content":"hello"}],"unsupported":true}`,
		`{"model":"chat","messages":[{"role":"user","content":"hello"}]} {}`,
	} {
		assertCode(t, request(t, h.chat, body), 400)
	}
	assertCode(t, request(t, h.chat, `{"model":"embed","messages":[{"role":"user","content":"hello"}]}`), 404)
}
func TestStreamFailureIsNotSuccessfulCompletion(t *testing.T) {
	h := setup(t, &fakeBackend{chatFn: func(_ context.Context, _ string, _ *stream.CallOptions) (<-chan stream.Event, error) {
		return events(delta("partial"), stream.Event{Type: stream.EventError, Data: stream.ErrorEvent{Error: errors.New("secret-fixture")}})
	}})
	body := `{"model":"chat","messages":[{"role":"user","content":"Hi"}]`
	w := request(t, h.chat, body+"}")
	assertCode(t, w, 502)
	if strings.Contains(w.Body.String(), "secret-fixture") {
		t.Fatal("error disclosure")
	}
	w = request(t, h.chat, body+`,"stream":true}`)
	assertCode(t, w, 200)
	if strings.Contains(w.Body.String(), "[DONE]") || strings.Contains(w.Body.String(), "secret-fixture") || !strings.Contains(w.Body.String(), "upstream_error") {
		t.Fatal(w.Body.String())
	}
	h.backend = &fakeBackend{chatFn: func(_ context.Context, _ string, _ *stream.CallOptions) (<-chan stream.Event, error) {
		return events(delta("incomplete"))
	}}
	assertCode(t, request(t, h.chat, body+"}"), 502)
}
func TestEmbeddingsAndBase64(t *testing.T) {
	h := setup(t, &fakeBackend{embedFn: func(_ context.Context, s string, o model.EmbedCallOptions) (*model.EmbedResult, error) {
		if s != "embed_slot" || len(o.Values) != 2 || o.Values[0] != "a" || o.Dimensions == nil || *o.Dimensions != 2 {
			t.Fatal("wrong embedding arguments")
		}
		return &model.EmbedResult{Embeddings: []model.Embedding{{Index: 1, Values: []float64{.5, 2}}, {Index: 0, Values: []float64{1, -1}}}, Usage: model.EmbeddingUsage{Tokens: 2}}, nil
	}})
	body := `{"model":"embed","input":["a","b"],"dimensions":2}`
	w := request(t, h.embed, body)
	assertCode(t, w, 200)
	data := obj(t, w)["data"].([]any)
	v := data[0].(map[string]any)["embedding"].([]any)
	if v[0] != float64(1) || v[1] != float64(-1) {
		t.Fatal(data)
	}
	w = request(t, h.embed, strings.TrimSuffix(body, "}")+`,"encoding_format":"base64"}`)
	assertCode(t, w, 200)
	s := obj(t, w)["data"].([]any)[0].(map[string]any)["embedding"].(string)
	raw, e := base64.StdEncoding.DecodeString(s)
	if e != nil || len(raw) != 8 || math.Float32frombits(binary.LittleEndian.Uint32(raw)) != 1 {
		t.Fatal(s)
	}
}
func TestEmbeddingInvalidResultAndRequest(t *testing.T) {
	h := setup(t, &fakeBackend{embedFn: func(_ context.Context, _ string, _ model.EmbedCallOptions) (*model.EmbedResult, error) {
		return &model.EmbedResult{Embeddings: []model.Embedding{{Index: 0, Values: []float64{math.NaN()}}}}, nil
	}})
	assertCode(t, request(t, h.embed, `{"model":"embed","input":"fixture"}`), 502)
	assertCode(t, request(t, h.embed, `{"model":"embed","input":[1,2]}`), 400)
	assertCode(t, request(t, h.embed, `{"model":"embed","input":[]}`), 400)
	assertCode(t, request(t, h.embed, `{"model":"chat","input":"fixture"}`), 404)
}
func audioRequest(t *testing.T, format, media string, extra bool) *http.Request {
	t.Helper()
	var b bytes.Buffer
	m := multipart.NewWriter(&b)
	for k, v := range map[string]string{"model": "stt", "language": "ru", "response_format": format} {
		if err := m.WriteField(k, v); err != nil {
			t.Fatal(err)
		}
	}
	if extra {
		_ = m.WriteField("unexpected", "x")
	}
	header := textproto.MIMEHeader{"Content-Disposition": {`form-data; name="file"; filename="test.wav"`}, "Content-Type": {media}}
	f, err := m.CreatePart(header)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(f, "fixture-audio")
	_ = m.Close()
	r := httptest.NewRequest("POST", "/v1/audio/transcriptions", &b)
	r.Header.Set("Content-Type", m.FormDataContentType())
	return r
}
func TestTranscription(t *testing.T) {
	h := setup(t, &fakeBackend{transcribeFn: func(_ context.Context, s string, o model.TranscribeCallOptions) (*model.TranscriptionResult, error) {
		if s != "stt_slot" || o.MimeType != "audio/wav" || o.Filename != "test.wav" || o.Language != "ru" || string(o.Audio) != "fixture-audio" {
			t.Fatal("wrong native audio call")
		}
		return &model.TranscriptionResult{Text: "fixture transcript"}, nil
	}})
	for _, format := range []string{"json", "text"} {
		w := httptest.NewRecorder()
		h.transcribe(w, audioRequest(t, format, "audio/wav", false))
		assertCode(t, w, 200)
		if format == "json" {
			if obj(t, w)["text"] != "fixture transcript" {
				t.Fatal(w.Body.String())
			}
		} else if w.Body.String() != "fixture transcript" {
			t.Fatal(w.Body.String())
		}
	}
	for _, r := range []*http.Request{audioRequest(t, "verbose_json", "audio/wav", false), audioRequest(t, "json", "text/html", false), audioRequest(t, "json", "audio/wav", true)} {
		w := httptest.NewRecorder()
		h.transcribe(w, r)
		assertCode(t, w, 400)
	}
}
func TestBoundedJSON(t *testing.T) {
	h := setup(t, &fakeBackend{})
	w := request(t, h.chat, `{"model":"chat","messages":[{"role":"user","content":"`+strings.Repeat("a", maxJSON)+`"}]}`)
	assertCode(t, w, 413)
}

func TestEarlyModelErrorsKeepHTTPStatus(t *testing.T) {
	body := `{"model":"chat","messages":[{"role":"user","content":"Hi"}],"stream":true}`
	for _, status := range []int{400, 401, 403, 404, 422, 429, 503, 504} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			h := setup(t, &fakeBackend{chatFn: func(_ context.Context, _ string, _ *stream.CallOptions) (<-chan stream.Event, error) {
				return events(stream.Event{Type: stream.EventError, Data: stream.ErrorEvent{Error: &goaierrors.APICallError{StatusCode: status, ResponseBody: "secret-fixture"}}})
			}})
			w := request(t, h.chat, body)
			assertCode(t, w, status)
			if strings.Contains(w.Body.String(), "secret-fixture") || strings.Contains(w.Body.String(), "data:") {
				t.Fatal("unexpected disclosure or SSE before provider admission")
			}
		})
	}
}
func TestInvalidSlotAndNilAgent(t *testing.T) {
	if err := Register(nil, fixtures()...); err == nil {
		t.Fatal("nil agent accepted")
	}
	if _, err := newAdapter(&fakeBackend{}, []Model{{ID: "bad", Slot: "not-a-slot", Capability: agentsdk.CapText}}); err == nil {
		t.Fatal("invalid slot accepted")
	}
}
