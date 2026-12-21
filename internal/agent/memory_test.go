package agent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"ccdp/internal/config"
	"ccdp/internal/llm"
	"ccdp/internal/messages"
	"ccdp/internal/plugin"
	"ccdp/internal/projectmemory"
	"ccdp/internal/protocol"
	"ccdp/internal/session"
	"ccdp/internal/session/archive"
	"ccdp/internal/tools"
)

func newMemoryAgent(t *testing.T) *Agent {
	t.Helper()
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	cfg.SessionDir = t.TempDir()
	cfg.ProjectMemoryDir = t.TempDir()
	cfg.EnableProjectMemory = true
	a, err := testNew(t, &cfg)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestProjectMemoryToolsStoreExplicitNotes(t *testing.T) {
	a := newMemoryAgent(t)
	defer a.Close()
	ctx := &tools.Context{Context: context.Background()}
	a.bindProjectMemoryInvocation(ctx, a.configSnapshot(), "turn-1")
	tool := &updateProjectMemoryTool{}
	args := map[string]any{"action": "save", "id": "tests", "title": "Tests", "summary": "Unit test command", "body": "go test ./internal/..."}
	result, err := tool.Execute(ctx, args)
	if err != nil {
		t.Fatal(err)
	}
	var entry projectmemory.Entry
	if err = json.Unmarshal(result.Data, &entry); err != nil {
		t.Fatal(err)
	}
	if entry.SourceSession != a.SessionID() {
		t.Fatalf("%+v", entry)
	}
	args["body"] = "different content"
	if _, err = tool.Execute(ctx, args); !errors.Is(err, projectmemory.ErrConflict) {
		t.Fatalf("stale update: %v", err)
	}
	index, err := projectMemorySection(a.configSnapshot())
	if err != nil || !strings.Contains(index, "tests") {
		t.Fatalf("%q %v", index, err)
	}
	read, err := (&readProjectMemoryTool{}).Execute(ctx, map[string]any{"id": "tests"})
	if err != nil || !strings.Contains(read.Text, "go test ./internal") {
		t.Fatalf("%+v %v", read, err)
	}
}

func TestProjectMemoryDisabledDoesNotTouchDisk(t *testing.T) {
	cfg := config.Default()
	cfg.EnableProjectMemory = false
	cfg.Workspace = t.TempDir()
	cfg.ProjectMemoryDir = t.TempDir() + "/uncreated"
	text, err := projectMemorySection(cfg)
	if err != nil || text != "" {
		t.Fatalf("%q %v", text, err)
	}
	if _, err = os.Stat(cfg.ProjectMemoryDir); !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

func TestProjectMemoryNoPersistenceIsReadOnly(t *testing.T) {
	a := newMemoryAgent(t)
	defer a.Close()
	a.mu.Lock()
	a.services.cfg.NoSessionPersistence = true
	a.mu.Unlock()
	ctx := &tools.Context{Context: context.Background()}
	a.bindProjectMemoryInvocation(ctx, a.configSnapshot(), "turn-1")
	_, err := (&updateProjectMemoryTool{}).Execute(ctx, map[string]any{"action": "save", "id": "x", "title": "X", "body": "body"})
	if !errors.Is(err, projectmemory.ErrReadOnly) {
		t.Fatal(err)
	}
}

func TestProjectMemoryFrozenWithStep(t *testing.T) {
	a := newMemoryAgent(t)
	defer a.Close()
	store, err := projectMemoryStore(a.configSnapshot(), false)
	if err != nil {
		t.Fatal(err)
	}
	e, err := store.Update(context.Background(), projectmemory.Entry{ID: "test", Title: "Old title", Summary: "Old summary", Body: "details"}, "")
	if err != nil {
		t.Fatal(err)
	}
	step, err := a.beginStepChecked()
	if err != nil {
		t.Fatal(err)
	}
	defer a.releaseStepContext(step)
	e.Title = "New title"
	if _, err = store.Update(context.Background(), e, e.Body); err != nil {
		t.Fatal(err)
	}
	text := fmt.Sprint(a.buildRequestForStep(step).Messages)
	if !strings.Contains(text, "Old title") || strings.Contains(text, "New title") {
		t.Fatalf("step memory changed: %s", text)
	}
}

func TestProjectMemoryToggleUsesDurableSettings(t *testing.T) {
	a := newMemoryAgent(t)
	defer a.Close()
	receipt, err := a.Submit(context.Background(), protocol.Command{
		Type:          protocol.CommandProjectMemory,
		ProjectMemory: &protocol.ProjectMemoryCommand{Action: "disable"},
	})
	if err != nil || receipt.Status != protocol.ReceiptApplied {
		t.Fatalf("%+v %v", receipt, err)
	}
	if a.configSnapshot().EnableProjectMemory {
		t.Fatal("disable was not applied")
	}
	records, err := a.persistenceHandle().Read(session.Beginning)
	if err != nil {
		t.Fatal(err)
	}
	seen := false
	for _, record := range records {
		if event, ok := record.Event.(*session.SettingsChanged); ok {
			seen = true
			if event.Settings.ProjectMemoryEnabled {
				continue
			}
			return
		}
	}
	t.Fatalf("disabled setting not saved (settings seen=%v)", seen)
}

func TestProjectMemorySettingSurvivesResumeAndReload(t *testing.T) {
	a := newMemoryAgent(t)
	cfg := a.configSnapshot()
	id := a.SessionID()
	a.Close()
	snapshot, err := archive.Load(cfg.SessionDir, id)
	if err != nil {
		t.Fatal(err)
	}
	cfg.EnableProjectMemory = false
	resumed, err := Resume(&cfg, snapshot)
	if err != nil {
		t.Fatal(err)
	}
	defer resumed.Close()
	if !resumed.configSnapshot().EnableProjectMemory {
		t.Fatal("saved memory setting not restored")
	}
	cmd := protocol.Command{ID: "reload-memory", Type: protocol.CommandReloadSettings,
		Reload: &protocol.ReloadCommand{}}
	receipt, err := resumed.Submit(context.Background(), cmd)
	if err != nil || receipt.Status != protocol.ReceiptScheduled {
		t.Fatalf("%+v %v", receipt, err)
	}
	if done := waitWorkflowCompleted(t, resumed, cmd.ID); done.Outcome != "success" {
		t.Fatalf("%+v", done)
	}
	if !resumed.configSnapshot().EnableProjectMemory {
		t.Fatal("reload discarded the restored session's memory setting")
	}
}

func TestProjectMemoryCommandsRecordSourceAndDelete(t *testing.T) {
	a := newMemoryAgent(t)
	defer a.Close()
	save := protocol.Command{ID: "memory-save", Type: protocol.CommandProjectMemory,
		ProjectMemory: &protocol.ProjectMemoryCommand{Action: "save", ID: "build", Title: "Build", Body: "go test ./..."}}
	receipt, err := a.Submit(context.Background(), save)
	if err != nil || receipt.Status != protocol.ReceiptScheduled {
		t.Fatalf("%+v %v", receipt, err)
	}
	if done := waitWorkflowCompleted(t, a, save.ID); done.Outcome != "success" {
		t.Fatalf("%+v", done)
	}
	store, err := projectMemoryStore(a.configSnapshot(), true)
	if err != nil {
		t.Fatal(err)
	}
	entry, err := store.Read("build")
	if err != nil || entry.SourceCommand != string(save.ID) || entry.SourceTurn != "" {
		t.Fatalf("%+v %v", entry, err)
	}
	remove := protocol.Command{ID: "memory-delete", Type: protocol.CommandProjectMemory,
		ProjectMemory: &protocol.ProjectMemoryCommand{Action: "delete", ID: "build"}}

	receipt, err = a.Submit(context.Background(), remove)
	if err != nil || receipt.Status != protocol.ReceiptScheduled {
		t.Fatalf("%+v %v", receipt, err)
	}
	if done := waitWorkflowCompleted(t, a, remove.ID); done.Outcome != "success" {
		t.Fatalf("%+v", done)
	}
	if _, err = store.Read("build"); !os.IsNotExist(err) {
		t.Fatalf("note still exists: %v", err)
	}
}

func TestProjectMemoryToolUsesInvocationWorkspace(t *testing.T) {
	a := newMemoryAgent(t)
	defer a.Close()
	cfg := a.configSnapshot()
	ctx := &tools.Context{Context: context.Background()}
	a.bindProjectMemoryInvocation(ctx, cfg, "turn-original")
	a.mu.Lock()
	a.services.cfg.Workspace = t.TempDir()
	a.mu.Unlock()
	_, err := (&updateProjectMemoryTool{}).Execute(ctx, map[string]any{
		"action": "save", "id": "frozen", "title": "Frozen", "body": "original project",
	})
	if err != nil {
		t.Fatal(err)
	}
	original, _ := projectMemoryStore(cfg, true)
	entry, err := original.Read("frozen")
	if err != nil || entry.SourceTurn != "turn-original" {
		t.Fatalf("%+v %v", entry, err)
	}
	current, _ := projectMemoryStore(a.configSnapshot(), true)
	if entries, err := current.List(); err != nil || len(entries) != 0 {
		t.Fatalf("wrote to new workspace: %v %v", entries, err)
	}
}

// The returned request has been committed in the child's journal but has not
// been transferred to its root. This is the boundary a process/session switch
// can observe between local and shared settlement.
func commitMemoryAccountingRequest(t *testing.T, p *sessionPersistence, rootID, goalID, childID, requestID string, input, output int64, finished bool) (session.RequestManifest, session.Attempt) {
	t.Helper()
	manifest := session.RequestManifest{
		SessionID: childID, RequestID: requestID, GoalSessionID: rootID, GoalID: goalID,
		Model: "model", Provider: "provider", AdapterVersion: "test-v1", Digest: requestID,
		Messages:      []session.Message{{MessageID: requestID + "-message", Role: "user", Content: []session.ContentBlock{{Kind: session.ContentText, Text: "work"}}}},
		ReservedUsage: &session.Usage{InputTokens: input, OutputTokens: output, TotalTokens: input + output},
	}
	attempt := session.Attempt{
		SessionID: childID, RequestID: requestID, AttemptID: requestID + "-attempt", Provider: manifest.Provider, Model: manifest.Model,
		Outcome: "success", GoalTokens: input + output, Usage: session.Usage{InputTokens: input, OutputTokens: output, TotalTokens: input + output, TurnCount: 1},
	}
	facts := []session.Event{session.RequestPrepared{Manifest: manifest}}
	if finished {
		facts = append(facts, session.AttemptFinished{Attempt: attempt})
	}
	if _, err := p.CommitEvents(requestID, facts...); err != nil {
		t.Fatal(err)
	}
	return manifest, attempt
}

func retainAccountingRun(t *testing.T, root *Agent, p *sessionPersistence, fact session.ChildRunRecorded) {
	t.Helper()
	records, artifacts, _, err := p.ReadSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	blobs, err := copyMemoryArtifacts(records, artifacts)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	close(done)
	root.services.supervisor.directory.Restore(fact.Child, &managedRun{parent: root, fact: fact, memory: records, memoryBlobs: blobs, done: done}, true)
}

func TestMemoryAccountingRecoversLatestPrefixesAndNestedChildrenOnce(t *testing.T) {
	a, _ := sessionRepairAgent(t, true)
	goal := journalGoal(t, a)
	rootID := a.SessionID()
	child, err := openSessionPersistence(a.services.cfg, "memory-account-child", time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	defer child.Close()
	edge := recoveryChildEdge(rootID, goal.ID, rootID, "memory-account-child")
	if _, err := a.persistenceHandle().CommitEvents("child-edge", edge); err != nil {
		t.Fatal(err)
	}
	manifest, attempt := commitMemoryAccountingRequest(t, child, rootID, goal.ID, "memory-account-child", "first-request", 7, 3, true)
	retainAccountingRun(t, a, child, edge)
	// One charge already made it to the parent before the switch.
	if err := a.accountSharedAttempt(attempt); err != nil {
		t.Fatal(err)
	}
	if err := a.accountGoalFinished(manifest, attempt, false); err != nil {
		t.Fatal(err)
	}
	grand, err := openSessionPersistence(a.services.cfg, "memory-account-grandchild", time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	defer grand.Close()
	grandEdge := recoveryChildEdge(rootID, goal.ID, "memory-account-child", "memory-account-grandchild")
	if _, err := child.CommitEvents("grandchild-edge", grandEdge); err != nil {
		t.Fatal(err)
	}
	commitMemoryAccountingRequest(t, grand, rootID, goal.ID, "memory-account-grandchild", "abandoned-request", 11, 4, false)
	retainAccountingRun(t, a, grand, grandEdge)
	// Continuation logs are full prefixes. Reading both would double the first
	// request; reading only the first would miss both later work and the edge.
	commitMemoryAccountingRequest(t, child, rootID, goal.ID, "memory-account-child", "second-request", 9, 1, true)
	edge.Child.Run.ID = "second-child-run"
	if _, err := a.persistenceHandle().CommitEvents("second-child-edge", edge); err != nil {
		t.Fatal(err)
	}
	retainAccountingRun(t, a, child, edge)
	// The newest run may only have an admission and no writer yet.
	queued := edge
	queued.Child.Run.ID, queued.Child.Run.Status = "queued-child-run", "queued"
	if _, err := a.persistenceHandle().CommitEvents("queued-child-edge", queued); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	close(done)
	a.services.supervisor.directory.Restore(queued.Child, &managedRun{parent: a, fact: queued, done: done}, true)
	oldGoalChild, err := openSessionPersistence(a.services.cfg, "old-goal-child", time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	defer oldGoalChild.Close()
	oldEdge := recoveryChildEdge(rootID, "previous-goal", rootID, "old-goal-child")
	if _, err := a.persistenceHandle().CommitEvents("old-goal-edge", oldEdge); err != nil {
		t.Fatal(err)
	}
	commitMemoryAccountingRequest(t, oldGoalChild, rootID, "previous-goal", "old-goal-child", "old-goal-request", 5, 2, true)
	retainAccountingRun(t, a, oldGoalChild, oldEdge)

	for reopen := 0; reopen < 2; reopen++ {
		next, err := a.OpenSession(rootID)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(next.Close)
		a = next
		if got := a.Usage(); got.InputTokens != 32 || got.OutputTokens != 10 || got.TurnCount != 4 {
			t.Fatalf("reopen %d aggregate=%+v; want 32 input, 10 output, 4 requests", reopen, got)
		}
		if got := a.goalSnapshot(); got.TokensUsed != 35 || got.ModelCalls != 3 || !got.TokensEstimated {
			t.Fatalf("reopen %d goal lost bindings or counted twice: %+v", reopen, got)
		}
		rows, _, _, err := a.services.supervisor.readRecordedSessionRecords(context.Background(), "memory-account-grandchild")
		if err != nil || len(rows) == 0 {
			t.Fatalf("reopen %d lost nested journal: records=%d err=%v", reopen, len(rows), err)
		}
	}
	if _, err := os.Stat(a.services.cfg.SessionDir); !os.IsNotExist(err) {
		t.Fatalf("memory accounting created session storage: %v", err)
	}
}

type accountingSnapshotStore struct {
	session.Store
	once  sync.Once
	after func()
}

func (s *accountingSnapshotStore) Read(cursor session.Cursor) ([]session.Record, error) {
	records, err := s.Store.Read(cursor)
	s.once.Do(s.after)
	return records, err
}

func TestMemoryAccountingRecoversChildSettlingAfterParentSnapshot(t *testing.T) {
	cfg := isolatedTestConfig(t, "snapshot-child-accounting")
	entered, release := make(chan struct{}), make(chan struct{})
	provider := &childRuntimeTestProvider{name: cfg.Model, stream: func(ctx context.Context, _ llm.CompletionRequest, _ func(string)) (llm.StreamResult, error) {
		close(entered)
		select {
		case <-release:
		case <-ctx.Done():
			return llm.StreamResult{}, ctx.Err()
		}
		return llm.StreamResult{Text: "answer", PromptTokens: 7, CompletionTok: 3, FinishReason: "stop"}, nil
	}}
	models := plugin.NewModelRegistry()
	models.Register(provider)
	models.Route(cfg.Model, provider.Name())
	a, err := testNewWithOptions(t, &cfg, Options{EffectiveConfigFrozen: true, ProviderRegistry: models})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	journalGoal(t, a)
	r, err := a.services.supervisor.launch(a, a.Context(), childTask{Description: "charged work"}, childPurposeTask, "snapshot-child")
	if err != nil {
		t.Fatal(err)
	}
	<-entered
	r.mu.Lock()
	child := r.agent
	r.mu.Unlock()
	backend := journalBackend(t, a.persistenceHandle())
	backend.mu.Lock()
	backend.store = &accountingSnapshotStore{Store: backend.store, after: func() {
		// ReadSnapshot holds the parent writer lock. Let the child finish its
		// local commit while that lock blocks transfer into the copied prefix.
		close(release)
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			rows, _, _, err := child.ReadRunRecords(context.Background())
			if err != nil {
				t.Error(err)
				return
			}
			for _, row := range rows {
				if _, ok := row.Event.(*session.AttemptFinished); ok {
					return
				}
			}
			time.Sleep(time.Millisecond)
		}
		t.Error("child did not finish local settlement")
	}}
	backend.mu.Unlock()
	reopened, err := a.OpenSession(a.SessionID())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(reopened.Close)
	waitManaged(t, r)
	for _, owner := range []*Agent{a, reopened} {
		if got := owner.Usage(); got.InputTokens != 7 || got.OutputTokens != 3 || got.TurnCount != 1 {
			t.Fatalf("snapshot lost child settlement: %+v", got)
		}
		if goal := owner.goalSnapshot(); goal.TokensUsed != 10 || goal.ModelCalls != 1 {
			t.Fatalf("snapshot lost goal charge: %+v", goal)
		}
	}
}

func TestMemoryAccountingAndOutboxNeverReadSameNamedDiskChild(t *testing.T) {
	a, _ := sessionRepairAgent(t, true)
	goal := journalGoal(t, a)
	edge := recoveryChildEdge(a.SessionID(), goal.ID, a.SessionID(), "disk-only-child")
	if _, err := a.persistenceHandle().CommitEvents("queued-child", edge); err != nil {
		t.Fatal(err)
	}
	cfg := *a.services.cfg
	cfg.NoSessionPersistence = false
	child, err := openSessionPersistence(&cfg, "disk-only-child", time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	defer child.Close()
	commitMemoryAccountingRequest(t, child, a.SessionID(), goal.ID, "disk-only-child", "unrelated-disk-request", 20, 10, true)
	outbox := edge
	outbox.Child.Run.Status = "succeeded"
	outbox.Child.Run.Output = "from unrelated disk storage"
	outbox.DeliveryID = "disk-delivery"
	if _, err := child.CommitEvents("disk-outbox", outbox); err != nil {
		t.Fatal(err)
	}
	reopened, err := a.OpenSession(a.SessionID())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(reopened.Close)
	run, err := reopened.services.supervisor.lookup(edge.Child.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	run.mu.Lock()
	status, output := run.fact.Child.Run.Status, run.fact.Child.Run.Output
	run.mu.Unlock()
	if status != "unknown" || output != "" || reopened.Usage().TurnCount != 0 || reopened.goalSnapshot().TokensUsed != 0 {
		t.Fatalf("memory recovery imported disk state: status=%s output=%q usage=%+v goal=%+v", status, output, reopened.Usage(), reopened.goalSnapshot())
	}
}

func TestMemorySessionReopenPreservesCheckpointAndPreparedRestore(t *testing.T) {
	for _, prepared := range []bool{false, true} {
		name := "prepare-after-reopen"
		if prepared {
			name = "apply-prepared-before-reopen"
		}
		t.Run(name, func(t *testing.T) {
			cfg := isolatedTestConfig(t, "memory-coding")
			a, err := testNewWithOptions(t, &cfg, Options{EffectiveConfigFrozen: true})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(a.Close)
			path := filepath.Join(cfg.Workspace, "sample.txt")
			if err := os.WriteFile(path, []byte("before\n"), 0600); err != nil {
				t.Fatal(err)
			}
			history := []messages.Message{{ID: "before", Role: "user", Content: "before checkpoint"}}
			if err := a.persistHistory(history, "initial-history"); err != nil {
				t.Fatal(err)
			}
			point, err := a.captureRecoveryPoint(context.Background(), "turn", "checkpoint")
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte("after\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := a.persistHistory(append(history, messages.Message{ID: "after", Role: "user", Content: "later message"}), "later-history"); err != nil {
				t.Fatal(err)
			}
			workflow := protocol.WorkflowCommand{Kind: protocol.WorkflowRestore, Action: "prepare", ID: point.ID, Mode: "both", Scope: "snapshot"}
			var planID string
			if prepared {
				out, err := runCoding(t, a, workflow)
				if err != nil {
					t.Fatal(err)
				}
				planID = deliveryID(t, out)
			}
			// Switch away and close the old handle before returning. The catalog
			// must own the data, independently of the old Agent and its locks.
			id := a.SessionID()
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
			reopened, err := fork.OpenSession(id)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(reopened.Close)
			if err := fork.CloseContext(context.Background()); err != nil {
				t.Fatal(err)
			}
			points, err := reopened.recoveryPoints()
			if err != nil || len(points) != 1 || points[0].ID != point.ID {
				t.Fatalf("checkpoint records: %+v, %v", points, err)
			}
			if !prepared {
				out, err := runCoding(t, reopened, workflow)
				if err != nil {
					t.Fatal(err)
				}
				planID = deliveryID(t, out)
			}
			if _, err := runCoding(t, reopened, protocol.WorkflowCommand{Kind: protocol.WorkflowRestore, Action: "apply", ID: planID}); err != nil {
				t.Fatal(err)
			}
			content, err := os.ReadFile(path)
			if err != nil || string(content) != "before\n" {
				t.Fatalf("restored content=%q, %v", content, err)
			}
			if got := reopened.History(); len(got) != 1 || got[0].ID != "before" {
				t.Fatalf("restored history=%+v", got)
			}
		})
	}
}

func TestMemorySessionReopenPreservesPreparedDelivery(t *testing.T) {
	cfg := isolatedTestConfig(t, "memory-delivery")
	root := cfg.Workspace
	git(t, root, "init", "-q")
	git(t, root, "config", "user.name", "Test")
	git(t, root, "config", "user.email", "test@example.invalid")
	git(t, root, "config", "commit.gpgsign", "false")
	path := filepath.Join(root, "chosen.txt")
	if err := os.WriteFile(path, []byte("base\n"), 0600); err != nil {
		t.Fatal(err)
	}
	git(t, root, "add", ".")
	git(t, root, "commit", "-qm", "base")
	if err := os.WriteFile(path, []byte("selected change\n"), 0600); err != nil {
		t.Fatal(err)
	}
	a, err := testNewWithOptions(t, &cfg, Options{EffectiveConfigFrozen: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	out, err := runCoding(t, a, protocol.WorkflowCommand{
		Kind: protocol.WorkflowCommitPushPR, Action: "prepare",
		Message: "selected", Mode: "commit", Paths: []string{"chosen.txt"},
	})
	if err != nil {
		t.Fatal(err)
	}
	planID := deliveryID(t, out)
	reopened, err := a.OpenSession(a.SessionID())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(reopened.Close)
	if err := a.CloseContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	if out, err := runCoding(t, reopened, protocol.WorkflowCommand{Kind: protocol.WorkflowCommitPushPR, Action: "apply", ID: planID}); err != nil {
		t.Fatalf("apply: %v (%s)", err, out)
	}
	if got := git(t, root, "show", "HEAD:chosen.txt"); got != "selected change\n" {
		t.Fatalf("committed content=%q", got)
	}
}

func TestMemorySessionSwitchPreservesChildHistoryArtifactsAndContinuation(t *testing.T) {
	provider := &fakeLLM{script: []string{
		"tool:OutputFixture|",
		"text:retained child answer",
		"text:continued child answer",
	}}
	server := httptest.NewServer(http.HandlerFunc(provider.handler))
	t.Cleanup(server.Close)
	cfg := isolatedTestConfig(t, "memory-child-model")
	cfg.BaseURL = server.URL
	cfg.AlwaysAllow = []string{"OutputFixture"}
	cfg.MaxResultSizeBytes = 1024
	image := inputPNG(t, 123)
	imagePath := filepath.Join(cfg.Workspace, "capture.png")
	if err := os.WriteFile(imagePath, image.Data, 0600); err != nil {
		t.Fatal(err)
	}
	a, err := testNewWithOptions(t, &cfg, Options{EffectiveConfigFrozen: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	fullOutput := strings.Repeat("complete child tool output\n", 500)
	a.services.registry.Register(&codeFixtureTool{name: "OutputFixture", text: fullOutput})
	r, err := a.services.supervisor.launch(a, a.Context(), childTask{
		Description: "inspect captured image ![image](capture.png)",
	}, childPurposeTask, "memory-child-call")
	if err != nil {
		t.Fatal(err)
	}
	waitManaged(t, r)
	r.mu.Lock()
	row, runErr := r.fact.Child, r.err
	r.mu.Unlock()
	if runErr != nil {
		t.Fatal(runErr)
	}
	parentID := a.SessionID()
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
	if err := os.Remove(imagePath); err != nil {
		t.Fatal(err)
	}
	reopened, err := fork.OpenSession(parentID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(reopened.Close)
	if err := fork.CloseContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	assertChild := func(a *Agent, wantRun protocol.RunID, wantAnswer string) {
		t.Helper()
		children, err := a.Sessions().ListChildren(context.Background())
		if err != nil || len(children) != 1 || children[0].Run.ID != wantRun {
			t.Fatalf("child catalog lost latest run: %+v, %v", children, err)
		}
		page, err := a.Sessions().ReadTranscript(context.Background(), row.SessionID, 0, 64)
		if err != nil {
			t.Fatal(err)
		}
		var answer, toolOutput bool
		for _, item := range page.Items {
			answer = answer || item.Text == wantAnswer
			if item.Tool == "OutputFixture" {
				output, err := a.Sessions().ReadOutput(context.Background(), row.SessionID, item.ID, 0, 64<<10)
				if err != nil || output.Text != fullOutput {
					t.Fatalf("saved child raw output lost: bytes=%d, %v", len(output.Text), err)
				}
				toolOutput = true
			}
		}
		if !answer || !toolOutput {
			t.Fatalf("child transcript lost answer=%v or tool=%v: %+v", answer, toolOutput, page.Items)
		}
	}
	assertChild(reopened, row.Run.ID, "retained child answer")
	next, err := reopened.Sessions().Control(context.Background(), protocol.AgentControl{
		ID: "continue-memory-child", SessionID: row.SessionID, RunID: row.Run.ID,
		Action: "continue", Text: "continue from the saved image and result",
	})
	if err != nil {
		t.Fatal(err)
	}
	continued, err := reopened.services.supervisor.lookup(row.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	waitManaged(t, continued)
	continued.mu.Lock()
	runErr = continued.err
	continued.mu.Unlock()
	if runErr != nil {
		t.Fatal(runErr)
	}
	provider.mu.Lock()
	requests, calls := append([]map[string]any(nil), provider.requests...), provider.calls
	provider.mu.Unlock()
	if calls != 3 {
		t.Fatalf("continuation replayed old work: provider calls=%d", calls)
	}
	wire, err := json.Marshal(requests[2]["messages"])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(wire), "retained child answer") ||
		!strings.Contains(string(wire), base64.StdEncoding.EncodeToString(image.Data)) {
		t.Fatal("continuation request omitted saved answer or frozen image")
	}
	again, err := reopened.OpenSession(parentID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(again.Close)
	if err := reopened.CloseContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	assertChild(again, next.ID, "continued child answer")
	if _, err := os.Stat(cfg.SessionDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("memory recovery touched the session directory: %v", err)
	}
}

func TestMemorySessionRecoversUnacknowledgedChildOutbox(t *testing.T) {
	a, _ := sessionRepairAgent(t, true)
	fact := session.ChildRunRecorded{Version: 1, Child: protocol.ChildSession{
		SessionID: "memory-outbox-child", ParentSessionID: protocol.SessionID(a.SessionID()),
		RootSessionID: protocol.SessionID(a.SessionID()), Purpose: childPurposeTask,
		DelegationID: "memory-outbox-delegation",
		Run:          protocol.RunView{ID: "memory-outbox-run", Status: "running", WaitPolicy: "notify"},
	}}
	if _, err := a.persistenceHandle().CommitEvents("memory-child-running", fact); err != nil {
		t.Fatal(err)
	}
	finished := fact
	finished.Child.Run.Status = "succeeded"
	finished.Child.Run.Output = "completed before parent acknowledgement"
	finished.Child.Run.Usage.InputTokens = 7
	finished.DeliveryID = "child-result-memory-outbox-run"
	s := newSessionSupervisor(a, map[protocol.RunID]memoryRunRecords{
		fact.Child.Run.ID: {records: []session.Record{{Event: &finished}}},
	})
	run, err := s.lookup(fact.Child.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	if run.fact.Child.Run.Status != "succeeded" || run.fact.DeliveryID != finished.DeliveryID ||
		run.fact.Child.Run.Usage.InputTokens != 7 || run.fact.UsageAccounted {
		t.Fatalf("memory child outbox not recovered: %+v", run.fact)
	}
}
