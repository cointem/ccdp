package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"ccdp/internal/config"
	"ccdp/internal/execution"
	"ccdp/internal/fsops"
	"ccdp/internal/messages"
	"ccdp/internal/permissions"
	"ccdp/internal/protocol"
	"ccdp/internal/review"
	"ccdp/internal/session"
	"ccdp/internal/session/archive"
	"ccdp/internal/sessionview"
	"ccdp/internal/tools"
	"ccdp/internal/workspace"
)

func codingFixture(t *testing.T) (*Agent, string) {
	t.Helper()
	root := t.TempDir()
	git(t, root, "init", "-q")
	git(t, root, "config", "user.name", "Test")
	git(t, root, "config", "user.email", "test@example.invalid")
	git(t, root, "config", "commit.gpgsign", "false")
	for _, p := range []string{"chosen.txt", "staged.txt", "unstaged.txt"} {
		if e := os.WriteFile(filepath.Join(root, p), []byte("base\n"), 0644); e != nil {
			t.Fatal(e)
		}
	}
	git(t, root, "add", ".")
	git(t, root, "commit", "-qm", "base")
	cfg := config.Default()
	cfg.Workspace = root
	cfg.SessionDir = t.TempDir()
	cfg.PermissionMode = "auto"
	cfg.EnableGuardian = config.BoolPtr(false)
	cfg.EnableProjectMemory = false
	cfg.MCPServers = nil
	a, e := testNew(t, &cfg)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(a.Close)
	return a, root
}

func runCoding(t *testing.T, a *Agent, w protocol.WorkflowCommand) (string, error) {
	t.Helper()
	cmd := protocol.Command{ID: protocol.CommandID(nextRuntimeID("test")), SessionID: protocol.SessionID(a.SessionID()), Type: protocol.CommandRunWorkflow, Workflow: &w}
	submitWorkflow(t, a, cmd)
	done := waitWorkflowCompleted(t, a, cmd.ID)
	r, e := a.ReadOperation(context.Background(), cmd.ID)
	if w.Kind == protocol.WorkflowReview && w.Action == "" {
		deadline := time.Now().Add(10 * time.Second)
		for e == nil {
			r, e = a.ReadReviewOperation(context.Background(), cmd.ID)
			if r.Complete || e != nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("review child did not settle")
			}
			time.Sleep(5 * time.Millisecond)
		}
		if e == nil && r.Status != "success" {
			return r.Output, &codingTestError{r.Error}
		}
	}
	if e != nil {
		return "", e
	}
	if done.Outcome != "success" {
		return r.Output, &codingTestError{done.Report}
	}
	return r.Output, nil
}

type codingTestError struct{ s string }

func (e *codingTestError) Error() string { return e.s }

func deliveryID(t *testing.T, out string) string {
	t.Helper()
	var v struct {
		ID string `json:"plan_id"`
	}
	if e := json.Unmarshal([]byte(out), &v); e != nil || v.ID == "" {
		t.Fatalf("missing plan: %s (%v)", out, e)
	}
	return v.ID
}

func TestRewindCreateCapturesFullSnapshot(t *testing.T) {
	a, root := codingFixture(t)
	path := filepath.Join(root, "chosen.txt")
	out, e := runCoding(t, a, protocol.WorkflowCommand{Kind: protocol.WorkflowRestore, Action: "create", Message: "before manual edit"})
	if e != nil || !strings.Contains(out, "created") {
		t.Fatalf("rewind create failed: %q %v", out, e)
	}
	points, e := a.recoveryPoints()
	if e != nil || len(points) != 1 || points[0].Before == "" {
		t.Fatalf("recovery points = %+v, err=%v", points, e)
	}
	if e := os.WriteFile(path, []byte("changed outside tools\n"), 0644); e != nil {
		t.Fatal(e)
	}
	planOut, e := runCoding(t, a, protocol.WorkflowCommand{Kind: protocol.WorkflowRestore, Action: "prepare", ID: points[0].ID, Mode: "code", Scope: "snapshot"})
	if e != nil {
		t.Fatal(e)
	}
	if _, e := runCoding(t, a, protocol.WorkflowCommand{Kind: protocol.WorkflowRestore, Action: "apply", ID: deliveryID(t, planOut)}); e != nil {
		t.Fatal(e)
	}
	b, _ := os.ReadFile(path)
	if string(b) != "base\n" {
		t.Fatalf("restored content=%q, want base", b)
	}
}

func TestRecoveryPreservesUserChangesAndIsIdempotent(t *testing.T) {
	a, root := codingFixture(t)
	ctx := context.Background()
	path := filepath.Join(root, "chosen.txt")
	_ = os.WriteFile(path, []byte("one\ntwo\nthree\n"), 0644)
	point, e := a.captureRecoveryPoint(ctx, "turn-1", "change first line")
	if e != nil {
		t.Fatal(e)
	}
	finish, e := a.beforeCodingWrite(path, nil)
	if e != nil {
		t.Fatal(e)
	}
	_ = os.WriteFile(path, []byte("agent\ntwo\nthree\n"), 0644)
	if e = finish(); e != nil {
		t.Fatal(e)
	}
	if e = a.sealRecoveryPoint(context.Background(), point); e != nil {
		t.Fatal(e)
	}
	_ = os.WriteFile(path, []byte("agent\ntwo\nuser\n"), 0644)
	out, e := runCoding(t, a, protocol.WorkflowCommand{Kind: protocol.WorkflowRestore, Action: "prepare", ID: point.ID, Mode: "both"})
	if e != nil {
		t.Fatal(e)
	}
	id := deliveryID(t, out)
	if _, e = runCoding(t, a, protocol.WorkflowCommand{Kind: protocol.WorkflowRestore, Action: "apply", ID: id}); e != nil {
		t.Fatal(e)
	}
	b, _ := os.ReadFile(path)
	if string(b) != "one\ntwo\nuser\n" {
		t.Fatalf("user edit lost: %q", b)
	}
	_ = os.WriteFile(path, []byte("later work\n"), 0644)
	if _, e = runCoding(t, a, protocol.WorkflowCommand{Kind: protocol.WorkflowRestore, Action: "recover", ID: id}); e != nil {
		t.Fatal(e)
	}
	b, _ = os.ReadFile(path)
	if string(b) != "later work\n" {
		t.Fatal("retry rewound later work")
	}
}

func TestRecoveryOpaqueWritesRequireResolution(t *testing.T) {
	a, root := codingFixture(t)
	point, e := a.captureRecoveryPoint(context.Background(), "turn-1", "opaque")
	if e != nil {
		t.Fatal(e)
	}
	_ = os.WriteFile(filepath.Join(root, "chosen.txt"), []byte("external\n"), 0644)
	if e = a.sealRecoveryPoint(context.Background(), point); e != nil {
		t.Fatal(e)
	}
	current, e := a.captureCoding(context.Background())
	if e != nil {
		t.Fatal(e)
	}
	plan, e := a.inverseMutationPlan(point, current, nil)
	if e != nil {
		t.Fatal(e)
	}
	if len(plan.Edits) != 1 || plan.Edits[0].Conflict == "" {
		t.Fatalf("unattributed write auto-restored: %+v", plan)
	}
	resolved, e := a.codingStore().Resolve(plan, map[string]string{"chosen.txt": "target"})
	if e != nil {
		t.Fatal(e)
	}
	if _, e = a.codingStore().Apply(context.Background(), resolved, a.services.sandbox); e != nil {
		t.Fatal(e)
	}
	b, _ := os.ReadFile(filepath.Join(root, "chosen.txt"))
	if string(b) != "base\n" {
		t.Fatal(string(b))
	}
}

func TestReviewPersistsReadableReportsWithoutJSONRequirement(t *testing.T) {
	for _, valid := range []bool{true, false} {
		t.Run(fmt.Sprint(valid), func(t *testing.T) {
			answer := `{"findings":[{"severity":"high","title":"Return value changed","explanation":"Callers expecting zero now receive one.","path":"a.go","side":"new","line":2,"end_line":2,"evidence":"return 1"}],"reviewed":["a.go"],"summary":"one issue"}`
			if !valid {
				answer = "## 发现\n未发现具体问题。\n## 检查范围与限制\n只检查 a.go；未运行测试。"
			}
			f := &fakeLLM{script: []string{"tool:Read|file_path=a.go", "text:" + answer}}
			a, _ := newTestAgent(t, f)
			sub, err := a.Watch(context.Background(), protocol.Cursor{})
			if err != nil {
				t.Fatal(err)
			}
			defer sub.Close()
			root := a.services.cfg.Workspace
			git(t, root, "init", "-q")
			git(t, root, "config", "user.name", "Test")
			git(t, root, "config", "user.email", "test@example.invalid")
			_ = os.WriteFile(filepath.Join(root, "a.go"), []byte("package p\nfunc A() int { return 0 }\n"), 0644)
			git(t, root, "add", "a.go")
			git(t, root, "-c", "commit.gpgsign=false", "commit", "-qm", "base")
			_ = os.WriteFile(filepath.Join(root, "a.go"), []byte("package p\nfunc A() int { return 1 }\n"), 0644)
			before, _ := os.ReadFile(filepath.Join(root, ".git", "index"))
			out, e := runCoding(t, a, protocol.WorkflowCommand{Kind: protocol.WorkflowReview, Scope: "uncommitted"})
			if valid && e != nil {
				t.Fatalf("review: %v %s", e, out)
			}
			if e != nil || !strings.Contains(out, answer) || !strings.Contains(out, "用时") {
				t.Fatalf("missing Markdown report: %s %v", out, e)
			}
			children, err := a.Sessions().ListChildren(context.Background())
			if err != nil || len(children) != 1 {
				t.Fatalf("review directory: %v %v", children, err)
			}
			row := children[0]
			if row.Purpose != "review" || row.DeliveryPending || row.Run.WaitPolicy != "observe" {
				t.Fatalf("review not observer-owned: %+v", row)
			}
			if len(a.History()) != 0 {
				t.Fatal("review result leaked into parent model context")
			}
			parentView, err := a.Snapshot(context.Background())
			if err != nil || parentView.Busy {
				t.Fatalf("review blocked parent: %v %v", parentView.Busy, err)
			}
			for _, item := range parentView.Transcript {
				if item.Kind == "tool" || item.Kind == "thinking" || item.Kind == "assistant" {
					t.Fatal("review leaked into parent transcript")
				}
			}
			reader, err := a.Sessions().OpenReader(context.Background(), row.SessionID)
			if err != nil {
				t.Fatal(err)
			}
			view, err := reader.Snapshot(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			tool, final := false, false
			for _, item := range view.Transcript {
				tool = tool || item.Kind == "tool" && item.Tool == "Read" && item.Status == "success"
				final = final || strings.HasPrefix(item.ID, "review-report-") && item.Text == out
			}
			if !tool || !final {
				t.Fatalf("child reader missing process/report: tool=%v final=%v", tool, final)
			}

			after, _ := os.ReadFile(filepath.Join(root, ".git", "index"))
			if string(before) != string(after) {
				t.Fatal("review changed index")
			}
			records, err := a.persistenceHandle().Read(session.Beginning)
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, record := range records {
				if record.Event.Type() == session.EventTypeReviewRecorded {
					found = true
				}
			}
			if !found {
				t.Fatal("missing durable review")
			}
		})
	}
}

func TestReviewCancelledBeforeSnapshotHasVisibleResult(t *testing.T) {
	a, _ := codingFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	out, _, err := a.runReviewWith(ctx, protocol.Command{ID: "cancelled-review", Workflow: &protocol.WorkflowCommand{Kind: protocol.WorkflowReview, Scope: "uncommitted"}}, nil)
	if err == nil {
		t.Fatal("cancelled review succeeded")
	}
	if !strings.Contains(out, "审查准备失败") {
		t.Fatalf("missing cancellation explanation: %q", out)
	}
}

func TestWriteChildIsIsolated(t *testing.T) {
	f := &fakeLLM{script: []string{"tool:Read|file_path=a.txt", "tool:Write|file_path=a.txt;content=child change", "text:done"}}
	a, _ := newTestAgent(t, f)
	root := a.services.cfg.Workspace
	git(t, root, "init", "-q")
	git(t, root, "config", "user.name", "Test")
	git(t, root, "config", "user.email", "test@example.invalid")
	_ = os.WriteFile(filepath.Join(root, "a.txt"), []byte("base"), 0644)
	git(t, root, "add", "a.txt")
	git(t, root, "-c", "commit.gpgsign=false", "commit", "-qm", "base")
	results, e := runTestChildren(a, []childTask{{Description: "change a.txt", Role: "worker", WorkspaceMode: "isolated"}}, "isolation-test")
	if e != nil {
		t.Fatal(e)
	}
	if len(results) != 1 || results[0].Error != "" {
		t.Fatalf("child: %+v", results)
	}
	b, _ := os.ReadFile(filepath.Join(root, "a.txt"))
	if string(b) != "base" {
		t.Fatal("child changed parent directly")
	}
	rows, e := a.Sessions().ListChildren(context.Background())
	if e != nil || len(rows) != 1 {
		t.Fatalf("children: %+v %v", rows, e)
	}
	row := rows[0]
	if row.ResultSnapshotID == "" || row.Workspace == root {
		t.Fatalf("missing isolated snapshot: %+v", row)
	}
	t.Cleanup(func() {
		cmd := exec.Command("git", "worktree", "remove", "--force", row.Workspace)
		cmd.Dir = root
		_ = cmd.Run()
	})
	b, _ = os.ReadFile(filepath.Join(row.Workspace, "a.txt"))
	if string(b) != "child change" {
		t.Fatalf("child did not write: %q", b)
	}
}

func TestPreparedRestoreSurvivesSessionRestart(t *testing.T) {
	a, root := codingFixture(t)
	point, e := a.captureRecoveryPoint(context.Background(), "turn-1", "before")
	if e != nil {
		t.Fatal(e)
	}
	path := filepath.Join(root, "chosen.txt")
	finish, e := a.beforeCodingWrite(path, nil)
	if e != nil {
		t.Fatal(e)
	}
	_ = os.WriteFile(path, []byte("agent\n"), 0644)
	if e = finish(); e != nil {
		t.Fatal(e)
	}
	if e = a.sealRecoveryPoint(context.Background(), point); e != nil {
		t.Fatal(e)
	}
	out, e := runCoding(t, a, protocol.WorkflowCommand{Kind: protocol.WorkflowRestore, Action: "prepare", ID: point.ID, Mode: "both"})
	if e != nil {
		t.Fatal(e)
	}
	id := deliveryID(t, out)
	cfg := a.services.cfg.Clone()
	sid := a.SessionID()
	a.Close()
	snap, e := archive.Load(cfg.SessionDir, sid)
	if e != nil {
		t.Fatal(e)
	}
	resumed, e := Resume(&cfg, snap)
	if e != nil {
		t.Fatal(e)
	}
	defer resumed.Close()
	if _, e = runCoding(t, resumed, protocol.WorkflowCommand{Kind: protocol.WorkflowRestore, Action: "apply", ID: id}); e != nil {
		t.Fatal(e)
	}
	b, _ := os.ReadFile(path)
	if string(b) != "base\n" {
		t.Fatalf("restart recovery: %q", b)
	}
}

func addUnrelatedLargeFile(t *testing.T, root string) {
	t.Helper()
	f, err := os.Create(filepath.Join(root, "unrelated-large.bin"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := f.Truncate(513 << 20); err != nil {
		t.Fatal(err)
	}
}

func TestDefaultReadOnlyTurnDoesNotCaptureWorkspace(t *testing.T) {
	a, events := newTestAgent(t, &fakeLLM{script: []string{"text:done"}})
	addUnrelatedLargeFile(t, a.services.cfg.Workspace)
	go a.Run()
	submitTestInput(t, a, "answer without editing")
	drainUntil(t, events, 5*time.Second, func(e protocol.EventView) bool { return e.Kind == protocol.EventTurnDone })
	view, err := a.Snapshot(context.Background())
	if err != nil || view.LastTurn == nil || view.LastTurn.Status != protocol.TurnSucceeded {
		t.Fatalf("read-only turn failed: %+v, %v", view.LastTurn, err)
	}
	points, err := a.recoveryPoints()
	if err != nil || len(points) != 0 {
		t.Fatalf("read-only turn created recovery data: %+v, %v", points, err)
	}
}

func TestDefaultWriteAndUndoOnlyCaptureChangedFiles(t *testing.T) {
	a, events := newTestAgent(t, &fakeLLM{script: []string{"tool:Read|file_path=chosen.txt", "tool:Write|file_path=chosen.txt;content=agent\ntwo\nthree\n", "text:done"}})
	root := a.services.cfg.Workspace
	path := filepath.Join(root, "chosen.txt")
	if err := os.WriteFile(path, []byte("one\ntwo\nthree\n"), 0644); err != nil {
		t.Fatal(err)
	}
	addUnrelatedLargeFile(t, root)
	go a.Run()
	submitTestInput(t, a, "change first line")
	drainUntil(t, events, 5*time.Second, func(e protocol.EventView) bool { return e.Kind == protocol.EventTurnDone })
	points, err := a.recoveryPoints()
	if err != nil || len(points) != 1 || points[0].Before != "" || points[0].After != "" {
		t.Fatalf("expected one file-only recovery point: %+v, %v", points, err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "agent\ntwo\nthree\n" {
		t.Fatalf("write failed: %q, %v", data, err)
	}
	if err := os.WriteFile(path, []byte("agent\ntwo\nuser\n"), 0644); err != nil {
		t.Fatal(err)
	}
	apply := func(point string) {
		t.Helper()
		out, err := runCoding(t, a, protocol.WorkflowCommand{Kind: protocol.WorkflowRestore, Action: "prepare", ID: point, Mode: "code"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = runCoding(t, a, protocol.WorkflowCommand{Kind: protocol.WorkflowRestore, Action: "apply", ID: deliveryID(t, out)}); err != nil {
			t.Fatal(err)
		}
	}
	apply(points[0].ID)
	if data, err := os.ReadFile(path); err != nil || string(data) != "one\ntwo\nuser\n" {
		t.Fatalf("undo lost user edits: %q, %v", data, err)
	}
	points, err = a.recoveryPoints()
	if err != nil || len(points) != 2 || points[0].Before != "" {
		t.Fatalf("restore backup should also be file-only: %+v, %v", points, err)
	}
	apply(points[0].ID)
	if data, err := os.ReadFile(path); err != nil || string(data) != "agent\ntwo\nuser\n" {
		t.Fatalf("undo of restore failed: %q, %v", data, err)
	}
}

func TestFullAutomaticCheckpointRequiresOptIn(t *testing.T) {
	a, root := codingFixture(t)
	addUnrelatedLargeFile(t, root)
	a.services.cfg.AutomaticCheckpoints = config.BoolPtr(true)
	_, err := a.beginAutomaticCheckpoint(context.Background(), "turn-1", "full snapshot", "")
	if err == nil || !strings.Contains(err.Error(), "snapshot limit") {
		t.Fatalf("explicit full capture did not inspect workspace: %v", err)
	}
}

func TestConversationRestoreBackupDoesNotPretendToCaptureFiles(t *testing.T) {
	a, root := codingFixture(t)
	point, err := a.captureRecoveryPoint(context.Background(), "turn-1", "before conversation")
	if err != nil {
		t.Fatal(err)
	}
	addUnrelatedLargeFile(t, root)
	out, err := runCoding(t, a, protocol.WorkflowCommand{Kind: protocol.WorkflowRestore, Action: "prepare", ID: point.ID, Mode: "conversation"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runCoding(t, a, protocol.WorkflowCommand{Kind: protocol.WorkflowRestore, Action: "apply", ID: deliveryID(t, out)}); err != nil {
		t.Fatal(err)
	}
	points, err := a.recoveryPoints()
	if err != nil || len(points) != 2 || points[0].Before != "" {
		t.Fatalf("conversation backup advertises a full file snapshot: %+v, %v", points, err)
	}
	if _, err := runCoding(t, a, protocol.WorkflowCommand{Kind: protocol.WorkflowRestore, Action: "prepare", ID: points[0].ID, Mode: "code", Scope: "snapshot"}); err == nil {
		t.Fatal("conversation-only backup accepted full workspace restore")
	}
}

func TestMergedWorkspaceRecoveryPreservesActiveAndChangedDirectories(t *testing.T) {
	a, _ := codingFixture(t)
	base := filepath.Join(filepath.Dir(a.services.cfg.SessionDir), "workspaces")
	if err := os.MkdirAll(base, 0700); err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp(base, "ccdp-workspace-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "file")
	if err = os.WriteFile(path, []byte("saved"), 0600); err != nil {
		t.Fatal(err)
	}
	policy := a.services.sandbox.Snapshot()
	policy.AddReadOnlyDir(dir)
	snap, err := a.codingStore().CapturePaths(context.Background(), dir, []string{"file"}, policy)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	close(done)
	r := &managedRun{Done: done, Fact: session.ChildRunRecorded{Child: protocol.ChildSession{SessionID: "recovery-child", Workspace: dir, MergeStatus: "merged", ResultSnapshotID: snap.ID, Run: protocol.RunView{Status: "succeeded"}}}}
	a.services.supervisor.Directory().Restore(r.Fact.Child, r, true)
	t.Cleanup(func() {
		a.services.supervisor.Directory().Forget("recovery-child")
	})
	lock, err := fsops.LeaseWorkspace(dir)
	if err != nil {
		t.Fatal(err)
	}
	a.services.supervisor.CleanupMergedWorkspaces()
	if _, err = os.Stat(path); err != nil {
		t.Fatal("removed active workspace", err)
	}
	lock.Close()
	if err = os.WriteFile(path, []byte("new user edit"), 0600); err != nil {
		t.Fatal(err)
	}
	a.services.supervisor.CleanupMergedWorkspaces()
	if _, err = os.Stat(path); err != nil {
		t.Fatal("removed newer edits", err)
	}
	if err = os.WriteFile(path, []byte("saved"), 0600); err != nil {
		t.Fatal(err)
	}
	a.services.supervisor.CleanupMergedWorkspaces()
	if _, err = os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("merged crash residue retained", err)
	}
}

func TestChildCleanupRejectsUnownedDirectory(t *testing.T) {
	a, _ := codingFixture(t)
	dir := t.TempDir()
	if err := a.removeChildWorkspace(context.Background(), dir); err == nil {
		t.Fatal("accepted unowned directory")
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatal("removed unowned directory", err)
	}
}

func TestChildCleanupRecoversMissingWorktreeDirectory(t *testing.T) {
	a, root := codingFixture(t)
	base := filepath.Join(filepath.Dir(a.services.cfg.SessionDir), "workspaces")
	if err := os.MkdirAll(base, 0700); err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp(base, "ccdp-workspace-")
	if err != nil {
		t.Fatal(err)
	}
	git(t, root, "worktree", "add", "--detach", dir, "HEAD")
	// Simulate a crash between removing contents and Git administrative data.
	if err = os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err = a.removeChildWorkspace(context.Background(), dir); err != nil {
		t.Fatal(err)
	}
	if listing := git(t, root, "worktree", "list", "--porcelain"); strings.Contains(listing, filepath.Base(dir)) {
		t.Fatal("orphan registration retained", listing)
	}
}

func TestReviewSourceRejectsReplacedEntry(t *testing.T) {
	for _, replacement := range []string{"symlink", "fifo", "regular"} {
		t.Run(replacement, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "source")
			if err := os.WriteFile(path, []byte("original"), 0600); err != nil {
				t.Fatal(err)
			}
			info, err := os.Lstat(path)
			if err != nil {
				t.Fatal(err)
			}
			// Keep the original inode alive so replacement cannot reuse it.
			if err = os.Rename(path, path+".old"); err != nil {
				t.Fatal(err)
			}
			switch replacement {
			case "symlink":
				err = os.Symlink(path+".old", path)
			case "fifo":
				err = syscall.Mkfifo(path, 0600)
			case "regular":
				err = os.WriteFile(path, []byte("replacement"), 0600)
			}
			if err != nil {
				t.Fatal(err)
			}
			root, err := os.OpenRoot(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			if b, err := review.ReadSource(root, "source", info, 1024); err == nil || len(b) != 0 {
				t.Fatal("read replaced source", string(b), err)
			}
		})
	}
}

func TestReviewStageProgressDoesNotReplaceMainStatus(t *testing.T) {
	a, _ := codingFixture(t)
	a.mu.Lock()
	a.turn.workLabel = "main task"
	a.mu.Unlock()
	a.reviewProgress(context.Background(), "review-progress", "preparing review")
	a.mu.Lock()
	label := a.turn.workLabel
	a.mu.Unlock()
	if label != "main task" {
		t.Fatal("overwrote main task status")
	}
	transcriptItems, _ := a.views.transcript.Snapshot()
	// The same snapshot projection used by watch reconnects contains progress.
	found := false
	for _, item := range transcriptItems {
		if strings.HasPrefix(item.ID, "review:review-progress:") && item.Text == "preparing review" {
			found = true
		}
	}
	if !found {
		t.Fatal("progress absent from transcript")
	}
}

func gitStructureFixture(t *testing.T, toDirectory bool) (*Agent, string, string, string) {
	t.Helper()
	a, root := codingFixture(t)
	before, after := "node", "node/deep/child"
	if !toDirectory {
		before, after = after, before
	}
	write := func(path, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(filepath.Join(root, path)), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, path), []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
	}
	write(before, "before structure change\n")
	git(t, root, "add", before)
	git(t, root, "commit", "-qm", "base structure")
	if err := os.RemoveAll(filepath.Join(root, "node")); err != nil {
		t.Fatal(err)
	}
	write(after, "after structure change\n")
	return a, root, before, after
}

func TestGitStructureInventoryAndReview(t *testing.T) {
	for _, toDirectory := range []bool{false, true} {
		t.Run(map[bool]string{false: "directory-to-file", true: "file-to-directory"}[toDirectory], func(t *testing.T) {
			a, root, before, after := gitStructureFixture(t, toDirectory)
			paths, err := workspace.Inventory(context.Background(), root, a.services.sandbox)
			if err != nil {
				t.Fatal(err)
			}
			if slices.Contains(paths, before) || !slices.Contains(paths, after) {
				t.Fatalf("inventory kept stale leaves or lost replacement: %v", paths)
			}
			for _, scope := range []string{"uncommitted", "staged", "commit"} {
				t.Run(scope, func(t *testing.T) {
					if scope == "staged" {
						git(t, root, "add", "-A", "--", "node")
					}
					if scope == "commit" {
						git(t, root, "commit", "-qm", "replace structure")
					}
					w := &protocol.WorkflowCommand{Scope: scope, Commit: "HEAD"}
					copy, err := a.prepareReviewCopy(context.Background(), protocol.Command{ID: "structure-review", Workflow: w})
					if err != nil {
						t.Fatal(err)
					}
					defer func() { _ = os.RemoveAll(copy.Dir); copy.Owner.Close() }()
					_, count, err := copy.BuildTask(context.Background(), w)
					if err != nil {
						t.Fatal(err)
					}
					if count != 2 {
						t.Fatalf("expected deletion and addition, got %d; exclusions=%v", count, copy.Excluded)
					}
					data, err := os.ReadFile(filepath.Join(copy.Dir, "changes.json"))
					if err != nil {
						t.Fatal(err)
					}
					var manifest struct {
						Changes []struct{ Path, Status string }
					}
					if err := json.Unmarshal(data, &manifest); err != nil {
						t.Fatal(err)
					}
					status := map[string]string{}
					for _, change := range manifest.Changes {
						status[change.Path] = change.Status
					}
					if status[before] != "deleted" || status[after] != "added" {
						t.Fatalf("incorrect structural diff: %s", data)
					}
					patch, err := os.ReadFile(filepath.Join(copy.Dir, "changes.patch"))
					if err != nil || !strings.Contains(string(patch), "-before structure change") || !strings.Contains(string(patch), "+after structure change") {
						t.Fatalf("structural patch incomplete: %s (%v)", patch, err)
					}
				})
			}
		})
	}
}

func TestBackgroundReviewIndependentOfParent(t *testing.T) {
	for _, cancelReview := range []bool{false, true} {
		t.Run(map[bool]string{false: "complete", true: "cancel"}[cancelReview], func(t *testing.T) {
			started, release := make(chan struct{}), make(chan struct{})
			var once, startOnce sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			defer unblock()
			mainModel := &fakeLLM{script: []string{"text:main answer"}}
			reviewModel := &fakeLLM{script: []string{"tool:Bash|command=printf review-validation", `text:## 发现
未发现具体缺陷。`, "tool:Read|file_path=a.go", `text:根据已保存报告解释检查范围。`}}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				r.Body = io.NopCloser(bytes.NewReader(body))
				if bytes.Contains(body, []byte("explain saved report")) {
					var request struct {
						Tools []json.RawMessage `json:"tools"`
					}
					if e := json.Unmarshal(body, &request); e != nil || len(request.Tools) == 0 {
						t.Error("review continuation lost ordinary tools", e)
					}
				}
				if bytes.Contains(body, []byte("/changes.patch")) {
					startOnce.Do(func() { close(started) })
					select {
					case <-release:
					case <-r.Context().Done():
						return
					}
					reviewModel.handler(w, r)
				} else {
					mainModel.handler(w, r)
				}
			}))
			defer server.Close()
			root := t.TempDir()
			git(t, root, "init", "-q")
			git(t, root, "config", "user.name", "Test")
			git(t, root, "config", "user.email", "test@example.invalid")
			path := filepath.Join(root, "a.go")
			if err := os.WriteFile(path, []byte("package p\nfunc A() int { return 0 }\n"), 0644); err != nil {
				t.Fatal(err)
			}
			git(t, root, "add", "a.go")
			git(t, root, "-c", "commit.gpgsign=false", "commit", "-qm", "base")
			if err := os.WriteFile(path, []byte("package p\nfunc A() int { return 1 }\n"), 0644); err != nil {
				t.Fatal(err)
			}
			cfg := config.Default()
			cfg.Workspace, cfg.SessionDir, cfg.BaseURL = root, t.TempDir(), server.URL
			cfg.APIKey, cfg.Model, cfg.PermissionMode = "test", "fake", "auto"
			cfg.EnableGuardian, cfg.AutomaticCheckpoints = config.BoolPtr(false), config.BoolPtr(false)
			cfg.MCPServers = nil
			a, err := testNew(t, &cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer a.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			cmd := protocol.Command{ID: "background-review", SessionID: protocol.SessionID(a.SessionID()), Type: protocol.CommandRunWorkflow,
				Workflow: &protocol.WorkflowCommand{Kind: protocol.WorkflowReview, Scope: "uncommitted"}}
			submitWorkflow(t, a, cmd)
			waitWorkflowCompleted(t, a, cmd.ID)
			launchResult, err := a.ReadOperation(ctx, cmd.ID)
			if err != nil {
				t.Fatal(err)
			}
			var launched reviewLaunch
			if err := json.Unmarshal([]byte(launchResult.Output), &launched); err != nil {
				t.Fatal(err)
			}
			select {
			case <-started:
			case <-ctx.Done():
				t.Fatal("review did not start")
			}
			view, err := a.Snapshot(ctx)
			if err != nil || view.Busy {
				t.Fatalf("review reserved parent: busy=%v err=%v", view.Busy, err)
			}
			if err := os.WriteFile(path, []byte("package p\nfunc A() int { return 2 }\n"), 0644); err != nil {
				t.Fatal(err)
			}
			rows, err := a.Sessions().ListChildren(ctx)
			if err != nil || len(rows) != 1 {
				t.Fatalf("children: %v %v", rows, err)
			}
			snapshotData, err := os.ReadFile(filepath.Join(rows[0].Workspace, "a.go"))
			if err != nil || rows[0].Workspace != root || !strings.Contains(string(snapshotData), "return 2") {
				t.Fatal("review does not use ordinary shared workspace", err)
			}
			receipt, err := a.Submit(ctx, protocol.NewSubmitInput("main-input", cmd.SessionID, "main-input", "continue main work", protocol.InputSteer))
			if err != nil || receipt.Rejected() {
				t.Fatalf("main input: %v %v", receipt, err)
			}
			for {
				view, err = a.Snapshot(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if !view.Busy && view.LastTurn != nil {
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
			if view.LastTurn.Status != protocol.TurnSucceeded {
				t.Fatalf("parent outcome: %+v", view.LastTurn)
			}
			if cancelReview {
				_, err = a.Sessions().Control(ctx, protocol.AgentControl{ID: "cancel-review", SessionID: launched.SessionID, RunID: launched.RunID, Action: "cancel"})
				if err != nil {
					t.Fatal(err)
				}
			} else {
				unblock()
			}
			if err := a.WaitChildren(ctx); err != nil {
				t.Fatal(err)
			}
			result, err := a.ReadReviewOperation(ctx, cmd.ID)
			if err != nil || !result.Complete {
				t.Fatalf("review completion: %+v %v", result, err)
			}
			if (result.Status == "success") == cancelReview {
				t.Fatalf("review outcome: %+v", result)
			}
			mainModel.mu.Lock()
			calls := mainModel.calls
			mainModel.mu.Unlock()
			// Runtime context/catalog entries are not additional conversation turns.
			visible := 0
			for _, message := range a.History() {
				if message.InternalSource == "" {
					visible++
				}
			}
			if calls != 1 || visible != 2 {
				t.Fatalf("review caused a parent follow-up: requests=%d history=%d", calls, len(a.History()))
			}
			reader, err := a.Sessions().OpenReader(ctx, launched.SessionID)
			if err != nil {
				t.Fatal(err)
			}
			childView, err := reader.Snapshot(ctx)
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, item := range childView.Transcript {
				if strings.HasPrefix(item.ID, "review-report-") {
					found = true
				}
			}
			if !found {
				t.Fatal("child has no saved final report")
			}
			if !cancelReview {
				if _, err := os.Stat(rows[0].Workspace); err != nil {
					t.Fatal("review removed shared workspace", err)
				}
				if _, err = a.Sessions().Control(ctx, protocol.AgentControl{ID: "discuss-review", SessionID: launched.SessionID, RunID: launched.RunID, Action: "continue", Text: "explain saved report"}); err != nil {
					t.Fatal("cannot discuss cleaned review", err)
				}
				if err = a.WaitChildren(ctx); err != nil {
					t.Fatal(err)
				}
				list, err := a.Sessions().ListChildren(ctx)
				if err != nil || list[0].Run.Status != "succeeded" || list[0].Run.WaitPolicy != "observe" {
					t.Fatal("review discussion failed", list, err)
				}
				saved, err := archive.Load(cfg.SessionDir, string(launched.SessionID))
				if err != nil {
					t.Fatal(err)
				}
				verified, reread := false, false
				for _, m := range saved.History {
					if m.Role != messages.RoleTool {
						continue
					}
					verified = verified || strings.Contains(m.Content, "review-validation")
					reread = reread || strings.Contains(m.Content, "return 2")
				}
				if !verified || !reread {
					t.Fatalf("review tools did not execute: validation=%v continuedRead=%v", verified, reread)
				}

			}

		})
	}
}

func TestReviewChildReportSurvivesRestart(t *testing.T) {
	a, _ := codingFixture(t)
	out, err := runCoding(t, a, protocol.WorkflowCommand{Kind: protocol.WorkflowReview, Scope: "uncommitted"})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.WaitChildren(context.Background()); err != nil {
		t.Fatal(err)
	}
	rows, err := a.Sessions().ListChildren(context.Background())
	if err != nil || len(rows) != 1 {
		t.Fatalf("children: %v %v", rows, err)
	}
	cfg, id := cloneConfig(a.services.cfg), a.SessionID()
	a.Close()
	snap, err := archive.Load(cfg.SessionDir, id)
	if err != nil {
		t.Fatal(err)
	}
	resumed, err := Resume(&cfg, snap)
	if err != nil {
		t.Fatal(err)
	}
	defer resumed.Close()
	reader, err := resumed.Sessions().OpenReader(context.Background(), rows[0].SessionID)
	if err != nil {
		t.Fatal(err)
	}
	view, err := reader.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range view.Transcript {
		if strings.HasPrefix(item.ID, "review-report-") && item.Text == out {
			return
		}
	}
	t.Fatal("saved review report was lost after restart")
}

func TestReviewApprovalDoesNotReplaceParentDecision(t *testing.T) {
	a, _ := codingFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan struct{})
	close(done)
	sid := protocol.SessionID(newSessionID())
	r := &managedRun{Parent: testParent(a), Done: done, Cancel: func() {}, Prepared: preparedChild{Permissions: permissions.NewManager(permissions.ModeManual, permissions.Policy{})},
		Fact: session.ChildRunRecorded{Child: protocol.ChildSession{SessionID: sid, ParentSessionID: protocol.SessionID(a.SessionID()), Purpose: childPurposeReview, Run: protocol.RunView{ID: "approval-review", Status: "starting", WaitPolicy: "observe"}}}}
	a.services.supervisor.Directory().Restore(r.Fact.Child, r, true)
	defer func() {
		a.services.supervisor.Directory().Forget(sid)
	}()
	a.mu.Lock()
	a.decisions.pendingApproval = &protocol.ApprovalView{ID: "main-decision", Tool: "Bash"}
	a.mu.Unlock()
	result := make(chan error, 1)
	go func() {
		result <- a.services.supervisor.AuthorizeReviewGit(r, ctx, map[string]any{"command": "requires-explicit-approval"})
	}()
	var approvalID string
	for approvalID == "" {
		if ctx.Err() != nil {
			t.Fatal(ctx.Err())
		}
		r.Mu.Lock()
		if r.Fact.Child.Approval != nil {
			approvalID = r.Fact.Child.Approval.ID
		}
		r.Mu.Unlock()
		time.Sleep(time.Millisecond)
	}
	reader, err := a.Sessions().OpenReader(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	view, err := reader.Snapshot(ctx)
	if err != nil || view.Approval == nil || view.Approval.ID != approvalID {
		t.Fatalf("child approval not visible: %+v %v", view.Approval, err)
	}
	_, err = a.Sessions().Control(ctx, protocol.AgentControl{ID: "approve-review", SessionID: sid, RunID: "approval-review", Action: "approve", ApprovalID: approvalID, Approve: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	a.mu.Lock()
	unchanged := a.decisions.pendingApproval != nil && a.decisions.pendingApproval.ID == "main-decision"
	a.decisions.pendingApproval = nil
	a.mu.Unlock()
	if !unchanged {
		t.Fatal("review replaced the main decision")
	}
}

func TestReviewTaskUsesOnDemandFilesInsteadOfInlineSource(t *testing.T) {
	a, root := codingFixture(t)
	large := "UNIQUE_SOURCE_SENTINEL" + strings.Repeat("x", 70<<10)
	if err := os.WriteFile(filepath.Join(root, "chosen.txt"), []byte(large), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "staged.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "new.txt"), []byte("added content"), 0644); err != nil {
		t.Fatal(err)
	}
	called := false
	out, _, err := a.runReviewWith(context.Background(), protocol.Command{ID: "review-on-demand", Workflow: &protocol.WorkflowCommand{Scope: "uncommitted"}}, func(ctx context.Context, cfg config.Config, opts Options, prompt string) (string, error) {
		called = true
		if len(prompt) > 1200 || strings.Contains(prompt, "UNIQUE_SOURCE_SENTINEL") || strings.Contains(prompt, `"before"`) {
			t.Fatal("task still embeds source")
		}
		if cfg.Workspace != root {
			t.Fatalf("review changed workspace: %s", cfg.Workspace)
		}
		var dir string
		for _, line := range strings.Split(prompt, "\n") {
			if strings.HasPrefix(line, "变更清单：") {
				dir = filepath.Dir(strings.TrimPrefix(line, "变更清单："))
			}
		}
		if _, err := os.ReadFile(filepath.Join(dir, "changes.patch")); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(filepath.Join(dir, "changes.json"))
		if err != nil {
			t.Fatal(err)
		}
		var manifest struct {
			Changes []struct {
				Path   string
				Status string
			}
		}
		if err = json.Unmarshal(data, &manifest); err != nil {
			t.Fatal(err)
		}
		if len(manifest.Changes) != 3 {
			t.Fatalf("wrong selected files: %s", data)
		}
		old, err := os.ReadFile(filepath.Join(dir, "before", "chosen.txt"))
		if err != nil || string(old) != "base\n" {
			t.Fatal("old version unavailable", err)
		}
		next, err := os.ReadFile(filepath.Join(dir, "after", "chosen.txt"))
		if err != nil || string(next) != large {
			t.Fatal("large version unavailable", err)
		}
		if strings.Contains(prompt, "Return only JSON") {
			t.Fatal("JSON-only prompt")
		}
		return "## 发现\n无具体缺陷。\n## 检查范围与限制\n检查三个文件。", nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !called || !strings.Contains(out, "检查三个文件") {
		t.Fatal(out)
	}
}

func TestReviewCRLFAndCustomFilter(t *testing.T) {
	a, root := codingFixture(t)
	if e := os.WriteFile(filepath.Join(root, ".gitattributes"), []byte("chosen.txt text eol=crlf\nnew.dat filter=unsafe\n"), 0644); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(filepath.Join(root, "chosen.txt"), []byte("base\r\n"), 0644); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(filepath.Join(root, "new.dat"), []byte("not canonical\n"), 0644); e != nil {
		t.Fatal(e)
	}
	cmd := protocol.Command{ID: "crlf-filter", Workflow: &protocol.WorkflowCommand{Scope: "uncommitted", Paths: []string{"chosen.txt", "new.dat"}}}
	copy, e := a.prepareReviewCopy(context.Background(), cmd)
	if e != nil {
		t.Fatal(e)
	}
	defer func() { os.RemoveAll(copy.Dir); copy.Owner.Close() }()
	_, count, e := copy.BuildTask(context.Background(), cmd.Workflow)
	if e != nil || count != 0 || copy.Excluded["new.dat"] == "" {
		t.Fatalf("count=%d excluded=%v err=%v", count, copy.Excluded, e)
	}
}

func TestReviewCleanupPreservesActiveOwner(t *testing.T) {
	dir, e := os.MkdirTemp("", "ccdp-review-")
	if e != nil {
		t.Fatal(e)
	}
	defer os.RemoveAll(dir)
	owner, e := review.OwnDirectory(dir)
	if e != nil {
		t.Fatal(e)
	}
	review.CleanAbandoned()
	if _, e = os.Stat(dir); e != nil {
		t.Fatal("removed live review", e)
	}
	owner.Close()
	review.CleanAbandoned()
	if _, e = os.Stat(dir); !os.IsNotExist(e) {
		t.Fatal("orphan not removed", e)
	}
}

func TestReviewSaveRetryDoesNotRunModel(t *testing.T) {
	a, _ := codingFixture(t)
	a.mu.Lock()
	dir := filepath.Join(a.services.cfg.SessionDir, a.conversation.sessionID, "reviews")
	a.mu.Unlock()
	if e := os.MkdirAll(filepath.Dir(dir), 0700); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(dir, []byte("block directory"), 0600); e != nil {
		t.Fatal(e)
	}
	a.reviewService().PutPending("retry", pendingReview{Row: session.ReviewRecorded{ID: "retry", Status: "success"}, Text: "report body"})
	if e := a.saveReview("retry"); e == nil {
		t.Fatal("save should fail")
	}
	out, e := a.readReviews(&protocol.WorkflowCommand{Action: "report", ID: "retry"})
	if e != nil || !strings.Contains(out, "report body") {
		t.Fatal(out, e)
	}
	if e = os.Remove(dir); e != nil {
		t.Fatal(e)
	}
	if e = a.saveReview("retry"); e != nil {
		t.Fatal(e)
	}
	out, e = a.readReviews(&protocol.WorkflowCommand{Action: "report", ID: "retry"})
	if e != nil || out != "report body" {
		t.Fatal(out, e)
	}
}

func TestReviewSelectionAdmittedBeforeContextQuota(t *testing.T) {
	a, root := codingFixture(t)
	_ = os.WriteFile(filepath.Join(root, "chosen.txt"), []byte("changed\n"), 0644)
	_ = os.WriteFile(filepath.Join(root, "aaa-unselected"), []byte(strings.Repeat("x", 4096)), 0644)
	a.mu.Lock()
	a.services.cfg.Review = config.ReviewConfig{FileBytes: 1024, TotalBytes: 1024, MaxPaths: 1}
	a.mu.Unlock()
	cmd := protocol.Command{ID: "quota", Workflow: &protocol.WorkflowCommand{Scope: "uncommitted", Paths: []string{"chosen.txt"}}}
	r, err := a.prepareReviewCopy(context.Background(), cmd)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { os.RemoveAll(r.Dir); r.Owner.Close() }()
	_, count, err := r.BuildTask(context.Background(), cmd.Workflow)
	if err != nil || count != 1 || !r.Retained["chosen.txt"] || r.OmittedContext == 0 || r.ExcludedCount != 0 {
		t.Fatal(count, r.Retained, r.Excluded, err)
	}
	if r.Total != int64(len("base\nchanged\n")) {
		t.Fatal("bytes counted before retention", r.Total)
	}
}

func TestReviewPairExclusionNeverCreatesFalseDeletion(t *testing.T) {
	a, root := codingFixture(t)
	_ = os.WriteFile(filepath.Join(root, "chosen.txt"), []byte("binary\x00data"), 0644)
	cmd := protocol.Command{ID: "pair", Workflow: &protocol.WorkflowCommand{Scope: "uncommitted", Paths: []string{"chosen.txt"}}}
	r, err := a.prepareReviewCopy(context.Background(), cmd)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { os.RemoveAll(r.Dir); r.Owner.Close() }()
	_, count, err := r.BuildTask(context.Background(), cmd.Workflow)
	if err != nil || count != 0 {
		t.Fatal(count, err)
	}
	for _, side := range []string{"before", "after"} {
		if _, err = os.Stat(filepath.Join(r.Dir, side, "chosen.txt")); !os.IsNotExist(err) {
			t.Fatal("half pair retained", err)
		}
	}
}

func TestReviewFilterExclusionDoesNotConsumeContextQuota(t *testing.T) {
	a, root := codingFixture(t)
	for path, data := range map[string]string{"chosen.txt": "filtered\n", ".gitattributes": "chosen.txt filter=custom\n", "context.txt": "context\n"} {
		if err := os.WriteFile(filepath.Join(root, path), []byte(data), 0644); err != nil {
			t.Fatal(err)
		}
	}
	a.services.cfg.Review = config.ReviewConfig{FileBytes: 1024, TotalBytes: 1024, MaxPaths: 2}
	r, err := a.prepareReviewCopy(context.Background(), protocol.Command{ID: "filter-quota", Workflow: &protocol.WorkflowCommand{Scope: "uncommitted", Paths: []string{"chosen.txt"}}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { os.RemoveAll(r.Dir); r.Owner.Close() }()
	if r.Retained["chosen.txt"] || !r.Retained["context.txt"] || !strings.Contains(r.Excluded["chosen.txt"], "filter") {
		t.Fatal(r.Retained, r.Excluded)
	}
}

func TestPartialReviewIsNotAnExecutionError(t *testing.T) {
	a, root := codingFixture(t)
	_ = os.WriteFile(filepath.Join(root, "chosen.txt"), []byte("binary\x00data"), 0644)
	out, outcome, err := a.runReviewWith(context.Background(), protocol.Command{ID: "partial", Workflow: &protocol.WorkflowCommand{Scope: "uncommitted", Paths: []string{"chosen.txt"}}}, nil)
	if err != nil || outcome != protocol.OutcomePartial || !strings.Contains(out, "未覆盖") {
		t.Fatal(outcome, err, out)
	}
}

func TestReviewKeepsOrdinaryTools(t *testing.T) {
	a, _ := codingFixture(t)
	cfg, opts, err := childOptionsFromParent(a, childPurposeReview)
	if err != nil {
		t.Fatal(err)
	}
	bindReviewInstructions(&cfg)
	child, err := newAgentWithOptions(&cfg, nil, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer child.Close()
	view, err := child.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(view.Catalog)
	if !strings.Contains(string(b), `"id":"Bash"`) {
		t.Fatal("review lost Bash", string(b))
	}
	if !opts.AllowedTools["Bash"] || !opts.AllowedTools["Write"] || !opts.AllowedTools["SendMessage"] {
		t.Fatal("review lost ordinary task tools")
	}
}

func TestRegressionCleanSymlinkReview(t *testing.T) {
	a, root := codingFixture(t)
	if err := os.Symlink("chosen.txt", filepath.Join(root, "link.txt")); err != nil {
		t.Fatal(err)
	}
	git(t, root, "add", "link.txt")
	git(t, root, "commit", "-qm", "link")
	out, outcome, err := a.runReviewWith(context.Background(), protocol.Command{ID: "audit-link", Workflow: &protocol.WorkflowCommand{Scope: "uncommitted"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if outcome != protocol.OutcomeSuccess {
		t.Fatalf("clean repository got %s: %s", outcome, out)
	}
}

func TestRegressionSelectedReviewContextQuota(t *testing.T) {
	a, root := codingFixture(t)
	if err := os.WriteFile(filepath.Join(root, "chosen.txt"), []byte("changed\n"), 0644); err != nil {
		t.Fatal(err)
	}
	a.services.cfg.Review = config.ReviewConfig{FileBytes: 1024, TotalBytes: 1024, MaxPaths: 1}
	out, outcome, err := a.runReviewWith(context.Background(), protocol.Command{ID: "audit-quota", Workflow: &protocol.WorkflowCommand{Scope: "uncommitted", Paths: []string{"chosen.txt"}}}, func(context.Context, config.Config, Options, string) (string, error) {
		return "selected file reviewed", nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if outcome != protocol.OutcomeSuccess {
		t.Fatalf("fully reviewed selected file got %s: %s", outcome, out)
	}
}

func TestRegressionNoopWriteDoesNotBlockRewind(t *testing.T) {
	a, root := codingFixture(t)
	ctx := context.Background()
	point, err := a.captureRecoveryPoint(ctx, "noop-turn", "same content")
	if err != nil {
		t.Fatal(err)
	}
	toolCtx := a.services.resources.Context(ctx, root, a.services.sandbox)
	toolCtx.BeforeWrite = a.beforeCodingWrite
	toolCtx.Args = map[string]any{"file_path": "chosen.txt"}
	if _, err = executeToolText(tools.NewReadTool(), toolCtx); err != nil {
		t.Fatal(err)
	}
	toolCtx.Args = map[string]any{"file_path": "chosen.txt", "content": "base\n"}
	if _, err = executeToolText(tools.NewWriteTool(), toolCtx); err != nil {
		t.Fatal(err)
	}
	if err = a.sealRecoveryPoint(context.Background(), point); err != nil {
		t.Fatal(err)
	}
	current, err := a.captureCoding(ctx)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := a.inverseMutationPlan(point, current, nil)
	if err != nil {
		t.Fatalf("no-op successful write blocks rewind: %v", err)
	}
	if len(plan.Edits) != 0 {
		t.Fatalf("no-op write produced edits: %+v", plan.Edits)
	}
}

func TestReviewUsesTaskPolicyAndAdmission(t *testing.T) {
	parent, workspace := codingFixture(t)
	parent.services.supervisor.Directory().SetInteractive(true)
	external := t.TempDir()
	path := filepath.Join(external, "context.txt")
	if err := os.WriteFile(path, []byte("external context"), 0600); err != nil {
		t.Fatal(err)
	}
	var taskAllowed map[string]bool
	for _, purpose := range []string{childPurposeTask, childPurposeReview} {
		cfg, opts, lease, catalog, err := testPrepare(parent.services.supervisor, parent, purpose, "")
		if err != nil {
			t.Fatal(err)
		}
		defer lease.Close()
		if purpose == childPurposeTask {
			taskAllowed = opts.AllowedTools
		} else {
			bindReviewInstructions(&cfg)
			if !reflect.DeepEqual(taskAllowed, opts.AllowedTools) {
				t.Fatal("review has a special tool allowlist")
			}
		}
		if cfg.Workspace != workspace || opts.NonInteractive || opts.ReadOnlyWorkspace {
			t.Fatalf("%s changed workspace or interaction policy", purpose)
		}
		child, err := (childFactory{config: cfg, options: opts, tools: catalog}).openAgent(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer child.Close()
		toolLease := child.services.registry.Acquire()
		for _, name := range []string{"Read", "Bash", "Write", "WebFetch", "SendMessage"} {
			call := messages.ToolCall{Name: name}
			if _, reason, _, denied := child.hardAdmitTool(call, toolJournalContext{toolLease: toolLease}); denied {
				t.Fatalf("%s denied %s: %s", purpose, name, reason)
			}
		}
		call := messages.ToolCall{Name: "Read", Arguments: map[string]any{"file_path": path}}
		tctx := child.buildToolContext(call, context.Background(), *child.services.cfg, child.services.sandbox, child.services.resources, nil)
		if out, err := executeToolText(tools.NewReadTool(), tctx); err != nil || !strings.Contains(out, "external context") {
			t.Fatalf("%s cannot read ordinary external context: %q %v", purpose, out, err)
		}
		// Interactive reviews may request additional authority through the same
		// approval flow as tasks; this must not silently grant it.
		call = messages.ToolCall{Name: "Write", Arguments: map[string]any{"file_path": path, "content": "changed"}}
		tool, _ := child.services.registry.Get("Write")
		_, requested, _, err := child.toolCapabilityPolicy(call, tool)
		if err != nil || len(requested) != 1 || requested[0].Kind != "directory" {
			t.Fatalf("%s capability approval: %v, %v", purpose, requested, err)
		}
		if _, err := child.services.sandbox.ResolveWrite(path); err == nil {
			t.Fatal("capability request granted itself")
		}
		// Task-wide restrictions continue to apply to reviews too.
		if denied, _ := ChildToolGate(child, messages.ToolCall{Name: "SpawnAgent"}, tools.NewReadTool()); !denied {
			t.Fatal("review bypassed the ordinary nested task restriction")
		}
		child.services.sandbox.AddDisallowedDir(external)
		tctx.Sandbox = child.services.sandbox.Snapshot()
		if _, err := executeToolText(tools.NewReadTool(), tctx); err == nil {
			t.Fatal("explicit read denial was bypassed")
		}
	}
}

func TestRegressionSelectedOpaqueRewind(t *testing.T) {
	a, root := codingFixture(t)
	point, err := a.captureRecoveryPoint(context.Background(), "turn-audit", "before")
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(root, "chosen.txt"), []byte("external\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err = a.sealRecoveryPoint(context.Background(), point); err != nil {
		t.Fatal(err)
	}
	current, err := a.captureCoding(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	full, err := a.inverseMutationPlan(point, current, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(full.Edits) != 1 || full.Edits[0].Conflict == "" {
		t.Fatalf("missing full conflict: %+v", full)
	}
	selected, err := a.inverseMutationPlan(point, current, []string{"chosen.txt"})
	if err != nil {
		t.Fatalf("selected conflict must remain resolvable: %v", err)
	}
	if len(selected.Edits) != 1 || selected.Edits[0].Conflict == "" {
		t.Fatalf("missing selected conflict: %+v", selected)
	}
}

func TestRegressionCodeRestoreRetryPreservesNewConversation(t *testing.T) {
	a, root := codingFixture(t)
	ctx := context.Background()
	point, err := a.captureRecoveryPoint(ctx, "audit-point", "before")
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(root, "chosen.txt"), []byte("changed\n"), 0644); err != nil {
		t.Fatal(err)
	}
	out, err := runCoding(t, a, protocol.WorkflowCommand{Kind: protocol.WorkflowRestore, Action: "prepare", ID: point.ID, Mode: "code", Scope: "snapshot"})
	if err != nil {
		t.Fatal(err)
	}
	id := deliveryID(t, out)
	tc := a.services.resources.Context(ctx, root, a.services.sandbox)
	tc.Args = map[string]any{"command": "sleep 30", "background": true}
	result, err := executeToolResult(tools.NewBashTool(), tc)
	if err != nil {
		t.Fatal(err)
	}
	var proc struct {
		ID string `json:"process_id"`
	}
	if err = json.Unmarshal(result.Data, &proc); err != nil {
		t.Fatal(err)
	}
	_, err = runCoding(t, a, protocol.WorkflowCommand{Kind: protocol.WorkflowRestore, Action: "apply", ID: id})
	if err == nil || !strings.Contains(err.Error(), "stop managed") {
		t.Fatalf("expected active process guard: %v", err)
	}
	if err = a.appendHistory(messages.Message{Role: messages.RoleUser, Content: "KEEP_NEW_CONVERSATION"}); err != nil {
		t.Fatal(err)
	}
	tc.Args = map[string]any{"action": "stop", "id": proc.ID}
	if _, err = executeToolText(tools.NewProcessTool(), tc); err != nil {
		t.Fatal(err)
	}
	if _, err = runCoding(t, a, protocol.WorkflowCommand{Kind: protocol.WorkflowRestore, Action: "apply", ID: id}); err != nil {
		t.Fatal(err)
	}
	for _, m := range a.History() {
		if m.Content == "KEEP_NEW_CONVERSATION" {
			return
		}
	}
	t.Fatal("code-only restore retry erased a later conversation message")
}

func TestRegressionReviewFromRepositorySubdirectory(t *testing.T) {
	a, root := codingFixture(t)
	sub := filepath.Join(root, "pkg")
	if err := os.Mkdir(sub, 0755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(sub, "a.go")
	if err := os.WriteFile(path, []byte("package a\n"), 0644); err != nil {
		t.Fatal(err)
	}
	git(t, root, "add", "pkg/a.go")
	git(t, root, "commit", "-qm", "package")
	if err := os.WriteFile(path, []byte("package b\n"), 0644); err != nil {
		t.Fatal(err)
	}
	cfg := a.services.cfg.Clone()
	cfg.Workspace = sub
	cfg.SessionDir = t.TempDir()
	cfg.SessionID = ""
	child, err := testNew(t, &cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer child.Close()
	called := false
	out, _, err := child.runReviewWith(context.Background(), protocol.Command{ID: "audit-subdir", Workflow: &protocol.WorkflowCommand{Scope: "uncommitted"}}, func(context.Context, config.Config, Options, string) (string, error) {
		called = true
		return "reviewed", nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !called {
		t.Fatalf("modified file not reviewed from subdirectory: %s", out)
	}
}

func TestRegressionInterleavedReasoningNotPrematurelyCompleted(t *testing.T) {
	tr := &sessionview.Transcript{}
	ev := protocol.EventView{Kind: protocol.EventReasoning, TurnID: "1", Text: "first thought"}
	tr.Event(ev)
	tr.Event(protocol.EventView{Kind: protocol.EventStream, TurnID: "1", Text: "interim answer"})
	ev.Text = "later thought"
	tr.Event(ev)
	got := tr.EventItem(ev)
	if got.Status != "streaming" {
		t.Fatalf("live reasoning has immutable completed status: %+v", got)
	}
}

func TestCodeRestoreRecoveryKeepsCurrentConversation(t *testing.T) {
	a, root := codingFixture(t)
	point, err := a.captureRecoveryPoint(context.Background(), "restore-retry", "before")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "chosen.txt")
	if err = os.WriteFile(path, []byte("changed\n"), 0644); err != nil {
		t.Fatal(err)
	}
	out, err := runCoding(t, a, protocol.WorkflowCommand{Kind: protocol.WorkflowRestore, Action: "prepare", ID: point.ID, Mode: "code", Scope: "snapshot"})
	if err != nil {
		t.Fatal(err)
	}
	id := deliveryID(t, out)
	if err = os.WriteFile(path, []byte("external\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err = runCoding(t, a, protocol.WorkflowCommand{Kind: protocol.WorkflowRestore, Action: "apply", ID: id}); err == nil {
		t.Fatal("stale plan applied")
	}
	if err = a.appendHistory(messages.Message{Role: messages.RoleUser, Content: "KEEP_LATER_MESSAGE"}); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, []byte("changed\n"), 0644); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if _, err = runCoding(t, a, protocol.WorkflowCommand{Kind: protocol.WorkflowRestore, Action: "recover", ID: id}); err != nil {
			t.Fatal(err)
		}
	}
	found, notices := false, 0
	for _, m := range a.History() {
		if m.Content == "KEEP_LATER_MESSAGE" {
			found = true
		}
		if m.ID == "restore-notice-"+id {
			notices++
		}
	}
	if !found || notices != 1 {
		t.Fatalf("found current message=%v, restore notices=%d", found, notices)
	}
}

// workflowTestSetup runs the real runtime workflow worker against commands
// found on a test-only PATH. The scripts never touch a repository or a
// network; they only append their argv and print bounded markers.
type workflowTestSetup struct {
	ag  *Agent
	log string
}

func newWorkflowTestSetup(t *testing.T, permission permissions.Mode, deny []string, gitScript, ghScript string) workflowTestSetup {
	t.Helper()
	return newWorkflowTestSetupAt(t, t.TempDir(), permission, deny, "", gitScript, ghScript)
}

func newWorkflowTestSetupAt(t *testing.T, workspace string, permission permissions.Mode, deny []string, ready, gitScript, ghScript string) workflowTestSetup {
	t.Helper()
	fakeBin := filepath.Join(workspace, "bin")
	if err := os.Mkdir(fakeBin, 0o700); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(workspace, "workflow.log")
	writeWorkflowExecutable(t, filepath.Join(fakeBin, "git"), gitScript)
	writeWorkflowExecutable(t, filepath.Join(fakeBin, "gh"), ghScript)

	cfg := config.Default()
	cfg.Workspace = workspace
	cfg.SessionDir = filepath.Join(workspace, "sessions")
	cfg.BaseURL = "http://127.0.0.1:1/unreachable"
	cfg.APIKey = "workflow-test-key"
	cfg.PermissionMode = string(permission)
	cfg.AlwaysDeny = append([]string(nil), deny...)
	cfg.EnableGuardian = config.BoolPtr(false)
	cfg.EnableProjectMemory = false
	cfg.MCPServers = nil

	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CCDP_WORKFLOW_LOG", logPath)
	if ready != "" {
		t.Setenv("CCDP_WORKFLOW_READY", ready)
	}

	ag, err := testNew(t, &cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = ag.CloseContext(context.Background()) })
	return workflowTestSetup{ag: ag, log: logPath}
}

func writeWorkflowExecutable(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("#!/bin/sh\nset -eu\n"+body+"\n"), 0o700); err != nil {
		t.Fatalf("write fake executable %s: %v", path, err)
	}
}

func workflowCommand(a *Agent, id protocol.CommandID, kind protocol.WorkflowKind, message string) protocol.Command {
	return protocol.NewRunWorkflow(id, protocol.SessionID(a.SessionID()), kind, message)
}

func submitWorkflow(t *testing.T, a *Agent, cmd protocol.Command) {
	t.Helper()
	receipt, err := a.Submit(context.Background(), cmd)
	if err != nil {
		t.Fatalf("submit %s: %v", cmd.ID, err)
	}
	if receipt.Status != protocol.ReceiptScheduled {
		t.Fatalf("submit %s receipt=%+v, want scheduled", cmd.ID, receipt)
	}
}

type workflowFacts struct {
	scheduled []session.CommandScheduled
	completed []session.CommandCompleted
}

func readWorkflowFacts(t *testing.T, a *Agent, id protocol.CommandID) workflowFacts {
	t.Helper()
	p := a.persistenceHandle()
	if p == nil {
		t.Fatal("workflow test requires session persistence")
	}
	records, err := p.Read(session.Beginning)
	if err != nil {
		t.Fatalf("read workflow facts: %v", err)
	}
	var facts workflowFacts
	for _, record := range records {
		switch event := record.Event.(type) {
		case session.CommandScheduled:
			if event.CommandID == string(id) {
				facts.scheduled = append(facts.scheduled, event)
			}
		case *session.CommandScheduled:
			if event != nil && event.CommandID == string(id) {
				facts.scheduled = append(facts.scheduled, *event)
			}
		case session.CommandCompleted:
			if event.CommandID == string(id) {
				facts.completed = append(facts.completed, event)
			}
		case *session.CommandCompleted:
			if event != nil && event.CommandID == string(id) {
				facts.completed = append(facts.completed, *event)
			}
		}
	}
	return facts
}

func waitWorkflowCompleted(t *testing.T, a *Agent, id protocol.CommandID) session.CommandCompleted {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		facts := readWorkflowFacts(t, a, id)
		if len(facts.completed) > 0 {
			if len(facts.scheduled) != 1 || len(facts.completed) != 1 {
				t.Fatalf("workflow %s durable boundary scheduled=%d completed=%d", id, len(facts.scheduled), len(facts.completed))
			}
			return facts.completed[0]
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("workflow %s did not complete", id)
	return session.CommandCompleted{}
}

func readWorkflowLog(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatalf("read workflow log: %v", err)
	}
	text := strings.TrimSpace(string(data))
	if text == "" {
		return nil
	}
	return strings.Split(text, "\n")
}

func TestCommandRunWorkflowDeniedDoesNotMutate(t *testing.T) {
	t.Run("hard deny", func(t *testing.T) {
		setup := newWorkflowTestSetup(t, permissions.ModeAuto, []string{"Bash"},
			`printf 'git %s\n' "$*" >> "$CCDP_WORKFLOW_LOG"`,
			`printf 'gh %s\n' "$*" >> "$CCDP_WORKFLOW_LOG"`)
		cmd := workflowCommand(setup.ag, "workflow-denied", protocol.WorkflowReview, "must not run")
		submitWorkflow(t, setup.ag, cmd)
		deadline := time.Now().Add(10 * time.Second)
		for {
			result, err := setup.ag.ReadReviewOperation(context.Background(), cmd.ID)
			if err != nil {
				t.Fatal(err)
			}
			if result.Complete {
				if result.Status != "failed" || !strings.Contains(result.Error, "always_deny") {
					t.Fatalf("denied completion=%+v", result)
				}
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for denied review workflow: %+v", result)
			}
			time.Sleep(10 * time.Millisecond)
		}
		if got := readWorkflowLog(t, setup.log); len(got) != 0 {
			t.Fatalf("hard-denied workflow mutated: %q", got)
		}
	})
}

func TestGitHubEnvironmentOptsInOnlyGitHubTokens(t *testing.T) {
	entries := []string{
		"PATH=/usr/bin",
		"GH_TOKEN=gh-secret",
		"GITHUB_TOKEN=github-secret",
		"GITHUB_PAT=pat-secret",
		"OTHER_SECRET=other-secret",
	}
	got := execution.SanitizedEnvironmentFor(execution.EnvironmentGitHub, entries)
	joined := strings.Join(got, "\n")
	for _, want := range []string{"GH_TOKEN=gh-secret", "GITHUB_TOKEN=github-secret", "PATH=/usr/bin"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("GitHub environment omitted %q: %q", want, joined)
		}
	}
	for _, forbidden := range []string{"GITHUB_PAT=pat-secret", "OTHER_SECRET=other-secret"} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("GitHub environment leaked %q: %q", forbidden, joined)
		}
	}
}

// git runs a git command in dir for test setup.
func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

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
