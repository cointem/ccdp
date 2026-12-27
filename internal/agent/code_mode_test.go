package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"ccdp/internal/codemode"
	"ccdp/internal/config"
	"ccdp/internal/hooks"
	"ccdp/internal/llm"
	"ccdp/internal/messages"
	"ccdp/internal/permissions"
	"ccdp/internal/plugin"
	"ccdp/internal/protocol"
	"ccdp/internal/session"
	"ccdp/internal/session/replay"
	"ccdp/internal/tools"
	"ccdp/internal/workerdispatch"
)

func TestMain(m *testing.M) {
	workerdispatch.RunIfWorker()
	os.Exit(m.Run())
}

func codeAgent(t *testing.T, code string, configure func(*config.Config)) (*Agent, *atomic.Int32, <-chan protocol.EventView) {
	t.Helper()
	if !codemode.Available {
		t.Skip("requires Darwin Seatbelt")
	}
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	cfg.SessionDir = t.TempDir()
	cfg.MaxParallelTools = 1
	cfg.MaxResultSizeBytes = 8192
	cfg.PermissionMode = string(permissions.ModeAuto)
	if configure != nil {
		configure(&cfg)
	}
	var calls atomic.Int32
	p := &childRuntimeTestProvider{name: "code-test", stream: func(ctx context.Context, req llm.CompletionRequest, onText func(string)) (llm.StreamResult, error) {
		if calls.Add(1) > 1 {
			return llm.StreamResult{Text: "done", FinishReason: "stop"}, nil
		}
		args, _ := json.Marshal(map[string]any{"code": code})
		return llm.StreamResult{FinishReason: "tool_calls", ToolCalls: []llm.ToolCall{{ID: "code-parent", Type: "function", Function: llm.Function{Name: "RunCode", Arguments: llm.ArgumentsJSON(args)}}}}, nil
	}}
	models := plugin.NewModelRegistry()
	models.Register(p)
	models.Route(cfg.Model, p.Name())
	a, err := testNewWithOptions(t, &cfg, Options{EffectiveConfigFrozen: true, ProviderRegistry: models})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	return a, &calls, watchTestEvents(t, a)
}
func finishCode(t *testing.T, a *Agent, events <-chan protocol.EventView) {
	t.Helper()
	submitTestInput(t, a, "execute code")
	drainUntil(t, events, 20*time.Second, func(e protocol.EventView) bool { return e.Kind == protocol.EventTurnDone })
}

func TestCodeModeManualAndReload(t *testing.T) {
	a := newRuntimeAgent(t)
	if _, ok := a.services.registry.Get("RunCode"); ok != codemode.Available {
		t.Fatal("RunCode must be registered by default")
	}
	dir := config.ProjectSettingsDir(a.services.cfg.Workspace)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		contents string
		enabled  bool
	}{
		{contents: `{"code_mode_enabled":false}`, enabled: false},
		{contents: `{}`, enabled: true},
	} {
		if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(tc.contents), 0600); err != nil {
			t.Fatal(err)
		}
		reloadSettingsForTest(t, a)
		if _, ok := a.services.registry.Get("RunCode"); ok != (tc.enabled && codemode.Available) {
			t.Fatalf("RunCode registered=%v after reload of %s", ok, tc.contents)
		}
	}
}

func TestCodeModeDependentToolsJournalAndRecovery(t *testing.T) {
	a, calls, events := codeAgent(t, `const r=await tools.Read({file_path:"input.txt"}); text({lines:r.data.lines.length,bytes:r.text.length}); await tools.Write({file_path:"result.txt",content:String(r.data.lines.length)});`, nil)
	if err := os.WriteFile(filepath.Join(a.services.cfg.Workspace, "input.txt"), []byte(strings.Repeat(strings.Repeat("x", 90)+"\n", 200)), 0600); err != nil {
		t.Fatal(err)
	}
	finishCode(t, a, events)
	if calls.Load() != 2 {
		t.Fatalf("model calls = %d", calls.Load())
	}
	b, err := os.ReadFile(filepath.Join(a.services.cfg.Workspace, "result.txt"))
	if err != nil || string(b) != "200" {
		t.Fatalf("result %q %v; history %+v", b, err, a.History())
	}
	modelResults := 0
	for _, m := range a.History() {
		if m.Role == messages.RoleTool {
			modelResults++
			if m.ToolCallID != "code-parent" {
				t.Fatalf("child leaked to model: %+v", m)
			}
		}
	}
	if modelResults != 1 {
		t.Fatalf("model results %d", modelResults)
	}
	records, err := a.persistenceHandle().Read(session.Beginning)
	if err != nil {
		t.Fatal(err)
	}
	starts, finishes, data := 0, 0, 0
	var beforeProjection []session.Record
	for _, record := range records {
		switch e := record.Event.(type) {
		case *session.ToolStarted:
			if e.ResultTarget == "program" {
				starts++
				if e.ParentCallID != "code-parent" || e.ChildIndex < 1 {
					t.Fatal(e)
				}
			}
		case *session.ToolFinished:
			if e.ResultTarget == "program" {
				finishes++
				if e.Data != nil {
					data++
				}
			}
		}
		if record.Event.Type() != session.EventTypeToolResultsProjected {
			beforeProjection = append(beforeProjection, record)
		}
	}
	if starts != 2 || finishes != 2 || data != 1 {
		t.Fatalf("starts %d finishes %d data %d", starts, finishes, data)
	}
	recovered, err := replay.Records(beforeProjection)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range recovered.History {
		if m.Role == messages.RoleTool && m.ToolCallID != "code-parent" {
			t.Fatalf("recovery produced orphan: %+v", m)
		}
	}
}

func TestCodeModeHardDenyAndNoRecursiveControl(t *testing.T) {
	a, _, events := codeAgent(t, `text([typeof tools.RunCode,typeof tools.CreateGoal,typeof tools.ToolSearch]); try {await tools.Write({file_path:"blocked",content:"bad"})}catch(e){text(e.status)}`, func(c *config.Config) { c.AlwaysDeny = []string{"Write"} })
	finishCode(t, a, events)
	if _, err := os.Stat(filepath.Join(a.services.cfg.Workspace, "blocked")); !os.IsNotExist(err) {
		t.Fatal("hard-denied file written")
	}
	var output string
	for _, m := range a.History() {
		if m.Role == messages.RoleTool {
			output = m.Content
		}
	}
	if !strings.Contains(output, `"denied":1`) || !strings.Contains(output, `"undefined","undefined","undefined"`) {
		t.Fatal(output)
	}
	records, _ := a.persistenceHandle().Read(session.Beginning)
	for _, r := range records {
		if e, ok := r.Event.(*session.ToolFinished); ok && e.ResultTarget == "program" {
			if e.Status != "denied" || e.Call == nil {
				t.Fatalf("denial missing identity: %+v", e)
			}
		}
	}
}

func TestCodeModeFrozenDirectory(t *testing.T) {
	a, _, _ := codeAgent(t, `text("unused")`, func(cfg *config.Config) { cfg.AlwaysAllow = []string{"Frozen"} })
	old := &codeFixtureTool{name: "Frozen", text: "old"}
	a.services.registry.Register(old)
	lease := a.services.registry.Acquire()
	a.services.registry.Register(&codeFixtureTool{name: "Frozen", text: "new"})
	a.services.registry.Register(&codeFixtureTool{name: "Late", text: "late"})
	jc := toolJournalContextForStep(testToolStep(t, a))
	jc.toolLease, jc.allowedTools = lease, []string{"Frozen"}
	out, err := a.runCode(context.Background(), messages.ToolCall{ID: "test"}, jc, `text((await tools.Frozen({})).text);text(typeof tools.Late)`, time.Second*5)
	if err != nil || len(out.Outputs) != 2 || string(out.Outputs[0]) != `"old"` || string(out.Outputs[1]) != `"undefined"` {
		t.Fatalf("%+v %v", out, err)
	}
}

func TestCodeModeBashHandleSurvivesCell(t *testing.T) {
	a, _, _ := codeAgent(t, `text("unused")`, nil)
	lease := a.services.registry.Acquire()
	jc := toolJournalContextForStep(testToolStep(t, a))
	jc.toolLease, jc.allowedTools = lease, []string{"Bash", "Process"}
	summary, err := a.runCode(context.Background(), messages.ToolCall{ID: "background"}, jc, `await tools.Bash({command:"sleep 0.2; printf ready",background:true});`, 5*time.Second)
	if err != nil {
		t.Fatalf("%+v %v", summary, err)
	}
	if len(summary.Processes) != 1 {
		t.Fatalf("missing retained handle: %+v", summary)
	}
	id := summary.Processes[0]
	result, failed := executeTestTool(t, a, messages.ToolCall{ID: "follow-process", Name: "Process", Arguments: map[string]any{"id": id, "action": "wait"}})
	if failed || !strings.Contains(result, "ready") {
		t.Fatalf("%s failed=%v", result, failed)
	}
	_, failed = executeTestTool(t, a, messages.ToolCall{ID: "stop-process", Name: "Process", Arguments: map[string]any{"id": id, "action": "stop"}})
	if failed {
		t.Fatal("could not release retained process")
	}
}

type codeFixtureTool struct{ name, text string }

func (*codeFixtureTool) ProgramCallable() bool { return true }

func (t *codeFixtureTool) Name() string               { return t.name }
func (t *codeFixtureTool) Description() string        { return "fixture" }
func (t *codeFixtureTool) Parameters() map[string]any { return map[string]any{"type": "object"} }
func (t *codeFixtureTool) Execute(ctx *tools.Context, args map[string]any) (tools.Result, error) {
	ctx = ctx.WithArgs(args)
	text, err := func() (string, error) { return t.text, nil }()
	return tools.Result{Text: text}, err
}

func TestCodeResultProjectionPreservesExecution(t *testing.T) {
	for _, tc := range []struct {
		name, code string
		limit      int
		wantError  bool
	}{
		{"small_budget", `text(1)`, 1024, false},
		{"many_values", `for(let i=0;i<20000;i++) text(1); await tools.Write({file_path:"result.txt",content:"once"});`, 32000, false},
		{"escaped_error", `text("x".repeat(27500)); throw new Error("<".repeat(2000));`, 32000, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, calls, events := codeAgent(t, tc.code, func(cfg *config.Config) {
				cfg.MaxResultSizeBytes = tc.limit
			})
			finishCode(t, a, events)
			if calls.Load() != 2 {
				t.Fatalf("model calls = %d; history: %+v", calls.Load(), a.History())
			}
			var output string
			for _, m := range a.History() {
				if m.Role == messages.RoleTool && m.ToolCallID == "code-parent" {
					if len(m.Content) > tc.limit {
						t.Fatalf("model message exceeds budget: %d > %d", len(m.Content), tc.limit)
					}
					output = strings.TrimPrefix(m.Content, "Error: ")
				}
			}
			var result protocol.CodeResult
			if err := json.Unmarshal([]byte(output), &result); err != nil {
				t.Fatalf("invalid model result: %v: %s", err, output)
			}
			if len(output) > tc.limit || (result.Error != "") != tc.wantError {
				t.Fatalf("bytes=%d, error=%q", len(output), result.Error)
			}
			records, err := a.persistenceHandle().Read(session.Beginning)
			if err != nil {
				t.Fatal(err)
			}
			var finished *session.ToolFinished
			for _, record := range records {
				if e, ok := record.Event.(*session.ToolFinished); ok && e.CallID == "code-parent" {
					finished = e
				}
			}
			wantStatus := "success"
			if tc.wantError {
				wantStatus = "error"
			}
			if finished == nil || finished.Status != wantStatus {
				t.Fatalf("execution status lost: %+v", finished)
			}
			if tc.name == "many_values" {
				if result.Calls != 1 || result.Note == "" || len(result.Outputs) >= 20000 {
					t.Fatalf("missing summary or omission: calls=%d, note=%q, outputs=%d", result.Calls, result.Note, len(result.Outputs))
				}
				var original protocol.CodeResult
				if err := json.Unmarshal([]byte(finished.Result.Text), &original); err != nil || len(original.Outputs) != 20000 {
					t.Fatalf("projection modified raw execution: outputs=%d err=%v", len(original.Outputs), err)
				}
				data, err := os.ReadFile(filepath.Join(a.services.cfg.Workspace, "result.txt"))
				if err != nil || string(data) != "once" {
					t.Fatalf("write after text output: %q, %v", data, err)
				}
			}
		})
	}
}

func TestCodeResultIncludesHookContext(t *testing.T) {
	a, _, events := codeAgent(t, `text(1)`, nil)
	a.services.hooks.Update(hooks.Config{hooks.EventPostToolUse: []hooks.HookSpec{{
		Matcher: "RunCode",
		Command: `printf '%s' '{"additionalContext":"hook context"}'`,
	}}})
	finishCode(t, a, events)
	for _, message := range a.History() {
		if message.Role != messages.RoleTool {
			continue
		}
		var result protocol.CodeResult
		if err := json.Unmarshal([]byte(message.Content), &result); err != nil || !strings.Contains(result.Note, "hook context") {
			t.Fatalf("hook broke structured result: %v: %s", err, message.Content)
		}
		return
	}
	t.Fatal("missing tool result")
}

func TestCodeResultExhaustedBudgetContinuesWithoutRepeatingEffects(t *testing.T) {
	a, calls, events := codeAgent(t, `await tools.Write({file_path:"result.txt",content:"once"}); text(1)`, func(cfg *config.Config) {
		cfg.MaxToolOutputBytesPerTurn = 32
	})
	finishCode(t, a, events)
	view, err := a.Snapshot(context.Background())
	if err != nil || view.LastTurn == nil || view.LastTurn.Status != protocol.TurnSucceeded {
		t.Fatalf("turn failed after output budget exhaustion: %+v, %v", view.LastTurn, err)
	}
	if calls.Load() != 2 || a.persistenceFailure() != nil {
		t.Fatalf("did not continue inference or poisoned session: calls=%d, persistence=%v", calls.Load(), a.persistenceFailure())
	}
	data, err := os.ReadFile(filepath.Join(a.services.cfg.Workspace, "result.txt"))
	if err != nil || string(data) != "once" {
		t.Fatalf("lost successful write: %q, %v", data, err)
	}
	// A later explicit turn must not contain an orphaned assistant tool call.
	submitTestInput(t, a, "continue")
	drainUntil(t, events, 20*time.Second, func(e protocol.EventView) bool { return e.Kind == protocol.EventTurnDone })
	if calls.Load() != 3 {
		t.Fatalf("next turn was not usable: calls=%d", calls.Load())
	}
	pending := map[string]bool{}
	for _, message := range a.History() {
		for _, call := range message.ToolCalls {
			pending[call.ID] = true
		}
		if message.Role == messages.RoleTool {
			delete(pending, message.ToolCallID)
		}
		if message.Role == messages.RoleUser && len(pending) != 0 {
			t.Fatalf("new input follows unpaired tool calls: %v", pending)
		}
	}
	if len(pending) != 0 {
		t.Fatalf("unpaired tool calls: %v", pending)
	}
}

func TestCodeModeArgumentPermissionKeepsBinding(t *testing.T) {
	a, _, _ := codeAgent(t, "", func(cfg *config.Config) {
		cfg.PermissionMode = string(permissions.ModeManual)
		cfg.AlwaysAllow = []string{"Write:result.txt"}
	})
	a.children.childState = &childRuntimeState{
		purpose: childPurposeTask, nonInteractive: true,
		allowed: map[string]bool{"Write": true}, perms: a.services.perms,
	}
	lease := a.services.registry.Acquire()
	jc := toolJournalContextForStep(testToolStep(t, a))
	jc.toolLease, jc.allowedTools = lease, []string{"Write"}
	result, err := a.runCode(context.Background(), messages.ToolCall{ID: "limited"},
		jc,
		`text(typeof tools.Write); await tools.Write({file_path:"result.txt",content:"allowed"}); try {await tools.Write({file_path:"other.txt",content:"denied"})} catch(e) {text(e.status)}`, 5*time.Second)
	if err != nil || result.Calls != 2 || result.Denied != 1 || len(result.Outputs) != 2 || string(result.Outputs[0]) != `"function"` || string(result.Outputs[1]) != `"denied"` {
		t.Fatalf("binding/permission result: %+v, %v", result, err)
	}
	if data, err := os.ReadFile(filepath.Join(a.services.cfg.Workspace, "result.txt")); err != nil || string(data) != "allowed" {
		t.Fatalf("allowed write: %q, %v", data, err)
	}
	if _, err := os.Stat(filepath.Join(a.services.cfg.Workspace, "other.txt")); !os.IsNotExist(err) {
		t.Fatalf("unauthorized path exists: %v", err)
	}
}

func TestCodeModeUnavailableIsNotAdvertised(t *testing.T) {
	if codemode.Available {
		t.Skip("requires an unsupported platform")
	}
	a := newRuntimeAgent(t)
	if _, ok := a.services.registry.Get("RunCode"); ok {
		t.Fatal("unavailable RunCode was registered")
	}
}

type ignoringProgramTool struct {
	codeFixtureTool
	started, release, returned chan struct{}
}

func (t *ignoringProgramTool) Execute(*tools.Context, map[string]any) (tools.Result, error) {
	close(t.started)
	defer close(t.returned)
	<-t.release
	return tools.Result{Text: "late success"}, nil
}

func TestProgramCancellationSettlesUnknownOnce(t *testing.T) {
	a, _, _ := codeAgent(t, "", func(cfg *config.Config) { cfg.AlwaysAllow = []string{"Ignoring"} })
	tool := &ignoringProgramTool{codeFixtureTool: codeFixtureTool{name: "Ignoring"}, started: make(chan struct{}), release: make(chan struct{}), returned: make(chan struct{})}
	a.services.registry.Register(tool)
	defer func() {
		close(tool.release)
		select {
		case <-tool.returned:
		case <-time.After(time.Second):
		}
	}()
	step := testToolStep(t, a)
	jc := toolJournalContextForStep(step)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	var result protocol.CodeResult
	var err error
	go func() {
		result, err = a.runCode(ctx, messages.ToolCall{ID: "cancelled-cell"}, jc, `await tools.Ignoring({})`, 10*time.Second)
		close(done)
	}()
	select {
	case <-tool.started:
	case <-done:
		t.Fatalf("tool not started: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("startup timed out")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("tool blocked cell shutdown")
	}
	if err == nil || result.Unknown != 1 {
		t.Fatalf("lost uncertain outcome: %+v %v", result, err)
	}
	records, e := a.persistenceHandle().Read(session.Beginning)
	if e != nil {
		t.Fatal(e)
	}
	count := 0
	for _, record := range records {
		if fact, ok := record.Event.(*session.ToolFinished); ok && fact.ParentCallID == "cancelled-cell" {
			count++
			if fact.Status != "unknown" || fact.SideEffect != "attempted" {
				t.Fatalf("claimed completed effect: %+v", fact)
			}
		}
	}
	if count != 1 || a.persistenceFailure() != nil {
		t.Fatalf("finished=%d persistence=%v", count, a.persistenceFailure())
	}
}

func TestRecoveryScansHonorCancelledRoot(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	cfg := config.Default()
	a := &Agent{}
	a.services.cfg = &cfg
	a.lifecycle.rootCtx = ctx
	if err := a.reconcileDescendantUsage(); !errors.Is(err, context.Canceled) {
		t.Fatalf("usage recovery ignored cancellation: %v", err)
	}
	if _, err := a.recoverGoalAccountingState(); !errors.Is(err, context.Canceled) {
		t.Fatalf("goal recovery ignored cancellation: %v", err)
	}
	if s := newSessionSupervisor(a, nil); !errors.Is(s.recoveryErr, context.Canceled) {
		t.Fatalf("supervisor recovery ignored cancellation: %v", s.recoveryErr)
	}
}
