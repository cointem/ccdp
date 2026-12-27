package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestModelObjectSchema(t *testing.T) {
	t.Setenv("TEST_ROUTER_KEY", "test-secret")
	path := filepath.Join(t.TempDir(), "config.json")
	data := `{"model":"first/same","reasoning_effort":"high","providers":{"first":{"base_url":"https://first.example/v1","api_key_env":"TEST_ROUTER_KEY","wire_api":"responses","models":{"same":{"context_window":1000000,"max_output_tokens":16000}}},"second":{"base_url":"https://second.example/v1","wire_api":"chat","models":{"same":{"context_window":128000},"org/model":{}}}}}`
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadFrom(path)
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := cfg.ResolveModel("first/same")
	if err != nil || resolved.ID != "first" || resolved.APIKey != "test-secret" || resolved.Wire != "responses" || resolved.APIModel != "same" || resolved.ContextWindow != 1000000 || resolved.MaxOutputTokens != 16000 {
		t.Fatal("resolved model mixed provider identity or limits", err)
	}
	encoded, err := json.Marshal(resolved)
	if err != nil || strings.Contains(string(encoded), "test-secret") {
		t.Fatal("resolved model must not serialize credentials", err)
	}
	nested, err := cfg.ResolveModel("second/org/model")
	if err != nil || nested.APIModel != "org/model" || nested.ID != "second" {
		t.Fatal("lost provider or nested API model", err)
	}
	if got := cfg.ResolveProvider("first/same"); got.ID != "first" || got.APIKey != "test-secret" || got.Wire != "responses" {
		t.Fatal("wrong route")
	}
	if cfg.ResolveProvider("second/same").ID != "second" || cfg.APIModelFor("second/org/model") != "org/model" {
		t.Fatal("provider identity lost")
	}
	if cfg.ContextWindowFor("first/same") != 1000000 || cfg.ContextWindowFor("second/same") != 128000 {
		t.Fatal("context crossed providers")
	}
	if cfg.MaxOutputTokensFor("first/same") != 16000 || cfg.ReasoningEffortFor("first/same") != "high" {
		t.Fatal("model options lost")
	}
	for _, model := range []string{"same", "missing/same", "first/missing"} {
		if _, err := cfg.ResolveModel(model); err == nil {
			t.Fatalf("accepted %s", model)
		}
	}
	clone := cfg.Clone()
	v := clone.Providers["first"].ModelConfigs["same"]
	v.MaxOutputTokens = 99
	clone.Providers["first"].ModelConfigs["same"] = v
	if cfg.MaxOutputTokensFor("first/same") != 16000 {
		t.Fatal("mutable model config shared")
	}
	encoded, _ = json.Marshal(cfg.Providers)
	if strings.Contains(string(encoded), "test-secret") {
		t.Fatal("env credential materialized in config")
	}
}

func TestRejectOldModelConfiguration(t *testing.T) {
	for _, data := range []string{
		`{"max_reply_tokens":8192}`, `{"api_key":"old"}`, `{"base_url":"https://example.com"}`, `{"context_window":1000000}`,
		`{"providers":{"p":{"models":["m"]}}}`,
		`{"providers":{"p":{"models":{"m":{}},"context_windows":{"m":1000000}}}}`,
		`{"providers":{"p":{"base_url":"https://example.com","wire_api":"chat","models":{"m":{"reasoning_effort":"low"}}}}}`,
		`{"model":"p/m","providers":{"p":{"base_url":"https://example.com","wire_api":"respinses","models":{"m":{}}}}}`,
		`{"model":"p/m","providers":{"p":{"base_url":"https://example.com","wire_api":"responses-lite","models":{"m":{}}}}}`,
	} {
		path := filepath.Join(t.TempDir(), "config.json")
		os.WriteFile(path, []byte(data), 0600)
		if _, err := LoadFrom(path); err == nil {
			t.Fatalf("accepted obsolete/invalid config: %s", data)
		}
	}
}

func TestAnthropicWireAccepted(t *testing.T) {
	for _, wire := range []string{"anthropic", "anthropic-messages"} {
		data := `{"model":"c/m","providers":{"c":{"base_url":"https://api.anthropic.com","wire_api":"` + wire + `","models":{"m":{}}}}}`
		path := filepath.Join(t.TempDir(), "config.json")
		os.WriteFile(path, []byte(data), 0600)
		cfg, err := LoadFrom(path)
		if err != nil {
			t.Fatalf("wire_api %q rejected: %v", wire, err)
		}
		if got := cfg.WireFor("c/m"); got != "anthropic" {
			t.Fatalf("wire_api %q normalized = %q, want anthropic", wire, got)
		}
	}
}

func TestPerModelOutputDefaultDoesNotInheritAnotherModelCap(t *testing.T) {
	cfg := Default()
	cfg.Providers = map[string]ProviderConfig{"p": {ModelConfigs: map[string]ModelConfig{
		"a": {MaxOutputTokens: 64000}, "b": {}, "c": {MaxOutputTokens: 0},
	}}}
	for model, want := range map[string]int{"p/a": 64000, "p/b": 32000, "p/c": 32000} {
		if got := cfg.MaxOutputTokensFor(model); got != want {
			t.Fatalf("%s: got %d want %d", model, got, want)
		}
	}
}

func TestReasoningEffortBuiltInDefault(t *testing.T) {
	cfg := Default()
	if got := cfg.ReasoningEffortFor("p/a"); got != DefaultReasoningEffort {
		t.Fatalf("unset effort = %q, want built-in default %q", got, DefaultReasoningEffort)
	}
	cfg.ReasoningEffort = "high"
	if got := cfg.ReasoningEffortFor("p/a"); got != "high" {
		t.Fatalf("global override lost: %q", got)
	}
}

func TestSupportedReasoningEffortsFollowTheSelectedModel(t *testing.T) {
	cfg := Default()
	cfg.Providers = map[string]ProviderConfig{"gateway": {ModelConfigs: map[string]ModelConfig{
		"custom":             {SupportedReasoningEfforts: []string{"high"}},
		"gpt-5.4-mini":       {SupportedReasoningEfforts: []string{}},
		"unknown":            {},
		"MiniMax-M3.1-Flash": {},
	}}}
	for _, tc := range []struct {
		model, level string
		want         bool
	}{
		{"custom", "high", true}, {"custom", "medium", false},
		{"gpt-5.4-mini", "high", false}, {"unknown", "medium", false},
		{"MiniMax-M3.1-Flash", "xhigh", true}, {"MiniMax-M3.1-Flash", "none", false},
	} {
		clone := cfg.Clone()
		if got := clone.SupportsReasoningEffort("gateway/"+tc.model, tc.level); got != tc.want {
			t.Errorf("%s at %s: got %t, want %t", tc.model, tc.level, got, tc.want)
		}
	}
}

func TestFallbackReasoningProfile(t *testing.T) {
	cfg := Default()
	cfg.Model = "first/same"
	cfg.FallbackModel = "second/same"
	cfg.ReasoningEffort = "high"
	for _, tc := range []struct {
		levels []string
		want   string
	}{
		{nil, "high"}, {[]string{}, ""}, {[]string{"low"}, "low"},
		{[]string{"low", "medium"}, "medium"}, {[]string{"high", "low"}, "high"},
		{[]string{"max", "low"}, "low"},
	} {
		cfg.Providers = map[string]ProviderConfig{"second": {ModelConfigs: map[string]ModelConfig{"same": {SupportedReasoningEfforts: tc.levels}}}}
		if got := cfg.ReasoningEffortFor(cfg.FallbackModel); got != tc.want {
			t.Fatalf("levels %#v: got %q want %q", tc.levels, got, tc.want)
		}
		if cfg.ReasoningEffortFor(cfg.Model) != "high" {
			t.Fatal("fallback changed primary effort")
		}
	}
}
