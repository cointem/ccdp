package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ccdp/internal/config"
	"ccdp/internal/protocol"
	"ccdp/internal/session"
	"ccdp/internal/session/archive"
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
	resolved, e := a.codingState().store.Resolve(plan, map[string]string{"chosen.txt": "target"})
	if e != nil {
		t.Fatal(e)
	}
	if _, e = a.codingState().store.Apply(context.Background(), resolved, a.services.sandbox); e != nil {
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
