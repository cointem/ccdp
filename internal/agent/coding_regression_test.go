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
