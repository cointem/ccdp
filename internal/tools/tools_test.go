package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"ccdp/internal/fsops"
	"ccdp/internal/protocol"
	"ccdp/internal/sandbox"
)

func scopedTestContext(t *testing.T, dir string) *Context {
	t.Helper()
	resources := NewResources("test:"+t.Name(), filepath.Join(dir, ".ccdp-session"), t.TempDir()+"/runtime")
	t.Cleanup(func() { _ = resources.Close() })
	return resources.Context(context.Background(), dir, sandbox.New(dir))
}

func TestWriteFileNoFollowRejectsHardlinkTarget(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "control.json")
	alias := filepath.Join(dir, "workspace-alias.json")
	if err := os.WriteFile(target, []byte("original\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(target, alias); err != nil {
		t.Skipf("hard links unavailable: %v", err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	v, _ := fsops.Observe(alias)
	if _, err := fsops.PublishAt(context.Background(), root, filepath.Base(alias), []byte("changed\n"), 0o600, &v); err == nil {
		t.Fatal("writeFileNoFollow accepted a multiply-linked target")
	}
	data, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "original\n" {
		t.Fatalf("hard-linked target was modified: %q", data)
	}
}

func TestHTMLToText(t *testing.T) {
	html := `<html><head><title>x</title><style>a{}</style></head><body>
	<p>Hello <b>world</b></p><ul><li>one</li><li>two</li></ul><script>bad()</script>
	</body></html>`
	got := htmlToText(html)
	if strings.Contains(got, "bad") || strings.Contains(got, "<") {
		t.Errorf("htmlToText leaked markup: %q", got)
	}
	for _, want := range []string{"Hello", "world", "one", "two"} {
		if !strings.Contains(got, want) {
			t.Errorf("htmlToText missing %q: %q", want, got)
		}
	}
}

type registryTestTool struct{ name string }

func (t *registryTestTool) Name() string               { return t.name }
func (t *registryTestTool) Description() string        { return "test" }
func (t *registryTestTool) Parameters() map[string]any { return map[string]any{"type": "object"} }
func (t *registryTestTool) Execute(ctx *Context, args map[string]any) (Result, error) {
	return executeText(ctx, args, func(ctx *Context) (string, error) { return "", nil })
}

func TestRegistryDisposerDoesNotRemoveReplacement(t *testing.T) {
	r := NewRegistry()
	first := &registryTestTool{name: "same"}
	second := &registryTestTool{name: "same"}
	disposeFirst := r.RegisterIn("plugin", first)
	_ = r.RegisterIn("plugin", second)
	disposeFirst()
	got, ok := r.Get("same")
	if !ok || got != second {
		t.Fatalf("old disposer removed replacement: got=%v ok=%v", got, ok)
	}
}

func TestRegistryLeaseRetainsBindingAcrossReplacement(t *testing.T) {
	r := NewRegistry()
	old := &registryTestTool{name: "same"}
	newTool := &registryTestTool{name: "same"}
	_ = r.RegisterIn("plugin", old)
	lease := r.Acquire()
	_ = r.RegisterIn("plugin", newTool)
	current, _ := r.Get("same")
	bound, _ := lease.Get("same")
	if current != newTool || bound != old {
		t.Fatalf("lease mixed registry generations: current=%v bound=%v", current, bound)
	}
}

func TestIntArgCheckedUseNumberAndBounds(t *testing.T) {
	cases := []struct {
		name  string
		value any
		want  int
		ok    bool
	}{
		{name: "json number", value: json.Number("42"), want: 42, ok: true},
		{name: "json exponent integer", value: json.Number("4.2e1"), want: 42, ok: true},
		{name: "fraction", value: json.Number("4.2"), want: 7},
		{name: "overflow", value: json.Number("999999999999999999999999999"), want: 7},
		{name: "float fraction", value: 4.2, want: 7},
		{name: "nonfinite", value: math.Inf(1), want: 7},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := IntArgChecked(map[string]any{"n": tc.value}, "n", 7)
			if tc.ok {
				if err != nil || got != tc.want {
					t.Fatalf("IntArgChecked = %d, %v; want %d, nil", got, err, tc.want)
				}
				return
			}
			if err == nil || got != tc.want {
				t.Fatalf("IntArgChecked = %d, %v; want fallback %d and error", got, err, tc.want)
			}
		})
	}
}

func TestIntArgCheckedMissingUsesFallback(t *testing.T) {
	got, err := IntArgChecked(nil, "n", 9)
	if err != nil || got != 9 {
		t.Fatalf("missing IntArgChecked = %d, %v; want 9, nil", got, err)
	}
}

func TestReadProgramDataUsesActualPage(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.txt")
	if err := os.WriteFile(path, []byte("first\nsecond\nthird"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx := scopedTestContext(t, dir)
	ctx.Args = map[string]any{"file_path": "a.txt", "offset": 2, "limit": 1}
	r, err := executeToolResult(NewReadTool(), ctx)
	if err != nil {
		t.Fatal(err)
	}
	var data struct {
		Lines []struct {
			Number int
			Text   string
		}
		Next int `json:"next_offset"`
		EOF  bool
	}
	if err = json.Unmarshal(r.Data, &data); err != nil {
		t.Fatal(err)
	}
	if !r.DataTruncated || data.EOF || data.Next != 3 || len(data.Lines) != 1 || data.Lines[0].Number != 2 || data.Lines[0].Text != "second" {
		t.Fatalf("%s truncated %v", r.Data, r.DataTruncated)
	}
	ctx.Args = map[string]any{"file_path": "a.txt", "offset": 3}
	r, err = executeToolResult(NewReadTool(), ctx)
	if err != nil || r.DataTruncated {
		t.Fatalf("%s %v", r.Data, err)
	}
}
func TestGlobAndLSProgramData(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "a.txt"), []byte("x"), 0600)
	_ = os.WriteFile(filepath.Join(dir, "b.txt"), []byte("y"), 0600)
	ctx := scopedTestContext(t, dir)
	ctx.Args = map[string]any{"pattern": "*.txt", "limit": 1}
	r, err := executeToolResult(NewGlobTool(), ctx)
	if err != nil || !r.DataTruncated {
		t.Fatalf("%s %v", r.Data, err)
	}
	var glob struct {
		Paths []string
		Total int
	}
	_ = json.Unmarshal(r.Data, &glob)
	if len(glob.Paths) != 1 || glob.Total != 2 {
		t.Fatal(string(r.Data))
	}
	ctx.Args = map[string]any{}
	r, err = executeToolResult(NewLSTool(), ctx)
	if err != nil {
		t.Fatal(err)
	}
	var ls struct {
		Entries []struct {
			Name string
			Size int
		}
	}
	_ = json.Unmarshal(r.Data, &ls)
	found := false
	for _, e := range ls.Entries {
		if e.Name == "a.txt" && e.Size == 1 {
			found = true
		}
	}
	if !found {
		t.Fatal(string(r.Data))
	}
}

// Wrapping an implementation in the basic Tool interface does not implicitly
// grant the optional program capability, even when its name is a built-in.
type unmarkedTool struct{ Tool }
type mutableProgramTool struct {
	Tool
	enabled bool
}

func (t *mutableProgramTool) ProgramCallable() bool { return t.enabled }

func TestProgramCapabilityIsExplicitAndFrozen(t *testing.T) {
	r := NewRegistry()
	for _, tool := range []Tool{&unmarkedTool{&ReadTool{}}, &RunCodeTool{}, &TodoWriteTool{}, NewAgentTool("SpawnAgent")} {
		r.Register(tool)
		lease := r.Acquire()
		d, _ := lease.Definition(tool.Name())
		if d.ProgramCallable {
			t.Fatalf("implicit program grant: %s", tool.Name())
		}
	}
	tool := &mutableProgramTool{Tool: &ReadTool{}, enabled: true}
	r.Register(tool)
	lease := r.Acquire()
	tool.enabled = false
	d, _ := lease.Definition("Read")
	if !d.ProgramCallable {
		t.Fatal("live mutation changed frozen program grant")
	}
}

func executeToolText(tool Tool, ctx *Context) (string, error) {
	if ctx == nil {
		ctx = &Context{}
	}
	result, err := tool.Execute(ctx, ctx.Args)
	return result.Text, err
}
func executeToolResult(tool Tool, ctx *Context) (Result, error) { return tool.Execute(ctx, ctx.Args) }

func runToolData(t *testing.T, tool Tool, ctx *Context, args map[string]any) (string, error) {
	t.Helper()
	result, err := tool.Execute(ctx, args)
	return string(result.Data), err
}

func TestReadOutputTextAndDataContinuation(t *testing.T) {
	for _, content := range []string{"", strings.Repeat("a中文\n", 300)} {
		ctx := &Context{OutputLimit: 300}
		ctx.ReadOutput = func(_ context.Context, id string, offset int64, limit int) (protocol.OutputPage, error) {
			if id != "saved-result" {
				t.Fatal(id)
			}
			end := min(len(content), int(offset)+limit)
			for end < len(content) && !utf8.RuneStart(content[end]) {
				end--
			}
			return protocol.OutputPage{Text: content[offset:end], Next: int64(end), Total: int64(len(content)), More: end < len(content)}, nil
		}
		var recovered strings.Builder
		for offset, calls := int64(0), 0; ; calls++ {
			if calls > 100 {
				t.Fatal("pagination stalled")
			}
			r, err := NewReadOutputTool().Execute(ctx, map[string]any{"output_id": "saved-result", "offset": offset, "limit": 65536})
			if err != nil || len(r.Text) > ctx.OutputLimit || !utf8.ValidString(r.Text) {
				t.Fatalf("invalid text page: %q %v", r.Text, err)
			}
			var page protocol.OutputPage
			if err := json.Unmarshal(r.Data, &page); err != nil {
				t.Fatal(err)
			}
			if page.Next != offset+int64(len(page.Text)) || r.DataTruncated != page.More {
				t.Fatalf("cursor includes footer: %+v", page)
			}
			recovered.WriteString(page.Text)
			if !page.More {
				if !strings.Contains(r.Text, "EOF]") {
					t.Fatal("missing EOF", r.Text)
				}
				break
			}
			if page.Next <= offset || !strings.Contains(r.Text, fmt.Sprintf("ReadOutput output_id=\"saved-result\" offset=%d", page.Next)) {
				t.Fatal("missing usable continuation", r.Text)
			}
			offset = page.Next
		}
		if recovered.String() != content {
			t.Fatal("pagination lost or duplicated content")
		}
	}
}

func TestReadLongLinePreviewAndSafeExtraction(t *testing.T) {
	ctx := freshCtx(t)
	path := filepath.Join(ctx.WorkingDir, "long ' $(echo nope).json")
	content := strings.Repeat("中文abcdef", 10000) + "\nlast\n"
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	for _, budget := range []int{256, 32000} {
		ctx.OutputLimit = budget
		r, err := NewReadTool().Execute(ctx, map[string]any{"file_path": path})
		if err != nil || len(r.Text) > budget || !utf8.ValidString(r.Text) {
			t.Fatalf("bad preview: %q %v", r.Text, err)
		}
		var data struct {
			Preview string
			Lines   []any
			Next    int `json:"next_offset"`
			EOF     bool
		}
		if err := json.Unmarshal(r.Data, &data); err != nil {
			t.Fatal(err)
		}
		if data.Preview == "" || !strings.HasPrefix(content, data.Preview) || len(data.Lines) != 0 || data.Next != 1 || data.EOF || !r.DataTruncated {
			t.Fatalf("preview advertised as a complete line: %s", r.Data)
		}
		if budget == 32000 {
			_, command, ok := strings.Cut(r.Text, "bounded extraction: ")
			if !ok {
				t.Fatal("missing extraction command", r.Text)
			}
			command, _, _ = strings.Cut(command, ". Read offset=")
			out, err := exec.Command("/bin/sh", "-c", command).Output()
			if err != nil || string(out) != content[:4096] {
				t.Fatalf("unsafe/incorrect extraction: %q %v", command, err)
			}
		}
	}
	if _, err := ctx.Resources.Files.ObservedVersion(path); err != nil {
		t.Fatal("delivered partial content lost its version observation", err)
	}
}

func TestReadLongLinePreviewRejectsBinary(t *testing.T) {
	for _, prefix := range []string{"\x00", "\xff"} {
		ctx := freshCtx(t)
		path := filepath.Join(ctx.WorkingDir, "binary")
		if err := os.WriteFile(path, []byte(prefix+strings.Repeat("x", 100000)), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := NewReadTool().Execute(ctx, map[string]any{"file_path": path}); err == nil {
			t.Fatal("binary preview accepted")
		}
	}
}

// Observe entry into a cancellable wait without changing context semantics.
type waitObservedContext struct {
	context.Context
	waiting chan struct{}
	once    sync.Once
}

func (c *waitObservedContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.waiting) })
	return c.Context.Done()
}

func TestFileSearchToolsHonorCancellation(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "read.txt"), []byte(strings.Repeat("line\n", 1000)), 0600); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 40; i++ {
		if err := os.Mkdir(filepath.Join(root, fmt.Sprintf("dir-%02d", i)), 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		tool Tool
		args map[string]any
	}{
		{NewReadTool(), map[string]any{"file_path": "read.txt", "offset": 999}},
		{NewGlobTool(), map[string]any{"pattern": "**/*"}},
		{NewLSTool(), map[string]any{}},
	} {
		t.Run(tc.tool.Name(), func(t *testing.T) {
			ctx := scopedTestContext(t, root)
			call, cancel := context.WithCancel(context.Background())
			defer cancel()
			observed := &waitObservedContext{Context: call, waiting: make(chan struct{})}
			ctx.Context, ctx.Args = observed, tc.args
			ctx.Resources.initFileWorkers()
			for i := 0; i < cap(ctx.Resources.fileWorkers); i++ {
				<-ctx.Resources.fileWorkers
			}
			defer func() {
				for i := 0; i < cap(ctx.Resources.fileWorkers); i++ {
					ctx.Resources.fileWorkers <- nil
				}
			}()
			done := make(chan error, 1)
			go func() { _, err := executeToolText(tc.tool, ctx); done <- err }()
			select {
			case <-observed.waiting:
			case err := <-done:
				t.Fatalf("invocation did not wait for a worker: %v", err)
			case <-time.After(10 * time.Second):
				t.Fatal("worker admission did not become cancellable")
			}
			cancel()
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("got %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("cancelled admission did not settle")
			}
		})
	}
}

func TestWriteAndEditCancelAfterBeforeWrite(t *testing.T) {
	for _, replace := range []bool{false, true} {
		t.Run(fmt.Sprint(replace), func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "file.txt")
			ctx := scopedTestContext(t, root)
			call, cancel := context.WithCancel(context.Background())
			defer cancel()
			ctx.Context = call
			var tool Tool = NewWriteTool()
			ctx.Args = map[string]any{"file_path": "file.txt", "content": "changed"}
			if replace {
				if err := os.WriteFile(path, []byte("original"), 0600); err != nil {
					t.Fatal(err)
				}
				if _, err := NewReadTool().Execute(ctx, map[string]any{"file_path": "file.txt"}); err != nil {
					t.Fatal(err)
				}
				tool = NewEditTool()
				ctx.Args = map[string]any{"file_path": "file.txt", "edits": []any{map[string]any{"old_text": "original", "new_text": "changed"}}}
			}
			finished := false
			ctx.BeforeWrite = func(string, []byte) (func() error, error) {
				cancel()
				return func() error { finished = true; return nil }, nil
			}
			if _, err := executeToolText(tool, ctx); !errors.Is(err, context.Canceled) {
				t.Fatalf("got %v", err)
			}
			data, err := os.ReadFile(path)
			if replace {
				if err != nil || string(data) != "original" {
					t.Fatalf("published edit: %q %v", data, err)
				}
			} else if !os.IsNotExist(err) {
				t.Fatalf("published create: %q %v", data, err)
			}
			if finished {
				t.Fatal("completion callback ran for canceled publication")
			}
		})
	}
}

func TestWebURLValidationHonorsCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := validateExternalURL(ctx, "https://example.com"); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
}
