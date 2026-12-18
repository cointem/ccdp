package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ccdp/internal/config"
	"ccdp/internal/protocol"
)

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
