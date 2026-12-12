// Package routing connects YardMaster's deployments to the Switchyard SDK.
package routing

import (
	"context"
	"encoding/json"
	"fmt"

	switchyard "github.com/NVIDIA-NeMo/Switchyard/bindings/go"

	"yardmaster/internal/deploy"
)

type routeEngine interface {
	Route(context.Context, switchyard.Input, switchyard.HostCall) (switchyard.Outcome, error)
	Close()
}

type route struct {
	router routeEngine
	models map[string][]string
}

func newRoute(spec deploy.Route) (*route, error) {
	algorithm, models, err := routeConfig(spec)
	if err != nil {
		return nil, err
	}
	targets := make(map[string]string)
	for _, group := range models {
		for _, name := range group {
			targets[name] = name
		}
	}
	config, err := json.Marshal(map[string]any{"algorithm": algorithm, "targets": targets})
	if err != nil {
		return nil, err
	}
	router, err := switchyard.New(config)
	if err != nil {
		return nil, err
	}
	return &route{router: router, models: models}, nil
}

func routeConfig(spec deploy.Route) (map[string]any, map[string][]string, error) {
	algorithm := map[string]any{"type": spec.Type}
	models := make(map[string][]string)
	switch spec.Type {
	case deploy.RoutePassthrough:
		algorithm["target"] = spec.Target
		models["any"] = []string{spec.Target}
	case deploy.RouteRandom:
		algorithm["targets"] = spec.Targets
		if len(spec.Weights) != 0 {
			algorithm["weights"] = spec.Weights
		}
		models["any"] = spec.Targets
	case deploy.RouteAuto:
		algorithm["capable_target"] = spec.CapableTarget
		algorithm["efficient_target"] = spec.EfficientTarget
		models["capable"] = []string{spec.CapableTarget}
		models["efficient"] = []string{spec.EfficientTarget}
		models["any"] = []string{spec.CapableTarget, spec.EfficientTarget}
	case deploy.RouteClassifier:
		algorithm["mode"] = "capability"
		algorithm["classifier_target"] = spec.ClassifierTarget
		algorithm["strong_target"] = spec.StrongTarget
		algorithm["weak_target"] = spec.WeakTarget
		if spec.BaseThreshold != nil {
			algorithm["base_threshold"] = *spec.BaseThreshold
		}
		if spec.ThresholdStep != nil {
			algorithm["threshold_step"] = *spec.ThresholdStep
		}
		if spec.ClassifyTrigger != "" {
			algorithm["classify_trigger"] = spec.ClassifyTrigger
		}
		models["judge"] = []string{spec.ClassifierTarget}
		models["capable"] = []string{spec.StrongTarget}
		models["efficient"] = []string{spec.WeakTarget}
		models["any"] = []string{spec.WeakTarget, spec.StrongTarget}
	default:
		return nil, nil, fmt.Errorf("unsupported route type %q", spec.Type)
	}
	return algorithm, models, nil
}

// SelfTest exercises request translation and routing using the bundled WASM guest.
func SelfTest(ctx context.Context) error {
	const target = "selftest"
	r, err := newRoute(deploy.Route{Type: deploy.RoutePassthrough, Target: target})
	if err != nil {
		return err
	}
	defer r.router.Close()
	request, err := switchyard.DecodeRequest("openai_chat", json.RawMessage(
		`{"model":"selftest","messages":[{"role":"user","content":"test"}]}`,
	))
	if err != nil {
		return err
	}
	outcome, err := r.router.Route(ctx, switchyard.Input{
		Request: request, Models: r.models, SubagentModels: map[string][]string{},
	}, func(context.Context, switchyard.Work) (switchyard.Reply, error) {
		return switchyard.Reply{}, switchyard.Abort(fmt.Errorf("unexpected provider call during selftest"))
	})
	if err != nil {
		return err
	}
	if len(outcome.SelectedModelIDs) != 1 || outcome.SelectedModelIDs[0] != target || outcome.Response != nil {
		return fmt.Errorf("unexpected passthrough outcome during selftest")
	}
	return nil
}

func (r *route) tier(name string) string {
	if group := r.models["capable"]; len(group) > 0 && group[0] == name {
		return "strong"
	}
	if group := r.models["efficient"]; len(group) > 0 && group[0] == name {
		return "weak"
	}
	return ""
}
