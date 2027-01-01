package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"ccdp/internal/config"
	"ccdp/internal/messages"
	"ccdp/internal/permissions"
	"ccdp/internal/protocol"
	"ccdp/internal/session"
	"ccdp/internal/session/archive"
	"ccdp/internal/session/journal"
	"ccdp/internal/sessionview"
)

var testWatchStreams sync.Map

// Tests consume the same typed subscription as the clients.
func watchTestEvents(t *testing.T, a *Agent) <-chan protocol.EventView {
	t.Helper()
	if ch, ok := testWatchStreams.Load(a); ok {
		return ch.(chan protocol.EventView)
	}
	ctx, cancel := context.WithCancel(context.Background())
	sub, err := a.Watch(ctx, protocol.Cursor{})
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	ch := make(chan protocol.EventView, 4096)
	testWatchStreams.Store(a, ch)
	t.Cleanup(func() { cancel(); _ = sub.Close(); testWatchStreams.Delete(a) })
	go func() {
		defer close(ch)
		for {
			select {
			case <-ctx.Done():
				return
			case update, ok := <-sub.Updates():
				if !ok {
					return
				}
				if update.Event != nil {
					select {
					case ch <- *update.Event:
					case <-ctx.Done():
						return
					}
				}
			}
		}
	}()
	return ch
}

func TestM1WatchInitialSnapshotIsAtomicWithStateUpdate(t *testing.T) {
	ag := newRuntimeAgent(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sub, err := ag.Watch(ctx, protocol.Cursor{})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	first, ok := <-sub.Updates()
	if !ok || first.Type != protocol.UpdateSnapshot || first.Snapshot == nil {
		t.Fatalf("first watch update = %#v, ok=%v", first, ok)
	}
	ag.setPhase(protocol.PhaseStreaming)
	select {
	case update, ok := <-sub.Updates():
		if !ok || update.State == nil || update.State.Phase != protocol.PhaseStreaming {
			t.Fatalf("state update after initial snapshot = %#v, ok=%v", update, ok)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("state update was lost after watch registration")
	}
}

func TestM1WatchRegistrationAndPublishInterleave(t *testing.T) {
	ag := newRuntimeAgent(t)
	defer ag.Close()

	// Hold the state capture boundary while Watch and a publisher rendezvous.
	// Both operations are then released together, forcing the implementation to
	// make registration and the initial snapshot one atomic critical section.
	ag.mu.Lock()
	released := false
	defer func() {
		if !released {
			ag.mu.Unlock()
		}
	}()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type watchResult struct {
		sub protocol.Subscription
		err error
	}
	started := make(chan struct{})
	result := make(chan watchResult, 1)
	go func() {
		close(started)
		sub, err := ag.Watch(ctx, protocol.Cursor{})
		result <- watchResult{sub: sub, err: err}
	}()
	<-started

	stateDone := make(chan struct{})
	go func() {
		ag.setPhase(protocol.PhaseStreaming)
		close(stateDone)
	}()

	ag.mu.Unlock()
	released = true
	select {
	case <-stateDone:
	case <-time.After(2 * time.Second):
		t.Fatal("state publisher did not complete")
	}
	var wr watchResult
	select {
	case wr = <-result:
	case <-time.After(2 * time.Second):
		t.Fatal("Watch did not complete after publication lock release")
	}
	if wr.err != nil {
		t.Fatal(wr.err)
	}
	defer wr.sub.Close()
	first, ok := <-wr.sub.Updates()
	if !ok || first.Type != protocol.UpdateSnapshot || first.Snapshot == nil {
		t.Fatalf("interleaved initial update = %#v, ok=%v", first, ok)
	}
	if first.Snapshot.Phase != protocol.PhaseStreaming {
		select {
		case update, ok := <-wr.sub.Updates():
			if !ok || update.State == nil || update.State.Phase != protocol.PhaseStreaming {
				t.Fatalf("interleaved state update = %#v, ok=%v", update, ok)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("interleaved state update was lost")
		}
	}
}

func TestM1WatchSaturationRetainsTerminalResync(t *testing.T) {
	ag := newRuntimeAgent(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sub, err := ag.Watch(ctx, protocol.Cursor{})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	// Do not consume the initial snapshot. The runtime reserves one slot for
	// resync, so a slow reader must observe the marker instead of silent loss.
	for i := 0; i < 256; i++ {
		ag.emitStatus("update-%d", i)
	}
	seenResync := false
	deadline := time.After(2 * time.Second)
	for {
		select {
		case update, ok := <-sub.Updates():
			if !ok {
				if !seenResync {
					t.Fatal("watch closed without a resync marker")
				}
				return
			}
			if update.Type == protocol.UpdateResyncRequired {
				seenResync = true
			}
		case <-deadline:
			t.Fatalf("slow watch did not receive terminal resync; seen=%v", seenResync)
		}
	}
}

func TestM1WatchResyncSnapshotRetainsFailedTurn(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var startOnce sync.Once
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		startOnce.Do(func() { close(started) })
		<-release
		http.Error(w, `{"error":{"message":"provider failed"}}`, http.StatusBadGateway)
	}))
	defer server.Close()

	dir := t.TempDir()
	cfg := config.Default()
	cfg.Workspace = dir
	cfg.SessionDir = dir + "/sessions"
	cfg.BaseURL = server.URL
	cfg.APIKey = "test-key"
	cfg.PermissionMode = string(permissions.ModeAuto)
	ag, err := testNew(t, &cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer ag.Close()

	sub, err := ag.Watch(context.Background(), protocol.Cursor{})
	if err != nil {
		t.Fatal(err)
	}

	cmd := protocol.NewSubmitInput("failed-command", protocol.SessionID(ag.SessionID()), "failed-input", "fail", protocol.InputSteer)
	if receipt, err := ag.Submit(context.Background(), cmd); err != nil || receipt.Rejected() {
		t.Fatalf("submit: receipt=%+v err=%v", receipt, err)
	}
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("provider request did not start")
	}

	// Leave the subscription unread while enough transient events arrive to
	// force its bounded queue into the explicit terminal resync state.
	for i := 0; i < 256; i++ {
		ag.emitStatus("slow-watch-%d", i)
	}
	seenResync := false
	closed := false
	deadline := time.After(3 * time.Second)
	for !closed {
		select {
		case update, ok := <-sub.Updates():
			if !ok {
				closed = true
				continue
			}
			if update.Type == protocol.UpdateResyncRequired {
				seenResync = true
			}
		case <-deadline:
			t.Fatalf("watch did not close after resync, seen=%v", seenResync)
		}
	}
	if !seenResync {
		t.Fatal("watch closed without a resync marker")
	}

	close(release)
	var failed protocol.SessionView
	deadline = time.After(5 * time.Second)
	for {
		failed, err = ag.Snapshot(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if failed.LastTurn != nil && failed.LastTurn.Status == protocol.TurnFailed {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("failed turn outcome not retained: %+v", failed.LastTurn)
		case <-time.After(5 * time.Millisecond):
		}
	}
	if failed.LastTurn.TurnID == "" || !strings.Contains(failed.LastTurn.Error, "LLM error") {
		t.Fatalf("failed turn outcome = %+v", failed.LastTurn)
	}

	// A fresh Watch starts from the recovered snapshot and can report the
	// provider failure even though the original stream lost EventError/Done.
	reconnected, err := ag.Watch(context.Background(), protocol.Cursor{})
	if err != nil {
		t.Fatal(err)
	}
	defer reconnected.Close()
	select {
	case update, ok := <-reconnected.Updates():
		if !ok || update.Type != protocol.UpdateSnapshot || update.Snapshot == nil {
			t.Fatalf("reconnected first update = %#v, ok=%v", update, ok)
		}
		if update.Snapshot.LastTurn == nil || update.Snapshot.LastTurn.Status != protocol.TurnFailed || update.Snapshot.LastTurn.Error == "" {
			t.Fatalf("reconnected snapshot lost failed outcome: %+v", update.Snapshot.LastTurn)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("reconnected Watch did not deliver initial snapshot")
	}
}

func TestM1WatchCloseChannelAndConcurrentCloseAreIdempotent(t *testing.T) {
	ag := newRuntimeAgent(t)
	ctx := context.Background()
	sub, err := ag.Watch(ctx, protocol.Cursor{})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := sub.Close(); err != nil {
				t.Errorf("Close: %v", err)
			}
		}()
	}
	wg.Wait()
	deadline := time.After(2 * time.Second)
	for {
		select {
		case _, ok := <-sub.Updates():
			if !ok {
				return
			}
			// A buffered initial snapshot may be observed after Close; drain it
			// before asserting the channel's terminal closure.
		case <-deadline:
			t.Fatal("subscription channel did not close")
		}
	}
}

func TestM1CloseConcurrentWithoutEventConsumerJoins(t *testing.T) {
	ag := newRuntimeAgent(t)
	// Fill the internal event queue and leave the external event channel
	// unconsumed. Close must cancel the dispatcher rather than waiting forever
	// for a UI reader.
	for i := 0; i < 1024; i++ {
		ag.emitStatus("queued")
	}
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := ag.CloseContext(context.Background()); err != nil {
				t.Errorf("CloseContext: %v", err)
			}
		}()
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("concurrent Close did not join")
	}
	select {
	case <-ag.Done():
	case <-time.After(1 * time.Second):
		t.Fatal("Done did not close")
	}
}

func TestM1CommandAndInputIDConflictsReject(t *testing.T) {
	ag := newRuntimeAgent(t)
	session := protocol.SessionID(ag.SessionID())
	first := protocol.NewSetModel("same-command", session, "one")
	if receipt := ag.applyCommand(first); receipt.Rejected() {
		t.Fatalf("first command rejected: %+v", receipt)
	}
	conflict := protocol.NewSetModel("same-command", session, "two")
	receipt := ag.applyCommand(conflict)
	if !receipt.Rejected() || receipt.Error == nil || receipt.Error.Code != protocol.ErrorInvalidCommand {
		t.Fatalf("conflicting command id = %+v", receipt)
	}

	ag.mu.Lock()
	ag.turn.busy = true
	ag.mu.Unlock()
	input1 := protocol.NewSubmitInput("input-command-1", session, "same-input", "first", protocol.InputSteer)
	if receipt := ag.applyCommand(input1); receipt.Rejected() {
		t.Fatalf("first input rejected: %+v", receipt)
	}
	input2 := protocol.NewSubmitInput("input-command-2", session, "same-input", "second", protocol.InputSteer)
	receipt = ag.applyCommand(input2)
	if !receipt.Rejected() || receipt.Error == nil || receipt.Error.Code != protocol.ErrorInvalidCommand {
		t.Fatalf("conflicting input id = %+v", receipt)
	}
}

func TestOwnerPublicationInboxOverflowRequiresResync(t *testing.T) {
	a := newRuntimeAgent(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	sub, err := a.Watch(ctx, protocol.Cursor{})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	<-sub.Updates()
	// Prevent consumption while producers reach the bounded inbox limit.
	a.mu.Lock()
	for i := 0; i < 1000; i++ {
		a.enqueueViewsLocked(protocol.Update{Type: protocol.UpdateStream, Text: "pending"})
	}
	if len(a.views.pendingViews) > 256 {
		t.Error("publication inbox is unbounded")
	}
	a.mu.Unlock()
	found := false
	for {
		select {
		case update, ok := <-sub.Updates():
			if !ok {
				if !found {
					t.Fatal("overflow silently closed observation")
				}
				fresh, err := a.Watch(ctx, protocol.Cursor{})
				if err != nil {
					t.Fatal(err)
				}
				defer fresh.Close()
				if update := <-fresh.Updates(); update.Snapshot == nil {
					t.Fatal("fresh observation did not recover snapshot")
				}
				return
			}
			found = found || update.Type == protocol.UpdateResyncRequired
		case <-ctx.Done():
			t.Fatal("overflow did not terminate old observation")
		}
	}
}

func TestSnapshotReadsPublishedStateWithoutOwnerLock(t *testing.T) {
	a := newRuntimeAgent(t)
	if err := a.appendHistory(messages.Message{Role: messages.RoleAssistant, Content: "published", ToolCalls: []messages.ToolCall{{ID: "call", Name: "Read", Arguments: map[string]any{}}}}); err != nil {
		t.Fatal(err)
	}
	a.mu.Lock()
	done := make(chan protocol.SessionView, 1)
	go func() { view, _ := a.Snapshot(context.Background()); done <- view }()
	var first protocol.SessionView
	select {
	case first = <-done:
	case <-time.After(time.Second):
		a.mu.Unlock()
		t.Fatal("Snapshot waited for owner lock")
	}
	a.mu.Unlock()
	if len(first.History) != 1 || first.History[0].Content != "published" {
		t.Fatal("acknowledgment preceded snapshot publication")
	}
	first.History[0].Content = "changed"
	first.History[0].ToolCalls[0].Name = "changed"
	first.Catalog.Tools[0].Schema[0] = '!'
	second, err := a.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if second.History[0].Content != "published" || second.History[0].ToolCalls[0].Name != "Read" || second.Catalog.Tools[0].Schema[0] == '!' {
		t.Fatal("reader changed published state")
	}
}

// Pause after the Store has committed but before the Writer has acknowledged
// it. Readers must retain the previous complete view and cancellation must not
// be coupled to the journal mutex through a stream producer's runtime lock.
func TestBlockedCommitKeepsSnapshotAndCloseResponsive(t *testing.T) {
	a := newRuntimeAgent(t)
	if err := a.appendHistory(messages.Message{Role: messages.RoleAssistant, Content: "confirmed"}); err != nil {
		t.Fatal(err)
	}
	before, err := a.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	defer once.Do(func() { close(release) })
	b := journalBackend(t, a.persistenceHandle())
	b.mu.Lock()
	b.store = &admissionBoundaryStore{Store: b.store, afterCommit: func(kind session.EventType) {
		if kind == session.EventTypeAssistantCommitted {
			close(entered)
			<-release
		}
	}}
	b.mu.Unlock()
	completed := make(chan error, 1)
	go func() {
		completed <- a.appendHistory(messages.Message{Role: messages.RoleAssistant, Content: "awaiting acknowledgment"})
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("commit did not reach publication barrier")
	}
	view, err := a.Snapshot(context.Background())
	if err != nil || view.Revision != before.Revision || len(view.History) != 1 || view.History[0].Content != "confirmed" {
		t.Fatalf("reader observed a partially installed commit: %+v, %v", view, err)
	}
	previewDone := make(chan struct{})
	go func() {
		a.emitStatus("progress during commit")
		close(previewDone)
	}()
	select {
	case <-previewDone:
	case <-time.After(time.Second):
		t.Fatal("event publication waited on the journal while holding the runtime lock")
	}
	closed := make(chan error, 1)
	go func() { closed <- a.CloseContext(context.Background()) }()
	select {
	case <-a.Context().Done():
	case <-time.After(time.Second):
		t.Fatal("Close could not cancel execution while commit was blocked")
	}
	select {
	case <-closed:
		t.Fatal("Close released resources before the admitted commit settled")
	default:
	}
	once.Do(func() { close(release) })
	if err := <-completed; err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not drain the settled commit")
	}
	after, err := a.Snapshot(context.Background())
	if err != nil || len(after.History) != 2 || after.Revision.LogSeq <= before.Revision.LogSeq || after.Phase != protocol.PhaseClosed {
		t.Fatalf("final snapshot lost committed history: %+v, %v", after, err)
	}
}

func TestStopCancelsCapturedTurnWhileCommitIsBlocked(t *testing.T) {
	a := newRuntimeAgent(t)
	turn, cancel := context.WithCancel(context.Background())
	defer cancel()
	a.mu.Lock()
	a.turn.turnCtx, a.turn.turnCancel = turn, cancel
	a.mu.Unlock()
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	defer once.Do(func() { close(release) })
	backend := journalBackend(t, a.persistenceHandle())
	backend.mu.Lock()
	backend.store = &admissionBoundaryStore{Store: backend.store, afterCommit: func(kind session.EventType) {
		if kind == session.EventTypeAssistantCommitted {
			close(entered)
			<-release
		}
	}}
	backend.mu.Unlock()
	appendDone := make(chan error, 1)
	go func() {
		appendDone <- a.appendHistory(messages.Message{Role: messages.RoleAssistant, Content: "commit in progress"})
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("commit did not block")
	}
	stopDone := make(chan error, 1)
	go func() {
		receipt, err := a.Submit(context.Background(), protocol.Command{ID: "blocked-stop", SessionID: protocol.SessionID(a.SessionID()), Type: protocol.CommandStop})
		if err == nil && receipt.Rejected() {
			err = receipt.Error
		}
		stopDone <- err
	}()
	select {
	case <-turn.Done():
	case <-time.After(time.Second):
		t.Fatal("Stop waited for fsync before cancelling execution")
	}
	once.Do(func() { close(release) })
	if err := <-appendDone; err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-stopDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Stop receipt was lost after commit")
	}
}

func TestOrdinaryStateOmitsHistoryAndUnchangedCatalog(t *testing.T) {
	a := newRuntimeAgent(t)
	defer a.Close()
	if err := a.appendHistory(messages.Message{Role: messages.RoleUser, Content: "keep this in full snapshots"}); err != nil {
		t.Fatal(err)
	}
	sub, err := a.Watch(context.Background(), protocol.Cursor{})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	initial := <-sub.Updates()
	if initial.Snapshot == nil || len(initial.Snapshot.History) != 1 || len(initial.Snapshot.Catalog.Tools) == 0 {
		t.Fatalf("incomplete initial snapshot: %+v", initial)
	}
	a.publishState()
	first := <-sub.Updates()
	if first.State == nil || first.Snapshot != nil || first.State.HistoryLength != 1 {
		t.Fatalf("ordinary state is not lightweight: %+v", first)
	}
	a.publishState()
	second := <-sub.Updates()
	if second.State == nil || second.Snapshot != nil || second.Catalog != nil {
		t.Fatalf("unchanged state resent static data: %+v", second)
	}
	a.mu.Lock()
	a.sequences.settingsRev++
	a.mu.Unlock()
	a.publishState()
	changed := <-sub.Updates()
	if changed.Catalog == nil {
		t.Fatal("settings/catalog changes must replace the catalog explicitly")
	}
}

func TestHistoryTokenCacheTracksAppendRewriteAndBaseline(t *testing.T) {
	a := &Agent{}
	first := messages.Message{Role: messages.RoleUser, Content: strings.Repeat("hello ", 40)}
	second := messages.Message{Role: messages.RoleAssistant, Content: "result"}
	a.conversation.durable.History = make([]messages.Message, 0, 4)
	a.conversation.durable.History = append(a.conversation.durable.History, first)
	want := estimateMessageTokens(first)
	if got := a.contextUsedTokensLocked(); got != want {
		t.Fatalf("first=%d want=%d", got, want)
	}
	a.conversation.durable.History = append(a.conversation.durable.History, second)
	want += estimateMessageTokens(second)
	if got := a.contextUsedTokensLocked(); got != want {
		t.Fatalf("append=%d want=%d", got, want)
	}
	a.turn.tokenBaseline.promptTokens = 500
	a.turn.tokenBaseline.historyLen = 1
	if got := a.contextUsedTokensLocked(); got != 500+estimateMessageTokens(second) {
		t.Fatalf("baseline=%d", got)
	}
	a.conversation.durable.History = []messages.Message{{Role: messages.RoleUser, Content: "replacement"}}
	a.turn.tokenBaseline.promptTokens = 0
	if got := a.contextUsedTokensLocked(); got != estimateMessageTokens(a.conversation.durable.History[0]) {
		t.Fatalf("rewrite=%d", got)
	}
	a.conversation.durable.History = nil
	if got := a.contextUsedTokensLocked(); got != 0 {
		t.Fatalf("clear=%d", got)
	}
}

func BenchmarkOrdinaryStatePublication(b *testing.B) {
	for _, count := range []int{100, 10000} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			cfg := config.Default()
			cfg.Workspace = b.TempDir()
			cfg.NoSessionPersistence = true
			cfg.EnableProjectMemory = false
			a, err := testNewWithOptions(b, &cfg, Options{EffectiveConfigFrozen: true})
			if err != nil {
				b.Fatal(err)
			}
			defer a.Close()
			text := strings.Repeat("history payload ", 200)
			a.mu.Lock()
			for i := 0; i < count; i++ {
				a.conversation.durable.History = append(a.conversation.durable.History, messages.Message{ID: fmt.Sprint(i), Role: messages.RoleAssistant, Content: text})
			}
			a.mu.Unlock()
			// Construction has not started Run, so this benchmark owns the
			// publication path synchronously. Count snapshot construction and
			// Hub delivery, not just the worker's coalesced wakeup enqueue.
			a.publishState()
			a.drainViews() // warm token estimate and static catalog
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				a.publishState()
				a.drainViews()
			}
			b.StopTimer()
		})
	}
}

func TestDeferredToolEventOwnsPayload(t *testing.T) {
	a, events := newTestAgent(t, &fakeLLM{})
	a.mu.Lock()
	a.views.deferToolEvents = true
	a.mu.Unlock()
	event := protocol.EventView{Kind: protocol.EventToolResult, TurnID: "original-turn", StepID: "original-step", Tool: &protocol.ToolView{
		ID: "call", Name: "Read", Status: "error", Args: json.RawMessage(`{"path":"original"}`),
		Failure: &protocol.ToolFailure{Code: "original"},
	}}
	a.emit(event)
	event.Tool.ID = "changed"
	event.Tool.Args[0] = '!'
	event.Tool.Failure.Code = "changed"
	a.mu.Lock()
	pending := a.views.deferredToolEvents
	a.views.deferredToolEvents = nil
	a.views.deferToolEvents = false
	a.mu.Unlock()
	if len(pending) != 1 {
		t.Fatalf("deferred events: %d", len(pending))
	}
	a.emit(pending[0])
	seen := drainUntil(t, events, time.Second, func(ev protocol.EventView) bool { return ev.Kind == protocol.EventToolResult })
	got := seen[len(seen)-1]
	if got.CallID != "call" || got.TurnID != "original-turn" || got.StepID != "original-step" || string(got.Tool.Args) != `{"path":"original"}` || got.Tool.Failure.Code != "original" {
		t.Fatalf("producer mutation reached deferred publication: %+v", got)
	}
}

func TestStreamPublicationCoalescesAndFlushesFinalTail(t *testing.T) {
	a, _ := newTestAgent(t, &fakeLLM{})
	sub, err := a.Watch(context.Background(), protocol.Cursor{})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	<-sub.Updates()
	text := strings.Repeat("中文", 100)
	for i := 0; i < 2000; i++ {
		a.emit(protocol.EventView{Kind: protocol.EventReasoning, Text: text})
	}
	a.emit(protocol.EventView{Kind: protocol.EventReasoning, Text: "THE_FINAL_TAIL"})
	a.emit(protocol.EventView{Kind: protocol.EventStatus, Text: "finished reasoning"})
	count := 0
	var latest *protocol.TranscriptItem
	deadline := time.After(2 * time.Second)
drain:
	for {
		select {
		case update, ok := <-sub.Updates():
			if !ok {
				t.Fatal("observation ended before final status")
			}
			if update.Type == protocol.UpdateResyncRequired {
				// The queue bounds bytes as well as event count. A cropped batch
				// must end this observation and be replaced by a fresh snapshot.
				resumed, err := a.Watch(context.Background(), protocol.Cursor{})
				if err != nil {
					t.Fatal(err)
				}
				defer resumed.Close()
				initial := <-resumed.Updates()
				if initial.Snapshot == nil {
					t.Fatal("missing resync snapshot")
				}
				for _, item := range initial.Snapshot.Transcript {
					if item.Kind == "thinking" {
						copy := item
						latest = &copy
					}
				}
				break drain
			}
			if update.Event != nil && update.Event.Kind == protocol.EventReasoning {
				count++
				latest = update.Event.Transcript
			}
			if update.Event != nil && update.Event.Kind == protocol.EventStatus && update.Event.Text == "finished reasoning" {
				break drain
			}
		case <-deadline:
			t.Fatal("owner did not flush final stream before status")
		}
	}
	if count > 20 {
		t.Fatal("uncoalesced stream publications", count)
	}
	if latest == nil || !strings.HasSuffix(latest.Text, "THE_FINAL_TAIL") || !utf8.ValidString(latest.Text) || latest.TextOffset == 0 {
		t.Fatal("missing latest bounded window")
	}
}

func BenchmarkLongReasoningWindow(b *testing.B) {
	tr := &sessionview.Transcript{}
	ev := protocol.EventView{Kind: protocol.EventReasoning, TurnID: "1", Text: strings.Repeat("x", 32)}
	for i := 0; i < b.N; i++ {
		tr.Event(ev)
	}
}

func TestTranscriptReadersShareLiveAndArchivedRecoveryBoundary(t *testing.T) {
	ctx := context.Background()
	cfg := isolatedTestConfig(t, "transcript-recovery")
	cfg.SessionID = "recovered-child"
	writer, err := journal.Open(journal.OpenOptions{SessionID: cfg.SessionID, NoSessionPersistence: true})
	if err != nil {
		t.Fatal(err)
	}
	start := func(id string) session.ToolStarted {
		return session.ToolStarted{TurnID: "turn-" + id, StepID: "step-" + id, Fingerprint: id,
			Call: session.ToolCall{CallID: id, ToolID: "Read", Arguments: []byte(`{"file_path":"a.go"}`)}}
	}
	if _, err := writer.CommitEvents("old-tool", start("old")); err != nil {
		t.Fatal(err)
	}
	records, blobs, _, err := writer.ReadSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	writer.Close()
	initial, err := archive.FromRecords(records, cfg.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	child, err := newAgentWithOptions(&cfg, initial, Options{EffectiveConfigFrozen: true, memoryResume: records, memoryBlobs: blobs})
	if err != nil {
		t.Fatal(err)
	}
	defer child.Close()
	if _, err := child.persistenceHandle().CommitEvents("live-tool", start("live")); err != nil {
		t.Fatal(err)
	}
	rootCfg := isolatedTestConfig(t, "transcript-root")
	root, err := testNewWithOptions(t, &rootCfg, Options{EffectiveConfigFrozen: true})
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	s := root.services.supervisor
	row := protocol.ChildSession{SessionID: protocol.SessionID(cfg.SessionID), ParentSessionID: protocol.SessionID(root.SessionID()),
		Run: protocol.RunView{ID: "recovered-run", Status: "succeeded"}}
	done := make(chan struct{})
	close(done)
	run := &managedRun{Agent: testChildHandle(child), Done: done, Fact: session.ChildRunRecorded{Child: row}}
	s.Directory().Restore(row, run, true)
	check := func(wantLive string) {
		t.Helper()
		page, err := s.ReadTranscript(ctx, row.SessionID, 0, 64)
		if err != nil {
			t.Fatal(err)
		}
		encoded, err := s.ReadAgentTranscript(ctx, protocol.AgentReadPage{AgentID: row.SessionID},
			agentReadCursor{Agent: row.SessionID, View: "transcript"}, 16<<10)
		if err != nil {
			t.Fatal(err)
		}
		var agentPage protocol.AgentReadPage
		if err := json.Unmarshal([]byte(encoded), &agentPage); err != nil {
			t.Fatal(err)
		}
		for _, items := range [][]protocol.TranscriptItem{page.Items, agentPage.Items} {
			if len(items) != 2 || items[0].Status != "unknown" || items[1].Status != wantLive {
				t.Fatalf("transcript reader disagrees with recovery boundary: %+v", items)
			}
		}
	}
	check("running")
	records, blobs, _, err = child.persistenceHandle().ReadSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	// The same immutable log becomes wholly archived after its runtime goes
	// away; both read APIs must now stop claiming that its last tool is live.
	run.Mu.Lock()
	run.Agent, run.Memory, run.MemoryBlobs = nil, records, blobs
	run.Mu.Unlock()
	check("unknown")
}

func TestCompactBoundaryKeepsWholeMultiCallGroup(t *testing.T) {
	history := []messages.Message{
		{Role: messages.RoleUser, Content: "task"},
		{Role: messages.RoleAssistant, ToolCalls: []messages.ToolCall{{ID: "a"}, {ID: "b"}}},
		{Role: messages.RoleTool, ToolCallID: "a"},
		{Role: messages.RoleTool, ToolCallID: "b"},
		{Role: messages.RoleAssistant, Content: "done"},
	}
	if cut := compactCut(history, 2, 10000); cut != 1 {
		t.Fatalf("split tool group at %d", cut)
	}
	if cut := compactCut(history, 1, 10000); cut != 4 {
		t.Fatalf("complete group boundary=%d", cut)
	}
	history = history[:3] // b has no result; it cannot be summarized away.
	if cut := compactCut(history, 1, 0); cut != 1 {
		t.Fatalf("lost unfinished group at %d", cut)
	}
}
