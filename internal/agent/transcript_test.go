package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"ccdp/internal/messages"
	"ccdp/internal/protocol"
	"ccdp/internal/session"
	"ccdp/internal/session/archive"
	"ccdp/internal/session/journal"
	"ccdp/internal/sessionview"
)

func TestDeferredToolEventOwnsPayload(t *testing.T) {
	a, events := newTestAgent(t, &fakeLLM{})
	a.mu.Lock()
	a.publications.deferToolEvents = true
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
	pending := a.publications.deferredToolEvents
	a.publications.deferredToolEvents = nil
	a.publications.deferToolEvents = false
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
	run := &managedRun{agent: child, done: done, fact: session.ChildRunRecorded{Child: row}}
	s.directory.Restore(row, run, true)
	check := func(wantLive string) {
		t.Helper()
		page, err := s.ReadTranscript(ctx, row.SessionID, 0, 64)
		if err != nil {
			t.Fatal(err)
		}
		encoded, err := s.readAgentTranscript(ctx, protocol.AgentReadPage{AgentID: row.SessionID},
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
	run.mu.Lock()
	run.agent, run.memory, run.memoryBlobs = nil, records, blobs
	run.mu.Unlock()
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
