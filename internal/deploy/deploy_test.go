package deploy

import (
	"strings"
	"testing"
)

func f(v float64) *float64 { return &v }

func sample() *Deployment {
	return &Deployment{
		Clients: []Client{{Name: "or", Format: "openai_chat", BaseURL: "https://openrouter.ai/api/v1", Auth: AuthKey, KeyEnv: "OPENROUTER_API_KEY"}},
		Targets: []Target{{Name: "strong", ModelID: "big", Client: "or"}, {Name: "weak", ModelID: "small", Client: "or"}},
		Routes: []Route{
			{Name: "a", ID: "smart", Type: RouteAuto, CapableTarget: "strong", EfficientTarget: "weak"},
			{Name: "c", ID: "judged", Type: RouteClassifier, StrongTarget: "strong", WeakTarget: "weak", ClassifierTarget: "weak", BaseThreshold: f(0.6)},
			{Name: "r", ID: "ab", Type: RouteRandom, Targets: []string{"strong", "weak"}, Weights: []float64{1, 3}},
		},
	}
}

func TestValidateNamesProblems(t *testing.T) {
	d := sample()
	d.Routes[0].CapableTarget = "missing"
	d.Routes[2].Weights = []float64{0, 0}
	d.Clients[0].KeyEnv = "not a var"
	err := d.Validate()
	if err == nil {
		t.Fatal("expected errors")
	}
	for _, want := range []string{`capable model "missing"`, "at least one weight", "key variable"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error lacks %q: %v", want, err)
		}
	}
}

func TestDiff(t *testing.T) {
	d := Diff("a\nb\nc\n", "a\nx\nc\n")
	var ops string
	for _, l := range d {
		ops += l.Op
	}
	if ops != " -+ " || !Changed(d) {
		t.Fatalf("diff ops %q", ops)
	}
	if Changed(Diff("same\n", "same\n")) {
		t.Fatal("identical texts reported as changed")
	}
}

func TestReasoningControls(t *testing.T) {
	off := false
	d := &Deployment{
		Clients: []Client{
			{Name: "openai", Format: "openai_responses", BaseURL: "https://api.openai.com/v1", Auth: AuthNone},
			{Name: "anthropic", Format: "anthropic_messages", BaseURL: "https://api.anthropic.com", Auth: AuthNone},
			{Name: "qwen", Format: "openai_chat", BaseURL: "https://x/v1", Auth: AuthNone},
		},
		Targets: []Target{
			{Name: "luna", ModelID: "gpt-6-luna", Client: "openai", ReasoningEffort: "low"},
			{Name: "haiku", ModelID: "claude-haiku-4-5", Client: "anthropic", ThinkingBudget: 2048},
			{Name: "sonnet", ModelID: "claude-sonnet-5", Client: "anthropic", AnthropicEffort: "medium"},
			{Name: "qwen", ModelID: "qwen3.8-27b", Client: "qwen", EnableThinking: &off},
		},
		Routes: []Route{{Name: "r", ID: "r", Type: RoutePassthrough, Target: "luna"}},
	}
	if err := d.Validate(); err != nil {
		t.Fatal(err)
	}
	// Each control only fits the providers that understand it.
	d.Targets[1].ReasoningEffort = "high"
	d.Targets[3].ThinkingBudget = 500
	err := d.Validate()
	if err == nil || !strings.Contains(err.Error(), "for Claude use effort") || !strings.Contains(err.Error(), "for Anthropic providers") {
		t.Fatalf("mismatched controls accepted: %v", err)
	}
}

func TestJevOnlyJudges(t *testing.T) {
	d := sample()
	d.Clients = append(d.Clients, Client{Name: "typesafe", Format: "jev", Auth: AuthKey, KeyEnv: "TYPESAFE_API_KEY"})
	d.Targets = append(d.Targets, Target{Name: "jev", ModelID: "jev-latest", Client: "typesafe"})
	d.Routes[1].ClassifierTarget = "jev"
	if err := d.Validate(); err != nil {
		t.Fatalf("Jev as a judge refused: %v", err)
	}
	d.Routes[0].EfficientTarget = "jev"
	d.Routes = append(d.Routes, Route{Name: "p", ID: "direct", Type: RoutePassthrough, Target: "jev"})
	err := d.Validate()
	if err == nil {
		t.Fatal("Jev accepted as an answering model")
	}
	for _, want := range []string{`route "a": efficient model "jev" is TypeSafe's Jev`, `route "p": model "jev" is TypeSafe's Jev`} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error lacks %q:\n%v", want, err)
		}
	}
}

func TestYardMasterVariablesCantHoldKeys(t *testing.T) {
	d := sample()
	d.Clients[0].KeyEnv = "YARDMASTER_SECRET_KEY"
	if err := d.Validate(); err == nil || !strings.Contains(err.Error(), "outside YARDMASTER_*") {
		t.Errorf("wizard: %v", err)
	}

}
