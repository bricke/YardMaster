package routing

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"time"

	switchyard "github.com/NVIDIA-NeMo/Switchyard/bindings/go"

	"yardmaster/internal/deploy"
	"yardmaster/internal/usage"
)

const maxProviderBody = 32 << 20

var errProviderBodyTooLarge = errors.New("provider body exceeded the limit")

type Failure struct {
	Status     int
	Code       string
	Message    string
	RetryAfter string
	retry      bool
	fallback   bool
	rewrite    bool
	policy     bool
}

func (e *Failure) Error() string { return e.Message }

func failure(status int, code, message string) *Failure {
	return &Failure{Status: status, Code: code, Message: message}
}

func upstreamFailure() *Failure {
	return &Failure{Status: http.StatusBadGateway, Code: "upstream_error",
		Message: "The model provider failed. Try again, or ask your admin to check the Router page.", fallback: true}
}

func endpoint(format string) string {
	switch format {
	case switchyard.FormatOpenAIChat:
		return "chat/completions"
	case switchyard.FormatOpenAIResponses:
		return "responses"
	default:
		return "v1/messages"
	}
}

func wireRequest(client client, target target, request json.RawMessage, purpose string, stream bool, operation string) (map[string]any, error) {
	if operation == "completion" {
		prompt := ""
		if purpose == "answer" || purpose == "routing_answer" {
			prompt = target.spec.SystemPrompt
		}
		prepared, err := prepareRequest(request, target.spec.Name, prompt)
		if err != nil {
			return nil, err
		}
		request = prepared
	}
	wire, err := switchyard.EncodeRequest(client.spec.Format, request, target.spec.ModelID)
	if err != nil {
		return nil, err
	}
	body, err := decodeObject(wire)
	if err != nil {
		return nil, err
	}
	body["model"] = target.spec.ModelID
	switch client.spec.Format {
	case switchyard.FormatOpenAIResponses:
		flattenNamespaces(body)
		if strings.HasSuffix(strings.TrimRight(client.url.Path, "/")+"/"+endpoint(client.spec.Format), "/backend-api/codex/responses") {
			if text, ok := body["input"].(string); ok {
				body["input"] = []any{map[string]any{"type": "message", "role": "user", "content": text}}
			}
		}
	case switchyard.FormatAnthropicMessages:
		cleanAnthropicBody(body)
	}
	for name, value := range target.extra {
		if _, present := body[name]; !present {
			body[name] = value
		}
	}
	if client.spec.Format == switchyard.FormatOpenAIResponses {
		model, ok := body["model"].(string)
		if !ok {
			model = target.spec.ModelID
		}
		normalizeResponsesReasoning(body, client.url, model)
	}
	if client.spec.Format == switchyard.FormatAnthropicMessages && strings.EqualFold(client.url.Hostname(), "inference-api.nvidia.com") {
		tools, _ := body["tools"].([]any)
		for _, value := range tools {
			tool, _ := value.(map[string]any)
			delete(tool, "strict")
		}
	}
	if operation != "completion" {
		delete(body, "stream")
		return body, nil
	}
	body["stream"] = stream
	if effort := target.spec.ReasoningEffort; effort != "" {
		switch client.spec.Format {
		case switchyard.FormatOpenAIChat:
			body["reasoning_effort"] = effort
		case switchyard.FormatOpenAIResponses:
			reasoning, _ := body["reasoning"].(map[string]any)
			if reasoning == nil {
				reasoning = make(map[string]any)
			} else {
				reasoning = maps.Clone(reasoning)
			}
			reasoning["effort"] = effort
			body["reasoning"] = reasoning
		}
	}
	if client.spec.Format == switchyard.FormatOpenAIChat && stream {
		options, _ := body["stream_options"].(map[string]any)
		if _, present := options["include_usage"]; !present {
			if options == nil {
				options = make(map[string]any)
			} else {
				options = maps.Clone(options)
			}
			options["include_usage"] = true
			body["stream_options"] = options
		}
	}
	return body, nil
}

func send(ctx context.Context, client client, key, path string, body map[string]any) (*http.Response, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	base := *client.url
	if strings.HasSuffix(strings.TrimRight(base.Path, "/"), "/v1") {
		path = strings.TrimPrefix(path, "v1/")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base.JoinPath(path).String(), bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if client.spec.Format == switchyard.FormatAnthropicMessages {
		req.Header.Set("anthropic-version", "2023-06-01")
	}
	if client.spec.Auth == deploy.AuthKey {
		if client.spec.Format == switchyard.FormatAnthropicMessages {
			req.Header.Set("X-Api-Key", key)
		} else {
			req.Header.Set("Authorization", "Bearer "+key)
		}
	}
	return client.http.Do(req)
}

func readProviderBody(resp *http.Response) ([]byte, error) {
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxProviderBody+1))
	if len(body) > maxProviderBody {
		return nil, errProviderBodyTooLarge
	}
	return body, err
}

func classify(format string, status int, body []byte, retryAfter string) *Failure {
	var envelope struct {
		Error struct {
			Type    string `json:"type"`
			Code    string `json:"code"`
			Message string `json:"message"`
			Param   string `json:"param"`
		} `json:"error"`
	}
	_ = json.Unmarshal(body, &envelope)
	kind := envelope.Error.Type + " " + envelope.Error.Code
	if status >= 200 && status < 300 && strings.TrimSpace(kind) == "" && envelope.Error.Message == "" {
		return nil
	}
	err := upstreamFailure()
	err.policy = envelope.Error.Code == "content_policy_violation"
	overflow := strings.Contains(kind, "context_length") || strings.Contains(kind, "context_overflow") ||
		(status == 400 && contextOverflow(format, kind, overflowText(body)))
	switch {
	case overflow:
		err.fallback = true
	case status == http.StatusTooManyRequests || status == http.StatusRequestTimeout || status >= 500:
		err.retry = !attachmentRejected(status, envelope.Error.Message, body, err.policy)
	case status == http.StatusForbidden || (status == http.StatusBadRequest && err.policy):
		err.fallback = true
	case status >= 300:
		err.fallback = false
	}
	if status >= 400 && status < 500 {
		err.Status = status
		err.Code = envelope.Error.Code
		if overflow {
			err.Code = "context_length_exceeded"
		} else if err.Code == "" {
			err.Code = "invalid_request_error"
		}
		err.Message = http.StatusText(status)
		if envelope.Error.Message != "" {
			err.Message = envelope.Error.Message
		} else if message := topLevelMessage(body); message != "" {
			err.Message = message
		}
	}
	if status == 400 || status == 422 {
		message := strings.ToLower(envelope.Error.Message)
		if !json.Valid(body) {
			message = strings.ToLower(string(body))
		}
		if envelope.Error.Param == "chat_template_kwargs" || strings.Contains(message, "chat_template_kwargs") {
			err.rewrite = envelope.Error.Code == "unknown_parameter" || envelope.Error.Code == "unsupported_parameter"
			for _, phrase := range []string{"unrecognized request argument", "unknown parameter", "unsupported parameter",
				"unexpected keyword argument", "unknown field", "unsupported field", "extra inputs are not permitted"} {
				err.rewrite = err.rewrite || strings.Contains(message, phrase)
			}
		}
	}
	err.RetryAfter = retryAfter
	return err
}

// overflowText returns the message Switchyard's is_overflow_body checks for overflow
// phrases: error.message, the top-level message of an "object":"error" body, or the
// raw text of a body that isn't JSON.
func overflowText(body []byte) string {
	if !json.Valid(body) {
		return string(body)
	}
	var value map[string]json.RawMessage
	if json.Unmarshal(body, &value) != nil {
		return ""
	}
	if raw, ok := value["error"]; ok {
		value = nil
		_ = json.Unmarshal(raw, &value)
	} else {
		var object string
		if json.Unmarshal(value["object"], &object) != nil || object != "error" {
			return ""
		}
	}
	var message string
	_ = json.Unmarshal(value["message"], &message)
	return message
}

// topLevelMessage reads the reason from error bodies that don't use the OpenAI
// envelope: Mistral's top-level message, FastAPI's detail, or a bare error string.
func topLevelMessage(body []byte) string {
	var fields map[string]json.RawMessage
	if json.Unmarshal(body, &fields) != nil {
		return ""
	}
	for _, name := range []string{"message", "detail", "error"} {
		raw := fields[name]
		var text string
		if json.Unmarshal(raw, &text) == nil {
			text = strings.TrimSpace(text)
		} else if len(raw) != 0 && string(raw) != "null" && name != "error" {
			text = string(raw)
		}
		if text != "" {
			if len(text) > 1000 {
				text = strings.ToValidUTF8(text[:1000], "") + "…"
			}
			return text
		}
	}
	return ""
}

func contextOverflow(format, kind, message string) bool {
	if strings.Contains(kind, "exceed_context_size_error") {
		return true
	}
	phrases := []string{"maximum context length", "context length exceeded", "context window", "context length is only",
		"please reduce the length of the input", "exceeds the maximum allowed input length", "exceeds the maximum allowed length",
		"exceeds the available context size", "is longer than the model's context length", "larger than the max context size"}
	if format == switchyard.FormatAnthropicMessages {
		phrases = []string{"prompt is too long", "maximum number of tokens", "context window", "context length"}
	}
	message = strings.ToLower(message)
	for _, phrase := range phrases {
		if strings.Contains(message, phrase) {
			return true
		}
	}
	return false
}

func attachmentRejected(status int, message string, body []byte, policy bool) bool {
	if policy || (status != 400 && status != 422 && status != 500) {
		return false
	}
	if message == "" {
		message = string(body)
	}
	message = strings.ToLower(message)
	for _, phrase := range []string{"unsupported content[].type", "image input is not supported", "does not support image input",
		"failed to load image or audio file", "cannot make get request", "failed to download file", "invalid image",
		"does not represent a valid image", "unsupported image format", "unsupported file format"} {
		if strings.Contains(message, phrase) {
			return true
		}
	}
	return false
}

func (e *Failure) allowsFallback(hasFallbackRequest bool) bool {
	return e.fallback && (!e.policy || !hasFallbackRequest)
}

func retryDelay(retry int, value string) time.Duration {
	if value != "" {
		if seconds, err := strconv.ParseUint(value, 10, 64); err == nil {
			return time.Duration(min(seconds, 60)) * time.Second
		}
		if at, err := http.ParseTime(value); err == nil {
			return min(max(0, time.Until(at)), time.Minute)
		}
	}
	return min(250*time.Millisecond<<retry, 2*time.Second)
}

func executeCandidate(
	ctx context.Context, client client, key, path string, body map[string]any,
	dispatch func() *usage.Attempt, consume func(*http.Response, *usage.Attempt) *Failure,
) *Failure {
	return withRetries(ctx, client, func(ctx context.Context, retried bool) *Failure {
		for ctx.Err() == nil {
			attempt := dispatch()
			resp, err := send(ctx, client, key, path, body)
			var rejected *Failure
			if err != nil {
				rejected = upstreamFailure()
				rejected.retry = true
				attempt.Outcome = "transport_error"
				if errors.Is(ctx.Err(), context.DeadlineExceeded) {
					attempt.Outcome = "deadline"
				} else if ctx.Err() != nil {
					attempt.Outcome = "cancelled"
				}
			} else {
				attempt.Status = resp.StatusCode
				rejected = consume(resp, attempt)
				if attempt.Outcome == "unknown" || attempt.Outcome == "" {
					if rejected == nil {
						attempt.Outcome = "success"
					} else {
						attempt.Outcome = "provider_error"
					}
				}
			}
			if rejected != nil && rejected.rewrite && client.spec.Format == switchyard.FormatOpenAIChat {
				template, _ := body["chat_template_kwargs"].(map[string]any)
				if len(template) == 1 && template["enable_thinking"] == false {
					delete(body, "chat_template_kwargs")
					continue
				}
			}
			if rejected == nil {
				attempt.RetryRecovered = retried
			}
			return rejected
		}
		return upstreamFailure()
	})
}

func withRetries(ctx context.Context, client client, call func(context.Context, bool) *Failure) *Failure {
	if client.spec.TimeoutMS != nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(*client.spec.TimeoutMS)*time.Millisecond)
		defer cancel()
	}
	budget := 2
	if client.spec.MaxRetries != nil {
		budget = *client.spec.MaxRetries
	}
	for retries := 0; ; {
		if ctx.Err() != nil {
			return upstreamFailure()
		}
		rejected := call(ctx, retries > 0)
		if rejected == nil || !rejected.retry || retries >= budget {
			return rejected
		}
		timer := time.NewTimer(retryDelay(retries, rejected.RetryAfter))
		select {
		case <-ctx.Done():
			timer.Stop()
			return upstreamFailure()
		case <-timer.C:
		}
		retries++
	}
}

func redact(result *Failure, key string) *Failure {
	if result != nil && key != "" {
		result.Code = strings.ReplaceAll(result.Code, key, "[redacted]")
		result.Message = strings.ReplaceAll(result.Message, key, "[redacted]")
	}
	return result
}
