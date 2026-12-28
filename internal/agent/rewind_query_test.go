package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"ccdp/internal/messages"
	"ccdp/internal/protocol"
)

func TestQueryRewindCombinesTurnsMutationsAndCheckpoints(t *testing.T) {
	a, root := codingFixture(t)
	go a.Run()
	<-a.owner.started
	ctx := context.Background()

	t1 := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(2 * time.Minute)
	t3 := t1.Add(4 * time.Minute)

	// Turn 1: edits chosen.txt with an automatic lazy checkpoint.
	if err := a.startTurnJournal("turn-1", "step-1", "in-1"); err != nil {
		t.Fatal(err)
	}
	msg1 := messages.Message{ID: inputMessageID("in-1"), Role: messages.RoleUser, Content: "修改 chosen.txt", CreatedAt: t1}
	if err := a.appendHistory(msg1); err != nil {
		t.Fatal(err)
	}
	finish1, err := a.beginAutomaticCheckpoint(ctx, "turn-1", msg1.Content, msg1.ID)
	if err != nil {
		t.Fatal(err)
	}
	a.mu.Lock()
	a.sequences.turnSeq = 1
	a.mu.Unlock()
	chosenPath := filepath.Join(root, "chosen.txt")
	recordDone, err := a.recordCodingWrite(chosenPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(chosenPath, []byte("updated\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := recordDone(); err != nil {
		t.Fatal(err)
	}
	finish1()
	if err := a.appendHistory(messages.Message{ID: "asst-1", Role: messages.RoleAssistant, Content: "已更新 chosen.txt。\n第二行详情", CreatedAt: t1.Add(10 * time.Second)}); err != nil {
		t.Fatal(err)
	}

	// Internal message should be excluded from rewind turns.
	if err := a.appendHistory(messages.Message{ID: "internal-1", Role: messages.RoleUser, InternalSource: "runtime_hook", Content: "hook context", CreatedAt: t1.Add(20 * time.Second)}); err != nil {
		t.Fatal(err)
	}

	// Manual checkpoint created between turn 1 and turn 2.
	if _, err := runCoding(t, a, protocol.WorkflowCommand{Kind: protocol.WorkflowRestore, Action: "create", Message: "before pure qa"}); err != nil {
		t.Fatal(err)
	}

	// Turn 2: pure Q&A turn without file writes (no automatic checkpoint created).
	if err := a.startTurnJournal("turn-2", "step-2", "in-2"); err != nil {
		t.Fatal(err)
	}
	msg2 := messages.Message{ID: inputMessageID("in-2"), Role: messages.RoleUser, Content: "你中间为啥主动followup了下", CreatedAt: t2}
	if err := a.appendHistory(msg2); err != nil {
		t.Fatal(err)
	}
	finish2, err := a.beginAutomaticCheckpoint(ctx, "turn-2", msg2.Content, msg2.ID)
	if err != nil {
		t.Fatal(err)
	}
	finish2()
	if err := a.appendHistory(messages.Message{ID: "asst-2", Role: messages.RoleAssistant, Content: "为了避免子 agent 继续扩查", CreatedAt: t3}); err != nil {
		t.Fatal(err)
	}

	report, err := a.Query(ctx, protocol.QueryRewind)
	if err != nil {
		t.Fatalf("QueryRewind failed: %v", err)
	}
	var parsed protocol.RewindReport
	if err := json.Unmarshal([]byte(report.Text), &parsed); err != nil {
		t.Fatalf("invalid RewindReport JSON: %v\n%s", err, report.Text)
	}
	if len(parsed.Entries) != 3 {
		t.Fatalf("entries count = %d, want 3 (2 turns + 1 manual checkpoint): %+v", len(parsed.Entries), parsed.Entries)
	}

	var byKindAndPrompt = map[string]protocol.RewindEntry{}
	for _, e := range parsed.Entries {
		byKindAndPrompt[e.Kind+":"+e.Prompt] = e
	}

	qa, ok := byKindAndPrompt["turn:你中间为啥主动followup了下"]
	if !ok {
		t.Fatalf("missing pure Q&A turn in %+v", parsed.Entries)
	}
	if qa.TurnNumber != 2 || qa.MessageIndex != 3 || qa.TurnsDiscarded != 1 || qa.CheckpointID != "" || qa.AssistantHint != "为了避免子 agent 继续扩查" {
		t.Fatalf("unexpected Q&A entry: %+v", qa)
	}

	editTurn, ok := byKindAndPrompt["turn:修改 chosen.txt"]
	if !ok {
		t.Fatalf("missing edit turn in %+v", parsed.Entries)
	}
	if editTurn.TurnNumber != 1 || editTurn.MessageIndex != 0 || editTurn.TurnsDiscarded != 2 || editTurn.CheckpointID == "" || editTurn.AssistantHint != "已更新 chosen.txt。" {
		t.Fatalf("unexpected edit turn entry: %+v", editTurn)
	}
	if len(editTurn.TurnFiles) != 1 || editTurn.TurnFiles[0] != "chosen.txt" || len(editTurn.RestoreFiles) != 1 || editTurn.RestoreFiles[0] != "chosen.txt" {
		t.Fatalf("expected chosen.txt in turn/restore files, got %+v", editTurn)
	}

	manual, ok := byKindAndPrompt["checkpoint:before pure qa"]
	if !ok {
		t.Fatalf("missing manual checkpoint in %+v", parsed.Entries)
	}
	if !manual.HasSnapshot || manual.CheckpointID == "" || manual.MessageIndex != -1 {
		t.Fatalf("unexpected manual checkpoint entry: %+v", manual)
	}
}
