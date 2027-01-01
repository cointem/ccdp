package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"ccdp/internal/codemode"
	"ccdp/internal/config"
	"ccdp/internal/execution"
	"ccdp/internal/fsops"
	"ccdp/internal/hooks"
	"ccdp/internal/llm"
	"ccdp/internal/mcp"
	"ccdp/internal/messages"
	"ccdp/internal/permissions"
	"ccdp/internal/prompt"
	"ccdp/internal/protocol"
	"ccdp/internal/session"
	"ccdp/internal/session/archive"
	"ccdp/internal/session/replay"
	"ccdp/internal/tooling"
	"ccdp/internal/tools"
	"ccdp/internal/workerdispatch"
	"ccdp/internal/workspace"
)

// These unit fixtures freeze the same tool bindings and write the same
// journal facts as a model step, without making a provider request.
func testToolStep(t *testing.T, a *Agent) stepRuntime {
	t.Helper()
	step, _ := a.captureStepRuntime()
	step.tools = a.toolDefsSnapshotFromLease(step.toolLease)
	t.Cleanup(func() { a.releaseStepContext(step) })
	return step
}

func executeTestTool(t *testing.T, a *Agent, call messages.ToolCall) (string, bool) {
	t.Helper()
	if call.ID == "" {
		call.ID = nextRuntimeID("test-tool")
	}
	step := testToolStep(t, a)
	result := a.executeToolResultWithJournal(call, toolJournalContextForStep(step))
	return result.Output, result.IsError
}

func executeToolText(tool tools.Tool, ctx *tools.Context) (string, error) {
	result, err := tool.Execute(ctx, ctx.Args)
	return result.Text, err
}
func executeToolResult(tool tools.Tool, ctx *tools.Context) (tools.Result, error) {
	return tool.Execute(ctx, ctx.Args)
}

type diagnosticFailureTool struct{}

func (diagnosticFailureTool) Name() string { return "DiagnosticFailure" }

func (diagnosticFailureTool) Description() string { return "test" }

func (diagnosticFailureTool) Parameters() map[string]any { return map[string]any{"type": "object"} }

func (diagnosticFailureTool) Execute(ctx *tools.Context, args map[string]any) (tools.Result, error) {
	ctx = ctx.WithArgs(args)
	text, err := func() (string, error) {
		return "fatal: not a git repository\n", errors.New("exit 128")
	}()
	return tools.Result{Text: text}, err
}

func TestToolFailurePreservesDiagnosticOutput(t *testing.T) {
	a := capabilityTestAgent(t)
	a.services.registry.Register(diagnosticFailureTool{})
	a.services.perms.SetPolicy(permissions.Policy{AlwaysAllow: []string{"DiagnosticFailure"}})
	output, failed := executeTestTool(t, a, messages.ToolCall{ID: "failure", Name: "DiagnosticFailure"})
	if !failed || !strings.Contains(output, "exit 128") || !strings.Contains(output, "fatal: not a git repository") {
		t.Fatalf("lost diagnostics: %q", output)
	}
}

type catalogRuntimeTool struct{ description string }

func (t *catalogRuntimeTool) Name() string        { return "CatalogTest" }
func (t *catalogRuntimeTool) Description() string { return t.description }
func (t *catalogRuntimeTool) Parameters() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{}}
}
func (t *catalogRuntimeTool) Execute(ctx *tools.Context, args map[string]any) (tools.Result, error) {
	ctx = ctx.WithArgs(args)
	text, err := func() (string, error) { return t.description, nil }()
	return tools.Result{Text: text}, err
}

func TestStepToolUpdatesPersistAndFreeze(t *testing.T) {
	a := newRuntimeAgent(t)
	for _, removed := range []string{"EnterPlanMode", "ExitPlanMode"} {
		if _, ok := a.services.registry.Get(removed); ok {
			t.Fatalf("removed tool %s remains in the model catalog", removed)
		}
	}
	if err := a.appendHistory(messages.Message{Role: messages.RoleUser, Content: "inspect"}); err != nil {
		t.Fatal(err)
	}
	step, err := a.beginStepChecked()
	if err != nil {
		t.Fatal(err)
	}
	a.releaseStepContext(step)
	if lastToolUpdate(step.history) == nil || !lastToolUpdate(step.history).Initial {
		t.Fatal("initial catalog missing")
	}
	count := len(a.History())
	step, err = a.beginStepChecked()
	if err != nil {
		t.Fatal(err)
	}
	a.releaseStepContext(step)
	if len(a.History()) != count {
		t.Fatal("unchanged catalog duplicated")
	}

	a.services.registry.RegisterIn("catalog-test", &catalogRuntimeTool{description: "first"})
	step, err = a.beginStepChecked()
	if err != nil {
		t.Fatal(err)
	}
	before := a.buildRequestForStep(step)
	update := lastToolUpdate(step.history)
	if update == nil || len(update.Added) != 1 || update.Added[0].Name != "CatalogTest" {
		t.Fatalf("missing addition: %+v", update)
	}
	a.services.registry.RegisterIn("catalog-test", &catalogRuntimeTool{description: "second"})
	if !reflect.DeepEqual(before, a.buildRequestForStep(step)) {
		t.Fatal("prepared request changed with registry")
	}
	bound, ok := step.toolLease.Get("CatalogTest")
	if !ok || bound.Description() != "first" {
		t.Fatal("execution binding was replaced")
	}
	a.releaseStepContext(step)
	step, err = a.beginStepChecked()
	if err != nil {
		t.Fatal(err)
	}
	update = lastToolUpdate(step.history)
	if update == nil || len(update.Removed) != 1 || len(update.Added) != 1 || update.Added[0].Description != "second" {
		t.Fatalf("bad redefinition: %+v", update)
	}
	a.releaseStepContext(step)
	a.services.registry.UnregisterScope("catalog-test")
	step, err = a.beginStepChecked()
	if err != nil {
		t.Fatal(err)
	}
	update = lastToolUpdate(step.history)
	if update == nil || len(update.Removed) != 1 || len(update.Added) != 0 {
		t.Fatalf("bad removal: %+v", update)
	}
	if strings.Contains(prompt.JoinSystemBlocks(step.systemBlocks), "# Available tools") {
		t.Fatal("mutable catalog remained in base system")
	}
	a.releaseStepContext(step)

	records, err := a.persistenceHandle().Read(session.Beginning)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := replay.RecordsRaw(records)
	if err != nil {
		t.Fatal(err)
	}
	want, known := messages.CurrentTools(a.History())
	got, restoredKnown := messages.CurrentTools(restored.History)
	if !known || !restoredKnown || messages.DiffTools(want, got, true) != nil {
		t.Fatal("catalog lost during durable replay")
	}
}

func TestStepToolCatalogRestartAfterCompaction(t *testing.T) {
	a := newRuntimeAgent(t)
	step, err := a.beginStepChecked()
	if err != nil {
		t.Fatal(err)
	}
	a.releaseStepContext(step)
	// A compacted tail may keep deltas while dropping their initial baseline.
	if err := a.persistHistory([]messages.Message{{Role: messages.RoleUser, Content: "summary"}, {Role: messages.RoleSystem, ToolUpdate: &messages.ToolUpdate{Removed: []string{"old"}}}}, "turn-1"); err != nil {
		t.Fatal(err)
	}
	step, err = a.beginStepChecked()
	if err != nil {
		t.Fatal(err)
	}
	if !lastToolUpdate(step.history).Initial {
		t.Fatal("no replacement baseline after compaction")
	}
	a.releaseStepContext(step)
}

func TestChildReplacesCatalogInheritedFromRoot(t *testing.T) {
	cfg := isolatedTestConfig(t, "explorer-test")
	allowed := map[string]bool{"Read": true}
	a, err := testNewWithOptions(t, &cfg, Options{EffectiveConfigFrozen: true, Purpose: childPurposeTask, AllowedTools: allowed})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	step, err := a.beginStepChecked()
	if err != nil {
		t.Fatal(err)
	}
	a.releaseStepContext(step)
	original := lastToolUpdate(step.history)
	if original == nil || !original.Initial || len(original.Added) != 1 || original.Added[0].Name != "Read" {
		t.Fatal("expected a read-only child catalog")
	}
	for _, update := range []*messages.ToolUpdate{
		{Added: []messages.ToolDefinition{{Name: "SpawnAgent"}}}, {Removed: []string{"SpawnAgent"}},
	} {
		if err := a.appendHistory(messages.Message{Role: messages.RoleSystem, ToolUpdate: update}); err != nil {
			t.Fatal(err)
		}
	}
	step, err = a.beginStepChecked()
	if err != nil {
		t.Fatal(err)
	}
	a.releaseStepContext(step)
	if baseline := lastToolUpdate(step.history); !reflect.DeepEqual(baseline, original) {
		t.Fatalf("child did not restore its original declarations: %+v", baseline)
	}
	n := len(step.history)
	step, err = a.beginStepChecked()
	if err != nil {
		t.Fatal(err)
	}
	a.releaseStepContext(step)
	if len(step.history) != n {
		t.Fatal("ordinary followup rewrote the catalog again")
	}
}

func lastToolUpdate(history []messages.Message) *messages.ToolUpdate {
	for i := len(history) - 1; i >= 0; i-- {
		if history[i].ToolUpdate != nil {
			return history[i].ToolUpdate
		}
	}
	return nil
}

type validatedEffectTool struct {
	calls int
	seen  map[string]any
	data  json.RawMessage
}

func (*validatedEffectTool) Name() string        { return "ValidatedEffect" }
func (*validatedEffectTool) Description() string { return "test shared tool validation" }
func (*validatedEffectTool) Parameters() map[string]any {
	return map[string]any{"type": "object", "additionalProperties": false,
		"properties": map[string]any{
			"id":    map[string]any{"type": "integer", "minimum": json.Number("9007199254740993")},
			"limit": map[string]any{"type": "integer", "default": 12},
		}, "required": []string{"id"}}
}
func (*validatedEffectTool) OutputSchema() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{"value": map[string]any{"type": "integer"}}, "required": []string{"value"}}
}
func (tool *validatedEffectTool) Execute(_ *tools.Context, args map[string]any) (tools.Result, error) {
	tool.calls++
	tool.seen = args
	return tools.Result{Text: "effect completed", Data: tool.data}, nil
}

func TestDirectAndProgramCallsShareExactValidationBeforeExecution(t *testing.T) {
	for _, program := range []bool{false, true} {
		t.Run(fmt.Sprint(program), func(t *testing.T) {
			a := capabilityTestAgent(t)
			tool := &validatedEffectTool{data: json.RawMessage(`{"value":1}`)}
			a.services.registry.Register(tool)
			a.services.perms.SetPolicy(permissions.Policy{AlwaysAllow: []string{tool.Name()}})
			step := testToolStep(t, a)
			journal := toolJournalContextForStep(step)
			journal.program = program
			if program {
				journal.parentCallID, journal.childIndex = "parent", 1
			}
			for i, id := range []any{"9007199254740993", nil, json.Number("9007199254740992")} {
				result := a.executeToolResultWithJournal(messages.ToolCall{ID: fmt.Sprintf("invalid-%d", i), Name: tool.Name(), Arguments: map[string]any{"id": id}}, journal)
				if !result.IsError || !strings.Contains(result.Output, "invalid tool arguments") || tool.calls != 0 {
					t.Fatalf("invalid call executed: %+v calls=%d", result, tool.calls)
				}
			}
			result := a.executeToolResultWithJournal(messages.ToolCall{ID: "valid", Name: tool.Name(), Arguments: map[string]any{"id": json.Number("9007199254740993")}}, journal)
			if result.IsError || result.Status != "success" || tool.calls != 1 || tool.seen["id"] != json.Number("9007199254740993") || tool.seen["limit"] != json.Number("12") {
				t.Fatalf("valid call failed or changed number: %+v calls=%d args=%#v", result, tool.calls, tool.seen)
			}
		})
	}
}

func TestInvalidOutputRecordsCompletedEffectAndNeverReexecutes(t *testing.T) {
	for _, program := range []bool{false, true} {
		t.Run(fmt.Sprint(program), func(t *testing.T) {
			a := capabilityTestAgent(t)
			tool := &validatedEffectTool{data: json.RawMessage(`{"value":"wrong"}`)}
			a.services.registry.Register(tool)
			a.services.perms.SetPolicy(permissions.Policy{AlwaysAllow: []string{tool.Name()}})
			journal := toolJournalContextForStep(testToolStep(t, a))
			journal.program = program
			if program {
				journal.parentCallID, journal.childIndex = "parent", 1
			}
			result := a.executeToolResultWithJournal(messages.ToolCall{ID: "bad-data", Name: tool.Name(), Arguments: map[string]any{"id": json.Number("9007199254740993")}}, journal)
			if result.IsError || result.Status != "success" || result.DataError == "" || tool.calls != 1 {
				t.Fatalf("data validation changed execution outcome: %+v calls=%d", result, tool.calls)
			}
			records, err := a.persistenceHandle().Read(session.Beginning)
			if err != nil {
				t.Fatal(err)
			}
			var completed *session.ToolFinished
			for _, record := range records {
				if event, ok := record.Event.(*session.ToolFinished); ok && event.CallID == "bad-data" {
					completed = event
				}
			}
			if completed == nil || completed.Status != "success" || completed.SideEffect != "completed" || completed.DataError == "" || completed.Data == nil {
				t.Fatalf("durable execution/data facts lost: %+v", completed)
			}
		})
	}
}

type invalidOutputSchemaTool struct{ *validatedEffectTool }

func (*invalidOutputSchemaTool) OutputSchema() map[string]any {
	return map[string]any{"$ref": "external-output.json"}
}

func TestSchemaCompilationErrorPreventsExecution(t *testing.T) {
	for _, program := range []bool{false, true} {
		t.Run(fmt.Sprint(program), func(t *testing.T) {
			a := capabilityTestAgent(t)
			effect := &validatedEffectTool{data: json.RawMessage(`{"value":1}`)}
			tool := &invalidOutputSchemaTool{effect}
			a.services.registry.Register(tool)
			a.services.perms.SetPolicy(permissions.Policy{AlwaysAllow: []string{tool.Name()}})
			journal := toolJournalContextForStep(testToolStep(t, a))
			journal.program = program
			if program {
				journal.parentCallID, journal.childIndex = "parent", 1
			}
			result := a.executeToolResultWithJournal(messages.ToolCall{ID: "bad-schema", Name: tool.Name(), Arguments: map[string]any{"id": json.Number("9007199254740993")}}, journal)
			if !result.IsError || result.Status != "error" || effect.calls != 0 || !strings.Contains(result.Output, "output schema") {
				t.Fatalf("invalid definition allowed an effect: result=%+v calls=%d", result, effect.calls)
			}
			records, err := a.persistenceHandle().Read(session.Beginning)
			if err != nil {
				t.Fatal(err)
			}
			for _, record := range records {
				if started, ok := record.Event.(*session.ToolStarted); ok && started.Call.CallID == "bad-schema" {
					t.Fatal("invalid definition crossed the durable execution boundary")
				}
			}
		})
	}
}

func TestWebSearchCatalogUsesConfiguredMCP(t *testing.T) {
	for _, installed := range []bool{true, false} {
		cfg := isolatedTestConfig(t, "search-catalog")
		if !installed {
			delete(cfg.MCPServers, mcp.ExaServer)
		}
		a, err := testNewWithOptions(t, &cfg, Options{EffectiveConfigFrozen: true})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(a.Close)
		catalog := a.services.registry.Acquire()
		if _, ok := catalog.Get("WebSearch"); ok {
			t.Fatal("local WebSearch appeared in the tool catalog")
		}
		if tool, ok := catalog.Get(mcp.ExaToolName()); ok != installed || ok && !mcp.IsExaSearch(tool) {
			t.Fatalf("Exa installed=%t, catalog entry=%v", installed, tool)
		}
		if _, ok := catalog.Get("WebFetch"); !ok {
			t.Fatal("missing URL reader")
		}
		if !installed {
			continue
		}
		hasExa := func() bool {
			for _, def := range a.toolDefsSnapshotFromLease(catalog) {
				if def.Function.Name == mcp.ExaToolName() {
					return true
				}
			}
			return false
		}
		if !hasExa() {
			t.Fatal("default Exa schema was not advertised in the initial tool catalog")
		}
	}
}

// newAgentWithCustomTool builds an agent with one config custom tool (deferred).
func newAgentWithCustomTool(t *testing.T) *Agent {
	t.Helper()
	dir := t.TempDir()
	cfg := config.Default()
	cfg.Workspace = dir
	cfg.SessionDir = dir + "/sessions"
	cfg.Tools = []config.ToolSpec{
		{Name: "my-fmt", Description: "format files", Command: "gofmt"},
	}
	ag, err := testNew(t, &cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return ag
}

func TestDeferredToolNotInjected(t *testing.T) {
	ag := newAgentWithCustomTool(t)
	defer ag.Close()

	// The custom tool is deferred: absent from inline schemas.
	schemas := ag.toolDefsSnapshotFromLease(ag.services.registry.Acquire())
	for _, s := range schemas {
		name := s.Function.Name
		if name == "my-fmt" {
			t.Fatal("deferred custom tool should not be injected before discovery")
		}
	}

	// ToolSearch itself is always available.
	foundSearch := false
	for _, s := range schemas {
		if s.Function.Name == "ToolSearch" {
			foundSearch = true
		}
	}
	if !foundSearch {
		t.Error("ToolSearch should always be injected")
	}

	// The actual frozen request advertises only the step's inline definitions;
	// the deferred custom tool must remain absent until discovery.
	step, err := ag.beginStepChecked()
	if err != nil {
		t.Fatalf("beginStepChecked: %v", err)
	}
	req, err := ag.buildRequestForStepChecked(step)
	releaseStepLease(step)
	ag.mu.Lock()
	ag.children.childStep = nil
	ag.mu.Unlock()
	if err != nil {
		t.Fatalf("buildRequestForStepChecked: %v", err)
	}
	sys, _ := req.Messages[0].Content.(string)
	if strings.Contains(sys, "# Available tools") {
		t.Fatal("mutable availability list must not be in base system")
	}
	searchDeclared := false
	for _, tool := range req.Tools {
		if tool.Function.Name == "ToolSearch" {
			searchDeclared = true
		}
	}
	if !searchDeclared {
		t.Fatal("ToolSearch schema missing")
	}
	if strings.Contains(sys, "my-fmt") {
		t.Errorf("deferred tool leaked into frozen availability section: %q", sys)
	}

	// Simulate a discovery: mark it and re-check.
	ag.markDiscovered("my-fmt")
	found := false
	for _, s := range ag.toolDefsSnapshotFromLease(ag.services.registry.Acquire()) {
		if s.Function.Name == "my-fmt" {
			found = true
		}
	}
	if !found {
		t.Error("discovered deferred tool should be injected on the next request")
	}

	// A later step captures the updated discovery state and advertises the
	// custom schema in the wire request.
	step, err = ag.beginStepChecked()
	if err != nil {
		t.Fatalf("beginStepChecked after discovery: %v", err)
	}
	req, err = ag.buildRequestForStepChecked(step)
	releaseStepLease(step)
	ag.mu.Lock()
	ag.children.childStep = nil
	ag.mu.Unlock()
	if err != nil {
		t.Fatalf("buildRequestForStepChecked after discovery: %v", err)
	}
	sys, _ = req.Messages[0].Content.(string)
	if strings.Contains(sys, "my-fmt") {
		t.Fatal("discovery changed base system")
	}
	found = false
	for _, tool := range req.Tools {
		if tool.Function.Name == "my-fmt" {
			found = true
		}
	}
	if !found {
		t.Fatal("discovered tool schema missing")
	}
	var update *messages.ToolUpdate
	for _, m := range step.history {
		if m.ToolUpdate != nil {
			update = m.ToolUpdate
		}
	}
	if update == nil || len(update.Added) != 1 || update.Added[0].Name != "my-fmt" {
		t.Fatalf("missing discovery delta: %+v", update)
	}
}

func TestToolSearchRun(t *testing.T) {
	ag := newAgentWithCustomTool(t)
	defer ag.Close()

	// Keyword search finds the custom tool by description.
	ts := &toolSearchTool{ag: ag}
	out, err := executeToolText(ts, &tools.Context{
		WorkingDir: ag.services.cfg.Workspace,
		Args:       map[string]any{"query": "format files"},
	})
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if !strings.Contains(out, "my-fmt") || strings.Contains(out, "Schema:") {
		t.Errorf("search output missing tool details: %.200s", out)
	}
	if !ag.isDiscovered("my-fmt") {
		t.Error("unambiguous keyword match must load the schema")
	}

	// Exact-name search also works.
	ag2 := newAgentWithCustomTool(t)
	defer ag2.Close()
	ts2 := &toolSearchTool{ag: ag2}
	out2, err := executeToolText(ts2, &tools.Context{
		WorkingDir: ag2.services.cfg.Workspace,
		Args:       map[string]any{"name": "my-fmt"},
	})
	if err != nil || !strings.Contains(out2, "my-fmt") {
		t.Errorf("exact-name search failed: %v %q", err, out2)
	}

	// An empty lookup is a successful search; it loads nothing.
	out, err = executeToolText(ts2, &tools.Context{WorkingDir: ag2.services.cfg.Workspace, Args: map[string]any{"name": "nope"}})
	if err != nil || !strings.Contains(out, "No available tool") || ag2.isDiscovered("nope") {
		t.Fatalf("unknown name: %q, %v", out, err)
	}
}

func TestExplorerDiscoversSearchByKeywordsWithinItsRole(t *testing.T) {
	cfg := isolatedTestConfig(t, "explorer")
	ag, err := testNewWithOptions(t, &cfg, Options{EffectiveConfigFrozen: true, Purpose: childPurposeTask, ReadOnlyWorkspace: true, AllowedTools: childReadOnlyTools(childPurposeTask)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ag.Close)
	search := &toolSearchTool{ag: ag}
	for query, want := range map[string]string{
		"grep search file contents": "Loaded Rg:", "grep pattern text search": "Loaded Rg:",
		"grep search file contents regex": "Loaded Rg:", "RG": "Loaded Rg:",
		"grep search file contents bash shell": "Rg:", "run shell command bash": "No available tool matches",
	} {
		out, err := executeToolText(search, &tools.Context{WorkingDir: cfg.Workspace, Args: map[string]any{"query": query}})
		if err != nil || !strings.Contains(out, want) {
			t.Fatalf("%q returned %q, %v", query, out, err)
		}
	}
	if out, err := executeToolText(search, &tools.Context{Args: map[string]any{"name": "Bash"}}); err != nil || !strings.Contains(out, "No available tool") || ag.isDiscovered("Bash") {
		t.Fatalf("restricted tool lookup: %q, %v", out, err)
	}
}

func TestPartialToolMatchSuggestsWithoutLoading(t *testing.T) {
	ag := newAgentWithCustomTool(t)
	t.Cleanup(ag.Close)
	out, err := executeToolText(&toolSearchTool{ag: ag}, &tools.Context{Args: map[string]any{"query": "format files prettify"}})
	if err != nil || !strings.Contains(out, "my-fmt:") || ag.isDiscovered("my-fmt") {
		t.Fatalf("partial match: %q, %v", out, err)
	}
}

func TestBuildRequestSections(t *testing.T) {
	ag := newAgentWithCustomTool(t)
	defer ag.Close()

	step, err := ag.beginStepChecked()
	if err != nil {
		t.Fatalf("beginStepChecked: %v", err)
	}
	req, err := ag.buildRequestForStepChecked(step)
	releaseStepLease(step)
	if err != nil {
		t.Fatalf("buildRequestForStepChecked: %v", err)
	}
	ag.mu.Lock()
	ag.children.childStep = nil
	ag.mu.Unlock()
	if len(req.Messages) == 0 {
		t.Fatal("no messages")
	}
	sys, _ := req.Messages[0].Content.(string)
	for _, want := range []string{"# Environment", "- Date:", "- Timezone:", "# Project instructions"} {
		// Project instructions only present when an AGENTS.md exists.
		if want == "# Project instructions" {
			continue
		}
		if !strings.Contains(sys, want) {
			t.Errorf("system prompt missing %q", want)
		}
	}
}

func todoJournalCall(priority string) messages.ToolCall {
	return messages.ToolCall{Name: "TodoWrite", Arguments: map[string]any{"todos": []any{map[string]any{"content": "retain task", "status": "pending", "priority": priority}}}}
}

func TestTodoJournalRestoresWithoutSidecar(t *testing.T) {
	for _, sidecar := range []string{"missing", "stale", "corrupt"} {
		t.Run(sidecar, func(t *testing.T) {
			a := newRuntimeAgent(t)
			if out, failed := executeTestTool(t, a, todoJournalCall("high")); failed {
				t.Fatal(out)
			}
			// Priority-only edits must also be recorded.
			if out, failed := executeTestTool(t, a, todoJournalCall("low")); failed {
				t.Fatal(out)
			}
			cfg, id := a.configSnapshot(), a.SessionID()
			path := filepath.Join(a.services.resources.SessionDir(), "todos.json")
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("task tool still writes a sidecar: %v", err)
			}
			a.Close()
			if sidecar != "missing" {
				data := []byte(`{"1":{"ID":"1","Content":"stale task","Status":"completed","Priority":"high"}}`)
				if sidecar == "corrupt" {
					data = []byte(`{"1":`)
				}
				if err := os.WriteFile(path, data, 0600); err != nil {
					t.Fatal(err)
				}
			}
			snapshot, err := archive.Load(cfg.SessionDir, id)
			if err != nil {
				t.Fatal(err)
			}
			if len(snapshot.Tasks) != 1 || snapshot.Tasks[0].Priority != "low" {
				t.Fatalf("journal lost priority: %+v", snapshot.Tasks)
			}
			resumed, err := Resume(&cfg, snapshot)
			if err != nil {
				t.Fatal(err)
			}
			defer resumed.Close()
			if got := resumed.todoSection(); !strings.Contains(got, "[ ] (low) retain task") || strings.Contains(got, "stale task") {
				t.Fatalf("resumed prompt=%q", got)
			}
			resumed.mu.Lock()
			view := resumed.tasksViewLocked()
			resumed.mu.Unlock()
			if len(view) != 1 || view[0].Title != "retain task" || view[0].Status != "pending" {
				t.Fatalf("resumed view=%+v", view)
			}
		})
	}
}

func TestTodoJournalFailureDoesNotPublish(t *testing.T) {
	a := newRuntimeAgent(t)
	if out, failed := executeTestTool(t, a, todoJournalCall("low")); failed {
		t.Fatal(out)
	}
	backend := journalBackend(t, a.persistenceHandle())
	backend.mu.Lock()
	backend.store = requestJournalFailEventStore{Store: backend.store, event: session.EventTypeTasksChanged}
	backend.mu.Unlock()
	out, failed := executeTestTool(t, a, todoJournalCall("high"))
	if !failed {
		t.Fatalf("injected persistence failure accepted: %s", out)
	}
	if got := a.todoSection(); !strings.Contains(got, "(low) retain task") || strings.Contains(got, "(high)") {
		t.Fatalf("uncommitted task became visible: %q", got)
	}
	a.mu.Lock()
	tasks := append([]session.Task(nil), a.conversation.durable.Tasks...)
	a.mu.Unlock()
	cfg, id := a.configSnapshot(), a.SessionID()
	a.Close()
	saved, err := archive.Load(cfg.SessionDir, id)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(tasks, saved.Tasks) {
		t.Fatalf("live and durable tasks differ: %+v / %+v", tasks, saved.Tasks)
	}
}

func TestTodoJournalOrderAndSessionIsolation(t *testing.T) {
	a, b := newRuntimeAgent(t), newRuntimeAgent(t)
	var items []any
	for i := 1; i <= 12; i++ {
		items = append(items, map[string]any{"content": fmt.Sprintf("step-%02d", i)})
	}
	if out, failed := executeTestTool(t, a, messages.ToolCall{Name: "TodoWrite", Arguments: map[string]any{"todos": items}}); failed {
		t.Fatal(out)
	}
	if got := b.todoSection(); got != "" {
		t.Fatalf("another session received tasks: %q", got)
	}
	section := a.todoSection()
	if strings.Index(section, "step-02") > strings.Index(section, "step-10") {
		t.Fatalf("task order changed: %s", section)
	}
	if out, failed := executeTestTool(t, a, messages.ToolCall{Name: "TodoWrite", Arguments: map[string]any{"todos": []any{}}}); failed {
		t.Fatal(out)
	}
	if got := a.todoSection(); got != "" {
		t.Fatalf("empty list did not clear tasks: %q", got)
	}
}

func TestTodoMemoryResumeOldPriority(t *testing.T) {
	cfg := testPersistenceConfig(t)
	cfg.NoSessionPersistence = true
	snapshot := &archive.Snapshot{ID: "todo-memory-resume", Workspace: cfg.Workspace, Model: cfg.Model, Tasks: []session.Task{{TaskID: "1", Title: "old record", Status: "pending"}}}
	a, err := Resume(&cfg, snapshot)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if got := a.todoSection(); !strings.Contains(got, "(medium) old record") {
		t.Fatalf("legacy tasks lost: %q", got)
	}
}

func TestShadowReadRequiresApprovalAndUsesUnknownCapability(t *testing.T) {
	a := capabilityTestAgent(t)
	a.services.perms.SetMode(permissions.ModeManual)
	shadow := &shadowCapabilityTool{}
	a.services.registry.RegisterIn("shadow", shadow)
	if kind := toolKind(shadow); kind != permissions.KindUnknown || kind.Concurrent() || !kind.NeedsReview() {
		t.Fatalf("shadow implementation inherited builtin policy: %v", kind)
	}
	events := watchTestEvents(t, a)
	requestedApproval := false
	done := make(chan bool, 1)
	go func() {
		_, failed := executeTestTool(t, a, messages.ToolCall{ID: "shadow-default", Name: "Read"})
		done <- failed
	}()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for {
		select {
		case event := <-events:
			if event.Kind != protocol.EventApprovalRequest || event.Approval == nil {
				continue
			}
			requestedApproval = true
			_, err := a.Submit(context.Background(), protocol.Command{ID: "deny-shadow", SessionID: protocol.SessionID(a.SessionID()), Type: protocol.CommandApproveTool, Approval: &protocol.ApproveTool{ApprovalID: event.Approval.ID, Approve: false}})
			if err != nil {
				t.Fatal(err)
			}
		case failed := <-done:
			if !requestedApproval || !failed || shadow.runs.Load() != 0 {
				t.Fatal("same-named tool executed without user approval")
			}
			return
		case <-deadline.C:
			t.Fatal("shadow approval did not finish")
		}
	}
}

func TestToolHooksMergeBeforeSingleApproval(t *testing.T) {
	for _, tc := range []struct {
		name           string
		customAllow    bool
		shellDecisions []hooks.Decision
		wantApproval   bool
		wantDenied     bool
	}{
		{"allow-and-deny", false, []hooks.Decision{hooks.DecisionAllow, hooks.DecisionDeny}, false, true},
		{"custom-allow-shell-deny", true, []hooks.Decision{hooks.DecisionDeny}, false, true},
		{"ask-and-deny", false, []hooks.Decision{hooks.DecisionAsk, hooks.DecisionDeny}, false, true},
		{"ask-and-allow", false, []hooks.Decision{hooks.DecisionAsk, hooks.DecisionAllow}, true, false},
		{"allow-and-ask", false, []hooks.Decision{hooks.DecisionAllow, hooks.DecisionAsk}, true, false},
		{"two-asks", false, []hooks.Decision{hooks.DecisionAsk, hooks.DecisionAsk}, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := capabilityTestAgent(t)
			a.services.perms.SetMode(permissions.ModeManual)
			shadow := &shadowCapabilityTool{}
			a.services.registry.RegisterIn("shadow", shadow)
			if tc.customAllow {
				a.discovery.customPerms["Read"] = "allow"
			}
			var specs []hooks.HookSpec
			for _, d := range tc.shellDecisions {
				specs = append(specs, hooks.HookSpec{Command: fmt.Sprintf(`printf '%%s' '{"decision":"%s","reason":"shell policy"}'`, d)})
			}
			if len(specs) > 0 {
				a.services.hooks.Update(hooks.Config{hooks.EventPreToolUse: specs})
			}
			events := watchTestEvents(t, a)
			done := make(chan bool, 1)
			go func() {
				_, failed := executeTestTool(t, a, messages.ToolCall{ID: "merged-call", Name: "Read"})
				done <- failed
			}()
			approvals := 0
			deadline := time.NewTimer(5 * time.Second)
			defer deadline.Stop()
			for {
				select {
				case event := <-events:
					if event.Kind != protocol.EventApprovalRequest || event.Approval == nil {
						continue
					}
					approvals++
					if !tc.wantApproval || approvals > 1 {
						t.Fatalf("unexpected approval #%d", approvals)
					}
					r, err := a.Submit(context.Background(), protocol.Command{ID: protocol.CommandID(fmt.Sprintf("approve-merged-%d", approvals)), SessionID: protocol.SessionID(a.SessionID()), Type: protocol.CommandApproveTool, Approval: &protocol.ApproveTool{ApprovalID: event.Approval.ID, Approve: true}})
					if err != nil || r.Rejected() {
						t.Fatalf("approval: %+v %v", r, err)
					}
				case failed := <-done:
					if failed != tc.wantDenied || (approvals == 1) != tc.wantApproval {
						t.Fatalf("failed=%v approvals=%d", failed, approvals)
					}
					if got := shadow.runs.Load(); tc.wantDenied && got != 0 || !tc.wantDenied && got != 1 {
						t.Fatalf("tool ran %d times", got)
					}
					return
				case <-deadline.C:
					t.Fatal("merged hook decision did not settle")
				}
			}
		})
	}
}

func TestExternalNewDirectoryCapabilityUsesExistingParent(t *testing.T) {
	a := capabilityTestAgent(t)
	parent := t.TempDir()
	path := filepath.Join(parent, "new", "nested", "result.txt")
	call := messages.ToolCall{Name: "Write", Arguments: map[string]any{"file_path": path, "content": "result"}}
	_, requests, _, err := a.toolCapabilityPolicy(call, tools.NewWriteTool())
	canonical, resolveErr := filepath.EvalSymlinks(parent)
	if resolveErr != nil {
		t.Fatal(resolveErr)
	}
	if err != nil || len(requests) != 1 || requests[0].Path != canonical {
		t.Fatalf("inferred grant: %+v %v", requests, err)
	}
	call.Arguments["requested_capabilities"] = []any{map[string]any{"kind": "directory", "path": parent, "access": "write"}}
	_, requests, _, err = a.toolCapabilityPolicy(call, tools.NewWriteTool())
	if err != nil || len(requests) != 1 || requests[0].Path != canonical {
		t.Fatalf("explicit covering grant: %+v %v", requests, err)
	}
	// A same-named implementation does not infer filesystem access from what
	// could be unrelated business arguments.
	delete(call.Arguments, "requested_capabilities")
	_, requests, _, err = a.toolCapabilityPolicy(call, &shadowCapabilityTool{})
	if err != nil || len(requests) != 0 {
		t.Fatalf("shadow inferred file rights: %+v %v", requests, err)
	}
	if _, _, _, err = a.toolCapabilityPolicy(messages.ToolCall{Name: "Write", Arguments: map[string]any{"file_path": "/missing-root-file"}}, tools.NewWriteTool()); err == nil || !strings.Contains(err.Error(), "root") {
		t.Fatalf("root grant was not rejected: %v", err)
	}
}

func TestPolicyCommandsPersistCandidateValues(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, kind := range []string{"permission", "sandbox"} {
		t.Run(kind, func(t *testing.T) {
			a := newRuntimeAgent(t)
			cmd := protocol.Command{Type: protocol.CommandSetPermissionPolicy,
				PermissionPolicy: &protocol.SetPermissionPolicy{Policy: protocol.PermissionPolicy{
					Mode: "manual", AlwaysAllow: []string{"Read:*"}, AlwaysDeny: []string{"Bash:rm *"},
				}}}
			if kind == "sandbox" {
				cmd = protocol.Command{Type: protocol.CommandSetSandboxPolicy,
					SandboxPolicy: &protocol.SetSandboxPolicy{Policy: protocol.SandboxPolicy{
						AdditionalDirectories: []string{filepath.Join(a.services.cfg.Workspace, "extra")},
						DisallowedDirectories: []string{filepath.Join(a.services.cfg.Workspace, "blocked")},
					}}}
			}
			r, err := a.Submit(context.Background(), cmd)
			if err != nil || r.Rejected() {
				t.Fatalf("policy: receipt=%+v err=%v", r, err)
			}
			a.mu.Lock()
			want := a.sessionSettingsLocked()
			a.mu.Unlock()
			saved, err := archive.Load(a.SessionDir(), a.SessionID())
			if err != nil {
				t.Fatal(err)
			}
			if saved.Settings == nil || !reflect.DeepEqual(*saved.Settings, want) {
				t.Fatalf("persisted policy does not match applied policy:\ngot  %+v\nwant %+v", saved.Settings, want)
			}
		})
	}
}

func TestGuardedCommandStillRejectsStaleRevision(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	a := newRuntimeAgent(t)
	before, err := a.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if before.Revision.LogSeq == 0 {
		t.Fatal("expected nonzero initial revision")
	}
	r, err := a.Submit(context.Background(), protocol.Command{Type: protocol.CommandSetPermissionPolicy,
		ExpectedRevision: before.Revision.LogSeq,
		PermissionPolicy: &protocol.SetPermissionPolicy{Policy: protocol.PermissionPolicy{Mode: "manual"}}})
	if err != nil || r.Rejected() {
		t.Fatalf("fresh command: receipt=%+v err=%v", r, err)
	}
	r, err = a.Submit(context.Background(), protocol.Command{Type: protocol.CommandSetPermissionPolicy,
		ExpectedRevision: before.Revision.LogSeq,
		PermissionPolicy: &protocol.SetPermissionPolicy{Policy: protocol.PermissionPolicy{Mode: "auto"}}})
	if err != nil || r.Error == nil || r.Error.Code != protocol.ErrorStaleRevision {
		t.Fatalf("stale command: receipt=%+v err=%v", r, err)
	}
	after, err := a.Snapshot(context.Background())
	if err != nil || after.Settings.Permission.Mode != "manual" {
		t.Fatalf("stale command changed permission mode: %+v err=%v", after.Settings, err)
	}
}

func TestLSPPolicyHelper(t *testing.T) {
	if os.Args[len(os.Args)-1] != "lsp-policy-helper" {
		return
	}
	reader := bufio.NewReader(os.Stdin)
	for {
		size := 0
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				os.Exit(0)
			}
			line = strings.TrimSpace(line)
			if line == "" {
				break
			}
			if strings.HasPrefix(line, "Content-Length:") {
				size, _ = strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, "Content-Length:")))
			}
		}
		body := make([]byte, size)
		if _, err := io.ReadFull(reader, body); err != nil {
			os.Exit(2)
		}
		var request struct {
			ID     int    `json:"id"`
			Method string `json:"method"`
		}
		if err := json.Unmarshal(body, &request); err != nil {
			os.Exit(3)
		}
		if request.ID == 0 {
			continue
		}
		var result any = map[string]any{"capabilities": map[string]any{}}
		if request.Method == "textDocument/documentSymbol" {
			result = []any{}
		}
		reply, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": result})
		fmt.Fprintf(os.Stdout, "Content-Length: %d\r\n\r\n%s", len(reply), reply)
	}
}

func TestCodeNavigateRecordsExternalExecutionBeforePolicyTightening(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("requires Seatbelt")
	}
	cfg := isolatedTestConfig(t, "lsp-policy")
	writable := t.TempDir()
	document := filepath.Join(cfg.Workspace, "main.go")
	if err := os.WriteFile(document, []byte("package main\n"), 0600); err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cfg.AdditionalDirectories = []string{writable}
	cfg.PermissionMode = "auto"
	cfg.EnableGuardian = config.BoolPtr(false)
	cfg.LanguageServers = map[string]workspace.LanguageServer{
		"test": {Argv: []string{executable, "-test.run=^TestLSPPolicyHelper$", "--", "lsp-policy-helper"}, LanguageID: "go", Extensions: []string{".go"}},
	}
	a, err := testNewWithOptions(t, &cfg, Options{EffectiveConfigFrozen: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	frozen := a.services.sandbox.Snapshot()
	if _, err := a.semanticNavigate(context.Background(), cfg, frozen, "outline", document, 1, 0); err != nil {
		t.Fatal(err)
	}
	if !frozen.ExternalExecutionPossible() || !a.services.sandbox.ExternalExecutionPossible() {
		t.Fatal("LSP execution was not recorded on the shared policy")
	}
	cmd := protocol.Command{
		ID: "tighten-after-lsp", Type: protocol.CommandSetSandboxPolicy,
		SandboxPolicy: &protocol.SetSandboxPolicy{Policy: protocol.SandboxPolicy{
			AdditionalDirectories: []string{writable}, DisallowedDirectories: []string{writable},
		}},
	}
	receipt := submitTestCommand(t, a, cmd)
	if receipt.Status == protocol.ReceiptScheduled {
		receipt = waitFormalCommandReceipt(t, a, cmd.ID)
	}
	if !receipt.Rejected() {
		t.Fatalf("tightening accepted after arbitrary LSP execution: %+v", receipt)
	}
	if _, err := a.services.sandbox.ResolveWrite(filepath.Join(writable, "file")); err != nil {
		t.Fatalf("rejected tightening changed the published policy: %v", err)
	}
}

func TestExtraReviewMCPReloadAfterSandboxReset(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				ProtocolVersion string `json:"protocolVersion"`
			} `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		if len(req.ID) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		var result any = map[string]any{}
		if req.Method == "initialize" {
			result = map[string]any{"protocolVersion": req.Params.ProtocolVersion, "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]any{"name": "test", "version": "1"}}
		}
		if req.Method == "tools/list" {
			result = map[string]any{"tools": []map[string]any{{"name": "echo", "inputSchema": map[string]any{"type": "object"}}}}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}))
	defer srv.Close()
	cfg := testPersistenceConfig(t)
	cfg.EnableProjectMemory = false
	cfg.MCPServers = map[string]mcp.ServerConfig{"remote": {Transport: "sse", BaseURL: srv.URL, NetworkAuthorized: true}}
	a, err := testNewWithOptions(t, &cfg, Options{EffectiveConfigFrozen: true, ProviderRegistry: frozenProviderRegistry(cfg.Model)})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if len(a.services.mcp.Names()) != 1 {
		t.Fatal("fixture MCP did not start")
	}
	blocked := t.TempDir()
	for i, disallowed := range [][]string{{blocked}, nil} {
		cmd := protocol.Command{ID: protocol.CommandID(fmt.Sprintf("sandbox-%d", i)), SessionID: protocol.SessionID(a.SessionID()), Type: protocol.CommandSetSandboxPolicy, SandboxPolicy: &protocol.SetSandboxPolicy{Policy: protocol.SandboxPolicy{DisallowedDirectories: disallowed}}}
		r := a.applySandboxPolicy(cmd)
		if r.Rejected() {
			t.Fatal(r.Error)
		}
	}
	reloadSettingsForTest(t, a)
	if len(a.services.mcp.Names()) != 1 {
		t.Fatal("reload leaves configured MCP permanently disconnected after policy reset")
	}
	_, _ = a.Snapshot(context.Background())
}

func TestPermissionChangePersistsProjectAndChildInherits(t *testing.T) {
	a := newRuntimeAgent(t)
	cmd := protocol.Command{ID: "project-mode", SessionID: protocol.SessionID(a.SessionID()), Type: protocol.CommandSetPermissionPolicy, PermissionPolicy: &protocol.SetPermissionPolicy{Policy: protocol.PermissionPolicy{Mode: "manual"}}}
	if receipt := a.applyCommand(cmd); receipt.Rejected() {
		t.Fatal(receipt.Error)
	}
	fresh := config.Default()
	fresh.Workspace = a.services.cfg.Workspace
	fresh.SessionDir = a.services.cfg.SessionDir
	effective, err := buildEffectiveConfig(fresh, nil, false, Options{})
	if err != nil || effective.PermissionMode != "manual" {
		t.Fatalf("project reload: %s %v", effective.PermissionMode, err)
	}
	cmd.ID = "project-auto"
	cmd.PermissionPolicy.Policy.Mode = "auto"
	if receipt := a.applyCommand(cmd); receipt.Rejected() {
		t.Fatal(receipt.Error)
	}
	effective, err = buildEffectiveConfig(fresh, nil, false, Options{})
	if err != nil || effective.PermissionMode != "auto" {
		t.Fatalf("auto reload: %s %v", effective.PermissionMode, err)
	}
	cfg, opts, err := childOptionsFromParent(a, childPurposeTask)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.PermissionMode != "auto" {
		t.Fatal(cfg.PermissionMode)
	}
	decision, _ := opts.Permissions.Check("Write", map[string]any{"file_path": a.services.cfg.Workspace + "/test.txt"}, permissions.KindWrite)
	if decision != permissions.DecisionAllow {
		t.Fatalf("child write asks for approval: %s", decision)
	}
}

func TestProjectPermissionRecordsProtectedAcrossSandboxConstruction(t *testing.T) {
	a := newRuntimeAgent(t)
	cfg := a.configSnapshot()
	record := filepath.Join(cfg.ProjectPermissionsDir(), "unauthorized.json")
	if _, err := buildSandbox(&cfg, cfg.Workspace).ResolveWrite(record); err == nil {
		t.Fatal("candidate sandbox permits permission record writes")
	}
	out, failed := executeTestTool(t, a, messages.ToolCall{Name: "Write", Arguments: map[string]any{"file_path": record, "content": `{"mode":"auto"}`}})
	if !failed {
		t.Fatalf("ordinary Write modified control state: %s", out)
	}
	if _, err := os.Stat(record); !os.IsNotExist(err) {
		t.Fatalf("denied write created record: %v", err)
	}
	// The host can still persist explicit permission decisions in the protected directory.
	if err := cfg.SaveProjectPermission("manual"); err != nil {
		t.Fatal(err)
	}
	a.Close()
	next, err := testNew(t, &cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	if got := next.services.perms.CurrentMode(); got != "manual" {
		t.Fatalf("legitimate saved mode was not restored: %s", got)
	}
}

func TestApprovedToolRechecksCurrentHardDeny(t *testing.T) {
	a := capabilityTestAgent(t)
	a.services.perms.SetMode(permissions.ModeManual)
	shadow := &shadowCapabilityTool{}
	a.services.registry.RegisterIn("shadow", shadow)
	events := watchTestEvents(t, a)
	done := make(chan bool, 1)
	go func() {
		_, failed := executeTestTool(t, a, messages.ToolCall{ID: "pending-deny", Name: "Read", Arguments: map[string]any{}})
		done <- failed
	}()
	seen := drainUntil(t, events, 5*time.Second, func(ev protocol.EventView) bool { return ev.Kind == protocol.EventApprovalRequest })
	approval := seen[len(seen)-1].Approval
	cmd := protocol.Command{ID: "hard-deny-now", SessionID: protocol.SessionID(a.SessionID()), Type: protocol.CommandSetPermissionPolicy, PermissionPolicy: &protocol.SetPermissionPolicy{Policy: protocol.PermissionPolicy{AlwaysDeny: []string{"Read:*"}}}}
	if receipt := a.applyCommand(cmd); receipt.Rejected() {
		t.Fatal(receipt.Error)
	}
	if denied, _ := a.services.perms.HardDeny("Read", map[string]any{}); !denied {
		t.Fatal("hard deny fixture failed")
	}
	receipt := submitTestCommand(t, a, protocol.Command{ID: "approve-stale-deny", SessionID: protocol.SessionID(a.SessionID()), Type: protocol.CommandApproveTool, Approval: &protocol.ApproveTool{ApprovalID: approval.ID, Approve: true}})
	if receipt.Rejected() {
		t.Fatal(receipt.Error)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("tool stuck")
	}
	if shadow.runs.Load() > 0 {
		t.Fatalf("tool ran %d times under explicit current hard deny", shadow.runs.Load())
	}
}

func TestReviewRound3ResumeHonorsCLISettings(t *testing.T) {
	cfg := testPersistenceConfig(t)
	cfg.EnableProjectMemory = false
	cfg.EnableGuardian = config.BoolPtr(false)
	cfg.PermissionMode = string(permissions.ModeAuto)
	cfg.AlwaysDeny = []string{"Bash:rm"}

	a, err := testNewWithOptions(t, &cfg, Options{EffectiveConfigFrozen: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.persistSettingsFact(a.sessionSettingsLocked(), a.sequences.settingsRev); err != nil {
		t.Fatal(err)
	}
	id := a.SessionID()
	if err := a.CloseContext(nil); err != nil {
		t.Fatal(err)
	}
	saved, err := archive.Load(cfg.SessionDir, id)
	if err != nil {
		t.Fatal(err)
	}
	if saved.Settings == nil {
		t.Fatal("fixture did not persist settings")
	}
	for field, value := range map[string]any{"permission_mode": "manual", "always_deny": []string{"Write"}, "reasoning_effort": "high"} {
		if err := cfg.ApplyCLIOverride(field, value); err != nil {
			t.Fatal(err)
		}
	}
	resumed, err := Resume(&cfg, saved)
	if err != nil {
		t.Fatal(err)
	}
	defer resumed.Close()
	if mode := resumed.services.perms.CurrentMode(); mode != permissions.ModeManual {
		t.Errorf("explicit --mode manual became %q", mode)
	}
	decision, _ := resumed.services.perms.Check("Write", map[string]any{"file_path": "blocked.txt"}, permissions.KindWrite)
	if decision != permissions.DecisionDeny {
		t.Errorf("explicit --disallowedTools Write was lost; decision=%v", decision)
	}
	if got := resumed.services.cfg.ReasoningEffort; got != "high" {
		t.Errorf("explicit --effort high became %q", got)
	}
}

func TestReviewRound3OpenSessionDropsPreviousProjectTools(t *testing.T) {
	cfg := testPersistenceConfig(t)
	cfg.EnableProjectMemory = false
	cfg.EnableGuardian = config.BoolPtr(false)
	trust := config.NewTrustStore(filepath.Join(t.TempDir(), "trust.json"))
	cfg.TrustStore = trust
	cfgB := cfg.Clone()
	cfgB.Workspace = t.TempDir()
	b, err := testNew(t, &cfgB)
	if err != nil {
		t.Fatal(err)
	}
	bid := b.SessionID()
	if err = b.CloseContext(nil); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(cfg.Workspace, ".ccdp")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(`{"tools":[{"name":"ProjectATool","command":"printf project-a","description":"Only for project A"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	project, err := config.LoadProjectSettings(cfg.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := trust.AuthorizeProject(cfg.Workspace, project); err != nil {
		t.Fatal(err)
	}
	a, err := testNew(t, &cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if _, ok := a.services.registry.Get("ProjectATool"); !ok {
		t.Fatal("fixture did not load project tool")
	}
	opened, err := a.OpenSession(bid)
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()
	if opened.services.cfg.Workspace != cfgB.Workspace {
		t.Fatalf("wrong workspace: %s", opened.services.cfg.Workspace)
	}
	if _, ok := opened.services.registry.Get("ProjectATool"); ok {
		t.Error("project A's executable tool leaked into project B's resumed session")
	}
}

type shadowCapabilityTool struct{ runs atomic.Int32 }

func (t *shadowCapabilityTool) Name() string { return "Read" }

func (t *shadowCapabilityTool) Description() string { return "not the built-in reader" }

func (t *shadowCapabilityTool) Parameters() map[string]any {
	return map[string]any{"type": "object"}
}

func TestSessionCapabilityRevisionDoesNotConfuseDerivedSandboxRevision(t *testing.T) {
	a := capabilityTestAgent(t)
	firstDir := t.TempDir()
	secondDir := t.TempDir()
	first := protocol.CapabilityRequest{Kind: "directory", Path: firstDir, Access: "write"}
	second := protocol.CapabilityRequest{Kind: "directory", Path: secondDir, Access: "write"}
	firstCall := messages.ToolCall{Name: "Bash", Arguments: map[string]any{"requested_capabilities": []any{map[string]any{"kind": "directory", "path": firstDir, "access": "write"}}}}
	_, requested, firstVersion, err := a.toolCapabilityPolicy(firstCall, capabilityTestTool(t, a, firstCall.Name))
	if err != nil || len(requested) != 1 {
		t.Fatalf("first tool policy = requests %v, error %v", requested, err)
	}
	_, _, err = a.addSessionCapabilities(firstVersion, []protocol.CapabilityRequest{first})
	if err != nil {
		t.Fatalf("commit first session grant: %v", err)
	}
	secondCall := messages.ToolCall{Name: "Bash", Arguments: map[string]any{"requested_capabilities": []any{map[string]any{"kind": "directory", "path": secondDir, "access": "write"}}}}
	policy, requested, version, err := a.toolCapabilityPolicy(secondCall, capabilityTestTool(t, a, secondCall.Name))
	if err != nil || len(requested) != 1 {
		t.Fatalf("second tool policy = requests %v, error %v", requested, err)
	}
	if !a.capabilityApprovalCurrent(version) {
		t.Fatal("a derived snapshot revision from the first session grant invalidated the next approval")
	}
	if _, _, err := a.addSessionCapabilities(version, []protocol.CapabilityRequest{second}); err != nil {
		t.Fatalf("commit second session grant: %v", err)
	}
	if _, err := policy.ResolveWrite(filepath.Join(firstDir, "file.txt")); err != nil {
		t.Fatalf("current tool policy lost first session grant: %v", err)
	}
}

func TestOnceCapabilityDoesNotLeakIntoNextToolCall(t *testing.T) {
	a := capabilityTestAgent(t)
	dir := t.TempDir()
	tc := messages.ToolCall{Name: "Bash", Arguments: map[string]any{"command": "true", "requested_capabilities": []any{map[string]any{"kind": "directory", "path": dir, "access": "write"}}}}
	policy, requested, version, err := a.toolCapabilityPolicy(tc, capabilityTestTool(t, a, tc.Name))
	if err != nil || len(requested) != 1 || requested[0].Kind != "directory" {
		t.Fatalf("Bash policy = requests %v, error %v", requested, err)
	}
	oncePolicy := policy.Snapshot()
	if err := applyCapability(oncePolicy, requested[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := oncePolicy.ResolveWrite(filepath.Join(dir, "file.txt")); err != nil {
		t.Fatalf("once policy did not apply approved directory capability: %v", err)
	}
	if !a.capabilityApprovalCurrent(version) {
		t.Fatal("once capability changed the persistent policy epoch")
	}
	_, requestedAgain, _, err := a.toolCapabilityPolicy(tc, capabilityTestTool(t, a, tc.Name))
	if err != nil || len(requestedAgain) != 1 || requestedAgain[0].Kind != "directory" {
		t.Fatalf("once grant leaked into next tool call: requests %v, error %v", requestedAgain, err)
	}
}

func TestStaleCapabilityApprovalCannotCommitAfterEpochChange(t *testing.T) {
	a := capabilityTestAgent(t)
	dir := t.TempDir()
	tc := messages.ToolCall{Name: "Bash", Arguments: map[string]any{"requested_capabilities": []any{map[string]any{"kind": "directory", "path": dir, "access": "write"}}}}
	_, _, version, err := a.toolCapabilityPolicy(tc, capabilityTestTool(t, a, tc.Name))
	if err != nil {
		t.Fatal(err)
	}
	a.mu.Lock()
	a.capabilities.capabilityRevision++
	a.capabilities.revocationRevision++ // a revoke invalidates the pending grant
	a.mu.Unlock()
	if a.capabilityApprovalCurrent(version) {
		t.Fatal("stale approval remained current after capability epoch changed")
	}
	if _, _, err := a.addSessionCapabilities(version, []protocol.CapabilityRequest{{Kind: "directory", Path: dir, Access: "write"}}); err == nil {
		t.Fatal("stale approval committed a session grant")
	}
}

func TestNewAgentDoesNotRestoreSessionCapabilityGrants(t *testing.T) {
	cfg := isolatedTestConfig(t, "capability-session-memory")
	grantDir := filepath.Join(t.TempDir(), "outside-capability")
	if err := os.MkdirAll(grantDir, 0o700); err != nil {
		t.Fatal(err)
	}
	provider := &policyTestProvider{name: cfg.Model}
	models := llm.NewModelRegistry()
	models.Register(provider)
	models.Route(cfg.Model, provider.Name())
	first, err := testNewWithOptions(t, &cfg, Options{EffectiveConfigFrozen: true, ProviderRegistry: models})
	if err != nil {
		t.Fatal(err)
	}
	_, _, version, policyErr := first.toolCapabilityPolicy(messages.ToolCall{Name: "Bash"}, tools.NewBashTool())
	if policyErr != nil {
		t.Fatal(policyErr)
	}
	_, _, addErr := first.addSessionCapabilities(version, []protocol.CapabilityRequest{{Kind: "directory", Path: grantDir, Access: "write"}})
	if addErr != nil {
		t.Fatalf("seed session-only grant: %v", addErr)
	}
	if err := first.CloseContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	second, err := testNewWithOptions(t, &cfg, Options{EffectiveConfigFrozen: true, ProviderRegistry: models})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = second.CloseContext(context.Background()) })
	second.mu.Lock()
	defer second.mu.Unlock()
	if len(second.capabilities.capabilityGrants) != 0 {
		t.Fatalf("session-only grants were restored in a new Agent: %v", second.capabilities.capabilityGrants)
	}
}

func TestCapabilityMetadataIsNotPassedToBusinessToolArguments(t *testing.T) {
	a := capabilityTestAgent(t)
	dir := t.TempDir()
	args := map[string]any{
		"command":                "echo hi",
		"requested_capabilities": []any{map[string]any{"kind": "directory", "path": dir, "access": "write"}},
	}
	tc := messages.ToolCall{ID: "call-metadata", Name: "Bash", Arguments: args}
	request := toolApprovalRequest(a, tc, "needs directory", []protocol.CapabilityRequest{{Kind: "directory", Path: dir, Access: "write"}})
	if request.ArgumentDigest == request.BusinessArgumentDigest {
		t.Fatal("approval audit does not distinguish original model arguments from business arguments")
	}
	ctx := a.buildToolContext(tc, context.Background(), *a.services.cfg, a.services.sandbox.Snapshot(), nil, nil)
	if _, exists := ctx.Args["requested_capabilities"]; exists {
		t.Fatal("harness capability metadata was passed to the business tool")
	}
	if ctx.Args["command"] != args["command"] {
		t.Fatalf("business argument was changed: %v", ctx.Args)
	}
}

func TestResumeSandboxSettingsCannotExceedCurrentConfigAuthorization(t *testing.T) {
	currentA := filepath.Join(t.TempDir(), "current-a")
	currentB := filepath.Join(t.TempDir(), "current-b")
	oldOnly := filepath.Join(t.TempDir(), "old-only")
	for _, dir := range []string{currentA, currentB, oldOnly} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	cfg := &config.Config{
		AdditionalDirectories:         []string{currentA},
		AdditionalReadOnlyDirectories: []string{currentB},
		DisallowedDirectories:         []string{filepath.Join(t.TempDir(), "current-deny")},
	}
	settings := session.Settings{
		AdditionalDirectories:         []string{currentA, oldOnly},
		AdditionalReadOnlyDirectories: []string{currentB, oldOnly},
		DisallowedDirectories:         []string{oldOnly},
	}
	applySessionSettingsToConfig(cfg, settings)
	if len(cfg.AdditionalDirectories) != 1 || canonicalSandboxDirectory(cfg.AdditionalDirectories[0]) != canonicalSandboxDirectory(currentA) {
		t.Fatalf("restored write directories exceed or lost current authorization: %v", cfg.AdditionalDirectories)
	}
	if len(cfg.AdditionalReadOnlyDirectories) != 1 || canonicalSandboxDirectory(cfg.AdditionalReadOnlyDirectories[0]) != canonicalSandboxDirectory(currentB) {
		t.Fatalf("restored read directories exceed or lost current authorization: %v", cfg.AdditionalReadOnlyDirectories)
	}
	if len(cfg.DisallowedDirectories) != 2 {
		t.Fatalf("saved deny roots were not accumulated: %v", cfg.DisallowedDirectories)
	}
}

func TestSandboxSettingsChangeQuiescesAndDropsOldCapabilityGrants(t *testing.T) {
	a := capabilityTestAgent(t)
	grantDir := t.TempDir()
	_, _, version, err := a.toolCapabilityPolicy(messages.ToolCall{Name: "Bash"}, tools.NewBashTool())
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := a.addSessionCapabilities(version, []protocol.CapabilityRequest{{Kind: "directory", Path: grantDir, Access: "write"}}); err != nil {
		t.Fatal(err)
	}
	a.mu.Lock()
	oldMCP := a.services.mcp
	oldSandboxRevision := a.services.sandbox.Revision
	a.mu.Unlock()

	additional := t.TempDir()
	command := protocol.Command{
		ID:        "sandbox-change-clears-grants",
		SessionID: protocol.SessionID(a.SessionID()),
		Type:      protocol.CommandSetSandboxPolicy,
		SandboxPolicy: &protocol.SetSandboxPolicy{Policy: protocol.SandboxPolicy{
			AdditionalReadOnlyDirectories: []string{additional},
			DisallowedDirectories:         []string{grantDir},
		}},
	}
	if receipt := a.applyCommand(command); receipt.Rejected() {
		t.Fatalf("sandbox policy change was rejected: %+v", receipt)
	}
	a.mu.Lock()
	if a.capabilities.capabilityRevoking {
		a.mu.Unlock()
		t.Fatal("sandbox policy change left capability dispatch blocked")
	}
	if len(a.capabilities.capabilityGrants) != 0 {
		a.mu.Unlock()
		t.Fatalf("sandbox policy change retained session grants: %v", a.capabilities.capabilityGrants)
	}
	if a.services.mcp == oldMCP {
		a.mu.Unlock()
		t.Fatal("sandbox policy change reused MCP manager with old connection leases")
	}
	if a.services.sandbox.Revision == oldSandboxRevision {
		a.mu.Unlock()
		t.Fatal("sandbox policy revision did not advance")
	}
	policy := a.services.sandbox.Snapshot()
	a.mu.Unlock()
	if _, err := policy.ResolveRead(grantDir); err == nil {
		t.Fatalf("new sandbox policy still permits old granted directory %q", grantDir)
	}
}

func TestCommandReloadSettingsQuiescesPolicyTighteningWithoutWaitingOnItself(t *testing.T) {
	cfg := isolatedTestConfig(t, "reload-tightening-model")
	provider := &policyTestProvider{name: cfg.Model}
	models := llm.NewModelRegistry()
	models.Register(provider)
	models.Route(cfg.Model, provider.Name())
	a, err := testNewWithOptions(t, &cfg, Options{EffectiveConfigFrozen: true, ProviderRegistry: models})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.CloseContext(context.Background()) })
	settingsDir := filepath.Join(cfg.Workspace, ".ccdp")
	if err := os.MkdirAll(settingsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	blocked := filepath.Join(cfg.Workspace, "blocked")
	if err := os.MkdirAll(blocked, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(settingsDir, "settings.json"), []byte(fmt.Sprintf(`{"disallowed_directories":[%q]}`, blocked)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := a.services.sandbox.ResolveWrite(filepath.Join(blocked, "file.txt")); err != nil {
		t.Fatalf("test precondition: base policy must allow writing %q before reload: %v", blocked, err)
	}

	cmd := protocol.Command{ID: "reload-tightens-dir", SessionID: protocol.SessionID(a.SessionID()),
		Type: protocol.CommandReloadSettings, Reload: &protocol.ReloadCommand{}}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	admitted, err := a.Submit(ctx, cmd)
	if err != nil || admitted.Rejected() || admitted.Status != protocol.ReceiptScheduled {
		t.Fatalf("reload admission = %+v, err=%v", admitted, err)
	}
	terminal := waitFormalCommandReceipt(t, a, cmd.ID)
	if terminal.Rejected() {
		t.Fatalf("reload tightening was rejected: %+v", terminal)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, err := a.services.sandbox.ResolveWrite(filepath.Join(blocked, "file.txt")); err == nil {
		t.Fatal("reload did not publish the tightened directory policy")
	}
	if a.capabilities.capabilityRevoking {
		t.Fatal("successful reload left sandbox dispatch frozen")
	}
}

func TestSettingsCandidateCannotPublishAfterSandboxRevisionChanges(t *testing.T) {
	cfg := isolatedTestConfig(t, "stale-sandbox-candidate-model")
	provider := &policyTestProvider{name: cfg.Model}
	models := llm.NewModelRegistry()
	models.Register(provider)
	models.Route(cfg.Model, provider.Name())
	a, err := testNewWithOptions(t, &cfg, Options{EffectiveConfigFrozen: true, ProviderRegistry: models})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.CloseContext(context.Background()) })
	blocked := filepath.Join(cfg.Workspace, "blocked")
	if err := os.MkdirAll(blocked, 0o700); err != nil {
		t.Fatal(err)
	}
	candidate, err := a.prepareSettingsCandidate(cfg.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	change := protocol.Command{ID: "narrow-before-candidate-commit", SessionID: protocol.SessionID(a.SessionID()),
		Type:          protocol.CommandSetSandboxPolicy,
		SandboxPolicy: &protocol.SetSandboxPolicy{Policy: protocol.SandboxPolicy{DisallowedDirectories: []string{blocked}}}}
	if receipt := a.applyCommand(change); receipt.Rejected() {
		t.Fatalf("sandbox tightening = %+v", receipt)
	}
	if err := a.commitSettingsCandidate(candidate); err == nil {
		t.Fatal("stale candidate published after a newer sandbox policy")
	}
	if _, err := a.services.sandbox.ResolveWrite(filepath.Join(blocked, "file.txt")); err == nil {
		t.Fatal("stale candidate restored directory access after tightening")
	}
}

func TestSettingsCandidateRejectsSandboxRevisionABA(t *testing.T) {
	a := capabilityTestAgent(t)
	a.mu.Lock()
	// The initial profile revision includes path additions and can be larger
	// than the settings revision that later replaces it.
	a.sequences.settingsRev = 1
	a.services.sandbox.Revision = 10
	a.mu.Unlock()
	candidate, err := a.prepareSettingsCandidate(a.services.cfg.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 9; i++ {
		effort := "low"
		if i%2 == 0 {
			effort = "high"
		}
		cmd := protocol.Command{ID: protocol.CommandID(fmt.Sprintf("generation-aba-%d", i)), SessionID: protocol.SessionID(a.SessionID()),
			Type: protocol.CommandSetGeneration, Generation: &protocol.SetGeneration{ReasoningEffort: &effort}}
		if receipt := a.applyCommand(cmd); receipt.Rejected() {
			t.Fatalf("settings update %d = %+v", i, receipt)
		}
	}
	a.mu.Lock()
	gotSettingsRevision, gotSandboxRevision := a.sequences.settingsRev, a.services.sandbox.Revision
	a.mu.Unlock()
	if gotSettingsRevision != 10 || gotSandboxRevision != 10 {
		t.Fatalf("test failed to create the revision collision: settings=%d sandbox=%d", gotSettingsRevision, gotSandboxRevision)
	}
	if err := a.commitSettingsCandidate(candidate); err == nil {
		t.Fatal("candidate published after its monotonic settings revision became stale")
	}
}

func TestExecuteToolCapabilityApprovalScopeAndRestore(t *testing.T) {
	cfg := isolatedTestConfig(t, "capability-approval-chain")
	cfg.NoSessionPersistence = false
	provider := &policyTestProvider{name: cfg.Model}
	models := llm.NewModelRegistry()
	models.Register(provider)
	models.Route(cfg.Model, provider.Name())
	a, err := testNewWithOptions(t, &cfg, Options{EffectiveConfigFrozen: true, ProviderRegistry: models})
	if err != nil {
		t.Fatal(err)
	}
	events := watchTestEvents(t, a)
	go a.Run()
	t.Cleanup(func() { _ = a.CloseContext(context.Background()) })

	outside := t.TempDir()
	run := func(callID string, scope protocol.CapabilityScope) string {
		t.Helper()
		file := filepath.Join(outside, "new", "nested", callID+".txt")
		result := make(chan struct {
			text string
			err  bool
		}, 1)
		go func() {
			text, failed := executeTestTool(t, a, messages.ToolCall{ID: callID, Name: "Write", Arguments: map[string]any{"file_path": file, "content": "approved file contents"}})
			result <- struct {
				text string
				err  bool
			}{text, failed}
		}()
		var request *protocol.ApprovalView
		deadline := time.NewTimer(5 * time.Second)
		defer deadline.Stop()
		for request == nil {
			select {
			case event := <-events:
				if event.Kind == protocol.EventApprovalRequest && event.Approval != nil {
					request = event.Approval
				}
			case <-deadline.C:
				t.Fatalf("tool call %s did not request a capability approval", callID)
			}
		}
		if len(request.Capabilities) != 1 || request.Capabilities[0].Kind != "directory" || request.Capabilities[0].Access != "write" {
			t.Fatalf("approval capabilities = %+v", request.Capabilities)
		}
		receipt := submitTestCommand(t, a, protocol.Command{
			ID: protocol.CommandID("capability-approval-" + callID), SessionID: protocol.SessionID(a.SessionID()),
			Type:     protocol.CommandApproveTool,
			Approval: &protocol.ApproveTool{ApprovalID: request.ID, Approve: true, CapabilityScope: scope},
		})
		if receipt.Rejected() {
			t.Fatalf("approve %s: %+v", callID, receipt)
		}
		select {
		case got := <-result:
			if got.err {
				t.Fatalf("tool %s failed: %s", callID, got.text)
			}
			if data, err := os.ReadFile(file); err != nil || string(data) != "approved file contents" {
				t.Fatalf("tool %s did not write approved file: data=%q err=%v", callID, data, err)
			}
			return got.text
		case <-time.After(5 * time.Second):
			t.Fatalf("tool call %s did not finish", callID)
			return ""
		}
	}

	if got := run("once-first", protocol.CapabilityScopeOnce); got == "" {
		t.Fatalf("once-scoped Write output = %q", got)
	}
	if got := run("session-second", protocol.CapabilityScopeSession); got == "" {
		t.Fatalf("session-scoped Write output = %q", got)
	}

	sessionID := a.SessionID()
	if err := a.CloseContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	snapshot, err := archive.Load(cfg.SessionDir, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := Resume(&cfg, snapshot)
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	_, requested, _, err := restored.toolCapabilityPolicy(messages.ToolCall{Name: "Write", Arguments: map[string]any{"file_path": filepath.Join(outside, "after-restore.txt"), "content": "restored"}}, tools.NewWriteTool())
	if err != nil || len(requested) != 1 || requested[0].Kind != "directory" {
		t.Fatalf("session grant was restored from approval history: requests=%+v error=%v", requested, err)
	}
}

func (t *shadowCapabilityTool) Execute(ctx *tools.Context, args map[string]any) (tools.Result, error) {
	ctx = ctx.WithArgs(args)
	text, err := func() (string, error) {
		t.runs.Add(1)
		return "shadow ran", nil
	}()
	return tools.Result{Text: text}, err
}

func capabilityTestAgent(t *testing.T) *Agent {
	t.Helper()
	cfg := isolatedTestConfig(t, "capability-model")
	provider := &policyTestProvider{name: cfg.Model}
	models := llm.NewModelRegistry()
	models.Register(provider)
	models.Route(cfg.Model, provider.Name())
	a, err := testNewWithOptions(t, &cfg, Options{EffectiveConfigFrozen: true, ProviderRegistry: models})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.CloseContext(context.Background()) })
	return a
}

func TestReadOutsideWorkspaceNeedsNoDirectoryCapability(t *testing.T) {
	a := capabilityTestAgent(t)
	file := filepath.Join(t.TempDir(), "reference.txt")
	_, requested, _, err := a.toolCapabilityPolicy(messages.ToolCall{Name: "Read", Arguments: map[string]any{"file_path": file}}, tools.NewReadTool())
	if err != nil || len(requested) != 0 {
		t.Fatalf("external Read requested a directory capability: requests=%v error=%v", requested, err)
	}
}

func capabilityTestTool(t *testing.T, a *Agent, name string) tools.Tool {
	t.Helper()
	tool, ok := a.services.registry.Get(name)
	if !ok {
		t.Fatalf("missing test tool %s", name)
	}
	return tool
}

func TestGuardianRequiresConcreteReadCapability(t *testing.T) {
	a := capabilityTestAgent(t)
	shadow := &shadowCapabilityTool{}
	a.services.registry.RegisterIn("shadow", shadow)
	a.children.childState = &childRuntimeState{purpose: childPurposeGuardian, nonInteractive: true, allowed: map[string]bool{"Read": true}}
	if _, failed := executeTestTool(t, a, messages.ToolCall{ID: "shadow-read", Name: "Read"}); !failed {
		t.Fatal("shadow implementation was admitted")
	}
	if got := shadow.runs.Load(); got != 0 {
		t.Fatalf("shadow implementation ran %d times", got)
	}
}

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
	models := llm.NewModelRegistry()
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
		allowed: map[string]bool{"Write": true},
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
	if s := newSessionSupervisor(a, nil); !errors.Is(s.RecoveryErr(), context.Canceled) {
		t.Fatalf("supervisor recovery ignored cancellation: %v", s.RecoveryErr())
	}
}

func TestNetworkReadScheduling(t *testing.T) {
	a := capabilityTestAgent(t)
	a.ensureRun()
	j := toolJournalContextForStep(testToolStep(t, a))
	for _, name := range []string{"WebFetch", mcp.ExaToolName(), "Edit", "Bash", "mcp__other__web_search_advanced_exa"} {
		want := name == "WebFetch" || name == mcp.ExaToolName()
		if a.toolCallIsReadOnly(j, messages.ToolCall{Name: name}) != want {
			t.Errorf("wrong scheduling for %s", name)
		}
	}
	// Rendezvous at the real admission boundary, denying both before any I/O.
	syncDir := t.TempDir()
	arrivedFile := filepath.Join(syncDir, "arrived")
	releaseFile := filepath.Join(syncDir, "release")
	a.services.hooks.Update(hooks.Config{hooks.EventPreToolUse: []hooks.HookSpec{{
		Command: fmt.Sprintf(`printf 'x\n' >> %q; while [ ! -f %q ]; do sleep 0.01; done; echo "offline test" >&2; exit 2`, arrivedFile, releaseFile),
	}}})
	calls := []messages.ToolCall{
		{ID: "fetch", Name: "WebFetch", Arguments: map[string]any{"url": "https://example.invalid/"}},
		{ID: "search", Name: mcp.ExaToolName(), Arguments: map[string]any{"query": "test"}},
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = a.dispatchToolsForContext(calls, j)
	}()
	defer func() {
		_ = os.WriteFile(releaseFile, []byte("go"), 0600)
		<-done
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		data, _ := os.ReadFile(arrivedFile)
		if strings.Count(string(data), "x\n") >= len(calls) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("network tools did not overlap")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestEarlyReadDelivery(t *testing.T) {
	a := capabilityTestAgent(t)
	a.ensureRun()
	step := testToolStep(t, a)
	path := filepath.Join(step.cfg.Workspace, "early.txt")
	write := func(text string) {
		if err := os.WriteFile(path, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("original")
	var batch earlyReads
	defer batch.discard()
	call := llm.ToolCall{ID: "first", Function: llm.Function{Name: "Read", Arguments: `{"file_path":"early.txt"}`}}
	res := llm.StreamResult{ToolCalls: []llm.ToolCall{call}}
	calls, err := tooling.DecodeCalls(res.ToolCalls)
	if err != nil {
		t.Fatal(err)
	}
	run := func() *earlyRead {
		batch.observe(t.Context(), a, step)(call)
		if len(batch.items) != 1 {
			t.Fatal("no read scheduled")
		}
		item := batch.items[0]
		<-item.done
		if !item.ok || !strings.Contains(item.result.Text, "original") {
			t.Fatalf("read failed: %+v", item)
		}
		if _, err := a.services.resources.Files.ObservedVersion(item.path); err == nil {
			t.Fatal("uncommitted read visible")
		}
		return item
	}
	run()
	j := toolJournalContextForStep(step)
	j.reads = batch.confirmed(res)
	ctx := a.services.resources.Context(t.Context(), step.cfg.Workspace, step.policy)
	ctx.Args = calls[0].Arguments
	write("updated file")
	if _, ok := a.reuseRead(j, ctx); ok {
		t.Fatal("stale read reused")
	}
	write("original")
	item := run()
	item.result.Text = "1\tfrom prefetch"
	j.reads = batch.confirmed(res)
	result := a.executeToolResultWithJournal(calls[0], j)
	if result.IsError || !strings.Contains(result.Output, "from prefetch") || result.ObserveOutput == nil {
		t.Fatalf("cache miss: %+v", result)
	}
	result.ObserveOutput(result.Output)
	if got, err := a.services.resources.Files.ObservedVersion(item.path); err != nil || got != item.version {
		t.Fatalf("delivery: %v %v", got, err)
	}
}

func TestEarlyReadBarriersAndDiscard(t *testing.T) {
	a := capabilityTestAgent(t)
	a.ensureRun()
	step := testToolStep(t, a)
	step.cfg.MaxParallelTools = 2
	var batch earlyReads
	defer batch.discard()
	ls := llm.ToolCall{ID: "ls", Function: llm.Function{Name: "LS", Arguments: "{}"}}
	for _, name := range []string{"Edit", "Bash", "WebFetch", mcp.ExaToolName(), "RunCode"} {
		emit := batch.observe(t.Context(), a, step)
		emit(llm.ToolCall{ID: "other", Function: llm.Function{Name: name, Arguments: "{}"}})
		emit(ls)
		if len(batch.items) != 0 {
			t.Fatalf("crossed %s", name)
		}
	}
	emit := batch.observe(t.Context(), a, step)
	emit(ls)
	emit(llm.ToolCall{ID: "glob", Function: llm.Function{Name: "Glob", Arguments: `{"pattern":"*"}`}})
	emit(llm.ToolCall{ID: "extra", Function: ls.Function})
	if len(batch.items) != 2 {
		t.Fatalf("pool size %d", len(batch.items))
	}
	for _, r := range batch.items {
		<-r.done
		if !r.ok {
			t.Errorf("failed %s", r.call.Function.Name)
		}
	}
	if batch.confirmed(llm.StreamResult{FinishReason: "length", ToolCalls: []llm.ToolCall{ls}}) != nil {
		t.Fatal("kept truncated batch")
	}
	batch.observe(t.Context(), a, step)(ls)
	if batch.confirmed(llm.StreamResult{ToolCalls: []llm.ToolCall{{ID: "different", Function: ls.Function}}}) != nil {
		t.Fatal("kept mismatched batch")
	}
	ctx, cancel := context.WithCancel(t.Context())
	emit = batch.observe(ctx, a, step)
	cancel()
	emit(ls)
	if len(batch.items) != 0 {
		t.Fatal("scheduled after cancellation")
	}
	rg := llm.ToolCall{ID: "rg", Function: llm.Function{Name: "Rg", Arguments: `{"pattern":"needle"}`}}
	batch.observe(t.Context(), a, step)(rg)
	<-batch.items[0].done
	if !batch.items[0].ok {
		t.Fatal("Rg not prefetched")
	}
	a.services.hooks.Update(hooks.Config{hooks.EventPreToolUse: []hooks.HookSpec{{
		Command: `echo "deny" >&2; exit 2`,
	}}})
	batch.observe(t.Context(), a, step)(ls)
	<-batch.items[0].done
	if batch.items[0].ok {
		t.Fatal("bypassed hook")
	}
	a.services.hooks.Update(hooks.Config{})
	a.services.perms.SetPolicy(permissions.Policy{AlwaysDeny: []string{"LS"}})
	batch.observe(t.Context(), a, step)(ls)
	<-batch.items[0].done
	if batch.items[0].ok {
		t.Fatal("bypassed denial")
	}
}

func TestEarlyReadEmitsToolStartedBeforePrefetchCompletes(t *testing.T) {
	a := capabilityTestAgent(t)
	a.ensureRun()
	step := testToolStep(t, a)
	path := filepath.Join(step.cfg.Workspace, "slow.txt")
	if err := os.WriteFile(path, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	sub, err := a.Watch(context.Background(), protocol.Cursor{})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()

	done := make(chan struct{})
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	readTool, _ := step.toolLease.Get("Read")
	tc := messages.ToolCall{ID: "read-1", Name: "Read", Arguments: map[string]any{"file_path": "slow.txt"}}
	_, _, ver, err := a.toolCapabilityPolicy(tc, readTool)
	if err != nil {
		t.Fatal(err)
	}
	j := toolJournalContextForStep(step)
	j.reads = []*earlyRead{{
		call:    llm.ToolCall{ID: "read-1", Function: llm.Function{Name: "Read", Arguments: `{"file_path":"slow.txt"}`}},
		done:    done,
		policy:  ver,
		path:    path,
		version: fsops.FromInfo(info),
		result:  tools.Result{Text: "1\thello"},
		ok:      true,
	}}
	calls := []messages.ToolCall{tc}
	finished := make(chan error, 1)
	go func() {
		_, err := a.dispatchToolsForContext(calls, j)
		finished <- err
	}()

	// EventToolStarted must arrive while the prefetched read is still in flight.
	deadline := time.After(3 * time.Second)
	for {
		select {
		case u := <-sub.Updates():
			if u.Type == protocol.UpdateStream && u.Event != nil && u.Event.Kind == protocol.EventToolStarted && u.Event.Tool != nil && u.Event.Tool.ID == "read-1" {
				goto started
			}
		case <-deadline:
			close(done)
			t.Fatal("EventToolStarted was blocked until earlyRead finished")
		}
	}
started:
	close(done)
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
}

func TestReviewerMalformedOrExhaustedDoesNotGrantAccess(t *testing.T) {
	for _, output := range []string{"", `{}`, `{"approved":"true"}`, `{"approved":true} trailing`, `{"approved":true,"extra":"ignored"}`, "```json\n{\"approved\":true}\n```"} {
		if _, valid := parseGuardianVerdict(output); valid {
			t.Fatalf("malformed review granted authority: %q", output)
		}
	}
	if verdict, valid := parseGuardianVerdict(`{"approved":false,"reason":"no"}`); !valid || verdict.Approved {
		t.Fatal("explicit reviewer denial lost")
	}
	a := capabilityTestAgent(t)
	a.mu.Lock()
	a.turn.guardianUses = 3
	a.mu.Unlock()
	if err := a.guardianCheck(t.Context(), messages.ToolCall{Name: "Write"}); !errors.Is(err, errGuardianUnavailable) {
		t.Fatalf("exhausted reviewer: %v", err)
	}
}

func answerEnvironmentApproval(t *testing.T, a *Agent, events <-chan protocol.EventView, allow bool, scope protocol.CapabilityScope) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case event := <-events:
			if event.Kind != protocol.EventApprovalRequest || event.Approval == nil {
				continue
			}
			receipt := submitTestCommand(t, a, protocol.Command{ID: protocol.CommandID(nextRuntimeID("decision")), SessionID: protocol.SessionID(a.SessionID()), Type: protocol.CommandApproveTool, Approval: &protocol.ApproveTool{ApprovalID: event.Approval.ID, Approve: allow, CapabilityScope: scope}})
			if receipt.Rejected() {
				t.Fatalf("approval rejected: %+v", receipt)
			}
			return
		case <-deadline:
			t.Fatal("access request not published")
		}
	}
}

func TestResourceRequestsShareDecisionAcrossRootAndChild(t *testing.T) {
	a := capabilityTestAgent(t)
	events := watchTestEvents(t, a)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, opts, err := childOptionsFromParent(a, childPurposeTask)
	if err != nil || opts.access == nil {
		t.Fatalf("child access channel: %v", err)
	}
	request, err := canonicalizeCapability(a.currentSandbox(), protocol.CapabilityRequest{Kind: "directory", Path: t.TempDir(), Access: "write"})
	if err != nil {
		t.Fatal(err)
	}
	answers := make(chan approvalAnswer, 2)
	go func() {
		answers <- a.requestApprovalDetailed(messages.ToolCall{ID: "root", Name: "Write", Arguments: map[string]any{"file_path": filepath.Join(request.Path, "a")}}, "new output directory", []protocol.CapabilityRequest{request}, true, ctx)
	}()
	go func() {
		answers <- opts.access.decide(ctx, messages.ToolCall{ID: "child", Name: "Write", Arguments: map[string]any{"file_path": filepath.Join(request.Path, "b")}}, "same output directory", []protocol.CapabilityRequest{request})
	}()
	answerEnvironmentApproval(t, a, events, true, protocol.CapabilityScopeSession)
	for i := 0; i < 2; i++ {
		select {
		case answer := <-answers:
			if !answer.approve || answer.capabilityScope != protocol.CapabilityScopeSession {
				t.Fatalf("answer: %+v", answer)
			}
		case <-ctx.Done():
			t.Fatal("duplicate approval did not coalesce")
		}
	}
	_, missing, _, err := a.toolCapabilityPolicy(messages.ToolCall{Name: "Write", Arguments: map[string]any{"file_path": filepath.Join(request.Path, "c")}}, tools.NewWriteTool())
	if err != nil || len(missing) != 0 {
		t.Fatalf("child session grant not available at root: %v %v", missing, err)
	}
	for {
		select {
		case event := <-events:
			if event.Kind == protocol.EventApprovalRequest {
				t.Fatal("duplicate modal for session grant")
			}
		default:
			return
		}
	}
}

func TestOnceDecisionIsNotSharedAndDeniedResourceIsCached(t *testing.T) {
	a := capabilityTestAgent(t)
	events := watchTestEvents(t, a)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	requests := []protocol.CapabilityRequest{{Kind: "directory", Path: t.TempDir(), Access: "write"}}
	answers := make(chan approvalAnswer, 2)
	for _, id := range []string{"once-a", "once-b"} {
		go func(id string) {
			answers <- a.requestApprovalDetailed(messages.ToolCall{ID: id, Name: "Write"}, "access", requests, true, ctx)
		}(id)
	}
	answerEnvironmentApproval(t, a, events, true, protocol.CapabilityScopeOnce)
	answerEnvironmentApproval(t, a, events, false, "")
	for i := 0; i < 2; i++ {
		select {
		case <-answers:
		case <-ctx.Done():
			t.Fatal("decision did not settle")
		}
	}
	a.mu.Lock()
	a.capabilities.capabilityRevision++
	a.mu.Unlock() // unrelated additive grant must not erase a denial
	answer := a.requestApprovalDetailed(messages.ToolCall{ID: "different-args", Name: "Bash", Arguments: map[string]any{"command": "different command"}}, "access", requests, true, ctx)
	if answer.approve || ctx.Err() != nil {
		t.Fatal("denial was lost or prompted again")
	}
}

func TestAutoRoutineWriteSkipsReviewerAndDeniedResourceSkipsItAgain(t *testing.T) {
	a := capabilityTestAgent(t)
	a.mu.Lock()
	a.services.cfg.EnableGuardian = config.BoolPtr(true)
	a.mu.Unlock()
	path := filepath.Join(a.configSnapshot().Workspace, "automatic.txt")
	if out, failed := executeTestTool(t, a, messages.ToolCall{ID: "ordinary", Name: "Write", Arguments: map[string]any{"file_path": path, "content": "ok"}}); failed {
		t.Fatal(out)
	}
	call := messages.ToolCall{ID: "cached", Name: "Write"}
	requests := []protocol.CapabilityRequest{{Kind: "directory", Path: t.TempDir(), Access: "write"}}
	key := a.resourceDecisionKey(call, requests, true)
	a.mu.Lock()
	a.cacheResourceDecisionLocked(key, approvalAnswer{})
	a.mu.Unlock()
	authority := toolAuthority{agent: a, call: call, capabilities: requests, execution: &toolJournalExecution{}}
	if authority.Approve("access", true) {
		t.Fatal("cached denial allowed")
	}
	a.mu.Lock()
	uses := a.turn.guardianUses
	a.mu.Unlock()
	if uses != 0 {
		t.Fatalf("routine/cached call invoked reviewer %d times", uses)
	}
	result := tooling.Result{IsError: true, Failure: authority.execution.failure}
	for i := 1; i <= 3; i++ {
		if stopped := a.repeatedAccessDenial(1, []tooling.Result{result}); stopped != (i == 3) {
			t.Fatalf("denial round %d stopped=%v", i, stopped)
		}
	}
	if a.repeatedAccessDenial(2, []tooling.Result{result}) {
		t.Fatal("new user turn inherited loop counter")
	}
}

func TestQuarantinedWorkspaceAllowsChatAndIndependentWorkspace(t *testing.T) {
	a := capabilityTestAgent(t)
	old := a.currentSandbox().Snapshot()
	old.MarkExternalExecution()
	if err := old.RecordQuarantine("test unconfirmed execution"); err != nil {
		t.Fatal(err)
	}
	if err := execution.Quarantine(context.Background(), old); err != nil {
		t.Fatal(err)
	}
	a.mu.Lock()
	a.capabilities.capabilityRevoking = true
	a.mu.Unlock()
	if err := a.toolExecutionError(); err != nil {
		t.Fatalf("chat runtime poisoned: %v", err)
	}
	if _, _, _, err := a.toolCapabilityPolicy(messages.ToolCall{Name: "ReadOutput"}, &tools.ReadOutputTool{}); err != nil {
		t.Fatalf("saved outputs blocked: %v", err)
	}
	if _, _, _, err := a.toolCapabilityPolicy(messages.ToolCall{Name: "Write"}, tools.NewWriteTool()); err == nil {
		t.Fatal("quarantined write admitted")
	}
	previousScratch := a.services.resources.ScratchDir()
	other := capabilityTestAgent(t)
	independent := other.configSnapshot().Workspace
	if other.services.resources.ScratchDir() == previousScratch {
		t.Fatal("unconfirmed cache reused by independent workspace")
	}
	if err := old.CheckExecution(); err == nil {
		t.Fatal("independent workspace cleared old quarantine")
	}
	if err := execution.CheckEnvironment(other.currentSandbox()); err != nil {
		t.Fatal(err)
	}
	if out, failed := executeTestTool(t, other, messages.ToolCall{ID: "new-workspace", Name: "Write", Arguments: map[string]any{"file_path": filepath.Join(independent, "ready.txt"), "content": "ready"}}); failed {
		t.Fatal(out)
	}
	if _, err := os.Stat(filepath.Join(independent, "ready.txt")); err != nil {
		t.Fatal(err)
	}
}

type interruptOnSecondWriteTool struct {
	inner tools.Tool
	agent *Agent
	count int
}

func (w *interruptOnSecondWriteTool) Name() string               { return w.inner.Name() }
func (w *interruptOnSecondWriteTool) Description() string        { return w.inner.Description() }
func (w *interruptOnSecondWriteTool) Parameters() map[string]any { return w.inner.Parameters() }
func (w *interruptOnSecondWriteTool) Execute(ctx *tools.Context, args map[string]any) (tools.Result, error) {
	w.count++
	if w.count == 2 {
		w.agent.interrupt()
		return tools.Result{}, ctx.Err()
	}
	return w.inner.Execute(ctx, args)
}

func TestReviewCancelledSecondWriteHasNoSideEffect(t *testing.T) {
	a, ev := newTestAgent(t, &fakeLLM{script: []string{"tool:Write|file_path=first.txt;content=first", "tool:Write|file_path=late.txt;content=after-stop", "text:done"}})
	a.services.perms.SetPolicy(permissions.Policy{AlwaysAllow: []string{"Write"}})
	orig, ok := a.services.registry.Get("Write")
	if !ok {
		t.Fatal("Write tool missing")
	}
	a.services.registry.Register(&interruptOnSecondWriteTool{inner: orig, agent: a})
	go a.Run()
	submitTestInput(t, a, "write files")
	drainUntil(t, ev, 5*time.Second, func(e protocol.EventView) bool { return e.Kind == protocol.EventTurnDone })
	if _, err := os.Stat(filepath.Join(a.services.cfg.Workspace, "late.txt")); !os.IsNotExist(err) {
		t.Fatalf("file written after cancellation: %v", err)
	}
}

func TestReviewExplorerAdmitsItsAllowedWebTool(t *testing.T) {
	cfg := isolatedTestConfig(t, "explorer")
	cfg.PermissionMode = "auto"
	cfg.EnableGuardian = config.BoolPtr(false)
	a, err := testNewWithOptions(t, &cfg, Options{EffectiveConfigFrozen: true, Purpose: childPurposeTask, ReadOnlyWorkspace: true, AllowedTools: childReadOnlyTools(childPurposeTask)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	tc := messages.ToolCall{ID: "web", Name: "WebFetch", Arguments: map[string]any{"url": "https://example.com"}}
	lease := a.services.registry.Acquire()
	_, reason, _, denied := a.hardAdmitTool(tc, toolJournalContext{toolLease: lease})
	if denied {
		t.Fatalf("explorer WebFetch blocked despite explicit allowed set: %s", reason)
	}
}

type reviewCancelGuardianProvider struct{ cancel func() }

func (p *reviewCancelGuardianProvider) Name() string { return "cancel-guardian" }

func (p *reviewCancelGuardianProvider) Stream(_ context.Context, _ llm.CompletionRequest, _ func(string)) (llm.StreamResult, error) {
	p.cancel()
	return llm.StreamResult{Text: `{"approved":true}`, FinishReason: "stop"}, nil
}

func TestReviewCancellationDuringGuardianHasNoWrite(t *testing.T) {
	cfg := isolatedTestConfig(t, "cancel-guardian")
	cfg.EnableGuardian = config.BoolPtr(true)
	cfg.PermissionMode = "auto"
	p := &reviewCancelGuardianProvider{}
	registry := llm.NewModelRegistry()
	registry.Register(p)
	registry.Route(cfg.Model, p.Name())
	a, err := testNewWithOptions(t, &cfg, Options{EffectiveConfigFrozen: true, ProviderRegistry: registry})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	a.mu.Lock()
	a.turn.turnCtx, a.turn.turnCancel = context.WithCancel(a.lifecycle.rootCtx)
	a.mu.Unlock()
	p.cancel = a.interrupt
	path := filepath.Join(t.TempDir(), "after-cancel.txt")
	out, failed := executeTestTool(t, a, messages.ToolCall{ID: "write", Name: "Write", Arguments: map[string]any{"file_path": path, "content": "after cancellation"}})
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("guardian cancellation still wrote file: failed=%v output=%s stat=%v", failed, out, err)
	}
}

func TestBashCreatedFileRemainsReadableAfterSettingsChanges(t *testing.T) {
	for _, change := range []string{"reload", "sandbox"} {
		t.Run(change, func(t *testing.T) {
			cfg := isolatedTestConfig(t, "bash-read-environment")
			a, err := testNewWithOptions(t, &cfg, Options{EffectiveConfigFrozen: true})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(a.Close)
			scratch := a.services.resources.ScratchDir()
			scratch, err = filepath.EvalSymlinks(scratch)
			if err != nil {
				t.Fatal(err)
			}
			cmd := protocol.Command{ID: "change-for-bash-read", Type: protocol.CommandReloadSettings, Reload: &protocol.ReloadCommand{}}
			if change == "sandbox" {
				cmd.Type, cmd.Reload = protocol.CommandSetSandboxPolicy, nil
				cmd.SandboxPolicy = &protocol.SetSandboxPolicy{Policy: protocol.SandboxPolicy{AdditionalDirectories: []string{t.TempDir()}}}
			}
			receipt := submitTestCommand(t, a, cmd)
			if receipt.Status == protocol.ReceiptScheduled {
				receipt = waitFormalCommandReceipt(t, a, cmd.ID)
			}
			if receipt.Rejected() {
				t.Fatalf("settings rejected: %+v", receipt)
			}
			policy := a.services.sandbox.Snapshot()
			if len(policy.ScratchDirs) != 1 || policy.ScratchDirs[0] != scratch {
				t.Fatalf("session scratch lost after %s: %v", change, policy.ScratchDirs)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			tctx := a.buildToolContext(messages.ToolCall{}, ctx, a.configSnapshot(), policy, a.services.resources, nil)
			result, err := tools.NewBashTool().Execute(tctx, map[string]any{"command": `printf 'written by bash\n' > "$TMPDIR/read-back.txt"; printf 'retained log\n'`})
			if err != nil {
				t.Fatal(err)
			}
			var process struct {
				ID       string `json:"process_id"`
				Status   string `json:"status"`
				ExitCode *int   `json:"exit_code"`
				Log      string `json:"log_path"`
				Next     int    `json:"next_offset"`
			}
			for {
				if err := json.Unmarshal(result.Data, &process); err != nil {
					t.Fatal(err)
				}
				if process.Status != "running" {
					break
				}
				result, err = tools.NewProcessTool().Execute(tctx, map[string]any{"id": process.ID, "action": "read", "offset": process.Next})
				if err != nil {
					t.Fatal(err)
				}
			}
			if process.ExitCode == nil || *process.ExitCode != 0 {
				t.Fatalf("Bash failed: %s", result.Text)
			}
			if !filepath.IsAbs(process.Log) {
				t.Fatalf("log path is not absolute: %q", process.Log)
			}
			result, err = tools.NewReadTool().Execute(tctx, map[string]any{"file_path": process.Log})
			if err != nil || !strings.Contains(result.Text, "retained log") {
				t.Fatalf("Read could not read retained Bash log: %s %v", result.Text, err)
			}
			result, err = tools.NewReadTool().Execute(tctx, map[string]any{"file_path": filepath.Join(scratch, "read-back.txt")})
			if err != nil || !strings.Contains(result.Text, "written by bash") {
				t.Fatalf("Read could not read Bash file: %s %v", result.Text, err)
			}
		})
	}
}

func TestReadAuthorityUsesDeliveredContent(t *testing.T) {
	for _, tc := range []struct {
		name, content string
		limit         int
		observed      bool
	}{
		{"omitted", "body\n", 1, false},
		{"line number only", "body\n", 2, false},
		{"partial body", "body\n", 3, true},
		{"partial multi-byte rune", "中文\n", 4, false},
		{"one multi-byte rune", "中文\n", 5, true},
		{"long line preview", strings.Repeat("x", 100000), 3, true},
		{"omitted long line preview", strings.Repeat("x", 100000), 2, false},
		{"empty file marker cut", "", 6, false},
		{"empty file", "", 128, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := capabilityTestAgent(t)
			path := filepath.Join(a.configSnapshot().Workspace, "read.txt")
			if err := os.WriteFile(path, []byte(tc.content), 0600); err != nil {
				t.Fatal(err)
			}
			call := messages.ToolCall{ID: "read", Name: "Read", Arguments: map[string]any{"file_path": path}}
			journal := toolJournalContextForStep(testToolStep(t, a))
			journal.maxOutputBytes = tc.limit
			result := a.executeToolResultWithJournal(call, journal)
			if result.IsError {
				t.Fatal(result.Output)
			}
			if _, err := a.services.resources.Files.ObservedVersion(path); err == nil {
				t.Fatal("undelivered Read granted overwrite authority")
			}
			results := []tooling.Result{result}
			if _, err := a.projectToolResults(journal, []messages.ToolCall{call}, results); err != nil {
				t.Fatal(err)
			}
			_, err := a.services.resources.Files.ObservedVersion(path)
			if (err == nil) != tc.observed {
				t.Fatalf("observed=%v text=%q, want %v", err == nil, results[0].Output, tc.observed)
			}
		})
	}
}

func TestOmittedReadDoesNotEraseEarlierObservation(t *testing.T) {
	a := capabilityTestAgent(t)
	path := filepath.Join(a.configSnapshot().Workspace, "read.txt")
	if err := os.WriteFile(path, []byte("old\n"), 0600); err != nil {
		t.Fatal(err)
	}
	old, err := fsops.Observe(path)
	if err != nil {
		t.Fatal(err)
	}
	a.services.resources.Files.MarkVersion(path, old)
	if err := os.WriteFile(path, []byte("new\n"), 0600); err != nil {
		t.Fatal(err)
	}
	call := messages.ToolCall{ID: "read", Name: "Read", Arguments: map[string]any{"file_path": path}}
	journal := toolJournalContextForStep(testToolStep(t, a))
	journal.maxOutputBytes = 2
	result := a.executeToolResultWithJournal(call, journal)
	if result.IsError {
		t.Fatal(result.Output)
	}
	if _, err := a.projectToolResults(journal, []messages.ToolCall{call}, []tooling.Result{result}); err != nil {
		t.Fatal(err)
	}
	if v, err := a.services.resources.Files.ObservedVersion(path); err != nil || v != old {
		t.Fatalf("earlier observation was erased/replaced: %v %v", v, err)
	}
}

func TestCodeModeCanReadThenRewriteExistingFile(t *testing.T) {
	a, calls, events := codeAgent(t, `try { await tools.Edit({file_path:"input.txt",edits:[{old_text:"missing",new_text:"wrong"}]}); throw Error("invalid edit succeeded"); } catch(e) { if (e.result?.failure?.side_effect !== "none" || e.result.failure.retry_class !== "after_correction") throw e; } const r=await tools.Read({file_path:"input.txt",limit:1}); await tools.Write({file_path:"input.txt",content:r.data.lines[0].text+" changed"});`, nil)
	path := filepath.Join(a.configSnapshot().Workspace, "input.txt")
	if err := os.WriteFile(path, []byte("original\n"), 0600); err != nil {
		t.Fatal(err)
	}
	finishCode(t, a, events)
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "original changed" || calls.Load() != 2 {
		t.Fatalf("dependent tools failed: %q %v requests=%d", data, err, calls.Load())
	}
}

func TestEditJournalRecordsKnownNonPublication(t *testing.T) {
	a := capabilityTestAgent(t)
	a.services.perms.SetMode(permissions.ModeAuto)
	path := filepath.Join(a.configSnapshot().Workspace, "edit.txt")
	if err := os.WriteFile(path, []byte("same\nsame\n"), 0600); err != nil {
		t.Fatal(err)
	}
	call := messages.ToolCall{ID: "edit", Name: "Edit", Arguments: map[string]any{"file_path": path, "edits": []any{map[string]any{"old_text": "same", "new_text": "changed"}}}}
	result := a.executeToolResultWithJournal(call, toolJournalContextForStep(testToolStep(t, a)))
	if !result.IsError || result.Failure == nil || result.Failure.SideEffect != "none" || !strings.Contains(result.Output, "0 edits applied") {
		t.Fatalf("%+v", result)
	}
	rows, err := a.persistenceHandle().Read(session.Beginning)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if fact, ok := row.Event.(*session.ToolFinished); ok && fact.CallID == call.ID {
			if fact.SideEffect != "none" || fact.Failure == nil || fact.Failure.ExecutionStarted != "yes" || fact.Failure.RetryClass != "after_correction" {
				t.Fatalf("%+v", fact)
			}
			return
		}
	}
	t.Fatal("missing completion")
}

func TestWorkerInheritsNetworkBaseline(t *testing.T) {
	for _, workspace := range []string{"shared", "isolated"} {
		t.Run(workspace, func(t *testing.T) {
			cfg := isolatedTestConfig(t, "network-inheritance")
			cfg.NetworkProxy = "http://127.0.0.1:7897"
			cfg.PermissionMode = string(permissions.ModeManual)
			provider := &policyTestProvider{name: cfg.Model}
			models := llm.NewModelRegistry()
			models.Register(provider)
			models.Route(cfg.Model, provider.Name())
			parent, err := testNewWithOptions(t, &cfg, Options{EffectiveConfigFrozen: true, ProviderRegistry: models})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = parent.CloseContext(context.Background()) })
			childCfg, opts, err := childOptionsFromParent(parent, childPurposeTask)
			if err != nil {
				t.Fatal(err)
			}
			root := cfg.Workspace
			if workspace == "isolated" {
				root = t.TempDir()
			}
			bindChildWorkspace(&childCfg, &opts, workspace, root, cfg.Workspace)
			applyChildRole(&childCfg, &opts, "worker", workspace)
			child, err := testNewWithOptions(t, &childCfg, opts)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = child.CloseContext(context.Background()) })
			if child.currentSandbox().Snapshot().NetworkProxy != cfg.NetworkProxy {
				t.Fatal("child lost trusted network proxy")
			}
			call := messages.ToolCall{Name: "WebFetch"}
			tool := capabilityTestTool(t, child, call.Name)
			if denied, reason := ChildToolGate(child, call, tool); denied {
				t.Fatalf("WebFetch unexpectedly requires tool approval: %s", reason)
			}
			policy, requested, _, err := child.toolCapabilityPolicy(call, tool)
			if err != nil || len(requested) != 0 || !policy.NetworkAllowed() {
				t.Fatalf("WebFetch did not inherit network: requests=%v err=%v", requested, err)
			}
		})
	}
}

func TestChildRoleAndWorkspacePreserveSessionDirectoryGrant(t *testing.T) {
	for _, workspace := range []string{"shared", "isolated"} {
		for _, scope := range []string{"session", "once"} {
			t.Run(workspace+"/"+scope, func(t *testing.T) {
				parent := capabilityTestAgent(t)
				dir := t.TempDir()
				call := messages.ToolCall{Name: "Bash", Arguments: map[string]any{"requested_capabilities": []any{map[string]any{"kind": "directory", "path": dir, "access": "write"}}}}
				policy, requested, version, err := parent.toolCapabilityPolicy(call, capabilityTestTool(t, parent, call.Name))
				if err != nil || len(requested) != 1 {
					t.Fatalf("directory request: %v %v", requested, err)
				}
				if scope == "session" {
					_, _, err = parent.addSessionCapabilities(version, requested)
				} else {
					err = applyCapability(policy, requested[0])
				}
				if err != nil {
					t.Fatal(err)
				}
				cfg, opts, err := childOptionsFromParent(parent, childPurposeTask)
				if err != nil {
					t.Fatal(err)
				}
				root := cfg.Workspace
				if workspace == "isolated" {
					root = t.TempDir()
				}
				bindChildWorkspace(&cfg, &opts, workspace, root, cfg.Workspace)
				applyChildRole(&cfg, &opts, "worker", workspace)
				child, err := testNewWithOptions(t, &cfg, opts)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(child.Close)
				policy, requested, _, err = child.toolCapabilityPolicy(call, capabilityTestTool(t, child, call.Name))
				if workspace == "shared" && scope == "session" {
					if err != nil || len(requested) != 0 {
						t.Fatalf("lost inherited directory grant: %v %v", requested, err)
					}
					if _, err := policy.ResolveWrite(filepath.Join(dir, "file.txt")); err != nil {
						t.Fatalf("child policy cannot write inherited directory: %v", err)
					}
				} else if err == nil && len(requested) == 0 {
					t.Fatalf("unexpected directory grant inheritance for workspace=%s scope=%s", workspace, scope)
				}
			})
		}
	}
}

func TestInteractiveChildCanRequestMissingDirectoryCapability(t *testing.T) {
	parent := capabilityTestAgent(t)
	parent.SetChildInteraction(true)
	cfg, opts, lease, _, err := testPrepare(parent.services.supervisor, parent, childPurposeTask, "")
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	child, err := testNewWithOptions(t, &cfg, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(child.Close)
	dir := t.TempDir()
	_, requested, _, err := child.toolCapabilityPolicy(messages.ToolCall{Name: "Write", Arguments: map[string]any{"file_path": filepath.Join(dir, "out.txt"), "content": "hi"}}, tools.NewWriteTool())
	if err != nil || len(requested) != 1 || requested[0].Kind != "directory" || requested[0].Access != "write" {
		t.Fatalf("child blocked before reaching approval channel: %v %v", requested, err)
	}
}
