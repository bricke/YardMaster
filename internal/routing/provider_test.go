package routing

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	switchyard "github.com/NVIDIA-NeMo/Switchyard/bindings/go"

	"yardmaster/internal/deploy"
	"yardmaster/internal/usage"
)

func fixtureClient(t *testing.T, format, endpoint string) client {
	t.Helper()
	base, err := url.Parse(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	return client{url: base, spec: deploy.Client{Format: format}, http: http.DefaultClient}
}

func wireFixture(t *testing.T, c client, target target, raw, purpose, operation string, stream bool) map[string]any {
	t.Helper()
	normalized, err := switchyard.DecodeRequest(c.spec.Format, json.RawMessage(raw))
	if err != nil {
		t.Fatal(err)
	}
	body, err := wireRequest(c, target, normalized, purpose, stream, operation)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func TestResponsesReasoningReplay(t *testing.T) {
	const template = `{"model":"alias","store":STORE,"input":[
		{"type":"reasoning","id":"native","encrypted_content":"opaque-fixture","summary":[],"content":[{"type":"reasoning_text","text":"reasoning"}]},
		{"type":"reasoning","id":"stored","summary":[]},
		{"type":"reasoning","id":"unusable","summary":[],"encrypted_content":"opaque-fixture"},
		{"type":"reasoning","id":"wrapped","summary":[{"type":"summary_text","text":"summary"}],"encrypted_content":"switchyard:anthropic-thinking:v1:fixture"},
		{"type":"message","role":"user","content":"hello"}
	]}`
	for _, tc := range []struct {
		name, base, model, store string
		ids                      []string
		openAI                   bool
	}{
		{"OpenAI host", "https://api.openai.com/v1", "alias", "true", []string{"native", "stored", "unusable"}, true},
		{"Azure host", "https://tenant.openai.azure.com/v1", "alias", "false", []string{"native", "unusable"}, true},
		{"gateway OpenAI model", "https://example.test/v1", "org/O4-mini", "false", []string{"native", "unusable"}, true},
		{"non-OpenAI", "https://example.test/v1", "deepseek", "true", []string{"native", "stored", "wrapped"}, false},
		{"gpt-oss with store false", "https://example.test/v1", "openai/gpt-oss-20b", "false", []string{"native", "wrapped"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := fixtureClient(t, switchyard.FormatOpenAIResponses, tc.base)
			body := wireFixture(t, c, target{spec: deploy.Target{Name: "alias", ModelID: tc.model}},
				strings.Replace(template, "STORE", tc.store, 1), "answer", "completion", false)
			var ids []string
			for _, raw := range body["input"].([]any) {
				item := raw.(map[string]any)
				if item["type"] != "reasoning" {
					continue
				}
				id := item["id"].(string)
				ids = append(ids, id)
				encrypted, present := item["encrypted_content"]
				content, _ := item["content"].([]any)
				if (tc.openAI && (len(content) != 0 || (id == "native" && encrypted != "opaque-fixture"))) ||
					(!tc.openAI && (present || (id == "native" && len(content) != 1))) {
					t.Fatalf("unexpected replay for %s", id)
				}
			}
			if !slices.Equal(ids, tc.ids) {
				t.Fatalf("unexpected retained IDs: %v", ids)
			}
		})
	}
}

func TestWireRequestFixtures(t *testing.T) {
	chat := fixtureClient(t, switchyard.FormatOpenAIChat, "https://example.test/v1")
	chatTarget := target{spec: deploy.Target{Name: "alias", ModelID: "provider-model", SystemPrompt: "Target prompt", ReasoningEffort: "high"},
		extra: map[string]any{"reasoning_effort": "medium", "temperature": 0.1, "chat_template_kwargs": map[string]any{"enable_thinking": false}}}
	for _, purpose := range []string{"answer", "judge"} {
		body := wireFixture(t, chat, chatTarget, `{"model":"alias","messages":[{"role":"user","content":"hello"}],
			"temperature":0.5,"stream":true,"stream_options":{"include_usage":false}}`, purpose, "completion", true)
		if body["reasoning_effort"] != "high" || body["temperature"] != json.Number("0.5") ||
			body["model"] != "provider-model" || body["stream_options"].(map[string]any)["include_usage"] != false ||
			body["chat_template_kwargs"].(map[string]any)["enable_thinking"] != false ||
			(len(body["messages"].([]any)) == 2) != (purpose == "answer") {
			t.Fatalf("incorrect Chat wire request for %s", purpose)
		}
	}
	body := wireFixture(t, chat, chatTarget, `{"model":"alias","messages":[{"role":"user","content":"hello"}]}`, "answer", "completion", true)
	if body["stream_options"].(map[string]any)["include_usage"] != true {
		t.Fatal("stream usage default was omitted")
	}

	codex := fixtureClient(t, switchyard.FormatOpenAIResponses, "https://example.test/backend-api/codex")
	responsesTarget := target{spec: deploy.Target{Name: "alias", ModelID: "codex-mini", ReasoningEffort: "high"},
		extra: map[string]any{"reasoning": map[string]any{"effort": "low", "summary": "auto"}}}
	body = wireFixture(t, codex, responsesTarget, `{"model":"alias","input":"hello"}`, "answer", "completion", false)
	if !reflect.DeepEqual(body["input"], []any{map[string]any{"type": "message", "role": "user", "content": "hello"}}) ||
		!reflect.DeepEqual(body["reasoning"], map[string]any{"effort": "high", "summary": "auto"}) {
		t.Fatal("Codex input or reasoning merge is incorrect")
	}
	body = wireFixture(t, codex, responsesTarget, `{"model":"alias","input":"hello"}`, "auxiliary", "responses/input_tokens", false)
	if body["reasoning"].(map[string]any)["effort"] != "low" {
		t.Fatal("completion effort leaked into token counting")
	}

	anthropic := fixtureClient(t, switchyard.FormatAnthropicMessages, "https://inference-api.nvidia.com")
	body = wireFixture(t, anthropic, target{spec: deploy.Target{Name: "alias", ModelID: "claude"},
		extra: map[string]any{"output_config": map[string]any{"effort": "medium"}, "thinking": map[string]any{"type": "enabled", "budget_tokens": 2048}}},
		`{"model":"alias","max_tokens":4096,"reasoning_effort":"high","context_management":{"edits":[]},
		  "tools":[{"name":"tool","input_schema":{"type":"object"},"strict":true}],
		  "messages":[{"role":"user","content":"hello"},{"role":"assistant","content":[
		    {"type":"thinking","thinking":"unsigned"},{"type":"thinking","thinking":"signed","signature":"fixture"},
		    {"type":"text","text":"answer"}]}]}`, "answer", "completion", false)
	blocks := body["messages"].([]any)[1].(map[string]any)["content"].([]any)
	if len(blocks) != 2 || body["reasoning_effort"] != nil || body["context_management"] != nil ||
		body["tools"].([]any)[0].(map[string]any)["strict"] != nil ||
		body["output_config"].(map[string]any)["effort"] != "medium" || body["thinking"] == nil {
		t.Fatal("incorrect Anthropic wire cleanup or extras")
	}
}

func TestClassifyProviderFailure(t *testing.T) {
	for _, tc := range []struct {
		status                   int
		body                     string
		retry, fallback, rewrite bool
	}{
		{429, "", true, true, false},
		{408, "", true, true, false},
		{403, "", false, true, false},
		{401, "", false, false, false},
		{500, "", true, true, false},
		{500, `{"error":{"message":"invalid image"}}`, false, true, false},
		{400, `{"error":{"type":"invalid_request_error","message":"prompt is too long: 100000 tokens"}}`, false, true, false},
		{400, `{"error":{"code":"context_length_exceeded"}}`, false, true, false},
		{400, `{"error":{"code":"content_policy_violation"}}`, false, true, false},
		{400, `{"error":{"message":"unknown field chat_template_kwargs"}}`, false, false, true},
		{200, `{"error":{"type":"overloaded_error"}}`, false, true, false},
	} {
		got := classify(switchyard.FormatAnthropicMessages, tc.status, []byte(tc.body), "7")
		if got == nil || got.retry != tc.retry || got.fallback != tc.fallback || got.rewrite != tc.rewrite || got.RetryAfter != "7" {
			t.Errorf("classification mismatch for %d %s", tc.status, tc.body)
		}
		if strings.Contains(tc.body, "context_length_exceeded") && got.Code != "context_length_exceeded" {
			t.Error("lost context overflow code")
		}
		if got != nil && got.policy && got.allowsFallback(true) {
			t.Error("policy denial allowed a fallback request")
		}
	}
	if classify(switchyard.FormatOpenAIChat, 200, []byte(`{"choices":[]}`), "") != nil {
		t.Fatal("successful body was rejected")
	}
}

func TestClassifyOverflowOutsideTheEnvelope(t *testing.T) {
	for body, overflow := range map[string]bool{
		`{"object":"error","message":"This model's maximum context length is 32768 tokens","type":"BadRequestError","code":400}`: true,
		`{"error":{"message":"maximum context length is 8192 tokens"}}`:                                                          true,
		`maximum context length exceeded`:                                                 true,
		`{"message":"maximum context length is 8192 tokens"}`:                             false,
		`{"error":{"message":"bad"},"object":"error","message":"maximum context length"}`: false,
		`{"object":"error","message":"temperature must be at most 1.5"}`:                  false,
	} {
		got := classify(switchyard.FormatOpenAIChat, 400, []byte(body), "")
		if got.fallback != overflow || (got.Code == "context_length_exceeded") != overflow {
			t.Errorf("%s: fallback %v, code %q", body, got.fallback, got.Code)
		}
	}
}

func TestClassifyKeepsNonEnvelopeMessages(t *testing.T) {
	for body, want := range map[string]string{
		`{"object":"error","message":"Extra inputs are not permitted","type":"invalid_request_message_error","param":null,"code":null}`: "Extra inputs are not permitted",
		`{"object":"error","message":{"detail":[{"loc":["body","x"]}]},"code":null}`:                                                    `{"detail":[{"loc":["body","x"]}]}`,
		`{"detail":"Model not found"}`:                                  "Model not found",
		`{"error":"bad model"}`:                                         "bad model",
		`{"error":{"message":"from the envelope"},"message":"ignored"}`: "from the envelope",
		`{"detail":null}`:                                               "Unprocessable Entity",
		`not json`:                                                      "Unprocessable Entity",
	} {
		if got := classify(switchyard.FormatOpenAIChat, 422, []byte(body), ""); got == nil || got.Message != want {
			t.Errorf("%s: message %v, want %q", body, got, want)
		}
	}
	long := `{"message":"` + strings.Repeat("é", 600) + `"}`
	if got := classify(switchyard.FormatOpenAIChat, 422, []byte(long), ""); !utf8.ValidString(got.Message) || len(got.Message) > 1004 {
		t.Errorf("long message was not truncated cleanly: %d bytes", len(got.Message))
	}
}

func TestRetryAfter(t *testing.T) {
	future := time.Now().Add(20 * time.Second).UTC().Format(http.TimeFormat)
	if delay := retryDelay(0, future); delay < 18*time.Second || delay > 20*time.Second {
		t.Fatalf("HTTP date delay %s", delay)
	}
	for _, tc := range []struct {
		input string
		want  time.Duration
	}{
		{"2", 2 * time.Second}, {"400", time.Minute}, {"invalid", 250 * time.Millisecond},
		{time.Now().Add(-time.Hour).UTC().Format(http.TimeFormat), 0},
		{time.Now().Add(time.Hour).UTC().Format(http.TimeFormat), time.Minute},
	} {
		if got := retryDelay(0, tc.input); got != tc.want {
			t.Errorf("retry delay %s, want %s", got, tc.want)
		}
	}
	if got := retryDelay(8, ""); got != 2*time.Second {
		t.Errorf("backoff cap %s", got)
	}
}

func TestCandidateRewriteRetryAndDeadline(t *testing.T) {
	for _, mode := range []string{"rewrite with no retries", "ordinary retry", "deadline during retry after"} {
		t.Run(mode, func(t *testing.T) {
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				if mode == "rewrite with no retries" && body["chat_template_kwargs"] != nil {
					w.WriteHeader(400)
					io.WriteString(w, `{"error":{"message":"unknown field chat_template_kwargs"}}`)
					return
				}
				if mode != "rewrite with no retries" && body["fixture_retry"] == nil {
					w.Header().Set("Retry-After", "0")
					if mode == "deadline during retry after" {
						w.Header().Set("Retry-After", "20")
					}
					w.WriteHeader(429)
					return
				}
				io.WriteString(w, "{}")
			}))
			defer provider.Close()
			c := fixtureClient(t, switchyard.FormatOpenAIChat, provider.URL)
			retries, timeout := 1, 5000
			if mode == "rewrite with no retries" {
				retries = 0
			}
			if mode == "deadline during retry after" {
				timeout = 150
			}
			c.spec.MaxRetries, c.spec.TimeoutMS = &retries, &timeout
			body := map[string]any{"chat_template_kwargs": map[string]any{"enable_thinking": false}}
			var batch usage.Batch
			start := time.Now()
			rejected := executeCandidate(t.Context(), c, "", "chat/completions", body,
				func() *usage.Attempt { return batch.Dispatch("t", "m", "answer", "") },
				func(resp *http.Response, _ *usage.Attempt) *Failure {
					raw, _ := readProviderBody(resp)
					if mode == "ordinary retry" {
						body["fixture_retry"] = true
					}
					return classify(c.spec.Format, resp.StatusCode, raw, resp.Header.Get("Retry-After"))
				})
			attempts := batch.Freeze(false)
			if mode == "deadline during retry after" {
				if rejected == nil || len(attempts) != 1 || attempts[0].Status != 429 || time.Since(start) < 100*time.Millisecond {
					t.Fatal("deadline bypassed the backoff or allowed another dispatch")
				}
			} else if rejected != nil || len(attempts) != 2 || attempts[1].Status != 200 || attempts[1].RetryRecovered != (mode == "ordinary retry") {
				t.Fatalf("expected successful retry after first rejection, got %d attempts", len(attempts))
			}
		})
	}
}
