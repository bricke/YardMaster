package routing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	switchyard "github.com/NVIDIA-NeMo/Switchyard/bindings/go"

	"yardmaster/internal/jev"
	"yardmaster/internal/usage"
)

// Invocation contains only the caller input the router needs.
type Invocation struct {
	Path     string
	Body     []byte
	Metadata switchyard.RequestMetadata
	Decide   bool
	Stream   http.ResponseWriter
	Batch    *usage.Batch
}

// ModelInfo is one /v1/models entry, in the shape switchyard-server returned.
type ModelInfo struct {
	ID            string `json:"id"`
	CanonicalSlug string `json:"canonical_slug"`
	Name          string `json:"name"`
	DisplayName   string `json:"display_name"`
	Object        string `json:"object"`
	Type          string `json:"type"`
	Created       int64  `json:"created"`
	OwnedBy       string `json:"owned_by"`
	ContextLength *int   `json:"context_length,omitempty"`
}

func (r *Registry) Models() ([]ModelInfo, *Failure) {
	model, _, ready := r.Deployment()
	if !ready {
		return nil, notConfigured()
	}
	models := make([]ModelInfo, 0, len(model.Routes))
	for _, route := range model.Routes {
		models = append(models, ModelInfo{ID: route.ID, CanonicalSlug: route.ID, Name: route.ID, DisplayName: route.ID,
			Object: "model", Type: "model", OwnedBy: "yardmaster", ContextLength: route.ContextWindow})
	}
	slices.SortFunc(models, func(a, b ModelInfo) int { return strings.Compare(a.ID, b.ID) })
	return models, nil
}

func notConfigured() *Failure {
	return failure(http.StatusServiceUnavailable, "not_configured", "Configure the router before sending requests.")
}

func invalidInput(message string) *Failure {
	return failure(http.StatusBadRequest, "invalid_request_error", message)
}

func inputFormat(path string) (format, operation string) {
	switch path {
	case "/v1/responses":
		return switchyard.FormatOpenAIResponses, "completion"
	case "/v1/responses/input_tokens":
		return switchyard.FormatOpenAIResponses, "responses/input_tokens"
	case "/v1/responses/compact":
		return switchyard.FormatOpenAIResponses, "responses/compact"
	case "/v1/messages":
		return switchyard.FormatAnthropicMessages, "completion"
	case "/v1/messages/count_tokens":
		return switchyard.FormatAnthropicMessages, "v1/messages/count_tokens"
	default:
		return switchyard.FormatOpenAIChat, "completion"
	}
}

func continuation(body map[string]json.RawMessage) bool {
	for _, name := range []string{"previous_response_id", "conversation"} {
		if value := body[name]; len(value) > 0 && string(value) != "null" {
			return true
		}
	}
	return false
}

func (r *Registry) Invoke(ctx context.Context, input Invocation) (json.RawMessage, *Failure) {
	format, operation := inputFormat(input.Path)
	var body map[string]json.RawMessage
	if err := json.Unmarshal(input.Body, &body); err != nil || body == nil {
		return nil, invalidInput("Request body must be a JSON object.")
	}
	var model string
	if err := json.Unmarshal(body["model"], &model); err != nil || strings.TrimSpace(model) == "" {
		return nil, invalidInput("Request body must include a non-empty string model.")
	}
	var metadata map[string]json.RawMessage
	if json.Unmarshal(body["metadata"], &metadata) == nil && metadata != nil {
		delete(metadata, "_switchyard_translation")
		body["metadata"], _ = json.Marshal(metadata)
	}
	raw, _ := json.Marshal(body)
	request, err := switchyard.DecodeRequest(format, raw)
	if err != nil {
		return nil, invalidInput("Request body could not be decoded for this endpoint.")
	}
	var normalized struct {
		Extensions json.RawMessage `json:"extensions"`
	}
	if err := json.Unmarshal(request, &normalized); err != nil {
		return nil, failure(http.StatusInternalServerError, "router_error", "Could not read the normalized request.")
	}

	leaseCtx, set, keys, release, err := r.acquire(ctx)
	if err != nil {
		return nil, notConfigured()
	}
	defer release()
	if format == switchyard.FormatOpenAIResponses {
		var extensions map[string]json.RawMessage
		_ = json.Unmarshal(normalized.Extensions, &extensions)
		if continuation(body) || continuation(extensions) {
			return nil, invalidInput("YardMaster does not support OpenAI Responses continuation state yet; send the full input instead.")
		}
	}
	route := set.routes[model]
	if route == nil {
		return nil, failure(http.StatusNotFound, "not_found", "No route registered for model "+model)
	}
	if operation != "completion" {
		for _, name := range route.models["any"] {
			if set.clients[set.targets[name].spec.Client].spec.Format == format {
				return set.callBuffered(leaseCtx, keys, name, operation, "auxiliary", route.tier(name), input.Batch, request)
			}
		}
		code := "responses_auxiliary_unsupported"
		if format == switchyard.FormatAnthropicMessages {
			code = "count_tokens_unsupported"
		}
		return nil, failure(http.StatusBadRequest, code, "No compatible provider is configured for this operation.")
	}
	var stream bool
	_ = json.Unmarshal(body["stream"], &stream)
	if stream && input.Stream == nil && !input.Decide {
		return nil, invalidInput("Streaming requires a downstream response writer.")
	}
	outcome, err := set.run(leaseCtx, route, keys, request, input.Metadata, input.Batch)
	if err != nil {
		var typed *Failure
		if errors.As(err, &typed) {
			return nil, typed
		}
		return nil, upstreamFailure()
	}
	if input.Decide {
		data, err := json.Marshal(struct {
			Candidates []string        `json:"selected_model_ids"`
			Metadata   json.RawMessage `json:"metadata,omitempty"`
		}{outcome.SelectedModelIDs, outcome.Metadata})
		if err != nil {
			return nil, failure(http.StatusInternalServerError, "router_error", "Could not encode the routing decision.")
		}
		return data, nil
	}
	if outcome.Response != nil {
		if stream {
			return nil, failure(http.StatusInternalServerError, "routing_produced_buffered_answer", "The router produced a buffered answer for route "+model+".")
		}
		return encodeResponse(format, *outcome.Response, normalized.Extensions)
	}

	last := upstreamFailure()
	down := &eventStream{writer: input.Stream, format: format}
	for i, name := range outcome.SelectedModelIDs {
		prepared, ok := outcome.CandidateRequests[name]
		if !ok {
			prepared = outcome.Request
			if i > 0 && outcome.FallbackRequest != nil {
				prepared = *outcome.FallbackRequest
			}
		}
		if stream {
			rejected := set.callStream(leaseCtx, keys, name, route.tier(name), input.Batch, prepared, normalized.Extensions, down)
			if down.committed || rejected == nil {
				return nil, rejected
			}
			last = rejected
			if !last.allowsFallback(outcome.FallbackRequest != nil) || leaseCtx.Err() != nil {
				break
			}
			continue
		}
		answer, rejected := set.callBuffered(leaseCtx, keys, name, operation, "answer", route.tier(name), input.Batch, prepared)
		if rejected == nil {
			return encodeResponse(format, answer, normalized.Extensions)
		}
		last = rejected
		if !last.allowsFallback(outcome.FallbackRequest != nil) || leaseCtx.Err() != nil {
			break
		}
	}
	return nil, last
}

func encodeResponse(format string, answer, extensions json.RawMessage) (json.RawMessage, *Failure) {
	wire, err := switchyard.EncodeResponse(format, answer, extensions)
	if err != nil {
		return nil, failure(http.StatusInternalServerError, "router_error", "Could not encode the provider response.")
	}
	return wire, nil
}

func (s *routerSet) callBuffered(ctx context.Context, keys keySnapshot, name, operation, purpose, tier string, batch *usage.Batch, request json.RawMessage) (json.RawMessage, *Failure) {
	target, ok := s.targets[name]
	if !ok {
		return nil, failure(http.StatusInternalServerError, "router_error", "The router selected an unknown target.")
	}
	client := s.clients[target.spec.Client]
	if client.spec.Format == "jev" {
		if purpose != "judge" {
			return nil, failure(http.StatusInternalServerError, "router_error", "Jev can only be used as a judge.")
		}
		wire, err := switchyard.EncodeRequest(switchyard.FormatOpenAIChat, request, target.spec.ModelID)
		if err != nil {
			return nil, failure(http.StatusInternalServerError, "router_error", "Could not prepare the Jev request.")
		}
		var answer json.RawMessage
		rejected := withRetries(ctx, client, func(ctx context.Context, retried bool) *Failure {
			var last *usage.Attempt
			raw, err := s.jev.Judge(ctx, keys[client.spec.KeyEnv], target.spec.ModelID, wire, func() func(int, *int, string) {
				last = batch.Dispatch(name, target.spec.ModelID, purpose, tier)
				return func(status int, tokens *int, outcome string) {
					last.Status, last.Outcome = status, outcome
					if tokens != nil {
						prompt, completion := int64(*tokens), int64(0)
						last.Tokens = usage.Tokens{Prompt: &prompt, Completion: &completion}
						last.Usage = "final"
					}
				}
			})
			if err != nil {
				var upstream *jev.UpstreamError
				if errors.As(err, &upstream) {
					if rejected := classify(client.spec.Format, upstream.Status, nil, upstream.RetryAfter); rejected != nil {
						return rejected
					}
					return upstreamFailure()
				}
				result := upstreamFailure()
				result.retry = last != nil && last.Outcome == "transport_error"
				return result
			}
			answer, err = switchyard.DecodeResponse(switchyard.FormatOpenAIChat, raw)
			if err != nil {
				last.Outcome = "protocol_error"
				return upstreamFailure()
			}
			last.RetryRecovered = retried
			return nil
		})
		return answer, rejected
	}
	body, err := wireRequest(client, target, request, purpose, false, operation)
	if err != nil {
		return nil, failure(http.StatusInternalServerError, "router_error", "Could not prepare the provider request.")
	}
	path := operation
	if operation == "completion" {
		path = endpoint(client.spec.Format)
	}
	key := keys[client.spec.KeyEnv]
	var answer json.RawMessage
	rejected := executeCandidate(ctx, client, key, path, body, func() *usage.Attempt {
		return batch.Dispatch(name, target.spec.ModelID, purpose, tier)
	}, func(resp *http.Response, attempt *usage.Attempt) *Failure {
		raw, err := readProviderBody(resp)
		if err != nil {
			result := upstreamFailure()
			result.retry = !errors.Is(err, errProviderBodyTooLarge)
			if result.retry {
				attempt.Outcome = "transport_error"
			} else {
				attempt.Outcome = "protocol_error"
			}
			return result
		}
		attempt.Observe(client.spec.Format, raw, true)
		if result := classify(client.spec.Format, resp.StatusCode, raw, resp.Header.Get("Retry-After")); result != nil {
			return redact(result, key)
		}
		if operation != "completion" {
			if !json.Valid(raw) {
				return upstreamFailure()
			}
			answer = raw
			batch.Candidate(attempt)
			return nil
		}
		answer, err = switchyard.DecodeResponse(client.spec.Format, raw)
		if err != nil {
			attempt.Outcome = "protocol_error"
			return upstreamFailure()
		}
		if purpose == "answer" {
			batch.Candidate(attempt)
		}
		return nil
	})
	return answer, rejected
}

func (s *routerSet) run(ctx context.Context, route *route, keys keySnapshot, request json.RawMessage, metadata switchyard.RequestMetadata, batch *usage.Batch) (switchyard.Outcome, error) {
	var admission sync.Mutex
	var active sync.WaitGroup
	type interval struct{ start, end time.Time }
	var callbacks []interval
	open := true
	start := time.Now()
	outcome, err := route.router.Route(ctx, switchyard.Input{
		Request: request, Models: route.models, SubagentModels: map[string][]string{},
		Metadata: &metadata,
	}, func(callback context.Context, work switchyard.Work) (switchyard.Reply, error) {
		admission.Lock()
		if !open {
			admission.Unlock()
			return switchyard.Reply{}, context.Canceled
		}
		active.Add(1)
		callbackStart := time.Now()
		admission.Unlock()
		defer func() {
			admission.Lock()
			callbacks = append(callbacks, interval{callbackStart, time.Now()})
			admission.Unlock()
			active.Done()
		}()
		if work.Type != "call_model" {
			return switchyard.Reply{}, switchyard.Abort(failure(http.StatusInternalServerError, "router_error", "Unexpected routing work."))
		}
		for _, name := range work.Models {
			answer, rejected := s.callBuffered(callback, keys, name, "completion", "judge", "", batch, work.Request)
			if rejected == nil {
				return switchyard.Reply{Response: answer, ServedModel: name}, nil
			}
			if !rejected.fallback || callback.Err() != nil {
				break
			}
		}
		return switchyard.Reply{}, fmt.Errorf("judge consultation failed")
	})
	end := time.Now()
	admission.Lock()
	open = false
	admission.Unlock()
	active.Wait()
	if batch != nil {
		slices.SortFunc(callbacks, func(a, b interval) int { return a.start.Compare(b.start) })
		overhead, last := end.Sub(start), start
		for _, callback := range callbacks {
			from := maxTime(callback.start, last)
			to := callback.end
			if to.After(end) {
				to = end
			}
			if to.After(from) {
				overhead -= to.Sub(from)
				last = to
			}
		}
		batch.Routed = true
		batch.RoutingTime = overhead
		var metadata struct {
			Evidence struct {
				Source string `json:"source"`
			} `json:"evidence"`
		}
		batch.FailOpen = err == nil && json.Unmarshal(outcome.Metadata, &metadata) == nil && metadata.Evidence.Source == "fail_open"
	}
	return outcome, err
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}
