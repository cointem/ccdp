package tools

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"ccdp/internal/executable"
	"ccdp/internal/sandbox"
)

func globContext(t *testing.T, workspace string, policy *sandbox.Sandbox, args map[string]any) *Context {
	t.Helper()
	resources := NewResources("search-sandbox-test", "", t.TempDir()+"/runtime")
	t.Cleanup(func() { _ = resources.Close() })
	ctx := resources.Context(context.Background(), workspace, policy)
	ctx.Args = args
	return ctx
}

func TestReadOutsideWorkspaceHonorsExplicitDeny(t *testing.T) {
	workspace := t.TempDir()
	outside := t.TempDir()
	file := filepath.Join(outside, "reference.txt")
	if err := os.WriteFile(file, []byte("external reference"), 0o600); err != nil {
		t.Fatal(err)
	}
	policy := sandbox.New(workspace)
	if out, err := executeToolText(NewReadTool(), globContext(t, workspace, policy, map[string]any{"file_path": file})); err != nil || !strings.Contains(out, "external reference") {
		t.Fatalf("external Read: output=%q error=%v", out, err)
	}
	policy.AddDisallowedDir(outside)
	if out, err := executeToolText(NewReadTool(), globContext(t, workspace, policy, map[string]any{"file_path": file})); err == nil || strings.Contains(out, "external reference") {
		t.Fatalf("Read bypassed explicit deny: output=%q error=%v", out, err)
	}
}

func TestLSFiltersDeniedEntries(t *testing.T) {
	workspace := t.TempDir()
	if err := os.WriteFile(filepath.Join(workspace, "visible.txt"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	denied := filepath.Join(workspace, "secret-dir")
	if err := os.Mkdir(denied, 0o700); err != nil {
		t.Fatal(err)
	}
	policy := sandbox.New(workspace)
	policy.AddDisallowedDir(denied)
	out, err := executeToolText(NewLSTool(), globContext(t, workspace, policy, map[string]any{}))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "secret-dir") || !strings.Contains(out, "visible.txt") || !strings.Contains(out, "(1 entries)") {
		t.Fatalf("LS exposed denied entry or omitted authorized entry: %q", out)
	}
	if _, err := executeToolText(NewLSTool(), globContext(t, workspace, policy, map[string]any{"path": denied})); err == nil {
		t.Fatal("LS accepted denied explicit directory")
	}
}

func TestRgDefaultBaseRechecksReadPolicy(t *testing.T) {
	workspace := t.TempDir()
	policy := sandbox.New(workspace)
	policy.AddDisallowedDir(workspace)
	if _, err := executeToolText(NewRgTool(), globContext(t, workspace, policy, map[string]any{"pattern": "needle"})); err == nil {
		t.Fatal("Rg searched a newly denied default working directory")
	}
}

func TestGlobAllowsAbsoluteAndParentPatternsOutsideWorkspace(t *testing.T) {
	root := t.TempDir()
	workspace := filepath.Join(root, "workspace")
	outside := filepath.Join(root, "outside")
	if err := os.MkdirAll(workspace, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	inside := filepath.Join(workspace, "visible.go")
	secret := filepath.Join(outside, "private.txt")
	if err := os.WriteFile(inside, []byte("inside"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(secret, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}

	policy := sandbox.New(workspace)
	tool := NewGlobTool()
	for _, pattern := range []string{
		filepath.Join(outside, "*.txt"),
		filepath.Join("..", "outside", "*.txt"),
	} {
		out, err := executeToolText(tool, globContext(t, workspace, policy, map[string]any{"pattern": pattern}))
		if err != nil || !strings.Contains(out, secret) {
			t.Errorf("Glob(%q) did not find readable external file: output=%q error=%v", pattern, out, err)
		}
	}

	// A .. component is still useful when normalization leaves the match inside
	// the workspace; authorization follows the resolved path rather than
	// banning the syntax itself.
	pattern := filepath.Join("..", filepath.Base(workspace), "*.go")
	out, err := executeToolText(tool, globContext(t, workspace, policy, map[string]any{"pattern": pattern}))
	if err != nil {
		t.Fatalf("Glob(%q): %v", pattern, err)
	}
	if !strings.Contains(out, filepath.Base(inside)) {
		t.Fatalf("Glob(%q) missed authorized match: %s", pattern, out)
	}
}

func TestGlobAbsolutePatternWithinReadGrant(t *testing.T) {
	workspace := t.TempDir()
	readonly := t.TempDir()
	target := filepath.Join(readonly, "visible.txt")
	if err := os.WriteFile(target, []byte("visible"), 0o644); err != nil {
		t.Fatal(err)
	}
	policy := sandbox.New(workspace)
	policy.AddReadOnlyDir(readonly)

	out, err := executeToolText(NewGlobTool(), globContext(t, workspace, policy, map[string]any{
		"pattern": filepath.Join(readonly, "*.txt"),
	}))
	if err != nil {
		t.Fatalf("absolute Glob in read grant: %v", err)
	}
	if !strings.Contains(out, target) {
		t.Fatalf("absolute Glob missed authorized path %q: %s", target, out)
	}
}

func TestGlobRecursivePrunesDisallowedDirectories(t *testing.T) {
	workspace := t.TempDir()
	allowed := filepath.Join(workspace, "src", "nested", "visible.txt")
	deniedDir := filepath.Join(workspace, "private")
	denied := filepath.Join(deniedDir, "secret.txt")
	if err := os.MkdirAll(filepath.Dir(allowed), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(deniedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(allowed, []byte("visible"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(denied, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	policy := sandbox.New(workspace)
	policy.AddDisallowedDir(deniedDir)

	out, err := executeToolText(NewGlobTool(), globContext(t, workspace, policy, map[string]any{"pattern": "**/*.txt"}))
	if err != nil {
		t.Fatalf("recursive Glob: %v", err)
	}
	if !strings.Contains(out, allowed) {
		t.Fatalf("recursive Glob missed allowed path %q: %s", allowed, out)
	}
	if strings.Contains(out, deniedDir) || strings.Contains(out, filepath.Base(denied)) {
		t.Fatalf("recursive Glob exposed a disallowed path: %s", out)
	}
}

func TestGlobFiltersDisallowedMatchesAndRejectsDisallowedAnchor(t *testing.T) {
	workspace := t.TempDir()
	deniedDir := filepath.Join(workspace, "private")
	allowed := filepath.Join(workspace, "visible.txt")
	denied := filepath.Join(deniedDir, "secret.txt")
	if err := os.MkdirAll(deniedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for path, data := range map[string]string{allowed: "visible", denied: "secret"} {
		if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	policy := sandbox.New(workspace)
	policy.AddDisallowedDir(deniedDir)
	tool := NewGlobTool()

	out, err := executeToolText(tool, globContext(t, workspace, policy, map[string]any{"pattern": "*.txt"}))
	if err != nil {
		t.Fatalf("Glob with a denied sibling: %v", err)
	}
	if !strings.Contains(out, allowed) || strings.Contains(out, filepath.Base(denied)) {
		t.Fatalf("Glob returned an invalid result set: %s", out)
	}

	out, err = executeToolText(tool, globContext(t, workspace, policy, map[string]any{"pattern": "private/**/*.txt"}))
	if err == nil {
		t.Fatalf("Glob under an explicitly denied anchor unexpectedly succeeded: %s", out)
	}
	if strings.Contains(out, filepath.Base(denied)) || strings.Contains(err.Error(), filepath.Base(denied)) {
		t.Fatalf("Glob exposed a denied path: output=%q error=%q", out, err)
	}
}

func TestGlobPreservesSimpleAndRecursivePatterns(t *testing.T) {
	workspace := t.TempDir()
	rootFile := filepath.Join(workspace, "root.go")
	nestedFile := filepath.Join(workspace, "pkg", "nested.go")
	if err := os.MkdirAll(filepath.Dir(nestedFile), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{rootFile, nestedFile} {
		if err := os.WriteFile(path, []byte("package p"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	tool := NewGlobTool()
	policy := sandbox.New(workspace)

	rootOut, err := executeToolText(tool, globContext(t, workspace, policy, map[string]any{"pattern": "*.go"}))
	if err != nil {
		t.Fatalf("root Glob: %v", err)
	}
	if !strings.Contains(rootOut, rootFile) || strings.Contains(rootOut, nestedFile) {
		t.Fatalf("simple Glob should match only the root file: %s", rootOut)
	}

	recursiveOut, err := executeToolText(tool, globContext(t, workspace, policy, map[string]any{"pattern": "**/*.go"}))
	if err != nil {
		t.Fatalf("recursive Glob: %v", err)
	}
	if !strings.Contains(recursiveOut, rootFile) || !strings.Contains(recursiveOut, nestedFile) {
		t.Fatalf("recursive Glob missed expected paths: %s", recursiveOut)
	}

	dotOut, err := executeToolText(tool, globContext(t, workspace, policy, map[string]any{"pattern": "."}))
	if err != nil {
		t.Fatalf("literal directory Glob: %v", err)
	}
	if !strings.Contains(dotOut, workspace) {
		t.Fatalf("literal directory Glob missed its authorized path: %s", dotOut)
	}
}

func TestRgRespectsSearchPolicyAndNativeUnicode(t *testing.T) {
	if executable.FindTrusted("rg", os.Getenv("PATH")) == "" {
		t.Skip("trusted rg unavailable")
	}
	root := t.TempDir()
	for path, body := range map[string]string{".gitignore": "ignored.txt\n", "ignored.txt": "needle\n", "allowed.txt": "before\nneedle needle\nafter\n中文\n", "secret.txt": "needle secret\n", "binary.dat": "needle\x00binary\n", "link_target.txt": "noise\n", ".hidden.txt": "needle\n", "node_modules/x": "needle\n", "nested/.gitignore": "skip.txt\n", "nested/skip.txt": "needle\n"} {
		reviewRgWrite(t, root, path, body)
	}
	ctx := rgCtx(t, root)
	ctx.Sandbox.AddDisallowedDir(filepath.Join(root, "secret.txt"))
	for _, req := range []*rgRequest{
		{pattern: "needle", base: root, outputMode: rgModeContent, before: 1, after: 1},
		{pattern: `\b\w+\b`, base: root, outputMode: rgModeContent},
		{pattern: `\p{L}+`, base: root, outputMode: rgModeContent},
		{pattern: "needle", base: root, outputMode: rgModeFiles},
		{pattern: "needle", base: root, outputMode: rgModeCount},
	} {
		got, gt, err := ripgrepSearch(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		output := formatRgResult(got, req, gt)
		for _, denied := range []string{"secret.txt", "ignored.txt:", "node_modules", "nested/skip.txt", "binary.dat"} {
			if strings.Contains(output, denied) {
				t.Errorf("search leaked %s: %s", denied, output)
			}
		}
		if !strings.Contains(output, "allowed.txt") {
			t.Errorf("missing allowed result: %s", output)
		}
		if req.pattern == `\b\w+\b` && !strings.Contains(output, "中文") {
			t.Errorf("rg Unicode word matching lost: %s", output)
		}

	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	ctx.Context = cancelled
	if _, _, err := ripgrepSearch(ctx, &rgRequest{pattern: "needle", base: root}); err == nil {
		t.Fatal("cancelled native search succeeded")
	}
}

func TestRipgrepLimitsCountsAndArgumentBoundaries(t *testing.T) {
	if executable.FindTrusted("rg", os.Getenv("PATH")) == "" {
		t.Skip("trusted rg unavailable")
	}
	root := t.TempDir()
	reviewRgWrite(t, root, "-flags\nfile.txt", strings.Repeat("-needle\n", 600))
	reviewRgWrite(t, root, "b.txt", "-needle\n")
	for _, mode := range []string{rgModeFiles, rgModeCount, rgModeContent} {
		req := &rgRequest{pattern: "-needle", base: root, outputMode: mode, maxLines: 1}
		got, truncated, err := ripgrepSearch(rgCtx(t, root), req)
		if err != nil {
			t.Fatal(err)
		}
		if !truncated {
			t.Fatalf("missing result truncation for %s", mode)
		}
		if mode == rgModeCount && got[0].count != 600 {
			t.Fatalf("partial file count: %+v", got)
		}
	}
}

func TestRgMissingDependencyFailsWithoutFallback(t *testing.T) {
	root := t.TempDir()
	reviewRgWrite(t, root, "visible.txt", "needle")
	t.Setenv("PATH", t.TempDir())
	if executable.FindTrusted("rg", os.Getenv("PATH")) != "" {
		t.Skip("rg installed in system fallback PATH")
	}
	ctx := rgCtx(t, root)
	ctx.Args = map[string]any{"pattern": "needle"}
	output, err := executeToolText(NewRgTool(), ctx)
	if err == nil || !strings.Contains(err.Error(), "ripgrep (rg) is required") || output != "" {
		t.Fatalf("missing native dependency silently fell back: %q %v", output, err)
	}
}

func TestRgFromFinderWithHomebrewInstallation(t *testing.T) {
	if runtime.GOOS != "darwin" || executable.File("/opt/homebrew/bin/rg") == "" && executable.File("/usr/local/bin/rg") == "" {
		t.Skip("requires macOS with Homebrew ripgrep")
	}
	t.Setenv("PATH", "/usr/bin:/bin:/usr/sbin:/sbin")
	root := t.TempDir()
	reviewRgWrite(t, root, "fixture.go", "package lockservice\n")
	ctx := rgCtx(t, root)
	ctx.Args = map[string]any{"pattern": "lockservice"}
	got, err := executeToolText(NewRgTool(), ctx)
	if err != nil || !strings.Contains(got, "fixture.go:1:package lockservice") {
		t.Fatalf("Finder search: %q, %v", got, err)
	}
}

func TestRgFromDesktopBundle(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS app bundle")
	}
	if os.Getenv("CCDP_TEST_BUNDLED_SEARCH") == "1" {
		t.Setenv("PATH", "/usr/bin:/bin:/usr/sbin:/sbin")
		if err := executable.UseDesktopBundle(); err != nil {
			t.Fatal(err)
		}
		want := filepath.Join(executable.DesktopBundle(), "Contents", "Resources", "bin", "rg")
		shellPath, err := exec.LookPath("rg")
		if shellPath != want || err != nil || executable.FindTrusted("rg", "/opt/homebrew/bin") != want {
			t.Fatalf("could not use the bundled rg for both native and shell searches: %q, %v", shellPath, err)
		}
		root := t.TempDir()
		reviewRgWrite(t, root, "fixture.go", "package lockservice\n")
		ctx := rgCtx(t, root)
		ctx.Args = map[string]any{"pattern": "lockservice"}
		got, err := executeToolText(NewRgTool(), ctx)
		if err != nil || !strings.Contains(got, "fixture.go:1:package lockservice") {
			t.Fatalf("bundled search: %q, %v", got, err)
		}
		return
	}
	// Run the real search adapter from the layout MyGo produces, independent
	// of Homebrew and without changing the test process's executable lookup.
	contents := filepath.Join(t.TempDir(), "ccdp.app", "Contents")
	host := filepath.Join(contents, "MacOS", "ccdp")
	rg := filepath.Join(contents, "Resources", "bin", "rg")
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	source := filepath.Join("..", "..", "resources", "darwin-"+runtime.GOARCH, "bin", "rg")
	if executable.File(source) == "" {
		source = executable.FindTrusted("rg", os.Getenv("PATH"))
		if source == "" {
			t.Skip("build the desktop bundle or install ripgrep to exercise bundled search")
		}
	}
	for src, dst := range map[string]string{self: host, source: rg} {
		if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("/bin/cp", src, dst).CombinedOutput(); err != nil {
			t.Fatalf("copy bundle fixture: %v: %s", err, out)
		}
	}
	cmd := exec.Command(host, "-test.run=^TestRgFromDesktopBundle$")
	cmd.Env = append(os.Environ(), "CCDP_TEST_BUNDLED_SEARCH=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("desktop search: %v\n%s", err, out)
	}
}

func TestRgNativeOptionsAndEmptyDirectoryValidation(t *testing.T) {
	root := t.TempDir()
	ctx := rgCtx(t, root)
	ctx.Args = map[string]any{"pattern": "["}
	if _, err := executeToolText(NewRgTool(), ctx); err == nil {
		t.Fatal("invalid regex accepted in empty directory")
	}
	reviewRgWrite(t, root, "text.txt", "a.b\naxb\nFIRST\nSECOND\n")
	for _, tc := range []struct {
		args         map[string]any
		want, absent string
	}{
		{map[string]any{"pattern": "a.b", "literal": true}, "a.b", "axb"},
		{map[string]any{"pattern": "first.*second", "ignore_case": true, "multiline": true}, "text.txt:3:FIRST", "0 match(es)"},
	} {
		ctx.Args = tc.args
		output, err := executeToolText(NewRgTool(), ctx)
		if err != nil || !strings.Contains(output, tc.want) || strings.Contains(output, tc.absent) {
			t.Fatalf("native options %v: %q %v", tc.args, output, err)
		}
	}
}

func TestBuiltinSearchExposesOnlyRg(t *testing.T) {
	registry := NewRegistry()
	RegisterBuiltins(registry, false)
	if tool, ok := registry.Get("Rg"); !ok || tool.Name() != "Rg" {
		t.Fatal("Rg was not registered")
	}
	if _, ok := registry.Get("Grep"); ok {
		t.Fatal("obsolete Grep compatibility alias remains")
	}
	for _, schema := range registry.Acquire().SchemasFiltered(nil) {
		fn, ok := schema["function"].(map[string]any)
		if ok && fn["name"] == "Grep" {
			t.Fatal("model still sees Grep schema")
		}
	}
}
