package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"yardmaster/internal/auth"
	"yardmaster/internal/routing"
	"yardmaster/internal/store"
	"yardmaster/internal/usage"
)

type testRouter func(routing.Invocation) (json.RawMessage, *routing.Failure)

func (fn testRouter) Models() ([]routing.ModelInfo, *routing.Failure) { return nil, nil }
func (fn testRouter) Invoke(_ context.Context, input routing.Invocation) (json.RawMessage, *routing.Failure) {
	return fn(input)
}

func newGateway(t *testing.T, router testRouter) *Gateway {
	db := store.OpenTest(t)
	prices, _ := usage.NewPrices(t.Context(), db)
	ledger := usage.NewLedger(db, prices)
	identify := func(r *http.Request) (*auth.Caller, error) {
		if Token(r) != "ym_good" {
			return nil, errors.New("bad token")
		}
		return &auth.Caller{UserID: 1, Username: "alice", TokenID: 2, TokenName: "laptop"}, nil
	}
	return New(router, identify, ledger, nil)
}

func TestGatewayScopesSessionToCaller(t *testing.T) {
	g := newGateway(t, func(input routing.Invocation) (json.RawMessage, *routing.Failure) {
		if input.Metadata.SessionID != "alice:s-42" || input.Path != "/v1/messages" || input.Metadata.AgentID != "worker-1" || !input.Metadata.IsDelegatedWork || input.Metadata.SessionFinal == nil || *input.Metadata.SessionFinal {
			t.Errorf("unexpected invocation metadata: %q %q", input.Metadata.SessionID, input.Path)
		}
		return json.RawMessage(`{"ok":true}`), nil
	})
	req := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{"model":"smart"}`))
	req.Header.Set("X-Api-Key", "ym_good")
	req.Header.Set("X-Claude-Code-Session-Id", "s-42")
	req.Header.Set("X-Claude-Code-Agent-Id", "worker-1")
	req.Header.Set("X-Dynamo-Session-Final", "false")
	rec := httptest.NewRecorder()
	g.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
}

func TestErrorsUseTheCallersShape(t *testing.T) {
	g := newGateway(t, func(routing.Invocation) (json.RawMessage, *routing.Failure) {
		return nil, &routing.Failure{Status: 502, Code: "upstream_error", Message: "Provider unavailable."}
	})
	for _, c := range []struct {
		path, token string
		status      int
		anthropic   bool
	}{
		{"/v1/chat/completions", "ym_bad", 401, false},
		{"/v1/messages", "", 401, true},
		{"/v1/chat/completions", "ym_good", 502, false},
		{"/v1/stats/reset", "ym_good", 404, false},
	} {
		req := httptest.NewRequest("POST", c.path, strings.NewReader(`{"model":"smart"}`))
		if c.token != "" {
			req.Header.Set("Authorization", "Bearer "+c.token)
		}
		rec := httptest.NewRecorder()
		g.ServeHTTP(rec, req)
		body, _ := io.ReadAll(rec.Body)
		if rec.Code != c.status {
			t.Errorf("%s: status %d, want %d", c.path, rec.Code, c.status)
		}
		if strings.Contains(string(body), "stack trace") {
			t.Errorf("%s: upstream internals leaked: %s", c.path, body)
		}
		var v map[string]any
		json.Unmarshal(body, &v)
		if c.anthropic != (v["type"] == "error") || v["error"] == nil {
			t.Errorf("%s: wrong error shape %s", c.path, body)
		}
	}
}

// failingBody sends some bytes, then fails with err, like a connection that breaks
// part-way through an upload.
type failingBody struct {
	sent bool
	err  error
}

func (b *failingBody) Read(p []byte) (int, error) {
	if !b.sent {
		b.sent = true
		return copy(p, `{"model":"smart","messages":[`), nil
	}
	return 0, b.err
}

func TestBodyReadErrors(t *testing.T) {
	g := newGateway(t, func(routing.Invocation) (json.RawMessage, *routing.Failure) {
		t.Error("a request whose body couldn't be read was dispatched")
		return nil, nil
	})
	for _, c := range []struct {
		name      string
		body      io.Reader
		status    int
		ledger    int64
		errorType string
	}{
		{"over the limit", io.LimitReader(zeros{}, maxBody+1), 413, 413, "request_too_large"},
		{"client went away", &failingBody{err: io.ErrUnexpectedEOF}, 400, 499, "invalid_request_error"},
		{"broken body", &failingBody{err: errors.New("malformed chunked encoding")}, 400, 400, "invalid_request_error"},
		{"too slow", &failingBody{err: os.ErrDeadlineExceeded}, 408, 408, "invalid_request_error"},
	} {
		t.Run(c.name, func(t *testing.T) {
			req := httptest.NewRequest("POST", "/v1/messages", c.body)
			req.Header.Set("X-Api-Key", "ym_good")
			rec := httptest.NewRecorder()
			g.ServeHTTP(rec, req)
			if rec.Code != c.status {
				t.Errorf("status %d, want %d", rec.Code, c.status)
			}
			var v struct {
				Error struct{ Type string } `json:"error"`
			}
			json.Unmarshal(rec.Body.Bytes(), &v)
			if v.Error.Type != c.errorType {
				t.Errorf("error type %q, want %q: %s", v.Error.Type, c.errorType, rec.Body)
			}

			// Every authenticated request gets a ledger row, including these.
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			g.ledger.Run(ctx) // writes what's queued, then returns
			rows, err := g.ledger.Recent(t.Context(), usage.Filter{Days: 1, UserName: "alice"}, false, 1)
			if err != nil || len(rows) != 1 {
				t.Fatalf("rows %v %v", rows, err)
			}
			if r := rows[0]; r.Status == nil || *r.Status != c.ledger || r.Error == "" {
				t.Errorf("ledger row status %v error %q, want %d", r.Status, r.Error, c.ledger)
			}
		})
	}
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

func TestProviderErrorCodeAndType(t *testing.T) {
	for _, tc := range []struct {
		path       string
		status     int
		code, kind string
	}{
		{"/v1/chat/completions", 400, "context_length_exceeded", "invalid_request_error"},
		{"/v1/messages", 429, "limit", "rate_limit_error"},
	} {
		var result struct{ Error struct{ Code, Type string } }
		err := json.Unmarshal(errorBody(tc.path, tc.status, tc.code, "detail"), &result)
		if err != nil || result.Error.Type != tc.kind || tc.path != "/v1/messages" && result.Error.Code != tc.code {
			t.Fatal("incorrect client error envelope")
		}
	}
}
