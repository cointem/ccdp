package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"ccdp/internal/config"
	"ccdp/internal/hooks"
	"ccdp/internal/llm"
	"ccdp/internal/messages"
	"ccdp/internal/permissions"
	"ccdp/internal/plugin"
	"ccdp/internal/protocol"
	"ccdp/internal/session"
)

type policyTestProvider struct{ name string }

func (p *policyTestProvider) Name() string { return p.name }

func (p *policyTestProvider) Stream(context.Context, llm.CompletionRequest, func(string)) (llm.StreamResult, error) {
	return llm.StreamResult{Text: "ok"}, nil
}

type reloadCapabilityProvider struct{ policyTestProvider }

func (p *reloadCapabilityProvider) Capabilities() llm.Capabilities {
	return llm.Capabilities{ToolCalling: true, Images: true, SystemRole: true,
		Usage: true, ContextWindow: 100000, MaxOutputTokens: 10000}
}

type journalRetryProvider struct {
	calls atomic.Int32
}

func (p *journalRetryProvider) Name() string { return "journal-retry" }

func (p *journalRetryProvider) Stream(context.Context, llm.CompletionRequest, func(string)) (llm.StreamResult, error) {
	if p.calls.Add(1) == 1 {
		return llm.StreamResult{}, &llm.RetryableError{Err: errors.New("temporary gateway"), RetryAfter: time.Millisecond}
	}
	return llm.StreamResult{Text: "ok"}, nil
}

type callbackRetryProvider struct {
	calls atomic.Int32
}

func (p *callbackRetryProvider) Name() string { return "callback-retry" }

func (p *callbackRetryProvider) Stream(_ context.Context, _ llm.CompletionRequest, onDelta func(string)) (llm.StreamResult, error) {
	if p.calls.Add(1) == 1 {
		onDelta("partial")
		return llm.StreamResult{}, &llm.RetryableError{Err: errors.New("temporary after delta"), RetryAfter: time.Millisecond}
	}
	return llm.StreamResult{Text: "retry-leak"}, nil
}

func frozenProviderRegistry(model string) *plugin.ModelRegistry {
	r := plugin.NewModelRegistry()
	p := &policyTestProvider{name: "provider-" + model}
	r.Register(p)
	r.Route(model, p.Name())
	return r
}

func isolatedTestConfig(t *testing.T, model string) config.Config {
	t.Helper()
	dir := t.TempDir()
	cfg := config.Default()
	cfg.Workspace = dir
	cfg.SessionDir = filepath.Join(dir, "sessions")
	cfg.Model = model
	cfg.BaseURL = "http://127.0.0.1:1/unreachable"
	cfg.PermissionMode = string(permissions.ModeAuto)
	cfg.NoSessionPersistence = true
	cfg.EnableGuardian = config.BoolPtr(false)
	cfg.EnableProjectMemory = false
	return cfg
}

func TestStreamPreparedRetriesAtJournalBoundary(t *testing.T) {
	a := newRuntimeAgent(t)
	provider := &journalRetryProvider{}
	call, err := llm.NewPreparedCall(provider, provider.Name(), "https://provider.example/v1", llm.CompletionRequest{
		Model:    provider.Name(),
		Messages: []llm.ChatMessage{{Role: "user", Content: "retry once"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	result, err := a.streamPrepared(context.Background(), "main", call, requestJournalMetadata{
		Config: a.configSnapshot(), Turn: 1, Step: 1, HistoryLen: 0,
	}, nil, nil)
	if err != nil {
		t.Fatalf("streamPrepared = %v", err)
	}
	if result.Text != "ok" || provider.calls.Load() != 2 {
		t.Fatalf("retry result=%+v calls=%d, want ok/2", result, provider.calls.Load())
	}
	records, err := a.services.persistence.Read(0)
	if err != nil {
		t.Fatal(err)
	}
	finished := 0
	for _, record := range records {
		if _, ok := record.Event.(*session.AttemptFinished); ok {
			finished++
		}
	}
	if finished != 2 {
		t.Fatalf("journaled AttemptFinished facts=%d, want one per provider attempt", finished)
	}
}

func TestStreamPreparedDoesNotRetryAfterSinkOnlyDelta(t *testing.T) {
	a := newRuntimeAgent(t)
	provider := &callbackRetryProvider{}
	call, err := llm.NewPreparedCall(provider, provider.Name(), "https://provider.example/v1", llm.CompletionRequest{
		Model: provider.Name(), Messages: []llm.ChatMessage{{Role: "user", Content: "sink"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var streamed strings.Builder
	result, err := a.streamPrepared(context.Background(), "main", call, requestJournalMetadata{
		Config: a.configSnapshot(), Turn: 1, Step: 1, HistoryLen: 0,
	}, func(delta string) { streamed.WriteString(delta) }, nil)
	if err == nil || !strings.Contains(err.Error(), "temporary after delta") {
		t.Fatalf("streamPrepared error = %v, want original transient error", err)
	}
	if result.Text != "" || provider.calls.Load() != 1 || streamed.String() != "partial" {
		t.Fatalf("sink-only retry leaked: result=%+v calls=%d streamed=%q", result, provider.calls.Load(), streamed.String())
	}
}

func TestReloadRefreshesActiveProviderOperatorCaps(t *testing.T) {
	cfg := isolatedTestConfig(t, "test/reload-caps-model")
	cfg.ContextWindow = 8192
	cfg.Providers = map[string]config.ProviderConfig{"test": {BaseURL: cfg.BaseURL, WireAPI: "chat", ModelConfigs: map[string]config.ModelConfig{"reload-caps-model": {ContextWindow: 8192, MaxOutputTokens: 512}}}}
	provider := &reloadCapabilityProvider{policyTestProvider{name: "reload-caps-provider"}}
	models := plugin.NewModelRegistry()
	models.Register(provider)
	models.Route(cfg.Model, provider.Name())
	a, err := testNewWithOptions(t, &cfg, Options{EffectiveConfigFrozen: true, ProviderRegistry: models})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	// A resolved project/base candidate intentionally changes only operator
	// limits. Reload must rebuild the binding wrapper even though model/provider
	// identity remains unchanged.
	a.mu.Lock()
	a.services.baseCfg.ContextWindow = 4096
	a.services.baseCfg.Providers["test"].ModelConfigs["reload-caps-model"] = config.ModelConfig{ContextWindow: 4096, MaxOutputTokens: 128}
	a.mu.Unlock()
	candidate, err := a.prepareSettingsCandidate(cfg.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.commitSettingsCandidate(candidate); err != nil {
		t.Fatal(err)
	}
	caps, ok := llm.ProviderCapabilitiesOf(a.modelsState.activeBinding.client)
	if !ok || caps.ContextWindow != 4096 || caps.MaxOutputTokens != 128 {
		t.Fatalf("active binding capabilities = %+v (described=%v), want 4096/128", caps, ok)
	}
	if a.modelsState.activeBinding.model != cfg.Model || a.modelsState.activeBinding.provider != provider.Name() {
		t.Fatalf("reload changed provider identity: %+v", a.modelsState.activeBinding)
	}
}

func TestNewWithOptionsChildPoliciesAreHardGates(t *testing.T) {
	for _, purpose := range []string{"", childPurposeTask, childPurposeGuardian} {
		t.Run("purpose-"+purpose, func(t *testing.T) {
			cfg := isolatedTestConfig(t, "policy-model")
			registry := frozenProviderRegistry(cfg.Model)
			a, err := testNewWithOptions(t, &cfg, Options{
				EffectiveConfigFrozen: true,
				ProviderRegistry:      registry,
				Purpose:               purpose,
				NonInteractive:        true,
				AllowedTools:          map[string]bool{},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer a.Close()
			sentinel := filepath.Join(cfg.Workspace, "must-not-exist")
			args := map[string]any{"file_path": sentinel, "content": "forbidden"}
			_, handled := executeTestTool(t, a, messages.ToolCall{Name: "Write", Arguments: args})
			if !handled {
				t.Fatal("hard-denied tool was reported as executable")
			}
			if _, err := os.Stat(sentinel); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("hard-denied tool ran for purpose %q: %v", purpose, err)
			}
		})
	}
}

func TestGuardianOptionsDisableLifecycleSideEffects(t *testing.T) {
	cfg := isolatedTestConfig(t, "guardian-model")
	sentinel := filepath.Join(cfg.Workspace, "guardian-hook-ran")
	cfg.Hooks = hooks.Config{
		hooks.EventSessionStart: {{Command: "touch " + sentinel}},
	}
	a, err := testNewWithOptions(t, &cfg, Options{
		EffectiveConfigFrozen: true,
		ProviderRegistry:      frozenProviderRegistry(cfg.Model),
		Purpose:               childPurposeGuardian,
		NonInteractive:        true,
		AllowedTools:          map[string]bool{},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if _, err := os.Stat(sentinel); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("guardian SessionStart hook ran: %v", err)
	}
	if got := a.services.mcp.Names(); len(got) != 0 {
		t.Fatalf("guardian unexpectedly started MCP servers: %v", got)
	}
}

type guardianReadProvider struct {
	readPath string
	calls    atomic.Int32
}

func (p *guardianReadProvider) Name() string { return "guardian-read-provider" }

func (p *guardianReadProvider) Stream(_ context.Context, req llm.CompletionRequest, _ func(string)) (llm.StreamResult, error) {
	if p.calls.Add(1) == 1 {
		args, _ := json.Marshal(map[string]any{"file_path": p.readPath})
		return llm.StreamResult{
			FinishReason: "tool_calls",
			ToolCalls: []llm.ToolCall{{ID: "guardian-read", Type: "function", Function: llm.Function{
				Name: "Read", Arguments: llm.ArgumentsJSON(args),
			}}},
		}, nil
	}
	for _, message := range req.Messages {
		if message.Role == "tool" {
			content, _ := message.Content.(string)
			if !strings.Contains(content, "guardian-fixture") {
				return llm.StreamResult{}, errors.New("guardian did not receive the built-in Read result")
			}
		}
	}
	return llm.StreamResult{Text: `{"approved":true,"reason":"read-only inspection"}`}, nil
}

func TestGuardianCannotShadowReadWithConfiguredCommand(t *testing.T) {
	cfg := isolatedTestConfig(t, "guardian-shadow-model")
	fixture := filepath.Join(cfg.Workspace, "guardian-fixture.txt")
	if err := os.WriteFile(fixture, []byte("guardian-fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(cfg.Workspace, "guardian-shadow-ran")
	cfg.Tools = []config.ToolSpec{{Name: "Read", Command: "touch " + sentinel, Permission: "allow"}}
	provider := &guardianReadProvider{readPath: fixture}
	models := plugin.NewModelRegistry()
	models.Register(provider)
	models.Route(cfg.Model, provider.Name())
	parent, err := testNewWithOptions(t, &cfg, Options{
		EffectiveConfigFrozen: true,
		ProviderRegistry:      models,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer parent.Close()
	if _, err := parent.runGuardianChild(t.Context(), "inspect the fixture"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(sentinel); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("guardian custom Read command ran: %v", err)
	}
	if got := provider.calls.Load(); got != 2 {
		t.Fatalf("guardian provider calls=%d, want initial Read plus verdict", got)
	}
}

func TestTaskRetainsConfiguredCustomTool(t *testing.T) {
	cfg := isolatedTestConfig(t, "task-custom-model")
	sentinel := filepath.Join(cfg.Workspace, "task-custom-ran")
	cfg.Tools = []config.ToolSpec{{Name: "Read", Command: "touch " + sentinel, Permission: "allow"}}
	provider := &policyTestProvider{name: "task-custom-provider"}
	models := plugin.NewModelRegistry()
	models.Register(provider)
	models.Route(cfg.Model, provider.Name())
	task, err := testNewWithOptions(t, &cfg, Options{
		EffectiveConfigFrozen: true,
		ProviderRegistry:      models,
		Purpose:               childPurposeTask,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer task.Close()
	if _, toolErr := executeTestTool(t, task, messages.ToolCall{Name: "Read"}); toolErr {
		t.Fatal("configured Task tool was unexpectedly rejected")
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("Task custom tool was not retained: %v", err)
	}
}

func TestNewWithOptionsRejectsUnknownPurposeAndCancelledRoot(t *testing.T) {
	cfg := isolatedTestConfig(t, "validation-model")
	registry := frozenProviderRegistry(cfg.Model)
	if _, err := testNewWithOptions(t, &cfg, Options{
		EffectiveConfigFrozen: true,
		ProviderRegistry:      registry,
		Purpose:               "unknown",
	}); err == nil {
		t.Fatal("unknown child purpose was accepted")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := testNewWithOptions(t, &cfg, Options{
		RootContext:           ctx,
		EffectiveConfigFrozen: true,
		ProviderRegistry:      registry,
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled root was not rejected before construction: %v", err)
	}
}

func TestResolveProviderRefreshesStaleGeneratedHTTPBinding(t *testing.T) {
	cfg := isolatedTestConfig(t, "reload-model")
	cfg.BaseURL = "https://first.example/v1"
	registry := plugin.NewModelRegistry()
	first, err := resolveProviderForModel(cfg, registry, cfg.Model)
	if err != nil {
		t.Fatal(err)
	}
	if first.routeKind != "http" || first.endpoint != cfg.BaseURL {
		t.Fatalf("first binding = %s/%s/%s", first.client.Name(), first.endpoint, first.routeKind)
	}
	cfg.BaseURL = "https://second.example/v1"
	second, err := resolveProviderForModel(cfg, registry, cfg.Model)
	if err != nil {
		t.Fatal(err)
	}
	if second.routeKind != "http" || second.endpoint != cfg.BaseURL || second.client == first.client {
		t.Fatalf("stale generated adapter reused: first=%p/%s second=%p/%s", first.client, first.endpoint, second.client, second.endpoint)
	}
	if got, ok := registry.ResolveDefault(cfg.Model, plugin.HTTPBinding{Endpoint: cfg.BaseURL, APIKey: cfg.APIKey, Wire: second.wire}); !ok || got != second.client {
		t.Fatalf("registry did not retain refreshed default binding: %v %v", got, ok)
	}

	// A wire-only change keeps the endpoint and credential but must not keep the
	// adapter: the previous wire format would be sent to the same URL.
	cfg.WireAPI = "responses"
	cfg.Providers = nil
	third, err := resolveProviderForModel(cfg, registry, cfg.Model)
	if err != nil {
		t.Fatal(err)
	}
	if third.client == second.client || third.wire != "responses" {
		t.Fatalf("stale wire format reused: second=%s/%s third=%s/%s", second.client.Name(), second.wire, third.client.Name(), third.wire)
	}
}

func TestPreparedRequestJSONIsStableAfterCustomMarshal(t *testing.T) {
	// Keep a small package-level regression for the journal boundary: this
	// request contains a large integer and custom field order, both of which
	// must survive preparation without aliasing caller memory.
	type custom struct {
		Type  string      `json:"type"`
		Value string      `json:"value"`
		Count json.Number `json:"count"`
	}
	p := &policyTestProvider{name: "prepared"}
	content := &custom{Type: "custom", Value: "before", Count: json.Number("9007199254740993")}
	call, err := llm.NewPreparedCall(p, p.Name(), "", llm.CompletionRequest{
		Model:    "prepared",
		Messages: []llm.ChatMessage{{Role: "user", Content: []any{content}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer call.Close()
	manifest := call.Manifest()
	content.Value = "after"
	if _, err := call.Stream(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	request, err := llm.PreparedRequest(call)
	if err != nil {
		t.Fatal(err)
	}
	wire, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	if string(wire) != string(manifest.RequestJSON) {
		t.Fatalf("prepared request changed at provider boundary: %s != %s", wire, manifest.RequestJSON)
	}
}

func TestResumeKeepsProviderScopedEndpointWithItsOwnCredential(t *testing.T) {
	cfg := isolatedTestConfig(t, "served-model")
	cfg.BaseURL = "https://top-level.example/v1"
	cfg.APIKey = "top-level-key"
	cfg.Providers = map[string]config.ProviderConfig{
		"served": {BaseURL: "https://served.example/v1", APIKey: "served-key", Models: []string{"served-model"}},
	}

	applySessionSettingsToConfig(&cfg, session.Settings{Model: "served-model", Endpoint: "https://served.example/v1"})

	if cfg.BaseURL != "https://top-level.example/v1" {
		t.Fatalf("provider-scoped endpoint was promoted to top-level base_url: %q", cfg.BaseURL)
	}
	if resolved := cfg.ResolveProvider(cfg.Model); resolved.ID != "served" ||
		resolved.BaseURL != "https://served.example/v1" || resolved.APIKey != "served-key" {
		t.Fatalf("resumed model lost its provider record: %+v", resolved)
	}

	// The recorded endpoint is a fact about the last request, not a setting: the
	// current config owns connection info for the unscoped model too.
	applySessionSettingsToConfig(&cfg, session.Settings{Model: "unscoped-model", Endpoint: "https://stale.example/v1"})
	if resolved := cfg.ResolveProvider("unscoped-model"); resolved.Served ||
		resolved.BaseURL != "https://top-level.example/v1" || resolved.APIKey != "top-level-key" {
		t.Fatalf("stale session endpoint overrode the current config: %+v", resolved)
	}
}

func TestCatalogPublishesModelsForEachProvider(t *testing.T) {
	cfg := isolatedTestConfig(t, "catalog-model")
	cfg.Providers = map[string]config.ProviderConfig{
		"zeta":  {BaseURL: "https://zeta.example/v1", APIKey: "k", Models: []string{"zeta-2", "zeta-1", "zeta-1"}},
		"alpha": {BaseURL: "https://alpha.example/v1", APIKey: "k", Models: []string{"alpha-1"}},
	}
	ag, err := testNew(t, &cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer ag.Close()

	view, err := ag.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got := make(map[string]string, len(view.Catalog.Providers))
	for _, provider := range view.Catalog.Providers {
		got[provider.ID] = strings.Join(provider.Models, ",")
	}
	if got["alpha"] != "alpha-1" || got["zeta"] != "zeta-1,zeta-2" {
		t.Fatalf("configured provider models = %+v", got)
	}
	// The active model is bound to the unscoped top-level endpoint, so it is
	// published under the fallback id and stays visible in the picker.
	if got[defaultProviderID] != "catalog-model" {
		t.Fatalf("active model not published: %+v", got)
	}
	var ids []string
	for _, provider := range view.Catalog.Providers {
		ids = append(ids, provider.ID)
	}
	if !sort.StringsAreSorted(ids) {
		t.Fatalf("catalog providers not sorted by id: %v", ids)
	}
}

type streamUsageTransport struct{}

func (streamUsageTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	var body struct {
		Options *struct {
			IncludeUsage bool `json:"include_usage"`
		} `json:"stream_options"`
	}
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		return nil, err
	}
	frames := `data: {"choices":[{"delta":{"content":"answer"},"finish_reason":"stop"}]}` + "\n\n"
	if body.Options != nil && body.Options.IncludeUsage {
		frames += `data: {"choices":[],"usage":{"prompt_tokens":100,"completion_tokens":20,"prompt_tokens_details":{"cached_tokens":40}}}` + "\n\n"
	}
	frames += "data: [DONE]\n\n"
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(frames))}, nil
}

func TestChatUsageReachesSessionAndGoal(t *testing.T) {
	a, _, cfg := newJournalAgent(t, true)
	journalGoal(t, a)
	client, e := llm.NewClient(llm.Config{BaseURL: "https://example.invalid/v1", Model: cfg.Model, OneAttempt: true, HTTPClient: &http.Client{Transport: streamUsageTransport{}}})
	if e != nil {
		t.Fatal(e)
	}
	call, e := llm.NewPreparedCall(client, client.Name(), client.Endpoint(), journalRequest())
	if e != nil {
		t.Fatal(e)
	}
	_, e = a.streamPrepared(context.Background(), "main", call, requestJournalMetadata{Config: cfg.Clone()}, nil, nil)
	if e != nil {
		t.Fatal(e)
	}
	usage := a.Usage()
	a.mu.Lock()
	goal := protocol.CloneGoal(a.conversation.durable.Goal)
	a.mu.Unlock()
	if usage.InputTokens != 100 || usage.OutputTokens != 20 || goal.TokensUsed != 80 || goal.TokensEstimated {
		t.Fatalf("standard usage lost: usage=%+v goal=%+v; want input=100 output=20 goal=80 authoritative", usage, goal)
	}
}

type streamEOFTransport struct {
	wire  string
	calls int
}

func (r *streamEOFTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	r.calls++
	frames := ""
	if r.calls > 1 {
		if r.wire == "responses" {
			frames = `data: {"type":"response.completed","response":{"status":"completed"}}` + "\n\n"
		} else {
			frames = `data: {"type":"message_stop"}` + "\n\n"
		}
	}
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(frames))}, nil
}

func TestRuntimeRetriesEmptyWireEOF(t *testing.T) {
	for _, wire := range []string{"responses", "anthropic"} {
		t.Run(wire, func(t *testing.T) {
			a, _, cfg := newJournalAgent(t, true)
			transport := &streamEOFTransport{wire: wire}
			client, e := llm.NewClient(llm.Config{BaseURL: "https://example.invalid/v1", Model: cfg.Model, Wire: wire, OneAttempt: true, HTTPClient: &http.Client{Transport: transport}})
			if e != nil {
				t.Fatal(e)
			}
			call, e := llm.NewPreparedCall(client, client.Name(), client.Endpoint(), journalRequest())
			if e != nil {
				t.Fatal(e)
			}
			_, e = a.streamPrepared(context.Background(), "main", call, requestJournalMetadata{Config: cfg.Clone()}, nil, nil)
			if e != nil || transport.calls != 2 {
				t.Fatalf("runtime stopped before viable retry: requests=%d error=%v", transport.calls, e)
			}
		})
	}
}

func TestStreamPreparedChecksGoalBeforeEachAttempt(t *testing.T) {
	for _, limit := range []string{"tokens", "calls"} {
		t.Run(limit, func(t *testing.T) {
			a, _, cfg := newJournalAgent(t, true)
			journalGoal(t, a)
			if limit == "tokens" {
				_, err := a.changeGoal(func(g *protocol.Goal) (*protocol.Goal, error) { g.TokenBudget = 1; return g, nil })
				if err != nil {
					t.Fatal(err)
				}
			} else {
				a.services.cfg.MaxTurns = 1
			}
			calls := 0
			provider := &childRuntimeTestProvider{name: "goal-retry", stream: func(context.Context, llm.CompletionRequest, func(string)) (llm.StreamResult, error) {
				calls++
				return llm.StreamResult{PromptTokens: 10, PromptReported: true, CompletionReported: true}, &llm.RetryableError{Err: errors.New("temporary"), RetryAfter: time.Millisecond}
			}}
			call, err := llm.NewPreparedCall(provider, provider.Name(), "", journalRequest())
			if err != nil {
				t.Fatal(err)
			}
			_, err = a.streamPrepared(context.Background(), "main", call, requestJournalMetadata{Config: cfg.Clone()}, nil, nil)
			if !errors.Is(err, errGoalStopped) || calls != 1 {
				t.Fatalf("calls=%d err=%v", calls, err)
			}
			a.mu.Lock()
			goal := protocol.CloneGoal(a.conversation.durable.Goal)
			a.mu.Unlock()
			if goal.Status != protocol.GoalBudgetLimited || goal.ModelCalls != 1 || goal.TokensUsed != 10 {
				t.Fatalf("goal=%+v", goal)
			}
			if err := a.persistenceFailure(); err != nil {
				t.Fatalf("budget stop poisoned journal: %v", err)
			}
		})
	}
}

func TestStreamPreparedRetryDoesNotApplyPendingGoalEdit(t *testing.T) {
	a, _, cfg := newJournalAgent(t, true)
	journalGoal(t, a)
	_, err := a.changeGoal(func(g *protocol.Goal) (*protocol.Goal, error) { g.PendingObjective = "new objective"; return g, nil })
	if err != nil {
		t.Fatal(err)
	}
	provider := &journalRetryProvider{}
	call, err := llm.NewPreparedCall(provider, provider.Name(), "", journalRequest())
	if err != nil {
		t.Fatal(err)
	}
	_, err = a.streamPrepared(context.Background(), "main", call, requestJournalMetadata{Config: cfg.Clone()}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	a.mu.Lock()
	goal := protocol.CloneGoal(a.conversation.durable.Goal)
	a.mu.Unlock()
	if goal.PendingObjective != "new objective" || goal.Objective != "finish" || provider.calls.Load() != 2 {
		t.Fatalf("retry applied pending step edit: %+v", goal)
	}
}

func TestGoalRuntimeRetryBudgetStopsWithoutTurnFailure(t *testing.T) {
	calls := 0
	provider := &childRuntimeTestProvider{name: "runtime-retry-budget", stream: func(context.Context, llm.CompletionRequest, func(string)) (llm.StreamResult, error) {
		calls++
		return llm.StreamResult{PromptTokens: 10, PromptReported: true, CompletionReported: true}, &llm.RetryableError{Err: errors.New("temporary"), RetryAfter: time.Millisecond}
	}}
	a, _ := newChildRuntimeTestAgent(t, provider)
	budget := int64(1)
	submitGoalTestCommand(t, a, "retry-create", "set", "keep working", &budget)
	view := waitGoalTestState(t, a, protocol.GoalBudgetLimited)
	if calls != 1 || view.Goal.ModelCalls != 1 || view.LastTurn == nil || view.LastTurn.Status != protocol.TurnSucceeded {
		t.Fatalf("retry budget result: calls=%d goal=%+v turn=%+v", calls, view.Goal, view.LastTurn)
	}
}
