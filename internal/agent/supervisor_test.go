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
	"testing"
	"time"

	agentsup "ccdp/internal/agent/supervisor"
	"ccdp/internal/config"
	"ccdp/internal/llm"
	"ccdp/internal/mcp"
	"ccdp/internal/messages"
	"ccdp/internal/protocol"
	"ccdp/internal/session"
	"ccdp/internal/session/archive"
	"ccdp/internal/sessionview"
	"ccdp/internal/tools"
)

func testSupervisor(root *Agent, runs ...*managedRun) *SessionSupervisor {
	s := agentsup.NewMinimal(supervisorRootAdapter{Agent: root}, supervisorHooks())
	for _, r := range runs {
		s.Directory().Restore(r.Fact.Child, r, true)
	}
	return s
}

func testParent(a *Agent) agentsup.Parent           { return supervisorParentAdapter{a: a} }
func testChildHandle(a *Agent) agentsup.ChildHandle { return supervisorChildHandle{Agent: a} }

func testPrepare(s *SessionSupervisor, parent *Agent, purpose, system string) (config.Config, Options, *mcp.StepLease, *tools.Lease, error) {
	prep, err := s.Prepare(testParent(parent), purpose, system)
	if err != nil {
		return config.Config{}, Options{}, nil, nil, err
	}
	opts, _ := prep.Opaque.(Options)
	opts.NonInteractive = prep.NonInteractive
	return prep.Config, opts, prep.Lease, prep.ToolLease, nil
}

func waitManaged(t *testing.T, r *managedRun) {
	t.Helper()
	select {
	case <-r.Done:
	case <-time.After(8 * time.Second):
		t.Fatal("managed run failed to settle")
	}
}

func TestSupervisorObservationDoesNotOwnExecution(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	var cancelled atomic.Bool
	p := &childRuntimeTestProvider{name: "observe"}
	p.stream = func(ctx context.Context, _ llm.CompletionRequest, delta func(string)) (llm.StreamResult, error) {
		delta("partial")
		close(started)
		select {
		case <-release:
		case <-ctx.Done():
			cancelled.Store(true)
			return llm.StreamResult{}, ctx.Err()
		}
		return llm.StreamResult{Text: "finished", FinishReason: "stop", PromptTokens: 3, CompletionTok: 2}, nil
	}
	a, _ := newChildRuntimeTestAgent(t, p)
	r, err := a.services.supervisor.Launch(testParent(a), a.lifecycle.rootCtx, childTask{Description: "observe me"}, childPurposeTask, "call")
	if err != nil {
		t.Fatal(err)
	}
	<-started
	reader, err := a.Sessions().OpenReader(context.Background(), r.Fact.Child.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	sub, err := reader.Watch(context.Background(), protocol.Cursor{})
	if err != nil {
		t.Fatal(err)
	}
	u := <-sub.Updates()
	if u.Snapshot == nil || len(u.Snapshot.Transcript) < 2 {
		t.Fatalf("missing recoverable live transcript: %+v", u.Snapshot)
	}
	_ = sub.Close()
	if cancelled.Load() {
		t.Fatal("detaching observation cancelled execution")
	}
	close(release)
	waitManaged(t, r)
	view, err := reader.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, item := range view.Transcript {
		if item.Text == "finished" {
			found = true
		}
	}
	if !found {
		t.Fatalf("finished transcript not retained: %+v", view.Transcript)
	}
	if a.Usage().InputTokens != 3 {
		t.Fatalf("usage not accounted: %+v", a.Usage())
	}
	r.Mu.Lock()
	reply := enqueueRunOutcomeLocked(r)
	r.Mu.Unlock()
	err = r.Parent.WaitChildRecord(reply)
	if err != nil {
		t.Fatal(err)
	}
	if a.Usage().InputTokens != 3 {
		t.Fatal("replayed result counted usage twice")
	}
}

func TestSupervisorRegistersQueuedChildrenAndCancelsOnlyTarget(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	p := &childRuntimeTestProvider{name: "queue"}
	p.stream = func(ctx context.Context, _ llm.CompletionRequest, _ func(string)) (llm.StreamResult, error) {
		close(started)
		select {
		case <-release:
		case <-ctx.Done():
			return llm.StreamResult{}, ctx.Err()
		}
		return llm.StreamResult{Text: "first", FinishReason: "stop"}, nil
	}
	a, _ := newChildRuntimeTestAgent(t, p)
	a.children.childSlots = newChildSlots(1)
	r1, err := a.services.supervisor.Launch(testParent(a), a.lifecycle.rootCtx, childTask{Description: "first"}, childPurposeTask, nextRuntimeID("test-call"))
	if err != nil {
		t.Fatal(err)
	}
	<-started
	r2, err := a.services.supervisor.Launch(testParent(a), a.lifecycle.rootCtx, childTask{Description: "second"}, childPurposeTask, nextRuntimeID("test-call"))
	if err != nil {
		t.Fatal(err)
	}
	rows, err := a.Sessions().ListChildren(context.Background())
	if err != nil || len(rows) != 2 {
		t.Fatalf("queued children absent: %+v %v", rows, err)
	}
	_, err = a.Sessions().Control(context.Background(), protocol.AgentControl{ID: "cancel-queued", SessionID: r2.Fact.Child.SessionID, RunID: r2.Fact.Child.Run.ID, Action: "cancel"})
	if err != nil {
		t.Fatal(err)
	}
	waitManaged(t, r2)
	if !errors.Is(r2.Err, context.Canceled) {
		t.Fatalf("queued cancellation: %v", r2.Err)
	}
	select {
	case <-r1.Done:
		t.Fatal("sibling was cancelled")
	default:
	}
	close(release)
	waitManaged(t, r1)
}

func TestSupervisorAcceptedFollowupIsJoined(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	p := &childRuntimeTestProvider{name: "followup"}
	p.stream = func(ctx context.Context, _ llm.CompletionRequest, _ func(string)) (llm.StreamResult, error) {
		if calls.Add(1) == 1 {
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
				return llm.StreamResult{}, ctx.Err()
			}
			return llm.StreamResult{Text: "first answer", FinishReason: "stop"}, nil
		}
		return llm.StreamResult{Text: "followup answer", FinishReason: "stop"}, nil
	}
	a, _ := newChildRuntimeTestAgent(t, p)
	r, err := a.services.supervisor.Launch(testParent(a), a.lifecycle.rootCtx, childTask{Description: "initial"}, childPurposeTask, "call")
	if err != nil {
		t.Fatal(err)
	}
	<-started
	_, err = a.Sessions().Control(context.Background(), protocol.AgentControl{ID: "follow", SessionID: r.Fact.Child.SessionID, RunID: r.Fact.Child.Run.ID, Action: "send", Text: "followup", Strategy: protocol.InputFollowup})
	if err != nil {
		t.Fatal(err)
	}
	close(release)
	waitManaged(t, r)
	if r.Err != nil || r.Fact.Child.Run.Output != "followup answer" || calls.Load() != 2 {
		t.Fatalf("accepted followup lost: %+v %v calls=%d", r.Fact.Child.Run, r.Err, calls.Load())
	}
	_, err = a.Sessions().Control(context.Background(), protocol.AgentControl{ID: "late", SessionID: r.Fact.Child.SessionID, Action: "send", Text: "late"})
	if err == nil {
		t.Fatal("settled run accepted input")
	}
}

func TestSupervisorContinueKeepsOriginalOutcomeAndRejectsStaleControl(t *testing.T) {
	p := &childRuntimeTestProvider{name: "continue"}
	p.stream = func(_ context.Context, req llm.CompletionRequest, _ func(string)) (llm.StreamResult, error) {
		text := "answer"
		for _, m := range req.Messages {
			if isTaskMessage(m) {
				text, _ = m.Content.(string)
			}
		}
		return llm.StreamResult{Text: text, FinishReason: "stop", PromptTokens: 2, CompletionTok: 1}, nil
	}
	a, cfg := newChildRuntimeTestAgent(t, p)
	r, err := a.services.supervisor.Launch(testParent(a), a.lifecycle.rootCtx, childTask{Description: "original"}, childPurposeTask, "call")
	if err != nil {
		t.Fatal(err)
	}
	waitManaged(t, r)
	old := r.Fact.Child.Run
	next, err := a.Sessions().Control(context.Background(), protocol.AgentControl{ID: "continue-command", SessionID: r.Fact.Child.SessionID, RunID: old.ID, Action: "continue", Text: "new input"})
	if err != nil {
		t.Fatal(err)
	}
	nextRun, err := a.services.supervisor.Lookup(r.Fact.Child.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	waitManaged(t, nextRun)
	if nextRun.Err != nil {
		t.Fatal(nextRun.Err)
	}
	if next.ID == old.ID || r.Fact.Child.Run.Output != "original" || nextRun.Fact.Child.Run.Output != "new input" {
		t.Fatalf("run identities/outcomes changed: old=%+v next=%+v", old, nextRun.Fact.Child.Run)
	}
	store, err := session.OpenJSONLReadOnly(cfg.SessionDir, string(r.Fact.Child.SessionID))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	records, err := store.Read(0)
	if err != nil {
		t.Fatal(err)
	}
	ready := 0
	for _, record := range records {
		if f, ok := record.Event.(*session.ChildRunRecorded); ok && f.DeliveryID != "" {
			ready++
		}
	}
	if ready != 2 {
		t.Fatalf("durable child outbox has %d results", ready)
	}
	_, err = a.Sessions().Control(context.Background(), protocol.AgentControl{ID: "stale", SessionID: r.Fact.Child.SessionID, RunID: old.ID, Action: "cancel"})
	if err == nil {
		t.Fatal("stale control accepted")
	}
}

func TestTranscriptSnapshotIsBoundedAndIndependent(t *testing.T) {
	tx := &sessionview.Transcript{}
	for i := 0; i < sessionview.Window+5; i++ {
		tx.Put(protocol.TranscriptItem{ID: nextRuntimeID("item"), Kind: "tool", Text: strings.Repeat("x", sessionview.TextLimit+100), Args: []byte(`{"a":1}`)})
	}
	items, more := tx.Snapshot()
	if !more || len(items) != sessionview.Window || !items[0].Truncated {
		t.Fatal("transcript is not bounded")
	}
	items[0].Args[0] = 'x'
	again, _ := tx.Snapshot()
	if again[0].Args[0] == 'x' {
		t.Fatal("snapshot shares mutable arguments")
	}
}

func TestSupervisorTypedContinuationRetry(t *testing.T) {
	p := &childRuntimeTestProvider{name: "review-retry", stream: func(context.Context, llm.CompletionRequest, func(string)) (llm.StreamResult, error) {
		return llm.StreamResult{Text: "ok", FinishReason: "stop"}, nil
	}}
	a, _ := newChildRuntimeTestAgent(t, p)
	r, err := a.services.supervisor.Launch(testParent(a), a.lifecycle.rootCtx, childTask{Description: "original"}, childPurposeTask, "call")
	if err != nil {
		t.Fatal(err)
	}
	waitManaged(t, r)
	cmd := protocol.AgentControl{ID: "typed-retry", SessionID: r.Fact.Child.SessionID, Action: "continue", Input: &protocol.SubmitInput{ID: "next", Text: "next"}}
	first, err := a.Sessions().Control(context.Background(), cmd)
	if err != nil {
		t.Fatal(err)
	}
	nr, _ := a.services.supervisor.Lookup(r.Fact.Child.SessionID)
	waitManaged(t, nr)
	again, err := a.Sessions().Control(context.Background(), cmd)
	if err != nil || again.ID != first.ID {
		t.Fatalf("identical typed continuation retry rejected: %v", err)
	}
	canonical := cmd
	canonical.Text = "next"
	canonical.Input = &protocol.SubmitInput{ID: "next", Text: "next", Strategy: protocol.InputSteer}
	again, err = a.Sessions().Control(context.Background(), canonical)
	if err != nil || again.ID != first.ID {
		t.Fatalf("canonical continuation retry rejected: %v", err)
	}
	changed := cmd
	changed.Input = &protocol.SubmitInput{ID: "next", Text: "different"}
	if _, err = a.Sessions().Control(context.Background(), changed); err == nil {
		t.Fatal("conflicting continuation accepted")
	}
	if cmd.Input.Strategy != "" || cmd.Text != "" {
		t.Fatal("normalization mutated caller input")
	}
	// Rebuild the directory from durable records: retries must use the same
	// normalized identity even when the original in-memory run is gone.
	restored := newSessionSupervisor(a, nil)
	again, err = restored.Control(context.Background(), cmd)
	if err != nil || again.ID != first.ID {
		t.Fatalf("restored continuation retry rejected: %v", err)
	}
}

func TestChildForkRetainsCompletedToolRound(t *testing.T) {
	p := &childRuntimeTestProvider{name: "review-fork", stream: func(context.Context, llm.CompletionRequest, func(string)) (llm.StreamResult, error) {
		return llm.StreamResult{Text: "ok", FinishReason: "stop"}, nil
	}}
	a, _ := newChildRuntimeTestAgent(t, p)
	a.mu.Lock()
	a.conversation.durable.History = []messages.Message{
		{Role: messages.RoleUser, Content: "inspect project"},
		{Role: messages.RoleAssistant, ToolCalls: []messages.ToolCall{{ID: "read-1", Name: "Read", Arguments: map[string]any{"path": "README.md"}}}},
		{Role: messages.RoleTool, ToolCallID: "read-1", Content: "important existing evidence"},
		{Role: messages.RoleAssistant, ToolCalls: []messages.ToolCall{{ID: "pending", Name: "SpawnAgent", Arguments: map[string]any{"task": "continue investigation"}}}},
	}
	a.mu.Unlock()
	rows, err := runTestChildren(a, []childTask{{Description: "continue investigation", ContextMode: "fork"}}, "fork")
	if err != nil || rows[0].Error != "" {
		t.Fatalf("%+v %v", rows, err)
	}
	saved, err := archive.Load(a.services.cfg.SessionDir, rows[0].SessionID)
	if err != nil {
		t.Fatal(err)
	}
	foundResult := false
	for _, m := range saved.History {
		if m.ToolCallID == "read-1" {
			foundResult = true
		}
		for _, call := range m.ToolCalls {
			if call.ID == "pending" {
				t.Fatal("fork inherited the parent's unfinished spawn")
			}
		}
	}
	if !foundResult {
		t.Fatalf("fork discarded completed Read round: %+v", saved.History)
	}
}

type childRecordBarrierStore struct {
	session.Store
	transition string
	entered    chan struct{}
	release    <-chan struct{}
	once       sync.Once
}

func (s *childRecordBarrierStore) Commit(cursor session.Cursor, batch session.Batch) (session.CommitResult, error) {
	result, err := s.Store.Commit(cursor, batch)
	matches := strings.HasSuffix(batch.TransactionID, "-"+s.transition)
	if s.transition == "outcome" {
		matches = strings.HasPrefix(batch.TransactionID, "child-outcome-")
	}
	if err == nil && result.Applied && matches {
		s.once.Do(func() {
			close(s.entered)
			<-s.release
		})
	}
	return result, err
}

func TestSupervisorControlRemainsResponsiveDuringRecordAcknowledgement(t *testing.T) {
	for _, transition := range []string{"starting", "running", "outcome"} {
		t.Run(transition, func(t *testing.T) {
			p := &childRuntimeTestProvider{name: "settlement-barrier", stream: func(context.Context, llm.CompletionRequest, func(string)) (llm.StreamResult, error) {
				return llm.StreamResult{Text: "answer", FinishReason: "stop", PromptTokens: 3}, nil
			}}
			a, _ := newChildRuntimeTestAgent(t, p)
			entered, release := make(chan struct{}), make(chan struct{})
			var releaseOnce sync.Once
			defer releaseOnce.Do(func() { close(release) })
			backend := journalBackend(t, a.persistenceHandle())
			backend.mu.Lock()
			backend.store = &childRecordBarrierStore{Store: backend.store, transition: transition, entered: entered, release: release}
			backend.mu.Unlock()
			r, err := a.services.supervisor.Launch(testParent(a), a.lifecycle.rootCtx, childTask{Description: "settle"}, childPurposeTask, "call")
			if err != nil {
				t.Fatal(err)
			}
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("child record did not reach acknowledgement barrier")
			}

			controlled := make(chan error, 1)
			go func() {
				_, err := a.Sessions().Control(context.Background(), protocol.AgentControl{
					ID: "cancel-during-record", SessionID: r.Fact.Child.SessionID, Action: "cancel",
				})
				controlled <- err
			}()
			select {
			case err := <-controlled:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(time.Second):
				t.Fatal("child control waited on the parent's journal acknowledgement")
			}
			r.Mu.Lock()
			accounted := r.Fact.UsageAccounted
			r.Mu.Unlock()
			if accounted {
				t.Fatal("child outcome was acknowledged before the journal receipt")
			}
			select {
			case <-r.Done:
				t.Fatal("child settled before the journal receipt")
			default:
			}

			releaseOnce.Do(func() { close(release) })
			waitManaged(t, r)
			r.Mu.Lock()
			status, accounted, runID := r.Fact.Child.Run.Status, r.Fact.UsageAccounted, r.Fact.Child.Run.ID
			r.Mu.Unlock()
			wantStatus := "cancelled"
			if transition == "outcome" {
				wantStatus = "succeeded"
			}
			if status != wantStatus || !accounted {
				t.Fatalf("settlement after acknowledgement: status=%s accounted=%v", status, accounted)
			}
			records, err := a.persistenceHandle().Read(session.Beginning)
			if err != nil {
				t.Fatal(err)
			}
			outcomes := 0
			for _, record := range records {
				if record.TransactionID == "child-outcome-"+string(runID) {
					outcomes++
				}
			}
			if outcomes != 1 {
				t.Fatalf("terminal record count = %d, want 1", outcomes)
			}
		})
	}
}

func TestSupervisorInterruptCancelsQueuedInputsAndPreservesReceipt(t *testing.T) {
	started := make(chan struct{})
	p := &childRuntimeTestProvider{name: "interrupt-pending", stream: func(ctx context.Context, _ llm.CompletionRequest, _ func(string)) (llm.StreamResult, error) {
		close(started)
		<-ctx.Done()
		return llm.StreamResult{}, ctx.Err()
	}}
	a, _ := newChildRuntimeTestAgent(t, p)
	r, err := a.services.supervisor.Launch(testParent(a), a.lifecycle.rootCtx, childTask{Description: "block"}, childPurposeTask, "call")
	if err != nil {
		t.Fatal(err)
	}
	<-started
	r.Mu.Lock()
	row := r.Fact.Child
	r.Mu.Unlock()
	reader, err := a.Sessions().OpenReader(context.Background(), row.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	cmd := protocol.NewSubmitInput("reader-command", row.SessionID, "different-input-id", "queued followup", protocol.InputFollowup)
	cmd.ExpectedRunID = row.Run.ID
	receipt, err := reader.Submit(context.Background(), cmd)
	if err != nil || receipt.Status != protocol.ReceiptScheduled {
		t.Fatalf("lost scheduled receipt: %+v %v", receipt, err)
	}
	_, err = reader.Submit(context.Background(), protocol.Command{ID: "interrupt", SessionID: row.SessionID, ExpectedRunID: row.Run.ID, Type: protocol.CommandInterrupt})
	if err != nil {
		t.Fatal(err)
	}
	waitManaged(t, r)
	if r.Fact.Child.Run.Status != "cancelled" {
		t.Fatalf("outcome: %+v", r.Fact.Child.Run)
	}
	records, _, _, err := a.services.supervisor.ReadSessionRecords(context.Background(), row.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	var cancelled bool
	for _, record := range records {
		if e, ok := record.Event.(*session.InputCancelled); ok && e.InputID == "different-input-id" {
			cancelled = true
		}
	}
	if !cancelled {
		t.Fatal("queued input cancellation not persisted")
	}
}

func TestSupervisorMemoryContinueRetainsHistoryAndCommandIdentity(t *testing.T) {
	p := &childRuntimeTestProvider{name: "memory", stream: func(context.Context, llm.CompletionRequest, func(string)) (llm.StreamResult, error) {
		return llm.StreamResult{Text: "memory answer", FinishReason: "stop"}, nil
	}}
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	cfg.SessionDir = filepath.Join(cfg.Workspace, "never-created")
	cfg.NoSessionPersistence = true
	cfg.Model = "memory-model"
	cfg.PermissionMode = "auto"
	registry := llm.NewModelRegistry()
	registry.Register(p)
	registry.Route(cfg.Model, p.Name())
	a, err := testNewWithOptions(t, &cfg, Options{EffectiveConfigFrozen: true, ProviderRegistry: registry})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	r, err := a.services.supervisor.Launch(testParent(a), a.lifecycle.rootCtx, childTask{Description: "memory original"}, childPurposeTask, "call")
	if err != nil {
		t.Fatal(err)
	}
	waitManaged(t, r)
	row := r.Fact.Child
	cmd := protocol.AgentControl{ID: "memory-continue", SessionID: row.SessionID, RunID: row.Run.ID, Action: "continue", Text: "memory next"}
	next, err := a.Sessions().Control(context.Background(), cmd)
	if err != nil {
		t.Fatal(err)
	}
	nr, _ := a.services.supervisor.Lookup(row.SessionID)
	waitManaged(t, nr)
	if nr.Err != nil {
		t.Fatal(nr.Err)
	}
	again, err := a.Sessions().Control(context.Background(), cmd)
	if err != nil || next.ID != again.ID {
		t.Fatalf("retry: %+v %v", again, err)
	}
	cmd.Text = "different intent"
	if _, err = a.Sessions().Control(context.Background(), cmd); err == nil {
		t.Fatal("conflicting command reused")
	}
	page, err := a.Sessions().ReadTranscript(context.Background(), row.SessionID, 0, 64)
	if err != nil {
		t.Fatal(err)
	}
	var original, nextInput bool
	for _, item := range page.Items {
		original = original || item.Text == "memory original"
		nextInput = nextInput || item.Text == "memory next"
	}
	if !original || !nextInput {
		t.Fatalf("memory history lost: %+v", page)
	}
	if _, err := os.Stat(cfg.SessionDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("no-persistence created disk state: %v", err)
	}
}

func TestSupervisorRecoversDurableOutboxWithoutExecution(t *testing.T) {
	p := &childRuntimeTestProvider{name: "no-recovery-execution", stream: func(context.Context, llm.CompletionRequest, func(string)) (llm.StreamResult, error) {
		t.Error("recovery unexpectedly ran model")
		return llm.StreamResult{}, errors.New("unexpected")
	}}
	a, cfg := newChildRuntimeTestAgent(t, p)
	id := newSessionID()
	fact := session.ChildRunRecorded{Version: 1, Child: protocol.ChildSession{SessionID: protocol.SessionID(id), ParentSessionID: protocol.SessionID(a.conversation.sessionID), RootSessionID: protocol.SessionID(a.conversation.sessionID), DelegationID: "delegation", Purpose: childPurposeTask, Run: protocol.RunView{ID: "crashed-run", Status: "running", WaitPolicy: "join"}}}
	if _, err := a.persistenceHandle().CommitEvents("catalog-before-crash", fact); err != nil {
		t.Fatal(err)
	}
	childCfg := cfg.Clone()
	childCfg.SessionID = id
	child, err := testNewWithOptions(t, &childCfg, Options{EffectiveConfigFrozen: true, ProviderRegistry: a.services.models})
	if err != nil {
		t.Fatal(err)
	}
	req := journalRequest()
	req.Model = cfg.Model
	attempt, err := child.recordPreparedRequest(context.Background(), "task", p.Name(), "", req, testRequestMetadata(child))
	if err != nil {
		t.Fatal(err)
	}
	if err := child.finishRequestAttempt(attempt, llm.StreamResult{PromptTokens: 7, CompletionTok: 3}, nil); err != nil {
		t.Fatal(err)
	}
	fact.Child.Run.Status = "succeeded"
	fact.Child.Run.Output = "saved answer"
	fact.Child.Run.Usage.InputTokens = 7
	fact.Child.Run.Usage.OutputTokens = 3

	fact.DeliveryID = "child-result-crashed-run"
	_, err = child.persistenceHandle().CommitEvents("terminal-outbox-before-root-accounting", fact)
	if err != nil {
		t.Fatal(err)
	}
	if a.Usage().InputTokens != 0 {
		t.Fatal("fixture already copied child accounting")
	}
	if err := child.CloseContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	rootID := a.SessionID()
	if err := a.CloseContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		snap, err := archive.Load(cfg.SessionDir, rootID)
		if err != nil {
			t.Fatal(err)
		}
		resumed, err := Resume(&cfg, snap)
		if err != nil {
			t.Fatal(err)
		}
		s := resumed.services.supervisor
		r, err := s.Lookup(protocol.SessionID(id))
		if err != nil {
			t.Fatal(err)
		}
		if r.Fact.Child.Run.Status != "succeeded" || r.Fact.Child.Run.Output != "saved answer" {
			t.Fatalf("outbox not recovered: %+v", r.Fact)
		}
		for retry := 0; retry < 2; retry++ {
			r.Mu.Lock()
			reply := enqueueRunOutcomeLocked(r)
			r.Mu.Unlock()
			if err := r.Parent.WaitChildRecord(reply); err != nil {
				t.Fatal(err)
			}
			r.Mu.Lock()
			r.Fact.UsageAccounted = true
			r.Mu.Unlock()
		}
		if got := resumed.Usage(); got.InputTokens != 7 || got.OutputTokens != 3 {
			t.Fatalf("resume %d usage not idempotent: %+v", i, got)
		}
		if !r.Fact.UsageAccounted {
			t.Fatal("usage receipt not durable")
		}
		if err := resumed.CloseContext(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSupervisorOutputPagesReadFullScopedArtifact(t *testing.T) {
	a, _ := newChildRuntimeTestAgent(t, &childRuntimeTestProvider{name: "output"})
	full := strings.Repeat("中文 output\n", 9000)
	p := a.persistenceHandle()
	artifacts, err := p.RequestArtifacts()
	if err != nil {
		t.Fatal(err)
	}
	ref, err := artifacts.PutContext(context.Background(), []byte(full))
	if err != nil {
		t.Fatal(err)
	}
	_, err = p.CommitEvents("saved-output", session.ToolFinished{TurnID: "turn", CallID: "call", Status: "success", RawOutput: &ref, Result: session.ToolResult{CallID: "call", Status: "success", Text: "preview"}})
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	var offset int64
	for {
		page, err := a.Sessions().ReadOutput(context.Background(), protocol.SessionID(a.conversation.sessionID), "tool:turn:call", offset, 1025)
		if err != nil {
			t.Fatal(err)
		}
		out.WriteString(page.Text)
		offset = page.Next
		if !page.More {
			break
		}
	}
	if out.String() != full {
		t.Fatal("full output truncated or UTF-8 page boundary corrupted")
	}
	if _, err := a.Sessions().ReadOutput(context.Background(), "../escape", "tool:turn:call", 0, 10); err == nil {
		t.Fatal("unscoped session accepted")
	}
}

func TestSupervisorTranscriptPaginationIsStableAndBounded(t *testing.T) {
	a, _ := newChildRuntimeTestAgent(t, &childRuntimeTestProvider{name: "pages"})
	events := make([]session.Event, 0, 1200)
	for i := range 600 {
		id := fmt.Sprintf("input-%d", i)
		events = append(events,
			session.InputQueued{InputID: id, Text: fmt.Sprintf("item %d", i), Strategy: "followup"},
			session.InputDelivered{InputID: id, TurnID: "turn-1"},
		)
	}
	for start := 0; start < len(events); start += 200 {
		if _, err := a.persistenceHandle().CommitEvents(fmt.Sprintf("many-inputs-%d", start), events[start:min(start+200, len(events))]...); err != nil {
			t.Fatal(err)
		}
	}
	seen := map[string]bool{}
	var before uint64
	for {
		page, err := a.Sessions().ReadTranscript(context.Background(), protocol.SessionID(a.conversation.sessionID), before, 17)
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Items) > 17 {
			t.Fatal("unbounded page")
		}
		for _, item := range page.Items {
			if seen[item.ID] {
				t.Fatal("duplicate item across pages")
			}
			seen[item.ID] = true
		}
		if !page.More {
			break
		}
		if before != 0 && page.Before >= before {
			t.Fatal("cursor did not advance")
		}
		before = page.Before
	}
	if len(seen) != 600 {
		t.Fatalf("pagination lost items: %d", len(seen))
	}
}

func TestSupervisorStopTreeJoinsAllTargets(t *testing.T) {
	started := make(chan struct{}, 2)
	p := &childRuntimeTestProvider{name: "stop-tree", stream: func(ctx context.Context, _ llm.CompletionRequest, _ func(string)) (llm.StreamResult, error) {
		started <- struct{}{}
		<-ctx.Done()
		return llm.StreamResult{}, ctx.Err()
	}}
	a, _ := newChildRuntimeTestAgent(t, p)
	for i := 0; i < 2; i++ {
		if _, err := a.services.supervisor.Launch(testParent(a), a.lifecycle.rootCtx, childTask{Description: "block", WaitPolicy: "notify"}, childPurposeTask, fmt.Sprint(i)); err != nil {
			t.Fatal(err)
		}
	}
	<-started
	<-started
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := a.Sessions().Control(ctx, protocol.AgentControl{ID: "stop-tree", SessionID: protocol.SessionID(a.conversation.sessionID), Action: "stop_tree"})
	if err != nil {
		t.Fatal(err)
	}
	rows, err := a.Sessions().ListChildren(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if row.Run.Status != "cancelled" {
			t.Fatalf("run not cancelled: %+v", row.Run)
		}
	}
}

func TestTranscriptLiveToolEventUsesDurableStepIdentity(t *testing.T) {
	a, _ := newChildRuntimeTestAgent(t, &childRuntimeTestProvider{name: "transcript-event"})
	a.mu.Lock()
	a.sequences.turnSeq, a.sequences.stepSeq = 1, 2
	a.mu.Unlock()
	a.views.transcript.Facts([]session.Event{session.ToolStarted{TurnID: "turn-1", StepID: "step-2", Call: session.ToolCall{CallID: "call", ToolID: "Read", Arguments: []byte(`{}`)}}})
	sub, err := a.Watch(context.Background(), protocol.Cursor{})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	initial := <-sub.Updates()
	a.emit(protocol.EventView{Kind: protocol.EventToolStarted, Tool: &protocol.ToolView{ID: "call", Name: "Read"}})
	update := <-sub.Updates()
	if update.Event == nil || update.Event.Transcript == nil || update.Event.Transcript.ID != "tool:turn-1:step-2:call" {
		t.Fatalf("event did not join durable tool identity: %+v", update.Event)
	}
	if update.Cursor.StreamEpoch == "" || update.Cursor.StreamEpoch != initial.Cursor.StreamEpoch || update.Cursor.EventSeq <= initial.Cursor.EventSeq {
		t.Fatalf("invalid stream cursor: %+v -> %+v", initial.Cursor, update.Cursor)
	}
}

func TestSupervisorLateOldDeliveryCannotReplaceCurrentRunOnRecovery(t *testing.T) {
	a, _ := newChildRuntimeTestAgent(t, &childRuntimeTestProvider{name: "late-recovery"})
	id := protocol.SessionID(newSessionID())
	old := session.ChildRunRecorded{Version: 1, Child: protocol.ChildSession{SessionID: id, ParentSessionID: protocol.SessionID(a.conversation.sessionID), RootSessionID: protocol.SessionID(a.conversation.sessionID), DelegationID: "delegation", Purpose: "task", Run: protocol.RunView{ID: "old-run", Status: "queued", WaitPolicy: "notify"}}}
	next := old
	next.Child.Run.ID = "new-run"
	p := a.persistenceHandle()
	for i, fact := range []session.ChildRunRecorded{old, next} {
		if _, err := p.CommitEvents(fmt.Sprint("queue-", i), fact); err != nil {
			t.Fatal(err)
		}
	}
	old.Child.Run.Status = "succeeded"
	old.Delivered, old.UsageAccounted = true, true
	if _, err := p.CommitEvents("late-delivered", old); err != nil {
		t.Fatal(err)
	}
	s := newSessionSupervisor(a, nil)
	r, err := s.Lookup(id)
	if err != nil {
		t.Fatal(err)
	}
	if r.Fact.Child.Run.ID != "new-run" {
		t.Fatalf("late receipt rolled back current run: %+v", r.Fact.Child.Run)
	}
	if !s.Directory().Run("old-run").Fact.Delivered {
		t.Fatal("older delivery receipt lost")
	}
}

func TestSupervisorRejectsExpiredStepInsteadOfBorrowingClosedMCP(t *testing.T) {
	a, cfg := newChildRuntimeTestAgent(t, &childRuntimeTestProvider{name: "expired-step"})
	lease := a.services.mcp.AcquireStep(a.services.registry)
	lease.Close()
	a.mu.Lock()
	a.turn.busy = true
	a.sequences.turnSeq = 1
	a.children.childStep = &childStepSnapshot{mcpLease: lease, toolLease: lease.Tools, cfg: cfg, binding: a.modelsState.activeBinding, models: a.services.models.Freeze(), turn: 1, registryNames: a.services.registry.Names()}
	a.mu.Unlock()
	_, _, _, _, err := testPrepare(a.services.supervisor, a, childPurposeTask, "")
	if err == nil {
		t.Fatal("closed generation was borrowed by continuation")
	}
	a.mu.Lock()
	a.turn.busy = false
	a.children.childStep = nil
	a.mu.Unlock()
}

func TestTranscriptRestoredToolResultSettlesQueuedCall(t *testing.T) {
	state := &sessionview.Transcript{}
	state.Facts([]session.Event{
		session.AssistantCommitted{TurnID: "turn-1", StepID: "step-1", Message: session.Message{MessageID: "assistant", Role: "assistant", Content: []session.ContentBlock{{Kind: session.ContentToolCall, ToolCall: &session.ToolCall{CallID: "call", ToolID: "Read", Arguments: []byte(`{}`)}}}}},
		session.AssistantCommitted{TurnID: "turn-1", StepID: "step-1", Message: session.Message{MessageID: "result", Role: "tool", Content: []session.ContentBlock{{Kind: session.ContentToolResult, ToolResult: &session.ToolResult{CallID: "call", Status: "success", Text: "restored output"}}}}},
	})
	items, _ := state.Snapshot()
	if len(items) != 1 || items[0].Status != "success" || items[0].Text != "restored output" {
		t.Fatalf("restored tool left queued: %+v", items)
	}
}

// The child event stream is now the source of approval/capability enrichment
// (the periodic catalog poll was removed), so the row published to root watchers
// while a child is blocked on approval must carry the approval, the
// waiting_approval status and the enriched capabilities.
func TestChildRowLockedEnrichesApprovalForEventStream(t *testing.T) {
	ag := newRuntimeAgent(t)
	ag.mu.Lock()
	ag.decisions.pendingApproval = &protocol.ApprovalView{ID: "ap-1", Tool: "Bash", Reason: "needs review"}
	ag.mu.Unlock()

	s := &SessionSupervisor{}
	r := &managedRun{Agent: testChildHandle(ag), Fact: session.ChildRunRecorded{Child: protocol.ChildSession{
		SessionID: "child-1", Purpose: childPurposeTask,
		Run: protocol.RunView{ID: "run-1", Status: "running", WaitPolicy: "join"},
	}}}
	r.Mu.Lock()
	row := s.ChildRowLocked(r)
	r.Mu.Unlock()

	if row.Approval == nil || row.Approval.ID != "ap-1" {
		t.Fatalf("event-stream row lost the pending approval: %+v", row.Approval)
	}
	if row.Run.Status != "waiting_approval" {
		t.Fatalf("status = %q, want waiting_approval", row.Run.Status)
	}
	if !row.Capabilities.Approve || !row.Capabilities.Interrupt {
		t.Fatalf("capabilities not enriched: %+v", row.Capabilities)
	}

	// A settled child must not advertise interrupt/approve and clears approval.
	r.Agent = nil
	r.Fact.Child.Run.Status = "succeeded"
	r.Mu.Lock()
	settled := s.ChildRowLocked(r)
	r.Mu.Unlock()
	if settled.Approval != nil || settled.Capabilities.Interrupt || settled.Capabilities.Approve {
		t.Fatalf("settled row kept live-only enrichment: %+v", settled)
	}
}
