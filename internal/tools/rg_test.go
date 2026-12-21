package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"ccdp/internal/sandbox"
	"ccdp/internal/workspace"
)

// rgFixture lays out a tree that exercises every filter the search backends
// claim to honor: ignored files, dependency/build noise, hidden files and a
// binary blob.
func rgFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	write := func(rel, body string) {
		t.Helper()
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(".gitignore", "generated.txt\nbuild/\n")
	write("main.go", "package main\n\n// Needle here\nfunc main() {}\n\n// another needle\n")
	write("src/app.ts", "export const needle = 1\n")
	write("node_modules/pkg/index.js", "module.exports = 'needle'\n")
	write("generated.txt", "needle in an ignored file\n")
	write("build/out.go", "package build // needle\n")
	write(".hidden/notes.md", "# needle notes\n")
	write("data.bin", "needle\x00binary\n")
	write("types.go", "package main\n\ntype Needle struct {\n\tName string\n}\n")
	return dir
}

func rgCtx(t *testing.T, dir string) *Context {
	return scopedTestContext(t, dir)
}

// resultLocations renders backend output as "file:line" pairs without depending on text formatting.
func resultLocations(lines []rgLine) []string {
	out := make([]string, 0, len(lines))
	for _, l := range lines {
		if !l.match {
			continue
		}
		out = append(out, l.file+":"+itoa(l.line))
	}
	return out
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

func TestRgSearchSkipsIgnoredAndNoise(t *testing.T) {
	dir := rgFixture(t)
	ctx := rgCtx(t, dir)
	lines, _, err := ripgrepSearch(ctx, &rgRequest{pattern: "needle", base: dir, ignoreCase: true})
	if err != nil {
		t.Fatalf("ripgrepSearch: %v", err)
	}
	got := strings.Join(resultLocations(lines), " ")
	for _, want := range []string{"main.go:3", "main.go:6", "src/app.ts:1", ".hidden/notes.md:1", "types.go:3"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %s in %q", want, got)
		}
	}
	for _, unwanted := range []string{"node_modules", "generated.txt", "build/out.go", "data.bin"} {
		if strings.Contains(got, unwanted) {
			t.Errorf("%s should have been filtered out, got %q", unwanted, got)
		}
	}
}

func TestRgContextRendering(t *testing.T) {
	dir := rgFixture(t)
	ctx := rgCtx(t, dir)
	req := &rgRequest{pattern: "package main", base: dir, before: 1, after: 1}
	lines, _, err := ripgrepSearch(ctx, req)
	if err != nil {
		t.Fatalf("ripgrepSearch: %v", err)
	}
	out := formatRgResult(lines, req, false)
	if !strings.Contains(out, "main.go-2-") {
		t.Errorf("expected a context line rendered with a dash separator:\n%s", out)
	}
	if !strings.Contains(out, "main.go:1:package main") {
		t.Errorf("expected the match line with a colon separator:\n%s", out)
	}
}

func TestRgOutputModes(t *testing.T) {
	dir := rgFixture(t)
	ctx := rgCtx(t, dir)

	files := &rgRequest{pattern: "needle", base: dir, ignoreCase: true, outputMode: rgModeFiles}
	lines, _, err := ripgrepSearch(ctx, files)
	if err != nil {
		t.Fatalf("ripgrepSearch: %v", err)
	}
	out := formatRgResult(lines, files, false)
	if !strings.Contains(out, "src/app.ts") || strings.Contains(out, ":1:") {
		t.Errorf("files_with_matches should list bare paths:\n%s", out)
	}

	count := &rgRequest{pattern: "needle", base: dir, ignoreCase: true, outputMode: rgModeCount}
	lines, _, err = ripgrepSearch(ctx, count)
	if err != nil {
		t.Fatalf("ripgrepSearch: %v", err)
	}
	out = formatRgResult(lines, count, false)
	if !strings.Contains(out, "main.go:2") {
		t.Errorf("count mode should report 2 matches in main.go:\n%s", out)
	}
}

func TestRgPaginationAndTruncationNote(t *testing.T) {
	dir := t.TempDir()
	var b strings.Builder
	for i := 1; i <= 10; i++ {
		b.WriteString("match line " + itoa(i) + "\n")
	}
	if err := os.WriteFile(filepath.Join(dir, "many.txt"), []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx := rgCtx(t, dir)

	req := &rgRequest{pattern: "match line", base: dir, maxLines: 3}
	lines, truncated, err := ripgrepSearch(ctx, req)
	if err != nil {
		t.Fatalf("ripgrepSearch: %v", err)
	}
	if !truncated {
		t.Error("expected the backend to report truncation")
	}
	out := formatRgResult(lines, req, truncated)
	if n := strings.Count(out, "match line"); n != 3 {
		t.Errorf("expected 3 result lines, got %d:\n%s", n, out)
	}
	if !strings.Contains(out, "search incomplete") {
		t.Errorf("expected a truncation note:\n%s", out)
	}

	page := &rgRequest{pattern: "match line", base: dir, maxLines: 3, offset: 3}
	lines, _, err = ripgrepSearch(ctx, page)
	if err != nil {
		t.Fatalf("ripgrepSearch: %v", err)
	}
	out = formatRgResult(lines, page, false)
	if !strings.Contains(out, "match line 4") || strings.Contains(out, "match line 1\n") {
		t.Errorf("offset should skip the first page:\n%s", out)
	}
}

func TestRgToolRun(t *testing.T) {
	dir := rgFixture(t)
	tool := NewRgTool()

	run := func(args map[string]any) string {
		t.Helper()
		ctx := rgCtx(t, dir)
		ctx.Args = args
		out, err := executeToolText(tool, ctx)
		if err != nil {
			t.Fatalf("Rg.Run(%v): %v", args, err)
		}
		return out
	}

	out := run(map[string]any{"pattern": "needle", "ignore_case": true, "mode": "files"})
	if !strings.Contains(out, "src/app.ts") {
		t.Errorf("expected src/app.ts in files output:\n%s", out)
	}
	if strings.Contains(out, "node_modules") {
		t.Errorf("dependency tree leaked into results:\n%s", out)
	}

	out = run(map[string]any{"pattern": "needle", "ignore_case": true, "type": "go"})
	if strings.Contains(out, "app.ts") {
		t.Errorf("type filter did not restrict to Go files:\n%s", out)
	}
	if !strings.Contains(out, "main.go") {
		t.Errorf("expected main.go for type go:\n%s", out)
	}

	out = run(map[string]any{"pattern": "needle", "ignore_case": true, "context": 1})
	if !strings.Contains(out, "--") && strings.Count(out, "main.go") > 1 {
		t.Errorf("expected a group separator between non-contiguous context blocks:\n%s", out)
	}

	if _, err := executeToolText(tool, &Context{Context: context.Background(), WorkingDir: dir, Sandbox: sandbox.New(dir), Args: map[string]any{"pattern": "needle", "mode": "bogus"}}); err == nil {
		t.Error("expected an error for an unknown output_mode")
	}
	if _, err := executeToolText(tool, &Context{Context: context.Background(), WorkingDir: dir, Sandbox: sandbox.New(dir), Args: map[string]any{"pattern": "(["}}); err == nil {
		t.Error("expected an error for a malformed regex")
	}
}

func TestIgnoreRules(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("# comment\ndist/\n*.log\n!keep.log\nsrc/secret.go\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ir := workspace.NewMatcher()
	data, err := os.ReadFile(filepath.Join(dir, ".gitignore"))
	if err != nil {
		t.Fatal(err)
	}
	ir.AddGitignore(data, "")
	cases := []struct {
		path string
		dir  bool
		want bool
	}{
		{"dist", true, true},
		{"dist/app.js", false, true},
		{"a/b/debug.log", false, true},
		{"keep.log", false, false},
		{"src/secret.go", false, true},
		{"src/other.go", false, false},
		{"distribution/x.go", false, false},
	}
	for _, tc := range cases {
		if got, _ := ir.Match(tc.path, tc.dir); got != tc.want {
			t.Errorf("ignored(%q, dir=%v) = %v, want %v", tc.path, tc.dir, got, tc.want)
		}
	}
}

func TestTranslateFileGlob(t *testing.T) {
	cases := []struct {
		glob string
		path string
		want bool
	}{
		{"*.go", "main.go", true},
		{"*.go", "src/main.go", true},
		{"src/*.go", "src/main.go", true},
		{"src/*.go", "other/main.go", false},
		{"**/*.ts", "a/b/c.ts", true},
		{"**/*.go", "main.go", true},
		{"src/**/main.go", "src/main.go", true},
		{"src/**/main.go", "src/a/b/main.go", true},
		{"src/**/main.go", "other/main.go", false},
		{"**/**/main.go", "main.go", true},
		{"src/*.go", "src/nested/main.go", false},
		{"**/*.{go,ts}", "main.go", true},
		{"**/*.{go,ts}", "src/main.ts", true},
		{"**/*.{go,ts}", "main.md", false},
		{"*.{go,ts}", "a.ts", true},
		{"*.{go,ts}", "a.md", false},
		{"test_?.go", "test_a.go", true},
		{"test_?.go", "test_ab.go", false},
	}
	for _, tc := range cases {
		re := regexp.MustCompile(translateFileGlob(tc.glob))
		name := tc.path
		if i := strings.LastIndexByte(name, '/'); i >= 0 {
			name = name[i+1:]
		}
		got := re.MatchString(tc.path) || re.MatchString(name)
		if got != tc.want {
			t.Errorf("glob %q vs %q = %v, want %v", tc.glob, tc.path, got, tc.want)
		}
	}
}

func TestRgRecursiveGlobIncludesRootFiles(t *testing.T) {
	root := t.TempDir()
	for _, path := range []string{"main.go", "src/main.go", "src/deep/main.go", "other.txt"} {
		reviewRgWrite(t, root, path, "needle\n")
	}
	for _, mode := range []string{rgModeContent, rgModeFiles, rgModeCount} {
		for _, glob := range []string{"**/*.go", "!**/*.go"} {
			t.Run(mode+"/"+glob, func(t *testing.T) {
				ctx := rgCtx(t, root)
				ctx.Args = map[string]any{"pattern": "needle", "glob": glob, "mode": mode}
				out, err := executeToolResult(NewRgTool(), ctx)
				if err != nil {
					t.Fatal(err)
				}
				var page struct {
					Entries []struct{ Path string }
				}
				if err := json.Unmarshal(out.Data, &page); err != nil {
					t.Fatal(err)
				}
				found := map[string]bool{}
				for _, entry := range page.Entries {
					found[entry.Path] = true
				}
				for _, path := range []string{"main.go", "src/main.go", "src/deep/main.go", "other.txt"} {
					want := strings.HasSuffix(path, ".go") != strings.HasPrefix(glob, "!")
					if found[path] != want {
						t.Errorf("path %s present=%v, want %v: %s", path, found[path], want, out.Text)
					}
				}
			})
		}
	}
}

func TestRgFilePaginationUsesCompleteCounts(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{"a.txt": strings.Repeat("hit\n", 600), "b.txt": "hit\nother\n", "c.txt": "hit\nhit\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	backends := map[string]func(*Context, *rgRequest) ([]rgLine, bool, error){"ripgrep": ripgrepSearch}
	for name, search := range backends {
		t.Run(name, func(t *testing.T) {
			for _, mode := range []string{rgModeCount, rgModeFiles} {
				for _, offset := range []int{0, 1, 2, 3} {
					req := &rgRequest{pattern: "hit", base: dir, outputMode: mode, maxLines: 2, offset: offset, before: 1, after: 1}
					lines, truncated, err := search(rgCtx(t, dir), req)
					if err != nil {
						t.Fatal(err)
					}
					out := formatRgResult(lines, req, truncated)
					entries := []string{"a.txt", "b.txt", "c.txt"}
					if mode == rgModeCount {
						entries = []string{"a.txt:600", "b.txt:1", "c.txt:2"}
					}
					for i, entry := range entries {
						want := i >= offset && i < offset+2
						if strings.Contains(out, entry+"\n") != want {
							t.Errorf("mode=%s offset=%d entry=%s want=%v: %s", mode, offset, entry, want, out)
						}
					}
					if strings.Contains(out, "more result(s)") != (offset == 0) {
						t.Errorf("wrong truncation note: %s", out)
					}
				}
			}
			// A bounded process capture must not turn a prefix into a file count.
			ctx := rgCtx(t, dir)
			ctx.OutputLimit = 256
			req := &rgRequest{pattern: "hit", base: dir, outputMode: rgModeCount, maxLines: 2}
			lines, truncated, err := search(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			out := formatRgResult(lines, req, truncated)
			if !strings.Contains(out, "a.txt:600\n") || !strings.Contains(out, "b.txt:1\n") {
				t.Fatalf("partial counts: %s", out)
			}
		})
	}
}

func TestRgStreamsLargeTextAndFollowsExplicitAlias(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "large.txt")
	if err := os.WriteFile(path, []byte(strings.Repeat("ordinary line\n", 50000)+"needle\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("large.txt", filepath.Join(root, "alias.txt")); err != nil {
		t.Fatal(err)
	}
	ctx := rgCtx(t, root)
	ctx.ReadRoot = root
	ctx.Args = map[string]any{"pattern": "needle", "path": "alias.txt", "mode": "count"}
	output, err := executeToolText(NewRgTool(), ctx)
	if err != nil || !strings.Contains(output, "alias.txt:1\n") || strings.Contains(output, "incomplete") {
		t.Fatalf("large alias search: %q %v", output, err)
	}
}

func TestRgUnicodeRegexAndIncompleteMultiline(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "unicode.txt"), []byte("中文\n"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx := rgCtx(t, root)
	for pattern, want := range map[string]bool{`\w+`: true, `\p{L}+`: true} {
		ctx.Args = map[string]any{"pattern": pattern}
		output, err := executeToolText(NewRgTool(), ctx)
		if err != nil || strings.Contains(output, "中文") != want {
			t.Fatalf("%s: %q %v", pattern, output, err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "large.txt"), []byte(strings.Repeat("line\n", 200000)), 0600); err != nil {
		t.Fatal(err)
	}
	ctx.Args = map[string]any{"pattern": "absent", "multiline": true}
	output, err := executeToolText(NewRgTool(), ctx)
	if err != nil || !strings.Contains(output, "search incomplete") {
		t.Fatalf("bounded multiline result: %q %v", output, err)
	}
}

// Test convenience for exercising the production page formatter.
func formatRgResult(lines []rgLine, r *rgRequest, truncated bool) string {
	return formatRgPage(newRgPage(lines, r, truncated), r)
}

func TestRegressionRgFIFO(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "pipe")
	if err := syscall.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	toolCtx := scopedTestContext(t, root)
	toolCtx.Context = ctx
	done := make(chan error, 1)
	go func() { _, err := readRgFileDetailed(toolCtx, path, toolCtx.readLimit()); done <- err }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("expected FIFO rejection, got: %v", err)
		}
		return
	case <-time.After(200 * time.Millisecond):
	}
	cancel()
	// Release the blocked read so the diagnostic does not leak a goroutine.
	f, err := os.OpenFile(path, os.O_RDWR|syscall.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("reader did not unblock")
	}
	t.Fatal("Rg opened FIFO in blocking mode instead of rejecting it")
}
