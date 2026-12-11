package routing

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	switchyard "github.com/NVIDIA-NeMo/Switchyard/bindings/go"

	"yardmaster/internal/deploy"
)

func TestResponsesContinuationAndAuxiliaryBoundary(t *testing.T) {
	var dispatches atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dispatches.Add(1)
		if r.URL.Query().Get("api-version") != "2025-01-01" {
			t.Error("missing provider version")
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["model"] != "real" {
			t.Error("auxiliary provider received the wrong request or model")
		}
		switch r.URL.Path {
		case "/v1/responses":
			io.WriteString(w, `{"id":"resp_fixture","object":"response","created_at":1,"status":"completed","model":"real","output":[]}`)
		case "/v1/responses/input_tokens", "/v1/messages/count_tokens":
			io.WriteString(w, `{"input_tokens":11}`)
		case "/v1/responses/compact":
			io.WriteString(w, `{"output":[]}`)
		default:
			t.Error("unexpected auxiliary path")
			w.WriteHeader(404)
		}
	}))
	defer provider.Close()
	r := openFixtureRegistry(t)
	if err := r.Apply(t.Context(), &deploy.Deployment{
		Clients: []deploy.Client{
			{Name: "responses", Format: switchyard.FormatOpenAIResponses, BaseURL: provider.URL + "/v1/responses/?api-version=2025-01-01", Auth: deploy.AuthNone},
			{Name: "messages", Format: switchyard.FormatAnthropicMessages, BaseURL: provider.URL + "/v1/messages?api-version=2025-01-01", Auth: deploy.AuthNone},
		},
		Targets: []deploy.Target{
			{Name: "responses", Client: "responses", ModelID: "real"}, {Name: "messages", Client: "messages", ModelID: "real"},
		},
		Routes: []deploy.Route{
			{ID: "responses", Name: "responses", Type: deploy.RoutePassthrough, Target: "responses"},
			{ID: "messages", Name: "messages", Type: deploy.RoutePassthrough, Target: "messages"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/v1/responses", "/v1/responses/input_tokens", "/v1/responses/compact"} {
		t.Run(path, func(t *testing.T) {
			for _, field := range []string{"previous_response_id", "conversation"} {
				for _, value := range []string{`"fixture"`, `{"id":"fixture"}`, "null"} {
					before := dispatches.Load()
					body := `{"model":"responses","input":"hello","` + field + `":` + value + `}`
					_, got := r.Invoke(t.Context(), Invocation{Path: path, Body: []byte(body)})
					if value == "null" {
						if got != nil || dispatches.Load() != before+1 {
							t.Errorf("%s null was not accepted: %v", field, got)
						}
					} else if got == nil || got.Status != 400 || dispatches.Load() != before {
						t.Errorf("%s continuation was not rejected before dispatch", field)
					}
				}
			}
		})
	}
	for _, tc := range []struct {
		path, body, code string
		status           int
	}{
		{"/v1/responses", `{"model":"unknown","input":"hello"}`, "not_found", 404},
		{"/v1/responses/input_tokens", `{"model":"messages","input":"hello"}`, "responses_auxiliary_unsupported", 400},
		{"/v1/responses/compact", `{"model":"messages","input":"hello"}`, "responses_auxiliary_unsupported", 400},
		{"/v1/messages/count_tokens", `{"model":"responses","messages":[{"role":"user","content":"hello"}]}`, "count_tokens_unsupported", 400},
		{"/v1/messages/count_tokens", `{"model":"messages","messages":[{"role":"user","content":"hello"}]}`, "", 200},
	} {
		raw, got := r.Invoke(t.Context(), Invocation{Path: tc.path, Body: []byte(tc.body)})
		if tc.status == 200 {
			if got != nil || !strings.Contains(string(raw), "11") {
				t.Errorf("count tokens: %s, %v", raw, got)
			}
		} else if got == nil || got.Status != tc.status || got.Code != tc.code {
			t.Errorf("%s: wrong failure %v, want %s", tc.path, got, tc.code)
		}
	}
}
