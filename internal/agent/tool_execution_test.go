package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"ccdp/internal/config"
	"ccdp/internal/mcp"
	"ccdp/internal/messages"
	"ccdp/internal/permissions"
	"ccdp/internal/session"
	"ccdp/internal/session/archive"
	"ccdp/internal/session/replay"
	"ccdp/internal/tools"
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
	if strings.Contains(joinSystemBlocks(step.systemBlocks), "# Available tools") {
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
		if hasExa() {
			t.Fatal("Exa schema was sent before discovery")
		}
		search, _ := catalog.Get("ToolSearch")
		if _, err := executeToolText(search, &tools.Context{Args: map[string]any{"name": mcp.ExaToolName()}}); err != nil || !hasExa() {
			t.Fatalf("Exa schema missing after discovery: %v", err)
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
