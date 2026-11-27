# OpenAI-compatible model facade for Airlock apps

The optional `github.com/airlockrun/agentsdk/openai` package exposes a small
OpenAI-compatible HTTP surface backed by ordinary Airlock model slots. There
is no second model router, provider credential store, or database required.

## Register once

```go
import (
    "github.com/airlockrun/agentsdk"
    "github.com/airlockrun/agentsdk/openai"
)

func main() {
    a := agentsdk.New(agentsdk.Config{
        Description: "OpenAI-compatible model API",
        Icon: "🤖",
    })
    if err := openai.Register(a,
        openai.Model{ID: "chat", Slot: "byok_chat", Capability: agentsdk.CapText},
        openai.Model{ID: "embedding", Slot: "byok_embedding", Capability: agentsdk.CapEmbedding},
        openai.Model{ID: "transcribe", Slot: "byok_transcribe", Capability: agentsdk.CapTranscription},
    ); err != nil {
        panic(err)
    }
    a.Serve()
}
```

The aliases are the model IDs used by OpenAI-compatible clients. The Airlock
operator selects the actual provider/model for each slot in the application's
model configuration. Slot binding, capability defaults and the host's model
authorization still apply. The list is the facade's declared aliases, not
a probe of provider availability or a list of every model in the account.

Use the application route origin followed by `/v1` as the client's base URL.
Pass a valid external **user credential admitted by the Airlock HTTP ingress**
as the Bearer credential. Never use the internal AIRLOCK_AGENT_TOKEN, copy a
provider key into this package, or expose the private runtime container.

For the current Airlock user-access bearer flow, the credential expires and
the client or its caller must handle renewal. This adapter does not mint,
persist or renew long-lived BYOK keys. Persistent app-scoped, revocable
model-only keys would be an ingress/platform feature, not a public route or
an anonymous SDK-side authentication workaround.

## Initial compatibility contract

| Endpoint | Supported |
| --- | --- |
| GET /v1/models | Declared model aliases |
| POST /v1/chat/completions | Text messages, text SSE, normal completion JSON, usage when supplied, common sampling limits, function tool definitions and results, JSON response formats without strict guarantee |
| POST /v1/embeddings | String/string-array input, optional dimensions, float arrays or base64 little-endian float32 |
| POST /v1/audio/transcriptions | Multipart file, model, language, prompt, JSON or plain-text response |

Client function tools are passed to the language model and returned to the
client. They are **never executed by the adapter**. A streamed tool call is
sent once its full argument object arrives. Model calls use the handler's
admitted context; streaming uses the slot's native provider stream directly
to avoid starting a separate agentic tool-execution loop.

This is intentionally not the complete OpenAI API. It rejects unsupported
request parameters rather than silently pretending to implement them.
Not included: image/vision input, token-ID embedding arrays, n > 1, strict
schema enforcement, enforced serial tool selection, verbose/timestamped
transcription, speech synthesis, Responses API, or arbitrary provider models.
Request bodies are bounded (2 MiB JSON; 25 MiB audio payload), embedding
batches are limited to 100 inputs, and chat output is bounded. No provider
error bodies, credentials or internal invocation receipts are returned.
Typed upstream HTTP errors preserve meaningful status categories; errors
without a typed status are reported as 502. An interrupted stream never
emits a successful final chunk or [DONE].

## Tests

```sh
go test -race ./openai
go vet ./openai
```

The package tests exercise manifest registration and request/response
translation with deterministic fake model events. They do not establish
live host admission, streaming proxy behavior, provider entitlements,
or permanent credential issuance. Verify those on an authenticated real
Airlock app before declaring an external BYOK integration operational.

## Existing non-Go services
`RegisterWithService(a, "model_api", ...models)` additionally registers a native
bearer-verified webhook. Airlock issues its own per-webhook secret and owns
authorization, cold start and app execution. This credential grants only the
registered model transport, not a user session or the private runtime API.
`service_client.py` is a bounded loopback HTTP client for an existing Python
application. Supply the authorized webhook URL, its freshly issued token in
a protected file, and a separate loopback token. No provider key or user JWT
is required. The service mode uses 3 MiB request / 4 MiB response bounds,
buffers SSE until successful completion, and does not provide permanent
general-purpose platform API keys. Remove the webhook to withdraw the
service endpoint. It is application-owned, not a per-user delegated run.
