package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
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
	"ccdp/internal/prompt"
	"ccdp/internal/protocol"
	"ccdp/internal/session"
	"ccdp/internal/session/archive"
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

func frozenProviderRegistry(model string) *llm.ModelRegistry {
	r := llm.NewModelRegistry()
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
	models := llm.NewModelRegistry()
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
	models := llm.NewModelRegistry()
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
	models := llm.NewModelRegistry()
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
	registry := llm.NewModelRegistry()
	first, err := providerBinding(cfg, registry, cfg.Model, 1)
	if err != nil {
		t.Fatal(err)
	}
	if first.routeKind != "http" || first.endpoint != cfg.BaseURL {
		t.Fatalf("first binding = %s/%s/%s", first.client.Name(), first.endpoint, first.routeKind)
	}
	cfg.BaseURL = "https://second.example/v1"
	second, err := providerBinding(cfg, registry, cfg.Model, 1)
	if err != nil {
		t.Fatal(err)
	}
	if second.routeKind != "http" || second.endpoint != cfg.BaseURL || second.client == first.client {
		t.Fatalf("stale generated adapter reused: first=%p/%s second=%p/%s", first.client, first.endpoint, second.client, second.endpoint)
	}
	if got, ok := registry.ResolveDefault(cfg.Model, llm.HTTPBinding{Endpoint: cfg.BaseURL, APIKey: cfg.APIKey, Wire: second.wire}); !ok || got != second.client {
		t.Fatalf("registry did not retain refreshed default binding: %v %v", got, ok)
	}

	// A wire-only change keeps the endpoint and credential but must not keep the
	// adapter: the previous wire format would be sent to the same URL.
	cfg.WireAPI = "responses"
	cfg.Providers = nil
	third, err := providerBinding(cfg, registry, cfg.Model, 1)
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

func TestProviderContentSurvivesDurableRequestReconstruction(t *testing.T) {
	a := newAgentForTest(t)
	defer a.Close()
	original := messages.Message{Role: messages.RoleAssistant, Content: "before tool", ReasoningContent: "reason", ProviderOrigin: "stable-source", ProviderWire: "anthropic", ProviderContent: []json.RawMessage{
		json.RawMessage(`{"type":"thinking","thinking":"reason","signature":"signed"}`),
		json.RawMessage(`{"type":"redacted_thinking","data":"opaque"}`),
		json.RawMessage(`{"type":"text","text":"before tool"}`),
		json.RawMessage(`{"type":"tool_use","id":"call","name":"Read","input":{"file_path":"a"}}`),
	}, ToolCalls: []messages.ToolCall{{ID: "call", Name: "Read", Arguments: map[string]any{"file_path": "a"}}}}
	stored, err := messageToSession(original)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(stored)
	if err != nil {
		t.Fatal(err)
	}
	var disk session.Message
	if err = json.Unmarshal(encoded, &disk); err != nil {
		t.Fatal(err)
	}
	restored, err := session.DecodeMessage(disk)
	if err != nil {
		t.Fatal(err)
	}
	history := messages.Clone([]messages.Message{restored, messages.NewToolResult(original.ToolCalls[0], "contents", false)})
	cfg := a.configSnapshot()
	cfg.WireAPI = "anthropic"
	req, buildErr := prompt.Build(cfg, cfg.Model, "test", history, nil, a.frozenImageBytes)
	if buildErr != nil {
		t.Fatal(buildErr)
	}
	found := false
	for _, message := range req.Messages {
		if message.Role == "assistant" {
			found = true
			if message.ProviderOrigin != "stable-source" || message.ProviderWire != "anthropic" || !reflect.DeepEqual(message.ProviderContent, original.ProviderContent) {
				t.Fatalf("reconstructed request lost blocks: %+v", message)
			}
		}
	}
	if !found {
		t.Fatal("missing assistant")
	}
	stored.ProviderContent[0][0] = 'x'
	disk.ProviderContent[1][0] = 'x'
	restored.ProviderContent[2][0] = 'x'
	if !json.Valid(original.ProviderContent[0]) || !json.Valid(history[0].ProviderContent[1]) || !json.Valid(history[0].ProviderContent[2]) {
		t.Fatal("provider blocks alias session/history copies")
	}
}

func TestCompactionPreservesIncompleteProviderToolRound(t *testing.T) {
	history := []messages.Message{{Role: messages.RoleUser, Content: "old"}, {Role: messages.RoleAssistant, Content: "old answer"}, {Role: messages.RoleUser, Content: "new"}, {Role: messages.RoleAssistant, ProviderWire: "anthropic", ProviderContent: []json.RawMessage{json.RawMessage(`{"type":"thinking","thinking":"step","signature":"signed"}`)}, ToolCalls: []messages.ToolCall{{ID: "a"}, {ID: "b"}}}, {Role: messages.RoleTool, ToolCallID: "a", Content: "only first result"}}
	cut := compactCut(history, 0, 0)
	if cut > 3 {
		t.Fatalf("cut %d split pending tool round", cut)
	}
}

type opaqueRoundProvider struct{ calls atomic.Int32 }

func (p *opaqueRoundProvider) Name() string { return "opaque-round-provider" }

func (p *opaqueRoundProvider) Stream(_ context.Context, _ llm.CompletionRequest, _ func(string)) (llm.StreamResult, error) {
	if p.calls.Add(1) == 1 {
		return llm.StreamResult{Text: "before tool", Reasoning: "reason", ProviderOrigin: "stable-source", ProviderWire: "anthropic", ProviderContent: []json.RawMessage{
			json.RawMessage(`{"type":"thinking","thinking":"reason","signature":"signed"}`), json.RawMessage(`{"type":"redacted_thinking","data":"opaque"}`), json.RawMessage(`{"type":"text","text":"before tool"}`), json.RawMessage(`{"type":"tool_use","id":"read","name":"Read","input":{"file_path":"input.txt"}}`),
		}, ToolCalls: []llm.ToolCall{{ID: "read", Type: "function", Function: llm.Function{Name: "Read", Arguments: llm.ArgumentsJSON(`{"file_path":"input.txt"}`)}}}, FinishReason: "tool_calls"}, nil
	}
	return llm.StreamResult{Text: "done", FinishReason: "stop"}, nil
}

func TestProviderContentAgentResumeAndFork(t *testing.T) {
	provider := &opaqueRoundProvider{}
	a := newJournalRuntimeAgent(t, provider)
	cfg := a.configSnapshot()
	if err := os.WriteFile(filepath.Join(cfg.Workspace, "input.txt"), []byte("contents"), 0600); err != nil {
		t.Fatal(err)
	}
	formalCompletionTurn(t, a, "opaque-round", "read input.txt")
	if provider.calls.Load() != 2 {
		t.Fatalf("tool round did not continue: %d", provider.calls.Load())
	}
	child, err := a.Fork(-1)
	if err != nil {
		t.Fatal(err)
	}
	originalID := a.SessionID()
	if err := a.CloseContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{originalID, child} {
		snapshot, err := archive.Load(cfg.SessionDir, id)
		if err != nil {
			t.Fatal(err)
		}
		cfg.SessionID = id
		registry := llm.NewModelRegistry()
		registry.Register(provider)
		registry.Route(cfg.Model, provider.Name())
		resumed, err := newAgentWithOptions(&cfg, snapshot, Options{EffectiveConfigFrozen: true, ProviderRegistry: registry})
		if err != nil {
			t.Fatal(err)
		}
		req, buildErr := prompt.Build(cfg, cfg.Model, "resumed", resumed.History(), nil, resumed.frozenImageBytes)
		if buildErr != nil {
			t.Fatal(buildErr)
		}
		found := false
		for _, message := range req.Messages {
			if len(message.ProviderContent) > 0 {
				found = true
				if message.ProviderOrigin != "stable-source" || message.ProviderWire != "anthropic" || len(message.ProviderContent) != 4 || !strings.Contains(string(message.ProviderContent[0]), "signed") || !strings.Contains(string(message.ProviderContent[1]), "opaque") {
					t.Fatalf("resume/fork lost ordered provider blocks: %+v", message)
				}
			}
		}
		if !found {
			t.Fatalf("session %s lost provider blocks", id)
		}
		_ = resumed.CloseContext(context.Background())
	}
}

func TestHistorySanitizerKeepsOpaqueToolRoundPaired(t *testing.T) {
	raw := []json.RawMessage{json.RawMessage(`{"type":"thinking","thinking":"plan","signature":"signed"}`), json.RawMessage(`{"type":"tool_use","id":"kept","name":"Read","input":{}}`)}
	history := []messages.Message{{Role: messages.RoleUser, Content: "complete prefix"}, {Role: messages.RoleAssistant, ProviderWire: "anthropic", ProviderContent: raw, ToolCalls: []messages.ToolCall{{ID: "kept", Name: "Read"}}}}
	got := prompt.SanitizeToolPairs(history)
	if len(got) != 3 || got[2].ToolCallID != "kept" || !reflect.DeepEqual(got[1].ProviderContent, raw) {
		t.Fatalf("sanitizer damaged opaque tool round: %+v", got)
	}
	forked := cloneForkHistory(history)
	if len(forked) != 1 {
		t.Fatalf("fork kept incomplete signed tool round: %+v", forked)
	}
	history = append(history, messages.Message{Role: messages.RoleTool, ToolCallID: "kept", Content: "result"})
	forked = cloneForkHistory(history)
	if len(forked) != 3 || !reflect.DeepEqual(forked[1].ProviderContent, raw) {
		t.Fatalf("fork changed complete signed tool round: %+v", forked)
	}
}

func TestProviderContextBudgetAndAdapterRefresh(t *testing.T) {
	cfg := isolatedTestConfig(t, "base-model")
	cfg.ContextWindow = 200000
	cfg.Providers = map[string]config.ProviderConfig{"other": {Models: []string{"step-5-preview", "small-model"}, ContextWindow: 800000, ContextWindows: map[string]int{"step-5-preview": 1000000, "small-model": 128000}}}
	registry := llm.NewModelRegistry()
	for _, tc := range []struct {
		model  string
		window int
	}{{"step-5-preview", 1000000}, {"base-model", 200000}, {"small-model", 128000}, {"step-5-preview", 1200000}} {
		if tc.window == 1200000 {
			p := cfg.Providers["other"]
			p.ContextWindows[tc.model] = tc.window
			cfg.Providers["other"] = p
		}
		route, err := providerBinding(cfg, registry, tc.model, 1)
		if err != nil {
			t.Fatal(err)
		}
		caps, _ := llm.ProviderCapabilitiesOf(route.client)
		if caps.ContextWindow != tc.window {
			t.Fatalf("%s: %d != %d", tc.model, caps.ContextWindow, tc.window)
		}
	}
	if cfg.ContextWindow != 200000 {
		t.Fatal("mutated fallback")
	}
}

func TestModelSwitchUpdatesContextDisplayWithoutChangingFallback(t *testing.T) {
	a := newRuntimeAgent(t)
	a.mu.Lock()
	a.services.cfg.Providers = map[string]config.ProviderConfig{"other": {Models: []string{"step-5-preview", "small-model"}, ContextWindow: 800000, ContextWindows: map[string]int{"step-5-preview": 1000000, "small-model": 128000}}}
	a.services.baseCfg.Providers = a.services.cfg.Providers
	fallback := a.services.cfg.ContextWindow
	original := a.services.cfg.Model
	a.mu.Unlock()
	for i, model := range []string{"step-5-preview", original} {
		cmd := protocol.NewSetModel(protocol.CommandID([]string{"large", "back"}[i]), protocol.SessionID(a.SessionID()), model)
		if r := a.applyCommand(cmd); r.Rejected() {
			t.Fatal(r.Error)
		}
		want := fallback
		if i == 0 {
			want = 1000000
		}
		if got := a.settingsSnapshotLocked().ContextWindow; got != want {
			t.Fatalf("display %d != %d", got, want)
		}
		saved := a.sessionSettingsLocked()
		if saved.ContextWindow != fallback || saved.EffectiveContextWindow != want {
			t.Fatalf("persisted windows: %d/%d", saved.ContextWindow, saved.EffectiveContextWindow)
		}
	}
}

func TestConfiguredModelRemainsInCatalogAfterSwitch(t *testing.T) {
	a := newRuntimeAgent(t)
	a.mu.Lock()
	original := a.services.cfg.Model
	a.services.cfg.Providers = map[string]config.ProviderConfig{"other": {Models: []string{"other-model"}}}
	a.services.baseCfg.Providers = a.services.cfg.Providers
	a.mu.Unlock()
	for i, model := range []string{"other-model", original, "other-model"} {
		cmd := protocol.NewSetModel(protocol.CommandID(fmt.Sprintf("catalog-switch-%d", i)), protocol.SessionID(a.SessionID()), model)
		if r := a.applyCommand(cmd); r.Rejected() {
			t.Fatal(r.Error)
		}
		catalog := a.catalogSnapshotLocked()
		seen := map[string]bool{}
		for _, provider := range catalog.Providers {
			for _, name := range provider.Models {
				seen[name] = true
			}
		}
		if !seen[original] || !seen["other-model"] {
			t.Fatalf("switch to %s lost choices: %v", model, seen)
		}
	}
}

func TestQualifiedProviderSwitchKeepsDistinctModels(t *testing.T) {
	cfg := isolatedTestConfig(t, "first/same")
	cfg.Providers = map[string]config.ProviderConfig{
		"first":  {BaseURL: "https://first.example/v1", WireAPI: "responses", ModelConfigs: map[string]config.ModelConfig{"same": {ContextWindow: 1000000}}},
		"second": {BaseURL: "https://second.example/v1", WireAPI: "chat", ModelConfigs: map[string]config.ModelConfig{"same": {ContextWindow: 128000}}},
	}
	a, err := testNew(t, &cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	for i, model := range []string{"second/same", "first/same"} {
		r := a.applyCommand(protocol.NewSetModel(protocol.CommandID(fmt.Sprintf("qualified-%d", i)), protocol.SessionID(a.SessionID()), model))
		if r.Rejected() {
			t.Fatal(r.Error)
		}
		if a.modelsState.activeBinding.client.Name() != model {
			t.Fatal("registry alias collision")
		}
		caps, _ := llm.ProviderCapabilitiesOf(a.modelsState.activeBinding.client)
		if caps.ContextWindow != cfg.ContextWindowFor(model) {
			t.Fatal("wrong context")
		}
		seen := map[string]bool{}
		for _, p := range a.catalogSnapshotLocked().Providers {
			for _, m := range p.Models {
				seen[m] = true
			}
		}
		if len(seen) != 2 || !seen["first/same"] || !seen["second/same"] {
			t.Fatalf("catalog %v", seen)
		}
	}
}

// These tests exercise the production compaction/fork paths with a real
// Agent, then fail only the RequestPrepared fact. The provider must not run,
// and neither operation may take its old best-effort mutation path.
func TestCompactJournalAdmissionFailureLeavesHistoryUntouched(t *testing.T) {
	provider := &requestJournalGateProvider{}
	a := newJournalRuntimeAgent(t, provider)
	a.services.cfg.KeepAfterCompact = 4
	for i := 0; i < 7; i++ {
		if err := a.appendHistory(messages.Message{Role: messages.RoleUser, Content: "history entry"}); err != nil {
			t.Fatal(err)
		}
	}
	before := a.History()

	installRequestPreparedFailure(t, a)
	a.compactContext(context.Background())

	if got := a.History(); !reflect.DeepEqual(got, before) {
		t.Fatalf("compaction changed history after journal failure:\n got=%+v\nwant=%+v", got, before)
	}
	if got := provider.calls.Load(); got != 0 {
		t.Fatalf("provider ran after RequestPrepared failure: %d calls", got)
	}
	if !errors.Is(a.persistenceFailure(), session.ErrPersistenceFailed) {
		t.Fatalf("journal failure was not retained: %v", a.persistenceFailure())
	}
}

func TestForkJournalAdmissionFailureDoesNotCreateChild(t *testing.T) {
	provider := &requestJournalGateProvider{}
	a := newJournalRuntimeAgent(t, provider)
	if err := a.appendHistory(messages.Message{Role: messages.RoleUser, Content: "keep"}); err != nil {
		t.Fatal(err)
	}
	if err := a.appendHistory(messages.Message{Role: messages.RoleAssistant, Content: "abandoned"}); err != nil {
		t.Fatal(err)
	}
	before, _, err := archive.List(a.services.cfg.SessionDir)
	if err != nil {
		t.Fatal(err)
	}

	installRequestPreparedFailure(t, a)
	_, err = a.Fork(1)
	var journalErr *requestJournalFailure
	if err == nil || !errors.As(err, &journalErr) {
		t.Fatalf("fork error = %v, want request journal failure", err)
	}
	after, _, err := archive.List(a.services.cfg.SessionDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != len(before) {
		t.Fatalf("fork created session after journal failure: before=%d after=%d", len(before), len(after))
	}
	if got := provider.calls.Load(); got != 0 {
		t.Fatalf("provider ran after RequestPrepared failure: %d calls", got)
	}
}

func installRequestPreparedFailure(t *testing.T, a *Agent) {
	t.Helper()
	p := a.persistenceHandle()
	if p == nil {
		t.Fatal("agent persistence is unavailable")
	}
	backend := journalBackend(t, p)
	backend.mu.Lock()
	backend.store = requestJournalFailEventStore{Store: backend.store, event: session.EventTypeRequestPrepared}
	backend.mu.Unlock()
}

// Use the same API model ID on both endpoints so a registry collision or
// stale primary request is observable on the wire.
func TestFallbackUsesOwnProfileAndRestoresPrimary(t *testing.T) {
	var attempts atomic.Int32
	var primary, backup fakeLLM
	server := func(key string, target *fakeLLM) string {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer "+key {
				t.Error("request used the wrong provider credential")
			}
			if target == &primary && attempts.Add(1) <= runtimeProviderMaxRetries+1 {
				http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
				return
			}
			target.handler(w, r)
		}))
		t.Cleanup(srv.Close)
		return srv.URL
	}
	cfg := isolatedTestConfig(t, "p/same")
	cfg.FallbackModel = "b/same"
	cfg.ReasoningEffort = "high"
	cfg.Providers = map[string]config.ProviderConfig{
		"p": {BaseURL: server("main", &primary), APIKey: "main", WireAPI: "chat", ModelConfigs: map[string]config.ModelConfig{"same": {ContextWindow: 100000, SupportedReasoningEfforts: []string{"high"}}}},
		"b": {BaseURL: server("backup", &backup), APIKey: "backup", WireAPI: "chat", ModelConfigs: map[string]config.ModelConfig{"same": {ContextWindow: 64000, MaxOutputTokens: 4096, SupportedReasoningEfforts: []string{"low"}}}},
	}
	a, err := testNew(t, &cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	for _, id := range []string{"one", "two"} {
		receipt, err := a.Submit(context.Background(), protocol.NewSubmitInput(protocol.CommandID(id), protocol.SessionID(a.SessionID()), protocol.InputID(id), "hello", protocol.InputSteer))
		if err != nil || receipt.Rejected() {
			t.Fatalf("submit: %+v %v", receipt, err)
		}
		if v := waitJournalRuntimeIdle(t, a); v.LastTurn.Status != protocol.TurnSucceeded {
			t.Fatalf("turn %s: %+v", id, v.LastTurn)
		}
	}
	check := func(f *fakeLLM, effort string, limit int) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if len(f.requests) != 1 {
			t.Fatalf("expected one successful %s request, got %d", effort, len(f.requests))
		}
		q := f.requests[0]
		if q["model"] != "same" || q["reasoning_effort"] != effort || q["max_tokens"] != float64(limit) {
			t.Fatalf("expected %s/%d, got model=%v effort=%v max_tokens=%v", effort, limit, q["model"], q["reasoning_effort"], q["max_tokens"])
		}
	}
	check(&backup, "low", 4096)
	check(&primary, "high", config.DefaultMaxOutputTokens)
}
