package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ccdp/internal/config"
	"ccdp/internal/execution"
	"ccdp/internal/messages"
	"ccdp/internal/permissions"
	"ccdp/internal/protocol"
	"ccdp/internal/session"
	"ccdp/internal/sessionview"
	"ccdp/internal/tools"
)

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
