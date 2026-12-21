package agent

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ccdp/internal/llm"
	"ccdp/internal/messages"
	"ccdp/internal/protocol"
	"ccdp/internal/session"
	"ccdp/internal/session/archive"
	"ccdp/internal/sessionview"
)

func testSupervisor(root *Agent, runs ...*managedRun) *SessionSupervisor {
	s := &SessionSupervisor{root: root}
	for _, r := range runs {
		s.directory.Restore(r.fact.Child, r, true)
	}
	return s
}

func waitManaged(t *testing.T, r *managedRun) {
	t.Helper()
	select {
	case <-r.done:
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
	r, err := a.services.supervisor.launch(a, a.lifecycle.rootCtx, childTask{Description: "observe me"}, childPurposeTask, "call")
	if err != nil {
		t.Fatal(err)
	}
	<-started
	reader, err := a.Sessions().OpenReader(context.Background(), r.fact.Child.SessionID)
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
	r.mu.Lock()
	reply := enqueueRunOutcomeLocked(r)
	r.mu.Unlock()
	err = r.parent.waitChildRecord(reply)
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
	r1, err := a.services.supervisor.launch(a, a.lifecycle.rootCtx, childTask{Description: "first"}, childPurposeTask, nextRuntimeID("test-call"))
	if err != nil {
		t.Fatal(err)
	}
	<-started
	r2, err := a.services.supervisor.launch(a, a.lifecycle.rootCtx, childTask{Description: "second"}, childPurposeTask, nextRuntimeID("test-call"))
	if err != nil {
		t.Fatal(err)
	}
	rows, err := a.Sessions().ListChildren(context.Background())
	if err != nil || len(rows) != 2 {
		t.Fatalf("queued children absent: %+v %v", rows, err)
	}
	_, err = a.Sessions().Control(context.Background(), protocol.AgentControl{ID: "cancel-queued", SessionID: r2.fact.Child.SessionID, RunID: r2.fact.Child.Run.ID, Action: "cancel"})
	if err != nil {
		t.Fatal(err)
	}
	waitManaged(t, r2)
	if !errors.Is(r2.err, context.Canceled) {
		t.Fatalf("queued cancellation: %v", r2.err)
	}
	select {
	case <-r1.done:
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
	r, err := a.services.supervisor.launch(a, a.lifecycle.rootCtx, childTask{Description: "initial"}, childPurposeTask, "call")
	if err != nil {
		t.Fatal(err)
	}
	<-started
	_, err = a.Sessions().Control(context.Background(), protocol.AgentControl{ID: "follow", SessionID: r.fact.Child.SessionID, RunID: r.fact.Child.Run.ID, Action: "send", Text: "followup", Strategy: protocol.InputFollowup})
	if err != nil {
		t.Fatal(err)
	}
	close(release)
	waitManaged(t, r)
	if r.err != nil || r.fact.Child.Run.Output != "followup answer" || calls.Load() != 2 {
		t.Fatalf("accepted followup lost: %+v %v calls=%d", r.fact.Child.Run, r.err, calls.Load())
	}
	_, err = a.Sessions().Control(context.Background(), protocol.AgentControl{ID: "late", SessionID: r.fact.Child.SessionID, Action: "send", Text: "late"})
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
	r, err := a.services.supervisor.launch(a, a.lifecycle.rootCtx, childTask{Description: "original"}, childPurposeTask, "call")
	if err != nil {
		t.Fatal(err)
	}
	waitManaged(t, r)
	old := r.fact.Child.Run
	next, err := a.Sessions().Control(context.Background(), protocol.AgentControl{ID: "continue-command", SessionID: r.fact.Child.SessionID, RunID: old.ID, Action: "continue", Text: "new input"})
	if err != nil {
		t.Fatal(err)
	}
	nextRun, err := a.services.supervisor.lookup(r.fact.Child.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	waitManaged(t, nextRun)
	if nextRun.err != nil {
		t.Fatal(nextRun.err)
	}
	if next.ID == old.ID || r.fact.Child.Run.Output != "original" || nextRun.fact.Child.Run.Output != "new input" {
		t.Fatalf("run identities/outcomes changed: old=%+v next=%+v", old, nextRun.fact.Child.Run)
	}
	store, err := session.OpenJSONLReadOnly(cfg.SessionDir, string(r.fact.Child.SessionID))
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
	_, err = a.Sessions().Control(context.Background(), protocol.AgentControl{ID: "stale", SessionID: r.fact.Child.SessionID, RunID: old.ID, Action: "cancel"})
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
	r, err := a.services.supervisor.launch(a, a.lifecycle.rootCtx, childTask{Description: "original"}, childPurposeTask, "call")
	if err != nil {
		t.Fatal(err)
	}
	waitManaged(t, r)
	cmd := protocol.AgentControl{ID: "typed-retry", SessionID: r.fact.Child.SessionID, Action: "continue", Input: &protocol.SubmitInput{ID: "next", Text: "next"}}
	first, err := a.Sessions().Control(context.Background(), cmd)
	if err != nil {
		t.Fatal(err)
	}
	nr, _ := a.services.supervisor.lookup(r.fact.Child.SessionID)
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
			r, err := a.services.supervisor.launch(a, a.lifecycle.rootCtx, childTask{Description: "settle"}, childPurposeTask, "call")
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
					ID: "cancel-during-record", SessionID: r.fact.Child.SessionID, Action: "cancel",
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
			r.mu.Lock()
			accounted := r.fact.UsageAccounted
			r.mu.Unlock()
			if accounted {
				t.Fatal("child outcome was acknowledged before the journal receipt")
			}
			select {
			case <-r.done:
				t.Fatal("child settled before the journal receipt")
			default:
			}

			releaseOnce.Do(func() { close(release) })
			waitManaged(t, r)
			r.mu.Lock()
			status, accounted, runID := r.fact.Child.Run.Status, r.fact.UsageAccounted, r.fact.Child.Run.ID
			r.mu.Unlock()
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
