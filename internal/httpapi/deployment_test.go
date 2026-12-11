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

	reloaded, err := routing.OpenRegistry(server.Settings.ConfigDir(), server.Keys, server.Settings.TypeSafeURL)
	if err != nil {
		t.Fatal(err)
	}
	defer reloaded.Close()
	deps := server.Deps
	deps.Router = reloaded
	if ask(New(deps).Handler(), "first") != 200 || replacementCalls.Load() != 2 {
		t.Fatal("restart did not use the destination and key from the renamed JSON")
	}
}
