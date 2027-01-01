package agent

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"ccdp/internal/config"
	"ccdp/internal/fsops"
	"ccdp/internal/hooks"
	"ccdp/internal/llm"
	"ccdp/internal/messages"
	"ccdp/internal/prompt"
	"ccdp/internal/protocol"
	"ccdp/internal/sandbox"
	"ccdp/internal/session"
	"ccdp/internal/session/archive"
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

type finalizationCaptureFunc func(context.Context, string, *sandbox.Sandbox) (string, error)

func (f finalizationCaptureFunc) Capture(ctx context.Context, workspace string, policy *sandbox.Sandbox) (string, error) {
	return f(ctx, workspace, policy)
}

func TestChildOutboxIncludesCleanupFailureAndFollowsSessionClosed(t *testing.T) {
	a := newRuntimeAgent(t)
	a.services.hooks = hooks.NewManager(hooks.Config{hooks.EventSessionEnd: []hooks.HookSpec{{Command: "echo cleanup-failed >&2; exit 2"}}}, hooks.Options{Workspace: a.services.cfg.Workspace})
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
	cmd := protocol.Command{ID: "audit-op", SessionID: protocol.SessionID(a.SessionID()), Type: protocol.CommandQuery, Query: &protocol.QueryCommand{Kind: protocol.QueryConfig}}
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
	childHandle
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
	return p.childHandle.Submit(ctx, cmd)
}

func TestChildCommandDoesNotHoldRunLockOrAllowEarlySettlement(t *testing.T) {
	a := newRuntimeAgent(t)
	a.mu.Lock()
	a.lifecycle.lastTurn = &protocol.TurnOutcome{TurnID: "completed-turn", Status: protocol.TurnSucceeded}
	a.mu.Unlock()
	child := &pausedChildSubmit{childHandle: testChildHandle(a), entered: make(chan struct{}), release: make(chan struct{})}
	id := protocol.SessionID(a.SessionID())
	run := &managedRun{Agent: child, Parent: testParent(a), Fact: session.ChildRunRecorded{Child: protocol.ChildSession{SessionID: id, Purpose: childPurposeTask, Run: protocol.RunView{ID: "run", Status: "running"}}}}
	supervisor := testSupervisor(a, run)
	boundary := childRunBoundary{Supervisor: supervisor, Run: run, Child: child}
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
	previous := &managedRun{Parent: testParent(a), Fact: session.ChildRunRecorded{Version: 1, Child: row}}
	s := a.services.supervisor
	s.Directory().Restore(row, previous, true)
	row.Run = protocol.RunView{ID: "new", Status: "queued", WaitPolicy: "notify"}
	next := &managedRun{Parent: testParent(a), Fact: session.ChildRunRecorded{Version: 1, Child: row}}
	if err := s.ReserveRun(next, previous); err != nil {
		t.Fatal(err)
	}
	defer func() { s.Directory().Settled(next); s.Directory().WorkerDone() }()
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
	s.FinishRunAdmission(next, nil)
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	previous.Mu.Lock()
	oldCount := len(previous.Fact.PendingMessages)
	previous.Mu.Unlock()
	next.Mu.Lock()
	newCount := len(next.Fact.PendingMessages)
	next.Mu.Unlock()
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
	r, err := a.services.supervisor.Launch(testParent(a), a.lifecycle.rootCtx, childTask{Description: "original"}, childPurposeTask, "probe-call")
	if err != nil {
		t.Fatal(err)
	}
	waitManaged(t, r)
	id := r.Fact.Child.SessionID
	reader, err := a.Sessions().OpenReader(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	cmd := protocol.NewSubmitInput("probe-continuation", id, "probe-input", "next", protocol.InputSteer)
	first, err := reader.Submit(context.Background(), cmd)
	if err != nil {
		t.Fatal(err)
	}
	next, err := a.services.supervisor.Lookup(id)
	if err != nil {
		t.Fatal(err)
	}
	waitManaged(t, next)
	retry, err := reader.Submit(context.Background(), cmd)
	if err != nil {
		t.Fatal(err)
	}
	canonical, found, err := a.services.supervisor.PriorChildInputReceipt(context.Background(), next, cmd)
	if err != nil || !found {
		t.Fatalf("missing durable input: %v", err)
	}
	t.Logf("first=%+v retry=%+v durable=%+v", first, retry, canonical)
	if retry.Status != protocol.ReceiptApplied || retry.Revision != canonical.Revision || canonical.Revision.LogSeq == 0 {
		t.Fatal("unexpected receipt behavior")
	}
}

func TestReviewSessionTitleRuneBoundary(t *testing.T) {
	got := archive.Title([]messages.Message{{Role: messages.RoleUser, Content: strings.Repeat("a", 59) + "中"}})
	if !utf8.ValidString(got) {
		t.Fatalf("session title has invalid UTF-8: %q", got)
	}
}

func TestReviewScheduledCommandsReachTerminalReceipt(t *testing.T) {
	for _, kind := range []protocol.CommandType{protocol.CommandCompact, protocol.CommandFork} {
		t.Run(string(kind), func(t *testing.T) {
			a := newJournalRuntimeAgent(t, &formalCompletionProvider{})
			cmd := protocol.Command{ID: protocol.CommandID("review-" + string(kind)), SessionID: protocol.SessionID(a.SessionID()), Type: kind}
			if kind == protocol.CommandFork {
				cmd.Fork = &protocol.Fork{Count: -1}
			}
			r, err := a.Submit(context.Background(), cmd)
			if err != nil || r.Status != protocol.ReceiptScheduled {
				t.Fatalf("admission = %+v, %v", r, err)
			}
			done := make(chan struct{})
			go func() { a.lifecycle.operationWG.Wait(); close(done) }()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("worker did not settle")
			}
			// Worker exit means its result was handed off. Query the public
			// owner boundary to observe the durable terminal receipt.
			final, err := a.Submit(context.Background(), cmd)
			if err != nil {
				t.Fatal(err)
			}
			if final.Status == protocol.ReceiptScheduled {
				t.Errorf("worker settled but receipt remained scheduled: %+v", final)
			}
			records, err := a.persistenceHandle().Read(session.Beginning)
			if err != nil {
				t.Fatal(err)
			}
			var completed bool
			for _, record := range records {
				if fact, ok := record.Event.(*session.CommandCompleted); ok && fact.CommandID == string(cmd.ID) {
					completed = true
				}
			}
			if !completed {
				t.Fatal("worker settled without durable CommandCompleted")
			}
		})
	}
}

func TestCompletedCommandRetainsBodyIdentityAfterReopen(t *testing.T) {
	a, p, cfg := newJournalAgent(t, false)
	cmd := protocol.Command{ID: "durable-body", SessionID: protocol.SessionID(a.SessionID()), Type: protocol.CommandFork, Fork: &protocol.Fork{Count: 1}}
	var err error
	cmd, err = cmd.Normalize()
	if err != nil {
		t.Fatal(err)
	}
	if err := a.persistCommandScheduled(cmd, "fork", 0); err != nil {
		t.Fatal(err)
	}
	if err := p.PersistCommandCompleted(session.CommandCompleted{CommandID: string(cmd.ID), Outcome: "applied"}); err != nil {
		t.Fatal(err)
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := openSessionPersistence(cfg, a.SessionID(), a.conversation.createdAt)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	a.services.persistence = reopened
	state, err := a.durableCommandState(cmd)
	if err != nil || state.completed == nil || state.scheduled != nil || state.digestMismatch {
		t.Fatalf("same body: %+v %v", state, err)
	}
	changed := cmd
	changed.Fork = &protocol.Fork{Count: 2}
	state, err = a.durableCommandState(changed)
	if err != nil || !state.digestMismatch {
		t.Fatalf("changed body accepted after completion/reopen: %+v %v", state, err)
	}
}

func TestReadInputResultsUseDeliveredTurnOutcome(t *testing.T) {
	records := []session.Record{
		{Event: &session.InputDelivered{InputID: "first", TurnID: "turn-1"}},
		{Event: &session.TurnFinished{TurnID: "turn-1", Outcome: "error", Error: "first failed"}},
		{Event: &session.InputDelivered{InputID: "second", TurnID: "turn-2"}},
		{Event: &session.TurnFinished{TurnID: "turn-2", Outcome: "success"}},
		{Event: &session.InputDelivered{InputID: "running", TurnID: "turn-3"}},
		{Event: &session.InputCancelled{InputID: "cancelled", Reason: "queue cleared"}},
	}
	for _, test := range []struct {
		id        protocol.InputID
		delivered bool
		turn      protocol.TurnID
		status    protocol.TurnOutcomeStatus
		err       string
	}{
		{"first", true, "turn-1", protocol.TurnFailed, "first failed"},
		{"second", true, "turn-2", protocol.TurnSucceeded, ""},
		{"running", true, "turn-3", "", ""},
		{"cancelled", false, "", protocol.TurnCancelled, "queue cleared"},
		{"queued", false, "", "", ""},
	} {
		result, err := readInputResult(context.Background(), records, test.id)
		if err != nil || result.Delivered != test.delivered || result.TurnID != test.turn ||
			result.Status != test.status || result.Error != test.err {
			t.Fatalf("%s: %+v, %v", test.id, result, err)
		}
	}
}

func TestReadOperationResultPreservesRejectedCode(t *testing.T) {
	result, err := readOperationResult(context.Background(), []session.Record{{
		Event: &session.CommandCompleted{CommandID: "rejected", Outcome: "rejected",
			Code: string(protocol.ErrorClosed), Report: "cancelled"},
	}}, nil, "rejected")
	if err != nil || !result.Complete || result.Code != protocol.ErrorClosed || result.Error != "cancelled" {
		t.Fatalf("rejected result=%+v err=%v", result, err)
	}
}

var _ protocol.OperationReader = (*Agent)(nil)
var _ protocol.OperationReader = (*managedClient)(nil)

func historyCommandCases() []protocol.Command {
	return []protocol.Command{
		{ID: "clear", Type: protocol.CommandClearConversation},
		{ID: "rewind", Type: protocol.CommandRewindConversation, Rewind: &protocol.RewindConversation{Count: 1}},
		{ID: "rewind-unchanged", Type: protocol.CommandRewindConversation, Rewind: &protocol.RewindConversation{Count: 3}},
	}
}

func TestHistoryCommandFailureDoesNotPublishEdit(t *testing.T) {
	for _, cmd := range historyCommandCases() {
		t.Run(string(cmd.ID), func(t *testing.T) {
			a, _ := sessionRepairAgent(t, false)
			sessionRepairSeed(t, a, sessionRepairHistory(3))
			cmd.SessionID = protocol.SessionID(a.SessionID())
			before := a.History()
			a.mu.Lock()
			a.turn.tokenBaseline.promptTokens = 123
			a.turn.tokenBaseline.historyLen = 3
			a.mu.Unlock()
			backend := journalBackend(t, a.persistenceHandle())
			backend.mu.Lock()
			backend.store = requestJournalFailEventStore{Store: backend.store, event: session.EventTypeCommandCompleted}
			backend.mu.Unlock()

			receipt, err := a.Submit(context.Background(), cmd)
			if err != nil || !receipt.Rejected() {
				t.Fatalf("failed transaction receipt=%+v err=%v", receipt, err)
			}
			if !reflect.DeepEqual(a.History(), before) {
				t.Fatal("completion failure committed the history edit")
			}
			a.mu.Lock()
			unchanged := a.turn.tokenBaseline.promptTokens == 123 && a.turn.tokenBaseline.historyLen == 3
			a.mu.Unlock()
			if !unchanged {
				t.Fatal("failed edit cleared the token baseline")
			}
			rows, err := a.persistenceHandle().Read(session.Beginning)
			if err != nil {
				t.Fatal(err)
			}
			for _, row := range rows {
				switch event := row.Event.(type) {
				case *session.CommandScheduled:
					if event.CommandID == string(cmd.ID) {
						t.Fatal("failed atomic command left an admission")
					}
				case *session.CommandCompleted:
					if event.CommandID == string(cmd.ID) {
						t.Fatal("failed atomic command left a completion")
					}
				}
			}
		})
	}
}

func TestHistoryCommandLostReceiptDoesNotRepeatAfterResume(t *testing.T) {
	for _, cmd := range historyCommandCases() {
		t.Run(string(cmd.ID), func(t *testing.T) {
			a, cfg := sessionRepairAgent(t, false)
			sessionRepairSeed(t, a, sessionRepairHistory(3))
			cmd.SessionID = protocol.SessionID(a.SessionID())
			cmd.ExpectedRevision = a.revision().LogSeq
			// Stop after the mutation commit, before dispatch publishes a receipt.
			var err error
			switch cmd.Type {
			case protocol.CommandClearConversation:
				err = a.clearHistoryCommand(cmd)
			case protocol.CommandRewindConversation:
				err = a.rewindMessagesCommand(cmd)
			}
			if err != nil {
				t.Fatal(err)
			}
			rows, err := a.persistenceHandle().Read(session.Beginning)
			if err != nil {
				t.Fatal(err)
			}
			var admissionTx, resetTx, completionTx string
			completions := 0
			for _, row := range rows {
				switch event := row.Event.(type) {
				case *session.CommandScheduled:
					if event.CommandID == string(cmd.ID) {
						admissionTx = row.TransactionID
					}
				case *session.ConversationReset:
					if event.TurnID == string(cmd.ID) {
						resetTx = row.TransactionID
					}
				case *session.CommandCompleted:
					if event.CommandID == string(cmd.ID) {
						completionTx = row.TransactionID
						completions++
					}
				}
			}
			if admissionTx == "" || admissionTx != resetTx || resetTx != completionTx || completions != 1 {
				t.Fatalf("history command was not one transaction: %q %q %q count=%d", admissionTx, resetTx, completionTx, completions)
			}
			if err := a.CloseContext(context.Background()); err != nil {
				t.Fatal(err)
			}
			snapshot, err := archive.Load(cfg.SessionDir, a.SessionID())
			if err != nil {
				t.Fatal(err)
			}
			reopened, err := Resume(&cfg, snapshot)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			if err := reopened.appendHistory(messages.Message{Role: messages.RoleAssistant, Content: "new answer after reopening"}); err != nil {
				t.Fatal(err)
			}
			before := reopened.History()
			receipt, err := reopened.Submit(context.Background(), cmd)
			if err != nil || receipt.Status != protocol.ReceiptApplied || !reflect.DeepEqual(reopened.History(), before) {
				t.Fatalf("retry repeated the edit: receipt=%+v err=%v history=%+v", receipt, err, reopened.History())
			}
			stale := cmd
			stale.ID = "new-stale-command"
			receipt, err = reopened.Submit(context.Background(), stale)
			if err != nil || receipt.Error == nil || receipt.Error.Code != protocol.ErrorStaleRevision {
				t.Fatalf("new command bypassed revision guard: %+v %v", receipt, err)
			}
			conflict := protocol.Command{ID: cmd.ID, SessionID: cmd.SessionID, Type: protocol.CommandRewindConversation, Rewind: &protocol.RewindConversation{Count: 999}}
			receipt, err = reopened.Submit(context.Background(), conflict)
			if err != nil || receipt.Error == nil || receipt.Error.Code != protocol.ErrorInvalidCommand {
				t.Fatalf("changed command was not rejected: %+v %v", receipt, err)
			}
		})
	}
}

func TestHistoryCommandPublishesOnlyOneCompletion(t *testing.T) {
	a, _ := sessionRepairAgent(t, true)
	cmd := protocol.Command{ID: "empty-clear", SessionID: protocol.SessionID(a.SessionID()), Type: protocol.CommandClearConversation}
	receipt, err := a.Submit(context.Background(), cmd)
	if err != nil || receipt.Status != protocol.ReceiptApplied {
		t.Fatalf("empty clear: %+v %v", receipt, err)
	}
	rows, err := a.persistenceHandle().Read(session.Beginning)
	if err != nil {
		t.Fatal(err)
	}
	completions := 0
	for _, row := range rows {
		if event, ok := row.Event.(*session.CommandCompleted); ok && event.CommandID == string(cmd.ID) {
			completions++
		}
	}
	if completions != 1 {
		t.Fatalf("dispatch submitted completion %d times", completions)
	}
}

func TestCompactionRequiresCompleteSummary(t *testing.T) {
	for _, finish := range []string{"length", "content_filter", "error", "tool_calls", "", "stop"} {
		t.Run(finish, func(t *testing.T) {
			p := &childRuntimeTestProvider{name: "summary-completion", stream: func(context.Context, llm.CompletionRequest, func(string)) (llm.StreamResult, error) {
				return llm.StreamResult{Text: "checkpoint", FinishReason: finish}, nil
			}}
			a := newJournalRuntimeAgent(t, p)
			a.services.cfg.KeepAfterCompact = 4
			for i := 0; i < 7; i++ {
				if err := a.appendHistory(messages.Message{Role: messages.RoleUser, Content: strings.Repeat("critical instructions ", 100)}); err != nil {
					t.Fatal(err)
				}
			}
			before := a.History()
			err := a.compactContext(context.Background())
			if finish == "stop" {
				if err != nil {
					t.Fatal(err)
				}
				if reflect.DeepEqual(before, a.History()) {
					t.Fatal("complete summary not applied")
				}
				return
			}
			if err == nil {
				t.Fatal("incomplete summary accepted")
			}
			if !reflect.DeepEqual(before, a.History()) {
				t.Fatal("incomplete summary replaced history")
			}
		})
	}
}

func TestInputAdmissionSubmitCancellationAfterEnqueueIsUnknown(t *testing.T) {
	for _, cancelRoot := range []bool{true, false} {
		name := "caller"
		if cancelRoot {
			name = "runtime"
		}
		t.Run(name, func(t *testing.T) {
			rootCtx, rootCancel := context.WithCancel(context.Background())
			defer rootCancel()
			callerCtx, callerCancel := context.WithCancel(context.Background())
			defer callerCancel()
			// Hold the owner loop at the queue boundary: receipt production is
			// deliberately blocked, so cancellation happens after admission.
			started := make(chan struct{})
			close(started)
			a := &Agent{
				conversation: conversationState{sessionID: "admission-test"},
				lifecycle:    sessionLifecycle{rootCtx: rootCtx},
				owner:        &sessionOwner{commands: make(chan runtimeCommand, 1), started: started},
				inbox: dedupState{
					commands: make(map[protocol.CommandID]seenCommand),
				},
			}
			cmd := protocol.NewSubmitInput("admission-command", "admission-test", "admission-input", "hello", protocol.InputFollowup)
			type outcome struct {
				receipt protocol.Receipt
				err     error
			}
			result := make(chan outcome, 1)
			go func() {
				r, err := a.Submit(callerCtx, cmd)
				result <- outcome{r, err}
			}()
			select {
			case request := <-a.owner.commands:
				if !reflect.DeepEqual(request.command, cmd) {
					t.Fatalf("queued command changed: %+v", request.command)
				}
			case <-time.After(time.Second):
				t.Fatal("Submit did not enqueue")
			}
			if cancelRoot {
				rootCancel()
			} else {
				callerCancel()
			}
			select {
			case got := <-result:
				if !errors.Is(got.err, context.Canceled) || !reflect.DeepEqual(got.receipt, protocol.Receipt{}) {
					t.Fatalf("post-enqueue cancellation = %+v, %v; want empty receipt and transport cancellation", got.receipt, got.err)
				}
			case <-time.After(time.Second):
				t.Fatal("Submit did not return after cancellation")
			}
			a.mu.Lock()
			defer a.mu.Unlock()
			if len(a.inbox.commands) != 0 {
				t.Fatalf("unknown admission was cached as a definite result: %+v", a.inbox.commands)
			}
		})
	}
}

// admissionBoundaryStore fails at a specific durable boundary without starting
// a provider request. Commit is invoked while sessionPersistence.mu is held.
type admissionBoundaryStore struct {
	session.Store
	failCommit     session.EventType
	afterCommit    func(session.EventType)
	failNextRead   bool
	readFailures   int
	committedQueue int
}

func (s *admissionBoundaryStore) Commit(cursor session.Cursor, batch session.Batch) (session.CommitResult, error) {
	for _, event := range batch.Events {
		if event.Type() == s.failCommit {
			return session.CommitResult{}, session.ErrPersistenceFailed
		}
	}
	result, err := s.Store.Commit(cursor, batch)
	if err == nil && result.Applied {
		for _, event := range batch.Events {
			if event.Type() == session.EventTypeInputQueued {
				s.committedQueue++
			}
			if s.afterCommit != nil {
				s.afterCommit(event.Type())
			}
		}
	}
	return result, err
}

func (s *admissionBoundaryStore) Read(after session.Cursor) ([]session.Record, error) {
	if s.failNextRead {
		s.failNextRead = false
		s.readFailures++
		return nil, session.ErrPersistenceFailed
	}
	return s.Store.Read(after)
}

func TestInputAdmissionDurableInputKeepsScheduledReceipt(t *testing.T) {
	for _, boundary := range []string{"closing", "delivery-write", "history-read"} {
		t.Run(boundary, func(t *testing.T) {
			cfg := testPersistenceConfig(t)
			a, err := testNewWithOptions(t, &cfg, Options{EffectiveConfigFrozen: true})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(a.Close)
			p := a.persistenceHandle()
			backend := journalBackend(t, p)
			backend.mu.Lock()
			store := &admissionBoundaryStore{Store: backend.store}
			switch boundary {
			case "closing":
				store.afterCommit = func(kind session.EventType) {
					if kind == session.EventTypeInputQueued {
						a.mu.Lock()
						a.lifecycle.closing = true
						a.mu.Unlock()
					}
				}
			case "delivery-write":
				store.failCommit = session.EventTypeInputDelivered
			case "history-read":
				store.afterCommit = func(kind session.EventType) {
					if kind == session.EventTypeInputDelivered {
						// Report a changed backend cursor so the next projection
						// must refresh through the injected failing reader.
						store.failNextRead = true
					}
				}
			}
			backend.store = store
			backend.mu.Unlock()
			cmd := protocol.NewSubmitInput("durable-command", protocol.SessionID(a.SessionID()), "durable-input", "accepted exactly once", protocol.InputFollowup)
			receipt := a.applyCommand(cmd)
			if receipt.Status != protocol.ReceiptScheduled || receipt.Error != nil || receipt.OperationID != protocol.OperationID(cmd.ID) {
				t.Fatalf("durably accepted input receipt = %+v; want Scheduled", receipt)
			}
			if retry := a.applyCommand(cmd); !reflect.DeepEqual(retry, receipt) {
				t.Fatalf("same-command retry = %+v; want original %+v", retry, receipt)
			}
			if store.committedQueue != 1 {
				t.Fatalf("durable input committed %d times; want one", store.committedQueue)
			}
			a.mu.Lock()
			entry, busy := a.inbox.inputs[cmd.Input.ID], a.turn.busy
			a.mu.Unlock()
			if !reflect.DeepEqual(entry.receipt, receipt) || entry.digest == "" || busy {
				t.Fatalf("admission identity/receipt lost or provider started: cached=%+v digest=%q busy=%v", entry.receipt, entry.digest, busy)
			}
			if boundary == "history-read" && store.readFailures != 1 {
				t.Fatalf("history append failure was not exercised: reads=%d", store.readFailures)
			}
			if boundary != "closing" && !errors.Is(a.persistenceFailure(), session.ErrPersistenceFailed) {
				t.Fatalf("storage failure was not latched: %v", a.persistenceFailure())
			}
			// Read the authoritative log directly, bypassing the injected error:
			// recovery must retain exactly one pending or delivered user input.
			snapshot, err := archive.FromStore(store.Store, a.SessionID())
			if err != nil {
				t.Fatal(err)
			}
			if boundary == "history-read" {
				if len(snapshot.History) != 1 || snapshot.History[0].Content != cmd.Input.Text || len(snapshot.PendingInputs) != 0 {
					t.Fatalf("delivered input lost on replay: %+v", snapshot)
				}
			} else if len(snapshot.PendingInputs) != 1 || snapshot.PendingInputs[0].ID != cmd.Input.ID || len(snapshot.History) != 0 {
				t.Fatalf("accepted pending input lost on replay: %+v", snapshot)
			}
		})
	}
}

func TestInputAdmissionFailedQueueCommitRemainsRejected(t *testing.T) {
	cfg := testPersistenceConfig(t)
	a, err := testNewWithOptions(t, &cfg, Options{EffectiveConfigFrozen: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	p := a.persistenceHandle()
	backend := journalBackend(t, p)
	backend.mu.Lock()
	store := &admissionBoundaryStore{Store: backend.store, failCommit: session.EventTypeInputQueued}
	backend.store = store
	backend.mu.Unlock()
	cmd := protocol.NewSubmitInput("unaccepted-command", protocol.SessionID(a.SessionID()), "unaccepted-input", "not accepted", protocol.InputFollowup)
	receipt := a.applyCommand(cmd)
	if !receipt.Rejected() || receipt.Error == nil || receipt.Error.Code != protocol.ErrorInternal {
		t.Fatalf("failed queue commit receipt = %+v; want definite rejection", receipt)
	}
	if store.committedQueue != 0 {
		t.Fatalf("rejected input was durably accepted %d times", store.committedQueue)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.inbox.inputs) != 0 || len(a.conversation.durable.PendingInputViews()) != 0 {
		t.Fatalf("unaccepted input was published: %+v", a.conversation.durable.PendingInputViews())
	}
}

func (s *admissionBoundaryStore) CurrentCursor() session.Cursor {
	cursor := s.Store.CurrentCursor()
	if s.failNextRead {
		return cursor + 1
	}
	return cursor
}

func TestProjectInputAuthorizationRejectsAliasesAndAllowsRetry(t *testing.T) {
	const secret = "DENIED_INPUT_TEST_SECRET"
	for _, tc := range []struct {
		name, path, content, errorPrefix string
	}{
		{
			name: "skill", path: ".ccdp/skills/denied-input/SKILL.md",
			content:     "---\nname: denied-input\ndescription: " + secret + "\n---\n" + secret,
			errorPrefix: "load skills",
		},
		{
			name: "instructions", path: "AGENTS.md", content: secret,
			errorPrefix: "load project instructions",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := isolatedTestConfig(t, "input-authorization-model")
			cfg.NoSessionPersistence = false
			cfg.MaxTurns = 3
			private := t.TempDir()
			cfg.DisallowedDirectories = []string{private}
			source := filepath.Join(private, "secret.md")
			if err := os.WriteFile(source, []byte(tc.content), 0o600); err != nil {
				t.Fatal(err)
			}
			alias := filepath.Join(cfg.Workspace, filepath.FromSlash(tc.path))
			if err := os.MkdirAll(filepath.Dir(alias), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(source, alias); err != nil {
				t.Fatal(err)
			}

			provider := &formalCompletionProvider{}
			models := llm.NewModelRegistry()
			models.Register(provider)
			models.Route(cfg.Model, provider.Name())
			a, err := testNewWithOptions(t, &cfg, Options{EffectiveConfigFrozen: true, ProviderRegistry: models})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = a.CloseContext(context.Background()) })
			if tc.name == "skill" && len(a.services.skills.All()) != 0 {
				t.Fatal("constructor cached a skill from the denied alias")
			}
			if strings.Contains(a.services.skills.SkillsSection(), secret) {
				t.Fatal("constructor exposed the denied skill description")
			}

			formalCompletionTurn(t, a, "denied-input", "inspect this workspace")
			if provider.requestsCount() != 0 {
				t.Fatalf("provider called with unauthorized input: %d", provider.requestsCount())
			}
			view, err := a.Snapshot(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if view.LastTurn == nil || view.LastTurn.Status != protocol.TurnFailed ||
				!strings.Contains(view.LastTurn.Error, tc.errorPrefix) ||
				!strings.Contains(view.LastTurn.Error, "denied") {
				t.Fatalf("input rejection did not fail this turn: %+v", view.LastTurn)
			}
			if err := a.persistenceFailure(); err != nil {
				t.Fatalf("input authorization failure poisoned persistence: %v", err)
			}

			if err := os.Remove(alias); err != nil {
				t.Fatal(err)
			}
			formalCompletionTurn(t, a, "fixed-input", "retry after removing the denied alias")
			if provider.requestsCount() != 1 {
				t.Fatalf("provider requests after retry=%d, want 1", provider.requestsCount())
			}
			view, err = a.Snapshot(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if view.LastTurn == nil || view.LastTurn.Status != protocol.TurnSucceeded {
				t.Fatalf("fixed input did not recover the next turn: %+v", view.LastTurn)
			}
			if err := a.persistenceFailure(); err != nil {
				t.Fatalf("retry left persistence unusable: %v", err)
			}
			provider.mu.Lock()
			requests, err := json.Marshal(provider.requests)
			provider.mu.Unlock()
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(requests), secret) {
				t.Fatal("denied input leaked into the retried provider request")
			}
		})
	}
}

func inputPNG(t *testing.T, red uint8) protocol.InputImage {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 3))
	img.Set(0, 0, color.RGBA{R: red, A: 255})
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return protocol.InputImage{MediaType: "image/png", Data: b.Bytes()}
}

func TestClipboardInputReachesProviderAsImage(t *testing.T) {
	provider := &formalCompletionProvider{}
	a, _ := formalCompletionAgent(t, provider)
	img := inputPNG(t, 255)
	cmd := protocol.NewSubmitInput("clipboard-send", protocol.SessionID(a.SessionID()), "clipboard-input", "", protocol.InputSteer)
	cmd.Input.Images = []protocol.InputImage{img}
	if receipt, err := a.Submit(context.Background(), cmd); err != nil || receipt.Rejected() {
		t.Fatalf("submit: %+v %v", receipt, err)
	}
	view := waitJournalRuntimeIdle(t, a)
	if view.LastTurn.Status != protocol.TurnSucceeded {
		t.Fatal(view.LastTurn)
	}
	provider.mu.Lock()
	defer provider.mu.Unlock()
	if len(provider.requests) != 1 {
		t.Fatal("provider request missing")
	}
	found := false
	for _, msg := range provider.requests[0].Messages {
		if !isTaskMessage(msg) {
			continue
		}
		// Prepared providers receive an owned JSON-normalized request.
		encoded, _ := json.Marshal(msg.Content)
		var parts []llm.ContentPart
		if err := json.Unmarshal(encoded, &parts); err != nil {
			t.Fatalf("image sent as plain text: %s", encoded)
		}
		for _, part := range parts {
			if part.ImageURL != nil && part.ImageURL.URL == "data:image/png;base64,"+base64.StdEncoding.EncodeToString(img.Data) {
				found = true
			}
		}
	}
	if !found {
		t.Fatal("provider did not receive exact image bytes")
	}
}

func TestTextOnlyModelOmitsImagesWithPlaceholderAndPreservesHistory(t *testing.T) {
	provider := &formalCompletionProvider{}
	a, _ := formalCompletionAgent(t, provider)
	a.mu.Lock()
	textModel := "test/text-only"
	visionModel := a.services.cfg.Model
	a.services.cfg.Providers = map[string]config.ProviderConfig{
		"test": {
			BaseURL: "http://127.0.0.1:1",
			WireAPI: "chat",
			ModelConfigs: map[string]config.ModelConfig{
				"text-only": {Input: []string{"text"}},
			},
		},
	}
	a.mu.Unlock()

	img := inputPNG(t, 255)
	cmd := protocol.NewSubmitInput("text-only-img", protocol.SessionID(a.SessionID()), "clipboard-input", "explain this", protocol.InputSteer)
	cmd.Input.Images = []protocol.InputImage{img}
	if receipt, err := a.Submit(context.Background(), cmd); err != nil || receipt.Rejected() {
		t.Fatalf("submit: %+v %v", receipt, err)
	}
	view := waitJournalRuntimeIdle(t, a)
	if view.LastTurn.Status != protocol.TurnSucceeded {
		t.Fatal(view.LastTurn)
	}

	history := a.History()
	a.mu.Lock()
	cfgCopy := a.services.cfg.Clone()
	a.mu.Unlock()

	textReq, buildErr := prompt.Build(cfgCopy, textModel, "sys", history, nil, a.frozenImageBytes)
	if buildErr != nil {
		t.Fatal(buildErr)
	}
	sawPlaceholder := false
	for _, msg := range textReq.Messages {
		if msg.Role != "user" {
			continue
		}
		text, ok := msg.Content.(string)
		if !ok {
			t.Fatalf("text-only model received non-string content: %#v", msg.Content)
		}
		if strings.Contains(text, prompt.UnsupportedImagePlaceholder) && strings.Contains(text, "explain this") {
			sawPlaceholder = true
		}
	}
	if !sawPlaceholder {
		t.Fatalf("text-only request missing image placeholder: %+v", textReq.Messages)
	}

	// Original frozen image remains intact when switching back to a vision model.
	visionReq, buildErr := prompt.Build(cfgCopy, visionModel, "sys", history, nil, a.frozenImageBytes)
	if buildErr != nil {
		t.Fatal(buildErr)
	}
	sawImage := false
	for _, msg := range visionReq.Messages {
		parts, ok := msg.Content.([]llm.ContentPart)
		if !ok {
			continue
		}
		for _, part := range parts {
			if part.ImageURL != nil && part.ImageURL.URL == "data:image/png;base64,"+base64.StdEncoding.EncodeToString(img.Data) {
				sawImage = true
			}
		}
	}
	if !sawImage {
		t.Fatal("switching back to a vision model lost the original frozen image")
	}
}

func TestClipboardInputDurableQueueReplayAndIdentity(t *testing.T) {
	cfg := testPersistenceConfig(t)
	a, err := testNewWithOptions(t, &cfg, Options{EffectiveConfigFrozen: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	local, pasted := inputPNG(t, 1), inputPNG(t, 2)
	if err := os.WriteFile(filepath.Join(cfg.Workspace, "local.png"), local.Data, 0600); err != nil {
		t.Fatal(err)
	}
	cmd := protocol.NewSubmitInput("queued-images", protocol.SessionID(a.SessionID()), "image-input", "compare ![local](local.png)", protocol.InputFollowup)
	cmd.Input.Images = []protocol.InputImage{pasted}
	a.mu.Lock()
	a.turn.busy = true
	a.mu.Unlock()
	receipt := a.applySubmitInput(cmd)
	a.mu.Lock()
	a.turn.busy = false
	a.mu.Unlock()
	if receipt.Rejected() {
		t.Fatal(receipt.Error)
	}
	if err := a.CloseContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	snapshot, err := archive.Load(cfg.SessionDir, a.SessionID())
	if err != nil {
		t.Fatal(err)
	}
	resumed, err := Resume(&cfg, snapshot)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(resumed.Close)
	if receipt := resumed.applySubmitInput(cmd); receipt.Rejected() {
		t.Fatalf("same typed input rejected after restart: %+v", receipt)
	}
	changed := cmd
	copy := *cmd.Input
	changed.Input = &copy
	changed.Input.Images = []protocol.InputImage{inputPNG(t, 3)}
	if receipt := resumed.applySubmitInput(changed); !receipt.Rejected() {
		t.Fatal("different image reused input ID")
	}
	resumed.mu.Lock()
	pending := resumed.conversation.durable.PendingInputViews()[0]
	frozen := resumed.inbox.inputAttachments[pending.ID]
	resumed.mu.Unlock()
	msg := messages.Message{Role: messages.RoleUser, Content: pending.Text, ImagesFrozen: true, ImageAttachments: frozen.Attachments}
	parts, _, hasImage, err := prompt.ImageLoader(resumed.frozenImageBytes).Parts(msg, prompt.MaxAttachmentBytes)
	if err != nil || !hasImage {
		t.Fatalf("replay: %v", err)
	}
	var urls []string
	for _, part := range parts {
		if part.ImageURL != nil {
			urls = append(urls, part.ImageURL.URL)
		}
	}
	if len(urls) != 2 || urls[0] != "data:image/png;base64,"+base64.StdEncoding.EncodeToString(local.Data) || urls[1] != "data:image/png;base64,"+base64.StdEncoding.EncodeToString(pasted.Data) {
		t.Fatal("mixed local/clipboard replay lost or reordered bytes")
	}
	records, err := resumed.persistenceHandle().Read(session.Beginning)
	if err != nil {
		t.Fatal(err)
	}
	for _, record := range records {
		if queued, ok := record.Event.(*session.InputQueued); ok && queued.InputID == "image-input" {
			if len(queued.Attachments) != 2 || len(queued.InputDigest) != 64 {
				t.Fatal("missing attachment blob refs or input digest")
			}
			if strings.Contains(queued.Text, base64.StdEncoding.EncodeToString(pasted.Data)) {
				t.Fatal("raw image leaked into transcript")
			}
		}
	}
}

func TestClipboardInputCannotBypassLocalPathChecks(t *testing.T) {
	a := newAgentForTest(t)
	defer a.Close()
	for _, text := range []string{"![escape](../outside.png)", "![forged](ccdp-clipboard:1)"} {
		cmd := protocol.NewSubmitInput("invalid", protocol.SessionID(a.SessionID()), "invalid", text, protocol.InputSteer)
		cmd.Input.Images = []protocol.InputImage{inputPNG(t, 255)}
		if receipt := a.applySubmitInput(cmd); !receipt.Rejected() {
			t.Fatal("untrusted path accepted")
		}
	}
}

func TestMarkdownImagesRespectReadPolicy(t *testing.T) {
	cfg := isolatedTestConfig(t, "image-authorization-model")
	private := filepath.Join(cfg.Workspace, "private")
	if err := os.MkdirAll(private, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg.DisallowedDirectories = []string{private}
	secret := inputPNG(t, 123)
	source := filepath.Join(private, "secret.png")
	if err := os.WriteFile(source, secret.Data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(source, filepath.Join(cfg.Workspace, "alias.png")); err != nil {
		t.Fatal(err)
	}
	allowed := inputPNG(t, 45)
	if err := os.WriteFile(filepath.Join(cfg.Workspace, "allowed.png"), allowed.Data, 0o600); err != nil {
		t.Fatal(err)
	}
	provider := &formalCompletionProvider{}
	models := llm.NewModelRegistry()
	models.Register(provider)
	models.Route(cfg.Model, provider.Name())
	a, err := testNewWithOptions(t, &cfg, Options{EffectiveConfigFrozen: true, ProviderRegistry: models})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.CloseContext(context.Background()) })

	for _, path := range []string{"private/secret.png", "alias.png"} {
		if _, err := a.currentSandbox().ResolveRead(path); err == nil {
			t.Fatalf("test setup allowed denied path %q", path)
		}
		cmd := protocol.NewSubmitInput(protocol.CommandID(path), protocol.SessionID(a.SessionID()), protocol.InputID(path), "inspect ![image]("+path+")", protocol.InputSteer)
		receipt, err := a.Submit(context.Background(), cmd)
		if err != nil || !receipt.Rejected() {
			t.Fatalf("denied attachment admission: receipt=%+v err=%v", receipt, err)
		}
	}
	if provider.requestsCount() != 0 {
		t.Fatal("denied image admission reached the provider")
	}
	if err := a.persistenceFailure(); err != nil {
		t.Fatalf("rejected attachment poisoned persistence: %v", err)
	}

	// Collaboration/legacy messages are expanded at request construction.
	// They must use the frozen step policy too.
	cmd := protocol.NewSubmitInput("legacy-image", protocol.SessionID(a.SessionID()), "legacy-image", "reference ![image](alias.png)", protocol.InputMessage)
	if receipt, err := a.Submit(context.Background(), cmd); err != nil || receipt.Rejected() {
		t.Fatalf("message admission: receipt=%+v err=%v", receipt, err)
	}
	formalCompletionTurn(t, a, "allowed-image", "inspect ![image](allowed.png)")
	provider.mu.Lock()
	requests, err := json.Marshal(provider.requests)
	provider.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(requests), base64.StdEncoding.EncodeToString(secret.Data)) {
		t.Fatal("denied image bytes leaked into a provider request")
	}
	if !strings.Contains(string(requests), base64.StdEncoding.EncodeToString(allowed.Data)) {
		t.Fatal("authorized image did not reach the provider")
	}
}
