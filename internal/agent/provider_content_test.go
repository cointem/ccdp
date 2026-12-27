package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"ccdp/internal/config"
	"ccdp/internal/llm"
	"ccdp/internal/messages"
	"ccdp/internal/prompt"
	"ccdp/internal/protocol"
	"ccdp/internal/session"
	"ccdp/internal/session/archive"
)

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
