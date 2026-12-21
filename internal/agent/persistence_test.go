package agent

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"ccdp/internal/config"
	"ccdp/internal/messages"
	"ccdp/internal/protocol"
	"ccdp/internal/session"
	"ccdp/internal/session/archive"
	"ccdp/internal/session/journal"
)

func testPersistenceConfig(t *testing.T) config.Config {
	t.Helper()
	root := t.TempDir()
	cfg := config.Default()
	cfg.Workspace = root
	cfg.SessionDir = filepath.Join(root, "sessions")
	cfg.Model = "test-model"
	return cfg
}

func TestAgentPersistenceProjectionRoundTrip(t *testing.T) {
	cfg := testPersistenceConfig(t)
	p, err := openSessionPersistence(&cfg, "round-trip", time.Unix(100, 0).UTC())
	if err != nil {
		t.Fatal(err)
	}
	created := time.Unix(101, 0).UTC()
	history := []messages.Message{
		{Role: messages.RoleSystem, Content: "system", CreatedAt: time.Unix(1, 0).UTC()},
		{Role: messages.RoleUser, Content: "hello", CreatedAt: created},
		{Role: messages.RoleAssistant, Content: "world", CreatedAt: time.Unix(102, 0).UTC()},
		{Role: messages.RoleAssistant, ToolCalls: []messages.ToolCall{{ID: "call-1", Name: "Read", Arguments: map[string]any{"file_path": "x"}}}, CreatedAt: time.Unix(103, 0).UTC()},
		{Role: messages.RoleTool, ToolCallID: "call-1", Content: "ok", CreatedAt: time.Unix(104, 0).UTC()},
	}
	if err := p.PersistSettingsSnapshot(session.Settings{Workspace: cfg.Workspace, Model: cfg.Model}, 1); err != nil {
		t.Fatal(err)
	}
	if err := p.persistUsage(protocol.UsageSnapshot{InputTokens: 12, OutputTokens: 7, CachedTokens: 2, TurnCount: 3}); err != nil {
		t.Fatal(err)
	}
	if err := p.PersistInputQueued("queued-1", "later", "followup", "", created); err != nil {
		t.Fatal(err)
	}
	if err := p.PersistHistoryMessages(history, "turn-1"); err != nil {
		t.Fatal(err)
	}
	snapshot := archive.Snapshot{ID: "round-trip", CreatedAt: time.Unix(100, 0).UTC(), UpdatedAt: time.Unix(105, 0).UTC(), Workspace: cfg.Workspace, Model: cfg.Model, History: history, Usage: session.Usage{InputTokens: 12, OutputTokens: 7, TotalTokens: 19, CachedTokens: 2, TurnCount: 3}}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(filepath.Join(cfg.SessionDir, "round-trip.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("legacy JSON path should not be written, stat err=%v", err)
	}
	got, err := archive.Load(cfg.SessionDir, "round-trip")
	if err != nil {
		t.Fatal(err)
	}
	if got.Workspace != snapshot.Workspace || got.Model != snapshot.Model {
		t.Fatalf("settings = %q/%q, want %q/%q", got.Workspace, got.Model, snapshot.Workspace, snapshot.Model)
	}
	if len(got.History) != len(history) {
		t.Fatalf("history length = %d, want %d: %+v", len(got.History), len(history), got.History)
	}
	for i := range history {
		if got.History[i].Role != history[i].Role || got.History[i].Content != history[i].Content || !got.History[i].CreatedAt.Equal(history[i].CreatedAt) {
			t.Fatalf("history[%d] = %+v, want %+v", i, got.History[i], history[i])
		}
	}
	if got.History[3].ToolCalls[0].Name != "Read" || got.History[3].ToolCalls[0].Arguments["file_path"] != "x" {
		t.Fatalf("tool call was not preserved: %+v", got.History[3])
	}
	if len(got.PendingInputs) != 1 || got.PendingInputs[0].Text != "later" {
		t.Fatalf("pending = %v", got.PendingInputs)
	}
	if len(got.PendingInputs) != 1 || got.PendingInputs[0].ID != "queued-1" || got.PendingInputs[0].Strategy != protocol.InputFollowup {
		t.Fatalf("typed pending = %+v", got.PendingInputs)
	}
	if got.Usage != snapshot.Usage {
		t.Fatalf("usage = %+v, want %+v", got.Usage, snapshot.Usage)
	}
	if _, err := os.Stat(filepath.Join(cfg.SessionDir, "round-trip", "snapshot.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected snapshot cache: %v", err)
	}
}

func TestSessionPersistenceLockReleasedByClose(t *testing.T) {
	cfg := testPersistenceConfig(t)
	p, err := openSessionPersistence(&cfg, "locked", time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := session.OpenJSONLStore(cfg.SessionDir, "locked"); !errors.Is(err, session.ErrWriterLocked) {
		t.Fatalf("second writer err = %v, want ErrWriterLocked", err)
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	second, err := session.OpenJSONLStore(cfg.SessionDir, "locked")
	if err != nil {
		t.Fatalf("writer did not release after close: %v", err)
	}
	_ = second.Close()
}

func TestFlatJSONSessionIsNotImportedOrModified(t *testing.T) {
	cfg := testPersistenceConfig(t)
	if err := os.MkdirAll(cfg.SessionDir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(cfg.SessionDir, "retired.json")
	data := []byte(`{"id":"retired","history":[]}`)
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	listed, issues, err := archive.List(cfg.SessionDir)
	if err != nil || len(listed) != 0 || len(issues) != 0 {
		t.Fatalf("list: %+v, %+v, %v", listed, issues, err)
	}
	if _, err := archive.Load(cfg.SessionDir, "retired"); err == nil {
		t.Fatal("flat JSON loaded as a current session")
	}
	if a, err := Resume(&cfg, &archive.Snapshot{ID: "retired"}); err == nil {
		a.Close()
		t.Fatal("resume created a session instead of rejecting missing JSONL")
	}
	if _, err := os.Stat(filepath.Join(cfg.SessionDir, "retired")); !os.IsNotExist(err) {
		t.Fatalf("read-only rejection created session directory: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != string(data) {
		t.Fatalf("old data modified: %q, %v", got, err)
	}
}

func TestReplayStartedToolIsUnknownWithoutRerun(t *testing.T) {
	store := session.NewMemoryStore()
	defer store.Close()
	created := time.Unix(300, 0).UTC()
	_, err := store.Commit(session.Beginning, session.Batch{TransactionID: "tool-recovery", Events: []session.Event{
		session.SessionCreated{SessionID: "recover", FormatVersion: session.SchemaVersion, CreatedAt: created},
		session.AssistantCommitted{TurnID: "turn-1", Message: session.Message{MessageID: "assistant-1", Role: "assistant", Content: []session.ContentBlock{{Kind: session.ContentToolCall, ToolCall: &session.ToolCall{CallID: "call-1", ToolID: "Bash", Arguments: []byte(`{"command":"touch x"}`)}}}}},
		session.ToolStarted{TurnID: "turn-1", Call: session.ToolCall{CallID: "call-1", ToolID: "Bash", Arguments: []byte(`{"command":"touch x"}`)}, Fingerprint: "fingerprint"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	got, err := archive.FromStore(store, "recover")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.History) != 2 || got.History[1].Role != messages.RoleTool || got.History[1].ToolCallID != "call-1" {
		t.Fatalf("unknown tool recovery = %+v", got.History)
	}
	if got.History[1].Content == "" || !strings.Contains(got.History[1].Content, "unknown") {
		t.Fatalf("unknown result text = %q", got.History[1].Content)
	}
}

func TestNewRefusesExistingSessionAndResumeUsesProjection(t *testing.T) {
	cfg := testPersistenceConfig(t)
	p, err := openSessionPersistence(&cfg, "existing", time.Unix(600, 0).UTC())
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	cfg.SessionID = "existing"
	if ag, err := testNew(t, &cfg); err == nil {
		ag.Close()
		t.Fatal("New attached to an existing session")
	}
	snap, err := archive.Load(cfg.SessionDir, "existing")
	if err != nil {
		t.Fatal(err)
	}
	ag, err := Resume(&cfg, snap)
	if err != nil {
		t.Fatal(err)
	}
	defer ag.Close()
	if ag.SessionID() != "existing" {
		t.Fatalf("resumed session id = %q", ag.SessionID())
	}
}

func TestOpenSessionPreparesIndependentHandleWithoutMutatingSource(t *testing.T) {
	cfg := testPersistenceConfig(t)
	source, err := testNew(t, &cfg)
	if err != nil {
		t.Fatal(err)
	}
	source.appendHistory(messages.Message{Role: messages.RoleAssistant, Content: "source", CreatedAt: time.Unix(650, 0).UTC()})
	sourceID := source.SessionID()
	if err := source.closePersistence(); err != nil {
		t.Fatal(err)
	}
	defer source.Close()

	opened, err := source.OpenSession(sourceID)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = opened.closePersistence()
		opened.Close()
	}()
	if opened == source || opened.SessionID() != sourceID || len(opened.History()) != 1 {
		t.Fatalf("opened handle = %p/%q history=%d", opened, opened.SessionID(), len(opened.History()))
	}
	if source.SessionID() != sourceID || len(source.History()) != 1 {
		t.Fatalf("source mutated while opening: id=%q history=%d", source.SessionID(), len(source.History()))
	}
}

func TestOpenSessionLockFailureLeavesSourceUntouched(t *testing.T) {
	cfg := testPersistenceConfig(t)
	source, err := testNew(t, &cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	source.appendHistory(messages.Message{Role: messages.RoleUser, Content: "source", CreatedAt: time.Unix(675, 0).UTC()})
	oldID := source.SessionID()
	oldCfg := source.configSnapshot()
	oldHistory := source.History()

	target, err := testNew(t, &cfg)
	if err != nil {
		t.Fatal(err)
	}
	targetID := target.SessionID()
	if targetID == oldID {
		t.Fatal("test sessions unexpectedly share an ID")
	}
	_, err = source.OpenSession(targetID)
	if !errors.Is(err, session.ErrWriterLocked) {
		t.Fatalf("OpenSession locked target error = %v, want ErrWriterLocked", err)
	}
	if source.SessionID() != oldID || !reflect.DeepEqual(source.History(), oldHistory) {
		t.Fatalf("source changed after failed open: id=%q history=%+v", source.SessionID(), source.History())
	}
	if got := source.configSnapshot(); got.Workspace != oldCfg.Workspace || got.Model != oldCfg.Model {
		t.Fatalf("source config changed after failed open: %+v", got)
	}

	if err := target.CloseContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	opened, err := source.OpenSession(targetID)
	if err != nil {
		t.Fatalf("OpenSession after target close: %v", err)
	}
	view, err := opened.Snapshot(context.Background())
	if err != nil || view.SessionID != protocol.SessionID(targetID) {
		t.Fatalf("opened view identity = %s: %v", view.SessionID, err)
	}
	openedCfg := opened.configSnapshot()
	openedCfg.Model = "changed-only-in-opened"
	opened.services.cfg.Model = openedCfg.Model
	if source.configSnapshot().Model == openedCfg.Model {
		t.Fatal("opened config aliases source config")
	}
	if err := opened.CloseContext(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestSessionCloseResumeCloseUsesDistinctLifecycleTransactions(t *testing.T) {
	cfg := testPersistenceConfig(t)
	first, err := testNew(t, &cfg)
	if err != nil {
		t.Fatal(err)
	}
	sessionID := first.SessionID()
	if err := first.CloseContext(context.Background()); err != nil {
		t.Fatal(err)
	}

	snapshot, err := archive.Load(cfg.SessionDir, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	second, err := Resume(&cfg, snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if err := second.CloseContext(context.Background()); err != nil {
		t.Fatal(err)
	}

	store, err := session.OpenJSONLReadOnly(cfg.SessionDir, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	records, readErr := session.ReadAll(store)
	closeErr := store.Close()
	if readErr != nil {
		t.Fatal(readErr)
	}
	if closeErr != nil {
		t.Fatal(closeErr)
	}
	var closeTransactions []string
	for _, record := range records {
		if record.Event.Type() == session.EventTypeSessionClosed {
			closeTransactions = append(closeTransactions, record.TransactionID)
		}
	}
	if len(closeTransactions) != 2 {
		t.Fatalf("SessionClosed facts = %v, want two lifecycle facts", closeTransactions)
	}
	if closeTransactions[0] == closeTransactions[1] {
		t.Fatalf("reopened lifecycle reused transaction ID %q", closeTransactions[0])
	}
}

func TestHistoryClearDoesNotResurrectOldProjection(t *testing.T) {
	cfg := testPersistenceConfig(t)
	p, err := openSessionPersistence(&cfg, "history-clear", time.Unix(700, 0).UTC())
	if err != nil {
		t.Fatal(err)
	}
	history := []messages.Message{{Role: messages.RoleUser, Content: "a", CreatedAt: time.Unix(701, 0).UTC()}, {Role: messages.RoleAssistant, Content: "b", CreatedAt: time.Unix(702, 0).UTC()}}
	if err := p.PersistHistoryMessages(history, "turn-a"); err != nil {
		t.Fatal(err)
	}
	if err := p.PersistHistoryMessages(nil, "rewind"); err != nil {
		t.Fatal(err)
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	got, err := archive.Load(cfg.SessionDir, "history-clear")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.History) != 0 {
		t.Fatalf("cleared history resurrected: %+v", got.History)
	}
}

func TestHistoryAThenBThenAIsNotSwallowedByTransactionDedup(t *testing.T) {
	cfg := testPersistenceConfig(t)
	p, err := openSessionPersistence(&cfg, "history-cycle", time.Unix(725, 0).UTC())
	if err != nil {
		t.Fatal(err)
	}
	historyA := []messages.Message{{Role: messages.RoleUser, Content: "A", CreatedAt: time.Unix(726, 0).UTC()}}
	historyB := []messages.Message{{Role: messages.RoleUser, Content: "B", CreatedAt: time.Unix(727, 0).UTC()}}
	if err := p.PersistHistoryMessages(historyA, "command-a"); err != nil {
		t.Fatal(err)
	}
	if err := p.PersistHistoryMessages(historyB, "command-b"); err != nil {
		t.Fatal(err)
	}
	if err := p.PersistHistoryMessages(historyA, "command-a-again"); err != nil {
		t.Fatal(err)
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	got, err := archive.Load(cfg.SessionDir, "history-cycle")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.History) != 1 || got.History[0].Content != "A" {
		t.Fatalf("A→B→A projection = %+v", got.History)
	}
}

func TestAgentPendingAndDeliveredInputsSurviveRestartWithoutRerun(t *testing.T) {
	cfg := testPersistenceConfig(t)
	ag, err := testNew(t, &cfg)
	if err != nil {
		t.Fatal(err)
	}
	created := time.Unix(800, 0).UTC()
	if err := ag.persistInput("input-pending", "same", "followup", "", created); err != nil {
		t.Fatal(err)
	}
	if err := ag.persistInput("input-delivered", "same", "followup", "", created.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	// The runtime's typed claim path records delivery before the turn starts;
	// this test supplies that fact directly so the remaining input is the only
	// paused item in the restart projection.
	if err := ag.persistInputDelivered("input-pending", "turn-1"); err != nil {
		t.Fatal(err)
	}
	ag.mu.Lock()
	ag.conversation.durable.History = []messages.Message{{Role: messages.RoleUser, Content: "same", CreatedAt: created.Add(2 * time.Second)}}
	ag.mu.Unlock()
	// One queue item remains paused; the other is represented by its durable
	// InputDelivered fact. Identical text must not collapse the two IDs.
	if err := ag.closePersistence(); err != nil {
		t.Fatal(err)
	}
	ag.Close()

	snap, err := archive.Load(cfg.SessionDir, ag.SessionID())
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.History) != 1 || len(snap.PendingInputs) != 1 {
		t.Fatalf("restart projection history=%d pending=%v", len(snap.History), snap.PendingInputs)
	}
	if len(snap.PendingInputs) != 1 || snap.PendingInputs[0].ID != "input-delivered" {
		t.Fatalf("restart typed pending = %+v", snap.PendingInputs)
	}
	resumed, err := Resume(&cfg, snap)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = resumed.closePersistence()
		resumed.Close()
	}()
	resumed.mu.Lock()
	if resumed.turn.busy || len(resumed.conversation.durable.PendingInputViews()) != 1 || len(resumed.inbox.seenInputs) != 2 {
		resumed.mu.Unlock()
		t.Fatalf("resumed runtime state busy=%v pending=%v seen=%d", resumed.turn.busy, resumed.conversation.durable.PendingInputViews(), len(resumed.inbox.seenInputs))
	}
	resumed.mu.Unlock()
	before := len(resumed.conversation.durable.PendingInputViews())
	receipt := resumed.applySubmitInput(protocol.Command{ID: "retry-command", Input: &protocol.SubmitInput{ID: "input-delivered", Text: "same", Strategy: protocol.InputFollowup}})
	if receipt.Rejected() {
		t.Fatalf("durable duplicate was rejected: %+v", receipt)
	}
	resumed.mu.Lock()
	after := len(resumed.conversation.durable.PendingInputViews())
	busy := resumed.turn.busy
	resumed.mu.Unlock()
	if after != before || busy {
		t.Fatalf("durable duplicate started work: before=%d after=%d busy=%v", before, after, busy)
	}
}

func TestAgentCommitsUseMemoryStoreWhenPersistenceDisabled(t *testing.T) {
	cfg := testPersistenceConfig(t)
	cfg.NoSessionPersistence = true
	ag, err := testNew(t, &cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = ag.closePersistence()
		ag.Close()
	}()
	ag.appendHistory(messages.Message{Role: messages.RoleUser, Content: "memory", CreatedAt: time.Unix(900, 0).UTC()})
	p := ag.persistenceHandle()
	if p == nil {
		t.Fatal("memory persistence missing")
	}
	got, err := archive.FromStore(p, ag.SessionID())
	if err != nil {
		t.Fatal(err)
	}
	if len(got.History) != 1 || got.History[0].ID == "" {
		t.Fatalf("memory projection = %+v", got.History)
	}
}

func TestPopulateMemoryResumePreservesSnapshotIdentityAndInbox(t *testing.T) {
	cfg := testPersistenceConfig(t)
	cfg.NoSessionPersistence = true
	p, err := openSessionPersistence(&cfg, "memory-seed", time.Unix(1000, 0).UTC())
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	created := time.Unix(1001, 0).UTC()
	pendingAt := time.Unix(1002, 0).UTC()
	snapshot := &archive.Snapshot{
		ID: "memory-seed", CreatedAt: created, UpdatedAt: pendingAt,
		Workspace: cfg.Workspace, Model: cfg.Model,
		History: []messages.Message{
			{ID: "user-stable", Role: messages.RoleUser, Content: "hello", CreatedAt: created.Add(time.Second)},
			{ID: "assistant-stable", Role: messages.RoleAssistant, Content: "world", CreatedAt: created.Add(2 * time.Second)},
		},
		Usage:         session.Usage{InputTokens: 9, OutputTokens: 4, TotalTokens: 13, CachedTokens: 2, TurnCount: 1},
		PendingInputs: []protocol.InputView{{ID: "pending-stable", Text: "queued", Strategy: protocol.InputSteer, State: "queued", CreatedAt: pendingAt}},
		ParentID:      "parent-session", BranchPoint: 1, BranchSummary: "already tried",
	}
	if err := p.populateMemoryResume(snapshot); err != nil {
		t.Fatal(err)
	}
	got, err := archive.FromStore(p, snapshot.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.History) != 2 || got.History[0].ID != "user-stable" || got.History[1].ID != "assistant-stable" {
		t.Fatalf("memory history identity = %+v", got.History)
	}
	if !got.History[0].CreatedAt.Equal(snapshot.History[0].CreatedAt) || !got.History[1].CreatedAt.Equal(snapshot.History[1].CreatedAt) {
		t.Fatalf("memory history timestamps = %+v", got.History)
	}
	if len(got.PendingInputs) != 1 || got.PendingInputs[0].ID != "pending-stable" || got.PendingInputs[0].Strategy != protocol.InputSteer || !got.PendingInputs[0].CreatedAt.Equal(pendingAt) {
		t.Fatalf("memory typed pending = %+v", got.PendingInputs)
	}
	if got.Usage != snapshot.Usage || got.ParentID != snapshot.ParentID || got.BranchPoint != snapshot.BranchPoint || got.BranchSummary != snapshot.BranchSummary {
		t.Fatalf("memory metadata = %+v", got)
	}
	if err := p.populateMemoryResume(snapshot); err != nil {
		t.Fatal(err)
	}
	again, err := archive.FromStore(p, snapshot.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, again) {
		t.Fatalf("memory seed was not idempotent:\nfirst=%+v\nagain=%+v", got, again)
	}
}

func TestResumeNoPersistenceRetainsProvidedHistoryAndPending(t *testing.T) {
	cfg := testPersistenceConfig(t)
	cfg.NoSessionPersistence = true
	created := time.Unix(1100, 0).UTC()
	snapshot := &archive.Snapshot{
		ID: "memory-resume-agent", CreatedAt: created, UpdatedAt: created.Add(time.Second),
		Workspace: cfg.Workspace, Model: cfg.Model,
		History:       []messages.Message{{ID: "resume-user", Role: messages.RoleUser, Content: "keep me", CreatedAt: created.Add(2 * time.Second)}},
		Usage:         session.Usage{InputTokens: 5, OutputTokens: 6, TotalTokens: 11, TurnCount: 1},
		PendingInputs: []protocol.InputView{{ID: "resume-pending", Text: "wait me", Strategy: protocol.InputFollowup, State: "queued", CreatedAt: created.Add(3 * time.Second)}},
	}
	ag, err := Resume(&cfg, snapshot)
	if err != nil {
		t.Fatal(err)
	}
	defer ag.Close()
	history := ag.History()
	if len(history) != 1 || history[0].ID != "resume-user" || history[0].Content != "keep me" {
		t.Fatalf("resumed memory history = %+v", history)
	}
	ag.mu.Lock()
	pending := append([]protocol.InputView(nil), ag.conversation.durable.PendingInputViews()...)
	ag.mu.Unlock()
	if len(pending) != 1 || pending[0].ID != "resume-pending" || pending[0].Strategy != protocol.InputFollowup {
		t.Fatalf("resumed memory typed pending = %+v", pending)
	}
	if got := sessionUsage(ag.Usage()); got != snapshot.Usage {
		t.Fatalf("resumed memory usage = %+v, want %+v", got, snapshot.Usage)
	}
}

type failingCommitStore struct{ session.Store }

func (s failingCommitStore) Commit(session.Cursor, session.Batch) (session.CommitResult, error) {
	return session.CommitResult{}, session.ErrPersistenceFailed
}

func TestAgentSaveStopsAfterDurableWriteFailure(t *testing.T) {
	cfg := testPersistenceConfig(t)
	ag, err := testNew(t, &cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = ag.closePersistence()
		ag.Close()
	}()
	p := ag.persistenceHandle()
	if p == nil {
		t.Fatal("persistence missing")
	}
	backend := journalBackend(t, p)
	backend.mu.Lock()
	underlying := backend.store
	backend.store = failingCommitStore{Store: underlying}
	backend.mu.Unlock()
	message := messages.Message{Role: messages.RoleAssistant, Content: "must not be confirmed", CreatedAt: time.Unix(950, 0).UTC()}
	if err := ag.appendHistory(message); !errors.Is(err, session.ErrPersistenceFailed) {
		t.Fatalf("appendHistory error = %v, want ErrPersistenceFailed", err)
	}
	if got := ag.History(); len(got) != 0 {
		t.Fatalf("failed append was published to history: %+v", got)
	}
	if err := ag.persistenceFailure(); !errors.Is(err, session.ErrPersistenceFailed) {
		t.Fatalf("persistence failure = %v", err)
	}
	receipt := ag.applySubmitInput(protocol.Command{
		ID:        "after-persistence-failure",
		SessionID: protocol.SessionID(ag.SessionID()),
		Type:      protocol.CommandSubmitInput,
		Input:     &protocol.SubmitInput{ID: "after-persistence-failure-input", Text: "must not run", Strategy: protocol.InputFollowup},
	})
	if !receipt.Rejected() || receipt.Error == nil {
		t.Fatalf("provider admission after persistence failure = %+v, want rejection", receipt)
	}
	if err := ag.appendHistory(messages.Message{Role: messages.RoleAssistant, Content: "must not persist"}); !errors.Is(err, session.ErrPersistenceFailed) {
		t.Fatalf("append after failure = %v, want poisoned writer", err)
	}
}

func TestListSessionsSkipsDamagedSessionAndReportsIt(t *testing.T) {
	cfg := testPersistenceConfig(t)
	good, err := openSessionPersistence(&cfg, "readable", time.Unix(100, 0).UTC())
	if err != nil {
		t.Fatal(err)
	}
	if err := good.Close(); err != nil {
		t.Fatal(err)
	}
	damaged := filepath.Join(cfg.SessionDir, "damaged")
	if err := os.MkdirAll(damaged, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(damaged, "events.v1.jsonl"), []byte("{not-json}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	sessions, issues, err := archive.List(cfg.SessionDir)
	if err != nil {
		t.Fatalf("one damaged session failed the whole listing: %v", err)
	}
	if len(sessions) != 1 || sessions[0].ID != "readable" {
		t.Fatalf("recoverable sessions = %+v", sessions)
	}
	if len(issues) != 1 || issues[0].ID != "damaged" || issues[0].Reason == "" {
		t.Fatalf("skipped sessions were not reported: %+v", issues)
	}
}

// Fault backends are injected before opening the writer. Tests can fail an I/O
// operation without accessing or replacing the writer's private live backend.
type journalTestBackend struct {
	mu    sync.Mutex
	store session.Store
	blobs journal.ArtifactAccess
}

var journalTestBackends sync.Map

func (b *journalTestBackend) options() journal.BackendOptions {
	return journal.BackendOptions{
		Store:     func(s session.Store) session.Store { b.store = s; return journalTestStore{b} },
		Artifacts: func(a journal.ArtifactAccess) journal.ArtifactAccess { b.blobs = a; return journalTestArtifacts{b} },
	}
}
func journalBackend(t testing.TB, p *sessionPersistence) *journalTestBackend {
	t.Helper()
	v, ok := journalTestBackends.Load(p)
	if !ok {
		t.Fatal("test fixture did not inject a journal backend")
	}
	return v.(*journalTestBackend)
}
func registerJournalBackend(t testing.TB, p *sessionPersistence, b *journalTestBackend) {
	journalTestBackends.Store(p, b)
	t.Cleanup(func() { journalTestBackends.Delete(p) })
}
func testNew(t testing.TB, cfg *config.Config) (*Agent, error) {
	if cfg.RuntimeRoot == "" {
		cfg.RuntimeRoot = t.TempDir() + "/runtime"
	}
	t.Helper()
	backend := &journalTestBackend{}
	a, err := newAgentWithOptions(cfg, nil, Options{journalBackend: backend.options()})
	if err == nil {
		registerJournalBackend(t, a.persistenceHandle(), backend)
	}
	return a, err
}
func testNewWithOptions(t testing.TB, cfg *config.Config, opts Options) (*Agent, error) {
	if cfg.RuntimeRoot == "" {
		cfg.RuntimeRoot = t.TempDir() + "/runtime"
	}
	t.Helper()
	b := &journalTestBackend{}
	opts.journalBackend = b.options()
	a, err := NewWithOptions(cfg, opts)
	if err == nil {
		registerJournalBackend(t, a.persistenceHandle(), b)
	}
	return a, err
}

type journalTestStore struct{ backend *journalTestBackend }

func (s journalTestStore) current() session.Store {
	s.backend.mu.Lock()
	defer s.backend.mu.Unlock()
	return s.backend.store
}
func (s journalTestStore) Commit(c session.Cursor, b session.Batch) (session.CommitResult, error) {
	return s.current().Commit(c, b)
}
func (s journalTestStore) Read(c session.Cursor) ([]session.Record, error) {
	return s.current().Read(c)
}
func (s journalTestStore) CurrentCursor() session.Cursor { return s.current().CurrentCursor() }
func (s journalTestStore) Close() error                  { return s.current().Close() }

type journalTestArtifacts struct{ backend *journalTestBackend }

func (s journalTestArtifacts) current() journal.ArtifactAccess {
	s.backend.mu.Lock()
	defer s.backend.mu.Unlock()
	return s.backend.blobs
}
func (s journalTestArtifacts) Read(r session.BlobRef, n int64) ([]byte, error) {
	return s.current().Read(r, n)
}
func (s journalTestArtifacts) ReadRange(r session.BlobRef, offset int64, n int) ([]byte, error) {
	return s.current().ReadRange(r, offset, n)
}
func (s journalTestArtifacts) PutContext(ctx context.Context, b []byte) (session.BlobRef, error) {
	return s.current().PutContext(ctx, b)
}
func (s journalTestArtifacts) PutReader(ctx context.Context, r io.Reader) (session.BlobRef, error) {
	return s.current().PutReader(ctx, r)
}

func TestExportSessionMarkdownPreservesProgramResults(t *testing.T) {
	var records []session.Record
	for i, status := range []string{"success", "denied", "unknown"} {
		callID := "child-" + status
		records = append(records, session.Record{Event: &session.ToolFinished{
			TurnID: "turn-1", StepID: "step-1", CallID: callID,
			ParentCallID: "parent-1", ChildIndex: i + 1, ResultTarget: "program", Status: status,
			Call:   &session.ToolCall{CallID: callID, ToolID: "Write"},
			Result: session.ToolResult{CallID: callID, Status: status, Text: "output-" + status},
		}})
	}
	snapshot, err := archive.FromRecords(records, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.History) != 0 {
		t.Fatal("program results unexpectedly entered model history")
	}
	output := archive.Markdown(snapshot)
	for _, want := range []string{"Code Mode execution log", "Parent: `parent-1`", "output-success", "output-denied", "output-unknown"} {
		if !strings.Contains(output, want) {
			t.Fatalf("export lost %q:\n%s", want, output)
		}
	}
}
