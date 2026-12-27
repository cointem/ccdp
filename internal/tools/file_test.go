package tools

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"unicode/utf8"

	"ccdp/internal/fsops"
	"ccdp/internal/sandbox"
)

func editArgs(path, old, next string) map[string]any {
	return map[string]any{"file_path": path, "edits": []any{map[string]any{"old_text": old, "new_text": next}}}
}

func TestReadMissingDirectoryAndCorrectedPath(t *testing.T) {
	ctx := freshCtx(t)
	dir := filepath.Join(ctx.WorkingDir, "src", "mrapps")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "wc.go"), []byte("package main\n"), 0600); err != nil {
		t.Fatal(err)
	}
	_, err := runTool(t, NewReadTool(), ctx, map[string]any{"file_path": "src/main/mrapps/wc.go"})
	if err == nil || !strings.Contains(err.Error(), "Glob") || !strings.Contains(err.Error(), "no such file or directory") {
		t.Fatalf("missing-path diagnostic: %v", err)
	}
	out, err := runTool(t, NewReadTool(), ctx, map[string]any{"file_path": "src/mrapps/wc.go"})
	if err != nil || !strings.Contains(out, "package main") {
		t.Fatalf("corrected read: %q, %v", out, err)
	}
}
func TestLocalEditAfterPartialReadPreservesOtherChanges(t *testing.T) {
	ctx := freshCtx(t)
	p := filepath.Join(ctx.WorkingDir, "a")
	os.WriteFile(p, []byte("head\ntarget\n"+strings.Repeat("other\n", 3000)), 0640)
	if _, e := runTool(t, NewReadTool(), ctx, map[string]any{"file_path": p, "offset": 2, "limit": 1}); e != nil {
		t.Fatal(e)
	}
	f, _ := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString("external\n")
	f.Close()
	out, e := runTool(t, NewEditTool(), ctx, editArgs(p, "target", "changed"))
	if e != nil || !strings.Contains(out, "@@ -2,1 +2,1 @@") {
		t.Fatal(out, e)
	}
	b, _ := os.ReadFile(p)
	info, _ := os.Stat(p)
	if !strings.Contains(string(b), "changed") || !strings.HasSuffix(string(b), "external\n") || info.Mode().Perm() != 0640 {
		t.Fatal("lost content or permissions")
	}
}
func TestEditValidatesWholeBatch(t *testing.T) {
	ctx := freshCtx(t)
	p := filepath.Join(ctx.WorkingDir, "a")
	os.WriteFile(p, []byte("abcdef"), 0600)
	cases := [][]any{{map[string]any{"old_text": "abc", "new_text": "X"}, map[string]any{"old_text": "bcd", "new_text": "Y"}}, {map[string]any{"old_text": "abc", "new_text": "X"}, map[string]any{"old_text": "def"}}, {map[string]any{"old_text": "absent", "new_text": "X"}}}
	for _, edits := range cases {
		if _, e := runTool(t, NewEditTool(), ctx, map[string]any{"file_path": p, "edits": edits}); e == nil {
			t.Fatal("invalid edits accepted")
		}
		b, _ := os.ReadFile(p)
		if string(b) != "abcdef" {
			t.Fatal("partial mutation")
		}
	}
}
func TestWriteRequiresCurrentVersion(t *testing.T) {
	ctx := freshCtx(t)
	p := filepath.Join(ctx.WorkingDir, "a")
	if err := os.WriteFile(p, []byte("old\n"), 0600); err != nil {
		t.Fatal(err)
	}
	args := map[string]any{"file_path": p, "content": "new"}
	if _, e := runTool(t, NewWriteTool(), ctx, args); e == nil || !strings.Contains(e.Error(), "has not been read") {
		t.Fatalf("unread replacement: %v", e)
	}
	if b, err := os.ReadFile(p); err != nil || string(b) != "old\n" {
		t.Fatalf("unread file changed: %q %v", b, err)
	}
	runTool(t, NewReadTool(), ctx, map[string]any{"file_path": p})
	info, _ := os.Stat(p)
	os.WriteFile(p, []byte("bad\n"), 0600)
	os.Chtimes(p, info.ModTime(), info.ModTime())
	if _, e := runTool(t, NewWriteTool(), ctx, args); e == nil || !strings.Contains(e.Error(), "modified since observation") {
		t.Fatalf("stale replacement: %v", e)
	}
	if b, err := os.ReadFile(p); err != nil || string(b) != "bad\n" {
		t.Fatalf("external change overwritten: %q %v", b, err)
	}
	runTool(t, NewReadTool(), ctx, map[string]any{"file_path": p})
	if _, e := runTool(t, NewWriteTool(), ctx, args); e != nil {
		t.Fatal(e)
	}
	if b, err := os.ReadFile(p); err != nil || string(b) != "new" {
		t.Fatalf("replacement lost: %q %v", b, err)
	}
	if info, err := os.Stat(p); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("replacement lost permissions: %v %v", info, err)
	}
}
func TestReadRangeContinuationAndCompleteVisibility(t *testing.T) {
	ctx := freshCtx(t)
	p := filepath.Join(ctx.WorkingDir, "a")
	var b strings.Builder
	for i := 1; i <= 1600; i++ {
		fmt.Fprintf(&b, "中文 line %d\n", i)
	}
	os.WriteFile(p, []byte(b.String()), 0600)
	out, e := runTool(t, NewReadTool(), ctx, map[string]any{"file_path": p, "offset": 1500, "limit": 40})
	if e != nil || !strings.Contains(out, "1500\t中文 line 1500") || !strings.Contains(out, "next_offset=1540") || !utf8.ValidString(out) {
		t.Fatal(out, e)
	}
	if _, e = ctx.Resources.Files.ObservedVersion(p); e != nil {
		t.Fatal("partial read lost version observation", e)
	}
	for _, args := range []map[string]any{{"file_path": p, "offset": 0}, {"file_path": p, "offset": 1700}} {
		if _, e := runTool(t, NewReadTool(), ctx, args); e == nil {
			t.Fatal("invalid range accepted", args)
		}
	}
}
func TestReadLongLineCanSkipAndNeverClaimsComplete(t *testing.T) {
	ctx := freshCtx(t)
	p := filepath.Join(ctx.WorkingDir, "a")
	os.WriteFile(p, []byte(strings.Repeat("x", 100000)+"\nlast\n"), 0600)
	out, e := runTool(t, NewReadTool(), ctx, map[string]any{"file_path": p})
	if e != nil || !strings.Contains(out, "exceeds output budget") {
		t.Fatal(out, e)
	}
	out, e = runTool(t, NewReadTool(), ctx, map[string]any{"file_path": p, "offset": 2, "limit": 1})
	if e != nil || !strings.Contains(out, "2\tlast") || !strings.Contains(out, "EOF") {
		t.Fatal(out, e)
	}
}
func TestReadOutputBudgetDoesNotDetermineOverwrite(t *testing.T) {
	ctx := freshCtx(t)
	ctx.OutputLimit = 300
	p := filepath.Join(ctx.WorkingDir, "a")
	os.WriteFile(p, []byte(strings.Repeat("short\n", 50)), 0600)
	out, e := runTool(t, NewReadTool(), ctx, map[string]any{"file_path": p})
	if e != nil || len(out) > 300 {
		t.Fatal(out, e)
	}
	if _, e = ctx.Resources.Files.ObservedVersion(p); e != nil {
		t.Fatal("display limit invalidated observation", e)
	}
}

func TestWriteCreatesAndUpdatesFiles(t *testing.T) {
	for _, name := range []string{"new", "existing"} {
		t.Run(name, func(t *testing.T) {
			ctx := freshCtx(t)
			p := filepath.Join(ctx.WorkingDir, "file")
			if name == "existing" {
				if err := os.WriteFile(p, []byte(strings.Repeat("line with enough text\n", 4000)), 0644); err != nil {
					t.Fatal(err)
				}
				if _, err := runTool(t, NewReadTool(), ctx, map[string]any{"file_path": p, "offset": 2000, "limit": 1}); err != nil {
					t.Fatal(err)
				}
			}
			for _, content := range []string{"replacement", "own second replacement", ""} {
				if _, err := runTool(t, NewWriteTool(), ctx, map[string]any{"file_path": p, "content": content}); err != nil {
					t.Fatal(err)
				}
				if b, err := os.ReadFile(p); err != nil || string(b) != content {
					t.Fatalf("write lost: %q %v", b, err)
				}
			}
		})
	}
}

func TestFileMutationRechecksAtPublication(t *testing.T) {
	for _, name := range []string{"create", "replace", "edit"} {
		t.Run(name, func(t *testing.T) {
			ctx := freshCtx(t)
			p := filepath.Join(ctx.WorkingDir, "file")
			if name != "create" {
				if err := os.WriteFile(p, []byte("old text\n"), 0644); err != nil {
					t.Fatal(err)
				}
				if _, err := runTool(t, NewReadTool(), ctx, map[string]any{"file_path": p}); err != nil {
					t.Fatal(err)
				}
			}
			ctx.BeforeWrite = func(path string, knownBefore []byte) (func() error, error) {
				if name == "edit" && string(knownBefore) != "old text\n" {
					t.Fatal("Edit did not reuse observed content")
				}
				return func() error { t.Error("failed publication attributed external bytes as our mutation"); return nil }, os.WriteFile(path, []byte("external change\n"), 0644)
			}
			var tool Tool = NewWriteTool()
			args := map[string]any{"file_path": p, "content": "replacement"}
			if name == "edit" {
				tool, args = NewEditTool(), editArgs(p, "old", "new")
			}
			if _, err := runTool(t, tool, ctx, args); err == nil {
				t.Fatal("concurrent change overwritten")
			}
			if b, err := os.ReadFile(p); err != nil || string(b) != "external change\n" {
				t.Fatalf("external change lost: %q %v", b, err)
			}
		})
	}
}

func TestFileToolsRunInProcessWithSandboxPolicy(t *testing.T) {
	root := t.TempDir()
	allowed := filepath.Join(root, "ok.txt")
	denied := filepath.Join(root, "secret.txt")
	if err := os.WriteFile(allowed, []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(denied, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := scopedTestContext(t, root)
	ctx.Sandbox.ExecutorID = ""
	ctx.Sandbox.AddDisallowedDir(denied)
	out, err := NewReadTool().Execute(ctx, map[string]any{"file_path": allowed})
	if err != nil || !strings.Contains(out.Text, "hello") {
		t.Fatalf("in-process Read failed: out=%q err=%v", out.Text, err)
	}
	if _, err := NewReadTool().Execute(ctx, map[string]any{"file_path": denied}); err == nil {
		t.Fatal("in-process Read bypassed disallowed path")
	}
	outside := filepath.Join(t.TempDir(), "must-not-write")
	if _, err := NewWriteTool().Execute(ctx, map[string]any{"file_path": outside, "content": "no"}); err == nil {
		t.Fatal("in-process Write bypassed workspace boundary")
	}
	if _, err := os.Stat(outside); !os.IsNotExist(err) {
		t.Fatalf("outside file was created: %v", err)
	}
}

func TestFileToolsPreserveVersionAndMutationRecords(t *testing.T) {
	root := t.TempDir()
	r := NewResources("file-worker-test", "", t.TempDir()+"/runtime")
	defer r.Close()
	policy := sandbox.New(root)
	policy.ExecutorID = r.ExecutorID()
	ctx := r.Context(context.Background(), root, policy)
	path := filepath.Join(root, "notes.txt")
	if err := os.WriteFile(path, []byte("before\n"), 0600); err != nil {
		t.Fatal(err)
	}
	_, err := NewWriteTool().Execute(ctx, map[string]any{"file_path": path, "content": "bad"})
	if err == nil || !strings.Contains(err.Error(), "not been read") {
		t.Fatalf("unobserved replacement: %v", err)
	}
	if _, err := NewReadTool().Execute(ctx, map[string]any{"file_path": path}); err != nil {
		t.Fatal(err)
	}
	before, after := 0, 0
	ctx.BeforeWrite = func(p string, data []byte) (func() error, error) {
		if p != path {
			return nil, errors.New("wrong path")
		}
		before++
		return func() error { after++; return nil }, nil
	}
	if _, err := NewWriteTool().Execute(ctx, map[string]any{"file_path": path, "content": "after\n"}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil || string(b) != "after\n" || before != 1 || after != 1 {
		t.Fatalf("mutation or record lost: %q %v %d/%d", b, err, before, after)
	}
	if err := os.WriteFile(path, []byte("external\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewWriteTool().Execute(ctx, map[string]any{"file_path": path, "content": "stale"}); err == nil {
		t.Fatal("worker overwrote unseen version")
	}
	if _, err := (&LSTool{}).Execute(ctx, map[string]any{"path": root}); err != nil {
		t.Fatal(err)
	}
	blocked := filepath.Join(root, "blocked.txt")
	ctx.BeforeWrite = func(string, []byte) (func() error, error) { return nil, errors.New("journal unavailable") }
	if _, err := NewWriteTool().Execute(ctx, map[string]any{"file_path": blocked, "content": "must not publish"}); err == nil {
		t.Fatal("worker bypassed failed checkpoint")
	}
	if _, err := os.Stat(blocked); !os.IsNotExist(err) {
		t.Fatal("published without durable before-write acknowledgement")
	}
	ctx.BeforeWrite = func(string, []byte) (func() error, error) {
		return func() error { return errors.New("completion journal unavailable") }, nil
	}
	result, err := NewWriteTool().Execute(ctx, map[string]any{"file_path": blocked, "content": "published once"})
	if err == nil || result.Failure == nil || result.Failure.SideEffect != "completed" || result.Failure.RetryClass != "never_replay" || !strings.Contains(err.Error(), "File was written") {
		t.Fatalf("post-publication fact was lost: %+v %v", result, err)
	}
	if data, err := os.ReadFile(blocked); err != nil || string(data) != "published once" {
		t.Fatalf("publication fact lost: %q %v", data, err)
	}
}

func freshCtx(t *testing.T) *Context {
	t.Helper()
	dir := t.TempDir()
	return scopedTestContext(t, dir)
}

func runTool(t *testing.T, tool Tool, ctx *Context, args map[string]any) (string, error) {
	t.Helper()
	c := *ctx
	c.Args = args
	return executeToolText(tool, &c)
}

func TestFileObservationsSurviveLargeReadSets(t *testing.T) {
	state := NewFileState("session")
	for i := 0; i < 1000; i++ {
		state.MarkVersion(fmt.Sprint(i), fsops.Version{Size: int64(i)})
	}
	if v, err := state.ObservedVersion("0"); err != nil || v.Size != 0 {
		t.Fatalf("old observation evicted: %v %v", v, err)
	}
	state.MarkVersion("0", fsops.Version{Size: 42})
	if v, err := state.ObservedVersion("0"); err != nil || v.Size != 42 {
		t.Fatal(v, err)
	}
	state.Clear()
	if _, err := state.ObservedVersion("999"); err == nil {
		t.Fatal("cleared observation retained")
	}
	state.Close()
	state.MarkVersion("new", fsops.Version{})
	if _, err := state.ObservedVersion("new"); err == nil {
		t.Fatal("closed state accepted observations")
	}
}

func TestWriteFileNoFollowRejectsHardlinkDescriptor(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "protected.json")
	alias := filepath.Join(dir, "alias.json")
	original := []byte("protected\n")
	if err := os.WriteFile(target, original, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(target, alias); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	v, _ := fsops.Observe(alias)
	if _, err := fsops.PublishAt(context.Background(), root, filepath.Base(alias), []byte("attacker\n"), 0o644, &v); err == nil {
		t.Fatal("write through a multiply-linked alias was accepted")
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(original) {
		t.Fatalf("hardlink target changed after rejected write: %q", got)
	}
}

func TestStrictReadAllowsInternalSymlinkWithCanonicalOpen(t *testing.T) {
	ctx := freshCtx(t)
	ctx.Sandbox = ctx.Resources.Context(ctx.Context, ctx.WorkingDir, sandbox.New(ctx.WorkingDir)).Sandbox
	target := filepath.Join(ctx.WorkingDir, "target.txt")
	alias := filepath.Join(ctx.WorkingDir, "alias.txt")
	if err := os.WriteFile(target, []byte("inside\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, alias); err != nil {
		t.Fatal(err)
	}
	out, err := runTool(t, NewReadTool(), ctx, map[string]any{"file_path": alias})
	if err != nil {
		t.Fatalf("strict internal symlink read failed: %v", err)
	}
	if !strings.Contains(out, "inside") {
		t.Fatalf("strict symlink read omitted target content: %q", out)
	}
}

func TestRgSingleFileDoesNotSearchSiblings(t *testing.T) {
	ctx := freshCtx(t)
	for _, name := range []string{"target.go", "sibling.go"} {
		if err := os.WriteFile(filepath.Join(ctx.WorkingDir, name), []byte("before\nneedle\nafter\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	out, err := runTool(t, NewRgTool(), ctx, map[string]any{"path": filepath.Join(ctx.WorkingDir, "target.go"), "pattern": "needle", "after": 1})
	if err != nil || !strings.Contains(out, "needle") || !strings.Contains(out, "after") || strings.Contains(out, "sibling.go") {
		t.Fatalf("single file search: %s %v", out, err)
	}
	lines, _, err := ripgrepSearch(ctx, &rgRequest{base: ctx.WorkingDir, singleFile: "target.go", pattern: "needle", outputMode: rgModeContent})
	if err != nil || len(lines) != 1 || lines[0].file != "target.go" {
		t.Fatalf("native single-file search: %+v %v", lines, err)
	}
}

func TestReadByteLimitDoesNotHideFinalLine(t *testing.T) {
	for _, ending := range []string{"", "\n"} {
		t.Run(fmt.Sprintf("newline=%t", ending != ""), func(t *testing.T) {
			ctx := freshCtx(t)
			p := filepath.Join(ctx.WorkingDir, "file")
			first := strings.Repeat("中", 10000)
			last := strings.Repeat("尾", 8000)
			if err := os.WriteFile(p, []byte(first+"\n"+last+ending), 0600); err != nil {
				t.Fatal(err)
			}
			out, err := runTool(t, NewReadTool(), ctx, map[string]any{"file_path": p})
			if err != nil || !strings.Contains(out, "next_offset=2") || strings.Contains(out, "EOF") || strings.Contains(out, "尾") {
				t.Fatalf("incorrect truncation: suffix=%q err=%v", out[max(0, len(out)-200):], err)
			}
			out, err = runTool(t, NewReadTool(), ctx, map[string]any{"file_path": p, "offset": 2})
			if err != nil || !strings.Contains(out, "2\t"+last+"\n") || !strings.Contains(out, "EOF") {
				t.Fatal("final line lost", err)
			}
		})
	}
}

func TestReadBeyondEOFPreservesCompleteSnapshot(t *testing.T) {
	ctx := freshCtx(t)
	p := filepath.Join(ctx.WorkingDir, "file")
	if err := os.WriteFile(p, []byte("complete\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := runTool(t, NewReadTool(), ctx, map[string]any{"file_path": p}); err != nil {
		t.Fatal(err)
	}
	if _, err := runTool(t, NewReadTool(), ctx, map[string]any{"file_path": p, "offset": 2}); err == nil {
		t.Fatal("accepted offset past EOF")
	}
	if _, err := runTool(t, NewWriteTool(), ctx, map[string]any{"file_path": p, "content": "replacement"}); err != nil {
		t.Fatal(err)
	}
}

func TestReadRejectsFIFO(t *testing.T) {
	ctx := freshCtx(t)
	p := filepath.Join(ctx.WorkingDir, "fifo")
	if err := syscall.Mkfifo(p, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := runTool(t, NewReadTool(), ctx, map[string]any{"file_path": p}); err == nil {
		t.Fatal("accepted FIFO")
	}
}

func TestEditReportsBatchFailuresWithoutPartialWrite(t *testing.T) {
	ctx := freshCtx(t)
	path := filepath.Join(ctx.WorkingDir, "raft.go")
	original := "// leader heartbeat interval\ninterval = 120\nfunc first() {\n\treturn\n}\nfunc second() {\n\treturn\n}\n"
	if err := os.WriteFile(path, []byte(original), 0600); err != nil {
		t.Fatal(err)
	}
	writes := 0
	ctx.BeforeWrite = func(string, []byte) (func() error, error) {
		writes++
		return func() error { return nil }, nil
	}
	result, err := NewEditTool().Execute(ctx, map[string]any{"file_path": path, "edits": []any{
		map[string]any{"old_text": "interval = 120", "new_text": "interval = 150"},
		map[string]any{"old_text": "\treturn", "new_text": "\treturn true"},
		map[string]any{"old_text": "// leader heartbeat interval\ninterval = 150", "new_text": "new"},
	}})
	if err == nil || result.Failure == nil || result.Failure.SideEffect != "none" || result.Failure.RetryClass != "after_correction" {
		t.Fatalf("lost non-publication: %+v %v", result, err)
	}
	for _, want := range []string{"0 edits applied; file unchanged", "entry 2", "lines 4, 7", "entry 3", "2\tinterval = 120"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("missing %q: %v", want, err)
		}
	}
	if data, e := os.ReadFile(path); e != nil || string(data) != original || writes != 0 {
		t.Fatalf("partial mutation: %q %d %v", data, writes, e)
	}
	_, err = NewEditTool().Execute(ctx, map[string]any{"file_path": path, "edits": []any{
		map[string]any{"old_text": original, "new_text": "replacement"},
		map[string]any{"old_text": "120", "new_text": "150"},
		map[string]any{"old_text": "second", "new_text": "last"},
	}})
	if err == nil || !strings.Contains(err.Error(), "entries 1 and 2 overlap") || !strings.Contains(err.Error(), "entries 1 and 3 overlap") || writes != 0 {
		t.Fatalf("nested overlaps not diagnosed together: %v", err)
	}
	// The diagnostic supplies the current text; a corrected call needs no Read.
	result, err = NewEditTool().Execute(ctx, map[string]any{"file_path": path, "edits": []any{
		map[string]any{"old_text": "interval = 120", "new_text": "interval = 150"},
		map[string]any{"old_text": "func first() {\n\treturn", "new_text": "func first() {\n\treturn true"},
	}})
	if err != nil || writes != 1 || !strings.Contains(result.Text, "Applied 2 edits") {
		t.Fatalf("correction failed: %s %v", result.Text, err)
	}
	data, _ := os.ReadFile(path)
	if string(data) != strings.Replace(strings.Replace(original, "interval = 120", "interval = 150", 1), "\treturn", "\treturn true", 1) {
		t.Fatal(string(data))
	}
}

func TestEditNormalizesOnlyBOMAndLineEndings(t *testing.T) {
	for _, tc := range []struct {
		name, content, old, next, want string
		reject                         bool
	}{
		{"crlf", "\uFEFFkeep\r\nold\r\nend\r\n", "keep\nold\n", "keep\nnew\nextra\n", "\uFEFFkeep\r\nnew\r\nextra\r\nend\r\n", false},
		{"lf", "keep\nold\nend", "old\r\n", "new\r\n", "keep\nnew\nend", false},
		{"mixed", "first\r\nold\nlast\r\n", "old\r\n", "new\n", "first\r\nnew\nlast\r\n", false},
		{"newline boundary", "a\r\nb", "\n", "\nextra\n", "a\r\nextra\r\nb", false},
		{"overlapping", "aaaa", "aa", "b", "", true},
		{"normalized ambiguity", "x\r\nx\n", "x\n", "new", "", true},
		{"whitespace", "  old\n", "old \n", "new", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := freshCtx(t)
			path := filepath.Join(ctx.WorkingDir, "file")
			if err := os.WriteFile(path, []byte(tc.content), 0640); err != nil {
				t.Fatal(err)
			}
			_, err := NewEditTool().Execute(ctx, editArgs(path, tc.old, tc.next))
			if (err != nil) != tc.reject {
				t.Fatalf("unexpected outcome: %v", err)
			}
			want := tc.want
			if tc.reject {
				want = tc.content
			}
			got, err := os.ReadFile(path)
			if err != nil || string(got) != want {
				t.Fatalf("got %q, want %q: %v", got, want, err)
			}
		})
	}
}

func TestEditSummaryOmitsLargeUnchangedAnchors(t *testing.T) {
	ctx := freshCtx(t)
	path := filepath.Join(ctx.WorkingDir, "file")
	context := strings.Repeat("unchanged context\n", 1000)
	before, after := context+"old value\n"+context, context+"new value\n"+context
	if err := os.WriteFile(path, []byte(before), 0600); err != nil {
		t.Fatal(err)
	}
	result, err := NewEditTool().Execute(ctx, editArgs(path, before, after))
	if err != nil || len(result.Text) > 3*len(path)+200 || strings.Contains(result.Text, "unchanged context") || !strings.Contains(result.Text, "@@ -1001,1 +1001,1 @@\n-old value\n+new value") {
		t.Fatalf("noisy/incorrect diff: %s %v", result.Text, err)
	}
}

func TestEditSummaryUsesFinalLinesAndNewlineChanges(t *testing.T) {
	for _, tc := range []struct {
		before, after string
		edits         []editReplacement
		want          string
	}{
		{"a=1 b=2\n", "a=10 b=20\n", []editReplacement{{start: 2, end: 3, next: "10"}, {start: 6, end: 7, next: "20"}}, "-a=1 b=2\n+a=10 b=20\n"},
		{"a\nb\n", "ab\n", []editReplacement{{start: 1, end: 2, next: ""}}, "@@ -1,2 +1,1 @@\n-a\n-b\n+ab\n"},
		{"old\n", "", []editReplacement{{start: 0, end: 4, next: ""}}, "@@ -1,1 +0,0 @@\n-old\n"},
		{"old\n", "old", []editReplacement{{start: 3, end: 4, next: ""}}, "@@ -1,1 +1,1 @@\n-old\n+old\n\\ No newline at end of file\n"},
	} {
		got := editSummary("file", tc.before, tc.after, tc.edits)
		if !strings.Contains(got, tc.want) {
			t.Fatalf("got %q, want %q", got, tc.want)
		}
	}
}
