// Package metrics records the gateway and provider activity behind the live charts.
package metrics

import "time"

const (
	interval = 5 * time.Second
	keep     = 720 // one hour of points
)

// Point is what happened during one sample interval.
type Point struct {
	T                int64   `json:"t"` // Unix seconds at the end of the interval
	Requests         float64 `json:"requests"`
	Errors           float64 `json:"errors"`
	PromptTokens     float64 `json:"prompt_tokens"`
	CompletionTokens float64 `json:"completion_tokens"`
	CachedTokens     float64 `json:"cached_tokens"`
	// Average full-turn latency and routing overhead of requests that finished in the
	// interval, in milliseconds; 0 when none did.
	LatencyMS          float64 `json:"latency_ms"`
	RoutingOverheadMS  float64 `json:"routing_overhead_ms"`
	UpstreamFailures   float64 `json:"upstream_failures"`
	RetryRecovered     float64 `json:"retry_recovered"`
	ClassifierFailOpen float64 `json:"classifier_fail_open"`
}
