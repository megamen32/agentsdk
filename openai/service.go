package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/airlockrun/agentsdk"
	"github.com/airlockrun/goai/stream"
)

// ServiceRequest carries a bounded HTTP request across Airlock's native
// bearer-authenticated webhook transport. Only the model endpoints are
// admitted. Credentials remain in the transport header, never this payload.
type ServiceRequest struct {
	Version     int    `json:"version"`
	Method      string `json:"method"`
	Path        string `json:"path"`
	ContentType string `json:"content_type,omitempty"`
	Body        []byte `json:"body,omitempty"`
}
type ServiceResponse struct {
	Version     int    `json:"version"`
	Status      int    `json:"status"`
	ContentType string `json:"content_type"`
	Body        []byte `json:"body"`
}

// Bound the base64 envelope beneath Airlock's 5 MiB webhook body limit.
const serviceMaxBody = 3 << 20
const serviceMaxResponse = 4 << 20

// RegisterWithService registers the ordinary human-authenticated facade and
// one native bearer-protected webhook for an explicitly authorized service
// client. The host issues/manages its independent per-webhook credential and
// admits app-owned execution (including cold starts). No anonymous user
// route or internal app token is used to authenticate a service.
func RegisterWithService(a *agentsdk.Agent, webhook string, models ...Model) error {
	if a == nil || len(webhook) == 0 || len(webhook) > 63 || !slotPattern.MatchString(webhook) {
		return errors.New("agent and valid service webhook slug required")
	}
	return register(a, webhook, models)
}

func registerService(a *agentsdk.Agent, slug string, h *adapter) {
	a.RegisterWebhook(&agentsdk.Webhook{
		Path: slug, Verify: agentsdk.WebhookVerificationBearer,
		Description: "Scoped OpenAI model-only service transport",
		Timeout:     3 * time.Minute,
		Handler: func(ctx context.Context, data []byte, ew *agentsdk.EventWriter) error {
			if agentsdk.CallerFromContext(ctx).Kind() != agentsdk.CallerApplication {
				return errors.New("application caller required")
			}
			out := h.service(ctx, data)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			raw, err := json.Marshal(out)
			if err != nil {
				return errors.New("model response encoding failed")
			}
			return ew.WriteEvent(stream.Event{Type: stream.EventTextDelta, Data: stream.TextDeltaEvent{Text: string(raw)}})
		},
	})
}

type serviceWriter struct {
	headers  http.Header
	body     bytes.Buffer
	status   int
	overflow bool
}

func (w *serviceWriter) Header() http.Header { return w.headers }
func (w *serviceWriter) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
}
func (w *serviceWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = 200
	}
	if w.overflow || len(b) > serviceMaxResponse-w.body.Len() {
		w.overflow = true
		return 0, errors.New("model service response too large")
	}
	return w.body.Write(b)
}
func (w *serviceWriter) Flush() {
	if w.status == 0 {
		w.status = 200
	}
}

func serviceError(status int, code, msg string) ServiceResponse {
	raw, _ := json.Marshal(errorBody(code, msg))
	return ServiceResponse{Version: 1, Status: status, ContentType: "application/json", Body: raw}
}

func (h *adapter) service(ctx context.Context, raw []byte) ServiceResponse {
	invalid := func() ServiceResponse { return serviceError(400, "invalid_request", "Invalid model service request") }
	if len(raw) > 5<<20 {
		return serviceError(413, "request_too_large", "Service request too large")
	}
	var q ServiceRequest
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(&q); err != nil || q.Version != 1 || d.Decode(new(any)) != io.EOF {
		return invalid()
	}
	if len(q.Body) > serviceMaxBody {
		return serviceError(413, "request_too_large", "Service payload exceeds 3 MiB")
	}
	var handler http.HandlerFunc
	switch {
	case q.Method == "GET" && q.Path == "/v1/models":
		if len(q.Body) != 0 {
			return invalid()
		}
		handler = h.list
	case q.Method == "POST" && q.Path == "/v1/chat/completions":
		handler = h.chat
	case q.Method == "POST" && q.Path == "/v1/embeddings":
		handler = h.embed
	case q.Method == "POST" && q.Path == "/v1/audio/transcriptions":
		handler = h.transcribe
	default:
		return serviceError(404, "endpoint_not_found", "Model endpoint not found")
	}
	r, err := http.NewRequestWithContext(ctx, q.Method, "http://model-service.invalid"+q.Path, bytes.NewReader(q.Body))
	if err != nil {
		return invalid()
	}
	r.Header.Set("Content-Type", q.ContentType)
	w := &serviceWriter{headers: make(http.Header)}
	handler(w, r)
	if ctx.Err() != nil {
		return serviceError(504, "upstream_timeout", "Model request canceled")
	}
	if w.overflow || w.status == 0 {
		return serviceError(502, "upstream_error", "Model response incomplete or too large")
	}
	typ := w.Header().Get("Content-Type")
	// Service transport buffers SSE and returns it intact only when complete.
	if strings.HasPrefix(typ, "text/event-stream") && !bytes.HasSuffix(w.body.Bytes(), []byte("data: [DONE]\n\n")) {
		return serviceError(502, "upstream_error", "Model stream incomplete")
	}
	return ServiceResponse{Version: 1, Status: w.status, ContentType: typ, Body: w.body.Bytes()}
}
