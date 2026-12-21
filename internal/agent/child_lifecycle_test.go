package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"ccdp/internal/config"
	"ccdp/internal/llm"
	"ccdp/internal/plugin"
	"ccdp/internal/protocol"
	"ccdp/internal/session"
	"ccdp/internal/session/archive"
	"ccdp/internal/tools"
	"ccdp/internal/workspace"
)

func TestChildReaderSendsAfterMalformedToolCall(t *testing.T) {
	const reply = "收到"
	var attempts atomic.Int32
	provider := &childRuntimeTestProvider{name: "failed-child-continuation"}
	provider.stream = func(_ context.Context, req llm.CompletionRequest, _ func(string)) (llm.StreamResult, error) {
		for _, m := range req.Messages {
			if m.Role == "user" && m.Content == "你好" {
				return llm.StreamResult{Text: reply, FinishReason: "stop"}, nil
			}
		}
		attempts.Add(1)
		return llm.StreamResult{
			Reasoning: "searching", FinishReason: "tool_calls",
			ToolCalls: []llm.ToolCall{{ID: "incomplete", Type: "function", Function: llm.Function{
				Name: "WebFetch", Arguments: llm.ArgumentsJSON(`{"url":`),
			}}},
		}, nil
	}
	a, _ := newChildRuntimeTestAgent(t, provider)
	ctx := context.Background()
	child, err := a.services.supervisor.launch(a, a.Context(), childTask{Description: "research", Role: "worker", WorkspaceMode: "isolated"}, childPurposeTask, "research")
	if err != nil {
		t.Fatal(err)
	}
	waitManaged(t, child)
	row := child.fact.Child
	if attempts.Load() != 2 || row.Run.Status != "failed" || !strings.Contains(row.Run.Error, "invalid tool call") {
		t.Fatalf("expected invalid tool call, got %+v", row.Run)
	}
	reader, err := a.Sessions().OpenReader(ctx, row.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	sub, err := reader.Watch(ctx, protocol.Cursor{})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	cmd := protocol.NewSubmitInput("desktop-followup", row.SessionID, "desktop-followup", "你好", protocol.InputSteer)
	cmd.ExpectedRunID = row.Run.ID
	receipt, err := reader.Submit(ctx, cmd)
	if err != nil || receipt.Rejected() {
		t.Fatalf("send failed: %+v %v", receipt, err)
	}
	next, err := a.services.supervisor.lookup(row.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	waitManaged(t, next)
	if next.fact.Child.Run.Status != "succeeded" || next.fact.Child.Run.Output != reply {
		t.Fatalf("continued run: %+v", next.fact.Child.Run)
	}
}

func TestIncompleteChildCallRegeneratedBeforeDispatch(t *testing.T) {
	var requests atomic.Int32
	provider := &childRuntimeTestProvider{name: "truncated-child-call"}
	provider.stream = func(_ context.Context, req llm.CompletionRequest, _ func(string)) (llm.StreamResult, error) {
		call := llm.ToolCall{ID: "child", Type: "function", Function: llm.Function{Name: "JoinChildTest", Arguments: llm.ArgumentsJSON(`{"description":"research"}`)}}
		switch n := requests.Add(1); n {
		case 1:
			broken := call
			broken.ID, broken.Function.Arguments = "broken", llm.ArgumentsJSON(`{"description":`)
			return llm.StreamResult{FinishReason: "tool_calls", ToolCalls: []llm.ToolCall{call, broken}}, nil
		case 2:
			last := req.Messages[len(req.Messages)-1]
			hint, _ := last.Content.(string)
			if last.Role != "user" || !strings.Contains(hint, "unexpected EOF") || !strings.Contains(hint, "Reissue") {
				return llm.StreamResult{}, errors.New("missing repair instruction")
			}
			for _, m := range req.Messages {
				if len(m.ToolCalls) > 0 || m.Role == "tool" {
					return llm.StreamResult{}, errors.New("broken batch replayed")
				}
			}
			return llm.StreamResult{FinishReason: "tool_calls", ToolCalls: []llm.ToolCall{call}}, nil
		case 3:
			return llm.StreamResult{Text: "research complete", FinishReason: "stop"}, nil
		case 4:
			for _, m := range req.Messages {
				if m.Role == "tool" && strings.Contains(fmt.Sprint(m.Content), "research complete") {
					return llm.StreamResult{Text: "parent complete", FinishReason: "stop"}, nil
				}
			}
		}
		return llm.StreamResult{}, errors.New("unexpected request")
	}
	a, _ := newChildRuntimeTestAgent(t, provider)
	submitChildRuntimeTestInput(t, a, "request-research", "delegate research")
	view := waitChildRuntimeTestIdle(t, a)
	if view.LastTurn.Status != protocol.TurnSucceeded || requests.Load() != 4 || view.History[len(view.History)-1].Content != "parent complete" {
		t.Fatalf("turn=%+v requests=%d", view.LastTurn, requests.Load())
	}
	for _, item := range view.Transcript {
		if item.Kind == "error" || item.CallID == "broken" || strings.Contains(item.Text, "Reissue the needed calls") {
			t.Fatalf("invalid batch or repair leaked into transcript: %+v", item)
		}
	}
}

func TestSettledChildInputRetryDoesNotStartContinuation(t *testing.T) {
	for _, memory := range []bool{false, true} {
		for _, cancelled := range []bool{false, true} {
			t.Run(fmt.Sprintf("memory=%v/cancelled=%v", memory, cancelled), func(t *testing.T) {
				entered, release := make(chan struct{}), make(chan struct{})
				var calls atomic.Int32
				provider := &childRuntimeTestProvider{name: "child-input-retry", stream: func(ctx context.Context, _ llm.CompletionRequest, _ func(string)) (llm.StreamResult, error) {
					if calls.Add(1) == 1 {
						close(entered)
						select {
						case <-release:
						case <-ctx.Done():
							return llm.StreamResult{}, ctx.Err()
						}
					}
					return llm.StreamResult{Text: "answer", FinishReason: "stop"}, nil
				}}
				cfg := isolatedTestConfig(t, provider.Name())
				cfg.NoSessionPersistence = memory
				models := plugin.NewModelRegistry()
				models.Register(provider)
				models.Route(cfg.Model, provider.Name())
				a, err := testNewWithOptions(t, &cfg, Options{EffectiveConfigFrozen: true, ProviderRegistry: models})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(a.Close)
				r, err := a.services.supervisor.launch(a, a.Context(), childTask{Description: "initial work"}, childPurposeTask, "input-retry")
				if err != nil {
					t.Fatal(err)
				}
				<-entered
				r.mu.Lock()
				row := r.fact.Child
				r.mu.Unlock()
				reader, err := a.Sessions().OpenReader(context.Background(), row.SessionID)
				if err != nil {
					t.Fatal(err)
				}
				cmd := protocol.NewSubmitInput("followup-command", row.SessionID, "followup-input", "followup work", protocol.InputFollowup)
				cmd.ExpectedRunID = row.Run.ID
				cmd.Input.Images = []protocol.InputImage{inputPNG(t, 50)}
				receipt, err := reader.Submit(context.Background(), cmd)
				if err != nil || receipt.Rejected() {
					t.Fatalf("queue: %+v %v", receipt, err)
				}
				if cancelled {
					_, err = reader.Submit(context.Background(), protocol.Command{ID: "interrupt", SessionID: row.SessionID, ExpectedRunID: row.Run.ID, Type: protocol.CommandInterrupt})
					if err != nil {
						t.Fatal(err)
					}
				} else {
					close(release)
				}
				waitManaged(t, r)
				wantCalls := int32(2)
				if cancelled {
					wantCalls = 1
				}
				if calls.Load() != wantCalls {
					t.Fatalf("initial turns=%d, want %d", calls.Load(), wantCalls)
				}
				assertRetry := func(a *Agent, reader protocol.SessionClient, cmd protocol.Command) {
					t.Helper()
					before := len(a.services.supervisor.directory.Runs())
					receipt, err := reader.Submit(context.Background(), cmd)
					if err != nil || receipt.CommandID != cmd.ID {
						t.Fatalf("retry: %+v %v", receipt, err)
					}
					if cancelled {
						if receipt.Error == nil || receipt.Error.Code != protocol.ErrorInvalidState || receipt.Error.Message == "" {
							t.Fatalf("cancelled input lost terminal rejection: %+v", receipt)
						}
					} else if receipt.Status != protocol.ReceiptApplied {
						t.Fatalf("delivered input lost applied receipt: %+v", receipt)
					}
					if len(a.services.supervisor.directory.Runs()) != before {
						t.Fatal("old input created a new run")
					}
				}
				assertRetry(a, reader, cmd)
				// A fresh identity still starts work. The old input must also stay
				// terminal after this continuation replaces the current run.
				next := protocol.NewSubmitInput("new-command", row.SessionID, "new-input", "new work", protocol.InputFollowup)
				receipt, err = reader.Submit(context.Background(), next)
				if err != nil || receipt.Rejected() {
					t.Fatalf("fresh continuation: %+v %v", receipt, err)
				}
				current, err := a.services.supervisor.lookup(row.SessionID)
				if err != nil || current == r {
					t.Fatalf("missing continuation: %v", err)
				}
				waitManaged(t, current)
				if calls.Load() != wantCalls+1 {
					t.Fatalf("continuation calls=%d", calls.Load())
				}
				assertRetry(a, reader, cmd)
				again := cmd
				again.ID = "same-input-new-envelope"
				assertRetry(a, reader, again)
				var reopened *Agent
				if memory {
					reopened, err = a.OpenSession(a.SessionID())
				} else {
					if err := a.CloseContext(context.Background()); err != nil {
						t.Fatal(err)
					}
					var snapshot *archive.Snapshot
					snapshot, err = archive.Load(cfg.SessionDir, a.SessionID())
					if err == nil {
						reopened, err = Resume(&cfg, snapshot)
					}
				}
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(reopened.Close)
				restoredReader, err := reopened.Sessions().OpenReader(context.Background(), row.SessionID)
				if err != nil {
					t.Fatal(err)
				}
				assertRetry(reopened, restoredReader, cmd)
				for _, change := range []string{"text", "strategy", "image"} {
					conflict := cmd
					input := *cmd.Input
					conflict.ID = protocol.CommandID("conflict-" + change)
					conflict.Input = &input
					switch change {
					case "text":
						input.Text += " changed"
					case "strategy":
						input.Strategy = protocol.InputSteer
					case "image":
						input.Images = []protocol.InputImage{inputPNG(t, 51)}
					}
					receipt, err := restoredReader.Submit(context.Background(), conflict)
					if err != nil || receipt.Error == nil || receipt.Error.Code != protocol.ErrorInvalidCommand {
						t.Fatalf("%s conflict: %+v %v", change, receipt, err)
					}
				}
			})
		}
	}
}

func TestStoppedChildQueuedInputRequiresFreshIdentity(t *testing.T) {
	for _, strategy := range []protocol.InputStrategy{protocol.InputFollowup, protocol.InputMessage} {
		t.Run(string(strategy), func(t *testing.T) {
			a, _ := sessionRepairAgent(t, true)
			p, err := openSessionPersistence(a.services.cfg, "queued-child", a.conversation.createdAt)
			if err != nil {
				t.Fatal(err)
			}
			defer p.Close()
			cmd := protocol.NewSubmitInput("retry-command", "queued-child", "queued-input", "work", strategy)
			digest, err := submitInputDigest(*cmd.Input)
			if err != nil {
				t.Fatal(err)
			}
			if err := p.PersistInputQueuedWithDigest("queued-input", "work", string(strategy), "turn-1", a.conversation.createdAt, digest); err != nil {
				t.Fatal(err)
			}
			rows, blobs, _, err := p.ReadSnapshot()
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan struct{})
			close(done)
			r := &managedRun{done: done, fact: session.ChildRunRecorded{Child: protocol.ChildSession{SessionID: "queued-child", Run: protocol.RunView{ID: "queued-run", Status: "unknown"}}}, memory: rows}
			r.memoryBlobs, err = copyMemoryArtifacts(rows, blobs)
			if err != nil {
				t.Fatal(err)
			}
			a.services.supervisor.directory.Restore(r.fact.Child, r, true)
			reader, err := a.Sessions().OpenReader(context.Background(), "queued-child")
			if err != nil {
				t.Fatal(err)
			}
			receipt, err := reader.Submit(context.Background(), cmd)
			if err != nil {
				t.Fatal(err)
			}
			if strategy == protocol.InputMessage {
				if receipt.Status != protocol.ReceiptScheduled {
					t.Fatalf("undelivered mailbox message lost its queued receipt: %+v", receipt)
				}
			} else if receipt.Error == nil || receipt.Error.Code != protocol.ErrorInvalidState {
				t.Fatalf("abandoned input was silently accepted: %+v", receipt)
			}
			if len(a.services.supervisor.directory.Runs()) != 1 {
				t.Fatal("queued input retry created a run")
			}
		})
	}
}

func TestClosedRuntimeSnapshotKeepsDurableRevision(t *testing.T) {
	a := newRuntimeAgent(t)
	for _, id := range []protocol.InputID{"mail-1", "mail-2", "mail-3"} {
		r := a.applySubmitInput(protocol.NewSubmitInput(protocol.CommandID(id), "", id, "progress", protocol.InputMessage))
		if r.Rejected() {
			t.Fatal(r.Error)
		}
	}
	before, err := a.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := a.CloseContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	after, err := a.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if after.Revision.LogSeq < before.Revision.LogSeq {
		t.Fatalf("closed snapshot rolled revision backward: before=%+v after=%+v", before.Revision, after.Revision)
	}
}

func TestWatchDuringRuntimeCloseReturnsNoSubscription(t *testing.T) {
	a := newRuntimeAgent(t)
	// Keep the owner alive in the interval after close begins so it receives
	// the request and rejects registration.
	a.mu.Lock()
	a.lifecycle.closing = true
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		a.lifecycle.closing = false
		a.mu.Unlock()
	}()
	sub, err := a.Watch(context.Background(), protocol.Cursor{})
	if err == nil || sub != nil {
		t.Fatalf("watch during close returned subscription %T, error %v", sub, err)
	}
}

func TestChildWatchPublishesIdleOnRuntimeDetach(t *testing.T) {
	a := newRuntimeAgent(t)
	a.mu.Lock()
	a.lifecycle.phase = protocol.PhaseStopping
	a.mu.Unlock()
	id := protocol.SessionID(a.conversation.sessionID)
	r := &managedRun{agent: a, fact: session.ChildRunRecorded{Child: protocol.ChildSession{SessionID: id, Run: protocol.RunView{ID: "run", Status: "succeeded"}}}}
	s := testSupervisor(a, r)
	c := &managedClient{supervisor: s, run: r, id: id}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	sub, err := c.Watch(ctx, protocol.Cursor{})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	// The initial snapshot precedes observer attachment. Wait for its own
	// full snapshot so it has recorded the terminal run status and instance.
	count := 0
	for count < 2 {
		select {
		case u := <-sub.Updates():
			if u.Type == protocol.UpdateSnapshot && u.Snapshot != nil && u.Snapshot.Phase == protocol.PhaseStopping {
				count++
			}
		case <-ctx.Done():
			t.Fatal("observer did not attach")
		}
	}
	r.mu.Lock()
	r.final = protocol.SessionView{SessionID: id, Phase: protocol.PhaseClosed, Transcript: []protocol.TranscriptItem{}}
	r.agent = nil // same Run.ID and succeeded status, only ownership changes
	r.mu.Unlock()
	for {
		select {
		case u := <-sub.Updates():
			if u.Type == protocol.UpdateSnapshot && u.Snapshot != nil && u.Snapshot.Phase == protocol.PhaseIdle && !u.Snapshot.Closing && !u.Snapshot.Busy {
				return
			}
		case <-ctx.Done():
			t.Fatal("child watch retained stopping after instance detached")
		}
	}
}

func TestChildSlotsResizeKeepsActiveReservations(t *testing.T) {
	slots := newChildSlots(2)
	if err := slots.acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := slots.acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	slots.setLimit(1)
	slots.release()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := slots.acquire(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("shrink admitted waiter: %v", err)
	}
	slots.release()
	if err := slots.acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	acquired := make(chan error, 1)
	go func() { acquired <- slots.acquire(context.Background()) }()
	slots.setLimit(2)
	select {
	case err := <-acquired:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("growth did not wake queued child")
	}
	slots.release()
	slots.release()
	slots.mu.Lock()
	active := slots.active
	slots.mu.Unlock()
	if active != 0 {
		t.Fatalf("leaked reservations=%d", active)
	}
}

func TestGuardianSlotsIndependentFromTaskAndToolLimits(t *testing.T) {
	cfg := config.Default()
	cfg.MaxParallelTools = 1
	cfg.MaxConcurrentAgents = 2
	a := &Agent{}
	a.services.cfg = &cfg
	task := slotsForParent(a, childPurposeTask)
	if task != slotsForParent(a, childPurposeReview) {
		t.Fatal("review must share task quota")
	}
	for i := 0; i < 2; i++ {
		if err := task.acquire(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	guardian := slotsForParent(a, childPurposeGuardian)
	if guardian == task {
		t.Fatal("guardian shares task quota")
	}
	if err := guardian.acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	cfg.MaxConcurrentAgents = 1
	task.setLimit(cfg.MaxConcurrentAgents)
	if slotsForParent(a, childPurposeTask) != task || slotsForParent(a, childPurposeGuardian) != guardian {
		t.Fatal("limiter identity changed")
	}
	guardian.release()
	task.release()
	task.release()
}

func TestChildTaskDefaults(t *testing.T) {
	for _, tc := range []struct{ role, workspace string }{{"worker", "shared"}, {"explorer", "shared"}} {
		task, err := resolveChildTask(childTask{Role: tc.role})
		if err != nil || task.WorkspaceMode != tc.workspace || task.ContextMode != "fork" {
			t.Fatalf("%+v %v", task, err)
		}
	}
}

func TestReloadResizesExistingChildLimiter(t *testing.T) {
	provider := &childRuntimeTestProvider{name: "resize-reload", stream: func(context.Context, llm.CompletionRequest, func(string)) (llm.StreamResult, error) {
		return llm.StreamResult{Text: "ok", FinishReason: "stop"}, nil
	}}
	a := newJournalRuntimeAgent(t, provider)
	task := slotsForParent(a, childPurposeTask)
	guardian := slotsForParent(a, childPurposeGuardian)
	if err := task.acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer task.release()
	if err := os.MkdirAll(filepath.Join(a.services.cfg.Workspace, ".ccdp"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(a.services.cfg.Workspace, ".ccdp", "settings.json"), []byte(`{"max_parallel_tools":2,"max_concurrent_agents":1}`), 0600); err != nil {
		t.Fatal(err)
	}
	changeSettingsForTest(t, a, "")
	if task != slotsForParent(a, childPurposeTask) || guardian != slotsForParent(a, childPurposeGuardian) {
		t.Fatal("reload replaced an active limiter")
	}
	cfg := a.configSnapshot()
	task.mu.Lock()
	limit, active := task.max, task.active
	task.mu.Unlock()
	if cfg.MaxParallelTools != 2 || cfg.MaxConcurrentAgents != 1 || limit != 1 || active != 1 {
		t.Fatalf("reload lost limit or reservation: tools=%d agents=%d limit=%d active=%d", cfg.MaxParallelTools, cfg.MaxConcurrentAgents, limit, active)
	}
}

func TestChildViewCompletedSnapshotAndDirectContinuation(t *testing.T) {
	p := &childRuntimeTestProvider{name: "child-view"}
	requests := make(chan llm.CompletionRequest, 4)
	p.stream = func(_ context.Context, req llm.CompletionRequest, _ func(string)) (llm.StreamResult, error) {
		requests <- req
		text := ""
		for _, m := range req.Messages {
			if isTaskMessage(m) {
				text, _ = m.Content.(string)
			}
		}
		return llm.StreamResult{Text: text, FinishReason: "stop"}, nil
	}
	a, _ := newChildRuntimeTestAgent(t, p)
	r, err := a.services.supervisor.launch(a, a.lifecycle.rootCtx, childTask{Description: "original", Role: "explorer", WorkspaceMode: "shared"}, childPurposeTask, "call")
	if err != nil {
		t.Fatal(err)
	}
	waitManaged(t, r)
	reader, err := a.Sessions().OpenReader(context.Background(), r.fact.Child.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	view, err := reader.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if view.Settings.Model.Model != "child-test-model" || view.Settings.Permission.Mode != "auto" || view.Closing || view.Busy || view.Phase != protocol.PhaseIdle || len(view.Transcript) == 0 {
		t.Fatalf("completed view lost settings or transcript: %+v", view)
	}
	// Simulate a recovered reader with no retained in-process final snapshot.
	r.mu.Lock()
	savedFinal := r.final
	r.final = protocol.SessionView{}
	r.mu.Unlock()
	recovered, err := reader.Snapshot(context.Background())
	if err != nil || recovered.Settings.Model.Model != view.Settings.Model.Model || recovered.Settings.Permission.Mode != view.Settings.Permission.Mode {
		t.Fatalf("recovered view lost settings: %+v %v", recovered, err)
	}
	r.mu.Lock()
	r.final = savedFinal
	r.mu.Unlock()
	cmd := protocol.NewSubmitInput("direct-followup", view.SessionID, "distinct-input-id", "followup", protocol.InputSteer)
	cmd.ExpectedRunID = view.RunID
	receipt, err := reader.Submit(context.Background(), cmd)
	if err != nil || receipt.Status != protocol.ReceiptScheduled {
		t.Fatalf("continue: %+v %v", receipt, err)
	}
	next, err := a.services.supervisor.lookup(view.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	waitManaged(t, next)
	if next.err != nil || next.fact.Child.Run.Output != "followup" {
		t.Fatalf("continuation: %+v %v", next.fact.Child.Run, next.err)
	}
	first, followup := <-requests, <-requests
	if len(first.Tools) == 0 || !reflect.DeepEqual(first.Tools, followup.Tools) || next.fact.Child.SessionID != view.SessionID || next.fact.Child.Run.ID == view.RunID {
		t.Fatal("continuation must use the original child session and tool catalog in a fresh run")
	}
	for _, def := range followup.Tools {
		if slices.Contains([]string{"Bash", "Edit", "Write", "SpawnAgent"}, def.Function.Name) {
			t.Fatalf("explorer acquired %s", def.Function.Name)
		}
	}
	for _, m := range followup.Messages {
		if m.ToolUpdate != nil && !m.ToolUpdate.Initial {
			t.Fatalf("continuing an unchanged explorer injected a tool update: %+v", m.ToolUpdate)
		}
	}
	repeated, err := reader.Submit(context.Background(), cmd)
	if err != nil || repeated.Status != protocol.ReceiptApplied || repeated.Revision.LogSeq == 0 {
		t.Fatalf("retry: %+v %v", repeated, err)
	}
	current, _ := a.services.supervisor.lookup(view.SessionID)
	if current != next {
		t.Fatal("retry created a second run")
	}
	cmd.Input.Text = "different"
	if _, err := reader.Submit(context.Background(), cmd); err == nil {
		t.Fatal("reused command accepted different text")
	}
	view, err = reader.Snapshot(context.Background())
	if err != nil || view.RunID != next.fact.Child.Run.ID || view.Settings.Model.Model != "child-test-model" {
		t.Fatalf("reader failed to follow continuation: %+v %v", view, err)
	}
}

func TestReasoningOnlyChildCompletesAndRestoresThinking(t *testing.T) {
	p := &childRuntimeTestProvider{name: "reasoning-only"}
	p.stream = func(context.Context, llm.CompletionRequest, func(string)) (llm.StreamResult, error) {
		return llm.StreamResult{Reasoning: "I need to implement the task", FinishReason: "stop"}, nil
	}
	a, _ := newChildRuntimeTestAgent(t, p)
	r, err := a.services.supervisor.launch(a, a.lifecycle.rootCtx, childTask{Description: "write a file"}, childPurposeTask, "call")
	if err != nil {
		t.Fatal(err)
	}
	waitManaged(t, r)
	if r.fact.Child.Run.Status != "succeeded" {
		t.Fatalf("empty response marked %s", r.fact.Child.Run.Status)
	}
	reader, err := a.Sessions().OpenReader(context.Background(), r.fact.Child.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	view, err := reader.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, item := range view.Transcript {
		if item.Kind == "thinking" && item.Text == "I need to implement the task" {
			found = true
		}
	}
	if !found {
		t.Fatal("settled child lost saved reasoning")
	}
	output, err := executeToolText(tools.NewAgentTool("ReadAgent"), &tools.Context{
		Context: context.Background(), Sessions: a.Sessions(), ReadAgent: a.services.supervisor.readAgent,
		Args: map[string]any{"view": "transcript", "agent_id": string(view.SessionID)},
	})
	if err != nil {
		t.Fatal(err)
	}
	var history protocol.TranscriptPage
	if err := json.Unmarshal([]byte(output), &history); err != nil {
		t.Fatal(err)
	}
	found = false
	for _, item := range history.Items {
		if item.Kind != "thinking" {
			continue
		}
		found = true
		page, err := a.Sessions().ReadOutput(context.Background(), view.SessionID, item.ID, 0, 1024)
		if err != nil || page.Text != "I need to implement the task" {
			t.Fatalf("read saved thinking: %+v, %v", page, err)
		}
	}
	if !found {
		t.Fatal("output without item_id did not return saved thinking")
	}
}

func TestReasoningOnlyMainCompletesNormally(t *testing.T) {
	p := &childRuntimeTestProvider{name: "reasoning-only-main"}
	p.stream = func(context.Context, llm.CompletionRequest, func(string)) (llm.StreamResult, error) {
		return llm.StreamResult{Reasoning: "Still planning the task", FinishReason: "stop"}, nil
	}
	a, _ := newChildRuntimeTestAgent(t, p)
	go a.Run()
	submitChildRuntimeTestInput(t, a, "reasoning-only-main-input", "implement the task")
	view := waitChildRuntimeTestIdle(t, a)
	if view.LastTurn.Status != protocol.TurnSucceeded {
		t.Fatalf("reasoning-only main turn marked %s", view.LastTurn.Status)
	}
	for _, item := range view.Transcript {
		if item.Kind == "error" {
			t.Fatalf("normal completion produced error: %+v", item)
		}
	}
}

func TestProviderLengthLimitContinuesWithoutConfiguredCap(t *testing.T) {
	calls := 0
	p := &childRuntimeTestProvider{name: "provider-length"}
	p.stream = func(context.Context, llm.CompletionRequest, func(string)) (llm.StreamResult, error) {
		calls++
		if calls == 1 {
			return llm.StreamResult{Reasoning: "unfinished thought", FinishReason: "length"}, nil
		}
		return llm.StreamResult{Text: "finished answer", FinishReason: "stop"}, nil
	}
	a, cfg := newChildRuntimeTestAgent(t, p)
	if cfg.ModelConfigFor(cfg.Model).MaxOutputTokens != 0 {
		t.Fatal("test requires no explicit model output cap")
	}
	go a.Run()
	submitChildRuntimeTestInput(t, a, "length-input", "finish task")
	view := waitChildRuntimeTestIdle(t, a)
	if calls != 2 || view.LastTurn.Status != protocol.TurnSucceeded {
		t.Fatalf("calls=%d outcome=%+v", calls, view.LastTurn)
	}
}

// Opt-in measurement against a real checkout. Only reads workspace files;
// all snapshots and session records are written into the test directory.
func TestProfileFinalization(t *testing.T) {
	root := os.Getenv("CCDP_PROFILE_WORKSPACE")
	if root == "" {
		t.Skip("set CCDP_PROFILE_WORKSPACE to measure a real workspace")
	}
	cfg := config.Default()
	cfg.Workspace, cfg.SessionDir = root, t.TempDir()
	cfg.PermissionMode = "auto"
	cfg.EnableGuardian = config.BoolPtr(false)
	cfg.EnableProjectMemory = true
	cfg.ProjectMemoryDir = t.TempDir()
	cfg.MCPServers = nil
	a, err := testNew(t, &cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	measure := func(name string, work func() error) {
		start := time.Now()
		if err := work(); err != nil {
			t.Fatal(name, err)
		}
		t.Logf("%s: %s", name, time.Since(start))
	}
	measure("inventory", func() error {
		paths, err := workspace.Inventory(context.Background(), root, a.services.sandbox.Snapshot())
		t.Logf("inventory files: %d", len(paths))
		return err
	})
	var point session.RecoveryPointRecorded
	measure("checkpoint_before", func() error {
		var err error
		point, err = a.captureRecoveryPoint(context.Background(), "profile-turn", "profile")
		return err
	})
	measure("checkpoint_after_unchanged", func() error { return a.sealRecoveryPoint(context.Background(), point) })
	measure("turn_finished_fact", func() error { return a.persistTurnFinished("profile-turn", "success", "", time.Second) })
	measure("project_memory", func() error { _, err := projectMemorySection(cfg); return err })
}
