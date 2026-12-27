package workspace

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"ccdp/internal/sandbox"
)

func TestGitignoreMatch(t *testing.T) {
	m := NewMatcher()
	gitignore := "*.log\nnode_modules/\n!important.log\nbuild/**\n/top.go\nnested/deep.txt\n"
	m.AddGitignore([]byte(gitignore), "")

	cases := []struct {
		path   string
		isDir  bool
		ignore bool
	}{
		{"debug.log", false, true},
		{"node_modules", true, true},
		{"node_modules/pkg/index.js", false, true},
		{"important.log", false, false}, // negated
		{"build", true, false},          // build/** leaves the parent traversable
		{"build/out.js", false, true},
		{"top.go", false, true},      // anchored to root
		{"sub/top.go", false, false}, // anchored pattern doesn't match deeper
		{"nested/deep.txt", false, true},
		{"src/main.go", false, false},
	}
	for _, c := range cases {
		ignored, _ := m.Match(c.path, c.isDir)
		if ignored != c.ignore {
			t.Errorf("Match(%q, dir=%v) = %v, want %v", c.path, c.isDir, ignored, c.ignore)
		}
	}
}

func TestScanVisibleFiles(t *testing.T) {
	dir := t.TempDir()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.MkdirAll(filepath.Join(dir, "src"), 0o755))
	must(os.MkdirAll(filepath.Join(dir, "node_modules"), 0o755))
	must(os.MkdirAll(filepath.Join(dir, "packages", "app", "node_modules"), 0o755))
	must(os.MkdirAll(filepath.Join(dir, "packages", "app", "src"), 0o755))
	must(os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n"), 0o644))
	must(os.WriteFile(filepath.Join(dir, "src", "util.go"), []byte("package src\n"), 0o644))
	must(os.WriteFile(filepath.Join(dir, "README.md"), []byte("# hi\n"), 0o644))
	must(os.WriteFile(filepath.Join(dir, "node_modules", "x.js"), []byte("x\n"), 0o644))
	must(os.WriteFile(filepath.Join(dir, "packages", "app", "node_modules", "deep.js"), []byte("x\n"), 0o644))
	must(os.WriteFile(filepath.Join(dir, "packages", "app", "src", "keep.go"), []byte("package app\n"), 0o644))
	must(os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("*.log\n"), 0o644))

	info, err := Scan(dir, 100)
	if err != nil {
		t.Fatal(err)
	}
	if info.FileCount != 4 {
		t.Fatalf("FileCount = %d, want 4 (nested node_modules ignored)", info.FileCount)
	}

	files := map[string]bool{}
	for _, entry := range info.Files {
		if !entry.IsDir {
			files[entry.RelPath] = true
		}
	}
	for _, want := range []string{"main.go", "src/util.go", "README.md", "packages/app/src/keep.go"} {
		if !files[want] {
			t.Errorf("missing visible file %q", want)
		}
	}
}

func TestDetectGit(t *testing.T) {
	dir := t.TempDir()
	root, isRepo, branch := detectGit(dir)
	if isRepo {
		t.Fatalf("temp dir should not be a repo: %s", root)
	}
	gitdir := filepath.Join(dir, ".git")
	if err := os.MkdirAll(gitdir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gitdir, "HEAD"), []byte("ref: refs/heads/feature"), 0o644); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(dir, "a", "b")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	root, isRepo, branch = detectGit(sub)
	if !isRepo || filepath.Clean(root) != filepath.Clean(dir) || branch != "feature" {
		t.Errorf("detectGit = (%s, %v, %q), want (%s, true, feature)", root, isRepo, branch, dir)
	}
}

func TestLoadInstructionsIncludesUserLevel(t *testing.T) {
	home := t.TempDir()
	ws := t.TempDir()
	t.Setenv("HOME", home)

	// User-level instruction.
	os.MkdirAll(filepath.Join(home, ".ccdp"), 0o755)
	os.WriteFile(filepath.Join(home, ".ccdp", "AGENTS.md"), []byte("user rules\n"), 0o644)
	// Project-level instruction.
	os.WriteFile(filepath.Join(ws, "AGENTS.md"), []byte("project rules\n"), 0o644)

	out, err := LoadInstructionsChecked(ws, sandbox.New(ws).ResolveRead)
	if err != nil {
		t.Fatal(err)
	}
	if out == "" {
		t.Fatal("expected instructions")
	}
	if !strings.Contains(out, "user rules") || !strings.Contains(out, "project rules") {
		t.Errorf("missing level: %q", out)
	}
}

func TestReadBoundedRejectsFIFOWithoutBlocking(t *testing.T) {
	path := filepath.Join(t.TempDir(), "AGENTS.md")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	var err error
	go func() {
		_, _, err = readBounded(path, 32, sandbox.New(filepath.Dir(path)).ResolveRead)
		close(done)
	}()
	select {
	case <-done:
		if err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("readBounded FIFO error = %v, want regular-file error", err)
		}
	case <-time.After(time.Second):
		t.Fatal("readBounded blocked on FIFO")
	}
}

func TestReadBoundedReportsOversizedInstructions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "AGENTS.md")
	if err := os.WriteFile(path, []byte("0123456789"), 0o600); err != nil {
		t.Fatal(err)
	}
	data, truncated, err := readBounded(path, 4, sandbox.New(filepath.Dir(path)).ResolveRead)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "0123" || !truncated {
		t.Fatalf("readBounded = %q, truncated=%v; want first 4 bytes and true", data, truncated)
	}
}

func TestLoadInstructionsCheckedSurfacesPresentFIFO(t *testing.T) {
	home := t.TempDir()
	workspaceRoot := t.TempDir()
	t.Setenv("HOME", home)
	path := filepath.Join(workspaceRoot, InstructionFile)
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	var err error
	go func() {
		_, err = LoadInstructionsChecked(workspaceRoot, sandbox.New(workspaceRoot).ResolveRead)
		close(done)
	}()
	select {
	case <-done:
		if err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("LoadInstructionsChecked FIFO error = %v, want regular-file error", err)
		}
	case <-time.After(time.Second):
		t.Fatal("LoadInstructionsChecked blocked on FIFO")
	}
}

func TestLoadInstructionsCheckedRejectsOversizedFile(t *testing.T) {
	home := t.TempDir()
	workspaceRoot := t.TempDir()
	t.Setenv("HOME", home)
	path := filepath.Join(workspaceRoot, InstructionFile)
	if err := os.WriteFile(path, []byte(strings.Repeat("x", DefaultMaxInstructionFileBytes+1)), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := LoadInstructionsChecked(workspaceRoot, sandbox.New(workspaceRoot).ResolveRead)
	if err == nil || !strings.Contains(err.Error(), "exceeds") || !strings.Contains(err.Error(), path) {
		t.Fatalf("oversized instruction error = %v, want path and limit", err)
	}
}

func TestLoadInstructionsCheckedRejectsAggregateOverflow(t *testing.T) {
	home := t.TempDir()
	workspaceRoot := t.TempDir()
	t.Setenv("HOME", home)
	path := filepath.Join(workspaceRoot, InstructionFile)
	if err := os.WriteFile(path, []byte("required instructions"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := LoadInstructionsBoundedChecked(workspaceRoot, 8, sandbox.New(workspaceRoot).ResolveRead)
	if err == nil || !strings.Contains(err.Error(), "aggregate limit") || !strings.Contains(err.Error(), path) {
		t.Fatalf("aggregate overflow error = %v, want path and limit", err)
	}
}

func TestLoadInstructionsCheckedSurfacesMissingRoot(t *testing.T) {
	root := filepath.Join(t.TempDir(), "missing-workspace")
	_, err := LoadInstructionsChecked(root, sandbox.New(root).ResolveRead)
	if err == nil || !strings.Contains(err.Error(), "stat root") {
		t.Fatalf("missing root error = %v, want stat-root error", err)
	}
}

func TestBoundedScanLoadsOnlyApplicableGitignores(t *testing.T) {
	root := t.TempDir()
	for name, content := range map[string]string{
		".git/HEAD": "ref: refs/heads/test", ".gitignore": "*.log\n",
		"src/.gitignore": "!keep.log\n*.tmp\n", "src/keep.log": "keep",
		"src/hide.log": "hide", "src/hide.tmp": "hide", "src/main.go": "package src",
		"unvisited/.gitignore": "*.go\n", "unvisited/hide.go": "hide",
	} {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, dir := range []string{root, filepath.Join(root, "src")} {
		info, err := Scan(dir, 100)
		if err != nil {
			t.Fatal(err)
		}
		var paths []string
		for _, entry := range info.Files {
			paths = append(paths, entry.RelPath)
		}
		text := strings.Join(paths, "\n")
		if !strings.Contains(text, "keep.log") || !strings.Contains(text, "main.go") || strings.Contains(text, "hide.") {
			t.Fatalf("nested/ancestor ignore precedence lost: %s", text)
		}
	}
	info, err := Scan(root, 2)
	if err != nil || !info.Truncated || len(info.Files) != 2 {
		t.Fatalf("unbounded inventory: %+v %v", info, err)
	}
}
