package tools

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ccdp/internal/sandbox"
)

type definitionTool struct {
	name     string
	schema   map[string]any
	metadata func()
}

func (t *definitionTool) Name() string { return t.name }
func (t *definitionTool) Description() string {
	if t.metadata != nil {
		t.metadata()
	}
	return t.name
}
func (t *definitionTool) Parameters() map[string]any { return t.schema }
func (*definitionTool) Execute(ctx *Context, args map[string]any) (Result, error) {
	return executeText(ctx, args, func(ctx *Context) (string, error) { return "", nil })
}

func TestRegistryDefinitionBelongsToImplementationGeneration(t *testing.T) {
	r := NewRegistry()
	calls := 0
	old := &definitionTool{name: "test", schema: map[string]any{"properties": map[string]any{"value": map[string]any{"const": "old"}}}}
	old.metadata = func() { calls++; _ = r.Names() } // callback can read the registry
	dispose := r.Register(old)
	lease := r.Acquire()
	old.schema["properties"].(map[string]any)["value"] = map[string]any{"const": "mutated"}
	r.ReplaceScope("global", []Tool{&definitionTool{name: "test", schema: map[string]any{"const": "new"}}})
	dispose() // a retired disposer cannot remove the replacement
	if got, _ := lease.Get("test"); got != old {
		t.Fatal("lease changed implementation")
	}
	definition, _ := lease.Definition("test")
	if definition.Parameters["properties"].(map[string]any)["value"].(map[string]any)["const"] != "old" {
		t.Fatal("registration retained caller schema")
	}
	definition.Parameters["properties"].(map[string]any)["value"] = map[string]any{"const": "caller"}
	schemas := lease.SchemasFiltered(nil)
	if schemas[0]["function"].(map[string]any)["parameters"].(map[string]any)["properties"].(map[string]any)["value"].(map[string]any)["const"] != "old" {
		t.Fatal("definition exposed lease storage")
	}
	if got, _ := r.Acquire().Definition("test"); got.Parameters["const"] != "new" {
		t.Fatal("replacement lost")
	}
	if calls != 1 {
		t.Fatalf("extension metadata invoked %d times", calls)
	}
}

func TestCatalogSchemaKeepsRegistrationGenerationAndDoesNotAlias(t *testing.T) {
	r := NewRegistry()
	source := map[string]any{"type": "object", "title": "old"}
	r.Register(&definitionTool{name: "schema", schema: source})
	old := r.Acquire()
	source["title"] = "mutated by extension"
	r.Register(&definitionTool{name: "schema", schema: map[string]any{"type": "object", "title": "new"}})
	first, ok := old.SchemaJSON("schema")
	if !ok || !strings.Contains(string(first), `"old"`) {
		t.Fatalf("old generation lost: %s", first)
	}
	first[0] = '!'
	again, _ := old.SchemaJSON("schema")
	if again[0] != '{' {
		t.Fatal("caller mutated shared schema")
	}
	current, _ := r.Acquire().SchemaJSON("schema")
	if !strings.Contains(string(current), `"new"`) {
		t.Fatalf("new generation missing: %s", current)
	}
}

func TestLeaseFreezesValidatorAndDefaultWithImplementation(t *testing.T) {
	registry := NewRegistry()
	makeSchema := func(value string) map[string]any {
		return map[string]any{"type": "object", "properties": map[string]any{
			"value": map[string]any{"type": "string", "const": value, "default": value},
		}}
	}
	original := makeSchema("old")
	registry.Register(&definitionTool{name: "versioned", schema: original})
	old := registry.Acquire()
	original["properties"].(map[string]any)["value"] = map[string]any{"const": "mutated"}
	registry.Register(&definitionTool{name: "versioned", schema: makeSchema("new")})
	for _, pair := range []struct {
		lease *Lease
		want  string
	}{{old, "old"}, {registry.Acquire(), "new"}} {
		args, err := pair.lease.PrepareArguments("versioned", nil)
		if err != nil || args["value"] != pair.want {
			t.Fatalf("default not frozen: %#v %v", args, err)
		}
		if _, err := pair.lease.PrepareArguments("versioned", map[string]any{"value": "mutated"}); err == nil {
			t.Fatal("caller mutation changed the compiled validator")
		}
	}
}

func TestInvalidSchemaOnlyDisablesItsTool(t *testing.T) {
	registry := NewRegistry()
	registry.Register(&definitionTool{name: "bad", schema: map[string]any{"$ref": "remote.json"}})
	registry.Register(&definitionTool{name: "good", schema: map[string]any{"type": "object"}})
	lease := registry.Acquire()
	if _, err := lease.PrepareArguments("bad", nil); err == nil || !strings.Contains(err.Error(), "bad input schema") {
		t.Fatalf("missing tool-local schema error: %v", err)
	}
	if _, err := lease.PrepareArguments("good", nil); err != nil {
		t.Fatalf("one broken tool disabled another: %v", err)
	}
	if declarations := lease.SchemasFiltered(nil); len(declarations) != 1 || declarations[0]["function"].(map[string]any)["name"] != "good" {
		t.Fatalf("broken schema leaked into provider declarations: %#v", declarations)
	}
}

func TestBuiltinDefaultsArePublishedAndPrepared(t *testing.T) {
	registry := NewRegistry()
	registry.Register(NewReadTool())
	registry.Register(NewAgentTool("SpawnAgent"))
	args, err := registry.Acquire().PrepareArguments("Read", map[string]any{"file_path": "example.go"})
	if err != nil || args["offset"] != json.Number("1") || args["limit"] != json.Number("2000") {
		t.Fatalf("Read defaults: %#v %v", args, err)
	}
	spawn, err := registry.Acquire().PrepareArguments("SpawnAgent", map[string]any{"task": "inspect"})
	if err != nil || spawn["role"] != "worker" || spawn["context"] != "fork" || spawn["workspace"] != "shared" {
		t.Fatalf("SpawnAgent defaults: %#v %v", spawn, err)
	}
}

func TestResourcesSessionIsolationAndClose(t *testing.T) {
	root := t.TempDir()
	aDir := filepath.Join(root, "a")
	bDir := filepath.Join(root, "b")
	if err := os.MkdirAll(aDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(bDir, 0o755); err != nil {
		t.Fatal(err)
	}
	a := NewResources("session-a", filepath.Join(root, "sessions", "a"), t.TempDir()+"/runtime")
	b := NewResources("session-b", filepath.Join(root, "sessions", "b"), t.TempDir()+"/runtime")
	t.Cleanup(func() {
		_ = a.Close()
		_ = b.Close()
	})

	// Both contexts belong to the same synthetic project workspace. The
	// separate Resources values, not path denial, are the subject of this test.
	aCtx := a.Context(nil, aDir, sandbox.New(root))
	bCtx := b.Context(nil, bDir, sandbox.New(root))

	aFile := filepath.Join(aDir, "file.txt")
	if err := os.WriteFile(aFile, []byte("original\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	aCtx.Args = map[string]any{"file_path": aFile}
	if _, err := executeToolText(NewReadTool(), aCtx); err != nil {
		t.Fatalf("A Read: %v", err)
	}
	bCtx.Args = map[string]any{"file_path": aFile, "content": "B"}
	if _, err := executeToolText(NewWriteTool(), bCtx); err == nil || !strings.Contains(err.Error(), "has not been read") {
		t.Fatalf("B used A's freshness state: %v", err)
	}

	// The two managers intentionally allocate distinct scope-tagged handles.
	aCtx.Args = map[string]any{"command": "sleep 30", "background": true}
	startedA, err := runToolData(t, NewBashTool(), aCtx, aCtx.Args)
	if err != nil {
		t.Fatalf("A ProcessStart: %v", err)
	}
	aPID := decodeProcess(t, startedA, nil).ID
	bCtx.Args = map[string]any{"command": "cat", "stdin": "pipe"}
	startedB, err := runToolData(t, NewBashTool(), bCtx, bCtx.Args)
	if err != nil {
		t.Fatalf("B ProcessStart: %v", err)
	}
	bPID := decodeProcess(t, startedB, nil).ID
	if aPID == bPID {
		t.Fatalf("scope-tagged handles unexpectedly collided: A=%s B=%s", aPID, bPID)
	}
	bCtx.Args = map[string]any{"id": aPID, "action": "read"}
	if _, err := executeToolText(NewProcessTool(), bCtx); err == nil || !strings.Contains(err.Error(), "stale_process") {
		t.Fatalf("B accepted A's process handle: %v", err)
	}
	// Closing A must not touch B. Write a marker to B after closing A and read it
	// back from B's still-live process.
	if err := a.Close(); err != nil {
		t.Fatalf("close A: %v", err)
	}
	if _, err := executeToolText(NewProcessTool(), aCtx); err == nil || !strings.Contains(err.Error(), "closed") {
		t.Fatalf("closed A accepted a new process operation: %v", err)
	}
	bCtx.Args = map[string]any{"id": bPID, "action": "write", "input": "marker-from-b\n", "eof": true}
	if _, err := executeToolText(NewProcessTool(), bCtx); err != nil {
		t.Fatalf("B process was killed by closing A: %v", err)
	}
	bCtx.Args = map[string]any{"id": bPID, "action": "wait"}
	output, err := executeToolText(NewProcessTool(), bCtx)
	if err != nil || !strings.Contains(output, "marker-from-b") {
		t.Fatalf("B output after A close = %q, %v", output, err)
	}
	bCtx.Args = map[string]any{"id": bPID, "action": "stop"}
	if _, err := executeToolText(NewProcessTool(), bCtx); err != nil {
		t.Fatalf("close B process: %v", err)
	}
}

func TestResourcesCloseIdempotent(t *testing.T) {
	r := NewResources("close-test", t.TempDir(), t.TempDir()+"/runtime")
	first := r.Close()
	second := r.Close()
	if (first == nil) != (second == nil) {
		t.Fatalf("Close changed result: first=%v second=%v", first, second)
	}
	if err := r.CheckOpen(); err == nil {
		t.Fatal("closed resources still open")
	}
}

func TestResourcesOwnSessionExecutionScratch(t *testing.T) {
	r := NewResources("scratch-test", t.TempDir(), t.TempDir()+"/runtime")
	scratch := r.ScratchDir()
	if scratch == "" {
		t.Fatal("session scratch directory was not created")
	}
	if info, err := os.Stat(scratch); err != nil || !info.IsDir() {
		t.Fatalf("session scratch root is unavailable: info=%v err=%v", info, err)
	}
	cache := filepath.Join(scratch, "cache", "go-build", "kept")
	if err := os.MkdirAll(filepath.Dir(cache), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cache, []byte("reusable"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatalf("close resources: %v", err)
	}
	if _, err := os.Stat(scratch); !os.IsNotExist(err) {
		t.Fatalf("session scratch still exists after close: %v", err)
	}
}

func TestScopedToolRegistry(t *testing.T) {
	reg := NewRegistry()
	base := &definitionTool{name: "Base"}
	override := &definitionTool{name: "Base"} // same name, later scope
	ext := &definitionTool{name: "Ext"}

	reg.RegisterIn("builtin", base)
	reg.RegisterIn("plugin-x", override)
	reg.RegisterIn("plugin-x", ext)

	// Later scope wins on collision.
	got, _ := reg.Get("Base")
	if got != override {
		t.Fatal("expected later scope to override earlier one")
	}
	if _, ok := reg.Get("Ext"); !ok {
		t.Fatal("expected Ext to be visible")
	}
	if n := len(reg.Names()); n != 2 {
		t.Fatalf("expected 2 names, got %d", n)
	}

	// Unregistering a scope removes all its tools.
	reg.UnregisterScope("plugin-x")
	if _, ok := reg.Get("Ext"); ok {
		t.Fatal("Ext should be gone after scope removal")
	}
	if got, _ := reg.Get("Base"); got != base {
		t.Fatal("Base should fall back to the builtin layer")
	}
}

func TestRegisterDisposer(t *testing.T) {
	reg := NewRegistry()
	dispose := reg.RegisterIn("tmp", &definitionTool{name: "Tmp"})
	if _, ok := reg.Get("Tmp"); !ok {
		t.Fatal("tool should be registered")
	}
	dispose()
	if _, ok := reg.Get("Tmp"); ok {
		t.Fatal("tool should be gone after dispose")
	}
}
