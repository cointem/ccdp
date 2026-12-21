package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"ccdp/internal/config"
	"ccdp/internal/events"
	"ccdp/internal/fsops"
	"ccdp/internal/hooks"
	"ccdp/internal/llm"
	"ccdp/internal/messages"
	"ccdp/internal/protocol"
	"ccdp/internal/sandbox"
	"ccdp/internal/session"
	"ccdp/internal/supervision"
)

func TestOwnerRemainsAvailableUntilFinalizationSettles(t *testing.T) {
	a := newRuntimeAgent(t)
	a.ensureRun()
	<-a.owner.started
	entered, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })
	capture := finalizationCaptureFunc(func(context.Context, string, *sandbox.Sandbox) (string, error) {
		select {
		case <-a.owner.done:
			t.Error("owner exited before finalization")
		default:
		}
		close(entered)
		<-release
		return "snapshot", nil
	})
	request := supervision.FinishRequest{Capture: capture, Fact: session.ChildRunRecorded{Version: 1, Child: protocol.ChildSession{SessionID: protocol.SessionID(a.SessionID()), ParentSessionID: "parent", RootSessionID: "parent", DelegationID: "delegation", Purpose: "task", Run: protocol.RunView{ID: "run", Status: "running", WaitPolicy: "join"}}}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() { _, err := a.FinishRun(ctx, request); result <- err }()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	select {
	case <-entered:
	case <-deadline.C:
		t.Fatal("finalization did not start")
	}
	ready := make(chan struct{})
	select {
	case a.owner.control <- finalizeBarrier{ready: ready}:
	case <-deadline.C:
		t.Fatal("owner stopped accepting finalization messages")
	}
	select {
	case <-ready:
	case <-deadline.C:
		t.Fatal("owner did not process finalization message")
	}
	cancel()
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatalf("close wait cancellation=%v", err)
	}
	select {
	case <-a.Done():
		t.Fatal("Close reported completion while finalizer still running")
	default:
	}
	releaseOnce.Do(func() { close(release) })
	finished, err := a.FinishRun(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	if finished.OutboxCursor == 0 || finished.Fact.Child.Run.ID != "run" {
		t.Fatalf("missing durable outbox: %+v", finished)
	}
	request.Output = "conflicting retry"
	if _, err := a.FinishRun(context.Background(), request); err == nil {
		t.Fatal("conflicting finalization accepted")
	}
	select {
	case <-a.owner.done:
	default:
		t.Fatal("Close returned before owner exit")
	}
}

func TestQueuedInputCallbackCanSubmitToOwner(t *testing.T) {
	testInputCallbackCanSubmitToOwner(t, "queued")
}
func TestFirstInputCallbackCanSubmitToOwner(t *testing.T) {
	testInputCallbackCanSubmitToOwner(t, "first")
}
func testInputCallbackCanSubmitToOwner(t *testing.T, callbackText string) {
	started, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })
	provider := &childRuntimeTestProvider{name: "owner-callback", stream: func(ctx context.Context, _ llm.CompletionRequest, _ func(string)) (llm.StreamResult, error) {
		if calls.Add(1) == 1 {
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
				return llm.StreamResult{}, ctx.Err()
			}
		}
		return llm.StreamResult{Text: "done", FinishReason: "stop"}, nil
	}}
	a, _ := newChildRuntimeTestAgent(t, provider)
	callbackResult := make(chan error, 1)
	dispose := a.services.evbus.Subscribe(events.TopicMessageAdded, func(_ events.Topic, payload events.Payload) {
		message, ok := payload.(events.MessageEvent)
		if !ok || message.Content != callbackText {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		receipt, err := a.Submit(ctx, protocol.Command{ID: "callback-query", SessionID: protocol.SessionID(a.SessionID()), Type: protocol.CommandQuery, Query: &protocol.QueryCommand{Kind: protocol.QueryStatus}})
		if err == nil && receipt.Rejected() {
			err = fmt.Errorf("query rejected: %+v", receipt.Error)
		}
		callbackResult <- err
	})
	defer dispose()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, text := range []string{"first", "queued"} {
		cmd := protocol.NewSubmitInput(protocol.CommandID(text), protocol.SessionID(a.SessionID()), protocol.InputID(text), text, protocol.InputFollowup)
		if receipt, err := a.Submit(ctx, cmd); err != nil || receipt.Rejected() {
			t.Fatalf("submit: %+v %v", receipt, err)
		}
		if text == "first" {
			select {
			case <-started:
			case <-ctx.Done():
				t.Fatal("first provider call did not start")
			}
		}
	}
	releaseOnce.Do(func() { close(release) })
	select {
	case err := <-callbackResult:
		if err != nil {
			t.Fatalf("queued-input callback could not re-enter owner: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("queued-input notification was not delivered")
	}
}

type finalizationCaptureFunc func(context.Context, string, *sandbox.Sandbox) (string, error)

func (f finalizationCaptureFunc) Capture(ctx context.Context, workspace string, policy *sandbox.Sandbox) (string, error) {
	return f(ctx, workspace, policy)
}

func TestChildOutboxIncludesCleanupFailureAndFollowsSessionClosed(t *testing.T) {
	a := newRuntimeAgent(t)
	a.services.hooks = hooks.NewManager(hooks.Config{hooks.EventSessionEnd: []hooks.HookSpec{{Command: "echo cleanup-failed >&2; exit 2"}}}, hooks.Options{Workspace: a.services.cfg.Workspace, Sandbox: a.services.sandbox, FailClosed: true})
	request := supervision.FinishRequest{Fact: session.ChildRunRecorded{Version: 1, Child: protocol.ChildSession{SessionID: protocol.SessionID(a.SessionID()), ParentSessionID: "parent", RootSessionID: "parent", DelegationID: "delegation", Purpose: "task", Run: protocol.RunView{ID: "cleanup-run", Status: "running", WaitPolicy: "join"}}}}
	result, err := a.FinishRun(context.Background(), request)
	if err == nil || result.Fact.Child.Run.Status != "failed" || result.Fact.Child.Run.Error == "" {
		t.Fatalf("cleanup failure omitted from child outbox: result=%+v err=%v", result, err)
	}
	reader, err := session.OpenJSONLReadOnly(a.services.cfg.SessionDir, a.SessionID())
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	records, err := reader.Read(session.Beginning)
	if err != nil {
		t.Fatal(err)
	}
	var closed, outbox session.Cursor
	for _, record := range records {
		switch event := record.Event.(type) {
		case *session.SessionClosed:
			closed = record.Seq
			if event.Outcome != "error" {
				t.Fatalf("cleanup recorded as %s", event.Outcome)
			}
		case *session.ChildRunRecorded:
			outbox = record.Seq
		}
	}
	if closed == 0 || outbox <= closed || result.OutboxCursor != outbox {
		t.Fatalf("invalid close/outbox order: closed=%d outbox=%d returned=%d", closed, outbox, result.OutboxCursor)
	}
	result.Fact.Child.Run.Output = "mutated caller copy"
	retried, _ := a.FinishRun(context.Background(), request)
	if retried.Fact.Child.Run.Output == result.Fact.Child.Run.Output {
		t.Fatal("finalization retry shares mutable result")
	}
}

func TestCatalogCallbackCanSubmitToOwner(t *testing.T) {
	a := newRuntimeAgent(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	result := make(chan error, 1)
	var once sync.Once
	dispose := a.services.evbus.Subscribe(events.TopicToolChange, func(events.Topic, events.Payload) {
		once.Do(func() {
			receipt, err := a.Submit(ctx, protocol.Command{ID: "catalog-callback", SessionID: protocol.SessionID(a.SessionID()), Type: protocol.CommandQuery, Query: &protocol.QueryCommand{Kind: protocol.QueryStatus}})
			if err == nil && receipt.Rejected() {
				err = fmt.Errorf("query rejected: %+v", receipt.Error)
			}
			result <- err
		})
	})
	defer dispose()
	receipt, err := a.Submit(ctx, protocol.Command{ID: "reload-callback", SessionID: protocol.SessionID(a.SessionID()), Type: protocol.CommandReloadSettings, Reload: &protocol.ReloadCommand{}})
	if err != nil || receipt.Rejected() {
		t.Fatalf("reload: %+v %v", receipt, err)
	}
	select {
	case err := <-result:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("catalog callback blocked session owner")
	}
}

func saturatedOwner(t testing.TB) *Agent {
	t.Helper()
	a := acceptanceAgent(t, true)
	a.capabilities.settingsPreparing = true // exclusive construction
	a.ensureRun()
	for i := 0; i < 128; i++ {
		effort := "low"
		a.owner.commands <- runtimeCommand{command: protocol.Command{ID: protocol.CommandID(fmt.Sprintf("queued-%d", i)), SessionID: protocol.SessionID(a.SessionID()), Type: protocol.CommandSetGeneration, Generation: &protocol.SetGeneration{ReasoningEffort: &effort}}, result: make(chan protocol.Receipt, 1)}
	}
	return a
}
func TestOwnerControlBypassesSaturatedOrdinaryQueue(t *testing.T) {
	a := saturatedOwner(t)
	done := make(chan struct{})
	a.owner.control <- turnPhaseChanged{phase: protocol.PhasePreparing, done: done}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("saturated ordinary queue blocked control")
	}
	if len(a.owner.commands) != 64 {
		t.Fatalf("ordinary queue not full: %d", len(a.owner.commands))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	receipt, err := a.Submit(ctx, protocol.Command{ID: "saturated-stop", SessionID: protocol.SessionID(a.SessionID()), Type: protocol.CommandStop})
	if err != nil || receipt.Rejected() {
		t.Fatalf("stop could not bypass ordinary queue: %+v %v", receipt, err)
	}
	if err := a.CloseContext(ctx); err != nil {
		t.Fatal(err)
	}
}
func BenchmarkAcceptanceSaturatedControl(b *testing.B) {
	a := saturatedOwner(b)
	samples := make([]int64, b.N)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		start := time.Now()
		receipt, err := a.Submit(context.Background(), protocol.Command{ID: protocol.CommandID(fmt.Sprintf("stop-%d", i)), SessionID: protocol.SessionID(a.SessionID()), Type: protocol.CommandStop})
		if err != nil || receipt.Rejected() {
			b.Fatalf("control failed: %+v %v", receipt, err)
		}
		samples[i] = time.Since(start).Nanoseconds()
	}
	b.StopTimer()
	reportLatency(b, samples)
	b.ReportMetric(128, "ordinary-backlog")
}

func TestLifecycleDeliveredImageCacheReleased(t *testing.T) {
	a, _ := formalCompletionAgent(t, &formalCompletionProvider{})
	cmd := protocol.NewSubmitInput("audit-image-cmd", protocol.SessionID(a.SessionID()), "audit-image", "inspect", protocol.InputSteer)
	cmd.Input.Images = []protocol.InputImage{inputPNG(t, 42)}
	if r, e := a.Submit(context.Background(), cmd); e != nil || r.Rejected() {
		t.Fatalf("submit: %+v %v", r, e)
	}
	waitJournalRuntimeIdle(t, a)
	if e := a.clearHistoryCommand(protocol.Command{ID: "audit-clear", SessionID: protocol.SessionID(a.SessionID()), Type: protocol.CommandClearConversation}); e != nil {
		t.Fatal(e)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if v, ok := a.inbox.inputAttachments["audit-image"]; ok {
		t.Fatalf("delivered and cleared image retained in pending cache: %d attachments, %d bytes", len(v.Attachments), len(v.Attachments[0].Data))
	}
}

func TestLifecycleCommandDrainsPendingInput(t *testing.T) {
	a, _ := formalCompletionAgent(t, &formalCompletionProvider{})
	gate := make(chan struct{})
	cmd := protocol.Command{ID: "audit-op", SessionID: protocol.SessionID(a.SessionID()), Type: protocol.CommandQuery, Query: &protocol.QueryCommand{Kind: protocol.QueryStatus}}
	r := a.scheduleCommandOperation(cmd, "audit", func(context.Context) (string, error) { <-gate; return "done", nil })
	if r.Rejected() {
		t.Fatal(r.Error)
	}
	next := protocol.NewSubmitInput("audit-next-cmd", protocol.SessionID(a.SessionID()), "audit-next", "continue after operation", protocol.InputSteer)
	r, e := a.Submit(context.Background(), next)
	close(gate)
	if e != nil || r.Rejected() {
		t.Fatalf("submit: %+v %v", r, e)
	}
	a.lifecycle.operationWG.Wait()
	deadline := time.Now().Add(300 * time.Millisecond)
	for time.Now().Before(deadline) {
		v, _ := a.Snapshot(context.Background())
		if len(v.PendingInputs) == 0 && v.LastTurn != nil {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	v, _ := a.Snapshot(context.Background())
	t.Fatalf("operation finished but input not consumed: busy=%v pending=%d lastTurn=%+v", v.Busy, len(v.PendingInputs), v.LastTurn)
}

func TestLifecycleCompactCurrentLongTurn(t *testing.T) {
	a := newRuntimeAgent(t)
	a.mu.Lock()
	a.services.cfg.KeepAfterCompact = 4
	a.conversation.durable.History = []messages.Message{{Role: messages.RoleUser, Content: "review all code"}}
	for i := 0; i < 6; i++ {
		call := messages.ToolCall{ID: string(rune('a' + i)), Name: "Read", Arguments: map[string]any{"file_path": "large.go"}}
		a.conversation.durable.History = append(a.conversation.durable.History, messages.AssistantWithTools("inspect next file", []messages.ToolCall{call}), messages.NewToolResult(call, strings.Repeat("large step output ", 10000), false))
	}
	before := len(a.conversation.durable.History)
	_, summarized, tail, _, ok := compactHistorySpans(a.historyLocked(), a.services.cfg.KeepAfterCompact, a.contextWindowLocked()/3)
	a.mu.Unlock()
	if !ok {
		t.Fatal("no compaction available")
	}
	if len(summarized) <= 1 && len(tail) == before-1 {
		t.Fatalf("only user prompt summarized; all %d large step outputs remain", len(tail))
	}
}

func TestLifecycleCompactDoesNotReopenTrackedFIFO(t *testing.T) {
	provider := &childRuntimeTestProvider{name: "compact-without-file-reads", stream: func(context.Context, llm.CompletionRequest, func(string)) (llm.StreamResult, error) {
		return llm.StreamResult{Text: "Earlier work was completed.", FinishReason: "stop"}, nil
	}}
	a := newJournalRuntimeAgent(t, provider)
	path := filepath.Join(a.services.cfg.Workspace, "changed-file")
	if err := os.WriteFile(path, []byte("old tracked file"), 0600); err != nil {
		t.Fatal(err)
	}
	version, err := fsops.Observe(path)
	if err != nil {
		t.Fatal(err)
	}
	a.services.resources.Files.MarkVersion(path, version)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 8; i++ {
		if err := a.appendHistory(messages.Message{Role: messages.RoleUser, Content: strings.Repeat("earlier conversation ", 100)}); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := a.compactContext(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestLifecycleCheckpointFailureIsFailedTurn(t *testing.T) {
	p := &formalCompletionProvider{}
	a, _ := formalCompletionAgent(t, p)
	a.mu.Lock()
	a.services.cfg.Workspace = filepath.Join(t.TempDir(), "workspace-no-longer-present")
	a.mu.Unlock()
	cmd := protocol.NewSubmitInput("audit-checkpoint-cmd", protocol.SessionID(a.SessionID()), "audit-checkpoint-input", "continue", protocol.InputSteer)
	if r, e := a.Submit(context.Background(), cmd); e != nil || r.Rejected() {
		t.Fatalf("submit %+v %v", r, e)
	}
	v := waitJournalRuntimeIdle(t, a)
	if v.LastTurn.Status != protocol.TurnFailed {
		t.Fatalf("checkpoint failure reported %+v; provider calls=%d", v.LastTurn, p.requestsCount())
	}
}

func TestPartialProviderOutputDoesNotRestartOnFallback(t *testing.T) {
	provider := &callbackRetryProvider{}
	a := newJournalRuntimeAgent(t, provider)
	a.mu.Lock()
	a.modelsState.fallbackBinding = modelBinding{model: "fallback-model", provider: provider.Name(), client: provider}
	a.mu.Unlock()
	submitJournalRuntimeInput(t, a)
	view := waitJournalRuntimeIdle(t, a)
	if provider.calls.Load() != 1 || view.LastTurn.Status != protocol.TurnFailed {
		t.Fatalf("partial response restarted: calls=%d outcome=%+v", provider.calls.Load(), view.LastTurn)
	}
}

type pausedChildSubmit struct {
	supervision.ChildRuntime
	entered chan struct{}
	release chan struct{}
}

func (p *pausedChildSubmit) Submit(ctx context.Context, cmd protocol.Command) (protocol.Receipt, error) {
	close(p.entered)
	select {
	case <-p.release:
	case <-ctx.Done():
		return protocol.Receipt{}, ctx.Err()
	}
	return p.ChildRuntime.Submit(ctx, cmd)
}

func TestChildCommandDoesNotHoldRunLockOrAllowEarlySettlement(t *testing.T) {
	a := newRuntimeAgent(t)
	a.mu.Lock()
	a.lifecycle.lastTurn = &protocol.TurnOutcome{TurnID: "completed-turn", Status: protocol.TurnSucceeded}
	a.mu.Unlock()
	child := &pausedChildSubmit{ChildRuntime: a, entered: make(chan struct{}), release: make(chan struct{})}
	id := protocol.SessionID(a.SessionID())
	run := &managedRun{agent: child, parent: a, fact: session.ChildRunRecorded{Child: protocol.ChildSession{SessionID: id, Purpose: childPurposeTask, Run: protocol.RunView{ID: "run", Status: "running"}}}}
	supervisor := testSupervisor(a, run)
	boundary := childRunBoundary{supervisor: supervisor, run: run, child: child}
	changed := boundary.Changes()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := supervisor.Control(ctx, protocol.AgentControl{ID: "interrupt", SessionID: id, RunID: "run", Action: "interrupt"})
		result <- err
	}()
	select {
	case <-child.entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	checked := make(chan bool, 1)
	go func() { _, done, _ := boundary.FinishIfIdle(ctx, ""); checked <- done }()
	select {
	case done := <-checked:
		if done {
			t.Error("settled while an admitted command was in flight")
		}
	case <-ctx.Done():
		t.Error("cross-owner Submit held the run lock")
	}
	close(child.release)
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	select {
	case <-changed:
	case <-ctx.Done():
		t.Fatal("command completion did not wake idle check")
	}
	_, done, err := boundary.FinishIfIdle(ctx, "")
	if err != nil || !done {
		t.Fatalf("done=%v err=%v", done, err)
	}
}

func TestMailDuringContinuationAdmissionReachesNewRun(t *testing.T) {
	a := newRuntimeAgent(t)
	id := protocol.SessionID("mail-child")
	row := protocol.ChildSession{SessionID: id, ParentSessionID: protocol.SessionID(a.SessionID()), RootSessionID: protocol.SessionID(a.SessionID()), DelegationID: "delegation", Purpose: childPurposeTask, Run: protocol.RunView{ID: "old", Status: "succeeded", WaitPolicy: "notify"}}
	previous := &managedRun{parent: a, fact: session.ChildRunRecorded{Version: 1, Child: row}}
	s := a.services.supervisor
	s.directory.Restore(row, previous, true)
	row.Run = protocol.RunView{ID: "new", Status: "queued", WaitPolicy: "notify"}
	next := &managedRun{parent: a, fact: session.ChildRunRecorded{Version: 1, Child: row}}
	if err := s.reserveRun(next, previous); err != nil {
		t.Fatal(err)
	}
	defer func() { s.directory.Settled(next); s.directory.WorkerDone() }()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- a.sendAgentMessage(ctx, "handoff-mail", string(id), "keep this message") }()
	// A sender must not acknowledge mail to the old run while admission is pending.
	select {
	case err := <-result:
		t.Fatalf("mail bypassed handoff: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	s.finishRunAdmission(next, nil)
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	previous.mu.Lock()
	oldCount := len(previous.fact.PendingMessages)
	previous.mu.Unlock()
	next.mu.Lock()
	newCount := len(next.fact.PendingMessages)
	next.mu.Unlock()
	if oldCount != 0 || newCount != 1 {
		t.Fatalf("mail lost at handoff: old=%d new=%d", oldCount, newCount)
	}
	records, err := a.persistenceHandle().Read(session.Beginning)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, record := range records {
		if fact, ok := record.Event.(*session.ChildRunRecorded); ok && fact.Child.Run.ID == "new" && len(fact.PendingMessages) == 1 {
			found = true
		}
	}
	if !found {
		t.Fatal("new run mailbox was acknowledged without a durable record")
	}
}

func TestControlRetryAndLateDeliveryKeepOriginalTurn(t *testing.T) {
	a := acceptanceAgent(t, true)
	old, cancelOld := context.WithCancel(context.Background())
	defer cancelOld()
	a.mu.Lock()
	a.sequences.turnSeq = 1
	a.turn.turnCancel = cancelOld
	a.mu.Unlock()
	cmd := protocol.Command{ID: "old-stop", SessionID: protocol.SessionID(a.SessionID()), Type: protocol.CommandStop}
	target, signal := a.captureCommandCancellation(cmd)
	if signal == nil {
		t.Fatal("missing initial cancellation")
	}
	signal()
	if old.Err() == nil {
		t.Fatal("old turn was not cancelled")
	}
	next, cancelNext := context.WithCancel(context.Background())
	defer cancelNext()
	a.mu.Lock()
	a.sequences.turnSeq = 2
	a.turn.turnCancel = cancelNext
	a.mu.Unlock()
	retryTarget, retrySignal := a.captureCommandCancellation(cmd)
	if retrySignal != nil || *retryTarget != *target {
		t.Fatal("retry acquired the next turn")
	}
	// Exercise the owner dispatch path after the run has advanced. There is no
	// running owner yet, so this is an exclusive deterministic handoff fixture.
	receipt := a.dispatchCommandForTurn(cmd, true, target)
	if receipt.Rejected() {
		t.Fatalf("late cancellation failed: %+v", receipt)
	}
	if next.Err() != nil {
		t.Fatal("late delivery cancelled the next turn")
	}
	receipt, err := a.Submit(context.Background(), cmd)
	if err != nil || receipt.Rejected() {
		t.Fatalf("retry failed: %+v %v", receipt, err)
	}
	if next.Err() != nil {
		t.Fatal("public retry cancelled the next turn")
	}
}

func TestRejectedControlDoesNotCancelExecution(t *testing.T) {
	a := acceptanceAgent(t, true)
	running, cancel := context.WithCancel(context.Background())
	defer cancel()
	a.mu.Lock()
	a.turn.turnCancel = cancel
	a.mu.Unlock()
	cmd := protocol.Command{ID: "stale-stop", SessionID: protocol.SessionID(a.SessionID()), Type: protocol.CommandStop, ExpectedRevision: ^uint64(0)}
	receipt, err := a.Submit(context.Background(), cmd)
	if err != nil || !receipt.Rejected() {
		t.Fatalf("expected stale receipt: %+v %v", receipt, err)
	}
	if running.Err() != nil {
		t.Fatal("stale command cancelled execution")
	}
	ctx, cancelSubmit := context.WithCancel(context.Background())
	cancelSubmit()
	cmd.ID, cmd.ExpectedRevision = "cancelled-stop", 0
	if _, err := a.Submit(ctx, cmd); err != context.Canceled {
		t.Fatalf("expected cancelled submit: %v", err)
	}
	if running.Err() != nil {
		t.Fatal("unsubmitted command cancelled execution")
	}
}

func TestInvalidChildConcurrencyReturnsConstructionError(t *testing.T) {
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	cfg.SessionDir = t.TempDir()
	cfg.MaxConcurrentAgents = 0
	a, err := New(&cfg)
	if a != nil {
		a.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "max_concurrent_agents") {
		t.Fatalf("want validation error, got %v", err)
	}
	t.Logf("public constructor returned error without panic: %v", err)
}

func TestDeliveredContinuationRetryReturnsDurableReceipt(t *testing.T) {
	p := &childRuntimeTestProvider{name: "review-probe", stream: func(context.Context, llm.CompletionRequest, func(string)) (llm.StreamResult, error) {
		return llm.StreamResult{Text: "ok", FinishReason: "stop"}, nil
	}}
	a, _ := newChildRuntimeTestAgent(t, p)
	r, err := a.services.supervisor.launch(a, a.lifecycle.rootCtx, childTask{Description: "original"}, childPurposeTask, "probe-call")
	if err != nil {
		t.Fatal(err)
	}
	waitManaged(t, r)
	id := r.fact.Child.SessionID
	reader, err := a.Sessions().OpenReader(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	cmd := protocol.NewSubmitInput("probe-continuation", id, "probe-input", "next", protocol.InputSteer)
	first, err := reader.Submit(context.Background(), cmd)
	if err != nil {
		t.Fatal(err)
	}
	next, err := a.services.supervisor.lookup(id)
	if err != nil {
		t.Fatal(err)
	}
	waitManaged(t, next)
	retry, err := reader.Submit(context.Background(), cmd)
	if err != nil {
		t.Fatal(err)
	}
	canonical, found, err := a.services.supervisor.priorChildInputReceipt(context.Background(), next, cmd)
	if err != nil || !found {
		t.Fatalf("missing durable input: %v", err)
	}
	t.Logf("first=%+v retry=%+v durable=%+v", first, retry, canonical)
	if retry.Status != protocol.ReceiptApplied || retry.Revision != canonical.Revision || canonical.Revision.LogSeq == 0 {
		t.Fatal("unexpected receipt behavior")
	}
}
