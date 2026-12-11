package metrics

import (
	"testing"
	"time"

	"yardmaster/internal/usage"
)

func TestSamplerIntervals(t *testing.T) {
	s := NewSampler()
	now := time.Unix(100, 0)
	prompt, cached, completion := int64(9), int64(3), int64(2)
	s.Observe(200, 30*time.Millisecond, &usage.Batch{
		Routed: true, RoutingTime: 8 * time.Millisecond, FailOpen: true,
	}, []usage.Attempt{
		{Target: "model", Outcome: "provider_error"},
		{Target: "model", Outcome: "success", Served: true, Tokens: usage.Tokens{
			Prompt: &prompt, Cached: &cached, Completion: &completion,
		}},
	})
	s.Observe(502, 10*time.Millisecond, nil, []usage.Attempt{{Target: "judge", Outcome: "success", RetryRecovered: true}})
	s.ObserveAttempts([]usage.Attempt{{Target: "judge", Outcome: "success"}})
	s.sample(now)
	want := Point{T: 100, Requests: 2, Errors: 1, LatencyMS: 20, RoutingOverheadMS: 8,
		ClassifierFailOpen: 1, UpstreamFailures: 1, RetryRecovered: 1, PromptTokens: 9, CachedTokens: 3, CompletionTokens: 2}
	if got := s.Points(); len(got) != 1 || got[0] != want {
		t.Fatalf("incorrect first interval: %+v", got)
	}
	targets := s.Targets()
	if targets["model"] != (Target{Attempts: 2, Failures: 1, Served: 1}) || targets["judge"] != (Target{Attempts: 2}) {
		t.Fatalf("incorrect target counters: %+v", targets)
	}
	delete(targets, "judge")
	if s.Targets()["judge"].Attempts != 2 {
		t.Fatal("caller could modify target counters")
	}
	for i := range keep {
		s.sample(now.Add(time.Duration(i+1) * interval))
	}
	if got := s.Points(); len(got) != keep || got[0] != (Point{T: now.Add(interval).Unix()}) {
		t.Fatal("expired interval was not discarded or new interval reused counters")
	}
}
