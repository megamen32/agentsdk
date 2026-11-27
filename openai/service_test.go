package openai

import (
	"context"
	"encoding/json"
	"github.com/airlockrun/agentsdk"
	"github.com/airlockrun/goai/stream"
	"testing"
)

func TestServiceManifest(t *testing.T) {
	a := agentsdk.New(agentsdk.Config{Description: "Native service bridge", Icon: "💬"})
	if err := RegisterWithService(a, "model_api", fixtures()...); err != nil {
		t.Fatal(err)
	}
	m := a.Manifest()
	if len(m.Webhooks) != 1 || len(m.ModelSlots) != 3 || len(m.Routes) != 4 {
		t.Fatalf("wrong manifest: %+v", m)
	}
	if m.Webhooks[0].Verify != "bearer" {
		t.Fatal("service not bearer-protected")
	}
}
func TestServiceRoundTrip(t *testing.T) {
	h := setup(t, &fakeBackend{chatFn: func(_ context.Context, _ string, _ *stream.CallOptions) (<-chan stream.Event, error) {
		return events(delta("fixture"), finish(stream.FinishReasonStop))
	}})
	for _, q := range []ServiceRequest{
		{Version: 1, Method: "GET", Path: "/v1/models"},
		{Version: 1, Method: "POST", Path: "/v1/chat/completions", ContentType: "application/json", Body: []byte(`{"model":"chat","messages":[{"role":"user","content":"Hi"}]}`)},
	} {
		raw, _ := json.Marshal(q)
		r := h.service(t.Context(), raw)
		if r.Status != 200 || !json.Valid(r.Body) {
			t.Fatalf("bad result %+v", r)
		}
	}
	raw, _ := json.Marshal(ServiceRequest{Version: 1, Method: "GET", Path: "/v1/models?spoof=1"})
	if r := h.service(t.Context(), raw); r.Status != 404 {
		t.Fatal(r.Status)
	}
}
func TestServiceRejectsUnfinishedSSE(t *testing.T) {
	h := setup(t, &fakeBackend{chatFn: func(_ context.Context, _ string, _ *stream.CallOptions) (<-chan stream.Event, error) {
		return events(delta("partial"))
	}})
	raw, _ := json.Marshal(ServiceRequest{Version: 1, Method: "POST", Path: "/v1/chat/completions", ContentType: "application/json", Body: []byte(`{"model":"chat","messages":[{"role":"user","content":"Hi"}],"stream":true}`)})
	if r := h.service(t.Context(), raw); r.Status != 502 {
		t.Fatal(r.Status)
	}
}
