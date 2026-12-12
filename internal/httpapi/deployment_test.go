package httpapi

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"yardmaster/internal/audit"
	"yardmaster/internal/deploy"
	"yardmaster/internal/routing"
	"yardmaster/internal/settings"
)

func TestAdminKeyRotationAndApplyDuringBackoff(t *testing.T) {
	server, handler := newServer(t, settings.Settings{})
	admin, err := server.Auth.CreateAdmin(t.Context(), "admin", "correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	cookie, err := server.Auth.NewSession(t.Context(), admin.ID)
	if err != nil {
		t.Fatal(err)
	}
	_, token, err := server.Auth.CreateToken(t.Context(), admin.ID, "fixture", 0)
	if err != nil {
		t.Fatal(err)
	}
	const original, rotated, replacement = "fixture-original-key", "fixture-rotated-key", "fixture-new-key"
	setKey := func(name, value string) {
		t.Helper()
		r := do(handler, "PUT", "/api/admin/keys/"+name, fmt.Sprintf(`{"value":%q}`, value), cookie)
		if r.Code != 200 {
			t.Fatalf("set key: HTTP %d", r.Code)
		}
	}
	setKey("SHARED_API_KEY", original)
	setKey("OTHER_API_KEY", replacement)

	var rotation, retryStarted, applied atomic.Bool
	var primary, secondary, replacementCalls, retryCalls atomic.Int32
	backoff := make(chan struct{})
	answer := func(w http.ResponseWriter) {
		io.WriteString(w, `{"id":"fixture","object":"chat.completion","created":1,"model":"m",
			"choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}]}`)
	}
	checkHeader := func(r *http.Request, key string) {
		t.Helper()
		if r.Header.Get("Authorization") != "Bearer "+key {
			t.Error("provider received the wrong version of the credential")
		}
	}
	oldProvider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/secondary/chat/completions" {
			checkHeader(r, rotated)
			secondary.Add(1)
			answer(w)
			return
		}
		if r.URL.Path != "/primary/chat/completions" {
			t.Error("unexpected old destination")
			w.WriteHeader(500)
			return
		}
		primary.Add(1)
		switch {
		case !rotation.Load():
			checkHeader(r, original)
		case !retryStarted.Load():
			checkHeader(r, rotated)
		default:
			checkHeader(r, rotated)
			if retryCalls.Add(1) == 1 {
				w.Header().Set("Retry-After", "5")
				w.WriteHeader(429)
				// Signal after the provider handler hands the 429 back to the client.
				go func() { <-r.Context().Done(); close(backoff) }()
				return
			}
			if !applied.Load() {
				t.Error("fixture did not apply the replacement before retry")
			}
		}
		answer(w)
	}))
	defer oldProvider.Close()
	newProvider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		checkHeader(r, replacement)
		replacementCalls.Add(1)
		answer(w)
	}))
	defer newProvider.Close()

	model := deploy.Deployment{
		Clients: []deploy.Client{
			{Name: "first", Format: "openai_chat", BaseURL: oldProvider.URL + "/primary", Auth: deploy.AuthKey, KeyEnv: "SHARED_API_KEY"},
			{Name: "second", Format: "openai_chat", BaseURL: oldProvider.URL + "/secondary", Auth: deploy.AuthKey, KeyEnv: "SHARED_API_KEY"},
		},
		Targets: []deploy.Target{
			{Name: "first", Client: "first", ModelID: "m"}, {Name: "second", Client: "second", ModelID: "m"},
		},
		Routes: []deploy.Route{
			{Name: "first", ID: "first", Type: "passthrough", Target: "first"},
			{Name: "second", ID: "second", Type: "passthrough", Target: "second"},
		},
	}
	apply := func(want int) {
		t.Helper()
		data, err := json.Marshal(map[string]any{"model": model})
		if err != nil {
			t.Fatal(err)
		}
		if r := do(handler, "POST", "/api/admin/deployment/apply", string(data), cookie); r.Code != want {
			t.Fatalf("apply HTTP %d, want %d", r.Code, want)
		}
	}
	ask := func(h http.Handler, model string) int {
		body := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"fixture"}]}`, model)
		return do(h, "POST", "/v1/chat/completions", body, "", "Authorization", "Bearer "+token).Code
	}

	apply(200)
	if r := do(handler, "DELETE", "/api/admin/keys/SHARED_API_KEY", "", cookie); r.Code != 400 {
		t.Fatalf("delete referenced key: HTTP %d", r.Code)
	}
	model.Clients[0].BaseURL, model.Clients[0].KeyEnv = newProvider.URL, "MISSING_API_KEY"
	apply(400)
	if ask(handler, "first") != 200 || replacementCalls.Load() != 0 {
		t.Fatal("failed apply changed the live pair")
	}
	setKey("SHARED_API_KEY", rotated)
	rotation.Store(true)
	if ask(handler, "first") != 200 || ask(handler, "second") != 200 || secondary.Load() != 1 {
		t.Fatal("rotation did not reach both active clients")
	}

	retryStarted.Store(true)
	inFlight := make(chan int, 1)
	go func() { inFlight <- ask(handler, "first") }()
	select {
	case <-backoff:
	case <-time.After(15 * time.Second):
		t.Fatal("first attempt did not enter backoff")
	}
	model.Clients[0].KeyEnv = "OTHER_API_KEY"
	apply(200)
	applied.Store(true)
	if ask(handler, "first") != 200 || replacementCalls.Load() != 1 {
		t.Fatal("new requests did not pick up the new destination and key")
	}
	select {
	case status := <-inFlight:
		if status != 200 || retryCalls.Load() != 2 || primary.Load() != 4 {
			t.Fatal("the retry did not keep the old destination and credential")
		}
	case <-time.After(15 * time.Second):
		t.Fatal("in-flight request did not finish")
	}

	entries, err := server.Audit.Query(t.Context(), "admin", audit.ConfigApplied, 0, 10)
	if err != nil || len(entries) != 2 || entries[0].Detail != "provider first" {
		t.Fatal("audit did not identify the changed provider")
	}
	if err := server.Keys.Delete("SHARED_API_KEY"); err != nil {
		t.Fatal(err)
	}
	if err := server.Keys.Delete("OTHER_API_KEY"); err != nil {
		t.Fatal(err)
	}
	reloaded, err := routing.OpenRegistry(server.Settings.ConfigDir(), server.Keys, server.Settings.TypeSafeURL)
	if err == nil {
		t.Fatal("startup accepted missing key")
	}
	defer reloaded.Close()
	deps := server.Deps
	deps.Router = reloaded
	handler = New(deps).Handler()
	if ask(handler, "first") != 503 {
		t.Fatal("expected unconfigured router")
	}
	data, err := json.Marshal(map[string]any{"model": model})
	if err != nil {
		t.Fatal(err)
	}
	preview := do(handler, "POST", "/api/admin/deployment/preview", string(data), cookie)
	var result struct{ Changed bool }
	if preview.Code != 200 || json.Unmarshal(preview.Body.Bytes(), &result) != nil || !result.Changed {
		t.Fatal("inactive deployment cannot be applied")
	}
	partial := do(handler, "PUT", "/api/admin/keys/SHARED_API_KEY", fmt.Sprintf(`{"value":%q}`, rotated), cookie)
	var saved struct{ Warning string }
	if partial.Code != 200 || json.Unmarshal(partial.Body.Bytes(), &saved) != nil || saved.Warning == "" || ask(handler, "first") != 503 {
		t.Fatal("missing saved-key warning during partial recovery")
	}
	setKey("OTHER_API_KEY", replacement)
	if ask(handler, "first") != 200 || replacementCalls.Load() != 2 {
		t.Fatal("restoring key did not reactivate the saved deployment")
	}
	catalog := do(handler, "GET", "/v1/models", "", "", "Authorization", "Bearer "+token)
	var list struct {
		Models []json.RawMessage
		Data   []struct {
			ID          string
			Created     *int64
			OwnedBy     string `json:"owned_by"`
			DisplayName string `json:"display_name"`
			Type        string
		}
		FirstID   *string  `json:"first_id"`
		LastID    *string  `json:"last_id"`
		HasMore   *bool    `json:"has_more"`
		ModelPool []string `json:"model_pool"`
	}
	if catalog.Code != 200 || json.Unmarshal(catalog.Body.Bytes(), &list) != nil || list.Models == nil || len(list.Models) != 0 || len(list.Data) != 2 || list.Data[0].ID != "first" || list.Data[0].Created == nil || list.Data[0].OwnedBy == "" {
		t.Fatal("model list failed Codex or OpenAI schema checks")
	}
	last := list.Data[1].ID
	if list.Data[0].DisplayName != "first" || list.Data[0].Type != "model" || list.FirstID == nil || *list.FirstID != "first" ||
		list.LastID == nil || *list.LastID != last || list.HasMore == nil || *list.HasMore || len(list.ModelPool) != 2 || last < "first" {
		t.Fatalf("model list failed Anthropic schema checks: %s", catalog.Body)
	}
}
