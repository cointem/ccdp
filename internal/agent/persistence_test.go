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
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ccdp/internal/config"
	"ccdp/internal/hooks"
	"ccdp/internal/llm"
	"ccdp/internal/messages"
	"ccdp/internal/permissions"
	"ccdp/internal/prompt"
	"ccdp/internal/protocol"
	"ccdp/internal/sandbox"
	"ccdp/internal/session"
	"ccdp/internal/session/archive"
	"ccdp/internal/session/journal"
	"ccdp/internal/tools"
	"ccdp/internal/workspace"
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
	if resumed.turn.busy || len(resumed.conversation.durable.PendingInputViews()) != 1 || len(resumed.inbox.inputs) != 2 {
		resumed.mu.Unlock()
		t.Fatalf("resumed runtime state busy=%v pending=%v seen=%d", resumed.turn.busy, resumed.conversation.durable.PendingInputViews(), len(resumed.inbox.inputs))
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

// formalToolFactProvider drives a real Submit/Run loop through two exclusive
// calls. The second response terminates the turn after the projected results
// have been returned to the provider.
type formalToolFactProvider struct {
	calls atomic.Int32
	args  string
}

func (p *formalToolFactProvider) Name() string { return "formal-tool-fact-provider" }

func (p *formalToolFactProvider) Stream(context.Context, llm.CompletionRequest, func(string)) (llm.StreamResult, error) {
	if p.calls.Add(1) > 1 {
		return llm.StreamResult{Text: "done", FinishReason: "stop"}, nil
	}
	firstArgs := p.args
	if firstArgs == "" {
		firstArgs = `{}`
	}
	return llm.StreamResult{FinishReason: "tool_calls", ToolCalls: []llm.ToolCall{
		{ID: "formal-first", Type: "function", Function: llm.Function{Name: "FormalAuditEffect", Arguments: llm.ArgumentsJSON(firstArgs)}},
		{ID: "formal-second", Type: "function", Function: llm.Function{Name: "FormalAuditEffect", Arguments: llm.ArgumentsJSON(`{}`)}},
	}}, nil
}

type formalAuditEffect struct {
	t     *testing.T
	a     *Agent
	count atomic.Int32
}

func (*formalAuditEffect) Name() string { return "FormalAuditEffect" }

func (*formalAuditEffect) Description() string { return "formal persistence fixture" }

func (*formalAuditEffect) Parameters() map[string]any { return map[string]any{"type": "object"} }

func (tool *formalAuditEffect) Execute(ctx *tools.Context, args map[string]any) (tools.Result, error) {
	ctx = ctx.WithArgs(args)
	text, err := func() (string, error) {
		count := tool.count.Add(1)
		records, err := tool.a.persistenceHandle().Read(session.Beginning)
		if err != nil {
			return "", err
		}
		starts, finishes := 0, 0
		for _, record := range records {
			switch record.Event.Type() {
			case session.EventTypeToolStarted:
				starts++
			case session.EventTypeToolFinished:
				finishes++
			}
		}
		if starts < int(count) {
			tool.t.Errorf("tool side effect ran before durable ToolStarted: starts=%d calls=%d", starts, count)
		}
		if count == 2 && finishes != 1 {
			tool.t.Errorf("second exclusive effect ran before first ToolFinished: finishes=%d", finishes)
		}
		return "formal effect outcome", nil
	}()
	return tools.Result{Text: text}, err
}

func TestFormalToolFactsGateRealLoop(t *testing.T) {
	for _, failure := range []session.EventType{"", session.EventTypeToolStarted, session.EventTypeToolFinished} {
		t.Run(string(failure), func(t *testing.T) {
			provider := &formalToolFactProvider{}
			a := newJournalRuntimeAgent(t, provider)
			fixture := &formalAuditEffect{t: t, a: a}
			a.services.registry.Register(fixture)
			if failure != "" {
				p := a.persistenceHandle()
				backend := journalBackend(t, p)
				backend.mu.Lock()
				backend.store = requestJournalFailEventStore{Store: backend.store, event: failure}
				backend.mu.Unlock()
			}
			submitJournalRuntimeInput(t, a)
			view := waitJournalRuntimeIdle(t, a)
			want := int32(2)
			if failure == session.EventTypeToolStarted {
				want = 0
			} else if failure == session.EventTypeToolFinished {
				want = 1
			}
			if got := fixture.count.Load(); got != want {
				t.Fatalf("effect calls=%d, want %d", got, want)
			}
			if failure != "" && view.LastTurn.Status != protocol.TurnFailed {
				t.Fatalf("persistence failure reported success: %+v", view.LastTurn)
			}
		})
	}
}

func TestFormalMalformedToolArgumentsHaveNoEffect(t *testing.T) {
	for _, raw := range []string{`null`, `[]`, `{"broken":`, `{} {}`, ` `, `{"bad":!}`} {
		t.Run(raw, func(t *testing.T) {
			provider := &formalToolFactProvider{args: raw}
			a := newJournalRuntimeAgent(t, provider)
			fixture := &formalAuditEffect{t: t, a: a}
			a.services.registry.Register(fixture)
			submitJournalRuntimeInput(t, a)
			view := waitJournalRuntimeIdle(t, a)
			if got := fixture.count.Load(); got != 0 {
				t.Fatalf("malformed provider call executed %d effects", got)
			}
			if view.LastTurn.Status != protocol.TurnSucceeded || provider.calls.Load() != 2 {
				t.Fatalf("malformed batch outcome = %+v, requests = %d", view.LastTurn, provider.calls.Load())
			}
		})
	}
}

func formalHookAgent(t *testing.T, provider llm.Provider, hook hooks.HookSpec) *Agent {
	t.Helper()
	cfg := isolatedTestConfig(t, "formal-hook-model")
	cfg.Hooks = hooks.Config{hooks.EventUserPromptSubmit: []hooks.HookSpec{hook}}
	models := llm.NewModelRegistry()
	models.Register(provider)
	models.Route(cfg.Model, provider.Name())
	a, err := testNewWithOptions(t, &cfg, Options{EffectiveConfigFrozen: true, ProviderRegistry: models})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.CloseContext(context.Background()) })
	return a
}

func TestFormalHookFactsGateAndRecordRealHook(t *testing.T) {
	provider := &formalCompletionProvider{}
	a := formalHookAgent(t, provider, hooks.HookSpec{Command: `printf '%s' '{}'`})
	submitJournalRuntimeInput(t, a)
	waitJournalRuntimeIdle(t, a)
	records, err := a.persistenceHandle().Read(session.Beginning)
	if err != nil {
		t.Fatal(err)
	}
	var started, finished int
	for _, record := range records {
		switch record.Event.Type() {
		case session.EventTypeHookStarted:
			started++
		case session.EventTypeHookFinished:
			finished++
		}
	}
	if started != 1 || finished != 1 {
		t.Fatalf("hook facts started=%d finished=%d, want one each", started, finished)
	}
}

func TestFormalHookStartFailureDoesNotRunExternalHook(t *testing.T) {
	sentinel := filepath.Join(t.TempDir(), "hook-must-not-run")
	provider := &formalCompletionProvider{}
	a := formalHookAgent(t, provider, hooks.HookSpec{Command: "touch " + sentinel})
	p := a.persistenceHandle()
	backend := journalBackend(t, p)
	backend.mu.Lock()
	backend.store = requestJournalFailEventStore{Store: backend.store, event: session.EventTypeHookStarted}
	backend.mu.Unlock()
	submitJournalRuntimeInput(t, a)
	view := waitJournalRuntimeIdle(t, a)
	if _, err := os.Stat(sentinel); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("hook ran after HookStarted failure: %v", err)
	}
	if provider.requestsCount() != 0 {
		t.Fatalf("provider ran after hook admission failure: %d", provider.requestsCount())
	}
	if view.LastTurn == nil || view.LastTurn.Status != protocol.TurnFailed {
		t.Fatalf("hook admission failure did not fail turn: %+v", view.LastTurn)
	}
}

type formalCompletionProvider struct {
	mu       sync.Mutex
	requests []llm.CompletionRequest
	fail     bool
}

func (p *formalCompletionProvider) Name() string { return "formal-completion-provider" }

func (p *formalCompletionProvider) Stream(_ context.Context, request llm.CompletionRequest, _ func(string)) (llm.StreamResult, error) {
	p.mu.Lock()
	p.requests = append(p.requests, request)
	p.mu.Unlock()
	if p.fail {
		return llm.StreamResult{}, errors.New("controlled compaction provider failure")
	}
	return llm.StreamResult{Text: "fresh response", FinishReason: "stop", PromptTokens: 7, CompletionTok: 3}, nil
}

func (p *formalCompletionProvider) requestsCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.requests)
}

func formalCompletionAgent(t *testing.T, provider *formalCompletionProvider) (*Agent, config.Config) {
	t.Helper()
	cfg := isolatedTestConfig(t, "formal-completion-model")
	cfg.MaxTurns = 3
	cfg.KeepAfterCompact = 4
	models := llm.NewModelRegistry()
	models.Register(provider)
	models.Route(cfg.Model, provider.Name())
	a, err := testNewWithOptions(t, &cfg, Options{EffectiveConfigFrozen: true, ProviderRegistry: models})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.CloseContext(context.Background()) })
	return a, cfg
}

func formalCompletionTurn(t *testing.T, a *Agent, id, text string, waitTimeout ...time.Duration) {
	t.Helper()
	timeout := 10 * time.Second
	if len(waitTimeout) > 0 {
		timeout = waitTimeout[0]
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	watch, err := a.Watch(ctx, protocol.Cursor{})
	if err != nil {
		t.Fatal(err)
	}
	defer watch.Close()
	receipt, err := a.Submit(ctx, protocol.NewSubmitInput(protocol.CommandID(id), protocol.SessionID(a.SessionID()), protocol.InputID(id), text, protocol.InputSteer))
	if err != nil || receipt.Rejected() {
		t.Fatalf("submit=%+v err=%v", receipt, err)
	}
	for {
		select {
		case _, ok := <-watch.Updates():
			if !ok {
				t.Fatal("watch closed before turn completion")
			}
			view, snapshotErr := a.Snapshot(ctx)
			if snapshotErr != nil {
				t.Fatal(snapshotErr)
			}
			if !view.Busy && view.LastTurn != nil {
				return
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
}

func TestFormalHistoricalImageIsFrozenAcrossTurns(t *testing.T) {
	provider := &formalCompletionProvider{}
	a, cfg := formalCompletionAgent(t, provider)
	imagePath := filepath.Join(cfg.Workspace, "formal.png")
	writeImage := func(c color.RGBA) {
		fixture := image.NewRGBA(image.Rect(0, 0, 1, 1))
		fixture.Set(0, 0, c)
		var encoded bytes.Buffer
		if err := png.Encode(&encoded, fixture); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(imagePath, encoded.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeImage(color.RGBA{R: 255, A: 255})
	formalCompletionTurn(t, a, "formal-image-first", "look ![formal](formal.png)")
	writeImage(color.RGBA{G: 255, A: 255})
	formalCompletionTurn(t, a, "formal-image-second", "continue without changing the earlier image")

	provider.mu.Lock()
	defer provider.mu.Unlock()
	if len(provider.requests) != 2 {
		t.Fatalf("provider requests=%d, want 2", len(provider.requests))
	}
	findUser := func(request llm.CompletionRequest) []byte {
		for _, message := range request.Messages {
			if message.Role == "user" {
				data, _ := json.Marshal(message.Content)
				return data
			}
		}
		t.Fatal("request has no user message")
		return nil
	}
	first, second := findUser(provider.requests[0]), findUser(provider.requests[1])
	if !bytes.Equal(first, second) {
		t.Fatalf("historical image changed across turns:\n%s\n%s", first, second)
	}
}

func TestFormalMissingFrozenImageBlobStopsProvider(t *testing.T) {
	provider := &formalCompletionProvider{}
	a, cfg := formalCompletionAgent(t, provider)
	imagePath := filepath.Join(cfg.Workspace, "missing-after-freeze.png")
	fixture := image.NewRGBA(image.Rect(0, 0, 1, 1))
	fixture.Set(0, 0, color.RGBA{R: 255, A: 255})
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, fixture); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(imagePath, encoded.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	formalCompletionTurn(t, a, "formal-image-missing-first", "capture ![formal](missing-after-freeze.png)")

	var hash string
	for _, message := range a.History() {
		if message.Role == messages.RoleUser && len(message.ImageAttachments) > 0 {
			hash = message.ImageAttachments[0].BlobHash
			break
		}
	}
	if hash == "" {
		t.Fatal("first turn did not persist a frozen image blob")
	}
	p := a.persistenceHandle()
	backend := journalBackend(t, p)
	backend.mu.Lock()
	backend.blobs = missingImageArtifacts{ArtifactAccess: backend.blobs, hash: hash}
	backend.mu.Unlock()

	formalCompletionTurn(t, a, "formal-image-missing-second", "continue after the image blob disappeared")
	if providerRequests := func() int {
		provider.mu.Lock()
		defer provider.mu.Unlock()
		return len(provider.requests)
	}(); providerRequests != 1 {
		t.Fatalf("provider requests after missing image=%d, want 1", providerRequests)
	}
	view, err := a.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if view.LastTurn == nil || view.LastTurn.Status != protocol.TurnFailed {
		t.Fatalf("missing image did not fail the turn: %+v", view.LastTurn)
	}
}

func TestFormalCompactFailureKeepsHistory(t *testing.T) {
	a, _ := formalCompletionAgent(t, &formalCompletionProvider{fail: true})
	for i := 0; i < 5; i++ {
		if err := a.appendHistory(messages.Message{Role: messages.RoleUser, Content: "old user", CreatedAt: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
		call := messages.ToolCall{ID: string(rune('a' + i)), Name: "Read", Arguments: map[string]any{"file_path": "old"}}
		if err := a.appendHistory(messages.AssistantWithTools("", []messages.ToolCall{call})); err != nil {
			t.Fatal(err)
		}
		if err := a.appendHistory(messages.NewToolResult(call, strings.Repeat("important-old-result-", 100), false)); err != nil {
			t.Fatal(err)
		}
	}
	before := a.History()
	a.compactContext(context.Background())
	if got := a.History(); !reflect.DeepEqual(got, before) {
		t.Fatalf("failed compaction modified confirmed history:\n got=%+v\nwant=%+v", got, before)
	}
}

func TestFormalSettingsFailureDoesNotPublish(t *testing.T) {
	for _, commandType := range []protocol.CommandType{protocol.CommandSetPermissionPolicy, protocol.CommandSetSandboxPolicy} {
		t.Run(string(commandType), func(t *testing.T) {
			a := newJournalRuntimeAgent(t, &formalCompletionProvider{})
			before, err := a.Snapshot(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			p := a.persistenceHandle()
			backend := journalBackend(t, p)
			backend.mu.Lock()
			backend.store = requestJournalFailEventStore{Store: backend.store, event: session.EventTypeSettingsChanged}
			backend.mu.Unlock()
			command := protocol.Command{ID: protocol.CommandID("formal-settings-failure"), SessionID: protocol.SessionID(a.SessionID()), Type: commandType}
			switch commandType {
			case protocol.CommandSetPermissionPolicy:
				command.PermissionPolicy = &protocol.SetPermissionPolicy{Policy: protocol.PermissionPolicy{Mode: "manual", AlwaysDeny: []string{"FormalAuditEffect"}}}
			case protocol.CommandSetSandboxPolicy:
				command.SandboxPolicy = &protocol.SetSandboxPolicy{Policy: protocol.SandboxPolicy{AdditionalDirectories: []string{t.TempDir()}}}
			}
			receipt, submitErr := a.Submit(context.Background(), command)
			if submitErr != nil {
				t.Fatal(submitErr)
			}
			if !receipt.Rejected() {
				t.Fatalf("failed settings commit acknowledged success: %+v", receipt)
			}
			after, err := a.Snapshot(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(before.Settings, after.Settings) {
				t.Fatalf("uncommitted settings became live:\n before=%+v\n after=%+v", before.Settings, after.Settings)
			}
		})
	}
}

func TestFormalOversizedInstructionsAreRetryableInputFailure(t *testing.T) {
	provider := &formalCompletionProvider{}
	a := newJournalRuntimeAgent(t, provider)
	cfg := a.configSnapshot()
	path := filepath.Join(cfg.Workspace, workspace.InstructionFile)
	if err := os.WriteFile(path, []byte(strings.Repeat("mandatory instruction ", 18000)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := workspace.LoadInstructionsChecked(cfg.Workspace, a.services.sandbox.ResolveRead); err == nil {
		t.Fatal("checked instruction reader accepted an oversized AGENTS.md")
	}
	formalCompletionTurn(t, a, "formal-oversized-input", "input with oversized instructions")
	if provider.requestsCount() != 0 {
		t.Fatalf("provider called with rejected instructions: %d", provider.requestsCount())
	}
	if err := a.persistenceFailure(); err != nil {
		t.Fatalf("input failure poisoned persistence: %v", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	formalCompletionTurn(t, a, "formal-oversized-input-retry", "retry after fixing instructions")
	if provider.requestsCount() != 1 {
		t.Fatalf("provider requests after retry=%d, want 1", provider.requestsCount())
	}
}

func waitFormalCommandReceipt(t *testing.T, a *Agent, id protocol.CommandID) protocol.Receipt {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		a.mu.Lock()
		entry, ok := a.inbox.commands[id]
		a.mu.Unlock()
		if ok && entry.hasReceipt && entry.receipt.Status != protocol.ReceiptScheduled {
			return entry.receipt
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("command did not reach a terminal receipt")
	return protocol.Receipt{}
}

// TestFormalCommandFactsPreventResumeRetry exercises the real command loop:
// admission is durable before the export worker starts, a terminal completion
// carries the bounded output artifact, and a crash window (the completion
// commit is rejected) is recovered as unknown rather than re-running the
// external write.  A command ID with a different body is rejected in either
// case because only its durable full-body digest is trusted on resume.
func TestFormalCommandFactsPreventResumeRetry(t *testing.T) {
	for _, unknown := range []bool{false, true} {
		t.Run(map[bool]string{false: "completed", true: "unknown"}[unknown], func(t *testing.T) {
			a := newJournalRuntimeAgent(t, &formalCompletionProvider{})
			cfg := a.configSnapshot()
			path := filepath.Join(cfg.Workspace, "formal-export.md")
			cmd := protocol.Command{ID: "formal-export-once", SessionID: protocol.SessionID(a.SessionID()), Type: protocol.CommandExport, Export: &protocol.ExportCommand{Path: path}}
			if unknown {
				p := a.persistenceHandle()
				backend := journalBackend(t, p)
				backend.mu.Lock()
				backend.store = requestJournalFailEventStore{Store: backend.store, event: session.EventTypeCommandCompleted}
				backend.mu.Unlock()
			}
			admitted, err := a.Submit(context.Background(), cmd)
			if err != nil || admitted.Rejected() || admitted.Status != protocol.ReceiptScheduled {
				t.Fatalf("command admission = %+v, err=%v", admitted, err)
			}
			terminal := waitFormalCommandReceipt(t, a, cmd.ID)
			if terminal.Rejected() != unknown {
				t.Fatalf("terminal receipt = %+v, unknown=%v", terminal, unknown)
			}
			if _, err := os.Stat(path); err != nil {
				t.Fatalf("export side effect: %v", err)
			}
			if !unknown {
				records, readErr := a.persistenceHandle().Read(session.Beginning)
				if readErr != nil {
					t.Fatal(readErr)
				}
				foundOutput := false
				for _, record := range records {
					if event, ok := record.Event.(*session.CommandCompleted); ok && event.CommandID == string(cmd.ID) {
						foundOutput = event.Output != nil
					}
				}
				if !foundOutput {
					t.Fatal("completed command has no durable output artifact")
				}
			}

			sessionID := a.SessionID()
			_ = a.CloseContext(context.Background())
			marker := "must not be overwritten by a resumed retry"
			if err := os.WriteFile(path, []byte(marker), 0o600); err != nil {
				t.Fatal(err)
			}
			snapshot, err := archive.Load(cfg.SessionDir, sessionID)
			if err != nil {
				t.Fatal(err)
			}
			resumed, err := Resume(&cfg, snapshot)
			if err != nil {
				t.Fatal(err)
			}
			defer resumed.Close()
			retry, err := resumed.Submit(context.Background(), cmd)
			if err != nil {
				t.Fatal(err)
			}
			if retry.Rejected() != unknown {
				t.Fatalf("resumed retry = %+v, unknown=%v", retry, unknown)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if string(data) != marker {
				t.Fatalf("same command ID repeated export after resume: %q", data)
			}
			different := cmd
			different.Export = &protocol.ExportCommand{Path: filepath.Join(cfg.Workspace, "formal-export-different.md")}
			conflict, err := resumed.Submit(context.Background(), different)
			if err != nil {
				t.Fatal(err)
			}
			if !conflict.Rejected() {
				t.Fatalf("different command body accepted after resume: %+v", conflict)
			}
			if _, err := os.Stat(different.Export.Path); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("different-body command had side effects: %v", err)
			}
		})
	}
}

type missingImageArtifacts struct {
	journal.ArtifactAccess
	hash string
}

func (s missingImageArtifacts) Read(ref session.BlobRef, maxBytes int64) ([]byte, error) {
	if ref.Hash == s.hash {
		return nil, ErrPreparedRequestBlobMissing
	}
	return s.ArtifactAccess.Read(ref, maxBytes)
}

func TestExtraReviewForkPreservesImageBlobs(t *testing.T) {
	cfg := testPersistenceConfig(t)
	a, err := testNewWithOptions(t, &cfg, Options{EffectiveConfigFrozen: true})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	img := inputPNG(t, 255)
	msg := messages.Message{Role: messages.RoleUser, Content: "inspect ![image](local.png)", ImagesFrozen: true, ImageAttachments: []messages.ImageAttachment{{Path: "local.png", MediaType: img.MediaType, Data: img.Data}}}
	if err = a.appendHistory(msg); err != nil {
		t.Fatal(err)
	}
	id, err := a.Fork(-1)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := archive.Load(cfg.SessionDir, id)
	if err != nil {
		t.Fatal(err)
	}
	artifacts := session.OpenArtifactStoreReadOnly(filepath.Join(cfg.SessionDir, id))
	found := false
	for _, m := range snapshot.History {
		for _, im := range m.ImageAttachments {
			found = true
			data, err := artifacts.Read(session.BlobRef{Hash: im.BlobHash, Size: im.BlobSize, MediaType: im.MediaType}, maxImageBytes)
			if err != nil || !bytes.Equal(data, img.Data) {
				t.Errorf("fork contains image ref without usable bytes: %v", err)
			}
		}
	}
	if !found {
		t.Fatal("fork dropped image metadata")
	}
}

func TestExtraReviewForkLongHistory(t *testing.T) {
	cfg := testPersistenceConfig(t)
	a, err := testNewWithOptions(t, &cfg, Options{EffectiveConfigFrozen: true})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	for i := 0; i < 130; i++ {
		if err := a.appendHistory(messages.Message{Role: messages.RoleUser, Content: fmt.Sprintf("request %d", i)}, messages.Message{Role: messages.RoleAssistant, Content: fmt.Sprintf("answer %d", i)}); err != nil {
			t.Fatalf("source history %d: %v", i, err)
		}
	}
	if _, err := a.Fork(-1); err != nil {
		t.Errorf("cannot fork ordinary 260-message conversation: %v", err)
	}
}

func TestExtraReviewChildForkBlobs(t *testing.T) {
	p := &childRuntimeTestProvider{name: "fork-image-provider", stream: func(context.Context, llm.CompletionRequest, func(string)) (llm.StreamResult, error) {
		return llm.StreamResult{Text: "done", FinishReason: "stop"}, nil
	}}
	a, _ := newChildRuntimeTestAgent(t, p)
	img := inputPNG(t, 255)
	if err := a.appendHistory(messages.Message{Role: messages.RoleUser, Content: "inspect ![image](local.png)", ImagesFrozen: true, ImageAttachments: []messages.ImageAttachment{{Path: "local.png", MediaType: img.MediaType, Data: img.Data}}}); err != nil {
		t.Fatal(err)
	}
	r, err := a.services.supervisor.Launch(testParent(a), context.Background(), childTask{Description: "inspect inherited screenshot", ContextMode: "fork"}, childPurposeTask, "images")
	if err != nil {
		t.Fatal(err)
	}
	<-r.Done
	r.Mu.Lock()
	defer r.Mu.Unlock()
	if r.Err != nil {
		t.Errorf("forked child cannot read parent's images: %v", r.Err)
	}
}

func TestExtraReviewChildForkLongHistory(t *testing.T) {
	p := &childRuntimeTestProvider{name: "fork-long-provider", stream: func(context.Context, llm.CompletionRequest, func(string)) (llm.StreamResult, error) {
		return llm.StreamResult{Text: "done", FinishReason: "stop"}, nil
	}}
	a, _ := newChildRuntimeTestAgent(t, p)
	for i := 0; i < 130; i++ {
		if err := a.appendHistory(messages.Message{Role: messages.RoleUser, Content: fmt.Sprintf("request %d", i)}, messages.Message{Role: messages.RoleAssistant, Content: fmt.Sprintf("answer %d", i)}); err != nil {
			t.Fatal(err)
		}
	}
	r, err := a.services.supervisor.Launch(testParent(a), context.Background(), childTask{Description: "inspect inherited conversation", ContextMode: "fork"}, childPurposeTask, "long")
	if err != nil {
		t.Fatal(err)
	}
	<-r.Done
	r.Mu.Lock()
	defer r.Mu.Unlock()
	if r.Err != nil {
		t.Errorf("forked child cannot load long history: %v", r.Err)
	}
}

func TestReviewManualCheckpointAttributesLaterRecordedWrites(t *testing.T) {
	a, root := codingFixture(t)
	ctx := context.Background()
	p1, err := a.captureRecoveryPoint(ctx, "manual-1", "first")
	if err != nil {
		t.Fatal(err)
	}
	mutate := func(name, value string) {
		t.Helper()
		path := filepath.Join(root, name)
		finish, err := a.recordCodingWrite(path)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(path, []byte(value), 0644); err != nil {
			t.Fatal(err)
		}
		if err = finish(); err != nil {
			t.Fatal(err)
		}
	}
	mutate("chosen.txt", "first known change\n")
	if _, err = a.captureRecoveryPoint(ctx, "manual-2", "second"); err != nil {
		t.Fatal(err)
	}
	mutate("staged.txt", "second known change\n")
	if _, err = a.captureRecoveryPoint(ctx, "manual-3", "third"); err != nil {
		t.Fatal(err)
	}
	mutate("chosen.txt", "third known change\n")
	current, err := a.captureCoding(ctx)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := a.inverseMutationPlan(p1, current, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, edit := range plan.Edits {
		if edit.Conflict != "" {
			t.Errorf("fully recorded edit is marked uncertain: %s: %s", edit.Path, edit.Conflict)
		}
	}
	if len(plan.Edits) != 2 {
		t.Fatalf("restore edits: %+v", plan.Edits)
	}
	if _, err := a.codingStore().Apply(ctx, plan, a.services.sandbox.Snapshot()); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"chosen.txt", "staged.txt"} {
		data, err := os.ReadFile(filepath.Join(root, path))
		if err != nil || string(data) != "base\n" {
			t.Fatalf("restore %s: %q %v", path, data, err)
		}
	}
}

func TestReviewRound3ChildInteractionWakesParent(t *testing.T) {
	root := newRuntimeAgent(t)
	child := newRuntimeAgent(t)
	child.mu.Lock()
	child.decisions.pendingQuestion = &protocol.QuestionRequest{ID: "question1", Questions: clarificationQuestions()}
	child.mu.Unlock()
	s := root.services.supervisor
	r := &managedRun{Agent: testChildHandle(child), Parent: testParent(root), Fact: session.ChildRunRecorded{Child: protocol.ChildSession{
		SessionID: protocol.SessionID(child.conversation.sessionID), ParentSessionID: protocol.SessionID(root.conversation.sessionID), Purpose: childPurposeTask,
		Run: protocol.RunView{ID: "run1", Status: "running", WaitPolicy: "notify"},
	}}}
	s.Directory().Restore(r.Fact.Child, r, true)
	defer func() {
		s.Directory().Forget(protocol.SessionID(child.conversation.sessionID))
	}()
	rows, err := s.ListChildren(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("wrong child fixture: %+v", rows)
	}
	if rows[0].Run.Status == "running" {
		t.Errorf("child blocked on %s still advertised as running", "question")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	got, err := root.waitAgentEvent(ctx)
	if err != nil || got != "attention" {
		t.Errorf("parent did not learn child %s needs input: got=%q err=%v", "question", got, err)
	}
}

func TestHistoryInitializationByteLimitAndFailurePublication(t *testing.T) {
	cfg := testPersistenceConfig(t)
	a, err := testNewWithOptions(t, &cfg, Options{EffectiveConfigFrozen: true})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	// Each message fits a normal turn transaction; their combined initializer exceeds 8 MiB.
	for i := 0; i < 3; i++ {
		if err := a.appendHistory(messages.Message{Role: messages.RoleUser, Content: strings.Repeat("x", 3<<20)}); err != nil {
			t.Fatal(err)
		}
	}
	id, err := a.Fork(-1)
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := archive.Load(cfg.SessionDir, id)
	if err != nil || len(loaded.History) < 3 {
		t.Fatalf("byte-batched fork: %v", err)
	}
	before, err := session.ListSessions(cfg.SessionDir)
	if err != nil {
		t.Fatal(err)
	}
	// Bypass ordinary turn admission to exercise rejection of a single oversized message.
	a.mu.Lock()
	a.conversation.durable.History = []messages.Message{{Role: messages.RoleUser, Content: strings.Repeat("x", 9<<20)}}
	a.mu.Unlock()
	if _, err := a.Fork(-1); err == nil {
		t.Fatal("oversized history message accepted")
	}
	after, err := session.ListSessions(cfg.SessionDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != len(before) {
		t.Fatalf("failed initialization published a session: before=%d after=%d", len(before), len(after))
	}
	entries, _ := os.ReadDir(cfg.SessionDir)
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".history-init-") {
			t.Fatal("staging directory leaked")
		}
	}
}

func TestForkChildResourcesUsePublishedSession(t *testing.T) {
	p := &childRuntimeTestProvider{name: "published-fork-provider", stream: func(context.Context, llm.CompletionRequest, func(string)) (llm.StreamResult, error) {
		return llm.StreamResult{Text: "done", FinishReason: "stop"}, nil
	}}
	parent, _ := newChildRuntimeTestAgent(t, p)
	cfg, opts, err := childOptionsFromParent(parent, childPurposeTask)
	if err != nil {
		t.Fatal(err)
	}
	cfg.SessionID = newSessionID()
	child, err := newForkAgent(&cfg, opts, parent.persistenceHandle(), []messages.Message{{Role: messages.RoleUser, Content: "copied context"}})
	if err != nil {
		t.Fatal(err)
	}
	defer child.Close()
	target := filepath.Join(cfg.SessionDir, cfg.SessionID)
	if child.services.baseCfg.SessionDir != cfg.SessionDir || child.services.resources.SessionDir() != target {
		t.Fatalf("runtime retains staging paths: base=%s resources=%s", child.services.baseCfg.SessionDir, child.services.resources.SessionDir())
	}
	output, failed := executeTestTool(t, child, messages.ToolCall{ID: "write-published", Name: "Write", Arguments: map[string]any{"file_path": "published.txt", "content": "published state"}})
	if failed {
		t.Fatalf("write after publication: %s", output)
	}
	if data, err := os.ReadFile(filepath.Join(cfg.Workspace, "published.txt")); err != nil || string(data) != "published state" {
		t.Fatalf("write: %s %v", data, err)
	}
	blobStore, err := child.persistenceHandle().RequestArtifacts()
	if err != nil {
		t.Fatal(err)
	}
	ref, err := blobStore.PutContext(context.Background(), []byte("saved tool output"))
	if err != nil {
		t.Fatal(err)
	}
	artifacts := session.OpenArtifactStoreReadOnly(target)
	if _, err := artifacts.Read(ref, 100); err != nil {
		t.Fatal(err)
	}
	submitChildRuntimeTestInput(t, child, "published-first", "continue")
	waitChildRuntimeTestIdle(t, child)
	submitChildRuntimeTestInput(t, child, "published-second", "continue again")
	deadline := time.Now().Add(8 * time.Second)
	for {
		view, err := child.Snapshot(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if !view.Busy && view.Usage.TurnCount >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("continuation did not finish")
		}
		time.Sleep(time.Millisecond)
	}
	entries, _ := os.ReadDir(cfg.SessionDir)
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".history-init-") {
			t.Fatal("runtime recreated staging directory")
		}
	}
}

func TestCancelledHistoryInitializationDoesNotPublish(t *testing.T) {
	cfg := testPersistenceConfig(t)
	cfg.SessionID = newSessionID()
	ctx, cancel := context.WithCancel(context.Background())
	staged, publish, cleanup, err := stageHistorySession(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	p, err := openSessionPersistence(&staged, cfg.SessionID, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	cancel()
	if err := p.InitializeHistory(ctx, []messages.Message{{Role: messages.RoleUser, Content: "cancelled"}}, "fork"); err != context.Canceled {
		t.Fatalf("initialize: %v", err)
	}
	if err := publish(); err != context.Canceled {
		t.Fatalf("publish: %v", err)
	}
	if _, err := os.Stat(filepath.Join(cfg.SessionDir, cfg.SessionID)); !os.IsNotExist(err) {
		t.Fatalf("cancelled session became visible: %v", err)
	}
}

func sessionRepairAgent(t *testing.T, memory bool) (*Agent, config.Config) {
	t.Helper()
	cfg := testPersistenceConfig(t)
	cfg.NoSessionPersistence = memory
	cfg.EnableGuardian, cfg.EnableProjectMemory = config.BoolPtr(false), false
	cfg.MCPServers = nil
	a, err := testNewWithOptions(t, &cfg, Options{EffectiveConfigFrozen: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	return a, cfg
}

func sessionRepairSeed(t *testing.T, a *Agent, history []messages.Message) {
	t.Helper()
	if err := a.persistenceHandle().InitializeHistory(context.Background(), history, "repair-seed"); err != nil {
		t.Fatal(err)
	}
	a.mu.Lock()
	a.conversation.durable.History = messages.Clone(history)
	a.mu.Unlock()
}

func sessionRepairHistory(n int) []messages.Message {
	history := make([]messages.Message, n)
	for i := range history {
		history[i] = messages.Message{ID: fmt.Sprintf("repair-message-%d", i), Role: messages.RoleAssistant,
			Content: fmt.Sprintf("answer %d", i), CreatedAt: time.Unix(int64(i+1), 0).UTC()}
	}
	return history
}

func TestSessionRepairLongHistoryRestoreAndRemove(t *testing.T) {
	a, root := codingFixture(t)
	want := sessionRepairHistory(300)
	sessionRepairSeed(t, a, want)
	point, err := a.captureRecoveryPoint(context.Background(), "repair-checkpoint", "long conversation")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.appendHistory(messages.Message{ID: "repair-later", Role: messages.RoleAssistant, Content: "later answer"}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "chosen.txt")
	finish, err := a.beforeCodingWrite(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("changed\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := finish(); err != nil {
		t.Fatal(err)
	}
	out, err := a.runRestore(context.Background(), protocol.Command{ID: "repair-prepare", Workflow: &protocol.WorkflowCommand{Action: "prepare", ID: point.ID, Mode: "both"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.runRestore(context.Background(), protocol.Command{ID: "repair-apply", Workflow: &protocol.WorkflowCommand{Action: "apply", ID: deliveryID(t, out)}}); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "base\n" {
		t.Fatalf("restore files: %q, %v", got, err)
	}
	assertHistory := func() {
		t.Helper()
		if got := a.History(); !reflect.DeepEqual(got, want) {
			t.Fatalf("live history differs: got %d messages, want %d", len(got), len(want))
		}
		loaded, err := archive.Load(a.services.cfg.SessionDir, a.SessionID())
		if err != nil || !reflect.DeepEqual(loaded.History, want) {
			t.Fatalf("replay history differs: %v", err)
		}
		view, err := a.Snapshot(context.Background())
		if err != nil || len(view.Transcript) == 0 || view.Transcript[len(view.Transcript)-1].ID != want[len(want)-1].ID {
			t.Fatalf("transcript did not follow replacement: %v", err)
		}
	}
	assertHistory()
	if err := a.appendHistory(messages.Message{ID: "repair-remove", Role: messages.RoleAssistant, Content: "remove this answer"}); err != nil {
		t.Fatal(err)
	}
	if err := a.rewindMessagesCommand(protocol.Command{ID: "repair-rewind-command", SessionID: protocol.SessionID(a.SessionID()), Type: protocol.CommandRewindConversation, Rewind: &protocol.RewindConversation{Count: len(want)}}); err != nil {
		t.Fatal(err)
	}
	assertHistory()
}

func TestSessionRepairOversizedRestoreLeavesFilesUntouched(t *testing.T) {
	a, root := codingFixture(t)
	history := sessionRepairHistory(2)
	for i := range history {
		history[i].Content = strings.Repeat("x", int(session.DefaultMaxTransactionBytes/2))
	}
	sessionRepairSeed(t, a, history)
	point, err := a.captureRecoveryPoint(context.Background(), "repair-oversized", "oversized checkpoint history")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.clearHistoryCommand(protocol.Command{ID: "repair-clear", SessionID: protocol.SessionID(a.SessionID()), Type: protocol.CommandClearConversation}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "chosen.txt")
	finish, err := a.beforeCodingWrite(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("keep these newer bytes\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := finish(); err != nil {
		t.Fatal(err)
	}
	out, err := a.runRestore(context.Background(), protocol.Command{ID: "repair-oversized-prepare", Workflow: &protocol.WorkflowCommand{Action: "prepare", ID: point.ID, Mode: "both"}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = a.runRestore(context.Background(), protocol.Command{ID: "repair-oversized-apply", Workflow: &protocol.WorkflowCommand{Action: "apply", ID: deliveryID(t, out)}})
	if !errors.Is(err, session.ErrTooLarge) {
		t.Fatalf("oversized replacement should fail admission: %v", err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "keep these newer bytes\n" {
		t.Fatalf("failed admission modified files: %q, %v", got, err)
	}
	if len(a.History()) != 0 {
		t.Fatal("failed admission published replacement history")
	}
}

func TestSessionRepairReplacementPreflightUsesRealTransactionSize(t *testing.T) {
	a, _ := sessionRepairAgent(t, true)
	if err := a.appendHistory(messages.Message{ID: "repair-before-limit", Role: messages.RoleAssistant, Content: "old context"}); err != nil {
		t.Fatal(err)
	}
	history := sessionRepairHistory(2)
	for i := range history {
		history[i].Content = strings.Repeat("x", int(session.DefaultMaxTransactionBytes/2))
	}
	p := a.persistenceHandle()
	const turn = "repair-limit-turn"
	err := p.ValidateHistoryReplacement(history, turn)
	if !errors.Is(err, session.ErrTooLarge) {
		t.Fatalf("expected sizing probe to exceed transaction limit: %v", err)
	}
	// Size the replacement exactly to the admission boundary. The same event
	// and transaction envelope must then fit when the real writer commits it.
	message := err.Error()
	start := strings.Index(message, "transaction is ")
	var size, limit int64
	if start < 0 {
		t.Fatal(err)
	}
	if _, err := fmt.Sscanf(message[start:], "transaction is %d bytes, limit %d", &size, &limit); err != nil {
		t.Fatal(err)
	}
	history[1].Content = history[1].Content[:len(history[1].Content)-int(size-limit)]
	if err := p.ValidateHistoryReplacement(history, turn); err != nil {
		t.Fatalf("sized replacement did not pass admission: %v", err)
	}
	if err := p.PersistHistoryMessages(history, turn); err != nil {
		t.Fatalf("admitted replacement failed its real commit: %v", err)
	}
}

func sessionRepairAssertImage(t *testing.T, a *Agent, message messages.Message, image []byte) {
	t.Helper()
	if !message.ImagesFrozen || len(message.ImageAttachments) != 1 {
		t.Fatalf("image metadata lost: frozen=%v attachments=%d", message.ImagesFrozen, len(message.ImageAttachments))
	}
	got, err := a.frozenImageBytes(message.ImageAttachments[0])
	if err != nil || !bytes.Equal(got, image) {
		t.Fatalf("frozen image bytes changed: %v", err)
	}
	parts, _, found, err := prompt.ImageLoader(a.frozenImageBytes).Parts(message, prompt.MaxAttachmentBytes)
	if err != nil || !found {
		t.Fatalf("cannot construct provider image: %v", err)
	}
	want := "data:image/png;base64," + base64.StdEncoding.EncodeToString(image)
	for _, part := range parts {
		if part.ImageURL != nil && part.ImageURL.URL == want {
			return
		}
	}
	t.Fatal("provider content omitted exact frozen image bytes")
}

func TestSessionRepairDiskToMemoryPreservesHistoryAndPendingImages(t *testing.T) {
	a, cfg := sessionRepairAgent(t, false)
	historical, pending := inputPNG(t, 12), inputPNG(t, 34)
	message := messages.Message{ID: "repair-historical-image", Role: messages.RoleUser, Content: "historical ![image](deleted.png)",
		ImagesFrozen: true, ImageAttachments: []messages.ImageAttachment{{Path: "deleted.png", MediaType: historical.MediaType, Data: historical.Data}}}
	if err := a.appendHistory(message); err != nil {
		t.Fatal(err)
	}
	cmd := protocol.NewSubmitInput("repair-pending-command", protocol.SessionID(a.SessionID()), "repair-pending-image", "pending image", protocol.InputFollowup)
	cmd.Input.Images = []protocol.InputImage{pending}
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
	id := a.SessionID()
	if err := a.CloseContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	snapshot, err := archive.Load(cfg.SessionDir, id)
	if err != nil {
		t.Fatal(err)
	}
	cfg.NoSessionPersistence = true
	resumed, err := Resume(&cfg, snapshot)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(resumed.Close)
	// The imported session owns its blob bytes; neither source log nor original
	// attachment paths remain available for subsequent provider construction.
	if err := os.RemoveAll(filepath.Join(cfg.SessionDir, id)); err != nil {
		t.Fatal(err)
	}
	history := resumed.History()
	if len(history) != 1 || history[0].ID != message.ID {
		t.Fatal("historical message identity lost")
	}
	sessionRepairAssertImage(t, resumed, history[0], historical.Data)
	input, ok, err := resumed.claimPendingInputAndAppend("turn-repair", protocol.InputFollowup)
	if err != nil || !ok || input.ID != "repair-pending-image" {
		t.Fatalf("pending input identity lost: %+v, %v", input, err)
	}
	history = resumed.History()
	sessionRepairAssertImage(t, resumed, history[len(history)-1], pending.Data)
}

func TestSessionRepairSyntheticMemoryResumePreservesImages(t *testing.T) {
	cfg := testPersistenceConfig(t)
	cfg.NoSessionPersistence = true
	historical, pending := inputPNG(t, 56), inputPNG(t, 78)
	snapshot := &archive.Snapshot{ID: "repair-synthetic", Workspace: cfg.Workspace, Model: cfg.Model,
		History: []messages.Message{{ID: "repair-synthetic-history", Role: messages.RoleUser, Content: "history ![image](history.png)", ImagesFrozen: true,
			ImageAttachments: []messages.ImageAttachment{{MediaType: historical.MediaType, Data: historical.Data}}}},
		PendingInputs:      []protocol.InputView{{ID: "repair-synthetic-pending", Text: "pending ![image](pending.png)", Strategy: protocol.InputFollowup}},
		PendingAttachments: map[string][]messages.ImageAttachment{"repair-synthetic-pending": {{MediaType: pending.MediaType, Data: pending.Data}}}}
	a, err := Resume(&cfg, snapshot)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	sessionRepairAssertImage(t, a, a.History()[0], historical.Data)
	_, ok, err := a.claimPendingInputAndAppend("turn-repair-synthetic", protocol.InputFollowup)
	if err != nil || !ok {
		t.Fatalf("cannot deliver synthetic pending image: %v", err)
	}
	history := a.History()
	sessionRepairAssertImage(t, a, history[len(history)-1], pending.Data)
}

func TestSessionRepairMemoryForkSurvivesSourceCloseAndSessionSwitch(t *testing.T) {
	a, cfg := sessionRepairAgent(t, true)
	image := inputPNG(t, 90)
	if err := a.appendHistory(messages.Message{ID: "repair-fork-image", Role: messages.RoleUser, Content: "fork ![image](fork.png)", ImagesFrozen: true,
		ImageAttachments: []messages.ImageAttachment{{MediaType: image.MediaType, Data: image.Data}}}); err != nil {
		t.Fatal(err)
	}
	sourceID := a.SessionID()
	forkID, err := a.Fork(-1)
	if err != nil {
		t.Fatal(err)
	}
	fork, err := a.OpenSession(forkID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(fork.Close)
	if err := a.CloseContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	sessionRepairAssertImage(t, fork, fork.History()[0], image.Data)
	if err := fork.appendHistory(messages.Message{ID: "repair-fork-answer", Role: messages.RoleAssistant, Content: "fork answer"}); err != nil {
		t.Fatal(err)
	}
	original, err := fork.OpenSession(sourceID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(original.Close)
	if err := fork.CloseContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	if original.SessionID() != sourceID || len(original.History()) != 1 {
		t.Fatal("opening original session merged fork history")
	}
	again, err := original.OpenSession(forkID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(again.Close)
	if got := again.History(); len(got) != 2 || got[1].ID != "repair-fork-answer" {
		t.Fatal("switching back lost fork's later history")
	}
	sessionRepairAssertImage(t, again, again.History()[0], image.Data)
	if _, err := os.Stat(cfg.SessionDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("memory session operations touched disk: %v", err)
	}
}

func TestSessionRepairReplacementOutputRemainsAddressable(t *testing.T) {
	a, _ := sessionRepairAgent(t, false)
	if err := a.appendHistory(messages.Message{ID: "repair-old", Role: messages.RoleAssistant, Content: "old context"}); err != nil {
		t.Fatal(err)
	}
	text := strings.Repeat("replacement summary\n", 16000)
	candidate := []messages.Message{{ID: "repair-replacement", Role: messages.RoleAssistant, Content: text}}
	if err := a.persistenceHandle().PersistHistoryMessages(candidate, "turn-repair-replacement"); err != nil {
		t.Fatal(err)
	}
	page, err := a.Sessions().ReadTranscript(context.Background(), protocol.SessionID(a.SessionID()), 0, 64)
	if err != nil || len(page.Items) == 0 || page.Items[len(page.Items)-1].ID != candidate[0].ID {
		t.Fatalf("replacement transcript item missing: %v", err)
	}
	item := page.Items[len(page.Items)-1]
	output, err := a.Sessions().ReadOutput(context.Background(), protocol.SessionID(a.SessionID()), item.ID, 0, 65536)
	if err != nil || output.Text != text[:65536] || !output.More {
		t.Fatalf("replacement transcript item cannot read full output: %v", err)
	}
}

func TestSessionRepairReplacementDiscardsOldToolRecovery(t *testing.T) {
	a, _ := sessionRepairAgent(t, false)
	call := messages.ToolCall{ID: "repair-uncertain-call", Name: "Read", Arguments: map[string]any{"file_path": "x"}}
	if err := a.appendHistory(messages.AssistantWithTools("old tool round", []messages.ToolCall{call})); err != nil {
		t.Fatal(err)
	}
	if _, err := a.persistenceHandle().CommitEvents("repair-uncertain-start", session.ToolStarted{TurnID: "turn-0", Call: session.ToolCall{CallID: call.ID, ToolID: call.Name, Arguments: []byte(`{"file_path":"x"}`)}, Fingerprint: "repair-fingerprint"}); err != nil {
		t.Fatal(err)
	}
	if err := a.clearHistoryCommand(protocol.Command{ID: "repair-discard-tools", SessionID: protocol.SessionID(a.SessionID()), Type: protocol.CommandClearConversation}); err != nil {
		t.Fatal(err)
	}
	snapshot, err := archive.Load(a.services.cfg.SessionDir, a.SessionID())
	if err != nil || len(snapshot.History) != 0 {
		t.Fatalf("discarded tool round reappeared after reset: history=%+v, %v", snapshot.History, err)
	}
}

func TestNewSessionIDUniqueConcurrent(t *testing.T) {
	const (
		workers   = 32
		perWorker = 512
	)
	ids := make(chan string, workers*perWorker)
	var wg sync.WaitGroup
	for worker := 0; worker < workers; worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				ids <- newSessionID()
			}
		}()
	}
	wg.Wait()
	close(ids)

	seen := make(map[string]struct{}, workers*perWorker)
	for id := range ids {
		if err := archive.ValidateID(id); err != nil {
			t.Fatalf("generated invalid session id %q: %v", id, err)
		}
		if _, exists := seen[id]; exists {
			t.Fatalf("generated duplicate session id %q", id)
		}
		seen[id] = struct{}{}
	}
	if len(seen) != workers*perWorker {
		t.Fatalf("generated %d unique ids, want %d", len(seen), workers*perWorker)
	}
}

type sessionIDTestProvider struct{}

func (sessionIDTestProvider) Name() string { return "session-id-test-provider" }

func (sessionIDTestProvider) Stream(_ context.Context, _ llm.CompletionRequest, _ func(string)) (llm.StreamResult, error) {
	return llm.StreamResult{Text: "ok"}, nil
}

func TestNewConcurrentAgentsHaveUniqueSessionIDs(t *testing.T) {
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	cfg.SessionDir = filepath.Join(cfg.Workspace, "sessions")
	cfg.Model = "session-id-test-model"
	cfg.BaseURL = "http://127.0.0.1:1/unreachable"
	cfg.NoSessionPersistence = true
	cfg.EnableGuardian = config.BoolPtr(false)
	cfg.EnableProjectMemory = false
	models := llm.NewModelRegistry()
	provider := sessionIDTestProvider{}
	models.Register(provider)
	models.Route(cfg.Model, provider.Name())

	const workers = 32
	ids := make(chan string, workers)
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a, err := testNewWithOptions(t, &cfg, Options{
				EffectiveConfigFrozen: true,
				ProviderRegistry:      models,
			})
			if err != nil {
				errs <- err
				return
			}
			ids <- a.SessionID()
			a.Close()
		}()
	}
	wg.Wait()
	close(ids)
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	seen := make(map[string]struct{}, workers)
	for id := range ids {
		if _, exists := seen[id]; exists {
			t.Fatalf("concurrent agents shared session id %q", id)
		}
		seen[id] = struct{}{}
	}
	if len(seen) != workers {
		t.Fatalf("constructed %d agents, got %d unique session ids", workers, len(seen))
	}
}

func TestSessionDataIsReadableAndWriteProtected(t *testing.T) {
	for _, nested := range []bool{false, true} {
		for _, rebuild := range []bool{false, true} {
			t.Run(fmt.Sprintf("nested=%v/rebuild=%v", nested, rebuild), func(t *testing.T) {
				workspace := t.TempDir()
				sessions := filepath.Join(t.TempDir(), "sessions")
				if nested {
					sessions = filepath.Join(workspace, ".ccdp", "sessions")
				}
				cfg := &config.Config{Workspace: workspace, SessionDir: sessions}
				makePolicy := func() *sandbox.Sandbox {
					if rebuild {
						return buildSandbox(cfg, workspace)
					}
					return cfg.Sandbox()
				}
				path := filepath.Join(sessions, "other-session", "outputs", "web.txt")
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte("saved output\n"), 0600); err != nil {
					t.Fatal(err)
				}
				sb := makePolicy()
				r := tools.NewResources("current", filepath.Join(sessions, "current"), t.TempDir()+"/runtime")
				defer r.Close()
				ctx := r.Context(nil, workspace, sb)
				ctx.Args = map[string]any{"file_path": path}
				if out, err := executeToolText(tools.NewReadTool(), ctx); err != nil || !strings.Contains(out, "saved output") {
					t.Fatalf("session data should be readable: out=%q err=%v", out, err)
				}
				ctx.Args = map[string]any{"file_path": path, "content": "changed"}
				if _, err := executeToolText(tools.NewWriteTool(), ctx); err == nil {
					t.Fatal("session state became writable")
				}
				cfg.DisallowedDirectories = []string{sessions}
				ctx = r.Context(nil, workspace, makePolicy())
				ctx.Args = map[string]any{"file_path": path}
				if _, err := executeToolText(tools.NewReadTool(), ctx); err == nil {
					t.Fatal("explicit user denial was ignored")
				}
			})
		}
	}
}

func TestWebFetchContinuationReadableAfterSessionResume(t *testing.T) {
	body := strings.Repeat("preview 中文 ", 1000) + "\nlast line\n"
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		fmt.Fprint(w, body)
	}))
	defer proxy.Close()
	a, cfg := sessionRepairAgent(t, false)
	a.services.cfg.NetworkProxy = proxy.URL
	a.services.sandbox.NetworkProxy = proxy.URL
	a.services.perms.SetMode(permissions.ModeAuto)
	a.services.registry.Register(tools.NewWebFetchTool())
	call := messages.ToolCall{ID: "web-full-output", Name: "WebFetch", Arguments: map[string]any{"url": "http://public.invalid/article", "max_chars": 256}}
	if err := a.appendHistory(messages.AssistantWithTools("fetch", []messages.ToolCall{call})); err != nil {
		t.Fatal(err)
	}
	result := a.executeToolResultWithJournal(call, toolJournalContextForStep(testToolStep(t, a)))
	if result.IsError || !result.DisplayTruncated || result.OutputID == "" || !strings.Contains(result.Output, "ReadOutput output_id=") {
		t.Fatalf("missing shared continuation: %+v", result)
	}
	if strings.Contains(result.Output, "last line") {
		t.Fatal("max_chars did not limit the preview")
	}
	a.Close()
	snapshot, err := archive.Load(cfg.SessionDir, a.SessionID())
	if err != nil {
		t.Fatal(err)
	}
	opened, err := Resume(&cfg, snapshot)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(opened.Close)
	page, err := opened.readOutput(context.Background(), result.OutputID, 0, 65536)
	if err != nil || !strings.HasSuffix(page.Text, body) || page.More {
		t.Fatalf("resume lost full output: bytes=%d, %v", len(page.Text), err)
	}
	forkID, err := opened.Fork(-1)
	if err != nil {
		t.Fatal(err)
	}
	fork, err := opened.OpenSession(forkID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(fork.Close)
	opened.Close()
	copied, err := fork.readOutput(context.Background(), result.OutputID, 0, 65536)
	if err != nil || copied.Text != page.Text {
		t.Fatalf("fork lost full output: %v", err)
	}
}

func TestSessionTitle(t *testing.T) {
	hist := []messages.Message{
		{Role: messages.RoleSystem, Content: "sys"},
		{Role: messages.RoleAssistant, Content: "answer"},
		{Role: messages.RoleUser, Content: "fix the\n  bug in   parser.go please"},
	}
	got := archive.Title(hist)
	want := "fix the bug in parser.go please"
	if got != want {
		t.Errorf("archive.Title = %q, want %q", got, want)
	}

	// Long titles are capped (60 runes + ellipsis).
	long := strings.Repeat("x", 100)
	if got := archive.Title([]messages.Message{{Role: messages.RoleUser, Content: long}}); !strings.HasSuffix(got, "…") || len([]rune(got)) != 61 {
		t.Errorf("long title not capped: %q (%d runes)", got, len([]rune(got)))
	}

	// No user message → empty title.
	if got := archive.Title([]messages.Message{{Role: messages.RoleAssistant, Content: "hi"}}); got != "" {
		t.Errorf("expected empty title, got %q", got)
	}
}

func TestSessionTitleEmptyHistory(t *testing.T) {
	// Empty history snapshots tolerate a missing title.
	snap := archive.Snapshot{ID: "x", History: nil}
	if snap.Title != "" {
		t.Errorf("expected empty title, got %q", snap.Title)
	}
}
