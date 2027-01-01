package agent

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"ccdp/internal/config"
	"ccdp/internal/hooks"
	"ccdp/internal/llm"
	"ccdp/internal/messages"
	"ccdp/internal/permissions"
	"ccdp/internal/protocol"
	"ccdp/internal/session"
	"ccdp/internal/session/archive"
	"ccdp/internal/testenv"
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
	child, err := a.services.supervisor.Launch(testParent(a), a.Context(), childTask{Description: "research", Role: "worker", WorkspaceMode: "isolated"}, childPurposeTask, "research")
	if err != nil {
		t.Fatal(err)
	}
	waitManaged(t, child)
	row := child.Fact.Child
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
	next, err := a.services.supervisor.Lookup(row.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	waitManaged(t, next)
	if next.Fact.Child.Run.Status != "succeeded" || next.Fact.Child.Run.Output != reply {
		t.Fatalf("continued run: %+v", next.Fact.Child.Run)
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
				models := llm.NewModelRegistry()
				models.Register(provider)
				models.Route(cfg.Model, provider.Name())
				a, err := testNewWithOptions(t, &cfg, Options{EffectiveConfigFrozen: true, ProviderRegistry: models})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(a.Close)
				r, err := a.services.supervisor.Launch(testParent(a), a.Context(), childTask{Description: "initial work"}, childPurposeTask, "input-retry")
				if err != nil {
					t.Fatal(err)
				}
				<-entered
				r.Mu.Lock()
				row := r.Fact.Child
				r.Mu.Unlock()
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
					before := len(a.services.supervisor.Directory().Runs())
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
					if len(a.services.supervisor.Directory().Runs()) != before {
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
				current, err := a.services.supervisor.Lookup(row.SessionID)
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
			r := &managedRun{Done: done, Fact: session.ChildRunRecorded{Child: protocol.ChildSession{SessionID: "queued-child", Run: protocol.RunView{ID: "queued-run", Status: "unknown"}}}, Memory: rows}
			r.MemoryBlobs, err = copyMemoryArtifacts(rows, blobs)
			if err != nil {
				t.Fatal(err)
			}
			a.services.supervisor.Directory().Restore(r.Fact.Child, r, true)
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
			if len(a.services.supervisor.Directory().Runs()) != 1 {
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
	r := &managedRun{Agent: testChildHandle(a), Fact: session.ChildRunRecorded{Child: protocol.ChildSession{SessionID: id, Run: protocol.RunView{ID: "run", Status: "succeeded"}}}}
	s := testSupervisor(a, r)
	c := s.NewClient(r, id)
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
	r.Mu.Lock()
	r.Final = protocol.SessionView{SessionID: id, Phase: protocol.PhaseClosed, Transcript: []protocol.TranscriptItem{}}
	r.Agent = nil // same Run.ID and succeeded status, only ownership changes
	r.Mu.Unlock()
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
	reloadSettingsForTest(t, a)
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
	r, err := a.services.supervisor.Launch(testParent(a), a.lifecycle.rootCtx, childTask{Description: "original", Role: "explorer", WorkspaceMode: "shared"}, childPurposeTask, "call")
	if err != nil {
		t.Fatal(err)
	}
	waitManaged(t, r)
	reader, err := a.Sessions().OpenReader(context.Background(), r.Fact.Child.SessionID)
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
	r.Mu.Lock()
	savedFinal := r.Final
	r.Final = protocol.SessionView{}
	r.Mu.Unlock()
	recovered, err := reader.Snapshot(context.Background())
	if err != nil || recovered.Settings.Model.Model != view.Settings.Model.Model || recovered.Settings.Permission.Mode != view.Settings.Permission.Mode {
		t.Fatalf("recovered view lost settings: %+v %v", recovered, err)
	}
	r.Mu.Lock()
	r.Final = savedFinal
	r.Mu.Unlock()
	cmd := protocol.NewSubmitInput("direct-followup", view.SessionID, "distinct-input-id", "followup", protocol.InputSteer)
	cmd.ExpectedRunID = view.RunID
	receipt, err := reader.Submit(context.Background(), cmd)
	if err != nil || receipt.Status != protocol.ReceiptScheduled {
		t.Fatalf("continue: %+v %v", receipt, err)
	}
	next, err := a.services.supervisor.Lookup(view.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	waitManaged(t, next)
	if next.Err != nil || next.Fact.Child.Run.Output != "followup" {
		t.Fatalf("continuation: %+v %v", next.Fact.Child.Run, next.Err)
	}
	first, followup := <-requests, <-requests
	if len(first.Tools) == 0 || !reflect.DeepEqual(first.Tools, followup.Tools) || next.Fact.Child.SessionID != view.SessionID || next.Fact.Child.Run.ID == view.RunID {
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
	current, _ := a.services.supervisor.Lookup(view.SessionID)
	if current != next {
		t.Fatal("retry created a second run")
	}
	cmd.Input.Text = "different"
	if _, err := reader.Submit(context.Background(), cmd); err == nil {
		t.Fatal("reused command accepted different text")
	}
	view, err = reader.Snapshot(context.Background())
	if err != nil || view.RunID != next.Fact.Child.Run.ID || view.Settings.Model.Model != "child-test-model" {
		t.Fatalf("reader failed to follow continuation: %+v %v", view, err)
	}
}

func TestReasoningOnlyChildCompletesAndRestoresThinking(t *testing.T) {
	p := &childRuntimeTestProvider{name: "reasoning-only"}
	p.stream = func(context.Context, llm.CompletionRequest, func(string)) (llm.StreamResult, error) {
		return llm.StreamResult{Reasoning: "I need to implement the task", FinishReason: "stop"}, nil
	}
	a, _ := newChildRuntimeTestAgent(t, p)
	r, err := a.services.supervisor.Launch(testParent(a), a.lifecycle.rootCtx, childTask{Description: "write a file"}, childPurposeTask, "call")
	if err != nil {
		t.Fatal(err)
	}
	waitManaged(t, r)
	if r.Fact.Child.Run.Status != "succeeded" {
		t.Fatalf("empty response marked %s", r.Fact.Child.Run.Status)
	}
	reader, err := a.Sessions().OpenReader(context.Background(), r.Fact.Child.SessionID)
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
		Context: context.Background(), Sessions: a.Sessions(), ReadAgent: a.services.supervisor.ReadAgent,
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

// childRuntimeTestProvider is intentionally a generic llm.Provider. These
// tests exercise the same provider registry/binding used by production child
// construction; no concrete llm.Client assertion is allowed here.
type childRuntimeTestProvider struct {
	name   string
	stream func(context.Context, llm.CompletionRequest, func(string)) (llm.StreamResult, error)
}

func (p *childRuntimeTestProvider) Name() string { return p.name }

func (p *childRuntimeTestProvider) Stream(ctx context.Context, req llm.CompletionRequest, delta func(string)) (llm.StreamResult, error) {
	return p.stream(ctx, req, delta)
}

func newChildRuntimeTestAgent(t *testing.T, p llm.Provider) (*Agent, config.Config) {
	t.Helper()
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	cfg.SessionDir = filepath.Join(cfg.Workspace, "sessions")
	cfg.Model = "child-test-model"
	cfg.BaseURL = "http://127.0.0.1:1/unreachable"
	cfg.PermissionMode = string(permissions.ModeAuto)
	cfg.AlwaysAllow = []string{"JoinChildTest"}
	cfg.EnableGuardian = config.BoolPtr(false)
	cfg.EnableProjectMemory = false
	cfg.MaxTurns = 4
	registry := llm.NewModelRegistry()
	registry.Register(p)
	registry.Route(cfg.Model, p.Name())
	a, err := testNewWithOptions(t, &cfg, Options{EffectiveConfigFrozen: true, ProviderRegistry: registry})
	if err != nil {
		t.Fatal(err)
	}
	// Exercise the synchronous driver through a test-only tool; production
	// SpawnAgent is asynchronous.
	a.services.registry.Register(joinChildTestTool{parent: a})
	t.Cleanup(a.Close)
	return a, cfg
}

func submitChildRuntimeTestInput(t *testing.T, a *Agent, id, input string) {
	t.Helper()
	cmd := protocol.NewSubmitInput(protocol.CommandID(id), protocol.SessionID(a.SessionID()), protocol.InputID(id), input, protocol.InputSteer)
	receipt, err := a.Submit(context.Background(), cmd)
	if err != nil || receipt.Rejected() {
		t.Fatalf("submit %s: %+v %v", id, receipt, err)
	}
}

func waitChildRuntimeTestIdle(t *testing.T, a *Agent) protocol.SessionView {
	t.Helper()
	deadline := time.NewTimer(8 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for {
		view, err := a.Snapshot(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if !view.Busy && view.LastTurn != nil {
			return view
		}
		select {
		case <-deadline.C:
			t.Fatalf("runtime did not finish: %+v", view.LastTurn)
		case <-tick.C:
		}
	}
}

func TestTaskChildUsesRealLoopAndAggregatesUsageOnce(t *testing.T) {
	var mu sync.Mutex
	var requests []llm.CompletionRequest
	p := &childRuntimeTestProvider{name: "child-test-provider"}
	p.stream = func(_ context.Context, req llm.CompletionRequest, _ func(string)) (llm.StreamResult, error) {
		mu.Lock()
		requests = append(requests, req)
		mu.Unlock()
		result := llm.StreamResult{PromptTokens: 7, CompletionTok: 3, FinishReason: "stop"}
		lastUser := ""
		var toolResult string
		for _, message := range req.Messages {
			if isTaskMessage(message) {
				lastUser, _ = message.Content.(string)
			}
			if message.Role == "tool" {
				toolResult, _ = message.Content.(string)
			}
		}
		switch {
		case lastUser == "independent-child":
			result.Text = "child-answer"
		case toolResult != "":
			if !strings.Contains(toolResult, "child-answer") {
				return result, fmt.Errorf("child result lost: %s", toolResult)
			}
			result.Text = "parent-answer"
		default:
			result.FinishReason = "tool_calls"
			result.ToolCalls = []llm.ToolCall{{ID: "child-call", Type: "function", Function: llm.Function{
				Name: "JoinChildTest", Arguments: llm.ArgumentsJSON(`{"description":"independent-child"}`),
			}}}
		}
		return result, nil
	}
	a, cfg := newChildRuntimeTestAgent(t, p)
	submitChildRuntimeTestInput(t, a, "delegate", "independent-parent")
	view := waitChildRuntimeTestIdle(t, a)
	if view.LastTurn.Status == protocol.TurnFailed {
		t.Fatalf("parent failed: %+v", view.LastTurn)
	}
	if len(view.History) == 0 || view.History[len(view.History)-1].Content != "parent-answer" {
		t.Fatalf("authoritative final missing: %+v", view.History)
	}
	if got := a.Usage(); got.InputTokens != 21 || got.OutputTokens != 9 || got.TurnCount != 3 {
		t.Fatalf("live parent usage: %+v", got)
	}
	if err := a.CloseContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	saved, err := archive.Load(cfg.SessionDir, a.SessionID())
	if err != nil {
		t.Fatal(err)
	}
	if saved.Usage != sessionUsage(a.Usage()) {
		t.Fatalf("replay/live divergence: %+v vs %+v", saved.Usage, a.Usage())
	}
	sessions, issues, err := archive.List(cfg.SessionDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(issues) != 0 {
		t.Fatalf("session listing reported issues: %+v", issues)
	}
	if len(sessions) != 2 {
		t.Fatalf("want independent parent + child, got %d", len(sessions))
	}
	mu.Lock()
	defer mu.Unlock()
	if len(requests) != 3 {
		t.Fatalf("expected 3 registered-provider calls, got %d", len(requests))
	}
}

func TestTaskChildCancellationDoesNotPoisonNextParentTurn(t *testing.T) {
	started := make(chan struct{})
	var once sync.Once
	p := &childRuntimeTestProvider{name: "cancel-child-test-provider", stream: func(ctx context.Context, req llm.CompletionRequest, _ func(string)) (llm.StreamResult, error) {
		last := ""
		for _, message := range req.Messages {
			if isTaskMessage(message) {
				last, _ = message.Content.(string)
			}
		}
		if last == "first" {
			once.Do(func() { close(started) })
			<-ctx.Done()
			return llm.StreamResult{}, ctx.Err()
		}
		return llm.StreamResult{Text: "continued", FinishReason: "stop", PromptTokens: 1, CompletionTok: 1}, nil
	}}
	a, _ := newChildRuntimeTestAgent(t, p)
	submitChildRuntimeTestInput(t, a, "first-input", "first")
	select {
	case <-started:
	case <-time.After(4 * time.Second):
		t.Fatal("provider did not start")
	}
	receipt, err := a.Submit(context.Background(), protocol.Command{ID: "interrupt", SessionID: protocol.SessionID(a.SessionID()), Type: protocol.CommandInterrupt})
	if err != nil || receipt.Rejected() {
		t.Fatalf("interrupt: %+v %v", receipt, err)
	}
	waitChildRuntimeTestIdle(t, a)
	submitChildRuntimeTestInput(t, a, "second-input", "second")
	view := waitChildRuntimeTestIdle(t, a)
	if view.LastTurn.Status == protocol.TurnFailed {
		t.Fatalf("cancel poisoned later turn: %+v", view.LastTurn)
	}
	if len(view.History) == 0 || view.History[len(view.History)-1].Content != "continued" {
		t.Fatalf("second result missing: %+v", view.History)
	}
}

func TestTaskChildInterruptJoinsAndAggregatesPartialUsage(t *testing.T) {
	childStarted := make(chan struct{})
	var childStartOnce sync.Once
	p := &childRuntimeTestProvider{name: "interrupt-child-test-provider"}
	p.stream = func(ctx context.Context, req llm.CompletionRequest, _ func(string)) (llm.StreamResult, error) {
		lastUser := ""
		for _, message := range req.Messages {
			if isTaskMessage(message) {
				lastUser, _ = message.Content.(string)
			}
		}
		switch lastUser {
		case "cancel-parent":
			return llm.StreamResult{FinishReason: "tool_calls", ToolCalls: []llm.ToolCall{{
				ID: "cancel-child-call", Type: "function", Function: llm.Function{
					Name: "JoinChildTest", Arguments: llm.ArgumentsJSON(`{"description":"cancel-child"}`),
				},
			}}}, nil
		case "cancel-child":
			childStartOnce.Do(func() { close(childStarted) })
			<-ctx.Done()
			// The request journal must retain usage even when the provider exits
			// because the parent turn was interrupted.
			return llm.StreamResult{PromptTokens: 5, CompletionTok: 2, FinishReason: "stop"}, ctx.Err()
		case "continue-parent":
			return llm.StreamResult{Text: "after-child-interrupt", FinishReason: "stop", PromptTokens: 3, CompletionTok: 1}, nil
		default:
			return llm.StreamResult{Text: "unexpected-input", FinishReason: "stop"}, nil
		}
	}
	a, _ := newChildRuntimeTestAgent(t, p)
	submitChildRuntimeTestInput(t, a, "cancel-parent-input", "cancel-parent")
	select {
	case <-childStarted:
	case <-time.After(4 * time.Second):
		t.Fatal("child provider did not start")
	}
	receipt, err := a.Submit(context.Background(), protocol.Command{
		ID: "interrupt-running-child", SessionID: protocol.SessionID(a.SessionID()), Type: protocol.CommandInterrupt,
	})
	if err != nil || receipt.Rejected() {
		t.Fatalf("interrupt: %+v %v", receipt, err)
	}
	view := waitChildRuntimeTestIdle(t, a)
	if view.LastTurn.Status != protocol.TurnCancelled {
		t.Fatalf("parent turn status after child interrupt=%s, want cancelled", view.LastTurn.Status)
	}
	partial := a.Usage()
	if partial.InputTokens != 5 || partial.OutputTokens != 2 || partial.TurnCount != 2 {
		t.Fatalf("partial child usage was not joined: %+v", partial)
	}

	submitChildRuntimeTestInput(t, a, "continue-parent-input", "continue-parent")
	view = waitChildRuntimeTestIdle(t, a)
	if view.LastTurn.Status == protocol.TurnFailed || len(view.History) == 0 || view.History[len(view.History)-1].Content != "after-child-interrupt" {
		t.Fatalf("next parent turn did not continue: status=%s history=%+v", view.LastTurn.Status, view.History)
	}
	if got := a.Usage(); got.InputTokens != 8 || got.OutputTokens != 3 || got.TurnCount != 3 {
		t.Fatalf("usage after continuation=%+v, want input=8 output=3 turns=3", got)
	}
}

func TestIndependentChildrenShareBoundedSlots(t *testing.T) {
	var active int32
	var maxActive int32
	p := &childRuntimeTestProvider{name: "slots-child-test-provider", stream: func(ctx context.Context, _ llm.CompletionRequest, _ func(string)) (llm.StreamResult, error) {
		current := atomic.AddInt32(&active, 1)
		for {
			old := atomic.LoadInt32(&maxActive)
			if current <= old || atomic.CompareAndSwapInt32(&maxActive, old, current) {
				break
			}
		}
		select {
		case <-time.After(40 * time.Millisecond):
		case <-ctx.Done():
			atomic.AddInt32(&active, -1)
			return llm.StreamResult{}, ctx.Err()
		}
		atomic.AddInt32(&active, -1)
		return llm.StreamResult{Text: "slot-ok", FinishReason: "stop", PromptTokens: 1, CompletionTok: 1}, nil
	}}
	a, _ := newChildRuntimeTestAgent(t, p)
	a.mu.Lock()
	// The provider-owned constructor normally sizes this once from the frozen
	// effective config. Install the same bounded parent slot set here without
	// mutating a live config after construction.
	a.children.childSlots = newChildSlots(2)
	a.mu.Unlock()
	tasks := make([]childTask, 4)
	for i := range tasks {
		tasks[i].Description = fmt.Sprintf("slot-%d", i)
	}
	results, err := runTestChildren(a, tasks, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != len(tasks) {
		t.Fatalf("results=%d, want=%d", len(results), len(tasks))
	}
	for i, result := range results {
		if result.Index != i || result.Error != "" || result.Output != "slot-ok" {
			t.Fatalf("result[%d]=%+v", i, result)
		}
	}
	if got := atomic.LoadInt32(&maxActive); got > 2 {
		t.Fatalf("child provider concurrency=%d, want <=2", got)
	}
}

func TestConcurrentLaunchersShareParentChildSlots(t *testing.T) {
	var active int32
	var maxActive int32
	p := &childRuntimeTestProvider{name: "shared-slots-child-test-provider"}
	p.stream = func(ctx context.Context, req llm.CompletionRequest, _ func(string)) (llm.StreamResult, error) {
		current := atomic.AddInt32(&active, 1)
		for {
			old := atomic.LoadInt32(&maxActive)
			if current <= old || atomic.CompareAndSwapInt32(&maxActive, old, current) {
				break
			}
		}
		defer atomic.AddInt32(&active, -1)
		select {
		case <-time.After(40 * time.Millisecond):
		case <-ctx.Done():
			return llm.StreamResult{}, ctx.Err()
		}
		lastUser := ""
		for _, message := range req.Messages {
			if isTaskMessage(message) {
				lastUser, _ = message.Content.(string)
			}
		}
		return llm.StreamResult{Text: lastUser, FinishReason: "stop", PromptTokens: 1, CompletionTok: 1}, nil
	}
	a, _ := newChildRuntimeTestAgent(t, p)
	a.mu.Lock()
	a.children.childSlots = newChildSlots(2)
	a.mu.Unlock()

	const batchCount = 2
	const tasksPerBatch = 3
	start := make(chan struct{})
	var wg sync.WaitGroup
	results := make([][]testChildResult, batchCount)
	errs := make([]error, batchCount)
	for batch := 0; batch < batchCount; batch++ {
		batch := batch
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			tasks := make([]childTask, tasksPerBatch)
			for i := range tasks {
				tasks[i].Description = fmt.Sprintf("shared-batch-%d-task-%d", batch, i)
			}
			results[batch], errs[batch] = runTestChildren(a, tasks, "")
		}()
	}
	close(start)
	wg.Wait()
	for batch := range results {
		if errs[batch] != nil {
			t.Fatalf("batch %d: %v", batch, errs[batch])
		}
		if len(results[batch]) != tasksPerBatch {
			t.Fatalf("batch %d results=%d, want=%d", batch, len(results[batch]), tasksPerBatch)
		}
		for i, result := range results[batch] {
			want := fmt.Sprintf("shared-batch-%d-task-%d", batch, i)
			if result.Index != i || result.Error != "" || result.Output != want {
				t.Fatalf("batch %d result[%d]=%+v, want ordered output %q", batch, i, result, want)
			}
		}
	}
	if got := atomic.LoadInt32(&maxActive); got > 2 {
		t.Fatalf("shared child provider concurrency=%d, want <=2", got)
	}
}

func TestChildHooksApplyToEachIndependentLaunch(t *testing.T) {
	p := &childRuntimeTestProvider{name: "hooks-child-test-provider", stream: func(_ context.Context, _ llm.CompletionRequest, _ func(string)) (llm.StreamResult, error) {
		return llm.StreamResult{Text: "hooked", FinishReason: "stop", PromptTokens: 1, CompletionTok: 1}, nil
	}}
	a, _ := newChildRuntimeTestAgent(t, p)
	hookFile := filepath.Join(t.TempDir(), "task-hooks.log")
	// Hooks run directly on the host outside the agent sandbox, so writing a
	// lifecycle log outside the workspace requires no extra sandbox grant.
	a.services.hooks = hooks.NewManager(hooks.Config{
		hooks.EventSubagentStart: {{Command: `printf 'start\n' >> "$CCDP_TEST_HOOK_FILE"`}},
		hooks.EventSubagentStop:  {{Command: `printf 'stop\n' >> "$CCDP_TEST_HOOK_FILE"`}},
	}, hooks.Options{SessionID: a.SessionID(), Workspace: a.services.cfg.Workspace, Env: []string{"CCDP_TEST_HOOK_FILE=" + hookFile}})
	if _, err := runTestChild(a, "single-hook"); err != nil {
		t.Fatal(err)
	}
	tasks := []childTask{{Description: "batch-hook-0"}, {Description: "batch-hook-1"}, {Description: "batch-hook-2"}}
	results, err := runTestChildren(a, tasks, "")
	if err != nil {
		t.Fatal(err)
	}
	for i, result := range results {
		if result.Error != "" || result.Output != "hooked" {
			t.Fatalf("batch result[%d]=%+v", i, result)
		}
	}
	// Guardians have a separate read-only path and must not trigger Task
	// lifecycle hooks.
	if _, err := a.runGuardianChild(t.Context(), "guardian-hook"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(hookFile)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(string(data), "start\n"); got != 4 {
		t.Fatalf("SubagentStart count=%d, want 4", got)
	}
	if got := strings.Count(string(data), "stop\n"); got != 4 {
		t.Fatalf("SubagentStop count=%d, want 4", got)
	}
}

func TestTaskChildUsesStepProviderAndConfigSnapshot(t *testing.T) {
	var parent *Agent
	var replaced int32
	var streamReplaced int32
	var mutate sync.Once
	preStepReplacement := &childRuntimeTestProvider{name: "pre-step-replacement-provider", stream: func(_ context.Context, _ llm.CompletionRequest, _ func(string)) (llm.StreamResult, error) {
		atomic.AddInt32(&replaced, 1)
		return llm.StreamResult{Text: "wrong-provider-child", FinishReason: "stop", PromptTokens: 1, CompletionTok: 1}, nil
	}}
	streamReplacement := &childRuntimeTestProvider{name: "stream-replacement-provider", stream: func(_ context.Context, _ llm.CompletionRequest, _ func(string)) (llm.StreamResult, error) {
		atomic.AddInt32(&streamReplaced, 1)
		return llm.StreamResult{Text: "wrong-provider-child", FinishReason: "stop", PromptTokens: 1, CompletionTok: 1}, nil
	}}
	original := &childRuntimeTestProvider{name: "original-step-provider"}
	original.stream = func(_ context.Context, req llm.CompletionRequest, _ func(string)) (llm.StreamResult, error) {
		lastUser := ""
		toolResult := ""
		for _, message := range req.Messages {
			if isTaskMessage(message) {
				lastUser, _ = message.Content.(string)
			}
			if message.Role == "tool" {
				toolResult, _ = message.Content.(string)
			}
		}
		if toolResult != "" {
			if !strings.Contains(toolResult, "original-child") {
				return llm.StreamResult{}, fmt.Errorf("child used replaced provider: %s", toolResult)
			}
			return llm.StreamResult{Text: "parent-step-final", FinishReason: "stop", PromptTokens: 1, CompletionTok: 1}, nil
		}
		if lastUser == "step-child" {
			return llm.StreamResult{Text: "original-child", FinishReason: "stop", PromptTokens: 1, CompletionTok: 1}, nil
		}
		mutate.Do(func() {
			if parent == nil {
				return
			}
			parent.mu.Lock()
			// Replace both the live route and effective endpoint while the
			// original parent request is still streaming. The active binding and
			// childStep must remain authoritative for the already-admitted Task.
			parent.services.cfg.Model = "replacement-step-model"
			parent.services.cfg.BaseURL = "http://replacement.invalid"
			parent.services.models.Register(streamReplacement)
			parent.services.models.Route("child-test-model", streamReplacement.Name())
			parent.mu.Unlock()
		})
		return llm.StreamResult{FinishReason: "tool_calls", PromptTokens: 1, CompletionTok: 1,
			ToolCalls: []llm.ToolCall{{ID: "step-task", Type: "function", Function: llm.Function{
				Name: "JoinChildTest", Arguments: llm.ArgumentsJSON(`{"description":"step-child"}`),
			}}}}, nil
	}
	a, _ := newChildRuntimeTestAgent(t, original)
	parent = a
	// Simulate a registry replacement that landed just before beginStep. The
	// active binding still points at original, but the step's frozen registry
	// therefore starts out pointing at preStepReplacement. pinChildProvider
	// must reconcile that mismatch to the binding captured by the step.
	a.services.models.Register(preStepReplacement)
	a.services.models.Route("child-test-model", preStepReplacement.Name())
	submitChildRuntimeTestInput(t, a, "step-input", "step-parent")
	view := waitChildRuntimeTestIdle(t, a)
	if view.LastTurn.Status == protocol.TurnFailed {
		t.Fatalf("parent failed: %+v", view.LastTurn)
	}
	if len(view.History) == 0 || view.History[len(view.History)-1].Content != "parent-step-final" {
		t.Fatalf("step result missing: %+v", view.History)
	}
	if got := atomic.LoadInt32(&replaced); got != 0 {
		t.Fatalf("child used a pre-step replacement provider %d time(s)", got)
	}
	if got := atomic.LoadInt32(&streamReplaced); got != 0 {
		t.Fatalf("child used a streaming replacement provider %d time(s)", got)
	}
}

func TestPreparedChildRequestRetainsFrozenWire(t *testing.T) {
	var seen []byte
	p := &childRuntimeTestProvider{name: "wire-child-test-provider", stream: func(_ context.Context, req llm.CompletionRequest, _ func(string)) (llm.StreamResult, error) {
		var err error
		seen, err = json.Marshal(req)
		return llm.StreamResult{}, err
	}}
	type customPart struct {
		Type    string      `json:"type"`
		Payload string      `json:"payload"`
		Count   json.Number `json:"count"`
	}
	part := &customPart{Type: "custom", Payload: "frozen", Count: json.Number("9007199254740993")}
	req := llm.CompletionRequest{Model: "wire", Messages: []llm.ChatMessage{{Role: "user", Content: []any{part}}}}
	call, err := llm.NewPreparedCall(p, p.Name(), "", req)
	if err != nil {
		t.Fatal(err)
	}
	defer call.Close()
	manifest := call.Manifest()
	part.Payload = "mutated"
	if _, err = call.Stream(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(seen, manifest.RequestJSON) {
		t.Fatalf("wire changed after preparation:\nmanifest=%s\nsent=%s", manifest.RequestJSON, seen)
	}
	manifest.RequestJSON[0] = 'x'
	if call.Manifest().RequestJSON[0] != '{' {
		t.Fatal("manifest bytes aliased")
	}
	cycle := map[string]any{}
	cycle["self"] = cycle
	req.Messages[0].Content = cycle
	if _, err = llm.NewPreparedCall(p, p.Name(), "", req); err == nil {
		t.Fatal("cyclic input must return error")
	}
}

func TestChildToolGateHardPolicies(t *testing.T) {
	guardian := &Agent{
		services: sessionServices{perms: permissions.NewManager(permissions.ModeAuto, permissions.Policy{})},
		children: childRuntimeBindings{childState: &childRuntimeState{
			purpose:        childPurposeGuardian,
			nonInteractive: true,
		}},
	}
	for _, name := range []string{"Write", "Edit", "Bash", "WebFetch", "SpawnAgent", "EnterPlanMode", "ExitPlanMode", "unknown"} {
		if denied, reason := ChildToolGate(guardian, messages.ToolCall{Name: name}, nil); !denied || reason == "" {
			t.Fatalf("guardian tool %q escaped hard gate: denied=%v reason=%q", name, denied, reason)
		}
	}
	if denied, reason := ChildToolGate(guardian, messages.ToolCall{Name: "Read"}, tools.NewReadTool()); denied {
		t.Fatalf("guardian read unexpectedly denied: %q", reason)
	}

	task := &Agent{
		services: sessionServices{perms: permissions.NewManager(permissions.ModeManual, permissions.Policy{})},
		children: childRuntimeBindings{childState: &childRuntimeState{
			purpose:        childPurposeTask,
			nonInteractive: true,
		}},
	}
	if denied, reason := ChildToolGate(task, messages.ToolCall{Name: "SpawnAgent"}, tools.NewAgentTool("SpawnAgent")); !denied || reason == "" {
		t.Fatalf("nested delegation escaped hard gate: denied=%v reason=%q", denied, reason)
	}
	if denied, reason := ChildToolGate(task, messages.ToolCall{Name: "Write", Arguments: map[string]any{"file_path": "x"}}, tools.NewWriteTool()); !denied || !strings.Contains(reason, "non-interactive") {
		t.Fatalf("approval Ask escaped non-interactive gate: denied=%v reason=%q", denied, reason)
	}
}

// Test convenience only: launch independent tasks through the production
// supervisor, then join them in input order to assert concurrency and outcomes.
type testChildResult struct {
	Index         int
	Description   string
	Role          string
	Workspace     string
	WorkspaceMode string
	SessionID     string
	RunID         string
	Output        string
	Error         string
}

func runTestChildren(a *Agent, tasks []childTask, callID string) ([]testChildResult, error) {
	if callID == "" {
		callID = nextRuntimeID("test-launch")
	}
	results := make([]testChildResult, len(tasks))
	runs := make([]*managedRun, len(tasks))
	for i, task := range tasks {
		results[i] = testChildResult{Index: i, Description: task.Description}
		r, err := a.services.supervisor.Launch(testParent(a), parentTurnContext(a), task, childPurposeTask, fmt.Sprintf("%s-%d", callID, i))
		if err != nil {
			results[i].Error = err.Error()
			continue
		}
		runs[i] = r
	}
	for i, r := range runs {
		if r == nil {
			continue
		}
		<-r.Done
		r.Mu.Lock()
		child := r.Fact.Child
		results[i].SessionID, results[i].RunID = string(child.SessionID), string(child.Run.ID)
		results[i].Role, results[i].Workspace, results[i].WorkspaceMode = child.Role, child.Workspace, child.WorkspaceMode
		results[i].Output = child.Run.Output
		if r.Err != nil {
			results[i].Error = r.Err.Error()
		}
		r.Mu.Unlock()
	}
	return results, nil
}

func runTestChild(a *Agent, description string) (string, error) {
	rows, err := runTestChildren(a, []childTask{{Description: description}}, "")
	if err != nil {
		return "", err
	}
	if rows[0].Error != "" {
		return rows[0].Output, fmt.Errorf("child: %s", rows[0].Error)
	}
	return rows[0].Output, nil
}

// A test-only synchronous tool exercises parent step binding and hooks without
// retaining a synchronous model-facing delegation API in production.
type joinChildTestTool struct{ parent *Agent }

func (joinChildTestTool) Name() string { return "JoinChildTest" }

func (joinChildTestTool) Description() string { return "Join one test child" }

func (joinChildTestTool) Parameters() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{"description": map[string]any{"type": "string"}}}
}

func (t joinChildTestTool) Execute(ctx *tools.Context, args map[string]any) (tools.Result, error) {
	ctx = ctx.WithArgs(args)
	text, err := func() (string, error) {
		return runTestChild(t.parent, tools.StringArg(ctx.Args, "description", ""))
	}()
	return tools.Result{Text: text}, err
}

func TestChildToolEligibilityPreservesArgumentScopedTools(t *testing.T) {
	child := &Agent{
		services: sessionServices{perms: permissions.NewManager(permissions.ModeManual, permissions.Policy{
			AlwaysAllow: []string{"Write:result.txt"},
		})},
		children: childRuntimeBindings{childState: &childRuntimeState{
			purpose:        childPurposeTask,
			nonInteractive: true,
			allowed:        map[string]bool{"Write": true},
		}},
	}
	write := tools.NewWriteTool()
	if denied, reason := childToolEligibility(child, "Write", write); denied {
		t.Fatalf("argument-scoped tool excluded from catalog: %s", reason)
	}
	for _, tc := range []struct {
		path   string
		denied bool
	}{{"result.txt", false}, {"other.txt", true}} {
		call := messages.ToolCall{Name: "Write", Arguments: map[string]any{"file_path": tc.path, "content": "x"}}
		denied, reason := ChildToolGate(child, call, write)
		if denied != tc.denied {
			t.Fatalf("Write %q: denied=%v, reason=%q", tc.path, denied, reason)
		}
		if denied && !strings.Contains(reason, "non-interactive") {
			t.Fatalf("unexpected denial: %q", reason)
		}
	}
	if denied, _ := childToolEligibility(child, "Read", tools.NewReadTool()); !denied {
		t.Fatal("tool outside frozen allowlist entered catalog")
	}
}

func TestCloneForkHistoryCompleteBoundaries(t *testing.T) {
	user := messages.Message{Role: messages.RoleUser, Content: "investigate"}
	call := messages.Message{Role: messages.RoleAssistant, ToolCalls: []messages.ToolCall{{ID: "a", Name: "Read"}, {ID: "b", Name: "Rg"}}}
	a := messages.Message{Role: messages.RoleTool, ToolCallID: "a", Content: "file evidence"}
	b := messages.Message{Role: messages.RoleTool, ToolCallID: "b", Content: "search evidence"}
	pending := messages.Message{Role: messages.RoleAssistant, ToolCalls: []messages.ToolCall{{ID: "spawn", Name: "SpawnAgent"}}}
	for _, tt := range []struct {
		name    string
		history []messages.Message
		keep    int
	}{
		{"complete parallel results in reverse order", []messages.Message{user, call, b, a}, 4},
		{"complete round before pending spawn", []messages.Message{user, call, b, a, pending}, 4},
		{"partially completed round", []messages.Message{user, call, a}, 1},
		{"missing result before another message", []messages.Message{user, call, a, user}, 1},
		{"unknown result in round", []messages.Message{user, call, a, {Role: messages.RoleTool, ToolCallID: "unknown"}}, 1},
		{"duplicate result", []messages.Message{user, call, a, a, b}, 1},
		{"orphan result", []messages.Message{user, a}, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := cloneForkHistory(tt.history)
			if !reflect.DeepEqual(got, messages.Clone(tt.history[:tt.keep])) {
				t.Fatalf("fork history = %+v, want prefix of %d messages", got, tt.keep)
			}
		})
	}
}

func TestDefaultWorkerWritesDirectlyToParentWorkspace(t *testing.T) {
	f := &fakeLLM{script: []string{"tool:Write|file_path=child.txt;content=created", "tool:Bash|command=printf verified", "text:done"}}
	a, _ := newTestAgent(t, f)
	rows, err := runTestChildren(a, []childTask{{Description: "write and verify"}}, "worker")
	if err != nil || len(rows) != 1 || rows[0].Error != "" {
		t.Fatalf("%+v %v", rows, err)
	}
	data, err := os.ReadFile(filepath.Join(a.services.cfg.Workspace, "child.txt"))
	if err != nil || string(data) != "created" {
		t.Fatalf("write=%q %v", data, err)
	}
	if rows[0].Role != "worker" || rows[0].WorkspaceMode != "shared" || rows[0].Workspace != a.services.cfg.Workspace {
		t.Fatalf("wrong defaults: %+v", rows)
	}
	saved, err := archive.Load(a.services.cfg.SessionDir, rows[0].SessionID)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, m := range saved.History {
		if m.Role == messages.RoleTool && strings.Contains(m.Content, "verified") {
			found = true
		}
	}
	if !found {
		t.Fatal("child could not execute Bash")
	}
}

func TestExplorerCanReportButCannotWrite(t *testing.T) {
	f := &fakeLLM{script: []string{"tool:Write|file_path=forbidden.txt;content=bad", "tool:SendMessage|agent_id=parent;text=write is blocked", "tool:SendMessage|agent_id=parent;text=inspection complete", "text:reported"}}
	a, _ := newTestAgent(t, f)
	a.SetChildInteraction(true)
	rows, err := runTestChildren(a, []childTask{{Description: "inspect", Role: "explorer"}}, "explorer")
	if err != nil || rows[0].Error != "" {
		t.Fatalf("%+v %v", rows, err)
	}
	if _, err := os.Stat(filepath.Join(a.services.cfg.Workspace, "forbidden.txt")); !os.IsNotExist(err) {
		t.Fatal("explorer wrote")
	}
	if !a.hasAgentMessage() {
		t.Fatal("explorer report missing")
	}
	a.mu.Lock()
	busy := a.turn.busy
	messages := len(a.conversation.durable.PendingInputViews())
	a.mu.Unlock()
	if messages != 2 {
		t.Fatalf("expected two mid-run reports, got %d", messages)
	}
	if busy {
		t.Fatal("message started idle parent")
	}
}

func TestAgentMailboxDurableAndDoesNotStartTurn(t *testing.T) {
	a := newRuntimeAgent(t)
	cmd := protocol.NewSubmitInput("mail", "", "mail", "collaboration", protocol.InputMessage)
	if receipt := a.applySubmitInput(cmd); receipt.Rejected() {
		t.Fatal(receipt.Error)
	}
	a.mu.Lock()
	busy, starting := a.turn.busy, a.hasTurnStartingInputLocked()
	a.mu.Unlock()
	if busy || starting || !a.hasAgentMessage() {
		t.Fatal("queue-only message changed turn admission")
	}
	saved, err := archive.Load(a.services.cfg.SessionDir, a.conversation.sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if len(saved.PendingInputs) != 1 || saved.PendingInputs[0].Strategy != protocol.InputMessage {
		t.Fatalf("mail replay: %+v", saved.PendingInputs)
	}
	if err := a.consumeAgentMessages(); err != nil {
		t.Fatal(err)
	}
	if a.hasAgentMessage() {
		t.Fatal("message not consumed")
	}
}

func TestAgentMessageDoesNotBlockUserSteering(t *testing.T) {
	a := newRuntimeAgent(t)
	if receipt := a.applySubmitInput(protocol.NewSubmitInput("mail-first", "", "mail-first", "progress", protocol.InputMessage)); receipt.Rejected() {
		t.Fatal(receipt.Error)
	}
	a.mu.Lock()
	a.turn.busy = true
	a.mu.Unlock()
	receipt := a.applySubmitInput(protocol.NewSubmitInput("steer-next", "", "steer-next", "new direction", protocol.InputSteer))
	a.mu.Lock()
	a.turn.busy = false
	a.mu.Unlock()
	if receipt.Rejected() {
		t.Fatal(receipt.Error)
	}
	input, ok, err := a.claimPendingInputAndAppend("turn-1", protocol.InputSteer)
	if err != nil || !ok || input.Text != "new direction" || !a.hasAgentMessage() {
		t.Fatalf("message blocked steering: %+v %v %v", input, ok, err)
	}
}

func TestChildDormantMessagesSurviveContinuation(t *testing.T) {
	f := &fakeLLM{script: []string{"text:first", "text:second"}}
	a, _ := newTestAgent(t, f)
	rows, err := runTestChildren(a, []childTask{{Description: "first"}}, "first")
	if err != nil || rows[0].Error != "" {
		t.Fatalf("%+v %v", rows, err)
	}
	id := protocol.SessionID(rows[0].SessionID)
	a.services.perms.SetMode(permissions.ModeManual)
	output, failed := executeTestTool(t, a, messages.ToolCall{ID: "queued-message", Name: "SendMessage", Arguments: map[string]any{"agent_id": string(id), "text": "remember this"}})
	if failed || !strings.Contains(output, `"status":"queued"`) {
		t.Fatalf("parent message was not queued: %s", output)
	}
	r, _ := a.services.supervisor.Lookup(id)
	r.Mu.Lock()
	pending := len(r.Fact.PendingMessages)
	r.Mu.Unlock()
	if pending != 1 {
		t.Fatal("dormant message not retained")
	}
	run, err := a.Sessions().Control(context.Background(), protocol.AgentControl{ID: "continue-child", SessionID: id, RunID: protocol.RunID(rows[0].RunID), Action: "continue", Text: "second"})
	if err != nil {
		t.Fatal(err)
	}
	next, _ := a.services.supervisor.Lookup(id)
	select {
	case <-next.Done:
	case <-time.After(8 * time.Second):
		t.Fatal("continuation hung")
	}
	if run.ID == protocol.RunID(rows[0].RunID) {
		t.Fatal("run identity reused")
	}
	saved, err := archive.Load(a.services.cfg.SessionDir, string(id))
	if err != nil {
		t.Fatal(err)
	}
	found := 0
	for _, m := range saved.History {
		if strings.Contains(m.Content, "remember this") {
			if m.Role != messages.RoleUser || m.InternalSource != protocol.CollaborationSource {
				t.Fatalf("delivered mail lost its model role or mailbox origin: %+v", m)
			}
			found++
		}
	}
	if found != 1 {
		t.Fatalf("message delivered %d times", found)
	}
}

func TestIsolatedNonGitIncludesCurrentFiles(t *testing.T) {
	a, _ := newTestAgent(t, &fakeLLM{script: []string{"text:done"}})
	if err := os.WriteFile(filepath.Join(a.services.cfg.Workspace, "untracked.txt"), []byte("working content"), 0600); err != nil {
		t.Fatal(err)
	}
	rows, err := runTestChildren(a, []childTask{{Description: "inspect", WorkspaceMode: "isolated"}}, "isolated")
	if err != nil || rows[0].Error != "" {
		t.Fatalf("%+v %v", rows, err)
	}
	dir := rows[0].Workspace
	t.Cleanup(func() {
		if err := a.removeChildWorkspace(context.Background(), dir); err != nil {
			t.Error(err)
		}
	})
	data, err := os.ReadFile(filepath.Join(dir, "untracked.txt"))
	if err != nil || string(data) != "working content" {
		t.Fatalf("%q %v", data, err)
	}
	if dir == a.services.cfg.Workspace {
		t.Fatal("not isolated")
	}
}

func TestSharedWorkerRetainsParentDeny(t *testing.T) {
	p := &childRuntimeTestProvider{name: "deny-test", stream: func(context.Context, llm.CompletionRequest, func(string)) (llm.StreamResult, error) {
		return llm.StreamResult{Text: "done", FinishReason: "stop"}, nil
	}}
	a, _ := newChildRuntimeTestAgent(t, p)
	a.services.perms.RememberDeny(permissions.SessionKey("Write", map[string]any{"file_path": "x"}))
	cfg, opts, err := childOptionsFromParent(a, childPurposeTask)
	if err != nil {
		t.Fatal(err)
	}
	task, _ := resolveChildTask(childTask{WorkspaceMode: "shared"})
	_, _, err = a.prepareChildWorkspace(context.Background(), task, &cfg, &opts)
	if err != nil {
		t.Fatal(err)
	}
	if decision, _ := opts.Permissions.Check("Write", map[string]any{"file_path": "x"}, permissions.KindWrite); decision != permissions.DecisionDeny {
		t.Fatalf("lost deny: %v", decision)
	}
	if !opts.AllowedTools["Bash"] {
		t.Fatal("worker tools were narrowed")
	}
}

func TestExplorerRetainsParentDecisionHooks(t *testing.T) {
	a, _ := newTestAgent(t, &fakeLLM{script: []string{"text:done"}})
	a.services.cfg.Hooks = hooks.Config{hooks.EventPreToolUse: {{Matcher: "Read", Command: "exit 2"}}}
	cfg, opts, err := childOptionsFromParent(a, childPurposeTask)
	if err != nil {
		t.Fatal(err)
	}
	applyChildRole(&cfg, &opts, "explorer", "shared")
	if len(cfg.Hooks[hooks.EventPreToolUse]) != 1 || !opts.ReadOnlyWorkspace || opts.AllowedTools["Bash"] {
		t.Fatal("explorer lost parent decision hooks or read-only tool cap")
	}
}

func TestIsolatedChildCanContinue(t *testing.T) {
	a, _ := newTestAgent(t, &fakeLLM{script: []string{"text:first", "text:second"}})
	rows, err := runTestChildren(a, []childTask{{Description: "first", WorkspaceMode: "isolated"}}, "isolated-continue")
	if err != nil || rows[0].Error != "" {
		t.Fatalf("%+v %v", rows, err)
	}
	t.Cleanup(func() { _ = a.removeChildWorkspace(context.Background(), rows[0].Workspace) })
	id := protocol.SessionID(rows[0].SessionID)
	_, err = a.Sessions().Control(context.Background(), protocol.AgentControl{ID: "isolated-next", SessionID: id, RunID: protocol.RunID(rows[0].RunID), Action: "continue", Text: "second"})
	if err != nil {
		t.Fatal(err)
	}
	r, _ := a.services.supervisor.Lookup(id)
	select {
	case <-r.Done:
	case <-time.After(8 * time.Second):
		t.Fatal("isolated continuation hung")
	}
	if r.Err != nil {
		t.Fatal(r.Err)
	}
}

func TestChildForkCopiesBalancedPrefix(t *testing.T) {
	a, _ := newTestAgent(t, &fakeLLM{script: []string{"text:child finished"}})
	a.mu.Lock()
	a.conversation.durable.History = []messages.Message{
		{Role: messages.RoleUser, Content: "parent context"},
		{Role: messages.RoleAssistant, Content: "prior answer"},
		{Role: messages.RoleAssistant, ToolCalls: []messages.ToolCall{{ID: "pending", Name: "SpawnAgent"}}},
	}
	a.mu.Unlock()
	rows, err := runTestChildren(a, []childTask{{Description: "child assignment"}}, "fork")
	if err != nil || rows[0].Error != "" {
		t.Fatalf("%+v %v", rows, err)
	}
	saved, err := archive.Load(a.services.cfg.SessionDir, rows[0].SessionID)
	if err != nil {
		t.Fatal(err)
	}
	if saved.ParentID != a.conversation.sessionID || len(saved.History) < 4 || saved.History[0].Content != "parent context" {
		t.Fatalf("fork lost history/lineage: %+v", saved)
	}
	for _, m := range saved.History {
		for _, call := range m.ToolCalls {
			if call.ID == "pending" {
				t.Fatal("fork copied pending tool call")
			}
		}
	}
}

func TestWorkspaceMutationBlocksSharedWorkerAdmission(t *testing.T) {
	a, _ := newTestAgent(t, &fakeLLM{script: []string{"text:done"}})
	release, err := a.reserveWorkspaceMutation()
	if err != nil {
		t.Fatal(err)
	}
	rows, err := runTestChildren(a, []childTask{{Description: "blocked", WorkspaceMode: "shared"}}, "blocked")
	if err != nil || rows[0].Error == "" {
		t.Fatalf("shared worker admitted during mutation: %+v %v", rows, err)
	}
	release()
	rows, err = runTestChildren(a, []childTask{{Description: "allowed", WorkspaceMode: "shared"}}, "allowed")
	if err != nil || rows[0].Error != "" {
		t.Fatalf("reservation not released: %+v %v", rows, err)
	}
}

func TestSharedWorkerBlocksWorkspaceMutationUntilSettled(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	p := &childRuntimeTestProvider{name: "busy-worker", stream: func(ctx context.Context, _ llm.CompletionRequest, _ func(string)) (llm.StreamResult, error) {
		close(started)
		select {
		case <-release:
			return llm.StreamResult{Text: "done", FinishReason: "stop"}, nil
		case <-ctx.Done():
			return llm.StreamResult{}, ctx.Err()
		}
	}}
	a, _ := newChildRuntimeTestAgent(t, p)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r, err := a.services.supervisor.Launch(testParent(a), ctx, childTask{Description: "wait", WorkspaceMode: "shared"}, childPurposeTask, "busy")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("child did not start")
	}
	if unlock, err := a.reserveWorkspaceMutation(); err == nil {
		unlock()
		t.Fatal("workspace mutation admitted while shared worker active")
	}
	close(release)
	select {
	case <-r.Done:
	case <-time.After(5 * time.Second):
		t.Fatal("child did not settle")
	}
	unlock, err := a.reserveWorkspaceMutation()
	if err != nil {
		t.Fatal(err)
	}
	unlock()
}

func readAgentPage(t *testing.T, a *Agent, req protocol.AgentReadRequest, budget int) protocol.AgentReadPage {
	t.Helper()
	raw, err := a.services.supervisor.ReadAgent(context.Background(), req, budget)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) > budget || !utf8.ValidString(raw) {
		t.Fatalf("page violates UTF-8 byte budget: %d > %d", len(raw), budget)
	}
	var page protocol.AgentReadPage
	if err := json.Unmarshal([]byte(raw), &page); err != nil {
		t.Fatal(err)
	}
	return page
}

func TestAgentResultPagingPinsCompletedTask(t *testing.T) {
	// Larger than the removed 256 KiB result clip, with JSON escaping and
	// multibyte boundaries. Exercise durable results, not a synthetic encoder.
	report := strings.Repeat("中文😀\"\\\n<>&", 18000)
	a, _ := newTestAgent(t, &fakeLLM{script: []string{"text:" + report, "text:second result"}})
	rows, err := runTestChildren(a, []childTask{{Description: "large report"}}, "read-large")
	if err != nil || rows[0].Error != "" {
		t.Fatalf("launch: %+v %v", rows, err)
	}
	id := protocol.SessionID(rows[0].SessionID)
	page := readAgentPage(t, a, protocol.AgentReadRequest{AgentID: id}, 4096)
	if !page.More || page.PreviousTask {
		t.Fatalf("bad first page: %+v", page)
	}
	var received strings.Builder
	received.WriteString(page.Text)
	if _, err := a.services.supervisor.Control(context.Background(), protocol.AgentControl{ID: "next-report", SessionID: id, Action: "continue", Text: "second"}); err != nil {
		t.Fatal(err)
	}
	next, _ := a.services.supervisor.Lookup(id)
	waitManaged(t, next)
	for page.More {
		page = readAgentPage(t, a, protocol.AgentReadRequest{AgentID: id, Cursor: page.NextCursor}, 4096)
		if !page.PreviousTask {
			t.Fatal("older result not identified after continuation")
		}
		received.WriteString(page.Text)
	}
	if received.String() != report {
		t.Fatalf("report was truncated, duplicated or switched: %d != %d bytes", received.Len(), len(report))
	}
	latest := readAgentPage(t, a, protocol.AgentReadRequest{AgentID: id}, 4096)
	if latest.Text != "second result" || latest.PreviousTask {
		t.Fatalf("default result is not latest: %+v", latest)
	}
	if result := readAgentPage(t, a, protocol.AgentReadRequest{AgentID: id, View: "output"}, 4096); result.Text != latest.Text || result.View != "result" {
		t.Fatalf("output without an item did not return the latest final reply: %+v", result)
	}
	// A history page is a bounded index; long thinking/output remains readable
	// by item ID rather than failing the entire page.
	seen := map[string]bool{}
	req := protocol.AgentReadRequest{AgentID: id, View: "transcript"}
	foundLong := false
	for {
		page := readAgentPage(t, a, req, 2048)
		for _, item := range page.Items {
			if seen[item.ID] {
				t.Fatal("history pagination repeated an item")
			}
			seen[item.ID] = true
			if item.Truncated && item.Kind == "assistant" {
				output := readAgentPage(t, a, protocol.AgentReadRequest{AgentID: id, ItemID: item.ID}, 2048)
				if output.More && strings.HasPrefix(report, output.Text) {
					foundLong = true
				}
			}
		}
		if !page.More {
			break
		}
		req = protocol.AgentReadRequest{AgentID: id, Cursor: page.NextCursor}
	}
	if !foundLong {
		t.Fatal("oversized history item was lost or not addressable")
	}
}

func TestAgentTextPageFitsJSONAndAdvancesUTF8Cursor(t *testing.T) {
	for _, text := range []string{"", "小", strings.Repeat("😀<>&\"\n", 1000)} {
		cursor := agentReadCursor{Agent: "child", View: "result", Run: "run"}
		var result strings.Builder
		for {
			raw, err := encodeAgentTextPage(protocol.AgentReadPage{AgentID: "child", View: "result"}, cursor, text[cursor.Offset:], false, 256)
			if err != nil || len(raw) > 256 {
				t.Fatalf("encode: bytes=%d err=%v", len(raw), err)
			}
			var page protocol.AgentReadPage
			if err := json.Unmarshal([]byte(raw), &page); err != nil {
				t.Fatal(err)
			}
			result.WriteString(page.Text)
			if !page.More {
				break
			}
			b, err := base64.RawURLEncoding.DecodeString(page.NextCursor)
			if err != nil {
				t.Fatal(err)
			}
			before := cursor.Offset
			if err := json.Unmarshal(b, &cursor); err != nil || cursor.Offset <= before || cursor.Offset != int64(result.Len()) {
				t.Fatalf("non-progressing cursor: %+v %v", cursor, err)
			}
		}
		if result.String() != text {
			t.Fatal("text did not roundtrip")
		}
	}
}

func TestAgentFinalPageDoesNotReserveUnneededCursor(t *testing.T) {
	text := strings.Repeat("x", 100)
	raw, err := encodeAgentTextPage(protocol.AgentReadPage{AgentID: "child", View: "result"}, agentReadCursor{Agent: "child", View: "result", Run: "internal-run-identity"}, text, false, 170)
	if err != nil {
		t.Fatal(err)
	}
	var page protocol.AgentReadPage
	if err := json.Unmarshal([]byte(raw), &page); err != nil {
		t.Fatal(err)
	}
	if page.More || page.Text != text || page.NextCursor != "" {
		t.Fatalf("a fitting final page was split to reserve a cursor: %+v", page)
	}
}

func (a *Agent) hasAgentMessage() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, input := range a.conversation.durable.PendingInputViews() {
		if input.Strategy == protocol.InputMessage {
			return true
		}
	}
	return false
}

func TestDelegatedResultsResumeSameParentTurnWithoutReadOrWait(t *testing.T) {
	release := map[string]chan struct{}{"child-a": make(chan struct{}), "child-b": make(chan struct{})}
	once := map[string]*sync.Once{"child-a": {}, "child-b": {}}
	finish := func(name string) { once[name].Do(func() { close(release[name]) }) }
	defer finish("child-a")
	defer finish("child-b")
	started := make(chan string, 2)
	parentSteps := make(chan int, 20)
	p := &childRuntimeTestProvider{name: "collaboration-events"}
	p.stream = func(ctx context.Context, req llm.CompletionRequest, _ func(string)) (llm.StreamResult, error) {
		first, toolResults, finals := "", 0, 0
		for _, m := range req.Messages {
			if m.Role == "tool" {
				toolResults++
			}
			if isTaskMessage(m) {
				text, _ := m.Content.(string)
				if _, child := release[text]; child {
					first = text
				}
				if msg, ok := protocol.DecodeCollaboration(text); ok && msg.Kind == "final_result" {
					finals++
				}
			}
		}
		if gate, child := release[first]; child {
			if toolResults == 0 {
				return llm.StreamResult{ToolCalls: []llm.ToolCall{{ID: "progress", Type: "function", Function: llm.Function{Name: "SendMessage", Arguments: `{"agent_id":"parent","text":"progress"}`}}}, FinishReason: "tool_calls"}, nil
			}
			started <- first
			select {
			case <-gate:
				return llm.StreamResult{Text: "report-" + first, FinishReason: "stop"}, nil
			case <-ctx.Done():
				return llm.StreamResult{}, ctx.Err()
			}
		}
		if toolResults == 0 {
			return llm.StreamResult{ToolCalls: []llm.ToolCall{
				{ID: "spawn-a", Type: "function", Function: llm.Function{Name: "SpawnAgent", Arguments: `{"task":"child-a"}`}},
				{ID: "spawn-b", Type: "function", Function: llm.Function{Name: "SpawnAgent", Arguments: `{"task":"child-b"}`}},
			}, FinishReason: "tool_calls"}, nil
		}
		parentSteps <- finals
		text := "waiting for remaining reports"
		if finals == 2 {
			text = "both reports received"
		}
		return llm.StreamResult{Text: text, FinishReason: "stop"}, nil
	}
	a, _ := newChildRuntimeTestAgent(t, p)
	a.services.cfg.MaxTurns = 20
	go a.Run()
	submitChildRuntimeTestInput(t, a, "delegate-input", "parent-task")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for i := 0; i < 2; i++ {
		select {
		case <-started:
		case <-ctx.Done():
			t.Fatal("children did not reach reporting boundary")
		}
	}
	select {
	case <-parentSteps:
	case <-ctx.Done():
		t.Fatal("parent never reached implicit wait")
	}
	waitParentPhase(t, a, protocol.PhaseWaitingAgents)
	finish("child-a")
	for {
		select {
		case n := <-parentSteps:
			if n == 1 {
				goto waitingForB
			}
		case <-ctx.Done():
			t.Fatal("first final report did not wake parent")
		}
	}
waitingForB:
	waitParentPhase(t, a, protocol.PhaseWaitingAgents)
	view, err := a.Snapshot(ctx)
	if err != nil || !view.Busy {
		t.Fatalf("parent ended with outstanding work: busy=%v err=%v", view.Busy, err)
	}
	select {
	case n := <-parentSteps:
		t.Fatalf("wait issued another model request with no event: %d", n)
	case <-time.After(50 * time.Millisecond):
	}
	finish("child-b")
	view = waitChildRuntimeTestIdle(t, a)
	if view.Phase != protocol.PhaseIdle {
		t.Fatalf("completed parent retained wait phase: %s", view.Phase)
	}
	records, _, _, err := a.services.supervisor.ReadSessionRecords(ctx, protocol.SessionID(a.conversation.sessionID))
	if err != nil {
		t.Fatal(err)
	}
	turns := 0
	for _, record := range records {
		if _, ok := record.Event.(*session.TurnFinished); ok {
			turns++
		}
	}
	if turns != 1 {
		t.Fatalf("completion finished %d parent turns, want 1; last=%+v persistence=%v", turns, view.LastTurn, a.persistenceFailure())
	}
	finals, progress := 0, 0
	for _, m := range view.History {
		if msg, ok := protocol.DecodeCollaboration(m.Content); ok {
			if msg.Kind == "final_result" {
				finals++
			} else {
				progress++
			}
		}
		for _, call := range m.ToolCalls {
			if call.Name == "ReadAgent" || call.Name == "WaitAgent" {
				t.Fatal("test should exercise automatic result delivery")
			}
		}
	}
	if finals != 2 || progress != 2 || a.hasAgentMessage() {
		t.Fatalf("delivery not exactly once: finals=%d progress=%d pending=%v", finals, progress, a.hasAgentMessage())
	}
	rows, _ := a.services.supervisor.ListChildren(ctx)
	for _, row := range rows {
		r, _ := a.services.supervisor.Lookup(row.SessionID)
		waitManaged(t, r)
		a.services.supervisor.Deliver(r) // retry must not queue another copy or start a turn
	}
	if a.hasAgentMessage() {
		t.Fatal("retry redelivered final result")
	}
}

func waitParentPhase(t *testing.T, a *Agent, phase protocol.RuntimePhase) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	sub, err := a.Watch(ctx, protocol.Cursor{})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	for {
		select {
		case update, ok := <-sub.Updates():
			if !ok {
				t.Fatalf("watch closed before %s", phase)
			}
			if update.Snapshot != nil && update.Snapshot.Phase == phase || update.State != nil && update.State.Phase == phase {
				return
			}
		case <-ctx.Done():
			t.Fatalf("parent never entered %s", phase)
		}
	}
}

func TestCancelParentWaitingForDelegatedWork(t *testing.T) {
	p := &childRuntimeTestProvider{name: "cancel-waiting-parent"}
	p.stream = func(ctx context.Context, req llm.CompletionRequest, _ func(string)) (llm.StreamResult, error) {
		hasToolResult := false
		for _, message := range req.Messages {
			if isTaskMessage(message) && message.Content == "blocked-child" {
				<-ctx.Done()
				return llm.StreamResult{}, ctx.Err()
			}
			hasToolResult = hasToolResult || message.Role == "tool"
		}
		if !hasToolResult {
			return llm.StreamResult{ToolCalls: []llm.ToolCall{{ID: "spawn", Type: "function", Function: llm.Function{
				Name: "SpawnAgent", Arguments: `{"task":"blocked-child"}`,
			}}}, FinishReason: "tool_calls"}, nil
		}
		return llm.StreamResult{Text: "waiting for child", FinishReason: "stop"}, nil
	}
	a, _ := newChildRuntimeTestAgent(t, p)
	testenv.Prepare(t, a.services.sandbox)
	go a.Run()
	submitChildRuntimeTestInput(t, a, "cancel-wait", "parent-task")
	waitParentPhase(t, a, protocol.PhaseWaitingAgents)
	a.interrupt()
	view := waitChildRuntimeTestIdle(t, a)
	if view.Phase != protocol.PhaseIdle || view.LastTurn.Status != protocol.TurnCancelled {
		t.Fatalf("cancelled wait did not settle: phase=%s outcome=%+v", view.Phase, view.LastTurn)
	}
}

func TestAgentWaitMessageCancellationAndBusyFollowup(t *testing.T) {
	p := &childRuntimeTestProvider{name: "blocked-child", stream: func(ctx context.Context, _ llm.CompletionRequest, _ func(string)) (llm.StreamResult, error) {
		<-ctx.Done()
		return llm.StreamResult{}, ctx.Err()
	}}
	a, _ := newChildRuntimeTestAgent(t, p)
	r, err := a.services.supervisor.Launch(testParent(a), a.lifecycle.rootCtx, childTask{Description: "hold", WaitPolicy: "notify"}, childPurposeTask, "blocked")
	if err != nil {
		t.Fatal(err)
	}
	id := r.Fact.Child.SessionID
	followup := protocol.AgentControl{ID: "busy-next", SessionID: id, Action: "followup", Text: "next", Strategy: protocol.InputFollowup}
	for i := 0; i < 2; i++ {
		if run, err := a.services.supervisor.Control(context.Background(), followup); err != nil || !run.Active() {
			t.Fatalf("active followup: %+v %v", run, err)
		}
	}

	for i := 0; i < 10; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		result := make(chan string, 1)
		go func() {
			reason, _ := a.waitAgentEvent(ctx)
			result <- reason
		}()
		// Arrival may race subscription. Admission must wake both old and new waits.
		msgID := protocol.CommandID(nextRuntimeID("message"))
		if receipt := a.applySubmitInput(protocol.NewSubmitInput(msgID, "", protocol.InputID(msgID), "progress", protocol.InputMessage)); receipt.Rejected() {
			t.Fatal(receipt.Error)
		}
		if reason := <-result; reason != "collaboration" {
			t.Fatalf("lost message wake: %q", reason)
		}
		cancel()
		if err := a.consumeAgentMessages(); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := a.waitAgentEvent(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("wait swallowed cancellation: %v", err)
	}
	a.interrupt()
	waitManaged(t, r)
	if r.Fact.Child.Run.Status != "cancelled" {
		t.Fatalf("parent interruption left child running: %s", r.Fact.Child.Run.Status)
	}
	if _, err := a.services.supervisor.Control(context.Background(), protocol.AgentControl{ID: "stop-idle", SessionID: id, Action: "cancel"}); err != nil {
		t.Fatal(err)
	}
	finalCtx, finishWait := context.WithTimeout(context.Background(), 3*time.Second)
	defer finishWait()
	if reason, err := a.waitAgentEvent(finalCtx); err != nil || reason != "collaboration" {
		t.Fatalf("late cancellation result not delivered: %s %v", reason, err)
	}
	if err := a.consumeAgentMessages(); err != nil {
		t.Fatal(err)
	}
	if reason, err := a.waitAgentEvent(context.Background()); err != nil || reason != "no_pending_work" {
		t.Fatalf("consumed events woke again: %s %v", reason, err)
	}
	if a.isBusy() {
		t.Fatal("late final result restarted idle parent")
	}
}

// Hold the only execution slot to exercise delivery before there is a
// child runtime. Then send another assignment during an actual model call.
func TestFollowupAcrossQueuedRunningAndIdle(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	started, release := make(chan struct{}), make(chan struct{})
	var first sync.Once
	p := &childRuntimeTestProvider{name: "followup-routing"}
	p.stream = func(ctx context.Context, req llm.CompletionRequest, _ func(string)) (llm.StreamResult, error) {
		first.Do(func() {
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
			}
		})
		return llm.StreamResult{Text: "done", FinishReason: "stop"}, nil
	}
	a, _ := newChildRuntimeTestAgent(t, p)
	a.services.cfg.MaxConcurrentAgents = 1
	slots := slotsForParent(a, childPurposeTask)
	if err := slots.acquire(ctx); err != nil {
		t.Fatal(err)
	}
	unblock := sync.OnceFunc(slots.release)
	defer unblock()
	releaseModel := sync.OnceFunc(func() { close(release) })
	defer releaseModel()

	sup := a.services.supervisor
	run, err := sup.Launch(testParent(a), ctx, childTask{Description: "initial"}, childPurposeTask, "launch")
	if err != nil {
		t.Fatal(err)
	}
	id := run.Fact.Child.SessionID
	request := func(text string) protocol.AgentControl {
		return protocol.AgentControl{ID: protocol.CommandID(text), SessionID: id, Action: "followup", Text: text, Strategy: protocol.InputFollowup}
	}
	send := func(text string) {
		t.Helper()
		if _, err := sup.Control(ctx, request(text)); err != nil {
			t.Fatalf("followup %s: %v", text, err)
		}
	}
	send("queued")
	send("queued")
	unblock()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("child never started")
	}
	send("running")
	releaseModel()
	waitManaged(t, run)
	send("running")
	if current, _ := sup.Lookup(id); current != run {
		t.Fatal("replaying an admitted steer started a new run")
	}
	conflict := request("running")
	conflict.Text = "different"
	if _, err := sup.Control(ctx, conflict); err == nil {
		t.Fatal("reused id accepted different task")
	}
	send("idle")
	next, _ := sup.Lookup(id)
	if next == run {
		t.Fatal("idle followup did not resume the child")
	}
	waitManaged(t, next)
	send("idle")
	if current, _ := sup.Lookup(id); current != next {
		t.Fatal("replaying the idle followup started another run")
	}
	records, _, _, err := sup.ReadSessionRecords(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	inputs := durableInputs(records)
	for _, key := range []protocol.InputID{"queued", "running"} {
		if inputs[key] == nil || inputs[key].receipt("", id).Status != protocol.ReceiptApplied {
			t.Fatalf("%s assignment did not reach child: %+v", key, inputs[key])
		}
	}
}

func TestPreviousRunCannotRepublishChildCard(t *testing.T) {
	a := newRuntimeAgent(t)
	id := protocol.SessionID("child-card")
	done := make(chan struct{})
	close(done)
	old := &managedRun{Parent: testParent(a), Done: done, Fact: session.ChildRunRecorded{Child: protocol.ChildSession{SessionID: id, Run: protocol.RunView{ID: "previous", Status: "succeeded"}}}}
	current := &managedRun{Parent: testParent(a), Done: done, Fact: session.ChildRunRecorded{Child: protocol.ChildSession{SessionID: id, Run: protocol.RunView{ID: "current", Status: "running"}}}}
	s := testSupervisor(a, current)
	sub, err := a.Watch(context.Background(), protocol.Cursor{})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	<-sub.Updates() // initial snapshot
	s.PublishChildOutcome(old)
	s.PublishChildOutcome(current)
	for {
		select {
		case update := <-sub.Updates():
			if update.Child == nil {
				continue
			}
			if update.Child.Session.Run.ID != "current" {
				t.Fatalf("old delivery replaced live card: %+v", update.Child.Session.Run)
			}
			return
		case <-time.After(time.Second):
			t.Fatal("current child update not published")
		}
	}
}
