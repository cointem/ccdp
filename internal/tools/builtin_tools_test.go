package tools

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"ccdp/internal/protocol"
	"ccdp/internal/sandbox"
	"ccdp/internal/skills"
)

type agentToolDirectory struct {
	protocol.SessionDirectory
	row     protocol.ChildSession
	control protocol.AgentControl
}

func (d *agentToolDirectory) ListChildren(context.Context) ([]protocol.ChildSession, error) {
	return []protocol.ChildSession{d.row}, nil
}
func (d *agentToolDirectory) Control(_ context.Context, c protocol.AgentControl) (protocol.RunView, error) {
	d.control = c
	return d.row.Run, nil
}

func TestSpawnAgentDefaultsAndOverrides(t *testing.T) {
	for _, explicit := range []bool{false, true} {
		args := map[string]any{"task": "inspect"}
		role, workspace, contextMode := "worker", "shared", "fork"
		if explicit {
			role, workspace, contextMode = "explorer", "isolated", "fresh"
			args["role"], args["workspace"], args["context"] = role, workspace, contextMode
		}
		var got SpawnAgentRequest
		out, err := executeToolText(NewAgentTool("SpawnAgent"), &Context{Context: context.Background(), Args: args, SpawnAgent: func(task SpawnAgentRequest) (protocol.AgentReceipt, error) {
			got = task
			return protocol.AgentReceipt{AgentID: "child", Status: "accepted"}, nil
		}})
		if err != nil || got.Role != role || got.Workspace != workspace || got.Context != contextMode {
			t.Fatalf("%+v %v", got, err)
		}
		var receipt protocol.AgentReceipt
		if json.Unmarshal([]byte(out), &receipt) != nil || receipt.AgentID != "child" || receipt.Status != "accepted" || strings.Contains(out, "internal") || strings.Contains(out, "secret") {
			t.Fatal(out)
		}
	}
}
func TestWaitAgentContract(t *testing.T) {
	if len(NewAgentTool("WaitAgent").Parameters()["properties"].(map[string]any)) != 0 {
		t.Fatal("wait exposes target or timeout")
	}
	for _, reason := range []string{"collaboration", "attention", "user_input", "no_pending_work"} {
		out, err := executeToolText(NewAgentTool("WaitAgent"), &Context{Context: context.Background(), WaitAgentEvent: func(context.Context) (string, error) { return reason, nil }})
		if err != nil || out != `{"reason":"`+reason+`"}` {
			t.Fatalf("%s %v", out, err)
		}
	}
}
func TestWaitAgentPreservesCancellationAndDeadline(t *testing.T) {
	for _, deadline := range []bool{false, true} {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		if !deadline {
			cancel()
		}
		_, err := executeToolText(NewAgentTool("WaitAgent"), &Context{Context: ctx, WaitAgentEvent: func(ctx context.Context) (string, error) { <-ctx.Done(); return "", ctx.Err() }})
		cancel()
		want := context.Canceled
		if deadline {
			want = context.DeadlineExceeded
		}
		if !errors.Is(err, want) {
			t.Fatal(err)
		}
	}
}
func TestFollowupAndStopUseStableAgentIdentity(t *testing.T) {
	for _, name := range []string{"FollowupAgent", "StopAgent"} {
		d := &agentToolDirectory{row: protocol.ChildSession{Run: protocol.RunView{Status: "queued"}}}
		args := map[string]any{"agent_id": "child"}
		if name == "FollowupAgent" {
			args["task"] = "next"
		}
		out, err := executeToolText(NewAgentTool(name), &Context{Context: context.Background(), Args: args, Sessions: d, AgentCommandID: "command"})
		if err != nil || d.control.RunID != "" || d.control.SessionID != "child" {
			t.Fatalf("%s %+v %v", out, d.control, err)
		}
		if name == "FollowupAgent" && d.control.Action != "followup" {
			t.Fatal(d.control)
		}
	}
}
func TestSendMessageNeedsNoDirectoryControl(t *testing.T) {
	called := false
	_, err := executeToolText(NewAgentTool("SendMessage"), &Context{Context: context.Background(), Args: map[string]any{"agent_id": "parent", "text": "progress"}, SendAgentMessage: func(target, text string) error { called = target == "parent" && text == "progress"; return nil }})
	if err != nil || !called {
		t.Fatalf("%v %v", called, err)
	}
}
func TestAgentToolsRejectOldRunParameters(t *testing.T) {
	for _, name := range []string{"WaitAgent", "FollowupAgent", "StopAgent"} {
		_, err := executeToolText(NewAgentTool(name), &Context{Context: context.Background(), Args: map[string]any{"run_id": "old"}})
		if err == nil || !strings.Contains(err.Error(), "unknown parameter") {
			t.Fatalf("%s: %v", name, err)
		}
	}
}
func TestReadAgentAllowsBareAgentID(t *testing.T) {
	d := &agentToolDirectory{}
	var got protocol.AgentReadRequest
	out, err := executeToolText(NewAgentTool("ReadAgent"), &Context{Context: context.Background(), Args: map[string]any{"agent_id": "child"}, Sessions: d, ReadAgent: func(_ context.Context, req protocol.AgentReadRequest, _ int) (string, error) {
		got = req
		return "saved", nil
	}})
	if err != nil || out != "saved" || got.View != "" || got.AgentID != "child" {
		t.Fatalf("%+v %s %v", got, out, err)
	}
}
func TestListAgentsNeverReturnsReport(t *testing.T) {
	d := &agentToolDirectory{row: protocol.ChildSession{SessionID: "child", Name: "worker", Run: protocol.RunView{ID: "internal", Status: "succeeded", Output: strings.Repeat("report", 20000)}}}
	out, err := executeToolText(NewAgentTool("ListAgents"), &Context{Context: context.Background(), Sessions: d})
	if err != nil || strings.Contains(out, "report") || strings.Contains(out, "internal") || !strings.Contains(out, `"outcome":"succeeded"`) {
		t.Fatalf("%s %v", out, err)
	}
}

func TestRunCodeUnifiedResultExecutesOnce(t *testing.T) {
	for _, typed := range []bool{false, true} {
		calls := 0
		ctx := &Context{
			Args: map[string]any{"code": "text(1)", "timeout_ms": 1234},
			RunCode: func(code string, timeout time.Duration) (protocol.CodeResult, error) {
				calls++
				if code != "text(1)" || timeout != 1234*time.Millisecond {
					t.Fatalf("unexpected request: %q %s", code, timeout)
				}
				return protocol.CodeResult{Outputs: []json.RawMessage{json.RawMessage("1")}, Calls: 2}, nil
			},
		}
		var result protocol.CodeResult
		if typed {
			var err error
			executed, executeErr := (&RunCodeTool{}).Execute(ctx, ctx.Args)
			err = executeErr
			result = *executed.Code
			if err != nil {
				t.Fatal(err)
			}
		} else {
			out, err := executeToolText((&RunCodeTool{}), ctx)
			if err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal([]byte(out), &result); err != nil {
				t.Fatal(err)
			}
		}
		if calls != 1 || result.Calls != 2 || len(result.Outputs) != 1 || string(result.Outputs[0]) != "1" {
			t.Fatalf("calls=%d result=%+v", calls, result)
		}
	}
}

func TestRunCodeErrorsRemainInTypedResult(t *testing.T) {
	for _, ctx := range []*Context{
		{Args: map[string]any{"code": ""}},
		{Args: map[string]any{"code": "text(1)", "timeout_ms": 1}},
		{Args: map[string]any{"code": "text(1)"}},
		{Args: map[string]any{"code": "text(1)"}, RunCode: func(string, time.Duration) (protocol.CodeResult, error) {
			return protocol.CodeResult{}, errors.New("worker startup failed")
		}},
	} {
		out, err := executeToolText((&RunCodeTool{}), ctx)
		if err == nil || !json.Valid([]byte(out)) || !strings.Contains(out, err.Error()) {
			t.Fatalf("output=%q error=%v", out, err)
		}
	}
}

func TestCommandToolRunsWithArgsOnStdin(t *testing.T) {
	dir := t.TempDir()
	tool := NewCommandTool(
		"echo-name",
		"echo the name",
		`payload=$(cat); case "$payload" in *'"name":"world"'*) printf 'hello world\n';; *) exit 1;; esac`,
		nil,
	)
	ctx := scopedTestContext(t, dir)
	ctx.Args = map[string]any{"name": "world"}
	out, err := executeToolText(tool, ctx)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !strings.Contains(out, "hello world") {
		t.Errorf("unexpected output %q", out)
	}
}

func TestCommandToolFailureReported(t *testing.T) {
	dir := t.TempDir()
	tool := NewCommandTool("fail", "always fails", "exit 3", nil)
	ctx := scopedTestContext(t, dir)
	ctx.Args = map[string]any{}
	out, err := executeToolText(tool, ctx)
	if err == nil {
		t.Fatalf("nonzero exit must be a tool error")
	}
	if !strings.Contains(out, "failed") {
		t.Errorf("expected failure note, got %q", out)
	}
}

func TestCommandToolTimeout(t *testing.T) {
	dir := t.TempDir()
	tool := NewCommandTool("sleeper", "sleeps", "sleep 5", nil)
	ctx := scopedTestContext(t, dir)
	ctx.Args = map[string]any{}
	ctx.Timeout = 50 * time.Millisecond // much shorter than the 5s sleep
	out, err := executeToolText(tool, ctx)
	if err == nil {
		t.Fatalf("timeout must be a tool error")
	}
	if !strings.Contains(out, "timed out") {
		t.Errorf("expected timeout note, got %q", out)
	}
}

type goalControlStub struct {
	goal      *protocol.Goal
	err       error
	calls     int
	objective string
	budget    *int64
	status    string
	reason    string
}

func (s *goalControlStub) GetGoal() (*protocol.Goal, error) {
	s.calls++
	return s.goal, s.err
}
func (s *goalControlStub) CreateGoal(objective string, budget *int64) (*protocol.Goal, error) {
	s.calls++
	s.objective, s.budget = objective, budget
	return s.goal, s.err
}
func (s *goalControlStub) UpdateGoal(status, reason string) (*protocol.Goal, error) {
	s.calls++
	s.status, s.reason = status, reason
	return s.goal, s.err
}

func TestGoalToolsRoundTripAndMissingGoal(t *testing.T) {
	stub := &goalControlStub{goal: &protocol.Goal{ID: "goal-1", Objective: "Finish task", Status: protocol.GoalActive}}
	ctx := &Context{Goals: stub, Args: map[string]any{"objective": " Finish task ", "token_budget": json.Number("12345")}}
	out, err := executeToolText(NewCreateGoalTool(), ctx)
	if err != nil {
		t.Fatal(err)
	}
	if stub.objective != "Finish task" || stub.budget == nil || *stub.budget != 12345 {
		t.Fatalf("unexpected create: %+v", stub)
	}
	var got protocol.Goal
	if err := json.Unmarshal([]byte(out), &got); err != nil || got.ID != stub.goal.ID {
		t.Fatalf("output = %q, err = %v", out, err)
	}
	ctx.Args = map[string]any{"objective": "Finish task"}
	if _, err := executeToolText(NewCreateGoalTool(), ctx); err != nil || stub.budget != nil {
		t.Fatalf("omitted budget = %v, err = %v", stub.budget, err)
	}
	ctx.Args = nil
	stub.goal = nil
	if out, err := executeToolText(NewGetGoalTool(), ctx); err != nil || out != "null" {
		t.Fatalf("missing goal = %q, err = %v", out, err)
	}
	for _, status := range []string{"complete", "blocked", "paused"} {
		ctx.Args = map[string]any{"status": status, "reason": " verified reason "}
		if _, err := executeToolText(NewUpdateGoalTool(), ctx); err != nil {
			t.Fatal(err)
		}
		if stub.status != status || stub.reason != "verified reason" {
			t.Fatalf("unexpected update: %+v", stub)
		}
	}
}

func TestGoalToolsRejectInvalidInputBeforeControl(t *testing.T) {
	for _, budget := range []any{nil, 0, -1, 0.5, "100", json.Number("1.5"), json.Number("9223372036854775808"), math.Inf(1), math.NaN()} {
		stub := &goalControlStub{}
		if _, err := executeToolText(NewCreateGoalTool(), &Context{Goals: stub, Args: map[string]any{"objective": "task", "token_budget": budget}}); err == nil || stub.calls != 0 {
			t.Errorf("invalid budget %v: err=%v calls=%d", budget, err, stub.calls)
		}
	}
	for _, tc := range []struct {
		tool Tool
		args map[string]any
	}{
		{NewCreateGoalTool(), nil},
		{NewCreateGoalTool(), map[string]any{"objective": " \n "}},
		{NewCreateGoalTool(), map[string]any{"objective": 42}},
		{NewGetGoalTool(), map[string]any{"resume": true}},
		{NewUpdateGoalTool(), map[string]any{"status": "active", "reason": "resume"}},
		{NewUpdateGoalTool(), map[string]any{"status": "budget_limited", "reason": "limit"}},
		{NewUpdateGoalTool(), map[string]any{"status": "complete"}},
		{NewUpdateGoalTool(), map[string]any{"status": "blocked", "reason": " "}},
		{NewUpdateGoalTool(), map[string]any{"status": "paused", "reason": 42}},
		{NewUpdateGoalTool(), map[string]any{"status": "complete", "reason": "done", "token_budget": 999}},
	} {
		stub := &goalControlStub{}
		if _, err := executeToolText(tc.tool, &Context{Goals: stub, Args: tc.args}); err == nil || stub.calls != 0 {
			t.Errorf("%s accepted %+v: err=%v calls=%d", tc.tool.Name(), tc.args, err, stub.calls)
		}
	}
}

func TestGoalToolsRespectInvocationScopeAndErrors(t *testing.T) {
	errDenied := errors.New("child cannot mutate parent goal")
	stub := &goalControlStub{err: errDenied}
	args := map[string]any{"status": "complete", "reason": "verified"}
	if _, err := executeToolText(NewUpdateGoalTool(), &Context{Goals: stub, Args: args}); !errors.Is(err, errDenied) {
		t.Fatalf("lost controller error: %v", err)
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	stub.calls = 0
	if _, err := executeToolText(NewUpdateGoalTool(), &Context{Context: canceled, Goals: stub, Args: args}); !errors.Is(err, context.Canceled) || stub.calls != 0 {
		t.Fatalf("canceled invocation: %v calls=%d", err, stub.calls)
	}
	resources := NewResources("owner", t.TempDir(), t.TempDir()+"/runtime")
	t.Cleanup(func() { _ = resources.Close() })
	if _, err := executeToolText(NewUpdateGoalTool(), &Context{Resources: resources, Owner: "other", Goals: stub, Args: args}); err == nil || stub.calls != 0 {
		t.Fatalf("cross-session invocation: %v calls=%d", err, stub.calls)
	}
	for _, ctx := range []*Context{nil, {}} {
		if _, err := executeToolText(NewGetGoalTool(), ctx); err == nil {
			t.Fatal("missing goal capability should fail")
		}
	}
}

func TestSnapshotReadBoundaryResolvesAliasesAndLinks(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if e := os.WriteFile(filepath.Join(root, "inside"), []byte("ok"), 0644); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(filepath.Join(outside, "secret"), []byte("private"), 0644); e != nil {
		t.Fatal(e)
	}
	if e := os.Symlink(filepath.Join(outside, "secret"), filepath.Join(root, "link")); e != nil {
		t.Fatal(e)
	}
	c := &Context{Context: context.Background(), WorkingDir: root, ReadRoot: root, Sandbox: sandbox.New(root)}
	if _, e := c.ResolveRead("inside"); e != nil {
		t.Fatalf("own snapshot denied: %v", e)
	}
	if _, e := c.ResolveRead("link"); e == nil {
		t.Fatal("followed snapshot link outside root")
	}
}

func TestReadSkillReauthorizesCachedOriginalAndSource(t *testing.T) {
	for _, denySource := range []bool{false, true} {
		t.Run(map[bool]string{false: "original-path", true: "retargeted-source"}[denySource], func(t *testing.T) {
			root := t.TempDir()
			skillRoot := filepath.Join(root, "skills")
			skillDir := filepath.Join(skillRoot, "linked")
			private := filepath.Join(root, "source")
			for _, dir := range []string{skillDir, private} {
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			source := filepath.Join(private, "instructions.md")
			if err := os.WriteFile(source, []byte("---\nname: linked\n---\nCACHED SECRET"), 0o600); err != nil {
				t.Fatal(err)
			}
			link := filepath.Join(skillDir, "SKILL.md")
			if err := os.Symlink(source, link); err != nil {
				t.Fatal(err)
			}
			policy := sandbox.New(root)
			store := skills.NewStore()
			if err := store.LoadChecked(policy.ResolveRead, "", skillRoot); err != nil {
				t.Fatal(err)
			}
			ctx := &Context{Context: context.Background(), WorkingDir: root, Sandbox: policy, Skills: store, Args: map[string]any{"name": "linked"}}
			if out, err := executeToolText(NewReadSkillTool(), ctx); err != nil || !strings.Contains(out, "CACHED SECRET") {
				t.Fatalf("authorized cached skill: out=%q err=%v", out, err)
			}
			if denySource {
				allowed := filepath.Join(root, "allowed.md")
				if err := os.WriteFile(allowed, []byte("allowed"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(link); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(allowed, link); err != nil {
					t.Fatal(err)
				}
				policy.AddDisallowedDir(private)
				if _, err := policy.ResolveRead(link); err != nil {
					t.Fatalf("retargeted original path should be allowed: %v", err)
				}
			} else {
				policy.AddDisallowedDir(skillRoot)
			}
			if out, err := executeToolText(NewReadSkillTool(), ctx); err == nil || out != "" {
				t.Fatalf("cached skill leaked after revocation: out=%q err=%v", out, err)
			}
		})
	}
}

func TestTodoWriteUsesSessionWriter(t *testing.T) {
	ctx := freshCtx(t)
	var committed []TodoState
	ctx.ReplaceTodos = func(states []TodoState) error {
		committed = append([]TodoState(nil), states...)
		return nil
	}
	out, err := runTool(t, NewTodoWriteTool(), ctx, map[string]any{"todos": []any{
		map[string]any{"content": "step one", "status": "in_progress", "priority": "high"},
		map[string]any{"content": "step two"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	want := []TodoState{{ID: "1", Content: "step one", Status: "in_progress", Priority: "high"}, {ID: "2", Content: "step two", Status: "pending", Priority: "medium"}}
	if !reflect.DeepEqual(committed, want) {
		t.Fatalf("committed=%+v", committed)
	}
	if !strings.Contains(out, "(high) step one") || !strings.Contains(TodoSection(committed), "[~] (high) step one") {
		t.Fatal(out, TodoSection(committed))
	}
	if _, err = runTool(t, NewTodoWriteTool(), ctx, map[string]any{"todos": []any{}}); err != nil {
		t.Fatal(err)
	}
	if len(committed) != 0 {
		t.Fatalf("empty replacement kept tasks: %+v", committed)
	}
}

func TestTodoWriteRequiresSuccessfulCommit(t *testing.T) {
	ctx := freshCtx(t)
	args := map[string]any{"todos": []any{map[string]any{"content": "new"}}}
	if _, err := runTool(t, NewTodoWriteTool(), ctx, args); err == nil {
		t.Fatal("missing session writer accepted")
	}
	failure := errors.New("commit failed")
	calls := 0
	ctx.ReplaceTodos = func([]TodoState) error { calls++; return failure }
	if out, err := runTool(t, NewTodoWriteTool(), ctx, args); !errors.Is(err, failure) || out != "" {
		t.Fatalf("failed commit reported success: %q %v", out, err)
	}
	if calls != 1 {
		t.Fatal(calls)
	}
	if _, err := runTool(t, NewTodoWriteTool(), ctx, map[string]any{"todos": []any{map[string]any{"content": "new", "priority": "invalid"}}}); err == nil {
		t.Fatal("invalid priority accepted")
	}
	if calls != 1 {
		t.Fatal("invalid replacement reached owner")
	}
	if err := ctx.Resources.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := runTool(t, NewTodoWriteTool(), ctx, args); err == nil {
		t.Fatal("closed session accepted tasks")
	}
	if calls != 1 {
		t.Fatal("closed resource reached owner")
	}
}

func TestTodoSectionOldRecordPriority(t *testing.T) {
	if got := TodoSection([]TodoState{{ID: "1", Content: "legacy", Status: "pending"}}); !strings.Contains(got, "(medium) legacy") {
		t.Fatal(got)
	}
}
