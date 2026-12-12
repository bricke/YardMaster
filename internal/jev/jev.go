// Package jev adapts a capability judge request to the TypeSafe evaluation API.
package jev

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// DefaultUpstream is TypeSafe's evaluation endpoint.
const DefaultUpstream = "https://api.typesafe.ai/v1/systemone"

// The judge's response_format names the verdict schema, which tells the judge modes apart.
const capabilitySchema = "CapabilityClassifierDecision"

// Appended by Switchyard after a windowed conversation (llm_class.rs); it's an instruction
// to the judge, not the task.
const trailingInstruction = "Route the conversation above. Output ONLY the routing JSON object, nothing else."

// Jev's context is 32k tokens for the state plus the longest question. Each message is
// kept to this many characters, head and tail, which stays well inside it for text and
// code. A request Jev still finds too long is retried once with half.
const maxMessageChars = 30000

type Adapter struct {
	upstream string
	client   *http.Client
}

// New returns an adapter that calls Jev at upstream (DefaultUpstream in production).
func New(upstream string) *Adapter {
	return &Adapter{upstream: upstream, client: &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

type chatRequest struct {
	Model          string        `json:"model"`
	Messages       []chatMessage `json:"messages"`
	ResponseFormat *struct {
		Type       string `json:"type"`
		JSONSchema *struct {
			Name string `json:"name"`
		} `json:"json_schema"`
	} `json:"response_format"`
}

type chatMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

// text is a message's text: a plain string, or the text parts of a content array.
func (m chatMessage) text() string {
	var s string
	if json.Unmarshal(m.Content, &s) == nil {
		return s
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(m.Content, &parts) != nil {
		return ""
	}
	var b strings.Builder
	for _, p := range parts {
		if p.Type == "text" && p.Text != "" {
			if b.Len() > 0 {
				b.WriteString("\n")
			}
			b.WriteString(p.Text)
		}
	}
	return b.String()
}

// isCapabilityJudge reports whether req is the capability classifier's judge call. With
// the JSON Schema response format (Switchyard's default) the schema name says so; with
// json_object, the capability prompt does.
func isCapabilityJudge(req *chatRequest, system string) bool {
	if rf := req.ResponseFormat; rf != nil && rf.JSONSchema != nil {
		return rf.JSONSchema.Name == capabilitySchema
	}
	return strings.Contains(system, "p_solve") && strings.Contains(system, "capability card")
}

// ---- the capability card ----

type rule struct {
	ID, Boundary, Text string
}

var cardLine = regexp.MustCompile(`(?m)^- ((?:SUP|UNC|LIM)-\d+) \[(supported|uncertain|unsupported)\]: (.+)$`)

// defaultCard is Switchyard v0.3.0's packaged capability card
// (crates/libsy/src/prompts/capability-classifier/prompt.md, Apache-2.0), used when the
// prompt has no card YardMaster can read.
var defaultCard = []rule{
	{"SUP-1", "supported", "Route to the Efficient model when the task provides a complete output contract and a deterministic local validator that covers the material requirements."},
	{"SUP-2", "supported", "Route to the Efficient model when all required inputs are available, the target environment can be inspected, and correctness can be verified end-to-end without inaccessible external state."},
	{"SUP-3", "supported", "Route to the Efficient model when mathematical behavior, interfaces, shapes, data types, tolerances, and performance requirements are explicit and exercised by a representative harness."},
	{"SUP-4", "supported", "Route to the Efficient model when the required mechanism is identified, the relevant search space is bounded, and the success condition is executable. Do not infer this rule merely from the task's technical domain."},
	{"SUP-5", "supported", "Route to the Efficient model when reconstruction or behavioral reproduction is constrained by an executable reference, parser, format specification, or checker strong enough to distinguish correct from merely plausible output."},
	{"UNC-1", "uncertain", "Treat the route as uncertain when multiple reasonable interpretations of preprocessing, representation, indexing, naming, or output placement would produce different results and neither the instructions nor a validator resolve the choice."},
	{"UNC-2", "uncertain", "Treat the route as uncertain when success requires finding every relevant item across heterogeneous inputs or environment state, but the task does not define the search boundary or provide a completeness check."},
	{"LIM-1", "unsupported", "Prefer the Capable model when correctness depends primarily on extracting precise information from noisy visual, temporal, or rendered media and no machine-checkable extraction or replay mechanism is available."},
	{"LIM-2", "unsupported", "Prefer the Capable model when success depends on reproducing undocumented reference behavior, hidden intermediate state, or an unknown configuration, and small deviations fail despite satisfying the visible specification."},
}

// The Choice's no-match option: Switchyard's "none", with boundary "unmatched".
const noRule = "none"

// card reads the capability rules from the judge's system prompt, so an admin's own
// prompt (the classifier's prompt override) is honored.
func card(system string) []rule {
	var rules []rule
	for _, m := range cardLine.FindAllStringSubmatch(system, -1) {
		rules = append(rules, rule{m[1], m[2], strings.TrimSpace(m[3])})
	}
	if len(rules) == 0 {
		return defaultCard
	}
	return rules
}

// ---- the Jev request ----

type jevRequest struct {
	Model     string         `json:"model"`
	State     map[string]any `json:"state"`
	Questions map[string]any `json:"questions"`
}

type jevResponse struct {
	Model   string `json:"model"`
	Answers struct {
		Success struct {
			Noul *float64 `json:"noul"`
		} `json:"success"`
		Rule struct {
			Choice string `json:"choice"`
		} `json:"rule"`
	} `json:"answers"`
	Usage struct {
		InputTokens *int `json:"input_tokens"`
	} `json:"usage"`
}

// state is what Jev judges: the opening task and, when there is one, the latest user
// follow-up, as Switchyard's judge sees them. Assistant turns and tool results are left
// out: Jev is at its best without irrelevant detail.
func state(messages []chatMessage, limit int) (map[string]any, bool) {
	var user []string
	for _, m := range messages {
		if m.Role != "user" {
			continue
		}
		if t := strings.TrimSpace(m.text()); t != "" && t != trailingInstruction {
			user = append(user, t)
		}
	}
	if len(user) == 0 {
		return nil, false
	}
	s := map[string]any{"opening_task": clip(user[0], limit)}
	if last := user[len(user)-1]; len(user) > 1 && last != user[0] {
		s["latest_user_message"] = clip(last, limit)
	}
	return s, true
}

// clip keeps the head and tail of long text, where tasks state what they want.
func clip(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	head, tail := limit*2/3, limit/3
	for head > 0 && !isRuneStart(s[head]) {
		head--
	}
	cut := len(s) - tail
	for cut < len(s) && !isRuneStart(s[cut]) {
		cut++
	}
	return s[:head] + "\n[… trimmed …]\n" + s[cut:]
}

func isRuneStart(b byte) bool { return b&0xC0 != 0x80 }

func questions(rules []rule) map[string]any {
	options := map[string]any{}
	for _, r := range rules {
		options[r.ID] = r.Text
	}
	options[noRule] = "None of the rules above describes the hardest requirement of the task."
	return map[string]any{
		"success": map[string]any{
			"type": "noul",
			"instructions": map[string]any{
				"question": "Will the efficient model complete the whole task in `opening_task` (and `latest_user_message`, if present) correctly on one fresh run? " +
					"The efficient model is a smaller, cheaper model than the capable one.",
			},
			"criteria": map[string]any{
				"true":  "Success: the efficient model completes the whole task correctly, as a final verifier would judge it. Typical of routine requests: lookups, simple code, formatting, translation, short writing, bounded well-specified changes.",
				"false": "Failure: any other outcome. Typical of deep multi-step reasoning, proofs, system design, subtle debugging, concurrency, security analysis and large refactors, where a smaller model is likely to be wrong or shallow.",
			},
		},
		"rule": map[string]any{
			"type":         "choice",
			"instructions": "Which rule best describes the hardest material requirement for completing the task in `opening_task` (and `latest_user_message`, if present)?",
			"criteria":     options,
		},
	}
}

// ---- handling ----

type invalidJudge string

func (e invalidJudge) Error() string { return string(e) }

// Judge evaluates a buffered Chat-format classifier request in process.
func (a *Adapter) Judge(ctx context.Context, key, model string, body []byte, dispatch func() func(status int, tokens *int, outcome string)) (json.RawMessage, error) {
	if strings.TrimSpace(key) == "" {
		return nil, invalidJudge("Jev requires an API key")
	}
	var req chatRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, invalidJudge("invalid judge request")
	}
	req.Model = model
	content, tokens, err := a.judge(ctx, key, &req, dispatch)
	if err != nil {
		return nil, err
	}
	return json.Marshal(completion(modelOr(model), content, tokens))
}

func (a *Adapter) judge(ctx context.Context, key string, req *chatRequest, dispatch func() func(status int, tokens *int, outcome string)) (string, *int, error) {
	var system strings.Builder
	for _, m := range req.Messages {
		if m.Role == "system" || m.Role == "developer" {
			system.WriteString(m.text())
			system.WriteString("\n")
		}
	}
	if !isCapabilityJudge(req, system.String()) {
		return "", nil, invalidJudge("Jev can only judge a classifier route in capability mode")
	}
	rules := card(system.String())

	for limit := maxMessageChars; ; limit /= 2 {
		st, ok := state(req.Messages, limit)
		if !ok {
			return "", nil, invalidJudge("the judge request has no user message to judge")
		}
		var observe func(status int, tokens *int, outcome string)
		if dispatch != nil {
			observe = dispatch()
		}
		result, err := a.ask(ctx, key, jevRequest{Model: modelOr(req.Model), State: st, Questions: questions(rules)})
		var ue *UpstreamError
		if err != nil {
			if errors.As(err, &ue) {
				if observe != nil {
					observe(ue.Status, nil, "provider_error")
				}
				if limit == maxMessageChars && ue.Status == http.StatusBadRequest && strings.Contains(ue.body, "max_tokens_exceeded") {
					continue
				}
			} else if observe != nil {
				var invalid invalidJudge
				if errors.As(err, &invalid) {
					observe(http.StatusOK, nil, "protocol_error")
				} else {
					observe(0, nil, "transport_error")
				}
			}
			return "", nil, err
		}
		verdict, err := toVerdict(result, rules)
		if err != nil {
			if observe != nil {
				observe(http.StatusOK, result.Usage.InputTokens, "protocol_error")
			}
			return "", nil, invalidJudge("Jev's answer was incomplete")
		}
		if observe != nil {
			observe(http.StatusOK, result.Usage.InputTokens, "success")
		}
		content, _ := json.Marshal(verdict)
		return string(content), result.Usage.InputTokens, nil
	}
}

func modelOr(m string) string {
	if m == "" {
		return "jev-latest"
	}
	return m
}

type verdict struct {
	Crux               string  `json:"crux"`
	PrimaryRule        string  `json:"primary_rule"`
	CapabilityBoundary string  `json:"capability_boundary"`
	PSolve             float64 `json:"p_solve"`
}

func toVerdict(out *jevResponse, rules []rule) (verdict, error) {
	p := out.Answers.Success.Noul
	if p == nil || math.IsNaN(*p) {
		return verdict{}, errors.New("no success probability")
	}
	v := verdict{PrimaryRule: noRule, CapabilityBoundary: "unmatched", PSolve: math.Round(min(max(*p, 0), 1)*100) / 100}
	for _, r := range rules {
		if r.ID == out.Answers.Rule.Choice {
			v.PrimaryRule, v.CapabilityBoundary = r.ID, r.Boundary
		}
	}
	// Jev writes no rationale; the crux names what decided, for Switchyard's logs.
	v.Crux = fmt.Sprintf("Jev: rule %s, success probability %.2f", v.PrimaryRule, v.PSolve)
	return v, nil
}

type UpstreamError struct {
	Status     int
	RetryAfter string
	body       string
}

func (e *UpstreamError) Error() string { return fmt.Sprintf("TypeSafe answered %d", e.Status) }

func (a *Adapter) ask(ctx context.Context, key string, jr jevRequest) (*jevResponse, error) {
	body, err := json.Marshal(jr)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.upstream, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		// The error body is TypeSafe's error code, never the state.
		return nil, &UpstreamError{Status: resp.StatusCode, body: string(data), RetryAfter: resp.Header.Get("Retry-After")}
	}
	var out jevResponse
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, invalidJudge("invalid JSON in Jev response")
	}
	return &out, nil
}

func completion(model, content string, inputTokens *int) map[string]any {
	result := map[string]any{
		"id": "chatcmpl-jev-" + randomID(), "object": "chat.completion", "created": time.Now().Unix(), "model": model,
		"choices": []any{map[string]any{
			"index": 0, "finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": content},
		}},
	}
	if inputTokens != nil {
		result["usage"] = map[string]int{"prompt_tokens": *inputTokens, "completion_tokens": 0, "total_tokens": *inputTokens}
	}
	return result
}

func randomID() string {
	b := make([]byte, 12)
	rand.Read(b)
	return hex.EncodeToString(b)
}
