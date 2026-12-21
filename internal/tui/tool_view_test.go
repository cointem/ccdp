package tui

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"ccdp/internal/protocol"
	"github.com/charmbracelet/lipgloss"
)

func agentTaskItem(status string, args map[string]any, output string, children ...protocol.ChildSession) historyCell {
	item := historyCell{kind: "tool", toolName: "SpawnAgent", toolID: "call-1", status: status, toolArgs: args, text: output}
	if len(children) == 1 {
		item.agent = &children[0]
	}
	return item
}

func childSession(title, status string, in, out int, start time.Time, finish time.Time) protocol.ChildSession {
	return protocol.ChildSession{
		SessionID: "child-1", ParentCallID: "call-1", Title: title, Purpose: "task",
		Run: protocol.RunView{
			ID: "run-1", Status: status, WaitPolicy: "notify", StartedAt: start, FinishedAt: finish,
			Usage: protocol.UsageSnapshot{InputTokens: in, OutputTokens: out},
		},
	}
}

func TestSpawnAgentDetailsTrackChildWithoutLegacyWaitPolicy(t *testing.T) {
	for _, tc := range []struct{ status, label string }{
		{"queued", "排队中"},
		{"starting", "准备中"},
		{"running", "running"},
		{"waiting_approval", "needs approval"},
		{"settling", "正在收尾"},
		{"succeeded", "运行结束"},
		{"failed", "error"},
		{"cancelled", "stopped"},
		{"partial", "部分完成"},
		{"interrupted", "已中断"},
		{"unknown", "状态未知"},
	} {
		t.Run(tc.status, func(t *testing.T) {
			start := time.Now().Add(-27 * time.Second)
			child := childSession("rust-list-worker", tc.status, 30000, 8000, start, start.Add(27*time.Second))
			child.Run.WaitPolicy, child.Run.ToolUses = "notify", 7
			child.Run.Error = "child failed to run"
			item := historyCell{
				kind: "tool", toolName: "SpawnAgent", status: "success",
				toolArgs: map[string]any{"task": "create a list", "name": "rust-list-worker"},
				text:     "SPAWN_ACCEPTANCE_JSON", agent: &child,
			}
			collapsed := sanitizeANSI(renderItemWidth(&item, 160))
			if !strings.Contains(collapsed, " · 已派出") || strings.Contains(collapsed, "tokens") || strings.Contains(collapsed, "tool uses") || strings.Contains(collapsed, "27s") {
				t.Fatalf("dispatch record duplicates live progress: %s", collapsed)
			}
			p := toolPresentationFromItem(&item)
			p.Expanded = true
			got := sanitizeANSI(renderToolPresentation(p, 160))
			if !strings.Contains(got, " · "+tc.label) || strings.Contains(got, "Done") {
				t.Fatalf("incorrect child status:\n%s", got)
			}
			if !strings.Contains(got, "7 tool uses · 38k tokens · 27s") {
				t.Fatalf("lost child statistics:\n%s", got)
			}
			if strings.Contains(got, "SPAWN_ACCEPTANCE_JSON") {
				t.Fatalf("acceptance receipt rendered as child answer:\n%s", got)
			}
			if tc.status == "failed" && !strings.Contains(got, child.Run.Error) {
				t.Fatalf("lost child error:\n%s", got)
			}
		})
	}
}

func TestSpawnAgentMarkerBeforeChildUpdate(t *testing.T) {
	for _, tc := range []struct{ status, label string }{
		{"running", "running"},
		{"success", "已派出"},
		{"error", "error"},
		{"denied", "error"},
		{"cancelled", "stopped"},
	} {
		item := historyCell{kind: "tool", toolName: "SpawnAgent", status: tc.status, text: "receipt or error"}
		got := sanitizeANSI(renderItemWidth(&item, 100))
		if !strings.Contains(got, " · "+tc.label) || strings.Contains(got, "Done") {
			t.Fatalf("%s before child update:\n%s", tc.status, got)
		}
		if tc.status == "success" && strings.Contains(got, item.text) {
			t.Fatalf("start receipt rendered as answer:\n%s", got)
		}
	}
}

func TestWaitAgentRunningHiddenByDefault(t *testing.T) {
	item := historyCell{kind: "tool", toolName: "WaitAgent", status: "running", toolArgs: map[string]any{}}
	if got := renderItemWidth(&item, 100); got != "" {
		t.Fatalf("routine wait visible: %s", got)
	}
	p := toolPresentationFromItem(&item)
	p.Expanded = true
	got := sanitizeANSI(renderToolPresentation(p, 100))
	if !strings.Contains(got, " · running") || strings.Contains(got, "已派出") {
		t.Fatalf("wait call misclassified as spawn:\n%s", got)
	}
}

func TestWaitAgentMarkerExplainsReturnWithoutImplyingCompletion(t *testing.T) {
	for _, tc := range []struct{ reason, status, label string }{
		{"collaboration", "", "收到协作消息"},
		{"attention", "", "需要审批"},
		{"user_input", "", "收到用户输入"},
		{"no_pending_work", "", "无待处理子任务"},
	} {
		out, err := json.Marshal(map[string]string{"reason": tc.reason})
		if err != nil {
			t.Fatal(err)
		}
		item := historyCell{kind: "tool", toolName: "WaitAgent", status: "success", text: string(out)}
		p := toolPresentationFromItem(&item)
		p.Expanded = true
		got := sanitizeANSI(renderToolPresentation(p, 150))
		if !strings.Contains(got, tc.label) || strings.Contains(got, "Done") || strings.Contains(got, "session_id") {
			t.Fatalf("misleading %s wait marker:\n%s", tc.reason, got)
		}
	}
	if got := agentWaitSummary(`{"truncated`); got != "本次等待结束" {
		t.Fatalf("invalid/truncated result should not imply completion: %s", got)
	}
}

func TestSpawnCardOmitsReceiptAndResultBodies(t *testing.T) {
	start := time.Now().Add(-63 * time.Second)
	child := childSession("research auth", "succeeded", 40000, 5200, start, start.Add(63*time.Second))
	child.Run.Output = "FULL_CHILD_REPORT"
	item := agentTaskItem("success", nil, "ACCEPTANCE_RECEIPT", child)
	p := toolPresentationFromItem(&item)
	p.Expanded = true
	got := sanitizeANSI(renderToolPresentation(p, 120))
	for _, want := range []string{"✓", "运行结束", "45.2k tokens", "1m 03s"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %s: %s", want, got)
		}
	}
	if strings.Contains(got, child.Run.Output) || strings.Contains(got, item.text) {
		t.Fatal("card duplicated report/receipt")
	}
}

func TestAgentControlToolCollapsesOutput(t *testing.T) {
	item := historyCell{kind: "tool", toolName: "ListAgents", toolID: "call-9", status: "success",
		text: strings.Repeat(`{"agent_id":"x"}`, 80)}
	got := sanitizeANSI(renderItemWidth(&item, 100))
	if strings.Count(got, "agent_id") > 20 || !strings.Contains(got, "…") {
		t.Fatalf("control result not bounded: %s", got)
	}
}

func TestChildSessionForCallIDIsOneToOne(t *testing.T) {
	m := &Model{routing: &sessionRouting{rows: []protocol.ChildSession{
		{SessionID: "a", ParentCallID: "call-1"},
		{SessionID: "b", ParentCallID: "call-2"},
	}}}
	got := m.childSessionForCallID("call-1")
	if got == nil || got.SessionID != "a" {
		t.Fatalf("wrong session: %+v", got)
	}
	if m.childSessionForCallID("") != nil || m.childSessionForCallID("missing") != nil {
		t.Fatal("unknown call resolved")
	}
}

func TestLegacyAgentToolNamesAreNotSpecialCased(t *testing.T) {
	for _, name := range []string{"Task", "Agent", "Subagent"} {
		if isAgentTool(name) {
			t.Fatalf("legacy tool still has a custom renderer: %s", name)
		}
	}
	// No legacy wait_policy can turn an inspection receipt into a live task.
	p := toolPresentation{Name: "ListAgents", Status: "success", Args: map[string]any{"wait_policy": "notify"}, Output: "{}"}
	if got := sanitizeANSI(renderAgentPresentation(p, 100)); strings.Contains(got, "已派出") || strings.Contains(got, "running") {
		t.Fatal(got)
	}
}

func TestInlineFlushRendersAgentMarkerNotRawOutput(t *testing.T) {
	m := inlineTestModel()
	m.width, m.height = 120, 24
	m.routing = &sessionRouting{generation: 7}
	m.inline.forgetAll()
	m.inline.prime(nil)
	m.inline.showBaseline = false
	m.turnDone = false
	start := time.Now().Add(-63 * time.Second)
	child := childSession("research auth", "running", 22000, 8000, start, time.Time{})
	// Spawn's receipt is complete while the child itself is still running.
	item := agentTaskItem("success", nil, "receipt", child)
	item.messageID = "spawn-item"
	m.items = []historyCell{item}
	cmd := planTestHistory(m)
	if cmd == nil {
		t.Fatal("dispatch receipt held back by running child")
	}
	printed, ok := cmd().(inlinePrintMsg)
	if !ok {
		t.Fatal("missing print message")
	}
	text := sanitizeANSI(printed.text)
	if !strings.Contains(text, "已派出") || strings.Contains(text, "receipt") || strings.Contains(text, "tokens") {
		t.Fatal(text)
	}
	child.Run.Status, child.Run.FinishedAt = "succeeded", start.Add(63*time.Second)
	done := agentTaskItem("success", nil, "RAW_RECEIPT", child)
	done.messageID = "spawn-item"
	m.items, m.turnDone = []historyCell{done}, true
	if planTestHistory(m) != nil {
		t.Fatal("child completion printed dispatch record twice")
	}
}

func TestApplyChildUpdateKeepsDispatchStableAndRefreshesDetails(t *testing.T) {
	m := inlineTestModel()
	m.width, m.height, m.sessionID = 120, 24, "root"
	m.routing = &sessionRouting{rootID: "root"}
	item := agentTaskItem("success", map[string]any{"task": "research auth"}, "receipt")
	item.messageID = "spawn-item"
	m.items = []historyCell{item}
	start := time.Now().Add(-30 * time.Second)
	m.applyChildUpdate(childSession("research auth", "running", 22000, 8000, start, time.Time{}))
	before := sanitizeANSI(renderItemWidth(&m.items[0], 120))
	if got := sanitizeANSI(m.detailContent(&m.items[0])); !strings.Contains(got, "30k tokens") || !strings.Contains(got, "running") {
		t.Fatal(got)
	}
	m.applyChildUpdate(childSession("research auth", "succeeded", 40000, 5200, start, start.Add(30*time.Second)))
	if len(m.routing.rows) != 1 {
		t.Fatal("duplicate child card")
	}
	if after := sanitizeANSI(renderItemWidth(&m.items[0], 120)); before != after {
		t.Fatalf("child update changed dispatch record: %q -> %q", before, after)
	}
	if got := sanitizeANSI(m.detailContent(&m.items[0])); !strings.Contains(got, "45.2k tokens") || !strings.Contains(got, "运行结束") {
		t.Fatal(got)
	}
}

func TestCodeModeParentDetailsIncludeChildren(t *testing.T) {
	parent := historyCell{kind: "tool", toolID: "cell", toolName: "RunCode", turnID: "turn-1", status: "success", toolArgs: map[string]any{"description": "Summarize files"}}
	child := historyCell{kind: "tool", toolID: "read", parentCallID: "cell", childIndex: 1, toolName: "Read", turnID: protocol.TurnID("turn-1"), status: "success", text: "child-output", toolArgs: map[string]any{"file_path": "a.txt"}}
	m := &Model{}
	m.width = 100
	m.items = []historyCell{parent, child}
	text := stripANSI(m.detailContent(&m.items[0]))
	if !strings.Contains(text, "Summarize files") || !strings.Contains(text, "child-output") || !strings.Contains(text, "↳ 1") {
		t.Fatal(text)
	}
	other := child
	other.turnID = "turn-2"
	other.text = "unrelated"
	m.items = append(m.items, other)
	if strings.Contains(stripANSI(m.detailContent(&m.items[0])), "unrelated") {
		t.Fatal("parent matched reused call ID from another turn")
	}
}

func TestCodexExplorationScrollbackUsesWorkspacePaths(t *testing.T) {
	m := inlineTestModel()
	m.width, m.height = 80, 24
	m.routing = &sessionRouting{generation: 7}
	m.inline.forgetAll()
	m.inline.prime(nil)
	m.inline.showBaseline = false
	m.inlineMode = true
	m.workspace = "/workspace/project"
	m.turnDone = true
	m.items = []historyCell{
		{kind: "tool", messageID: "read-a", toolID: "read-a", toolName: "Read", status: "success", toolArgs: map[string]any{"file_path": "/workspace/project/a.go"}},
		{kind: "tool", messageID: "read-b", toolID: "read-b", toolName: "Read", status: "success", toolArgs: map[string]any{"file_path": "/workspace/project/b.go"}},
	}
	cmd := planTestHistory(m)
	if cmd == nil {
		t.Fatal("missing scrollback output")
	}
	msg, ok := cmd().(inlinePrintMsg)
	if !ok {
		t.Fatal("missing inline print")
	}
	text := sanitizeANSI(msg.text)
	if strings.Count(text, "Explored") != 1 || !strings.Contains(text, "Read a.go") || !strings.Contains(text, "Read b.go") || strings.Contains(text, "/workspace/") {
		t.Fatalf("invalid group: %s", text)
	}
	if m.items[0].toolArgs["file_path"] != "/workspace/project/a.go" {
		t.Fatal("render mutated arguments")
	}
}

func TestCodexCommandPreviewRetainsOutcome(t *testing.T) {
	p := toolPresentation{Name: "Bash", Status: "success", Args: map[string]any{"command": "test"}, Output: "first\nsecond\nthird\nfourth\nfifth\nsixth\nlast"}
	out := sanitizeANSI(renderToolPresentation(p, 80))
	for _, want := range []string{"Ran test", "first", "second", "+3 lines", "sixth", "last"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %s: %s", want, out)
		}
	}
	if strings.Contains(out, "third") || lipgloss.Height(out) != 6 {
		t.Fatalf("bad preview: %s", out)
	}
	p.Status = "running"
	p.Output = ""
	out = sanitizeANSI(renderToolPresentation(p, 80))
	if strings.Contains(out, "no output") || strings.Contains(out, "running") {
		t.Fatalf("premature completion: %s", out)
	}
}

func TestCodexFilePreviewRequiresConfirmedSuccess(t *testing.T) {
	p := toolPresentation{Name: "Edit", Status: "success", Args: map[string]any{"file_path": "main.go", "old_string": "old", "new_string": "new"}}
	out := sanitizeANSI(renderToolPresentation(p, 80))
	if !strings.Contains(out, "- old") || !strings.Contains(out, "+ new") {
		t.Fatalf("missing replacement: %s", out)
	}
	p.Status = "error"
	p.Output = "permission denied"
	out = sanitizeANSI(renderToolPresentation(p, 80))
	if strings.Contains(out, "+ new") || !strings.Contains(out, "permission denied") {
		t.Fatalf("failed edit shown as applied: %s", out)
	}
	p = toolPresentation{Name: "Write", Status: "success", Args: map[string]any{"content": "  preserved indent\n"}}
	out = sanitizeANSI(renderFileChangePreview(p, 80))
	if !strings.Contains(out, "  preserved indent") || strings.Contains(out, "+ ") {
		t.Fatalf("write without original must show contents, not invented diff: %q", out)
	}
}

func TestCodexCellsRespectNarrowWidth(t *testing.T) {
	for _, width := range []int{16, 40, 80} {
		for _, out := range []string{renderUserCell(strings.Repeat("中文输入", 8), width), renderAssistantCell("A paragraph with enough words to wrap onto another line.", width)} {
			for _, line := range strings.Split(out, "\n") {
				if lipgloss.Width(line) > width {
					t.Fatalf("width %d exceeded by %q", width, line)
				}
			}
		}
	}
}

func TestProcessStateControlsCommandPresentation(t *testing.T) {
	p := toolPresentation{Name: "Bash", Status: "success", Args: map[string]any{"command": "go test ./..."}, Process: &protocol.ProcessState{ProcessOutput: protocol.ProcessOutput{ID: "p.test", Status: "running"}, ProcessInfo: protocol.ProcessInfo{Background: true}, Revision: 1}}
	got := sanitizeANSI(renderToolPresentation(p, 100))
	if !strings.Contains(got, "Background") || strings.Contains(got, "Ran") {
		t.Fatal(got)
	}
	code := 1
	p.Process.Status, p.Process.ExitCode = "exited", &code
	p.Output, p.Process.Output = "Running; process_id=p.test", "compiler error"
	got = sanitizeANSI(renderToolPresentation(p, 100))
	if !strings.Contains(got, "compiler error") || !strings.Contains(got, "go test") || strings.Contains(got, "Running;") {
		t.Fatal(got)
	}
}

func TestProcessObservationsCollapseButInputAndFailureRemainVisible(t *testing.T) {
	p := toolPresentation{Name: "Process", Status: "success", Args: map[string]any{"action": "read"}, ProcessMerged: true, Process: &protocol.ProcessState{ProcessOutput: protocol.ProcessOutput{ID: "p.test", Status: "running"}, ProcessInfo: protocol.ProcessInfo{Command: "go test ./..."}, Revision: 1}}
	if got := renderToolPresentation(p, 100); got != "" {
		t.Fatal(got)
	}
	p.Expanded = true
	if got := renderToolPresentation(p, 100); got == "" {
		t.Fatal("audit details hidden")
	}
	p.Expanded = false
	p.Args["action"] = "write"
	if got := sanitizeANSI(renderToolPresentation(p, 100)); !strings.Contains(got, "Sent input to") {
		t.Fatal(got)
	}
	p.Args["action"], p.Status = "read", "error"
	p.Output = "Process failed: observation cancelled"
	if got := sanitizeANSI(renderToolPresentation(p, 100)); !strings.Contains(got, "observation cancelled") {
		t.Fatal("failure hidden")
	}
}

func TestProcessMetadataChangesInvalidateCellCache(t *testing.T) {
	store := CellStore{confirmedItems: []historyCell{{kind: "tool", messageID: "bash", toolName: "Bash", status: "success", process: &protocol.ProcessState{ProcessOutput: protocol.ProcessOutput{ID: "p.test", Status: "running"}, Revision: 1}}}}
	store.compose()
	first := store.items[0].revision
	store.confirmedItems[0].process = &protocol.ProcessState{ProcessOutput: protocol.ProcessOutput{ID: "p.test", Status: "exited"}, Revision: 2}
	store.compose()
	if store.items[0].revision == first {
		t.Fatal("completed command retained stale running render")
	}
}

func TestReadSummaryIncludesRangeUnits(t *testing.T) {
	for _, unit := range []string{"lines", "bytes"} {
		out := toolArgumentSummary("Read", map[string]any{"file_path": "runtime.go", "offset": float64(1500), "limit": float64(40), "unit": unit}, "")
		if !strings.Contains(out, unit+" offset=1500 limit=40") {
			t.Fatalf("range missing: %s", out)
		}
	}
}

func TestThinkingRenderingAndToggle(t *testing.T) {
	m := NewWithClient(nil, "/test", false)
	t.Cleanup(m.watchCancel)

	item := historyCell{
		kind:   "thinking",
		text:   "Step 1: analyze requirement\nStep 2: plan changes\nStep 3: write code",
		status: "success",
		toolID: "thought-1",
	}

	// Collapsed by default
	collapsed := m.renderLogItem(&item, 80)
	cleanCollapsed := sanitizeANSI(collapsed)
	if !strings.Contains(cleanCollapsed, "Thought") {
		t.Fatalf("collapsed thinking mismatch: %q", cleanCollapsed)
	}
	if strings.Contains(cleanCollapsed, "Step 1") || strings.Contains(cleanCollapsed, "Step 2") {
		t.Fatalf("collapsed thinking should not show Step 2: %q", cleanCollapsed)
	}

	// Expand
	m.width, m.height = 80, 24
	m.items = []historyCell{item}
	m.toggleToolExpanded("thought-1")
	expanded := m.renderDetailPopover()
	cleanExpanded := sanitizeANSI(expanded)
	if !strings.Contains(cleanExpanded, "[click to collapse]") {
		t.Fatalf("expanded thinking missing collapse hint: %q", cleanExpanded)
	}
	if !strings.Contains(cleanExpanded, "Step 1: analyze requirement") ||
		!strings.Contains(cleanExpanded, "Step 2: plan changes") ||
		!strings.Contains(cleanExpanded, "Step 3: write code") {
		t.Fatalf("expanded thinking missing steps:\n%s", cleanExpanded)
	}

	// Toggle back to collapsed
	m.toggleToolExpanded("thought-1")
	recollapsed := m.renderLogItem(&item, 80)
	cleanRecollapsed := sanitizeANSI(recollapsed)
	if strings.Contains(cleanRecollapsed, "Step 2") {
		t.Fatalf("recollapsed thinking should not show Step 2: %q", cleanRecollapsed)
	}
}

func TestThinkingInReader(t *testing.T) {
	entry := readerEntry{
		Kind: "thinking",
		Text: "First line of thought\nSecond line of thought",
	}
	r := &readerState{rawMode: false}
	lines := r.entryLines(entry, 80)
	full := strings.Join(lines, "\n")
	clean := sanitizeANSI(full)

	if !strings.Contains(clean, "Thought Process:") || !strings.Contains(clean, "First line of thought") || !strings.Contains(clean, "Second line of thought") {
		t.Fatalf("reader thinking view missing expected content:\n%s", clean)
	}
}

func TestReasoningStreamsInlineThenCollapses(t *testing.T) {
	m := astraModel(t, 80, 24)
	item := historyCell{kind: "thinking", toolID: "live", status: "streaming", text: "first fragment"}
	for _, render := range []func(*historyCell, int) string{m.renderLogItem, renderItemWidth} {
		if got := stripANSI(render(&item, 40)); !strings.Contains(got, "first fragment") {
			t.Fatalf("live reasoning hidden: %s", got)
		}
		item.text += "\nsecond fragment"
		if got := stripANSI(render(&item, 40)); !strings.Contains(got, "second fragment") {
			t.Fatalf("increment missing: %s", got)
		}
		item.status = "completed"
		if got := stripANSI(render(&item, 40)); strings.Contains(got, "fragment") || !strings.Contains(got, "Thought") {
			t.Fatalf("completed reasoning did not collapse: %s", got)
		}
		item.status = "streaming"
	}
	item.status = "completed"
	m.items = []historyCell{item}
	m.layout()
	m.toggleToolExpanded("live")
	if !strings.Contains(m.renderDetailPopover(), "second fragment") {
		t.Fatal("collapse lost reasoning contents")
	}
}

func TestRegressionRollingWindowKeepsNewText(t *testing.T) {
	ledger := historyLedger{}
	ledger.prime(nil)
	render := func(c *historyCell, _ int) string { return c.text }
	old := strings.Repeat("old text\n\n", 26000)
	item := protocol.TranscriptItem{ID: "stream", Kind: "assistant", Status: "streaming", Text: old}
	first := projectTranscriptCell(item)
	_ = ledger.plan([]historyCell{first}, 80, false, render, "")
	added := "IMPORTANT_NEW_LINE\n\n" + strings.Repeat("new text\n\n", 1000)
	item.Text = old[len(added):] + added
	item.TextOffset = int64(len(added))
	second := projectTranscriptCell(item)
	emitted := ledger.plan([]historyCell{second}, 80, false, render, "")
	item.Status = "completed"
	emitted += ledger.plan([]historyCell{projectTranscriptCell(item)}, 80, true, render, "")
	if !strings.Contains(emitted, "IMPORTANT_NEW_LINE") {
		t.Fatalf("new output lost after window shifted; emitted=%q", emitted)
	}
}

func TestStreamWindowReconcilesAbsoluteCursorToFullMessage(t *testing.T) {
	ledger := historyLedger{}
	old := historyCell{messageID: "live", kind: "assistant", text: "6789abc", textOffset: 6}
	full := historyCell{messageID: "durable", kind: "assistant", text: "0123456789abcdef"}
	ledger.ensure()
	ledger.offsets[itemIdentity(old, 0)] = 11
	ledger.reconcile(old, full)
	if got := ledger.offsets[itemIdentity(full, 0)]; got != 11 {
		t.Fatalf("cursor lost on durable identity: %d", got)
	}
	shifted := historyCell{messageID: "shifted", kind: "assistant", text: "cdef", textOffset: 12}
	ledger.reconcile(old, shifted)
	if got := ledger.offsets[itemIdentity(shifted, 0)]; got != 11 {
		t.Fatalf("cursor lost when window passed emitted prefix: %d", got)
	}
}
