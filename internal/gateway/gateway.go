// Package gateway authenticates /v1 requests and dispatches them to the embedded router.
package gateway

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	switchyard "github.com/NVIDIA-NeMo/Switchyard/bindings/go"

	"yardmaster/internal/auth"
	"yardmaster/internal/httpx"
	"yardmaster/internal/metrics"
	"yardmaster/internal/routing"
	"yardmaster/internal/usage"
)

// Paths the gateway serves. Everything else under /v1 (decision, stats, stats/reset,
// session-stats) is admin-only and reached through YardMaster's own API.
var routedPaths = map[string]bool{
	"/v1/chat/completions":       true,
	"/v1/responses":              true,
	"/v1/messages":               true,
	"/v1/messages/count_tokens":  true,
	"/v1/responses/input_tokens": true,
	"/v1/responses/compact":      true,
}

const (
	maxBody = 32 << 20 // coding agents send whole files
	// BodyTimeout is how long a caller has to send the body: 32 MB at about 110 KB/s.
	// Streamed answers aren't limited; only the upload is.
	BodyTimeout = 5 * time.Minute
)

// Identify returns the caller for a request, or an error to send back.
type Identify func(r *http.Request) (*auth.Caller, error)

type Router interface {
	Models() ([]routing.ModelInfo, *routing.Failure)
	Invoke(context.Context, routing.Invocation) (json.RawMessage, *routing.Failure)
}

type Gateway struct {
	identify Identify
	ledger   *usage.Ledger
	router   Router
	metrics  *metrics.Sampler
}

func New(router Router, identify Identify, ledger *usage.Ledger, sampler *metrics.Sampler) *Gateway {
	return &Gateway{identify: identify, ledger: ledger, router: router, metrics: sampler}
}

// ServeHTTP handles one /v1 request.
func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	if r.URL.Path == "/v1/models" && r.Method == http.MethodGet {
		if _, err := g.identify(r); err != nil {
			writeError(w, r, http.StatusUnauthorized, "invalid_api_key", err.Error())
			return
		}
		models, rejected := g.router.Models()
		if rejected != nil {
			writeError(w, r, rejected.Status, rejected.Code, rejected.Message)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		// The page fields match switchyard-server's model list. Codex requires "models";
		// an empty list keeps its own catalog.
		ids := make([]string, len(models))
		for i, model := range models {
			ids[i] = model.ID
		}
		var first, last any
		if len(ids) != 0 {
			first, last = ids[0], ids[len(ids)-1]
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": models, "models": []any{},
			"first_id": first, "last_id": last, "has_more": false, "default_model": first, "model_pool": ids})
		return
	}
	if !routedPaths[r.URL.Path] || r.Method != http.MethodPost {
		writeError(w, r, http.StatusNotFound, "not_found", "Unknown endpoint: "+r.Method+" "+r.URL.Path)
		return
	}
	caller, err := g.identify(r)
	if err != nil {
		writeError(w, r, http.StatusUnauthorized, "invalid_api_key", err.Error())
		return
	}

	e := usage.GatewayEvent{
		RequestID: newRequestID(), At: start, UserID: caller.UserID, UserName: caller.Username,
		TokenID: caller.TokenID, TokenName: caller.TokenName,
	}

	// Read the body once: to enforce the size limit and learn the route (model) name.
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		e.Status, e.Error = readError(w, r, err)
		e.LatencyMS = time.Since(start).Milliseconds()
		g.ledger.AddGateway(e)
		g.metrics.Observe(e.Status, time.Since(start), nil, nil)
		return
	}
	var peek struct {
		Model string `json:"model"`
	}
	json.Unmarshal(body, &peek)
	e.Route = peek.Model
	rec := &recorder{ResponseWriter: w, status: http.StatusOK}
	var batch usage.Batch
	answer, rejected := g.router.Invoke(r.Context(), routing.Invocation{
		Path: r.URL.Path, Body: body, Metadata: routingMetadata(r.Header, caller.Username), Stream: rec, Batch: &batch,
	})
	if rejected != nil {
		if rejected.RetryAfter != "" && rejected.Status == http.StatusTooManyRequests {
			rec.Header().Set("Retry-After", rejected.RetryAfter)
		}
		if r.Context().Err() == nil && !rec.wrote {
			writeError(rec, r, rejected.Status, rejected.Code, rejected.Message)
		}
	} else if !rec.wrote {
		rec.Header().Set("Content-Type", "application/json")
		_, rec.err = rec.Write(answer)
	}

	e.Status, e.LatencyMS = rec.status, time.Since(start).Milliseconds()
	if r.Context().Err() != nil {
		e.Error = "the client disconnected"
		if rec.status == http.StatusOK {
			e.Status = 499
		}
	} else if rejected != nil && rec.status == http.StatusOK {
		e.Status, e.Error = rejected.Status, http.StatusText(rejected.Status)
	} else if rec.err != nil {
		e.Status, e.Error = http.StatusBadGateway, "response delivery failed"
	} else if rec.status >= 400 {
		e.Error = http.StatusText(rec.status)
	}
	attempts := batch.Freeze(rec.err == nil && (rejected == nil || strings.HasPrefix(rec.Header().Get("Content-Type"), "text/event-stream")))
	g.ledger.AddGateway(e, attempts...)
	g.metrics.Observe(e.Status, time.Since(start), &batch, attempts)
}

// readError answers a request whose body couldn't be read, and returns the status and
// error for its ledger row. Only a body over the limit is "too large", and only one that
// stalled is "too slow"; a body cut off part-way means the client went away.
func readError(w http.ResponseWriter, r *http.Request, err error) (int, string) {
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		writeError(w, r, http.StatusRequestEntityTooLarge, "request_too_large",
			fmt.Sprintf("Requests are limited to %d MB.", maxBody>>20))
		return http.StatusRequestEntityTooLarge, http.StatusText(http.StatusRequestEntityTooLarge)
	}
	if httpx.TimedOut(err) {
		writeError(w, r, http.StatusRequestTimeout, "request_timeout",
			fmt.Sprintf("The request body took longer than %d minutes to arrive.", BodyTimeout/time.Minute))
		return http.StatusRequestTimeout, "the request body took too long to arrive"
	}
	writeError(w, r, http.StatusBadRequest, "invalid_request_error", "The request body couldn't be read.")
	if r.Context().Err() != nil || errors.Is(err, io.ErrUnexpectedEOF) {
		return 499, "the client disconnected"
	}
	return http.StatusBadRequest, "the request body couldn't be read"
}

func routingMetadata(h http.Header, username string) switchyard.RequestMetadata {
	var turn struct {
		SessionID string `json:"session_id"`
		ThreadID  string `json:"thread_id"`
		Parent    string `json:"parent_thread_id"`
		Source    string `json:"thread_source"`
		Kind      string `json:"subagent_kind"`
	}
	_ = json.Unmarshal([]byte(h.Get("X-Codex-Turn-Metadata")), &turn)
	first := func(values ...string) string {
		for _, v := range values {
			if v = strings.TrimSpace(v); v != "" {
				return v
			}
		}
		return ""
	}
	session := first(h.Get("X-Switchyard-Session-Id"), h.Get("X-Claude-Code-Session-Id"), h.Get("X-Nemo-Relay-Session-Id"), h.Get("X-Session-Id"), turn.SessionID, h.Get("Session-Id"))
	if session != "" {
		session = username + ":" + session
	}
	agent := first(h.Get("X-Switchyard-Agent-Id"), h.Get("X-Claude-Code-Agent-Id"), h.Get("X-Nemo-Relay-Subagent-Id"), h.Get("X-Dynamo-Session-Id"), turn.ThreadID, h.Get("Thread-Id"))
	parent := first(h.Get("X-Switchyard-Parent-Agent-Id"), h.Get("X-Dynamo-Parent-Session-Id"), turn.Parent, h.Get("X-Codex-Parent-Thread-Id"))
	kind := first(turn.Kind, h.Get("X-OpenAI-Subagent"))
	child := first(h.Get("X-Claude-Code-Agent-Id")) != "" || parent != "" && turn.Source == "subagent"
	sub := child || kind != ""
	explicit := headerBool(h.Get("X-Switchyard-Is-Subagent"))
	if explicit != nil {
		sub = *explicit
	}
	delegated := sub
	if kind != "" {
		delegated = sub && (kind == "collab_spawn" || kind == "thread_spawn" || kind == "review")
	}
	return switchyard.RequestMetadata{SessionID: session, AgentID: agent, IsSubagent: sub, IsDelegatedWork: delegated,
		SessionFinal: headerBool(first(h.Get("X-Switchyard-Session-Final"), h.Get("X-Dynamo-Session-Final")))}
}

func headerBool(value string) *bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "true", "1", "on", "yes":
		return new(true)
	case "false", "0", "off", "no":
		return new(false)
	default:
		return nil
	}
}

// writeError sends an error in the shape the caller's SDK expects: Anthropic's on
// /v1/messages, OpenAI's everywhere else.
func writeError(w http.ResponseWriter, r *http.Request, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.Write(errorBody(r.URL.Path, status, code, msg))
}

func errorBody(path string, status int, code, msg string) []byte {
	var v any
	if strings.HasPrefix(path, "/v1/messages") {
		v = map[string]any{"type": "error", "error": map[string]string{"type": anthropicType(status), "message": msg}}
	} else {
		kind := code
		if status >= 400 && status < 500 {
			kind = "invalid_request_error"
		}
		v = map[string]any{"error": map[string]any{"message": msg, "type": kind, "code": code}}
	}
	b, _ := json.Marshal(v)
	return b
}

func anthropicType(status int) string {
	switch status {
	case 401:
		return "authentication_error"
	case 403:
		return "permission_error"
	case 404:
		return "not_found_error"
	case 413:
		return "request_too_large"
	case 429:
		return "rate_limit_error"
	case 529:
		return "overloaded_error"
	default:
		if status >= 400 && status < 500 {
			return "invalid_request_error"
		}
		return "api_error"
	}
}

// Token extracts the gateway token: "Authorization: Bearer ym_…" (OpenAI SDKs) or
// "x-api-key: ym_…" (Anthropic SDKs, Claude Code).
func Token(r *http.Request) string {
	if v, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
		return strings.TrimSpace(v)
	}
	return strings.TrimSpace(r.Header.Get("X-Api-Key"))
}

func newRequestID() string {
	b := make([]byte, 12)
	rand.Read(b)
	return "ym-" + hex.EncodeToString(b)
}

// recorder notes the status sent.
type recorder struct {
	http.ResponseWriter
	status int
	wrote  bool
	err    error
}

func (r *recorder) WriteHeader(code int) {
	if !r.wrote {
		r.status, r.wrote = code, true
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *recorder) Write(b []byte) (int, error) {
	r.wrote = true
	return r.ResponseWriter.Write(b)
}

func (r *recorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }
