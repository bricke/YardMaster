package routing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	switchyard "github.com/NVIDIA-NeMo/Switchyard/bindings/go"

	"yardmaster/internal/deploy"
	"yardmaster/internal/jev"
	"yardmaster/internal/secrets"
	"yardmaster/internal/usage"
)

func TestSDKDeploymentBufferedStreamAndRotation(t *testing.T) {
	var calls atomic.Int32
	var expected atomic.Value
	expected.Store("first-test-key")
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		calls.Add(1)
		if req.Header.Get("Authorization") != "Bearer "+expected.Load().(string) {
			t.Error("provider did not receive the leased credential")
		}
		var body struct {
			Model  string `json:"model"`
			Stream bool   `json:"stream"`
		}
		if req.URL.Path != "/v1/chat/completions" || json.NewDecoder(req.Body).Decode(&body) != nil || body.Model != "provider-fixture" {
			t.Error("provider received an unexpected path or model")
		}
		if body.Stream {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"provider-fixture\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hello\"},\"finish_reason\":null}]}\n\n")
			fmt.Fprint(w, "data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"provider-fixture\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
			fmt.Fprint(w, "data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"provider-fixture\",\"choices\":[],\"usage\":{\"prompt_tokens\":2,\"completion_tokens\":1,\"total_tokens\":3}}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		fmt.Fprint(w, `{"id":"chatcmpl-1","object":"chat.completion","created":1,"model":"provider-fixture","choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}],"usage":{"prompt_tokens":2,"completion_tokens":1,"total_tokens":3}}`)
	}))
	defer provider.Close()
	dir := t.TempDir()
	keys, err := secrets.Open(filepath.Join(dir, "secrets"), "")
	if err != nil {
		t.Fatal(err)
	}
	registry, err := OpenRegistry(dir, keys, "")
	if err != nil {
		t.Fatal(err)
	}
	defer registry.Close()
	if err := registry.SetKey("FIXTURE_KEY", "first-test-key"); err != nil {
		t.Fatal(err)
	}
	model := &deploy.Deployment{
		Clients: []deploy.Client{
			{Name: "a", BaseURL: provider.URL + "/v1/chat/completions", Format: "openai_chat", Auth: "key", KeyEnv: "FIXTURE_KEY"},
			{Name: "b", BaseURL: provider.URL + "/v1/chat/completions", Format: "openai_chat", Auth: "key", KeyEnv: "FIXTURE_KEY"},
		},
		Targets: []deploy.Target{{Name: "first", Client: "a", ModelID: "provider-fixture"}, {Name: "second", Client: "b", ModelID: "provider-fixture"}},
		Routes: []deploy.Route{
			{Name: "first", ID: "first", Type: "passthrough", Target: "first"},
			{Name: "second", ID: "second", Type: "passthrough", Target: "second"},
		},
	}
	if err := registry.Apply(t.Context(), model); err != nil {
		t.Fatal(err)
	}
	send := func(route string, stream bool) {
		t.Helper()
		var batch usage.Batch
		writer := httptest.NewRecorder()
		raw, rejected := registry.Invoke(t.Context(), Invocation{Path: "/v1/chat/completions",
			Body:  []byte(fmt.Sprintf(`{"model":%q,"stream":%t,"messages":[{"role":"user","content":"test"}]}`, route, stream)),
			Batch: &batch, Stream: writer})
		if rejected != nil {
			t.Fatalf("request rejected: %s", rejected.Code)
		}
		if stream {
			if body := writer.Body.String(); !strings.Contains(body, "hello") || strings.Count(body, "[DONE]") != 1 {
				t.Fatal("stream content or terminator was lost")
			}
		} else if !strings.Contains(string(raw), "hello") {
			t.Fatal("buffered answer was lost")
		}
		attempts := batch.Freeze(true)
		if len(attempts) != 1 || !attempts[0].Served || attempts[0].Usage != "final" {
			t.Fatalf("unexpected attempt accounting: %d attempts", len(attempts))
		}
	}
	send("first", false)
	if err := registry.SetKey("FIXTURE_KEY", "second-test-key"); err != nil {
		t.Fatal(err)
	}
	expected.Store("second-test-key")
	send("first", true)
	send("second", false)
	if calls.Load() != 3 {
		t.Fatal("expected three provider calls")
	}
}

func TestRouteContracts(t *testing.T) {
	request, err := switchyard.DecodeRequest(switchyard.FormatOpenAIChat, json.RawMessage(
		`{"model":"alias","messages":[{"role":"user","content":"Summarize this paragraph in one sentence."}]}`,
	))
	if err != nil {
		t.Fatal(err)
	}
	baseThreshold := 0.5
	for _, spec := range []deploy.Route{
		{Type: deploy.RoutePassthrough, Target: "weak"},
		{Type: deploy.RouteRandom, Targets: []string{"weak", "strong"}},
		{Type: deploy.RouteAuto, EfficientTarget: "weak", CapableTarget: "strong"},
		{Type: deploy.RouteClassifier, ClassifierTarget: "weak", WeakTarget: "weak", StrongTarget: "strong", BaseThreshold: &baseThreshold, ClassifyTrigger: "every_request"},
	} {
		t.Run(spec.Type, func(t *testing.T) {
			route, err := newRoute(spec)
			if err != nil {
				t.Fatal(err)
			}
			defer route.router.Close()
			for _, judgeFails := range []bool{false, true} {
				calls := 0
				outcome, err := route.router.Route(t.Context(), switchyard.Input{
					Request: request, Models: route.models, SubagentModels: map[string][]string{},
					Metadata: &switchyard.RequestMetadata{SessionID: fmt.Sprintf("case-%t", judgeFails)},
				}, func(_ context.Context, work switchyard.Work) (switchyard.Reply, error) {
					calls++
					if work.Type != "call_model" || !slices.Equal(work.Models, []string{"weak"}) {
						t.Error("unexpected host work for shared judge and answer alias")
					}
					if judgeFails {
						return switchyard.Reply{}, errors.New("fixture judge unavailable")
					}
					reply, err := switchyard.DecodeResponse(switchyard.FormatOpenAIChat, json.RawMessage(
						`{"id":"judge","object":"chat.completion","created":1,"model":"weak","choices":[{"index":0,"message":{"role":"assistant","content":"{\"crux\":\"bounded task\",\"primary_rule\":\"SUP-1\",\"capability_boundary\":\"supported\",\"p_solve\":0.9}"},"finish_reason":"stop"}]}`,
					))
					return switchyard.Reply{Response: reply, ServedModel: "weak"}, err
				})
				if err != nil || len(outcome.SelectedModelIDs) == 0 || outcome.Response != nil {
					t.Fatalf("unexpected route outcome for judge failure %t: %v", judgeFails, err)
				}
				if (calls > 0) != (spec.Type == deploy.RouteClassifier) {
					t.Fatalf("unexpected callback count: %d", calls)
				}
			}
		})
	}
}

func TestClassifierRetryUsageAndFailOpen(t *testing.T) {
	for _, mode := range []string{"retry", "deadline", "invalid verdict", "invalid chat verdict"} {
		t.Run(mode, func(t *testing.T) {
			var calls atomic.Int32
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := calls.Add(1)
				switch {
				case mode == "deadline" || mode == "retry" && n == 1:
					delay := "0"
					if mode == "deadline" {
						delay = "60"
					}
					w.Header().Set("Retry-After", delay)
					w.WriteHeader(503)
				case mode == "invalid verdict":
					fmt.Fprint(w, `{"answers":{},"usage":{"input_tokens":3}}`)
				case mode == "invalid chat verdict":
					fmt.Fprint(w, `{"id":"x","object":"chat.completion","created":1,"model":"judge","choices":[{"index":0,"message":{"role":"assistant","content":"bad verdict"},"finish_reason":"stop"}]}`)
				default:
					fmt.Fprint(w, `{"answers":{"success":{"noul":0.9},"rule":{"choice":"SUP-1"}}}`)
				}
			}))
			defer provider.Close()
			r := openFixtureRegistry(t)
			r.jev = jev.New(provider.URL)
			if err := r.SetKey("JUDGE_KEY", "fixture"); err != nil {
				t.Fatal(err)
			}
			timeout := 5000
			if mode == "deadline" {
				timeout = 300
			}
			judge := deploy.Client{Name: "judge", Format: "jev", Auth: deploy.AuthKey, KeyEnv: "JUDGE_KEY", MaxRetries: new(1), TimeoutMS: &timeout}
			if mode == "invalid chat verdict" {
				judge.Format, judge.BaseURL = "openai_chat", provider.URL
			}
			if err := r.Apply(t.Context(), &deploy.Deployment{
				Clients: []deploy.Client{judge, {Name: "answer", Format: "openai_chat", BaseURL: provider.URL, Auth: deploy.AuthNone}},
				Targets: []deploy.Target{{Name: "judge", Client: "judge", ModelID: "jev-latest"}, {Name: "weak", Client: "answer", ModelID: "weak"}, {Name: "strong", Client: "answer", ModelID: "strong"}},
				Routes:  []deploy.Route{{ID: "r", Name: "r", Type: deploy.RouteClassifier, BaseThreshold: new(0.5), ClassifierTarget: "judge", StrongTarget: "strong", WeakTarget: "weak", ClassifyTrigger: "every_request"}},
			}); err != nil {
				t.Fatal(err)
			}
			var batch usage.Batch
			_, rejected := r.Invoke(t.Context(), Invocation{Path: "/v1/chat/completions", Body: []byte(`{"model":"r","messages":[{"role":"user","content":"Write a haiku."}]}`), Decide: true, Batch: &batch})
			attempts := batch.Freeze(false)
			if rejected != nil || len(attempts) != int(calls.Load()) || batch.FailOpen != (mode != "retry") {
				t.Fatal("wrong classifier outcome", rejected, len(attempts), batch.FailOpen)
			}
			switch mode {
			case "retry":
				if len(attempts) != 2 || attempts[0].Status != 503 || attempts[1].Outcome != "success" || attempts[1].Usage != "unknown" || attempts[1].Tokens.Prompt != nil || !attempts[1].RetryRecovered {
					t.Fatal("retry or missing usage recorded incorrectly")
				}
			case "deadline":
				if len(attempts) != 1 || attempts[0].Status != 503 {
					t.Fatal("dispatched after deadline")
				}
			case "invalid verdict":
				if len(attempts) != 1 || attempts[0].Outcome != "protocol_error" || attempts[0].Usage != "final" {
					t.Fatal("incomplete verdict or known usage recorded incorrectly")
				}
			case "invalid chat verdict":
				if len(attempts) != 1 || attempts[0].Outcome != "success" {
					t.Fatal("expected a successful provider dispatch")
				}
			}
		})
	}
}
