package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"ccdp/internal/testenv"
)

func reviewRgWrite(t *testing.T, root, path, body string) {
	t.Helper()
	p := filepath.Join(root, path)
	if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0644); err != nil {
		t.Fatal(err)
	}
}
func TestNativeRgNestedIgnore(t *testing.T) {
	root := t.TempDir()
	reviewRgWrite(t, root, "a/.gitignore", "skip.txt\n")
	reviewRgWrite(t, root, "a/deep/skip.txt", "needle\n")
	reviewRgWrite(t, root, "b/a/skip.txt", "needle\n")
	lines, _, err := ripgrepSearch(rgCtx(t, root), &rgRequest{pattern: "needle", base: root})
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(resultLocations(lines), " ")
	if got != "b/a/skip.txt:1" {
		t.Errorf("wrong nested gitignore scope: %q", got)
	}
}
func TestNativeRgMultilineCRLF(t *testing.T) {
	root := t.TempDir()
	reviewRgWrite(t, root, "crlf.txt", "aaa\r\nbbb\r\nccc\r\nddd\r\n")
	lines, _, err := ripgrepSearch(rgCtx(t, root), &rgRequest{pattern: "ccc\\r\\n", base: root, multiline: true})
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(resultLocations(lines), " ")
	if got != "crlf.txt:3" {
		t.Errorf("CRLF multiline match belongs to line 3: %q", got)
	}
}
func TestNativeRgHonorsCancelledContext(t *testing.T) {
	root := t.TempDir()
	reviewRgWrite(t, root, "file.txt", "needle\n")
	ctx := rgCtx(t, root)
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	ctx.Context = cancelled
	if _, _, err := ripgrepSearch(ctx, &rgRequest{pattern: "needle", base: root}); err == nil {
		t.Error("cancelled native search still returns success")
	}
}

func TestNativeIgnoreFIFOIsSkipped(t *testing.T) {
	root := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(root, ".gitignore"), 0600); err != nil {
		t.Fatal(err)
	}
	reviewRgWrite(t, root, "file.txt", "needle")
	ctx := rgCtx(t, root)
	testenv.Prepare(t, ctx.Sandbox)
	done := make(chan error, 1)
	go func() {
		lines, _, err := ripgrepSearch(ctx, &rgRequest{pattern: "needle", base: root})
		if err == nil && len(lines) != 1 {
			err = fmt.Errorf("got %d matches", len(lines))
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("FIFO ignore file blocked search")
	}
}

func TestNativeIgnoreRulesAgreeWithRipgrep(t *testing.T) {
	rg, err := exec.LookPath("rg")
	if err != nil {
		t.Skip("ripgrep unavailable")
	}
	root := t.TempDir()
	for path, body := range map[string]string{
		".gitignore":      "*.log\n!keep.log\n/only.txt\ndeep/**/drop*.txt\n",
		"a/.gitignore":    "skip*.txt\n!keep.txt\n/top.txt\ncache/\n",
		"a/deep/skip.txt": "needle", "b/a/skip.txt": "needle", "a/keep.txt": "needle", "a/top.txt": "needle", "a/deep/top.txt": "needle", "a/cache/file.txt": "needle", "only.txt": "needle", "sub/only.txt": "needle", "lost.log": "needle", "keep.log": "needle", "deep/drop.txt": "needle", "deep/x/y/drop2.txt": "needle", "deep/x/keep.txt": "needle",
	} {
		reviewRgWrite(t, root, path, body)
	}
	output, err := exec.Command(rg, "--no-require-git", "--files-with-matches", "--sort", "path", "needle", root).Output()
	if err != nil {
		t.Fatal(err)
	}
	var want []string
	for _, path := range strings.Fields(string(output)) {
		rel, err := filepath.Rel(root, path)
		if err != nil {
			t.Fatal(err)
		}
		want = append(want, filepath.ToSlash(rel))
	}
	lines, _, err := ripgrepSearch(rgCtx(t, root), &rgRequest{pattern: "needle", base: root, outputMode: rgModeFiles})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, line := range lines {
		got = append(got, line.file)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("authorized files %v differ from ripgrep %v", got, want)
	}
}

func TestRgSubdirectoryInheritsOnlyScopedAncestors(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "workspace")
	for path, body := range map[string]string{
		".gitignore":                  "*.txt\n", // outside the authorized workspace ignore scope
		"workspace/.gitignore":        "/sub/hidden.txt\n/root-only.txt\n",
		"workspace/sub/hidden.txt":    "needle",
		"workspace/sub/root-only.txt": "needle",
		"workspace/sub/deep/keep.txt": "needle",
	} {
		reviewRgWrite(t, parent, path, body)
	}
	ctx := rgCtx(t, root)
	req := &rgRequest{pattern: "needle", base: filepath.Join(root, "sub"), outputMode: rgModeFiles}
	for _, search := range []func(*Context, *rgRequest) ([]rgLine, bool, error){ripgrepSearch} {
		lines, _, err := search(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		got := strings.Join(resultLocations(lines), " ")
		if got != "deep/keep.txt:0 root-only.txt:0" {
			t.Fatalf("wrong scoped ancestor rules: %q", got)
		}
	}
	// Snapshot boundary prevents live workspace ancestor rules from being read.
	ctx.ReadRoot = filepath.Join(root, "sub")
	lines, _, err := ripgrepSearch(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if len(lines) != 3 {
		t.Fatalf("snapshot search read outer workspace ignore rules: %+v", lines)
	}
}

func TestRgSymlinkScopeUsesCanonicalDepth(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "workspace")
	for path, body := range map[string]string{
		".gitignore":                "*.txt\n",
		"workspace/.gitignore":      "/a/b/hidden.txt\n",
		"workspace/a/b/hidden.txt":  "needle",
		"workspace/a/b/visible.txt": "needle",
	} {
		reviewRgWrite(t, parent, path, body)
	}
	if err := os.Symlink(filepath.Join(root, "a", "b"), filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	lines, _, err := ripgrepSearch(rgCtx(t, root), &rgRequest{pattern: "needle", base: filepath.Join(root, "link"), outputMode: rgModeFiles})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(resultLocations(lines), " "); got != "visible.txt:0" {
		t.Fatalf("symlink scope inherited outside rules: %q", got)
	}
}

func TestSnapshotRgRejectsImplicitIgnoreOutsideReadRoot(t *testing.T) {
	root := t.TempDir()
	snapshot := filepath.Join(root, "snapshot")
	reviewRgWrite(t, root, "outside-ignore", "*.txt\n")
	reviewRgWrite(t, root, "snapshot/visible.txt", "needle")
	if err := os.Symlink(filepath.Join(root, "outside-ignore"), filepath.Join(snapshot, ".gitignore")); err != nil {
		t.Fatal(err)
	}
	ctx := rgCtx(t, root)
	ctx.ReadRoot = snapshot
	req := &rgRequest{pattern: "needle", base: snapshot, outputMode: rgModeFiles}
	for _, search := range []func(*Context, *rgRequest) ([]rgLine, bool, error){ripgrepSearch} {
		lines, _, err := search(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(resultLocations(lines), " "); got != "visible.txt:0" {
			t.Fatalf("applied snapshot-external ignore rules: %q", got)
		}
	}
}

func TestRgNestedResultCanBeReadWithRequestedContext(t *testing.T) {
	root := t.TempDir()
	reviewRgWrite(t, root, "src/entry.txt", strings.Repeat("before\n", 51)+"  [literal]  \n"+strings.Repeat("after\n", 51))
	reviewRgWrite(t, root, "entry.txt", "different file\n")
	registry := NewRegistry()
	registry.Register(NewRgTool())
	ctx := rgCtx(t, root)
	for _, path := range []string{"src", "src/entry.txt"} {
		for _, n := range []int{25, 30, 45, 1000} {
			args, err := registry.Acquire().PrepareArguments("Rg", map[string]any{"path": path, "pattern": "[literal]", "literal": true, "context": n, "limit": 2})
			if err != nil {
				t.Fatal(err)
			}
			ctx.Args = args
			res, page := runRgProgramPage(t, ctx)
			width := min(n, 50)
			if len(page.Entries) != width*2+1 || page.Entries[width].Path != "src/entry.txt" || !page.Entries[width].Match || strings.Contains(res.Text, "Context limited") != (n > width) {
				t.Fatalf("path %s, context %d: %s", path, n, res.Text)
			}
			entry := page.Entries[width]
			ctx.Args = map[string]any{"file_path": entry.Path, "offset": entry.Line, "limit": 1}
			out, err := executeToolText(NewReadTool(), ctx)
			if err != nil || !strings.Contains(out, "[literal]") {
				t.Fatalf("read %q line %d: %s, %v", entry.Path, entry.Line, out, err)
			}
		}
	}
}

type rgProgramPage struct {
	Entries []struct {
		Path  string
		Line  int
		Text  string
		Match bool
		Count int
	}
	NextOffset int `json:"next_offset"`
	Truncated  bool
}

func runRgProgramPage(t *testing.T, ctx *Context) (Result, rgProgramPage) {
	t.Helper()
	result, err := executeToolResult(NewRgTool(), ctx)
	if err != nil {
		t.Fatal(err)
	}
	var page rgProgramPage
	if err := json.Unmarshal(result.Data, &page); err != nil {
		t.Fatal(err)
	}
	return result, page
}

func TestRgProgramPaginationDoesNotCountContext(t *testing.T) {
	root := t.TempDir()
	reviewRgWrite(t, root, "text.txt", "before\nhit first\nbetween\nhit second\nafter\n")
	ctx := rgCtx(t, root)
	offset := 0
	for _, matchLine := range []int{2, 4} {
		ctx.Args = map[string]any{"pattern": "hit", "context": 1, "limit": 1, "offset": offset}
		result, page := runRgProgramPage(t, ctx)
		if page.NextOffset != offset+1 || len(page.Entries) != 3 {
			t.Fatalf("context advanced the match cursor: %s", result.Data)
		}
		for i, entry := range page.Entries {
			if entry.Line != matchLine-1+i || entry.Match != (i == 1) {
				t.Fatalf("wrong context page: %s", result.Data)
			}
			sep := "-"
			if entry.Match {
				sep = ":"
			}
			if !strings.Contains(result.Text, fmt.Sprintf("%s%s%d%s%s\n", entry.Path, sep, entry.Line, sep, entry.Text)) {
				t.Fatalf("text and program page differ: %s\n%s", result.Text, result.Data)
			}
		}
		if page.Truncated != (offset == 0) || result.DataTruncated != page.Truncated {
			t.Fatalf("wrong completion state: %s", result.Data)
		}
		offset = page.NextOffset
	}
}

func TestRgOnlyMatchingKeepsAllSubmatchesOnSourceLine(t *testing.T) {
	root := t.TempDir()
	reviewRgWrite(t, root, "text.txt", "hit hit\nhit hit hit\n")
	ctx := rgCtx(t, root)
	for offset, count := range []int{2, 3} {
		ctx.Args = map[string]any{"pattern": "hit", "only_matching": true, "limit": 1, "offset": offset}
		result, page := runRgProgramPage(t, ctx)
		if len(page.Entries) != count || page.NextOffset != offset+1 {
			t.Fatalf("same-line submatches were split or lost: %s", result.Data)
		}
		for _, entry := range page.Entries {
			if entry.Line != offset+1 || entry.Text != "hit" || !entry.Match {
				t.Fatalf("wrong submatch source: %s", result.Data)
			}
		}
		if strings.Count(result.Text, fmt.Sprintf("text.txt:%d:hit\n", offset+1)) != count {
			t.Fatalf("text lost a submatch: %s", result.Text)
		}
	}
}

func TestRgOnlyMatchingMultilinePreservesSourceNumbers(t *testing.T) {
	root := t.TempDir()
	reviewRgWrite(t, root, "text.txt", "alpha B\nC alpha\nalpha alpha\n")
	ctx := rgCtx(t, root)
	for offset, want := range [][]string{{"alpha", "B"}, {"C", "alpha"}, {"alpha", "alpha"}} {
		ctx.Args = map[string]any{"pattern": "alpha|B\\nC", "multiline": true, "only_matching": true, "limit": 1, "offset": offset}
		result, page := runRgProgramPage(t, ctx)
		if len(page.Entries) != len(want) || page.NextOffset != offset+1 {
			t.Fatalf("wrong multiline page: %s", result.Data)
		}
		for i, entry := range page.Entries {
			if entry.Line != offset+1 || entry.Text != want[i] {
				t.Fatalf("wrong multiline submatch source: %s", result.Data)
			}
		}
	}
}

func TestRgProgramFilePagination(t *testing.T) {
	root := t.TempDir()
	reviewRgWrite(t, root, "a.txt", "hit\n")
	reviewRgWrite(t, root, "b.txt", "hit\nhit\n")
	reviewRgWrite(t, root, "c.txt", "hit\n")
	ctx := rgCtx(t, root)
	for _, mode := range []string{rgModeFiles, rgModeCount} {
		ctx.Args = map[string]any{"pattern": "hit", "mode": mode, "limit": 1, "offset": 1}
		result, page := runRgProgramPage(t, ctx)
		if len(page.Entries) != 1 || page.Entries[0].Path != "b.txt" || page.NextOffset != 2 || !page.Truncated {
			t.Fatalf("wrong file page: %s", result.Data)
		}
		want := "b.txt\n"
		if mode == rgModeCount {
			want = "b.txt:2\n"
			if page.Entries[0].Count != 2 {
				t.Fatalf("wrong match count: %s", result.Data)
			}
		}
		if !strings.Contains(result.Text, want) {
			t.Fatalf("text and program page differ: %s\n%s", result.Text, result.Data)
		}
	}
}

func TestRgProgramReportsTextClipping(t *testing.T) {
	root := t.TempDir()
	reviewRgWrite(t, root, "text.txt", "hit "+strings.Repeat("x", 100)+"\n")
	ctx := rgCtx(t, root)
	ctx.OutputLimit = 64
	ctx.Args = map[string]any{"pattern": "hit"}
	result, page := runRgProgramPage(t, ctx)
	if !result.DataTruncated || !page.Truncated || len(result.Text) > ctx.OutputLimit || len(page.Entries) != 1 {
		t.Fatalf("text clipping not reported: %+v", result)
	}
}
