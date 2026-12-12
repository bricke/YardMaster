package usage

import (
	"encoding/json"
	"sync"
	"time"
)

type Tokens struct {
	Prompt, Cached, CacheCreation, Completion, Reasoning *int64
}

type Attempt struct {
	Seq            int
	Target         string
	Model          string
	Purpose        string
	Tier           string
	Status         int
	Outcome        string
	Disposition    string
	RetryRecovered bool
	Served         bool
	Tokens         Tokens
	Usage          string
}

type Batch struct {
	mu          sync.Mutex
	attempts    []*Attempt
	served      *Attempt
	RoutingTime time.Duration
	Routed      bool
	FailOpen    bool
}

func (b *Batch) Dispatch(target, model, purpose, tier string) *Attempt {
	if b == nil {
		return &Attempt{}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	disposition := "not_applicable"
	if purpose == "judge" || purpose == "routing_answer" {
		disposition = "unknown"
	}
	attempt := &Attempt{Seq: len(b.attempts) + 1, Target: target, Model: model, Purpose: purpose,
		Tier: tier, Outcome: "unknown", Disposition: disposition, Usage: "unknown"}
	b.attempts = append(b.attempts, attempt)
	return attempt
}

func (b *Batch) Candidate(attempt *Attempt) {
	if b != nil {
		b.served = attempt
	}
}

// Freeze runs after provider calls and response delivery finish.
func (b *Batch) Freeze(delivered bool) []Attempt {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]Attempt, len(b.attempts))
	for i, attempt := range b.attempts {
		out[i] = *attempt
		out[i].Served = delivered && attempt == b.served
	}
	return out
}

func (a *Attempt) Observe(format string, raw []byte, final bool) {
	var event struct {
		Usage    map[string]json.RawMessage `json:"usage"`
		Message  json.RawMessage            `json:"message"`
		Response json.RawMessage            `json:"response"`
	}
	if json.Unmarshal(raw, &event) != nil {
		return
	}
	switch {
	case len(event.Response) != 0:
		a.Observe(format, event.Response, final)
	case len(event.Message) != 0 && event.Usage == nil:
		a.Observe(format, event.Message, final)
	case event.Usage != nil:
		a.mergeUsage(format, event.Usage)
		if final && a.Tokens.Prompt != nil && a.Tokens.Completion != nil {
			a.Usage = "final"
		} else if a.Usage != "final" {
			a.Usage = "partial"
		}
	}
}

func (a *Attempt) mergeUsage(format string, value map[string]json.RawMessage) {
	copyToken := func(dest **int64, object map[string]json.RawMessage, name string) {
		var token *int64
		if json.Unmarshal(object[name], &token) == nil && token != nil && *token >= 0 {
			*dest = token
		}
	}
	var input, output map[string]json.RawMessage
	switch format {
	case "openai_chat":
		_ = json.Unmarshal(value["prompt_tokens_details"], &input)
		_ = json.Unmarshal(value["completion_tokens_details"], &output)
		copyToken(&a.Tokens.Prompt, value, "prompt_tokens")
		copyToken(&a.Tokens.Completion, value, "completion_tokens")
	case "openai_responses":
		_ = json.Unmarshal(value["input_tokens_details"], &input)
		_ = json.Unmarshal(value["output_tokens_details"], &output)
		copyToken(&a.Tokens.Prompt, value, "input_tokens")
		copyToken(&a.Tokens.Completion, value, "output_tokens")
	case "anthropic_messages":
		var fresh *int64
		copyToken(&fresh, value, "input_tokens")
		oldCached, oldCreation := quantity(a.Tokens.Cached), quantity(a.Tokens.CacheCreation)
		copyToken(&a.Tokens.Cached, value, "cache_read_input_tokens")
		copyToken(&a.Tokens.CacheCreation, value, "cache_creation_input_tokens")
		if fresh != nil {
			prompt := *fresh + quantity(a.Tokens.Cached) + quantity(a.Tokens.CacheCreation)
			a.Tokens.Prompt = &prompt
		} else if a.Tokens.Prompt != nil {
			prompt := *a.Tokens.Prompt - oldCached - oldCreation + quantity(a.Tokens.Cached) + quantity(a.Tokens.CacheCreation)
			a.Tokens.Prompt = &prompt
		}
		copyToken(&a.Tokens.Completion, value, "output_tokens")
		return
	}
	copyToken(&a.Tokens.Cached, input, "cached_tokens")
	copyToken(&a.Tokens.Reasoning, output, "reasoning_tokens")
}

func quantity(value *int64) int64 {
	if value == nil {
		return 0
	}
	return *value
}
