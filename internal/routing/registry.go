package routing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"yardmaster/internal/deploy"
	"yardmaster/internal/fsutil"
	"yardmaster/internal/jev"
	"yardmaster/internal/secrets"
)

var (
	ErrUnconfigured = errors.New("router is not configured")
	ErrStopping     = errors.New("router is shutting down")
)

type client struct {
	spec deploy.Client
	url  *url.URL
	http *http.Client
}

type target struct {
	spec  deploy.Target
	extra map[string]any
}

type routerSet struct {
	routes  map[string]*route
	targets map[string]target
	clients map[string]client
	users   int
	retired bool
	jev     *jev.Adapter
}

func (s *routerSet) close() {
	for _, route := range s.routes {
		route.router.Close()
	}
	for _, client := range s.clients {
		if client.http != nil {
			client.http.CloseIdleConnections()
		}
	}
}

type deploymentState struct {
	Deployment *deploy.Deployment `json:"deployment"`
	AppliedAt  time.Time          `json:"applied_at"`
}

type keySnapshot map[string]string

// Registry publishes a deployment and its resolved credentials together.
type Registry struct {
	mutations sync.Mutex
	previews  sync.Mutex
	mu        sync.Mutex
	leases    sync.WaitGroup
	ctx       context.Context
	cancel    context.CancelFunc

	keys *secrets.Store
	jev  *jev.Adapter
	file string

	saved      deploymentState
	current    *routerSet
	currentKey keySnapshot
}

func OpenRegistry(dir string, keys *secrets.Store, typesafeURL string) (*Registry, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	if typesafeURL == "" {
		typesafeURL = jev.DefaultUpstream
	}
	registry := &Registry{keys: keys, jev: jev.New(typesafeURL), file: filepath.Join(dir, "deployment.json"), ctx: ctx, cancel: cancel}
	raw, err := os.ReadFile(registry.file)
	if errors.Is(err, os.ErrNotExist) {
		return registry, nil
	}
	if err != nil {
		return registry, err
	}
	if err := json.Unmarshal(raw, &registry.saved); err != nil || registry.saved.Deployment == nil {
		return registry, errors.New("deployment.json has an invalid deployment")
	}
	registry.current, registry.currentKey, err = registry.build(registry.saved.Deployment)
	return registry, err
}

func (r *Registry) build(model *deploy.Deployment) (*routerSet, keySnapshot, error) {
	if err := model.Validate(); err != nil {
		return nil, nil, err
	}
	keys, err := r.resolveKeys(model)
	if err != nil {
		return nil, nil, err
	}
	set := &routerSet{
		routes: make(map[string]*route), clients: make(map[string]client), targets: make(map[string]target), jev: r.jev,
	}
	for _, spec := range model.Clients {
		if spec.Format == "jev" {
			set.clients[spec.Name] = client{spec: spec}
			continue
		}
		base, err := url.Parse(spec.BaseURL)
		if err != nil || base.Host == "" || base.User != nil || !validProviderQuery(base.RawQuery) || base.Fragment != "" {
			set.close()
			return nil, nil, fmt.Errorf("provider %q: invalid base URL", spec.Name)
		}
		// Store the API root so completion and auxiliary paths share one base.
		path := strings.TrimRight(base.EscapedPath(), "/")
		suffix := "/" + endpoint(spec.Format)
		if root, full := strings.CutSuffix(path, suffix); full {
			if spec.Format == "anthropic_messages" {
				root += "/v1"
			}
			base.Path, _ = url.PathUnescape(root)
			base.RawPath = root
		}
		set.clients[spec.Name] = client{spec: spec, url: base, http: &http.Client{
			Transport:     http.DefaultTransport.(*http.Transport).Clone(),
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}}
	}
	for _, spec := range model.Targets {
		extra := make(map[string]any)
		if spec.AnthropicEffort != "" {
			extra["output_config"] = map[string]any{"effort": spec.AnthropicEffort}
		}
		if spec.ThinkingBudget > 0 {
			extra["thinking"] = map[string]any{"type": "enabled", "budget_tokens": spec.ThinkingBudget}
		}
		if spec.EnableThinking != nil {
			extra["chat_template_kwargs"] = map[string]any{"enable_thinking": *spec.EnableThinking}
		}
		set.targets[spec.Name] = target{spec: spec, extra: extra}
	}
	for _, spec := range model.Routes {
		route, err := newRoute(spec)
		if err != nil {
			set.close()
			return nil, nil, fmt.Errorf("route %q: %w", spec.ID, err)
		}
		set.routes[spec.ID] = route
	}
	return set, keys, nil
}

// Query values are persisted in deployment history. Accept provider options with
// known non-credential semantics.
func validProviderQuery(raw string) bool {
	values, err := url.ParseQuery(raw)
	if err != nil {
		return false
	}
	for name := range values {
		if name != "api-version" {
			return false
		}
	}
	return true
}

func (r *Registry) resolveKeys(model *deploy.Deployment) (keySnapshot, error) {
	var names []string
	for _, spec := range model.Clients {
		if spec.Auth == deploy.AuthKey {
			names = append(names, spec.KeyEnv)
		}
	}
	keys, err := r.keys.Resolve(names)
	if err != nil {
		return nil, err
	}
	for _, name := range names {
		if keys[name] == "" {
			return nil, fmt.Errorf("API key %q is missing", name)
		}
	}
	return keys, nil
}

// Deployment returns a read-only snapshot of the committed deployment.
func (r *Registry) Deployment() (*deploy.Deployment, time.Time, bool) {
	if r == nil {
		return nil, time.Time{}, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.saved.Deployment, r.saved.AppliedAt, r.current != nil
}

func (r *Registry) Apply(ctx context.Context, model *deploy.Deployment) error {
	r.mutations.Lock()
	defer r.mutations.Unlock()
	// Round-trip the next state so the registry owns its deployment independently
	// of the caller. The same data is published and written to disk.
	next := deploymentState{Deployment: model, AppliedAt: time.Now().UTC()}
	raw, err := json.MarshalIndent(next, "", "  ")
	if err != nil {
		return err
	}
	next = deploymentState{}
	if err := json.Unmarshal(raw, &next); err != nil {
		return err
	}
	if next.Deployment == nil {
		return errors.New("deployment is required")
	}
	set, keys, err := r.build(next.Deployment)
	if err != nil {
		return err
	}

	r.mu.Lock()
	err = ctx.Err()
	if r.ctx.Err() != nil {
		err = ErrStopping
	}
	r.mu.Unlock()
	if err != nil {
		set.close()
		return err
	}
	if err := fsutil.WriteFileAtomic(r.file, raw, 0o600); err != nil {
		set.close()
		return err
	}

	r.mu.Lock()
	old := r.retireCurrent()
	r.saved = next
	stopping := r.ctx.Err() != nil
	if !stopping {
		r.current, r.currentKey = set, keys
	}
	r.mu.Unlock()
	if old != nil {
		old.close()
	}
	if stopping {
		set.close()
	}
	if err := r.saveHistory(next.AppliedAt, raw); err != nil {
		return &AppliedWarning{Err: err}
	}
	return nil
}

func (r *Registry) Preview(model *deploy.Deployment) error {
	r.previews.Lock()
	defer r.previews.Unlock()
	set, _, err := r.build(model)
	if err == nil {
		set.close()
	}
	return err
}

// retireCurrent is called under mu. The last lease closes a busy retired set.
func (r *Registry) retireCurrent() *routerSet {
	old := r.current
	r.current, r.currentKey = nil, nil
	if old != nil {
		old.retired = true
		if old.users != 0 {
			return nil
		}
	}
	return old
}

func (r *Registry) acquire(ctx context.Context) (context.Context, *routerSet, keySnapshot, func(), error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.current == nil {
		return nil, nil, nil, nil, ErrUnconfigured
	}
	set, keys := r.current, r.currentKey
	set.users++
	r.leases.Add(1)
	leaseCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(r.ctx, cancel)
	release := func() {
		defer r.leases.Done()
		stop()
		cancel()
		r.mu.Lock()
		set.users--
		closeSet := set.retired && set.users == 0
		r.mu.Unlock()
		if closeSet {
			set.close()
		}
	}
	return leaseCtx, set, keys, release, nil
}

func (r *Registry) Close() {
	r.mu.Lock()
	r.cancel()
	old := r.retireCurrent()
	r.mu.Unlock()
	if old != nil {
		old.close()
	}
	r.leases.Wait()
	r.mutations.Lock()
	r.mutations.Unlock()
}

// KeySavedWarning reports that a key was stored but routing is still unavailable.
type KeySavedWarning struct{ Err error }

func (w *KeySavedWarning) Error() string {
	return "Key saved. Deployment still unavailable: " + w.Err.Error()
}
func (w *KeySavedWarning) Unwrap() error { return w.Err }

// SetKey persists an explicit key rotation and publishes it for all current references.
func (r *Registry) SetKey(name, value string) error {
	r.mutations.Lock()
	defer r.mutations.Unlock()
	r.mu.Lock()
	if r.ctx.Err() != nil {
		r.mu.Unlock()
		return ErrStopping
	}
	saved, inactive := r.saved.Deployment, r.current == nil
	activeKeys := r.currentKey
	r.mu.Unlock()

	if err := r.keys.Set(name, value); err != nil {
		return err
	}
	if inactive && saved != nil {
		set, snapshot, err := r.build(saved)
		if err != nil {
			return &KeySavedWarning{Err: err}
		}
		r.mu.Lock()
		if r.ctx.Err() != nil {
			r.mu.Unlock()
			set.close()
			return &KeySavedWarning{Err: ErrStopping}
		}
		r.current, r.currentKey = set, snapshot
		r.mu.Unlock()
		return nil
	}
	if _, referenced := activeKeys[name]; referenced {
		snapshot := make(keySnapshot, len(activeKeys))
		for name, value := range activeKeys {
			snapshot[name] = value
		}
		snapshot[name] = value
		r.mu.Lock()
		if r.current != nil {
			r.currentKey = snapshot
		}
		r.mu.Unlock()
	}
	return nil
}

// DeleteKey refuses to remove a credential referenced by the committed deployment.
func (r *Registry) DeleteKey(name string) error {
	r.mutations.Lock()
	defer r.mutations.Unlock()
	model, _, _ := r.Deployment()
	if model != nil {
		for _, client := range model.Clients {
			if client.Auth == deploy.AuthKey && client.KeyEnv == name {
				return fmt.Errorf("the applied deployment uses %s; remove its references first", name)
			}
		}
	}
	return r.keys.Delete(name)
}
