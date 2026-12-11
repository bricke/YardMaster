package metrics

import (
	"context"
	"sync"
	"time"

	"yardmaster/internal/usage"
)

// Sampler keeps one hour of in-process counters in five-second intervals.
type Sampler struct {
	mu      sync.Mutex
	active  Point
	points  []Point
	routed  int
	targets map[string]Target
}

type Target struct {
	Attempts int `json:"attempts"`
	Failures int `json:"failures"`
	Served   int `json:"served"`
}

func NewSampler() *Sampler { return &Sampler{targets: make(map[string]Target)} }

func (s *Sampler) Observe(status int, duration time.Duration, batch *usage.Batch, attempts []usage.Attempt) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.active.Requests++
	if status >= 400 {
		s.active.Errors++
	}
	s.active.LatencyMS += float64(duration) / float64(time.Millisecond)
	if batch != nil && batch.Routed {
		s.routed++
		s.active.RoutingOverheadMS += float64(batch.RoutingTime) / float64(time.Millisecond)
		if batch.FailOpen {
			s.active.ClassifierFailOpen++
		}
	}
	if s.recordAttempts(attempts) && status < 400 {
		s.active.RetryRecovered++
	}
}

func (s *Sampler) ObserveAttempts(attempts []usage.Attempt) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recordAttempts(attempts)
}

func (s *Sampler) recordAttempts(attempts []usage.Attempt) bool {
	add := func(total *float64, value *int64) {
		if value != nil {
			*total += float64(*value)
		}
	}
	failed := false
	for _, attempt := range attempts {
		target := s.targets[attempt.Target]
		target.Attempts++
		if attempt.Outcome != "success" && attempt.Outcome != "incomplete" {
			target.Failures++
			s.active.UpstreamFailures++
			failed = true
		}
		if attempt.Served {
			target.Served++
		}
		add(&s.active.PromptTokens, attempt.Tokens.Prompt)
		add(&s.active.CachedTokens, attempt.Tokens.Cached)
		add(&s.active.CompletionTokens, attempt.Tokens.Completion)
		s.targets[attempt.Target] = target
	}
	return failed
}

func (s *Sampler) Targets() map[string]Target {
	results := make(map[string]Target)
	if s == nil {
		return results
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for name, value := range s.targets {
		results[name] = value
	}
	return results
}

func (s *Sampler) Run(ctx context.Context) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case at := <-ticker.C:
			s.sample(at)
		}
	}
}

func (s *Sampler) sample(at time.Time) {
	s.mu.Lock()
	point := s.active
	point.T = at.Unix()
	if point.Requests != 0 {
		point.LatencyMS /= point.Requests
	}
	if s.routed > 0 {
		point.RoutingOverheadMS /= float64(s.routed)
	}
	s.points = append(s.points, point)
	if len(s.points) > keep {
		s.points = s.points[1:]
	}
	s.active = Point{}
	s.routed = 0
	s.mu.Unlock()
}

func (s *Sampler) Points() []Point {
	if s == nil {
		return []Point{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Point{}, s.points...)
}
