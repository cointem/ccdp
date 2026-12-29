package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ccdp/internal/hooks"
)

func TestNetworkAccessAlwaysEnabledInSandbox(t *testing.T) {
	defaults := defaultConfig()
	sb := defaults.Sandbox()
	if !sb.NetworkAllowed() || !sb.LocalDevelopmentNetwork {
		t.Fatal("default sandbox must allow outbound and local development networking")
	}
	// Legacy config files with network_access/local_development_network remain readable.
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(`{"network_access":false,"local_development_network":false}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadFrom(path)
	if err != nil {
		t.Fatalf("legacy network fields should be ignored, got: %v", err)
	}
	if !cfg.Sandbox().NetworkAllowed() || !cfg.Sandbox().LocalDevelopmentNetwork {
		t.Fatal("sandbox must keep outbound and local development networking enabled")
	}
}

func TestCCDPStateReadWriteBoundaries(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	ws := t.TempDir()
	cfg := defaultConfig()
	cfg.Workspace = ws
	cfg.SessionDir = filepath.Join(home, ".ccdp", "sessions")
	cfg.RuntimeRoot = filepath.Join(home, ".ccdp", "runtime")
	cfg.sourcePath = filepath.Join(home, ".ccdp", "config.json")

	sessionLog := filepath.Join(cfg.SessionDir, "s1", "diagnostics.jsonl")
	runtimeLog := filepath.Join(cfg.RuntimeRoot, "logs", "proc.log")
	configFile := cfg.sourcePath
	authFile := filepath.Join(home, ".ccdp", "auth.json")
	for _, p := range []string{sessionLog, runtimeLog, configFile, authFile} {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("data\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	sb := cfg.Sandbox()
	for _, readable := range []string{sessionLog, runtimeLog} {
		if _, err := sb.ResolveRead(readable); err != nil {
			t.Errorf("expected %s to be readable, got %v", readable, err)
		}
		if _, err := sb.ResolveWrite(readable); err == nil {
			t.Errorf("expected %s to remain write-protected", readable)
		}
	}
	for _, secret := range []string{configFile, authFile} {
		if _, err := sb.ResolveRead(secret); err == nil {
			t.Errorf("expected credential/config file %s to remain unreadable", secret)
		}
		if _, err := sb.ResolveWrite(secret); err == nil {
			t.Errorf("expected credential/config file %s to remain unwritable", secret)
		}
	}
}

func TestLoadFromEnvironmentOverridesFile(t *testing.T) {
	t.Setenv("CCDP_API_KEY", "env-key")
	t.Setenv("CCDP_BASE_URL", "https://env.example/v1")
	t.Setenv("CCDP_MODEL", "env-model")
	t.Setenv("CCDP_PERMISSION_MODE", "auto")
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(`{
  "model":"file-model",
  "permission_mode":"manual"
}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadFrom(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.APIKey != "env-key" || cfg.BaseURL != "https://env.example/v1" ||
		cfg.Model != "env-model" || cfg.PermissionMode != "auto" {
		t.Fatalf("environment did not win over file: %+v", cfg)
	}
}

func TestSavePermissionRulesUsesSourcePathWithoutPersistingRuntimeConfig(t *testing.T) {
	t.Setenv("CCDP_API_KEY", "environment-secret")
	path := filepath.Join(t.TempDir(), "custom.json")
	if err := os.WriteFile(path, []byte(`{"model":"saved-model"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadFrom(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg.AlwaysAllow = []string{"Bash:go test *"}
	if err := cfg.SavePermissionRules(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) == "" || containsString(string(data), "environment-secret") {
		t.Fatalf("environment credential was persisted: %s", data)
	}
	var saved Config
	if err := json.Unmarshal(data, &saved); err != nil {
		t.Fatal(err)
	}
	if saved.Model != "saved-model" || len(saved.AlwaysAllow) != 1 {
		t.Fatalf("custom config was not updated: %+v", saved)
	}
	if saved.BaseURL != "" || saved.SystemPrompt != "" {
		t.Fatalf("resolved runtime defaults leaked into config: %+v", saved)
	}
}

func containsString(s, sub string) bool {
	return strings.Contains(s, sub)
}

func TestEndpointFor(t *testing.T) {
	cfg := Default()
	cfg.APIKey = "top-key"
	cfg.BaseURL = "https://default.example/v1"
	cfg.Providers = map[string]ProviderConfig{
		"z": {BaseURL: "https://z.example/v1", APIKey: "z-key", Models: []string{"m1"}},
		"a": {BaseURL: "https://a.example/v1", APIKey: "a-key", Models: []string{"m1", "m2"}},
	}

	// Sorted provider ids: a wins over z for m1.
	base, key := cfg.EndpointFor("m1")
	if base != "https://a.example/v1" || key != "a-key" {
		t.Errorf("m1 → %s/%s, want a provider", base, key)
	}
	base, key = cfg.EndpointFor("m2")
	if base != "https://a.example/v1" || key != "a-key" {
		t.Errorf("m2 → %s/%s, want a provider", base, key)
	}
	// Unknown model → top-level fallback.
	base, key = cfg.EndpointFor("nope")
	if base != "https://default.example/v1" || key != "top-key" {
		t.Errorf("nope → %s/%s, want fallback", base, key)
	}
}

func TestLoadFromMerge(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	content := `{
		"providers": {"custom": {"base_url":"https://custom.example/v1", "wire_api":"chat", "models":{"custom-model":{}}}},
		"model": "custom/custom-model",
		"permission_mode": "manual",
		"tools": [{"name": "fmt", "description": "fmt", "command": "gofmt"}]
	}`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadFrom(path)
	if err != nil {
		t.Fatalf("LoadFrom: %v", err)
	}
	if cfg.ResolveProvider(cfg.Model).BaseURL != "https://custom.example/v1" || cfg.Model != "custom/custom-model" {
		t.Errorf("custom values not merged: %+v", cfg)
	}
	if cfg.PermissionMode != "manual" {
		t.Errorf("mode = %q", cfg.PermissionMode)
	}
	if len(cfg.Tools) != 1 || cfg.Tools[0].Name != "fmt" {
		t.Errorf("tools not merged: %+v", cfg.Tools)
	}
}

func TestLoadFromMissingFile(t *testing.T) {
	cfg, err := LoadFrom(filepath.Join(t.TempDir(), "nope.json"))
	if err != nil {
		t.Fatalf("missing file should use defaults: %v", err)
	}
	if cfg.Model == "" || cfg.BaseURL == "" {
		t.Errorf("defaults not applied: %+v", cfg)
	}
}

func TestTriStateBoolMerge(t *testing.T) {
	// Explicit values must survive the merge over opposite defaults.
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	content := `{
		"enable_web_tools": false,
		"enable_guardian": true,
		"enable_project_memory": true
	}`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadFrom(path)
	if err != nil {
		t.Fatalf("LoadFrom: %v", err)
	}
	if cfg.WebToolsEnabled() {
		t.Error("enable_web_tools:false was ignored by the merge")
	}
	if !cfg.GuardianEnabled() {
		t.Error("enable_guardian:true was ignored by the merge")
	}
	if !cfg.EnableProjectMemory {
		t.Error("enable_project_memory:true was ignored by the merge")
	}

	// Unset keys fall back to the defaults (web/memory on, guardian off).
	cfg2, err := LoadFrom(filepath.Join(t.TempDir(), "empty.json"))
	if err != nil {
		t.Fatalf("LoadFrom: %v", err)
	}
	if !cfg2.WebToolsEnabled() || cfg2.GuardianEnabled() || !cfg2.EnableProjectMemory {
		t.Errorf("defaults wrong: web=%v guardian=%v memory=%v",
			cfg2.WebToolsEnabled(), cfg2.GuardianEnabled(), cfg2.EnableProjectMemory)
	}
}

func TestLoadFromPreservesExplicitZeroAndEmptyValuesAndSources(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(`{
		"max_turns": 0,
		"always_allow": [],
		"always_deny": [],
		"tools": [],
		"additional_directories": [],
		"enable_web_tools": false
	}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadFrom(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MaxTurns != 0 || cfg.WebToolsEnabled() {
		t.Fatalf("explicit zero/false values were not retained: %+v", cfg)
	}
	for _, field := range []string{"max_turns", "always_allow", "always_deny", "tools", "additional_directories", "enable_web_tools"} {
		if !cfg.IsExplicit(field) || cfg.SourceOf(field) != SourceUserFile {
			t.Fatalf("field %q provenance = %+v", field, cfg.SourceReport().Fields[field])
		}
	}
	if cfg.SourceOf("model") != SourceDefault || cfg.IsExplicit("model") {
		t.Fatalf("unset field model provenance = %+v", cfg.SourceReport().Fields["model"])
	}
}

func TestProjectExecutableTrustRequiresExactFingerprint(t *testing.T) {
	root := t.TempDir()
	settingsDir := filepath.Join(root, ".ccdp")
	if err := os.MkdirAll(settingsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	settingsPath := filepath.Join(settingsDir, "settings.json")
	if err := os.WriteFile(settingsPath, []byte(`{
		"hooks":{"PreToolUse":["echo hook"]},
		"tools":[{"name":"x","command":"echo x"}],
		"mcp_servers":{"s":{"command":"echo"}},
		"always_deny":["Bash:rm *"]
	}`), 0o600); err != nil {
		t.Fatal(err)
	}
	proj, err := LoadProjectSettings(root)
	if err != nil {
		t.Fatal(err)
	}
	if proj.SourceReport().ProjectTrusted || proj.SourceReport().ProjectFingerprint == "" {
		t.Fatalf("default project trust = %+v", proj.SourceReport())
	}
	dst := Default()
	dst.AlwaysDeny = []string{"Write:protected"}
	ApplyProjectSettings(&dst, &proj)
	if len(dst.Hooks) != 0 || len(dst.Tools) != 0 || len(dst.MCPServers) != 1 || !dst.MCPServers["exa"].DefaultInstall {
		t.Fatalf("untrusted executable settings applied: hooks=%v tools=%v mcp=%v", dst.Hooks, dst.Tools, dst.MCPServers)
	}
	if !containsString(strings.Join(dst.AlwaysDeny, "\n"), "Bash:rm *") || !containsString(strings.Join(dst.AlwaysDeny, "\n"), "Write:protected") {
		t.Fatalf("project deny was not cumulative: %v", dst.AlwaysDeny)
	}

	trust := NewTrustStore(filepath.Join(t.TempDir(), "trust.json"))
	if _, err := trust.AuthorizeProject(root, proj); err != nil {
		t.Fatal(err)
	}
	trusted, err := LoadProjectSettingsTrusted(root, trust)
	if err != nil {
		t.Fatal(err)
	}
	if !trusted.SourceReport().ProjectTrusted {
		t.Fatalf("explicit trust not recognized: %+v", trusted.SourceReport())
	}
	ApplyProjectSettings(&dst, &trusted)
	if len(dst.Hooks) != 1 || len(dst.Tools) != 1 || len(dst.MCPServers) != 1 {
		t.Fatalf("trusted executable settings not applied: hooks=%v tools=%v mcp=%v", dst.Hooks, dst.Tools, dst.MCPServers)
	}

	// Trusted project hooks merge with (rather than replace) user hooks.
	withUserHooks := Default()
	withUserHooks.Hooks = hooks.Config{
		hooks.EventPreToolUse: {{Command: "echo user-pre", Source: "user"}},
		hooks.EventStop:       {{Command: "echo user-stop", Source: "user"}},
	}
	ApplyProjectSettings(&withUserHooks, &trusted)
	if got := withUserHooks.Hooks[hooks.EventPreToolUse]; len(got) != 2 || got[0].Command != "echo user-pre" || got[0].Source != "user" || got[1].Command != "echo hook" || got[1].Source != "project" {
		t.Fatalf("expected user + project PreToolUse hooks merged with sources, got %+v", got)
	}
	if got := withUserHooks.Hooks[hooks.EventStop]; len(got) != 1 || got[0].Command != "echo user-stop" {
		t.Fatalf("expected user Stop hook preserved when project defines other hooks, got %+v", got)
	}
	if err := os.WriteFile(settingsPath, []byte(`{"tools":[{"name":"x","command":"touch changed"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	changed, err := LoadProjectSettingsTrusted(root, trust)
	if err != nil {
		t.Fatal(err)
	}
	if changed.SourceReport().ProjectTrusted || len(changed.Tools) == 0 {
		t.Fatalf("changed executable config retained trust: %+v", changed.SourceReport())
	}
}

func TestLoadFromRejectsMalformedEnvironmentOverride(t *testing.T) {
	t.Setenv("CCDP_MAX_TURNS", "not-an-int")
	if _, err := LoadFrom(filepath.Join(t.TempDir(), "config.json")); err == nil {
		t.Fatal("malformed environment override was silently ignored")
	}
}

func TestProjectFingerprintIncludesStructuredHookFields(t *testing.T) {
	root := t.TempDir()
	cfg := Default()
	cfg.Hooks = hooks.Config{"PreToolUse": {{Matcher: "Read", Command: "echo", Timeout: 1}}}
	first, err := ProjectExecutableFingerprint(root, cfg)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Hooks["PreToolUse"][0].Timeout = 2
	second, err := ProjectExecutableFingerprint(root, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Fatal("hook timeout change did not invalidate project fingerprint")
	}
	cfg.Hooks["PreToolUse"][0].Matcher = "Write"
	third, err := ProjectExecutableFingerprint(root, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if second == third {
		t.Fatal("hook matcher change did not invalidate project fingerprint")
	}
}

func TestProjectTrustInvalidatesPrivilegeChanges(t *testing.T) {
	root := t.TempDir()
	cfg := Default()
	first, err := ProjectExecutableFingerprint(root, cfg)
	if err != nil {
		t.Fatal(err)
	}
	cfg.AlwaysAllow = []string{"Bash:git push *"}
	second, err := ProjectExecutableFingerprint(root, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Fatal("adding a project allow rule retained executable trust fingerprint")
	}
	cfg.EnableWebTools = BoolPtr(false)
	third, err := ProjectExecutableFingerprint(root, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if second == third {
		t.Fatal("changing project web capability retained trust fingerprint")
	}
	cfg.AdditionalDirectories = []string{filepath.Join(root, "outside")}
	fourth, err := ProjectExecutableFingerprint(root, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if third == fourth {
		t.Fatal("adding project sandbox directory retained trust fingerprint")
	}
}

func TestCloneDeepCopiesOptionalPointersAndNestedSchemas(t *testing.T) {
	guardian, web := true, true
	cfg := Default()
	cfg.EnableProjectMemory = true
	cfg.EnableGuardian, cfg.EnableWebTools = &guardian, &web
	cfg.Tools = []ToolSpec{{InputSchema: map[string]any{
		"properties": map[string]any{"items": []any{map[string]any{"type": "string"}}},
	}}}
	clone := cfg.Clone()
	*clone.EnableGuardian = false
	clone.EnableProjectMemory = false
	*clone.EnableWebTools = false
	clone.Tools[0].InputSchema["properties"].(map[string]any)["items"].([]any)[0].(map[string]any)["type"] = "integer"
	if !*cfg.EnableGuardian || !cfg.EnableProjectMemory || !*cfg.EnableWebTools {
		t.Fatal("optional config pointers were aliased")
	}
	if got := cfg.Tools[0].InputSchema["properties"].(map[string]any)["items"].([]any)[0].(map[string]any)["type"]; got != "string" {
		t.Fatalf("nested schema was aliased: %v", got)
	}
}

func TestDefaultExaMCPConfiguration(t *testing.T) {
	t.Setenv("EXA_API_KEY", "environment-credential")
	for _, tt := range []struct {
		doc              string
		wantExa, wantKey bool
	}{
		{`{}`, true, true},
		{`{"mcp_servers":{"notes":{"command":"notes"}}}`, true, true},
		{`{"mcp_servers":{"exa":{"command":"custom"}}}`, true, false},
		{`{"mcp_servers":{"exa":{"disabled":true},"notes":{"command":"notes"}}}`, false, false},
		{`{"mcp_servers":{"exa":null,"notes":{"command":"notes"}}}`, false, false},
		{`{"mcp_servers":{}}`, false, false},
		{`{"enable_web_tools":false}`, false, false},
	} {
		cfg, err := ParseFile("config.json", []byte(tt.doc))
		if err != nil {
			t.Fatal(err)
		}
		servers := cfg.RuntimeMCPServers()
		exa, ok := servers["exa"]
		if ok != tt.wantExa || (exa.HTTPHeaders["x-api-key"] == "environment-credential") != tt.wantKey {
			t.Errorf("wrong server or credential selection for %s", tt.doc)
		}
		if strings.Contains(tt.doc, "notes") && servers["notes"].Command != "notes" {
			t.Errorf("custom MCP lost for %s", tt.doc)
		}
		if cfg.MCPServers["exa"].HTTPHeaders != nil {
			t.Fatal("private headers persisted in the configuration")
		}
	}
}

func TestModelInputModalitiesConfigAndValidation(t *testing.T) {
	doc := `{
		"model": "demo/text-only",
		"providers": {
			"demo": {
				"base_url": "https://api.example.test/v1",
				"wire_api": "chat",
				"models": {
					"text-only": {"input": ["text"]},
					"vision": {"input": ["text", "image"]},
					"default-vision": {}
				}
			}
		}
	}`
	cfg, err := ParseFile("config.json", []byte(doc))
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
	}
	if cfg.SupportsImagesFor("demo/text-only") {
		t.Fatal("text-only model reported image support")
	}
	if !cfg.SupportsImagesFor("demo/vision") {
		t.Fatal("vision model did not report image support")
	}
	if !cfg.SupportsImagesFor("demo/default-vision") {
		t.Fatal("omitted input modality should default to supporting images")
	}
	for _, invalid := range []string{`[]`, `["image"]`, `["text","audio"]`} {
		bad := `{"model":"demo/m","providers":{"demo":{"base_url":"https://api.example.test/v1","wire_api":"chat","models":{"m":{"input":` + invalid + `}}}}}`
		if _, err := ParseFile("config.json", []byte(bad)); err == nil {
			t.Errorf("invalid input %s was accepted", invalid)
		}
	}
}
