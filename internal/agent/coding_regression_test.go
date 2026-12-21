package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"ccdp/internal/config"
	"ccdp/internal/delivery"
	"ccdp/internal/fsops"
	"ccdp/internal/protocol"
	"ccdp/internal/review"
	"ccdp/internal/session"
	"ccdp/internal/workspace"
)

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
	snap, err := a.codingState().store.CapturePaths(context.Background(), dir, []string{"file"}, policy)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	close(done)
	r := &managedRun{done: done, fact: session.ChildRunRecorded{Child: protocol.ChildSession{SessionID: "recovery-child", Workspace: dir, MergeStatus: "merged", ResultSnapshotID: snap.ID, Run: protocol.RunView{Status: "succeeded"}}}}
	a.services.supervisor.directory.Restore(r.fact.Child, r, true)
	t.Cleanup(func() {
		a.services.supervisor.directory.Forget("recovery-child")
	})
	lock, err := fsops.LeaseWorkspace(dir)
	if err != nil {
		t.Fatal(err)
	}
	a.services.supervisor.cleanupMergedWorkspaces()
	if _, err = os.Stat(path); err != nil {
		t.Fatal("removed active workspace", err)
	}
	lock.Close()
	if err = os.WriteFile(path, []byte("new user edit"), 0600); err != nil {
		t.Fatal(err)
	}
	a.services.supervisor.cleanupMergedWorkspaces()
	if _, err = os.Stat(path); err != nil {
		t.Fatal("removed newer edits", err)
	}
	if err = os.WriteFile(path, []byte("saved"), 0600); err != nil {
		t.Fatal(err)
	}
	a.services.supervisor.cleanupMergedWorkspaces()
	if _, err = os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("merged crash residue retained", err)
	}
}

func TestPartialChildMergeRetainsUnmergedWork(t *testing.T) {
	f := &fakeLLM{script: []string{"tool:Read|file_path=a.txt", "tool:Write|file_path=a.txt;content=child a", "tool:Read|file_path=b.txt", "tool:Write|file_path=b.txt;content=child b", "text:done"}}
	a, _ := newTestAgent(t, f)
	root := a.services.cfg.Workspace
	git(t, root, "init", "-q")
	git(t, root, "config", "user.name", "Test")
	git(t, root, "config", "user.email", "test@example.invalid")
	for _, name := range []string{"a.txt", "b.txt"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("base"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	git(t, root, "add", ".")
	git(t, root, "-c", "commit.gpgsign=false", "commit", "-qm", "base")
	results, err := runTestChildren(a, []childTask{{Description: "edit both files", Role: "worker", WorkspaceMode: "isolated"}}, "partial-merge")
	if err != nil || len(results) != 1 || results[0].Error != "" {
		t.Fatal(results, err)
	}
	rows, err := a.Sessions().ListChildren(context.Background())
	if err != nil || len(rows) != 1 {
		t.Fatal(rows, err)
	}
	row := rows[0]
	t.Cleanup(func() { _ = a.removeChildWorkspace(context.Background(), row.Workspace) })
	for i, paths := range [][]string{{"a.txt"}, nil} {
		out, err := runCoding(t, a, protocol.WorkflowCommand{Kind: protocol.WorkflowMerge, Action: "prepare", ID: string(row.SessionID), Paths: paths})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = runCoding(t, a, protocol.WorkflowCommand{Kind: protocol.WorkflowMerge, Action: "apply", ID: deliveryID(t, out)}); err != nil {
			t.Fatal(err)
		}
		_, err = os.Stat(row.Workspace)
		if i == 0 && err != nil {
			t.Fatal("partial merge retired workspace", err)
		}
		if i == 1 && !os.IsNotExist(err) {
			t.Fatal("full merge retained workspace", err)
		}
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

func TestDeliveryIndexLockRecoveryPreservesForeignLocks(t *testing.T) {
	index := filepath.Join(t.TempDir(), "index")
	lock, err := delivery.CreateIndexLock(index, "plan")
	if err != nil {
		t.Fatal(err)
	}
	if lock.Name() != index+".ccdp-plan.lock" {
		t.Fatalf("delivery lock hid the plan id: %s", lock.Name())
	}
	if _, err = lock.WriteString("candidate index"); err != nil {
		t.Fatal(err)
	}
	lock.Close() // simulate the process exiting without cleanup
	if err = delivery.RecoverIndexLock(index, "plan"); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(index + ".lock"); !os.IsNotExist(err) {
		t.Fatal("owned lock retained", err)
	}
	if err = os.WriteFile(index+".lock", []byte("other Git"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = delivery.RecoverIndexLock(index, "plan"); err != nil {
		t.Fatal(err)
	}
	if _, err = delivery.CreateIndexLock(index, "plan"); err == nil {
		t.Fatal("replaced foreign lock")
	}
	b, err := os.ReadFile(index + ".lock")
	if err != nil || string(b) != "other Git" {
		t.Fatal("foreign lock changed", err)
	}
	for _, id := range []string{"", ".", "..", "../../outside", `..\outside`, "bad\x00id"} {
		if f, err := delivery.CreateIndexLock(index, id); err == nil {
			f.Close()
			t.Fatalf("accepted invalid plan id %q", id)
		}
		if err := delivery.RecoverIndexLock(index, id); err == nil {
			t.Fatalf("accepted invalid recovery plan id %q", id)
		}
	}
}

func TestDeliveryResumeReusesCandidate(t *testing.T) {
	a, root := codingFixture(t)
	a.mu.Lock()
	a.services.cfg.Delivery.Checks = []config.DeliveryCheck{{Name: "retry", Argv: []string{"sh", "-c", "test -f retry-marker || { touch retry-marker; exit 1; }"}}}
	a.mu.Unlock()
	if err := os.WriteFile(filepath.Join(root, "chosen.txt"), []byte("changed\n"), 0644); err != nil {
		t.Fatal(err)
	}
	out, err := runCoding(t, a, protocol.WorkflowCommand{Kind: protocol.WorkflowCommitPushPR, Action: "prepare", Message: "retry checks", Mode: "commit", Paths: []string{"chosen.txt"}})
	if err != nil {
		t.Fatal(err)
	}
	id := deliveryID(t, out)
	_, err = runCoding(t, a, protocol.WorkflowCommand{Kind: protocol.WorkflowCommitPushPR, Action: "apply", ID: id})
	if err == nil {
		t.Fatal("expected check failure")
	}
	state, err := a.deliveryStatus(id)
	if err != nil || state.Stage != "checking" || state.Candidate == "" {
		t.Fatal(state, err)
	}
	candidate := state.Candidate
	t.Cleanup(func() { _ = os.RemoveAll(candidate) })
	if _, err = runCoding(t, a, protocol.WorkflowCommand{Kind: protocol.WorkflowCommitPushPR, Action: "resume", ID: id}); err != nil {
		t.Fatal(err)
	}
	state, err = a.deliveryStatus(id)
	if err != nil || state.Candidate != candidate {
		t.Fatal("candidate changed", state, err)
	}
	if _, err = os.Stat(candidate); !os.IsNotExist(err) {
		t.Fatal("committed candidate retained", err)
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
	transcriptItems, _ := a.transcript.Snapshot()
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

func TestDeliveryFileDirectoryTransitions(t *testing.T) {
	for _, toDirectory := range []bool{false, true} {
		t.Run(map[bool]string{false: "directory-to-file", true: "file-to-directory"}[toDirectory], func(t *testing.T) {
			a, root, _, after := gitStructureFixture(t, toDirectory)
			out, err := runCoding(t, a, protocol.WorkflowCommand{
				Kind: protocol.WorkflowCommitPushPR, Action: "prepare", Message: "replace structure", Mode: "commit", Scope: "all",
			})
			if err != nil {
				t.Fatalf("prepare: %v", err)
			}
			out, err = runCoding(t, a, protocol.WorkflowCommand{Kind: protocol.WorkflowCommitPushPR, Action: "apply", ID: deliveryID(t, out)})
			if err != nil {
				t.Fatalf("apply: %v (%s)", err, out)
			}
			if got := git(t, root, "show", "HEAD:"+after); got != "after structure change\n" {
				t.Fatalf("wrong committed replacement: %q", got)
			}
			if got := git(t, root, "status", "--porcelain"); got != "" {
				t.Fatalf("published index differs from the worktree: %q", got)
			}
		})
	}
}
