package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"ccdp/internal/protocol"
)

func TestProcessDefaultStdinEOF(t *testing.T) {
	ctx := freshCtx(t)
	out, err := runToolData(t, NewBashTool(), ctx, map[string]any{"command": "cat"})
	v := decodeProcess(t, out, err)
	if v.Status != "exited" || v.ExitCode == nil || *v.ExitCode != 0 {
		t.Fatal(v)
	}
	if _, err := runToolData(t, NewProcessTool(), ctx, map[string]any{"id": v.ID, "action": "write", "input": "x"}); err == nil {
		t.Fatal("write accepted closed stdin")
	}
}

func TestProcessStopConcurrentAndDeletesLog(t *testing.T) {
	ctx := freshCtx(t)
	out, err := runToolData(t, NewBashTool(), ctx, map[string]any{"command": `sh -c 'trap "" INT; sleep 30 & wait'`, "background": true})
	v := decodeProcess(t, out, err)
	mp, err := ctx.Resources.Processes.Get(v.ID)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, done, err := mp.stop(); err != nil || !done {
				t.Error(done, err)
			}
		}()
	}
	wg.Wait()
	ctx.Resources.Processes.Remove(v.ID)
	if _, err := os.Stat(v.Log); !os.IsNotExist(err) {
		t.Fatal("log retained", err)
	}
}

func TestProcessEOFIsIdempotent(t *testing.T) {
	ctx := freshCtx(t)
	out, err := runToolData(t, NewBashTool(), ctx, map[string]any{"command": "cat", "stdin": "pipe", "background": true})
	v := decodeProcess(t, out, err)
	for i := 0; i < 2; i++ {
		if _, err := runToolData(t, NewProcessTool(), ctx, map[string]any{"id": v.ID, "action": "write", "eof": true}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestProcessOwnerVersusObservationCancellation(t *testing.T) {
	ctx := freshCtx(t)
	call, cancel := context.WithCancel(context.Background())
	start := *ctx
	start.Context = call
	out, err := runToolData(t, NewBashTool(), &start, map[string]any{"command": "cat", "stdin": "pipe", "background": true})
	v := decodeProcess(t, out, err)
	cancel()
	if _, err := runToolData(t, NewProcessTool(), ctx, map[string]any{"id": v.ID, "action": "write", "input": "alive\n"}); err != nil {
		t.Fatal(err)
	}
	if err := ctx.Resources.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(v.Log); !os.IsNotExist(err) {
		t.Fatal("owner retained log", err)
	}
}

func TestProcessTimeoutReason(t *testing.T) {
	ctx := freshCtx(t)
	out, err := runToolData(t, NewBashTool(), ctx, map[string]any{"command": "sleep 30", "timeout_ms": 30, "background": true})
	v := decodeProcess(t, out, err)
	mp, _ := ctx.Resources.Processes.Get(v.ID)
	select {
	case <-mp.done:
	case <-time.After(8 * time.Second):
		t.Fatal("timeout failed")
	}
	out, err = runToolData(t, NewProcessTool(), ctx, map[string]any{"id": v.ID, "action": "read"})
	if got := decodeProcess(t, out, err); got.Status != "timed_out" {
		t.Fatal(got)
	}
}

func TestProcessBoundedBuffer(t *testing.T) {
	mp := &managedProcess{}
	payload := strings.Repeat("x", 2*maxProcOutput) + "end"
	mp.appendOutput([]byte(payload))
	if mp.tail.Len() != maxProcOutput || !strings.HasSuffix(string(mp.tail.Tail(maxProcOutput)), "end") || mp.total != int64(len(payload)) {
		t.Fatal("tail or total incorrect")
	}
}

func TestBashConfiguredTimeoutAndExplicitOverride(t *testing.T) {
	for _, test := range []struct {
		name     string
		override any
		want     string
	}{
		{name: "configured", want: "timed_out"},
		{name: "explicit longer", override: 1000, want: "exited"},
		{name: "explicit unlimited", override: 0, want: "exited"},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := freshCtx(t)
			ctx.Timeout = 20 * time.Millisecond
			args := map[string]any{"command": "sleep 0.2"}
			if test.override != nil {
				args["timeout_ms"] = test.override
			}
			out, err := runToolData(t, NewBashTool(), ctx, args)
			view := decodeProcess(t, out, err)
			if view.Status != test.want {
				t.Fatalf("status=%s, want %s: %s", view.Status, test.want, out)
			}
		})
	}
}

func decodeProcess(t *testing.T, out string, e error) protocol.ProcessOutput {
	t.Helper()
	if e != nil {
		t.Fatal(e, out)
	}
	var v protocol.ProcessOutput
	if e = json.Unmarshal([]byte(out), &v); e != nil {
		t.Fatal(e, out)
	}
	return v
}
func TestUnifiedProcessRepeatableOutputAndEOF(t *testing.T) {
	ctx := freshCtx(t)
	out, e := runToolData(t, NewBashTool(), ctx, map[string]any{"command": "cat", "stdin": "pipe", "background": true})
	v := decodeProcess(t, out, e)
	id := v.ID
	if id == "" {
		t.Fatal(v)
	}
	if _, e = runToolData(t, NewProcessTool(), ctx, map[string]any{"id": id, "action": "write", "input": "中文 marker\n", "eof": true}); e != nil {
		t.Fatal(e)
	}
	mp, _ := ctx.Resources.Processes.Get(id)
	select {
	case <-mp.done:
	case <-time.After(3 * time.Second):
		t.Fatal("EOF did not end cat")
	}
	if n := ctx.Resources.Processes.Count(); n != 0 {
		t.Fatalf("exited processes counted: %d", n)
	}
	args := map[string]any{"id": id, "action": "read", "offset": 0}
	out, e = runToolData(t, NewProcessTool(), ctx, args)
	a := decodeProcess(t, out, e)
	out, e = runToolData(t, NewProcessTool(), ctx, args)
	b := decodeProcess(t, out, e)
	if a.Output != b.Output || !strings.Contains(a.Output, "中文 marker") || a.ExitCode == nil || *a.ExitCode != 0 {
		t.Fatal(a, b)
	}
}

func TestCompletedProcessRetentionIsBounded(t *testing.T) {
	m := NewProcessManager("retention", "generation", "owner")
	logs := t.TempDir()
	for i := 1; i <= maxCompletedProcesses+10; i++ {
		path := filepath.Join(logs, fmt.Sprintf("process-%d.log", i))
		if err := os.WriteFile(path, []byte("output"), 0600); err != nil {
			t.Fatal(err)
		}
		m.procs[fmt.Sprintf("%04d", i)] = &managedProcess{exited: true, done: closedProcessDone(), logPath: path}
	}
	m.procs["1000"] = &managedProcess{}
	m.mu.Lock()
	evicted := m.pruneExitedLocked()
	m.mu.Unlock()
	for _, p := range evicted {
		p.release()
	}
	if len(m.procs) != maxCompletedProcesses+1 || m.Count() != 1 {
		t.Fatal("incorrect retention", len(m.procs), m.Count())
	}
	if _, ok := m.procs["0001"]; ok {
		t.Fatal("oldest completed handle retained")
	}
	entries, err := os.ReadDir(logs)
	if err != nil || len(entries) != maxCompletedProcesses {
		t.Fatal("evicted logs retained", len(entries), err)
	}
	// An older, long-running command that finishes now must remain readable.
	m.procs["0001"] = &managedProcess{exited: true, done: closedProcessDone(), finishedAt: time.Now()}
	m.mu.Lock()
	evicted = m.pruneExitedLocked()
	m.mu.Unlock()
	for _, p := range evicted {
		p.release()
	}
	if _, ok := m.procs["0001"]; !ok {
		t.Fatal("newly completed long-running command evicted")
	}
}

func TestUnifiedProcessStopRemovesHandle(t *testing.T) {
	ctx := freshCtx(t)
	out, err := runToolData(t, NewBashTool(), ctx, map[string]any{"command": "cat", "stdin": "pipe", "background": true})
	v := decodeProcess(t, out, err)
	out, err = runToolData(t, NewProcessTool(), ctx, map[string]any{"id": v.ID, "action": "stop"})
	stopped := decodeProcess(t, out, err)
	if stopped.Log != "" || !strings.Contains(stopped.Warning, "released") || strings.Contains(stopped.Warning, "use Process") {
		t.Fatal("stop advertised an unavailable log/continuation", stopped)
	}
	if ctx.Resources.Processes.Count() != 0 {
		t.Fatal("stopped process remains active")
	}
	if _, err := ctx.Resources.Processes.Get(v.ID); err == nil {
		t.Fatal("stopped handle not removed")
	}
}
func TestCompletedLargeOutputCanContinue(t *testing.T) {
	ctx := freshCtx(t)
	out, e := runToolData(t, NewBashTool(), ctx, map[string]any{"command": "awk 'BEGIN { for(i=0;i<9000;i++) print \"abcdefghijk\" }'"})
	v := decodeProcess(t, out, e)
	mp, _ := ctx.Resources.Processes.Get(v.ID)
	select {
	case <-mp.done:
	case <-time.After(3 * time.Second):
		t.Fatal("command stuck")
	}
	var collected strings.Builder
	offset := 0
	for {
		out, e = runToolData(t, NewProcessTool(), ctx, map[string]any{"id": v.ID, "action": "read", "offset": offset})
		v = decodeProcess(t, out, e)
		collected.WriteString(v.Output)
		if v.Next == offset {
			break
		}
		offset = v.Next
	}
	if collected.Len() != 108000 {
		t.Fatal("lost output", collected.Len())
	}
}
func TestProcessWaitCancellationDoesNotKillProcess(t *testing.T) {
	ctx := freshCtx(t)
	out, e := runToolData(t, NewBashTool(), ctx, map[string]any{"command": "cat", "stdin": "pipe", "background": true})
	v := decodeProcess(t, out, e)
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	copy := *ctx
	copy.Context = cancelCtx
	for _, action := range []string{"read", "wait"} {
		if _, e = runToolData(t, NewProcessTool(), &copy, map[string]any{"id": v.ID, "action": action}); e == nil {
			t.Fatalf("%s ignored cancellation", action)
		}
	}
	if _, e = runToolData(t, NewProcessTool(), ctx, map[string]any{"id": v.ID, "action": "write", "input": "still alive\n", "eof": true}); e != nil {
		t.Fatal(e)
	}
}
func TestBashTTY(t *testing.T) {
	ctx := freshCtx(t)
	out, e := runToolData(t, NewBashTool(), ctx, map[string]any{"command": "test -t 1 && printf tty-ok", "tty": true})
	v := decodeProcess(t, out, e)
	mp, _ := ctx.Resources.Processes.Get(v.ID)
	<-mp.done
	out, e = runToolData(t, NewProcessTool(), ctx, map[string]any{"id": v.ID, "action": "read"})
	v = decodeProcess(t, out, e)
	if !strings.Contains(v.Output, "tty-ok") {
		t.Fatal(v)
	}
}

func TestProcessUTF8OffsetsAndInvalidBytes(t *testing.T) {
	ctx := freshCtx(t)
	out, e := runToolData(t, NewBashTool(), ctx, map[string]any{"command": "printf 'a中文b'"})
	v := decodeProcess(t, out, e)
	mp, _ := ctx.Resources.Processes.Get(v.ID)
	<-mp.done
	var result strings.Builder
	offset := 0
	for i := 0; i < 10; i++ {
		out, e = runToolData(t, NewProcessTool(), ctx, map[string]any{"id": v.ID, "action": "read", "offset": offset, "limit_bytes": 4})
		v = decodeProcess(t, out, e)
		result.WriteString(v.Output)
		if v.Next == offset {
			break
		}
		offset = v.Next
	}
	if result.String() != "a中文b" {
		t.Fatal(result.String())
	}
	out, e = runToolData(t, NewProcessTool(), ctx, map[string]any{"id": v.ID, "action": "read", "offset": 2, "limit_bytes": 4})
	v = decodeProcess(t, out, e)
	if v.Next <= 2 || !strings.Contains(v.Warning, "boundary") {
		t.Fatal(v)
	}
}

func closedProcessDone() chan struct{} { ch := make(chan struct{}); close(ch); return ch }

func TestBashForegroundStreamsWithoutYieldingToModel(t *testing.T) {
	ctx := freshCtx(t)
	progress := make(chan string, 16)
	ctx.ProcessProgress = func(_ protocol.ProcessProgress, s string) { progress <- s }
	type result struct {
		text string
		err  error
	}
	done := make(chan result, 1)
	go func() {
		out, err := runToolData(t, NewBashTool(), ctx, map[string]any{"command": "printf first; sleep 0.8; printf last"})
		done <- result{out, err}
	}()
	select {
	case text := <-progress:
		if !strings.Contains(text, "first") {
			t.Fatal(text)
		}
		select {
		case out := <-done:
			t.Fatalf("first output yielded the tool: %+v", out)
		default:
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no live progress")
	}
	select {
	case out := <-done:
		p := decodeProcess(t, out.text, out.err)
		if !p.Terminal() || p.Output != "firstlast" || p.ExitCode == nil || *p.ExitCode != 0 {
			t.Fatal(p)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("command did not finish")
	}
}

func TestBashForegroundCancellationReclaimsProcess(t *testing.T) {
	ctx := freshCtx(t)
	call, cancel := context.WithCancel(ctx.Context)
	defer cancel()
	ctx.Context = call
	ctx.ProcessProgress = func(protocol.ProcessProgress, string) { cancel() }
	out, err := runToolData(t, NewBashTool(), ctx, map[string]any{"command": "printf started; sleep 30"})
	if err == nil || ctx.Resources.Processes.Count() != 0 {
		t.Fatalf("foreground survived cancellation: %v %s", err, out)
	}
}

func TestBashUndeliverableHandleReclaimsProcess(t *testing.T) {
	ctx := freshCtx(t)
	ctx.OutputLimit = 32
	_, err := runToolData(t, NewBashTool(), ctx, map[string]any{"command": "cat", "stdin": "pipe"})
	if err == nil || !strings.Contains(err.Error(), "stopped and released") || ctx.Resources.Processes.Count() != 0 {
		t.Fatalf("undeliverable process left running: %v", err)
	}
}

func TestBashBackgroundCompletionNotifiesWithoutReads(t *testing.T) {
	ctx := freshCtx(t)
	ctx.ProcessOrigin = "tool:turn-1:step-1:bash"
	completed := make(chan protocol.ProcessState, 4)
	ctx.ProcessEvent = func(e protocol.ProcessEvent) (string, error) {
		if e.Kind == "finished" {
			completed <- e.State
		}
		return "", nil
	}
	out, err := runToolData(t, NewBashTool(), ctx, map[string]any{"command": "cat", "stdin": "pipe"})
	p := decodeProcess(t, out, err)
	if p.Terminal() {
		t.Fatal(p)
	}
	_, err = runToolData(t, NewProcessTool(), ctx, map[string]any{"id": p.ID, "action": "write", "input": "result\n", "eof": true})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case finished := <-completed:
		if finished.ID != p.ID || finished.Origin != ctx.ProcessOrigin || finished.Output != "result\n" || !finished.Terminal() {
			t.Fatal(finished)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no completion without model polling")
	}
}

func TestProcessWaitSettlesAfterDurableCompletion(t *testing.T) {
	ctx := freshCtx(t)
	entered, ack := make(chan struct{}), make(chan struct{})
	ctx.ProcessEvent = func(e protocol.ProcessEvent) (string, error) {
		if e.Kind == "finished" {
			close(entered)
			<-ack
		}
		return "saved-output", nil
	}
	out, err := runToolData(t, NewBashTool(), ctx, map[string]any{"command": "cat", "stdin": "pipe"})
	p := decodeProcess(t, out, err)
	mp, _ := ctx.Resources.Processes.Get(p.ID)
	if err := mp.cmd.CloseInput(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("missing completion")
	}
	done := make(chan Result, 1)
	go func() {
		r, e := NewProcessTool().Execute(ctx, map[string]any{"id": p.ID, "action": "wait"})
		if e != nil {
			t.Error(e)
		}
		done <- r
	}()
	select {
	case <-done:
		t.Fatal("wait returned before owner committed")
	case <-time.After(30 * time.Millisecond):
	}
	close(ack)
	select {
	case r := <-done:
		if r.Process == nil || !r.Process.Terminal() || r.Process.OutputID != "saved-output" || len(r.CompletionIDs) != 1 {
			t.Fatal(r)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("wait did not finish")
	}
}

func TestProcessReadIsImmediateAndRejectsWaitArguments(t *testing.T) {
	ctx := freshCtx(t)
	out, err := runToolData(t, NewBashTool(), ctx, map[string]any{"command": "cat", "stdin": "pipe"})
	p := decodeProcess(t, out, err)
	start := time.Now()
	out, err = runToolData(t, NewProcessTool(), ctx, map[string]any{"id": p.ID, "action": "read"})
	if read := decodeProcess(t, out, err); read.Terminal() || time.Since(start) > 250*time.Millisecond {
		t.Fatal("read waited", read)
	}
	for _, args := range []map[string]any{{"id": p.ID, "action": "read", "wait_ms": 1}, {"id": p.ID, "action": "wait", "offset": 0}, {"id": p.ID, "action": "stop", "input": "x"}} {
		if _, err := NewProcessTool().Execute(ctx, args); err == nil {
			t.Fatal("invalid argument accepted", args)
		}
	}
}

func TestBashFailureKeepsDiagnosticTailInBoundedResult(t *testing.T) {
	ctx := freshCtx(t)
	out, err := runToolData(t, NewBashTool(), ctx, map[string]any{"command": "awk 'BEGIN { for(i=0;i<20000;i++) print \"ordinary progress\"; print \"FINAL FAILURE\"; exit 1 }'"})
	p := decodeProcess(t, out, err)
	if !p.Truncated || p.ExitCode == nil || *p.ExitCode != 1 || !strings.Contains(p.Tail, "FINAL FAILURE") || len(out) > 14000 {
		t.Fatalf("lost bounded failure diagnostic: bytes=%d tail=%q", len(out), p.Tail)
	}
}

func TestCompletionTailLeavesMissingPrefixUnread(t *testing.T) {
	p := &managedProcess{}
	p.identity.ID, p.identity.OutputID = "p.test", "saved-output"
	p.appendOutput([]byte(strings.Repeat("progress\n", 2000) + "final marker"))
	view := p.completion()
	if !view.Truncated || view.Output != "" || !strings.HasSuffix(view.Tail, "final marker") || view.Next != 0 || !strings.Contains(view.Text(), `ReadOutput output_id="saved-output" offset=0`) {
		t.Fatalf("tail skipped missing prefix: %+v", view)
	}
}

func TestProcessPagesUseActualEncodedBudget(t *testing.T) {
	for _, text := range []string{strings.Repeat("ordinary log line\n", 1000), strings.Repeat("\x00<>&\"\\中文\n", 5000)} {
		path := filepath.Join(t.TempDir(), "output.log")
		if err := os.WriteFile(path, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
		mp := &managedProcess{logPath: path, logSize: int64(len(text)), total: int64(len(text)), exited: true, done: closedProcessDone()}
		ctx := freshCtx(t)
		ctx.OutputLimit = 32000
		manager := ctx.Resources.Processes
		id, err := manager.newID()
		if err != nil {
			t.Fatal(err)
		}
		manager.procs[id] = mp
		defer delete(manager.procs, id) // synthetic process has no child to stop
		var recovered strings.Builder
		for offset := 0; offset < len(text); {
			out, err := runToolData(t, NewProcessTool(), ctx, map[string]any{"id": id, "action": "read", "offset": offset, "limit_bytes": 51200})
			page := decodeProcess(t, out, err)
			if len(out) > ctx.OutputLimit || page.Next <= offset {
				t.Fatalf("invalid page size/progress: bytes=%d offset=%d next=%d", len(out), offset, page.Next)
			}
			if page.Truncated && !strings.Contains(page.Text(), fmt.Sprintf("action=read offset=%d", page.Next)) {
				t.Fatal("missing exact continuation", page.Text())
			}
			if len(text) < 20000 && (page.Truncated || page.Output != text) {
				t.Fatal("ordinary output was needlessly truncated")
			}
			recovered.WriteString(page.Output)
			offset = page.Next
		}
		if recovered.String() != text {
			t.Fatal("pagination lost output across escaped/UTF-8 boundaries")
		}
	}
}

func TestProcessLostOutputDoesNotOfferUnavailableContinuation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "output.log")
	if err := os.WriteFile(path, []byte("saved"), 0600); err != nil {
		t.Fatal(err)
	}
	mp := &managedProcess{logPath: path, logSize: 5, total: 15, exited: true, done: closedProcessDone()}
	out, err := mp.view(&Context{}, "p.test", 0, 51200)
	page := decodeProcess(t, out, err)
	if page.Output != "saved" || !page.Truncated || !strings.Contains(page.Warning, "10 bytes were not retained") || strings.Contains(page.Warning, "More retained output") {
		t.Fatalf("lost output presented as another page: %+v", page)
	}
}

func TestRunningProcessDoesNotClaimOutputWasTruncated(t *testing.T) {
	mp := &managedProcess{}
	out, err := mp.view(&Context{Context: context.Background()}, "p.test", 0, 51200)
	page := decodeProcess(t, out, err)
	if page.Status != "running" || page.Truncated {
		t.Fatal("running status is not evidence of omitted output")
	}
}

func TestRegressionProcessSplitUTF8(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "process-*.log")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	p := &managedProcess{log: f, logPath: f.Name(), done: make(chan struct{})}
	b := []byte("中")
	p.appendOutput(b[:1])
	out, err := p.view(&Context{Context: context.Background()}, "p.test", 0, 100)
	first := decodeProcess(t, out, err)
	p.appendOutput(b[1:])
	out, err = p.view(&Context{Context: context.Background()}, "p.test", first.Next, 100)
	next := decodeProcess(t, out, err)
	if first.Output+next.Output != "中" {
		t.Fatalf("split rune corrupted: first=%+v next=%+v", first, next)
	}
}

func TestProcessIncompleteUTF8AtPermanentLogEnd(t *testing.T) {
	for _, capped := range []bool{false, true} {
		t.Run(map[bool]string{false: "exited", true: "capped"}[capped], func(t *testing.T) {
			f, err := os.CreateTemp(t.TempDir(), "process-*.log")
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			p := &managedProcess{log: f, logPath: f.Name(), done: make(chan struct{})}
			offset := 0
			if capped {
				offset = maxProcessLog - 1
				if _, err := f.Seek(int64(offset), 0); err != nil {
					t.Fatal(err)
				}
				p.logSize, p.total = int64(offset), int64(offset)
			}
			p.appendOutput([]byte{0xe4})
			p.exited = !capped
			if p.exited {
				close(p.done)
			}
			out, err := p.view(&Context{Context: context.Background()}, "p.test", offset, 100)
			view := decodeProcess(t, out, err)
			if view.Next != offset+1 || view.Output != "�" {
				t.Fatalf("permanent incomplete byte stalled: %+v", view)
			}
		})
	}
}

func TestForegroundBashPromotesToBackgroundOnSteer(t *testing.T) {
	ctx := freshCtx(t)
	gateFile := filepath.Join(ctx.WorkingDir, "release-steer")
	var mu sync.Mutex
	pending := false
	wake := make(chan struct{})
	var kinds []string
	var promotedState protocol.ProcessState
	ctx.ProcessOrigin = "tool:turn-1:step-1:bash"
	ctx.ProcessEvent = func(ev protocol.ProcessEvent) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		kinds = append(kinds, ev.Kind)
		if ev.Kind == "backgrounded" {
			promotedState = ev.State
		}
		return "", nil
	}
	ctx.SteerWake = func() (bool, <-chan struct{}) {
		mu.Lock()
		defer mu.Unlock()
		return pending, wake
	}
	go func() {
		time.Sleep(100 * time.Millisecond)
		mu.Lock()
		pending = true
		close(wake)
		mu.Unlock()
	}()
	cmd := fmt.Sprintf("printf started && while [ ! -f %q ]; do sleep 0.05; done && printf done", gateFile)
	out, err := runToolData(t, NewBashTool(), ctx, map[string]any{"command": cmd})
	v := decodeProcess(t, out, err)
	if v.Status != "running" || v.ID == "" {
		t.Fatalf("expected running promoted process, got %+v", v)
	}
	if !strings.Contains(v.Warning, "Moved to background") {
		t.Fatalf("expected background promotion warning, got %q", v.Warning)
	}
	mu.Lock()
	gotKinds := append([]string(nil), kinds...)
	gotState := promotedState
	mu.Unlock()
	if !gotState.Background || !gotState.WaitOnTurn {
		t.Fatalf("promoted state missing flags: %+v (events=%v)", gotState, gotKinds)
	}
	mp, err := ctx.Resources.Processes.Get(v.ID)
	if err != nil {
		t.Fatalf("promoted process handle missing: %v", err)
	}
	if err := os.WriteFile(gateFile, []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case <-mp.done:
	case <-time.After(5 * time.Second):
		t.Fatal("promoted background process never exited")
	}
	finalOut, err := runToolData(t, NewProcessTool(), ctx, map[string]any{"id": v.ID, "action": "read"})
	final := decodeProcess(t, finalOut, err)
	if final.Status != "exited" || !strings.Contains(final.Output, "starteddone") {
		t.Fatalf("promoted process did not finish cleanly: %+v", final)
	}
}

func TestProcessWaitYieldsOnSteerWithoutStopping(t *testing.T) {
	ctx := freshCtx(t)
	out, err := runToolData(t, NewBashTool(), ctx, map[string]any{"command": "printf a && sleep 0.5 && printf b", "background": true})
	v := decodeProcess(t, out, err)

	var mu sync.Mutex
	pending := false
	wake := make(chan struct{})
	waitCtx := *ctx
	waitCtx.SteerWake = func() (bool, <-chan struct{}) {
		mu.Lock()
		defer mu.Unlock()
		return pending, wake
	}
	go func() {
		time.Sleep(100 * time.Millisecond)
		mu.Lock()
		pending = true
		close(wake)
		mu.Unlock()
	}()
	waitOut, err := runToolData(t, NewProcessTool(), &waitCtx, map[string]any{"id": v.ID, "action": "wait"})
	yielded := decodeProcess(t, waitOut, err)
	if yielded.Status != "running" || !strings.Contains(yielded.Warning, "Wait yielded") {
		t.Fatalf("expected yielded running wait result, got %+v", yielded)
	}
	mp, err := ctx.Resources.Processes.Get(v.ID)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-mp.done:
	case <-time.After(5 * time.Second):
		t.Fatal("background process stopped or hung after wait yield")
	}
}
