package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ccdp/internal/fsops"
	"ccdp/internal/hooks"
	"ccdp/internal/llm"
	"ccdp/internal/mcp"
	"ccdp/internal/messages"
	"ccdp/internal/permissions"
	"ccdp/internal/protocol"
	"ccdp/internal/tooling"
	"ccdp/internal/tools"
)

func TestNetworkReadScheduling(t *testing.T) {
	a := capabilityTestAgent(t)
	a.ensureRun()
	j := toolJournalContextForStep(testToolStep(t, a))
	for _, name := range []string{"WebFetch", mcp.ExaToolName(), "Edit", "Bash", "mcp__other__web_search_advanced_exa"} {
		want := name == "WebFetch" || name == mcp.ExaToolName()
		if a.toolCallIsReadOnly(j, messages.ToolCall{Name: name}) != want {
			t.Errorf("wrong scheduling for %s", name)
		}
	}
	// Rendezvous at the real admission boundary, denying both before any I/O.
	syncDir := t.TempDir()
	arrivedFile := filepath.Join(syncDir, "arrived")
	releaseFile := filepath.Join(syncDir, "release")
	a.services.hooks.Update(hooks.Config{hooks.EventPreToolUse: []hooks.HookSpec{{
		Command: fmt.Sprintf(`printf 'x\n' >> %q; while [ ! -f %q ]; do sleep 0.01; done; echo "offline test" >&2; exit 2`, arrivedFile, releaseFile),
	}}})
	calls := []messages.ToolCall{
		{ID: "fetch", Name: "WebFetch", Arguments: map[string]any{"url": "https://example.invalid/"}},
		{ID: "search", Name: mcp.ExaToolName(), Arguments: map[string]any{"query": "test"}},
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = a.dispatchToolsForContext(calls, j)
	}()
	defer func() {
		_ = os.WriteFile(releaseFile, []byte("go"), 0600)
		<-done
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		data, _ := os.ReadFile(arrivedFile)
		if strings.Count(string(data), "x\n") >= len(calls) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("network tools did not overlap")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestEarlyReadDelivery(t *testing.T) {
	a := capabilityTestAgent(t)
	a.ensureRun()
	step := testToolStep(t, a)
	path := filepath.Join(step.cfg.Workspace, "early.txt")
	write := func(text string) {
		if err := os.WriteFile(path, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("original")
	var batch earlyReads
	defer batch.discard()
	call := llm.ToolCall{ID: "first", Function: llm.Function{Name: "Read", Arguments: `{"file_path":"early.txt"}`}}
	res := llm.StreamResult{ToolCalls: []llm.ToolCall{call}}
	calls, err := tooling.DecodeCalls(res.ToolCalls)
	if err != nil {
		t.Fatal(err)
	}
	run := func() *earlyRead {
		batch.observe(t.Context(), a, step)(call)
		if len(batch.items) != 1 {
			t.Fatal("no read scheduled")
		}
		item := batch.items[0]
		<-item.done
		if !item.ok || !strings.Contains(item.result.Text, "original") {
			t.Fatalf("read failed: %+v", item)
		}
		if _, err := a.services.resources.Files.ObservedVersion(item.path); err == nil {
			t.Fatal("uncommitted read visible")
		}
		return item
	}
	run()
	j := toolJournalContextForStep(step)
	j.reads = batch.confirmed(res)
	ctx := a.services.resources.Context(t.Context(), step.cfg.Workspace, step.policy)
	ctx.Args = calls[0].Arguments
	write("updated file")
	if _, ok := a.reuseRead(j, ctx); ok {
		t.Fatal("stale read reused")
	}
	write("original")
	item := run()
	item.result.Text = "1\tfrom prefetch"
	j.reads = batch.confirmed(res)
	result := a.executeToolResultWithJournal(calls[0], j)
	if result.IsError || !strings.Contains(result.Output, "from prefetch") || result.ObserveOutput == nil {
		t.Fatalf("cache miss: %+v", result)
	}
	result.ObserveOutput(result.Output)
	if got, err := a.services.resources.Files.ObservedVersion(item.path); err != nil || got != item.version {
		t.Fatalf("delivery: %v %v", got, err)
	}
}

func TestEarlyReadBarriersAndDiscard(t *testing.T) {
	a := capabilityTestAgent(t)
	a.ensureRun()
	step := testToolStep(t, a)
	step.cfg.MaxParallelTools = 2
	var batch earlyReads
	defer batch.discard()
	ls := llm.ToolCall{ID: "ls", Function: llm.Function{Name: "LS", Arguments: "{}"}}
	for _, name := range []string{"Edit", "Bash", "WebFetch", mcp.ExaToolName(), "RunCode"} {
		emit := batch.observe(t.Context(), a, step)
		emit(llm.ToolCall{ID: "other", Function: llm.Function{Name: name, Arguments: "{}"}})
		emit(ls)
		if len(batch.items) != 0 {
			t.Fatalf("crossed %s", name)
		}
	}
	emit := batch.observe(t.Context(), a, step)
	emit(ls)
	emit(llm.ToolCall{ID: "glob", Function: llm.Function{Name: "Glob", Arguments: `{"pattern":"*"}`}})
	emit(llm.ToolCall{ID: "extra", Function: ls.Function})
	if len(batch.items) != 2 {
		t.Fatalf("pool size %d", len(batch.items))
	}
	for _, r := range batch.items {
		<-r.done
		if !r.ok {
			t.Errorf("failed %s", r.call.Function.Name)
		}
	}
	if batch.confirmed(llm.StreamResult{FinishReason: "length", ToolCalls: []llm.ToolCall{ls}}) != nil {
		t.Fatal("kept truncated batch")
	}
	batch.observe(t.Context(), a, step)(ls)
	if batch.confirmed(llm.StreamResult{ToolCalls: []llm.ToolCall{{ID: "different", Function: ls.Function}}}) != nil {
		t.Fatal("kept mismatched batch")
	}
	ctx, cancel := context.WithCancel(t.Context())
	emit = batch.observe(ctx, a, step)
	cancel()
	emit(ls)
	if len(batch.items) != 0 {
		t.Fatal("scheduled after cancellation")
	}
	rg := llm.ToolCall{ID: "rg", Function: llm.Function{Name: "Rg", Arguments: `{"pattern":"needle"}`}}
	batch.observe(t.Context(), a, step)(rg)
	<-batch.items[0].done
	if !batch.items[0].ok {
		t.Fatal("Rg not prefetched")
	}
	a.services.hooks.Update(hooks.Config{hooks.EventPreToolUse: []hooks.HookSpec{{
		Command: `echo "deny" >&2; exit 2`,
	}}})
	batch.observe(t.Context(), a, step)(ls)
	<-batch.items[0].done
	if batch.items[0].ok {
		t.Fatal("bypassed hook")
	}
	a.services.hooks.Update(hooks.Config{})
	a.services.perms.SetPolicy(permissions.Policy{AlwaysDeny: []string{"LS"}})
	batch.observe(t.Context(), a, step)(ls)
	<-batch.items[0].done
	if batch.items[0].ok {
		t.Fatal("bypassed denial")
	}
}

func TestEarlyReadEmitsToolStartedBeforePrefetchCompletes(t *testing.T) {
	a := capabilityTestAgent(t)
	a.ensureRun()
	step := testToolStep(t, a)
	path := filepath.Join(step.cfg.Workspace, "slow.txt")
	if err := os.WriteFile(path, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	sub, err := a.Watch(context.Background(), protocol.Cursor{})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()

	done := make(chan struct{})
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	readTool, _ := step.toolLease.Get("Read")
	tc := messages.ToolCall{ID: "read-1", Name: "Read", Arguments: map[string]any{"file_path": "slow.txt"}}
	_, _, ver, err := a.toolCapabilityPolicy(tc, readTool)
	if err != nil {
		t.Fatal(err)
	}
	j := toolJournalContextForStep(step)
	j.reads = []*earlyRead{{
		call:    llm.ToolCall{ID: "read-1", Function: llm.Function{Name: "Read", Arguments: `{"file_path":"slow.txt"}`}},
		done:    done,
		policy:  ver,
		path:    path,
		version: fsops.FromInfo(info),
		result:  tools.Result{Text: "1\thello"},
		ok:      true,
	}}
	calls := []messages.ToolCall{tc}
	finished := make(chan error, 1)
	go func() {
		_, err := a.dispatchToolsForContext(calls, j)
		finished <- err
	}()

	// EventToolStarted must arrive while the prefetched read is still in flight.
	deadline := time.After(3 * time.Second)
	for {
		select {
		case u := <-sub.Updates():
			if u.Type == protocol.UpdateStream && u.Event != nil && u.Event.Kind == protocol.EventToolStarted && u.Event.Tool != nil && u.Event.Tool.ID == "read-1" {
				goto started
			}
		case <-deadline:
			close(done)
			t.Fatal("EventToolStarted was blocked until earlyRead finished")
		}
	}
started:
	close(done)
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
}
