package agent

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"ccdp/internal/config"
	"ccdp/internal/hooks"
	"ccdp/internal/llm"
	"ccdp/internal/messages"
	"ccdp/internal/plugin"
	"ccdp/internal/protocol"
	"ccdp/internal/session"
	"ccdp/internal/tools"
	"ccdp/internal/workspace"
)

// TestTurnDoneIsAnIdleBoundary uses the typed terminal update itself as the
// synchronization barrier. At that point the snapshot must already contain
// the terminal outcome, and commands submitted immediately afterward must not
// be rejected merely because an internal terminal publisher is still settling.
func TestTurnDoneIsAnIdleBoundary(t *testing.T) {
	f := &fakeLLM{script: []string{"text:done"}}
	ag, _ := newTestAgent(t, f)
	go ag.Run()

	sub, err := ag.Watch(context.Background(), protocol.Cursor{})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	if first, ok := <-sub.Updates(); !ok || first.Type != protocol.UpdateSnapshot {
		t.Fatalf("initial watch update = %#v, ok=%v", first, ok)
	}

	cmd := protocol.NewSubmitInput("lifecycle-submit", protocol.SessionID(ag.SessionID()), "lifecycle-input", "finish", protocol.InputSteer)
	if receipt, err := ag.Submit(context.Background(), cmd); err != nil || receipt.Rejected() {
		t.Fatalf("submit: receipt=%+v err=%v", receipt, err)
	}

	var done protocol.EventView
	sawFinalizing := false
	deadline := time.After(5 * time.Second)
	for {
		select {
		case update, ok := <-sub.Updates():
			if !ok {
				t.Fatal("watch closed before TurnDone")
			}
			if update.State != nil {
				if update.State.Phase == protocol.PhaseFinalizing {
					sawFinalizing = true
				}
				for _, item := range update.State.Transcript {
					if item.Kind == "turn_summary" && update.State.Phase == protocol.PhaseStreaming {
						t.Fatal("completed turn still advertises streaming")
					}
				}
			}
			if update.Type == protocol.UpdateStream && update.Event != nil && update.Event.Kind == protocol.EventTurnDone {
				done = *update.Event
				goto terminal
			}
		case <-deadline:
			t.Fatal("typed Watch did not deliver TurnDone")
		}
	}

terminal:
	if !sawFinalizing {
		t.Fatal("turn did not publish its finalization phase")
	}
	if done.TurnID == "" {
		t.Fatalf("TurnDone has no turn identity: %+v", done)
	}
	view, err := ag.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if view.Busy || view.LastTurn == nil || view.LastTurn.TurnID != done.TurnID || view.LastTurn.Status != protocol.TurnSucceeded {
		t.Fatalf("snapshot at TurnDone boundary = %+v, event=%+v", view, done)
	}
	if len(view.Transcript) == 0 || view.Transcript[len(view.Transcript)-1].Kind != "turn_summary" || view.Transcript[len(view.Transcript)-1].DurationMs <= 0 {
		t.Fatalf("completed turn omitted its durable elapsed time: %+v", view.Transcript)
	}

	// Exercise both an ordinary safety command and the asynchronous fork path
	// at the exact terminal boundary. Neither may report the old turn as busy.
	sandboxCmd := protocol.Command{ID: "lifecycle-sandbox", SessionID: protocol.SessionID(ag.SessionID()), Type: protocol.CommandSetSandboxPolicy,
		SandboxPolicy: &protocol.SetSandboxPolicy{Policy: protocol.SandboxPolicy{AdditionalDirectories: []string{t.TempDir()}}}}
	if receipt, err := ag.Submit(context.Background(), sandboxCmd); err != nil || receipt.Rejected() {
		t.Fatalf("sandbox immediately after TurnDone = %+v", receipt)
	}
	forkCmd := protocol.Command{ID: "lifecycle-fork", SessionID: protocol.SessionID(ag.SessionID()), Type: protocol.CommandFork,
		Fork: &protocol.Fork{Count: -1}}
	if receipt, err := ag.Submit(context.Background(), forkCmd); err != nil || receipt.Rejected() {
		t.Fatalf("fork immediately after TurnDone = %+v", receipt)
	}
}

func TestTurnAdmissionCancellationIsNotClearedByRunTurn(t *testing.T) {
	for _, tc := range []struct {
		name string
		stop bool
	}{
		{name: "interrupt", stop: false},
		{name: "stop", stop: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				writeSSE(w, `{"choices":[{"delta":{"content":"must not run"},"finish_reason":"stop"}]}`)
				writeSSE(w, `[DONE]`)
			}))
			defer server.Close()

			ag := newRuntimeAgent(t)
			client, err := llm.NewClient(llm.Config{BaseURL: server.URL, APIKey: "cancel-key", Model: "cancel-model", Timeout: time.Minute})
			if err != nil {
				t.Fatal(err)
			}
			ag.mu.Lock()
			binding := modelBinding{model: "cancel-model", provider: client.Name(), endpoint: server.URL, client: client, version: 1}
			ag.services.client = client
			ag.modelsState.primaryBinding = binding
			ag.modelsState.activeModel = "cancel-model"
			// This locked state is the deterministic barrier between input
			// admission and the new goroutine's first cancellation check.
			ag.modelsState.activeBinding = binding
			ag.turn.interruptFlag = true
			ag.mu.Unlock()

			input := newTurnInput(protocol.InputID("cancel-"+tc.name), "cancel immediately", protocol.InputSteer, time.Now().UTC())
			input.historyAppended = true
			ag.startTurnInput(input)
			deadline := time.After(5 * time.Second)
			for {
				select {
				case ev := <-watchTestEvents(t, ag):
					if ev.Kind != protocol.EventTurnDone {
						continue
					}
					if got := requests.Load(); got != 0 {
						t.Fatalf("provider ran after %s admission cancellation: %d requests", tc.name, got)
					}
					view, snapshotErr := ag.Snapshot(context.Background())
					if snapshotErr != nil {
						t.Fatal(snapshotErr)
					}
					if view.LastTurn == nil || view.LastTurn.Status != protocol.TurnCancelled {
						t.Fatalf("%s cancellation outcome = %+v", tc.name, view.LastTurn)
					}
					return
				case <-deadline:
					t.Fatalf("%s cancelled turn did not complete", tc.name)
				}
			}
		})
	}
}

func TestTurnCommitFailurePublishesFailedTerminalOutcome(t *testing.T) {
	ag := newJournalRuntimeAgent(t, &formalCompletionProvider{})
	p := ag.persistenceHandle()
	backend := journalBackend(t, p)
	backend.mu.Lock()
	backend.store = requestJournalFailEventStore{Store: backend.store, event: session.EventTypeTurnFinished}
	backend.mu.Unlock()
	submitJournalRuntimeInput(t, ag)
	view := waitJournalRuntimeIdle(t, ag)
	if view.Busy || view.LastTurn == nil || view.LastTurn.Status != protocol.TurnFailed || view.LastTurn.Error == "" {
		t.Fatalf("TurnFinished commit failure outcome = %+v", view.LastTurn)
	}
}

func TestCancellationReachesPreparationHook(t *testing.T) {
	for _, kind := range []protocol.CommandType{protocol.CommandInterrupt, protocol.CommandStop} {
		t.Run(string(kind), func(t *testing.T) {
			provider := &formalCompletionProvider{}
			ag := formalHookAgent(t, provider, hooks.HookSpec{Command: "printf ready > hook-started; exec sleep 60"})
			events := watchTestEvents(t, ag)
			submitJournalRuntimeInput(t, ag)
			deadline := time.Now().Add(5 * time.Second)
			for {
				if _, err := os.Stat(filepath.Join(ag.services.cfg.Workspace, "hook-started")); err == nil {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("preparation hook did not start")
				}
				time.Sleep(5 * time.Millisecond)
			}
			receipt, err := ag.Submit(context.Background(), protocol.Command{ID: "cancel-preparation", SessionID: protocol.SessionID(ag.SessionID()), Type: kind})
			if err != nil || receipt.Rejected() {
				t.Fatalf("cancel: %+v, %v", receipt, err)
			}
			drainUntil(t, events, 5*time.Second, func(e protocol.EventView) bool { return e.Kind == protocol.EventTurnDone })
			view, err := ag.Snapshot(context.Background())
			if err != nil || view.LastTurn == nil || view.LastTurn.Status != protocol.TurnCancelled {
				t.Fatalf("preparation cancellation: %+v, %v", view.LastTurn, err)
			}
			if got := provider.requestsCount(); got != 0 {
				t.Fatalf("cancelled hook still reached model: %d", got)
			}
		})
	}
}

func queuePreparationInputs(t *testing.T, a *Agent, inputs ...protocol.InputStrategy) {
	t.Helper()
	a.mu.Lock()
	a.turn.busy = true
	a.mu.Unlock()
	defer func() { a.mu.Lock(); a.turn.busy = false; a.mu.Unlock() }()
	for i, strategy := range inputs {
		id := protocol.InputID(string(rune('a' + i)))
		receipt := a.applySubmitInput(protocol.NewSubmitInput(protocol.CommandID(id), "", id, string(id), strategy))
		if receipt.Rejected() {
			t.Fatal(receipt.Error)
		}
	}
}

func TestStepPreparationClaimsOneSteerAcrossRepeatedIntake(t *testing.T) {
	provider := &childRuntimeTestProvider{name: "prepare-input", stream: func(context.Context, llm.CompletionRequest, func(string)) (llm.StreamResult, error) {
		return llm.StreamResult{}, nil
	}}
	a := newJournalRuntimeAgent(t, provider)
	queuePreparationInputs(t, a, protocol.InputMessage, protocol.InputSteer, protocol.InputSteer, protocol.InputMessage)
	state := stepPreparation{}
	if err := a.consumeStepInputs(&state); err != nil {
		t.Fatal(err)
	}
	if err := a.consumeStepInputs(&state); err != nil {
		t.Fatal(err)
	}
	if !state.steerClaimed {
		t.Fatal("steer was not claimed")
	}
	a.mu.Lock()
	pending := a.conversation.durable.PendingInputViews()
	a.mu.Unlock()
	if len(pending) != 1 || pending[0].ID != "c" {
		t.Fatalf("pending=%+v", pending)
	}
	history := a.History()
	if len(history) != 3 || history[0].Content != "a" || history[1].Content != "d" || history[2].Content != "b" {
		t.Fatalf("history=%+v", history)
	}
}

func TestStepPreparationDoesNotSkipFollowupToClaimSteer(t *testing.T) {
	provider := &childRuntimeTestProvider{name: "prepare-order", stream: func(context.Context, llm.CompletionRequest, func(string)) (llm.StreamResult, error) {
		return llm.StreamResult{}, nil
	}}
	a := newJournalRuntimeAgent(t, provider)
	queuePreparationInputs(t, a, protocol.InputFollowup, protocol.InputSteer, protocol.InputMessage)
	state := stepPreparation{}
	if err := a.consumeStepInputs(&state); err != nil {
		t.Fatal(err)
	}
	if state.steerClaimed {
		t.Fatal("steer overtook followup")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	reason, err := a.waitAgentEvent(ctx)
	if err != nil || reason != "no_pending_work" {
		t.Fatalf("wait=%s %v", reason, err)
	}
	a.mu.Lock()
	pending := a.conversation.durable.PendingInputViews()
	a.mu.Unlock()
	if len(pending) != 2 || pending[0].ID != "a" || pending[1].ID != "b" {
		t.Fatalf("pending=%+v", pending)
	}
}

func TestParentWaitingForChildReleasesStepSnapshot(t *testing.T) {
	childStarted := make(chan struct{})
	finishChild := make(chan struct{})
	provider := &childRuntimeTestProvider{name: "step-wait"}
	provider.stream = func(ctx context.Context, req llm.CompletionRequest, _ func(string)) (llm.StreamResult, error) {
		for _, msg := range req.Messages {
			if msg.Role == "system" {
				if text, ok := msg.Content.(string); ok && strings.Contains(text, "You are a ccdp sub-agent") {
					select {
					case <-childStarted:
					default:
						close(childStarted)
					}
					select {
					case <-finishChild:
						return llm.StreamResult{Text: "child done", FinishReason: "stop"}, nil
					case <-ctx.Done():
						return llm.StreamResult{}, ctx.Err()
					}
				}
			}
		}
		for _, msg := range req.Messages {
			if msg.Role == "tool" {
				return llm.StreamResult{Text: "waiting for child", FinishReason: "stop"}, nil
			}
		}
		return llm.StreamResult{ToolCalls: []llm.ToolCall{{ID: "spawn", Type: "function", Function: llm.Function{Name: "SpawnAgent", Arguments: llm.ArgumentsJSON(`{"task":"inspect","role":"explorer"}`)}}}, FinishReason: "tool_calls"}, nil
	}
	a := newJournalRuntimeAgent(t, provider)
	submitChildRuntimeTestInput(t, a, "wait-release", "delegate inspection")
	defer close(finishChild)
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for {
		view, err := a.Snapshot(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if view.Phase == protocol.PhaseWaitingAgents {
			a.mu.Lock()
			snapshot := a.children.childStep
			a.mu.Unlock()
			if snapshot != nil {
				t.Fatal("waiting parent retained frozen step")
			}
			return
		}
		select {
		case <-tick.C:
		case <-deadline.C:
			t.Fatalf("parent did not wait: %+v", view.LastTurn)
		}
	}
}

func TestStepPreparationClaimsSteerArrivingDuringCompaction(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	finalRequest := make(chan llm.CompletionRequest, 1)
	provider := &childRuntimeTestProvider{name: "prepare-after-compact"}
	provider.stream = func(ctx context.Context, req llm.CompletionRequest, _ func(string)) (llm.StreamResult, error) {
		if len(req.Messages) > 0 && req.Messages[0].Content == compactSystem {
			close(entered)
			select {
			case <-release:
				return llm.StreamResult{Text: "earlier work summarized", FinishReason: "stop"}, nil
			case <-ctx.Done():
				return llm.StreamResult{}, ctx.Err()
			}
		}
		finalRequest <- req
		return llm.StreamResult{Text: "done", FinishReason: "stop"}, nil
	}
	a := newJournalRuntimeAgent(t, provider)
	a.services.cfg.CompactThreshold = .01
	for i := 0; i < 12; i++ {
		if err := a.appendHistory(messages.Message{Role: messages.RoleUser, Content: strings.Repeat("earlier work ", 100)}); err != nil {
			t.Fatal(err)
		}
	}
	submitChildRuntimeTestInput(t, a, "compact-entry", "continue work")
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("compaction did not start")
	}
	submitChildRuntimeTestInput(t, a, "compact-steer", "change requested during compaction")
	close(release)
	select {
	case req := <-finalRequest:
		found := false
		for _, msg := range req.Messages {
			if msg.Content == "change requested during compaction" {
				found = true
			}
		}
		if !found {
			t.Fatal("post-compaction request missed queued steer")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("request did not follow compaction")
	}
	waitChildRuntimeTestIdle(t, a)
}

func TestContextOverflowRecoveryIsBounded(t *testing.T) {
	var mainCalls, summaryCalls atomic.Int32
	provider := &childRuntimeTestProvider{name: "bounded-context-recovery"}
	provider.stream = func(_ context.Context, req llm.CompletionRequest, _ func(string)) (llm.StreamResult, error) {
		if len(req.Messages) > 0 && req.Messages[0].Content == compactSystem {
			summaryCalls.Add(1)
			return llm.StreamResult{Text: "old state summarized", FinishReason: "stop"}, nil
		}
		mainCalls.Add(1)
		return llm.StreamResult{}, fmt.Errorf("remote request: %w", llm.ErrContextWindowExceeded)
	}
	a := newJournalRuntimeAgent(t, provider)
	for i := 0; i < 12; i++ {
		if err := a.appendHistory(messages.Message{Role: messages.RoleAssistant, Content: strings.Repeat("earlier work details ", 100)}); err != nil {
			t.Fatal(err)
		}
	}
	submitChildRuntimeTestInput(t, a, "overflow", "continue work")
	view := waitChildRuntimeTestIdle(t, a)
	if mainCalls.Load() != 2 || summaryCalls.Load() != 1 || view.LastTurn.Status != protocol.TurnFailed {
		t.Fatalf("calls=%d summaries=%d outcome=%+v", mainCalls.Load(), summaryCalls.Load(), view.LastTurn)
	}
}

func TestInterruptDuringContextRecoveryCancelsTurn(t *testing.T) {
	entered := make(chan struct{})
	provider := &childRuntimeTestProvider{name: "cancel-context-recovery"}
	provider.stream = func(ctx context.Context, req llm.CompletionRequest, _ func(string)) (llm.StreamResult, error) {
		if len(req.Messages) > 0 && req.Messages[0].Content == compactSystem {
			close(entered)
			<-ctx.Done()
			return llm.StreamResult{}, ctx.Err()
		}
		return llm.StreamResult{}, llm.ErrContextWindowExceeded
	}
	a := newJournalRuntimeAgent(t, provider)
	for i := 0; i < 12; i++ {
		if err := a.appendHistory(messages.Message{Role: messages.RoleAssistant, Content: strings.Repeat("earlier work details ", 100)}); err != nil {
			t.Fatal(err)
		}
	}
	submitChildRuntimeTestInput(t, a, "cancel-overflow", "continue work")
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("recovery did not start")
	}
	a.interrupt()
	view := waitChildRuntimeTestIdle(t, a)
	if view.LastTurn.Status != protocol.TurnCancelled {
		t.Fatalf("cancellation became failure: %+v", view.LastTurn)
	}
}

func TestPreparedStepRequestDoesNotReloadMutablePromptInputs(t *testing.T) {
	a := newRuntimeAgent(t)
	if err := a.appendHistory(messages.Message{Role: messages.RoleUser, Content: "initial query"}); err != nil {
		t.Fatal(err)
	}
	step, err := a.beginStepChecked()
	if err != nil {
		t.Fatal(err)
	}
	defer a.releaseStepContext(step)
	before := a.buildRequestForStep(step)
	if err := os.WriteFile(filepath.Join(step.cfg.Workspace, "AFTER_STEP_MARKER.go"), []byte("package changed"), 0600); err != nil {
		t.Fatal(err)
	}
	workspace.Invalidate(step.cfg.Workspace)
	if err := a.appendHistory(messages.Message{Role: messages.RoleUser, Content: "changed query"}); err != nil {
		t.Fatal(err)
	}
	after := a.buildRequestForStep(step)
	if !reflect.DeepEqual(before, after) {
		t.Fatal("request rebuilt prompt from live inputs after step preparation")
	}
}

// Stable instructions and session environment are all cacheable.
func TestSystemBlockClassification(t *testing.T) {
	ag := newAgentForTest(t)
	defer ag.Close()

	cfg := cloneConfig(ag.services.cfg)
	cfg.Workspace = t.TempDir()

	blocks := buildSystemBlocks(cfg, time.Now(), "session-x", "PROJECT_RULES_MARKER", "SKILLS_MARKER")

	if len(blocks) == 0 {
		t.Fatal("no system blocks produced")
	}
	if blocks[0].Text != cfg.SystemPrompt || !blocks[0].Cacheable {
		t.Fatalf("first block must be the cacheable core prompt: %+v", blocks[0])
	}

	var projectFound, envFound bool
	for _, b := range blocks {
		switch {
		case strings.Contains(b.Text, "PROJECT_RULES_MARKER"):
			projectFound = true
			if !b.Cacheable {
				t.Fatalf("project instructions must be a cacheable section: %+v", b)
			}
		case strings.Contains(b.Text, "SKILLS_MARKER"):
			if !b.Cacheable {
				t.Fatalf("skills index must be a cacheable section: %+v", b)
			}
		case strings.Contains(b.Text, "# Environment"):
			envFound = true
			if !b.Cacheable {
				t.Fatalf("session environment must be cacheable: %+v", b)
			}
		}
	}
	if !projectFound {
		t.Fatalf("project instructions missing from blocks")
	}
	if !envFound {
		t.Fatalf("environment section missing from blocks")
	}
}

func TestRuntimeContextPreservesRequestPrefixAndRepositoryQuery(t *testing.T) {
	a := newAgentForTest(t)
	defer a.Close()
	cfg := cloneConfig(a.services.cfg)
	for i := 0; i < 122; i++ {
		if err := os.WriteFile(filepath.Join(cfg.Workspace, fmt.Sprintf("file%03d.go", i)), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	workspace.Invalidate(cfg.Workspace)
	if err := a.appendHistory(messages.Message{Role: messages.RoleUser, Content: "file120"}); err != nil {
		t.Fatal(err)
	}
	take := func() stepRuntime {
		step, err := a.beginStepChecked()
		if err != nil {
			t.Fatal(err)
		}
		a.releaseStepContext(step)
		return step
	}
	first := take()
	before := a.buildRequestForStep(first)
	if wire := fmt.Sprint(before.Messages); !strings.Contains(wire, "Permission mode:") || !strings.Contains(wire, "# Repository layout") {
		t.Fatal("model request lost runtime context")
	}
	visible, _ := a.transcript.Snapshot()
	if len(visible) != 1 || visible[0].Kind != "user" || visible[0].Text != "file120" {
		t.Fatalf("runtime context leaked into the conversation: %+v", visible)
	}
	if len(first.contextMessages) != 0 {
		t.Fatal("normal step left uncommitted context")
	}
	// Runtime results and invalidated file inventories do not change the task
	// query or move context ahead of the cached conversation.
	if err := a.appendHistory(messages.Message{Role: messages.RoleUser, InternalSource: "process_completion", Content: "file121"}); err != nil {
		t.Fatal(err)
	}
	workspace.Invalidate(cfg.Workspace)
	second := take()
	after := a.buildRequestForStep(second)
	if !reflect.DeepEqual(before.SystemBlocks, after.SystemBlocks) || !reflect.DeepEqual(before.Messages, after.Messages[:len(before.Messages)]) {
		t.Fatal("runtime result rewrote the previous request prefix")
	}
	if len(second.history) != len(first.history)+1 {
		t.Fatal("unchanged context was appended again")
	}
	if err := a.appendHistory(messages.Message{Role: messages.RoleUser, Content: "file121"}); err != nil {
		t.Fatal(err)
	}
	third := take()
	var maps []messages.Message
	for _, m := range third.history {
		if m.InternalSource == "runtime_repository" {
			maps = append(maps, m)
		}
	}
	if len(maps) != 2 || maps[0].ContextKey == maps[1].ContextKey || maps[0].Content == maps[1].Content {
		t.Fatalf("new user query did not append a new relevant map: %+v", maps)
	}
	if !reflect.DeepEqual(first.systemBlocks, third.systemBlocks) {
		t.Fatal("user query changed system prefix")
	}
	encoded, err := session.EncodeMessage(maps[1])
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := session.DecodeMessage(encoded)
	if err != nil || !reflect.DeepEqual(maps[1], decoded) {
		t.Fatal("runtime context identity lost during replay", err)
	}
}

func TestCompactionPreservesUserIntentBeforeRuntimeContext(t *testing.T) {
	history := []messages.Message{{Role: messages.RoleUser, ID: "user", Content: "exact task"}}
	for i := 0; i < 20; i++ {
		history = append(history, messages.Message{Role: messages.RoleAssistant, Content: strings.Repeat("work ", 100)})
	}
	history = append(history, messages.Message{Role: messages.RoleUser, InternalSource: "runtime_goal", Content: "current budget"})
	_, _, kept, _, ok := compactHistorySpans(history, 2, 100)
	if !ok {
		t.Fatal("fixture was not compacted")
	}
	for _, m := range kept {
		if m.ID == "user" {
			return
		}
	}
	t.Fatal("runtime state displaced the latest real user input")
}

func TestContextSnapshotDoesNotAppendRuntimeHistory(t *testing.T) {
	a := newAgentForTest(t)
	defer a.Close()
	before := a.History()
	step, req, err := a.snapshotContextRequest()
	if err != nil {
		t.Fatal(err)
	}
	if len(step.contextMessages) == 0 || !strings.Contains(fmt.Sprint(req.Messages), "# Repository layout") {
		t.Fatal("compaction preview lacks runtime context")
	}
	if !reflect.DeepEqual(before, a.History()) {
		t.Fatal("preview mutated history")
	}
}

type frozenSearchTool struct {
	name, description string
	schema            map[string]any
}

func (t *frozenSearchTool) Name() string               { return t.name }
func (t *frozenSearchTool) Description() string        { return t.description }
func (t *frozenSearchTool) Parameters() map[string]any { return t.schema }
func (t *frozenSearchTool) Execute(ctx *tools.Context, args map[string]any) (tools.Result, error) {
	ctx = ctx.WithArgs(args)
	text, err := func() (string, error) { return "", nil }()
	return tools.Result{Text: text}, err
}

func TestToolSearchDiscoveryUsesFrozenCatalogDefinition(t *testing.T) {
	a, p, _ := newJournalAgent(t, true)
	a.services.registry = tools.NewRegistry()
	a.discovery.discovered = map[string]bool{}
	tool := &frozenSearchTool{name: "candidate", description: "old needle", schema: map[string]any{"const": "old"}}
	a.services.registry.RegisterIn("mcp", tool)
	// Changing an extension's metadata after registration cannot change the
	// schema or description paired with the published implementation.
	tool.description = "new"
	tool.schema["const"] = "new"
	text, err := executeToolText((&toolSearchTool{ag: a}), &tools.Context{Args: map[string]any{"query": "needle"}})
	if err != nil || !strings.Contains(text, "old needle") {
		t.Fatalf("search=%q err=%v", text, err)
	}
	text, err = executeToolText((&toolSearchTool{ag: a}), &tools.Context{Args: map[string]any{"name": "candidate"}})
	if err != nil || !strings.Contains(text, "old needle") {
		t.Fatalf("discovery=%q err=%v", text, err)
	}
	records, err := p.Read(session.Beginning)
	if err != nil {
		t.Fatal(err)
	}
	for _, record := range records {
		var event session.ToolsDiscovered
		switch value := record.Event.(type) {
		case session.ToolsDiscovered:
			event = value
		case *session.ToolsDiscovered:
			event = *value
		default:
			continue
		}
		if len(event.Tools) != 1 || event.Tools[0].Description != "old needle" || !bytes.Contains(event.Tools[0].Schema, []byte(`"old"`)) {
			t.Fatalf("mixed discovery view: %+v", event)
		}
		return
	}
	t.Fatal("discovery was not recorded")
}

func TestHistoryAndSchemasOwnNestedJSON(t *testing.T) {
	a, _, _ := newJournalAgent(t, true)
	nested := map[string]any{"values": []any{map[string]any{"number": json.Number("9007199254740993"), "raw": json.RawMessage(`{"x":1}`), "bytes": []byte{1, 2}}}, "typed": []map[string]any{{"value": "before"}}}
	a.conversation.durable.History = []messages.Message{{Role: messages.RoleAssistant, ToolCalls: []messages.ToolCall{{ID: "copy-call", Arguments: nested}}, ProviderContent: []json.RawMessage{json.RawMessage(`{"type":"reasoning"}`)}, ImageAttachments: []messages.ImageAttachment{{Data: []byte{3, 4}}}}}
	a.conversation.durable.History = append(a.conversation.durable.History, messages.Message{Role: messages.RoleTool, ToolCallID: "copy-call", Content: "complete"})
	original := messages.Clone(a.conversation.durable.History)
	for _, history := range [][]messages.Message{a.History(), cloneForkHistory(a.conversation.durable.History)} {
		if len(history) == 0 {
			t.Fatal("complete fork history was dropped")
		}
		history[0].ToolCalls[0].Arguments["values"].([]any)[0].(map[string]any)["raw"].(json.RawMessage)[0] = '!'
		history[0].ToolCalls[0].Arguments["typed"].([]map[string]any)[0]["value"] = "after"
		history[0].ProviderContent[0][0] = '!'
		history[0].ImageAttachments[0].Data[0] = 9
	}
	if string(a.conversation.durable.History[0].ProviderContent[0]) != string(original[0].ProviderContent[0]) || a.conversation.durable.History[0].ImageAttachments[0].Data[0] != 3 || nested["typed"].([]map[string]any)[0]["value"] != "before" {
		t.Fatal("history shares nested mutable storage")
	}
	defs := cloneToolDefs([]llm.ToolDef{{Function: llm.FuncDef{Parameters: nested}}})
	values := defs[0].Function.Parameters["values"].([]any)[0].(map[string]any)
	if values["number"] != json.Number("9007199254740993") {
		t.Fatalf("numeric precision changed: %v", values["number"])
	}
	values["bytes"].([]byte)[0] = 9
	if nested["values"].([]any)[0].(map[string]any)["bytes"].([]byte)[0] != 1 {
		t.Fatal("schema shares bytes")
	}
}

func TestActiveFallbackControlsCompactionAndSummaryBudget(t *testing.T) {
	var captured llm.CompletionRequest
	provider := &childRuntimeTestProvider{name: "small-summary", stream: func(_ context.Context, req llm.CompletionRequest, _ func(string)) (llm.StreamResult, error) {
		captured = req
		return llm.StreamResult{Text: "summary", FinishReason: "stop"}, nil
	}}
	a := newJournalRuntimeAgent(t, provider)
	a.services.cfg.Providers = map[string]config.ProviderConfig{"router": {Models: []string{a.services.cfg.Model, "small"}, ContextWindows: map[string]int{a.services.cfg.Model: 200000, "small": 2048}}}
	a.modelsState.activeBinding.model = "small"
	a.modelsState.activeModel = "small"
	a.conversation.durable.History = []messages.Message{{Role: messages.RoleUser, Content: strings.Repeat("old long context ", 10000)}, {Role: messages.RoleUser, Content: "latest input"}}
	if !a.needsCompact() {
		t.Fatal("fallback budget did not trigger compaction")
	}
	before := a.compactFailureKeyLocked()
	a.services.cfg.Providers["router"] = config.ProviderConfig{Models: []string{a.services.cfg.Model, "small"}, ContextWindows: map[string]int{a.services.cfg.Model: 200000, "small": 1024}}
	if before == a.compactFailureKeyLocked() {
		t.Fatal("failure state ignores active budget")
	}
	if _, err := a.summarize(context.Background(), a.History()); err != nil {
		t.Fatal(err)
	}
	caps := llm.Capabilities{ContextWindow: 1024, SystemRole: true, Reasoning: true}
	if _, err := llm.AdmitRequest(&capabilityTestProviderForContext{childRuntimeTestProvider: provider, caps: caps}, captured); err != nil {
		t.Fatalf("summary exceeds fallback budget: %v", err)
	}
	view, err := a.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if view.Settings.ContextWindow != 1024 {
		t.Fatalf("context status window=%d", view.Settings.ContextWindow)
	}
}

func TestAttachmentBudgetCompactsShortHistoryAndNextTextTurn(t *testing.T) {
	var calls atomic.Int32
	provider := &childRuntimeTestProvider{name: "image-summary", stream: func(_ context.Context, req llm.CompletionRequest, _ func(string)) (llm.StreamResult, error) {
		calls.Add(1)
		return llm.StreamResult{Text: "Earlier image analysis is archived in the session record.", FinishReason: "stop"}, nil
	}}
	a := newJournalRuntimeAgent(t, provider)
	for i := 0; i < 3; i++ {
		var encoded bytes.Buffer
		if err := png.Encode(&encoded, image.NewRGBA(image.Rect(0, 0, i+1, i+1))); err != nil {
			t.Fatal(err)
		}
		data := make([]byte, 16<<20)
		copy(data, encoded.Bytes())
		data[len(data)-1] = byte(i + 1)
		if err := a.appendHistory(messages.Message{Role: messages.RoleUser, Content: "![capture](capture.png)", ImagesFrozen: true, ImageAttachments: []messages.ImageAttachment{{Path: "capture.png", MediaType: "image/png", Data: data}}}); err != nil {
			t.Fatal(err)
		}
	}
	if !a.needsCompact() {
		t.Fatal("attachment budget did not trigger compaction")
	}
	if _, err := a.buildRequestForStepChecked(stepRuntime{cfg: a.services.cfg.Clone(), history: a.History()}); err == nil {
		t.Fatal("low-level attachment guard accepted an oversized request")
	}
	if err := a.compactContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	history := a.History()
	if historyAttachmentBytes(history) > maxAttachmentBytes {
		t.Fatal("compaction left oversized image context")
	}
	newest := history[len(history)-1]
	if len(newest.ImageAttachments) != 1 {
		t.Fatal("latest user attachment was removed")
	}
	data, err := a.frozenImageBytes(newest.ImageAttachments[0])
	if err != nil {
		t.Fatal(err)
	}
	if data[len(data)-1] != 3 {
		t.Fatal("latest user image changed")
	}
	// Add another individually admissible image so the next text turn must
	// compact automatically before constructing its request.
	if err := a.appendHistory(messages.Message{Role: messages.RoleUser, Content: "![capture](capture.png)", ImagesFrozen: true, ImageAttachments: []messages.ImageAttachment{{Path: "capture.png", MediaType: "image/png", Data: data}}}); err != nil {
		t.Fatal(err)
	}
	// Race instrumentation also serializes several large wire/blob copies.
	// Give this 48 MiB fixture its own wait budget; ordinary turns retain 10s.
	formalCompletionTurn(t, a, "image-budget-text", "continue with text", 60*time.Second)
	view, _ := a.Snapshot(context.Background())
	if view.LastTurn.Status != protocol.TurnSucceeded {
		t.Fatalf("text turn remains blocked: %+v", view.LastTurn)
	}
	if calls.Load() < 3 {
		t.Fatal("subsequent text turn did not call model")
	}
}

func TestPreCompactContinueFalseStopsAutomaticTurn(t *testing.T) {
	var calls atomic.Int32
	provider := &childRuntimeTestProvider{name: "hook-stop", stream: func(context.Context, llm.CompletionRequest, func(string)) (llm.StreamResult, error) {
		calls.Add(1)
		return llm.StreamResult{Text: "should not run", FinishReason: "stop"}, nil
	}}
	a := newJournalRuntimeAgent(t, provider)
	a.services.cfg.ContextWindow = 2048
	a.services.hooks = hooks.NewManager(hooks.Config{hooks.EventPreCompact: []hooks.HookSpec{{Command: `printf '%s' '{"continue":false,"reason":"stop compact"}'`}}}, hooks.Options{Workspace: a.services.cfg.Workspace})
	if err := a.appendHistory(messages.Message{Role: messages.RoleUser, Content: strings.Repeat("long history ", 100000)}); err != nil {
		t.Fatal(err)
	}
	formalCompletionTurn(t, a, "precompact-stop", "new request")
	if calls.Load() != 0 {
		t.Fatal("precompact stop continued into model call")
	}

}

func TestReviewAndMemoryDoNotReadLegacyFiles(t *testing.T) {
	for _, memory := range []bool{true, false} {
		t.Run(map[bool]string{true: "memory", false: "disk"}[memory], func(t *testing.T) {
			a, _, cfg := newJournalAgent(t, memory)
			id := "old-review"
			dir := filepath.Join(cfg.SessionDir, a.SessionID(), "reviews")
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, base64.RawURLEncoding.EncodeToString([]byte(id))+".md"), []byte("old report"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(cfg.SessionDir, a.SessionID()+"-memory.md"), []byte("old memory"), 0600); err != nil {
				t.Fatal(err)
			}
			if report, err := a.readReviews(&protocol.WorkflowCommand{Action: "report", ID: id}); err == nil {
				t.Fatalf("read legacy report: %q", report)
			}
			if text := a.MemoryText(); strings.Contains(text, "old memory") {
				t.Fatalf("read legacy memory: %q", text)
			}
		})
	}
}

type capabilityTestProviderForContext struct {
	*childRuntimeTestProvider
	caps llm.Capabilities
}

func (p *capabilityTestProviderForContext) Capabilities() llm.Capabilities { return p.caps }

func TestHookContinueFalseStopsDecisionAndObserverBoundaries(t *testing.T) {
	for _, stage := range []string{hooks.EventUserPromptSubmit, hooks.EventPreToolUse, hooks.EventPostToolUse} {
		t.Run(stage, func(t *testing.T) {
			var calls atomic.Int32
			provider := &childRuntimeTestProvider{name: "hook-boundary-stop", stream: func(context.Context, llm.CompletionRequest, func(string)) (llm.StreamResult, error) {
				if calls.Add(1) == 1 {
					return llm.StreamResult{ToolCalls: wireToolCalls([]messages.ToolCall{{ID: "stop-read", Name: "Read", Arguments: map[string]any{"file_path": "input.txt"}}}), FinishReason: "tool_calls"}, nil
				}
				return llm.StreamResult{Text: "should not continue", FinishReason: "stop"}, nil
			}}
			a := newJournalRuntimeAgent(t, provider)
			if err := os.WriteFile(filepath.Join(a.services.cfg.Workspace, "input.txt"), []byte("context"), 0600); err != nil {
				t.Fatal(err)
			}
			later := `printf '%s' '{"decision":"allow","reason":"later allow"}'`
			if stage == hooks.EventUserPromptSubmit {
				later = `printf '%s' '{"decision":"deny","reason":"later deny"}'`
			}
			a.services.hooks = hooks.NewManager(hooks.Config{stage: []hooks.HookSpec{{Command: `printf '%s' '{"continue":false,"reason":"stop"}'`}, {Command: later}}}, hooks.Options{Workspace: a.services.cfg.Workspace})
			formalCompletionTurn(t, a, "hook-boundary-stop", "inspect input.txt")
			want := int32(1)
			if stage == hooks.EventUserPromptSubmit {
				want = 0
			}
			if calls.Load() != want {
				t.Fatalf("%s continued into %d model calls, want %d", stage, calls.Load(), want)
			}
			if !a.interrupted() {
				t.Fatalf("%s did not stop the live turn", stage)
			}
		})
	}
}

func TestUserPromptSubmitInjectsUserStreamHookContextAndImageFiles(t *testing.T) {
	var capturedReq llm.CompletionRequest
	provider := &childRuntimeTestProvider{name: "hook-prompt-ocr", stream: func(_ context.Context, req llm.CompletionRequest, _ func(string)) (llm.StreamResult, error) {
		capturedReq = req
		return llm.StreamResult{Text: "got ocr", FinishReason: "stop"}, nil
	}}
	cfg := isolatedTestConfig(t, "hook-prompt-ocr")
	cfg.Model = "textonly/vision"
	cfg.Providers = map[string]config.ProviderConfig{
		"textonly": {
			BaseURL: "https://example.invalid/v1",
			WireAPI: "responses",
			Models:  []string{"vision", "deepseek"},
			ModelConfigs: map[string]config.ModelConfig{
				"vision":   {Input: []string{"text", "image"}},
				"deepseek": {Input: []string{"text"}},
			},
		},
	}
	capturePayload := filepath.Join(t.TempDir(), "prompt-hook.json")
	cfg.Hooks = hooks.Config{
		hooks.EventUserPromptSubmit: {{
			Command: fmt.Sprintf(`python3 -c 'import json,os,sys
p=json.load(sys.stdin)
open(%q,"w").write(json.dumps(p))
img=p["images"][0]["file_path"]
size=os.path.getsize(img)
sup=p["model_supports_images"]
print(json.dumps({"additionalContext":"OCR bytes=" + str(size) + " supports=" + str(sup)}))'`, capturePayload),
		}},
	}
	models := plugin.NewModelRegistry()
	models.Register(provider)
	models.Route("textonly/vision", provider.Name())
	models.Route("textonly/deepseek", provider.Name())
	a, err := testNewWithOptions(t, &cfg, Options{
		EffectiveConfigFrozen: true,
		ProviderRegistry:      models,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)

	// Switching models alone must refresh the capabilities sent to prompt hooks.
	switchModel := protocol.NewSetModel("switch-to-text", protocol.SessionID(a.SessionID()), "textonly/deepseek")
	if r := submitTestCommand(t, a, switchModel); !r.Applied() {
		t.Fatalf("switch model: %+v", r)
	}

	img := inputPNG(t, 42)
	imgBytes := img.Data
	cmd := protocol.NewSubmitInput("hook-img-cmd", protocol.SessionID(a.SessionID()), "hook-img-input", "read screenshot", protocol.InputSteer)
	cmd.Input.Images = []protocol.InputImage{img}
	receipt, err := a.Submit(context.Background(), cmd)
	if err != nil || receipt.Rejected() {
		t.Fatalf("submit: %+v %v", receipt, err)
	}
	waitJournalRuntimeIdle(t, a)

	// Hook received model, model_supports_images=false, and a readable image file.
	raw, err := os.ReadFile(capturePayload)
	if err != nil {
		t.Fatalf("read hook payload: %v", err)
	}
	var payload hooks.Input
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Model != "textonly/deepseek" || payload.ModelSupportsImages == nil || *payload.ModelSupportsImages {
		t.Fatalf("unexpected model capability payload: %+v", payload)
	}
	if len(payload.Images) != 1 || payload.Images[0].FilePath == "" {
		t.Fatalf("expected materialized image path in hook payload, got %+v", payload.Images)
	}

	// Hook context must live in the user message stream (NOT RoleSystem).
	foundHookContext := false
	for _, m := range a.History() {
		if m.Role == messages.RoleSystem && strings.Contains(m.Content, "OCR bytes=") {
			t.Fatalf("hook additionalContext must not be stored as RoleSystem: %+v", m)
		}
		if m.Role == messages.RoleUser && m.InternalSource == "runtime_hook" && strings.Contains(m.Content, fmt.Sprintf("OCR bytes=%d supports=False", len(imgBytes))) {
			foundHookContext = true
		}
	}
	if !foundHookContext {
		t.Fatalf("missing user-stream hook context in history: %+v", a.History())
	}
	foundWireUser := false
	for _, m := range capturedReq.Messages {
		if m.Role == "user" && strings.Contains(fmt.Sprint(m.Content), fmt.Sprintf("OCR bytes=%d", len(imgBytes))) {
			foundWireUser = true
		}
		if m.Role == "system" && strings.Contains(fmt.Sprint(m.Content), "OCR bytes=") {
			t.Fatalf("hook context leaked into wire system message: %+v", m)
		}
	}
	if !foundWireUser {
		t.Fatalf("hook context missing from wire user messages: %+v", capturedReq.Messages)
	}
}

func TestStopHookFiresAtTurnEndAndSupportsSingleContinuation(t *testing.T) {
	var calls atomic.Int32
	provider := &childRuntimeTestProvider{name: "stop-hook-provider", stream: func(_ context.Context, req llm.CompletionRequest, _ func(string)) (llm.StreamResult, error) {
		n := calls.Add(1)
		if n == 1 {
			return llm.StreamResult{Text: "first draft", FinishReason: "stop"}, nil
		}
		return llm.StreamResult{Text: "fixed after stop hook", FinishReason: "stop"}, nil
	}}
	a := newJournalRuntimeAgent(t, provider)
	logFile := filepath.Join(t.TempDir(), "stop-hook.log")
	a.services.hooks = hooks.NewManager(hooks.Config{
		hooks.EventStop: {{
			Command: fmt.Sprintf(`python3 -c 'import json,sys
p=json.load(sys.stdin)
open(%q,"a").write(str(p.get("stop_hook_active", False)) + "\n")
print(json.dumps({"decision":"block","reason":"run final check"}))'`, logFile),
		}},
	}, hooks.Options{Workspace: a.services.cfg.Workspace})

	formalCompletionTurn(t, a, "stop-hook-turn", "finish task")

	if got := calls.Load(); got != 2 {
		t.Fatalf("model calls = %d, want 2 (initial + single stop-hook continuation)", got)
	}
	data, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("stop hook did not fire before Close: %v", err)
	}
	if string(data) != "False\nTrue\n" {
		t.Fatalf("stop_hook_active sequence = %q, want %q", string(data), "False\nTrue\n")
	}
}

func TestSessionStartHookCanBlockStartupAndInjectContext(t *testing.T) {
	t.Run("deny blocks startup", func(t *testing.T) {
		cfg := isolatedTestConfig(t, "session-start-deny")
		cfg.Hooks = hooks.Config{
			hooks.EventSessionStart: {{Command: `printf '%s' '{"decision":"deny","reason":"env not ready"}'`}},
		}
		_, err := testNewWithOptions(t, &cfg, Options{
			EffectiveConfigFrozen: true,
			ProviderRegistry:      frozenProviderRegistry(cfg.Model),
		})
		if err == nil || !strings.Contains(err.Error(), "env not ready") {
			t.Fatalf("expected SessionStart deny error, got %v", err)
		}
	})

	t.Run("additionalContext injects hidden user context", func(t *testing.T) {
		cfg := isolatedTestConfig(t, "session-start-ctx")
		cfg.Hooks = hooks.Config{
			hooks.EventSessionStart: {{Command: `printf '%s' '{"additionalContext":"branch=main"}'`}},
		}
		a, err := testNewWithOptions(t, &cfg, Options{
			EffectiveConfigFrozen: true,
			ProviderRegistry:      frozenProviderRegistry(cfg.Model),
		})
		if err != nil {
			t.Fatal(err)
		}
		defer a.Close()
		hist := a.History()
		if len(hist) != 1 || hist[0].Role != messages.RoleUser || hist[0].InternalSource != "runtime_hook" || !strings.Contains(hist[0].Content, "branch=main") {
			t.Fatalf("unexpected SessionStart history: %+v", hist)
		}
	})
}

func TestQueryHooksReport(t *testing.T) {
	cfg := isolatedTestConfig(t, "query-hooks")
	cfg.Hooks = hooks.Config{
		hooks.EventPreToolUse: {
			{Matcher: "Bash|Write", Command: "./guard.sh", Timeout: 30, Source: "project"},
		},
		hooks.EventStop: {
			{Command: "echo done", Source: "user"},
		},
	}
	a, err := testNewWithOptions(t, &cfg, Options{
		EffectiveConfigFrozen: true,
		ProviderRegistry:      frozenProviderRegistry(cfg.Model),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	report, err := a.Query(context.Background(), protocol.QueryHooks)
	if err != nil {
		t.Fatal(err)
	}
	var parsed protocol.HooksReport
	if err := json.Unmarshal([]byte(report.Text), &parsed); err != nil {
		t.Fatalf("QueryHooks did not return valid HooksReport JSON: %v\n%s", err, report.Text)
	}
	if len(parsed.Events) < len(hooks.ValidEvents) {
		t.Fatalf("QueryHooks events = %d, want >= %d", len(parsed.Events), len(hooks.ValidEvents))
	}
	byName := map[string]protocol.HookEventView{}
	for _, ev := range parsed.Events {
		byName[ev.Name] = ev
	}
	pre := byName[hooks.EventPreToolUse]
	if len(pre.Hooks) != 1 || pre.Hooks[0].Matcher != "Bash|Write" || pre.Hooks[0].Source != "project" || pre.Hooks[0].Timeout != 30 || pre.Hooks[0].Command != "./guard.sh" || pre.Description == "" {
		t.Fatalf("unexpected PreToolUse event view: %+v", pre)
	}
	stop := byName[hooks.EventStop]
	if len(stop.Hooks) != 1 || stop.Hooks[0].Source != "user" || stop.Hooks[0].Command != "echo done" {
		t.Fatalf("unexpected Stop event view: %+v", stop)
	}
	cfgReport, err := a.Query(context.Background(), protocol.QueryConfig)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(cfgReport.Text, "hooks:         2") {
		t.Fatalf("QueryConfig report missing hook count:\n%s", cfgReport.Text)
	}
}
