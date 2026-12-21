package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"ccdp/internal/config"
	"ccdp/internal/messages"
	"ccdp/internal/permissions"
	"ccdp/internal/protocol"
	"ccdp/internal/review"
	"ccdp/internal/session"
	"ccdp/internal/session/archive"
	"ccdp/internal/tools"
)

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
	r := &managedRun{parent: a, done: done, cancel: func() {}, opts: Options{Permissions: permissions.NewManager(permissions.ModeManual, permissions.Policy{})},
		fact: session.ChildRunRecorded{Child: protocol.ChildSession{SessionID: sid, ParentSessionID: protocol.SessionID(a.SessionID()), Purpose: childPurposeReview, Run: protocol.RunView{ID: "approval-review", Status: "starting", WaitPolicy: "observe"}}}}
	a.services.supervisor.directory.Restore(r.fact.Child, r, true)
	defer func() {
		a.services.supervisor.directory.Forget(sid)
	}()
	a.mu.Lock()
	a.decisions.pendingApproval = &protocol.ApprovalView{ID: "main-decision", Tool: "Bash"}
	a.mu.Unlock()
	result := make(chan error, 1)
	go func() {
		result <- a.services.supervisor.authorizeReviewGit(r, ctx, map[string]any{"command": "requires-explicit-approval"})
	}()
	var approvalID string
	for approvalID == "" {
		if ctx.Err() != nil {
			t.Fatal(ctx.Err())
		}
		r.mu.Lock()
		if r.fact.Child.Approval != nil {
			approvalID = r.fact.Child.Approval.ID
		}
		r.mu.Unlock()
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
	state := a.codingState()
	state.pendingReviews = map[string]pendingReview{"retry": {row: session.ReviewRecorded{ID: "retry", Status: "success"}, text: "report body"}}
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

func TestRegressionCheckCannotExpandDelivery(t *testing.T) {
	a, root := codingFixture(t)
	if err := os.WriteFile(filepath.Join(root, "chosen.txt"), []byte("chosen\n"), 0644); err != nil {
		t.Fatal(err)
	}
	a.services.cfg.Delivery.Checks = []config.DeliveryCheck{{Name: "stage-generated", Argv: []string{"/bin/sh", "-c", "printf 'generated\\n' > generated.txt && git add generated.txt"}}}
	head := git(t, root, "rev-parse", "HEAD")
	out, err := runCoding(t, a, protocol.WorkflowCommand{Kind: protocol.WorkflowCommitPushPR, Action: "prepare", Message: "chosen only", Mode: "commit", Paths: []string{"chosen.txt"}})
	if err != nil {
		t.Fatal(err)
	}
	id := deliveryID(t, out)
	for _, action := range []string{"apply", "resume"} {
		_, err = runCoding(t, a, protocol.WorkflowCommand{Kind: protocol.WorkflowCommitPushPR, Action: action, ID: id})
		if err == nil || !strings.Contains(err.Error(), "checks changed candidate index") {
			t.Fatalf("%s should reject expanded index, got %v", action, err)
		}
		if got := git(t, root, "rev-parse", "HEAD"); got != head {
			t.Fatalf("%s changed HEAD: %s", action, got)
		}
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
	parent.services.supervisor.directory.SetInteractive(true)
	external := t.TempDir()
	path := filepath.Join(external, "context.txt")
	if err := os.WriteFile(path, []byte("external context"), 0600); err != nil {
		t.Fatal(err)
	}
	var taskAllowed map[string]bool
	for _, purpose := range []string{childPurposeTask, childPurposeReview} {
		cfg, opts, lease, catalog, hooks, err := parent.services.supervisor.prepare(parent, purpose, "")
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
		child, err := (childFactory{config: cfg, options: opts, tools: catalog, preHooks: hooks}).openAgent(context.Background())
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
