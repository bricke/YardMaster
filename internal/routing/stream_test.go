package routing

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	switchyard "github.com/NVIDIA-NeMo/Switchyard/bindings/go"

	"yardmaster/internal/deploy"
	"yardmaster/internal/usage"
)

const chatStreamChunk = `{"id":"fixture","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":"hello"},"finish_reason":null}]}`
const chatStreamStop = `{"id":"fixture","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`
const usageErrorEvent = `{"error":{"type":"overloaded_error"},"usage":{"prompt_tokens":12,"completion_tokens":1}}`

type cancellingRecorder struct {
	*httptest.ResponseRecorder
	cancel context.CancelFunc
}

func (r *cancellingRecorder) Flush() {
	r.ResponseRecorder.Flush()
	r.cancel()
}

func TestStreamFailureMatrix(t *testing.T) {
	for _, fmtCase := range []struct {
		format, path, request, terminal, errorShape string
	}{
		{switchyard.FormatOpenAIChat, "/v1/chat/completions", `"messages":[{"role":"user","content":"fixture"}]`, "[DONE]", `"error":{"message":`},
		{switchyard.FormatOpenAIResponses, "/v1/responses", `"input":"fixture"`, "response.completed", `"code":"upstream_error"`},
		{switchyard.FormatAnthropicMessages, "/v1/messages", `"max_tokens":32,"messages":[{"role":"user","content":"fixture"}]`, "message_stop", `"type":"error"`},
	} {
		t.Run(fmtCase.format, func(t *testing.T) {
			for _, scenario := range []string{"pre-commit", "committed", "truncated 200", "non-SSE 200", "oversized", "first error usage", "cancelled"} {
				t.Run(scenario, func(t *testing.T) {
					send := func(w io.Writer, value string) { fmt.Fprintf(w, "data: %s\n\n", value) }
					provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if r.URL.Path == "/fallback/chat/completions" {
							w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
							send(w, chatStreamChunk)
							send(w, chatStreamStop)
							send(w, "[DONE]")
							return
						}
						if scenario == "non-SSE 200" {
							w.Header().Set("Content-Type", "application/json")
							io.WriteString(w, "{}")
							return
						}
						w.Header().Set("Content-Type", "text/event-stream")
						switch scenario {
						case "pre-commit":
							w.WriteHeader(http.StatusServiceUnavailable)
						case "committed":
							send(w, chatStreamChunk)
							send(w, usageErrorEvent)
						case "truncated 200":
							io.WriteString(w, "data: "+chatStreamChunk)
						case "oversized":
							send(w, strings.Repeat("x", maxStreamEvent))
						case "first error usage":
							send(w, usageErrorEvent)
						case "cancelled":
							send(w, chatStreamChunk)
							w.(http.Flusher).Flush()
							<-r.Context().Done()
						}
					}))
					defer provider.Close()

					registry := openFixtureRegistry(t)
					engine := &fixtureEngine{run: func(_ context.Context, input switchyard.Input, _ switchyard.HostCall) (switchyard.Outcome, error) {
						return switchyard.Outcome{Request: input.Request, SelectedModelIDs: []string{"primary", "fallback"}}, nil
					}}
					primary := fixtureClient(t, switchyard.FormatOpenAIChat, provider.URL+"/primary")
					fallback := fixtureClient(t, switchyard.FormatOpenAIChat, provider.URL+"/fallback")
					noRetries := 0
					primary.spec.MaxRetries = &noRetries
					registry.current = &routerSet{
						routes:  map[string]*route{"fixture": {router: engine}},
						clients: map[string]client{"primary": primary, "fallback": fallback},
						targets: map[string]target{
							"primary":  {spec: deploy.Target{Name: "primary", Client: "primary", ModelID: "m"}},
							"fallback": {spec: deploy.Target{Name: "fallback", Client: "fallback", ModelID: "m"}},
						},
					}
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					rec := httptest.NewRecorder()
					var writer http.ResponseWriter = rec
					if scenario == "cancelled" {
						writer = &cancellingRecorder{ResponseRecorder: rec, cancel: cancel}
					}
					var batch usage.Batch
					_, rejected := registry.Invoke(ctx, Invocation{
						Path: fmtCase.path, Body: []byte(`{"model":"fixture","stream":true,` + fmtCase.request + `}`),
						Stream: writer, Batch: &batch,
					})
					attempts := batch.Freeze(true)
					data := rec.Body.String()
					switch scenario {
					case "committed":
						if rejected == nil || len(attempts) != 1 || strings.Contains(data, fmtCase.terminal) ||
							strings.Count(data, fmtCase.errorShape) != 1 || !strings.Contains(data, "hello") {
							t.Fatalf("committed error stream incorrect: %s", data)
						}
						if fmtCase.format == switchyard.FormatOpenAIResponses && strings.Contains(data, `"error":{"message":`) {
							t.Fatal("Responses stream error fields were nested")
						}
					case "cancelled":
						if ctx.Err() == nil || len(attempts) != 1 || attempts[0].Outcome != "cancelled" ||
							strings.Contains(data, fmtCase.terminal) || strings.Contains(data, fmtCase.errorShape) {
							t.Fatal("cancellation wrote a terminal event or dispatched another attempt")
						}
					default:
						if rejected != nil || len(attempts) != 2 || !attempts[1].Served || strings.Count(data, fmtCase.terminal) < 1 {
							t.Fatalf("uncommitted failure did not recover: %d attempts, stream %s, err %v", len(attempts), data, rejected)
						}
						if scenario == "first error usage" && (attempts[0].Outcome != "provider_error" ||
							attempts[0].Usage != "partial" || attempts[0].Tokens.Prompt == nil || *attempts[0].Tokens.Prompt != 12) {
							t.Fatal("usage on the first provider error was discarded")
						}
					}
				})
			}
		})
	}
}
