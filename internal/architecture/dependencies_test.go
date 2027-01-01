package architecture

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func productionGoFiles(t *testing.T, relPkg string) []string {
	t.Helper()
	dir := filepath.Join("..", filepath.FromSlash(relPkg))
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var files []string
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() && strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, "_test.go") {
			files = append(files, filepath.Join(dir, name))
		}
	}
	return files
}

func fileImports(t *testing.T, path string) []string {
	t.Helper()
	parsed, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
	if err != nil {
		t.Fatal(err)
	}
	imports := make([]string, 0, len(parsed.Imports))
	for _, imp := range parsed.Imports {
		val, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			t.Fatal(err)
		}
		imports = append(imports, val)
	}
	return imports
}

// Extracted components and lower-layer packages must remain usable without
// constructing an Agent or importing any UI client. The reducer additionally
// cannot acquire resources or synchronize workers.
func TestExtractedPackageBoundaries(t *testing.T) {
	noRuntimeOrUI := []string{
		"agent/coding",
		"agent/memory",
		"agent/query",
		"agent/review",
		"agent/supervisor",
		"session/replay",
		"session/archive",
		"session/journal",
		"sessionview",
		"prompt",
		"goal",
		"projectmemory",
		"tooling",
		"supervision",
		"review",
		"compaction",
		"sandbox",
		"execution",
		"codemode",
		"tools",
		"llm",
		"protocol",
		"workerdispatch",
		"fsops",
		"changes",
		"permissions",
		"hooks",
		"mcp",
		"workspace",
		"config",
	}
	for _, pkg := range noRuntimeOrUI {
		t.Run(pkg, func(t *testing.T) {
			for _, file := range productionGoFiles(t, pkg) {
				name := filepath.Base(file)
				for _, path := range fileImports(t, file) {
					if path == "ccdp/internal/agent" || path == "ccdp/internal/tui" || path == "ccdp/internal/desktop" {
						t.Errorf("%s imports runtime/UI %s", name, path)
					}
					if pkg == "session/replay" && (path == "os" || path == "context" || path == "sync" || path == "net" || strings.HasPrefix(path, "net/") || strings.HasPrefix(path, "ccdp/internal/session/")) {
						t.Errorf("%s: reducer imports resource dependency %s", name, path)
					}
				}
			}
		})
	}
}

func TestLayeringInvariants(t *testing.T) {
	cases := []struct {
		pkg       string
		forbidden []string
		stdlib    bool
	}{
		{pkg: "protocol", stdlib: true},
		{pkg: "workerdispatch", stdlib: true},
		{pkg: "sandbox", forbidden: []string{"ccdp/internal/execution", "ccdp/internal/tools", "ccdp/internal/session", "ccdp/internal/mcp", "ccdp/internal/llm"}},
		{pkg: "execution", forbidden: []string{"ccdp/internal/tools", "ccdp/internal/session", "ccdp/internal/llm", "ccdp/internal/codemode"}},
		{pkg: "llm", forbidden: []string{"ccdp/internal/tools", "ccdp/internal/execution", "ccdp/internal/sandbox", "ccdp/internal/session"}},
		{pkg: "tui", forbidden: []string{"ccdp/internal/desktop", "ccdp/internal/execution", "ccdp/internal/sandbox", "ccdp/internal/tools", "ccdp/internal/llm"}},
		{pkg: "desktop", forbidden: []string{"ccdp/internal/tui", "ccdp/internal/execution", "ccdp/internal/sandbox", "ccdp/internal/tools", "ccdp/internal/llm"}},
	}
	for _, tc := range cases {
		t.Run(tc.pkg, func(t *testing.T) {
			for _, file := range productionGoFiles(t, tc.pkg) {
				name := filepath.Base(file)
				for _, imp := range fileImports(t, file) {
					if tc.stdlib && strings.HasPrefix(imp, "ccdp/") {
						t.Errorf("%s must stay dependency-free within module, imports %s", name, imp)
					}
					for _, bad := range tc.forbidden {
						if imp == bad || strings.HasPrefix(imp, bad+"/") {
							t.Errorf("%s violates layering by importing %s", name, imp)
						}
					}
				}
			}
		})
	}
}

// Worker subprocesses register metadata in init() and are dispatched explicitly
// from main()/TestMain() via internal/workerdispatch. No package init() under
// internal/ may call os.Exit directly.
func TestNoOsExitInInit(t *testing.T) {
	root := filepath.Clean("..")
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") {
			return nil
		}
		fset := token.NewFileSet()
		parsed, parseErr := parser.ParseFile(fset, path, nil, 0)
		if parseErr != nil {
			return parseErr
		}
		for _, decl := range parsed.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv != nil || fn.Name.Name != "init" || fn.Body == nil {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				if id, ok := sel.X.(*ast.Ident); ok && id.Name == "os" && sel.Sel.Name == "Exit" {
					t.Errorf("%s: init() must not call os.Exit; register with internal/workerdispatch instead", path)
				}
				return true
			})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// All Seatbelt SBPL generation belongs in internal/sandbox. internal/execution
// must not rewrite or assemble raw SBPL strings.
func TestNoRawSBPLInExecution(t *testing.T) {
	for _, file := range productionGoFiles(t, "execution") {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		text := string(raw)
		for _, token := range []string{"(deny default)", "(deny process-fork)", "(allow process-fork)", "(allow process-exec)"} {
			if strings.Contains(text, token) {
				t.Errorf("%s contains raw SBPL %q; generate profiles inside internal/sandbox", filepath.Base(file), token)
			}
		}
	}
}
