package projectmemory

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ccdp/internal/session"
)

func TestSecretGuardRejectsCredentialsAndAllowsPlaceholders(t *testing.T) {
	s := testStore(t, false)
	ctx := context.Background()
	rejected := []string{
		"Use key sk-proj-abcdefghijklmnopqrstuvwxyz123456 for API calls.",
		"GitHub token is ghp_1234567890abcdefghij1234567890abcd",
		"AWS key AKIAIOSFODNN7EXAMPLE",
		"-----BEGIN RSA PRIVATE KEY-----\nMIIEpAIBAAKCAQEA",
		"Connect via https://admin:supersecretpass@db.internal/app",
		"Set api_key=a9f8e7d6c5b4a39281706f5e4d3c2b1a",
	}
	for _, body := range rejected {
		if _, err := s.Update(ctx, Entry{Body: body}, ""); !errors.Is(err, ErrSecret) {
			t.Fatalf("expected ErrSecret for %q, got %v", body, err)
		}
	}
	allowed := []string{
		"Set OPENAI_API_KEY in the shell before running integration tests.",
		"Use api_key=YOUR_API_KEY_PLACEHOLDER in docs examples.",
		"Docs live at https://docs.example.com/auth",
	}
	for _, body := range allowed {
		if _, err := s.Update(ctx, Entry{Body: body}, ""); err != nil {
			t.Fatalf("false positive secret rejection for %q: %v", body, err)
		}
	}
}

func TestUsageTrackingAndPriorityIndexDoNotBreakSnapshots(t *testing.T) {
	s := testStore(t, false)
	ctx := context.Background()
	// Reading before any writes must not create directories.
	s.RecordRead(ctx, "missing")
	if _, err := os.Stat(s.base); !os.IsNotExist(err) {
		t.Fatalf("RecordRead created storage: %v", err)
	}

	if _, err := s.Update(ctx, Entry{ID: "proj-a", Kind: "project", Body: "Project note A."}, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Update(ctx, Entry{ID: "fb-z", Kind: "feedback", Body: "Always run go test -race."}, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Update(ctx, Entry{ID: "ref-m", Kind: "reference", Body: "Dashboard at grafana.internal/d/api."}, ""); err != nil {
		t.Fatal(err)
	}

	before, err := s.HistorySnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	s.RecordRead(ctx, "ref-m")
	s.RecordRead(ctx, "ref-m")
	if stats := s.Usage(); stats["ref-m"].ReadCount != 2 {
		t.Fatalf("usage=%+v", stats)
	}
	// Reading notes must never invalidate optimistic history snapshots.
	if err := s.WithHistorySnapshot(ctx, before, func() error { return nil }); err != nil {
		t.Fatalf("RecordRead invalidated snapshot: %v", err)
	}

	index, err := s.Index()
	if err != nil {
		t.Fatal(err)
	}
	fbPos := strings.Index(index, "`fb-z`")
	refPos := strings.Index(index, "`ref-m`")
	projPos := strings.Index(index, "`proj-a`")
	if fbPos < 0 || refPos < 0 || projPos < 0 || !(fbPos < refPos && refPos < projPos) {
		t.Fatalf("expected kind priority feedback < reference < project, got:\n%s", index)
	}
	if !strings.Contains(index, time.Now().UTC().Format("2006-01-02")) {
		t.Fatalf("index missing date stamp:\n%s", index)
	}
}

func TestConsolidationDueGatesAndPlanValidation(t *testing.T) {
	s := testStore(t, false)
	ctx := context.Background()
	sessionDir := t.TempDir()
	now := time.Now().UTC()

	for i := 0; i < 2; i++ {
		if _, err := s.Update(ctx, Entry{ID: fmt.Sprintf("n-%d", i), Kind: "project", Body: fmt.Sprintf("Note %d", i)}, ""); err != nil {
			t.Fatal(err)
		}
	}
	// Fewer than 5 sessions -> not due.
	for i := 0; i < 4; i++ {
		if err := os.WriteFile(filepath.Join(sessionDir, fmt.Sprintf("s-%d.jsonl", i)), []byte("{}\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if due, err := s.ConsolidationDue(sessionDir, "current", now); err != nil || due {
		t.Fatalf("due with 4 sessions: %v %v", due, err)
	}
	// 5th session satisfies gate.
	if err := os.WriteFile(filepath.Join(sessionDir, "s-4.jsonl"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if due, err := s.ConsolidationDue(sessionDir, "current", now); err != nil || !due {
		t.Fatalf("not due with 5 sessions: %v %v", due, err)
	}
	job, err := s.BeginConsolidation(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := job.MarkConsolidated(now); err != nil {
		t.Fatal(err)
	}
	job.Close()
	// Within 24h cooldown -> not due.
	if due, err := s.ConsolidationDue(sessionDir, "current", now.Add(time.Hour)); err != nil || due {
		t.Fatalf("due inside 24h window: %v %v", due, err)
	}

	// Duplicate ID references in plan must fail atomically before writing.
	snapshot, _ := s.HistorySnapshot(ctx)
	_, err = s.ApplyConsolidation(ctx, snapshot, ConsolidationPlan{
		Updates: []ConsolidationUpdate{{ID: "n-0", Kind: "project", Body: "Updated"}},
		Retires: []ConsolidationRetire{{ID: "n-0", Reason: "duplicate target"}},
	})
	if err == nil {
		t.Fatal("accepted overlapping consolidation targets")
	}
}

func TestAutoHistorySkipsTurnsWithDirectMemoryWrite(t *testing.T) {
	var rows []session.Record
	add := func(e session.Event) { rows = append(rows, session.Record{Seq: uint64(len(rows) + 1), Event: e}) }
	settings := session.Settings{Workspace: "/project", ProjectMemoryEnabled: true, MemoryHistory: true}
	add(&session.SettingsChanged{Settings: settings})
	add(&session.InputQueued{InputID: "in-1", Text: "Remember we use pnpm."})
	add(&session.InputDelivered{InputID: "in-1", TurnID: "turn-1"})
	add(&session.TurnStarted{TurnID: "turn-1"})
	add(&session.AssistantCommitted{TurnID: "turn-1", Message: session.Message{
		Role: "assistant",
		Content: []session.ContentBlock{
			{Kind: session.ContentToolCall, ToolCall: &session.ToolCall{CallID: "tc-1", ToolID: "UpdateProjectMemory"}},
			{Kind: session.ContentText, Text: "Remembered."},
		},
	}})
	add(&session.TurnFinished{TurnID: "turn-1", Outcome: "success"})

	autoTurns, _ := SelectHistoryTurns(rows, 0, true, func(string) bool { return true })
	if len(autoTurns) != 0 {
		t.Fatalf("auto mode should skip turn with direct UpdateProjectMemory write: %+v", autoTurns)
	}
	manualTurns, _ := SelectHistoryTurns(rows, 0, false, func(string) bool { return true })
	if len(manualTurns) != 1 {
		t.Fatalf("manual extract should still inspect turn: %+v", manualTurns)
	}
}
