package routing

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	switchyard "github.com/NVIDIA-NeMo/Switchyard/bindings/go"

	"yardmaster/internal/deploy"
	"yardmaster/internal/secrets"
	"yardmaster/internal/usage"
)

type fixtureEngine struct {
	run    func(context.Context, switchyard.Input, switchyard.HostCall) (switchyard.Outcome, error)
	closed atomic.Int32
}

func (f *fixtureEngine) Route(ctx context.Context, input switchyard.Input, call switchyard.HostCall) (switchyard.Outcome, error) {
	return f.run(ctx, input, call)
}

func (f *fixtureEngine) Close() { f.closed.Add(1) }

func openFixtureRegistry(t *testing.T) *Registry {
	t.Helper()
	dir := t.TempDir()
	keys, err := secrets.Open(filepath.Join(dir, "secrets"), "")
	if err != nil {
		t.Fatal(err)
	}
	r, err := OpenRegistry(dir, keys, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Close)
	return r
}

func receive[T any](t *testing.T, channel <-chan T) T {
	t.Helper()
	select {
	case value := <-channel:
		return value
	case <-time.After(15 * time.Second):
		t.Fatal("fixture did not reach the expected checkpoint")
		var zero T
		return zero
	}
}

func TestCallbackAdmissionAfterRouteReturn(t *testing.T) {
	ctx := t.Context()
	queued := make(chan switchyard.HostCall, 1)
	engine := &fixtureEngine{run: func(_ context.Context, _ switchyard.Input, call switchyard.HostCall) (switchyard.Outcome, error) {
		queued <- call
		return switchyard.Outcome{}, nil
	}}
	var batch usage.Batch
	// A nil set makes unintended lease access fail immediately.
	_, err := (*routerSet)(nil).run(ctx, &route{router: engine}, nil, nil, switchyard.RequestMetadata{}, &batch)
	if err != nil {
		t.Fatal(err)
	}
	call := receive(t, queued)
	_, err = call(ctx, switchyard.Work{Type: "call_model", Models: []string{"late"}})
	if !errors.Is(err, context.Canceled) || len(batch.Freeze(false)) != 0 {
		t.Fatal("late callback was admitted or changed the batch")
	}
}

func TestAdmittedCallbackDrainsIntoBatch(t *testing.T) {
	entered, unblock, routeReturned := make(chan struct{}), make(chan struct{}), make(chan struct{})
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		select {
		case <-unblock:
		case <-r.Context().Done():
			return
		}
		io.WriteString(w, `{"id":"judge","object":"chat.completion","model":"m","created":1,
			"choices":[{"index":0,"message":{"role":"assistant","content":"fixture"},"finish_reason":"stop"}],
			"usage":{"prompt_tokens":3,"completion_tokens":2}}`)
	}))
	defer provider.Close()
	defer func() {
		select {
		case <-unblock:
		default:
			close(unblock)
		}
	}()
	const format = switchyard.FormatOpenAIChat
	request, err := switchyard.DecodeRequest(format, json.RawMessage(`{"model":"route","messages":[{"role":"user","content":"hello"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	set := &routerSet{clients: map[string]client{"provider": fixtureClient(t, format, provider.URL)},
		targets: map[string]target{"judge": {spec: deploy.Target{Name: "judge", ModelID: "m", Client: "provider"}}}}
	engine := &fixtureEngine{run: func(ctx context.Context, _ switchyard.Input, call switchyard.HostCall) (switchyard.Outcome, error) {
		go func() {
			_, _ = call(ctx, switchyard.Work{Type: "call_model", Models: []string{"judge"}, Request: request})
		}()
		select {
		case <-entered:
		case <-ctx.Done():
		}
		close(routeReturned)
		return switchyard.Outcome{}, nil
	}}
	var batch usage.Batch
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		_, _ = set.run(t.Context(), &route{router: engine}, nil, request, switchyard.RequestMetadata{}, &batch)
	}()
	receive(t, routeReturned)
	select {
	case <-finished:
		t.Fatal("route returned to its caller while an admitted callback was still running")
	default:
	}
	close(unblock)
	receive(t, finished)
	attempts := batch.Freeze(false)
	if len(attempts) != 1 || attempts[0].Outcome != "success" || attempts[0].Purpose != "judge" ||
		attempts[0].Tokens.Prompt == nil || *attempts[0].Tokens.Prompt != 3 {
		t.Fatal("admitted callback accounting was lost")
	}
}

func TestRegistryClosesRetiredSetsOnce(t *testing.T) {
	registry := openFixtureRegistry(t)
	oldEngine := &fixtureEngine{}
	registry.current = &routerSet{routes: map[string]*route{"first": {router: oldEngine}}}
	oldCtx, _, _, releaseOld, err := registry.acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	releaseOld = sync.OnceFunc(releaseOld)
	t.Cleanup(releaseOld)
	model := &deploy.Deployment{
		Clients: []deploy.Client{{Name: "provider", Format: "openai_chat", BaseURL: "http://fixture.test/v1", Auth: deploy.AuthNone}},
		Targets: []deploy.Target{{Name: "target", Client: "provider", ModelID: "m"}},
		Routes:  []deploy.Route{{ID: "route", Name: "route", Type: deploy.RoutePassthrough, Target: "target"}},
	}
	applied := make(chan error, 1)
	go func() { applied <- registry.Apply(t.Context(), model) }()
	if err := receive(t, applied); err != nil {
		t.Fatal(err)
	}
	if oldEngine.closed.Load() != 0 {
		t.Fatal("Apply closed a leased set")
	}
	currentCtx, set, _, releaseCurrent, err := registry.acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	releaseCurrent = sync.OnceFunc(releaseCurrent)
	t.Cleanup(releaseCurrent)
	currentEngine := &fixtureEngine{}
	set.routes["route"].router.Close()
	set.routes["route"].router = currentEngine
	done := make(chan struct{})
	go func() { registry.Close(); close(done) }()
	receive(t, currentCtx.Done())
	receive(t, oldCtx.Done())
	if currentEngine.closed.Load() != 0 || oldEngine.closed.Load() != 0 {
		t.Fatal("shutdown closed a set before its request released the lease")
	}
	go releaseOld()
	go releaseCurrent()
	receive(t, done)
	registry.Close()
	if oldEngine.closed.Load() != 1 || currentEngine.closed.Load() != 1 {
		t.Fatal("a set was closed more or less than once")
	}
}

func TestRegistryApplyReleaseAndCloseRace(t *testing.T) {
	r := openFixtureRegistry(t)
	old := &fixtureEngine{}
	r.current = &routerSet{routes: map[string]*route{"old": {router: old}}}
	_, _, _, release, err := r.acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	model := &deploy.Deployment{
		Clients: []deploy.Client{{Name: "provider", Format: "openai_chat", BaseURL: "http://fixture.test/v1", Auth: deploy.AuthNone}},
		Targets: []deploy.Target{{Name: "target", Client: "provider", ModelID: "m"}},
		Routes:  []deploy.Route{{ID: "route", Name: "route", Type: deploy.RoutePassthrough, Target: "target"}},
	}
	start, closed := make(chan struct{}), make(chan struct{})
	applied := make(chan error, 1)
	go func() { <-start; applied <- r.Apply(t.Context(), model) }()
	go func() { <-start; release() }()
	go func() { <-start; r.Close(); close(closed) }()
	close(start)
	receive(t, closed)
	if err := receive(t, applied); err != nil && !errors.Is(err, ErrStopping) {
		t.Fatal(err)
	}
	if old.closed.Load() != 1 {
		t.Fatal("retired set was not closed exactly once")
	}
}
