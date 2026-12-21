package tui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"ccdp/internal/protocol"
	"github.com/charmbracelet/bubbles/spinner"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

type testSessionDirectory struct {
	clients  map[protocol.SessionID]*recordingClient
	rows     []protocol.ChildSession
	controls []protocol.AgentControl
}

func (d *testSessionDirectory) ListChildren(context.Context) ([]protocol.ChildSession, error) {
	return d.rows, nil
}
func (d *testSessionDirectory) OpenReader(_ context.Context, id protocol.SessionID) (protocol.SessionClient, error) {
	if c := d.clients[id]; c != nil {
		return c, nil
	}
	return nil, errors.New("missing session")
}
func (*testSessionDirectory) ReadTranscript(context.Context, protocol.SessionID, uint64, int) (protocol.TranscriptPage, error) {
	return protocol.TranscriptPage{}, nil
}
func (*testSessionDirectory) ReadOutput(context.Context, protocol.SessionID, string, int64, int) (protocol.OutputPage, error) {
	return protocol.OutputPage{Text: "saved output"}, nil
}
func (d *testSessionDirectory) Control(_ context.Context, c protocol.AgentControl) (protocol.RunView, error) {
	d.controls = append(d.controls, c)
	return protocol.RunView{}, nil
}

func routingTestModel() (Model, *testSessionDirectory) {
	root := &recordingClient{snapshot: protocolSnapshot("root")}
	child := &recordingClient{snapshot: protocolSnapshot("child")}
	child.snapshot.RunID = "run-child"
	d := &testSessionDirectory{clients: map[protocol.SessionID]*recordingClient{"root": root, "child": child}, rows: []protocol.ChildSession{{SessionID: "child", ParentSessionID: "root", Run: protocol.RunView{ID: "run-child", Status: "running"}}}}
	m := NewWithClient(root, "workspace", false)
	m.applySnapshot(root.snapshot)
	m.installSessionRouting(d)
	m.routing.rows = d.rows
	m.width, m.height = 100, 30
	m.layout()
	return m, d
}

func switchRoutingTest(t *testing.T, m Model, id string) Model {
	t.Helper()
	cmd := m.openAgentView(id)
	if cmd == nil {
		t.Fatal("no open command")
	}
	next, _ := m.Update(cmd())
	m = modelValue(t, next)
	if !m.routing.switching {
		t.Fatal("missing terminal barrier")
	}
	next, _ = m.Update(agentViewResetMsg{generation: m.routing.generation})
	return modelValue(t, next)
}

func TestAgentNavigationPreservesDraftsAndDoesNotSubmitControl(t *testing.T) {
	m, d := routingTestModel()
	m.textarea.SetValue("main draft")
	m = switchRoutingTest(t, m, "child")
	if m.sessionID != "child" {
		t.Fatal("wrong target")
	}
	m.textarea.SetValue("child draft")
	m = switchRoutingTest(t, m, "root")
	if m.textarea.Value() != "main draft" {
		t.Fatal("root draft lost")
	}
	m = switchRoutingTest(t, m, "child")
	if m.textarea.Value() != "child draft" {
		t.Fatal("child draft lost")
	}
	if len(d.controls) != 0 || d.clients["root"].submitCount() != 0 || d.clients["child"].submitCount() != 0 {
		t.Fatal("navigation changed execution")
	}
}

func TestAgentPrintBarrierJoinsOldPrintAndRejectsStaleOutput(t *testing.T) {
	m, _ := routingTestModel()
	old := m.routing.generation
	m.routing.printing = true
	m.delivery.pending = &historyCommit{id: 1, generation: old, next: m.inline.clone()}
	cmd := m.openAgentView("child")
	next, _ := m.Update(cmd())
	m = modelValue(t, next)
	if m.sessionID != "root" || m.routing.pending == nil {
		t.Fatal("switch crossed outstanding print")
	}
	next, _ = m.Update(inlinePrintedMsg{generation: old, batch: 1})
	m = modelValue(t, next)
	if m.sessionID != "child" || !m.routing.switching {
		t.Fatal("switch not released by print acknowledgement")
	}
	next, _ = m.Update(inlinePrintMsg{generation: old, text: "OLD ROOT OUTPUT"})
	m = modelValue(t, next)
	if len(m.routing.printQueue) != 0 {
		t.Fatal("stale text entered child terminal")
	}
}

func TestAgentLateFailedReceiptReturnsDraftToOriginalView(t *testing.T) {
	m, _ := routingTestModel()
	m.registerOperation(protocol.NewSubmitInput("pending", protocol.SessionID(m.sessionID), "pending", "must not disappear", protocol.InputSteer), "message submitted")
	m = switchRoutingTest(t, m, "child")
	next, _ := m.Update(commandErrorMsg{commandID: "pending", sessionID: "root", err: errors.New("transport failed")})
	m = modelValue(t, next)
	if m.textarea.Value() != "" {
		t.Fatal("root failure polluted child composer")
	}
	m = switchRoutingTest(t, m, "root")
	if m.textarea.Value() != "must not disappear" || m.pendingSubmissionCount() != 0 {
		t.Fatal("failed original intent lost")
	}
	if op, ok := m.operation("pending"); !ok || op.Active() || op.State != OperationFailed {
		t.Fatal("late transport failure did not settle the original operation")
	}
}

func TestAgentSubmissionPinsViewedRun(t *testing.T) {
	m, d := routingTestModel()
	m = switchRoutingTest(t, m, "child")
	cmd := m.submitCommand(protocol.NewSubmitInput("command", "child", "input", "hello", protocol.InputFollowup), "send")
	_ = cmd()
	d.clients["child"].mu.Lock()
	sent := d.clients["child"].submits[0]
	d.clients["child"].mu.Unlock()
	if sent.SessionID != "child" || sent.ExpectedRunID != "run-child" || sent.Input.ID != "input" {
		t.Fatalf("identity lost: %+v", sent)
	}
}

func TestAgentCatalogRefreshDoesNotCreateMorePollingLoops(t *testing.T) {
	m, d := routingTestModel()
	for i := 0; i < 10; i++ {
		next, cmd := m.Update(agentCatalogMsg{directory: d, rows: d.rows})
		m = modelValue(t, next)
		if cmd != nil {
			t.Fatal("catalog result started an extra polling loop")
		}
	}
}

func TestAgentMidStreamSnapshotAndDeltaShareOneItem(t *testing.T) {
	m, _ := routingTestModel()
	item := protocol.TranscriptItem{ID: "stream:1:1", Kind: "assistant", Text: "prefix", Status: "streaming"}
	view := protocolSnapshot("root")
	view.Busy = true
	view.Transcript = []protocol.TranscriptItem{item}
	m.applySnapshot(view)
	item.Text = "prefix tail"
	m.handleProtocolEvent(protocol.EventView{SessionID: "root", Kind: protocol.EventStream, Text: " tail", Transcript: &item})
	if len(m.confirmedItems) != 1 || m.confirmedItems[0].text != "prefix tail" || !m.streaming {
		t.Fatalf("stream duplicated after attach: %+v", m.confirmedItems)
	}
	view.Transcript = []protocol.TranscriptItem{{ID: "committed", Kind: "assistant", Text: "prefix tail", Status: "completed"}}
	m.applySnapshot(view)
	if len(m.confirmedItems) != 1 || m.confirmedItems[0].messageID != "committed" || m.streaming {
		t.Fatal("final snapshot did not replace live item")
	}
}

func TestAgentToolSnapshotAndEventDoNotDuplicate(t *testing.T) {
	m, _ := routingTestModel()
	item := protocol.TranscriptItem{ID: "tool:1:read", Kind: "tool", CallID: "read", Tool: "Read", Status: "running"}
	m.applyTranscript([]protocol.TranscriptItem{item})
	m.handleProtocolEvent(protocol.EventView{SessionID: "root", Kind: protocol.EventToolStarted, Transcript: &item})
	item.Text, item.Status = "file contents", "success"
	m.handleProtocolEvent(protocol.EventView{SessionID: "root", Kind: protocol.EventToolResult, Transcript: &item})
	if len(m.confirmedItems) != 1 || m.confirmedItems[0].status != "success" {
		t.Fatalf("tool event duplicated: %+v", m.confirmedItems)
	}
}

func TestAgentCommittedStreamKeepsPrintAcknowledgement(t *testing.T) {
	m, _ := routingTestModel()
	live := historyCell{kind: "assistant", messageID: "stream:1:1", text: "already shown"}
	m.confirmedItems = []historyCell{live}
	m.inline.mark(live, 0)
	view := protocolSnapshot("root", protocol.MessageView{ID: "committed", Role: "assistant", Content: live.text})
	view.Transcript = []protocol.TranscriptItem{{ID: "committed", PreviousID: live.messageID, Kind: "assistant", Text: live.text, Status: "completed"}}
	m.applySnapshot(view)
	if !m.inline.seen(m.confirmedItems[0], 0) {
		t.Fatal("committed identity would print the same stream twice")
	}
}

// multiAgentModel builds a root with three children whose directory rows are
// deliberately shuffled, so spawn order must come from CreatedAt, not row order.
func multiAgentModel() (Model, *testSessionDirectory) {
	base := time.Now()
	ids := []protocol.SessionID{"a", "b", "c"}
	clients := map[protocol.SessionID]*recordingClient{}
	rows := []protocol.ChildSession{}
	root := &recordingClient{snapshot: protocolSnapshot("root")}
	clients["root"] = root
	for i, id := range ids {
		c := &recordingClient{snapshot: protocolSnapshot(string(id))}
		c.snapshot.RunID = protocol.RunID("run-" + string(id))
		clients[id] = c
		rows = append(rows, protocol.ChildSession{
			SessionID: id, ParentSessionID: "root", Title: "agent " + string(id),
			CreatedAt: base.Add(time.Duration(i) * time.Second),
			Run:       protocol.RunView{ID: protocol.RunID("run-" + string(id)), Status: "running"},
		})
	}
	// Shuffle so the row order disagrees with spawn order.
	rows = []protocol.ChildSession{rows[2], rows[0], rows[1]}
	d := &testSessionDirectory{clients: clients, rows: rows}
	m := NewWithClient(root, "workspace", false)
	m.applySnapshot(root.snapshot)
	m.installSessionRouting(d)
	m.routing.rows = d.rows
	m.width, m.height = 100, 30
	m.layout()
	return m, d
}

func cycleRouting(t *testing.T, m Model, delta int) Model {
	t.Helper()
	cmd := m.cycleAgent(delta)
	if cmd == nil {
		t.Fatal("cycleAgent returned no command")
	}
	next, _ := m.Update(cmd())
	m = modelValue(t, next)
	if !m.routing.switching {
		t.Fatal("missing terminal barrier")
	}
	next, _ = m.Update(agentViewResetMsg{generation: m.routing.generation})
	return modelValue(t, next)
}

// ctrl+←/→ walks the sibling agents in spawn order and wraps at both ends, and
// the header carries the "N/M" ordinal for the active child.
func TestCycleAgentWalksSpawnOrder(t *testing.T) {
	m, _ := multiAgentModel()

	for _, want := range []protocol.SessionID{"a", "b", "c", "a"} {
		m = cycleRouting(t, m, 1)
		if m.sessionID != string(want) {
			t.Fatalf("forward cycle landed on %q, want %q", m.sessionID, want)
		}
	}
	m = cycleRouting(t, m, -1) // a -> c (wrap backwards)
	if m.sessionID != "c" {
		t.Fatalf("backward cycle landed on %q, want c", m.sessionID)
	}

	idx, total := m.agentOrdinal()
	if idx != 3 || total != 3 {
		t.Fatalf("ordinal = %d/%d, want 3/3", idx, total)
	}
	if !strings.Contains(m.headerPresentation(), "3/3") {
		t.Fatalf("header missing spawn ordinal:\n%s", m.headerPresentation())
	}
}

func TestChildContinuationAcceptsNewRunSnapshot(t *testing.T) {
	m, _ := routingTestModel()
	m = switchRoutingTest(t, m, "child")
	old := m.snapshot
	old.Revision.LogSeq = 100
	m.applySnapshot(old)
	next := old
	next.RunID = "continued-run"
	next.Revision.LogSeq = 90
	next.Busy = true
	next.Phase = protocol.PhasePreparing
	m.applySnapshot(next)
	if m.snapshot.RunID != next.RunID || !m.busy {
		t.Fatal("continuation snapshot was discarded as an older revision")
	}
	m.textarea.SetValue("followup")
	_, cmd := m.submit()
	if cmd == nil {
		t.Fatal("child input was not submitted")
	}
	_ = cmd()
	client := m.client.(*recordingClient)
	client.mu.Lock()
	defer client.mu.Unlock()
	sent := client.submits[len(client.submits)-1]
	if sent.Type != protocol.CommandSubmitInput || sent.SessionID != "child" || sent.ExpectedRunID != next.RunID || sent.Input.Text != "followup" {
		t.Fatalf("wrong child routing: %+v", sent)
	}
}

func TestAgentShelfDropsMissingRows(t *testing.T) {
	m, _ := routingTestModel()
	m.syncAgentShelf()
	if len(m.routing.agentShelf) == 0 {
		t.Fatal("fixture has no shelf")
	}
	m.routing.rows = nil
	m.syncAgentShelf()
	if len(m.routing.agentShelf) != 0 {
		t.Fatal("stale shelf keys retained")
	}
}

func TestAgentShelfLifetimeAndRetainedReader(t *testing.T) {
	clock := time.Now()
	oldNow := now
	now = func() time.Time { return clock }
	t.Cleanup(func() { now = oldNow })
	m, _ := routingTestModel()
	t.Cleanup(func() {
		if m.watchCancel != nil {
			m.watchCancel()
		}
	})
	row := m.routing.rows[0]
	row.Title = "REVIEW_CHILD"
	m.applyChildUpdate(row)
	clock = clock.Add(time.Hour)
	if !strings.Contains(m.renderAgentShelf(), row.Title) {
		t.Fatal("running child expired")
	}
	row.Run.Status, row.Run.FinishedAt = "succeeded", clock
	m.applyChildUpdate(row)
	clock = clock.Add(29 * time.Second)
	if !strings.Contains(m.renderAgentShelf(), row.Title) {
		t.Fatal("completion grace missing")
	}
	m = switchRoutingTest(t, m, "child")
	clock = clock.Add(time.Minute)
	m.syncAgentShelf()
	if !strings.Contains(m.renderAgentShelf(), row.Title) {
		t.Fatal("viewed child expired")
	}
	m = switchRoutingTest(t, m, "root")
	clock = clock.Add(29 * time.Second)
	if !strings.Contains(m.renderAgentShelf(), row.Title) {
		t.Fatal("leaving reader did not renew grace")
	}
	clock = clock.Add(2 * time.Second)
	next, _ := m.Update(spinner.TickMsg{})
	m = modelValue(t, next)
	if m.renderAgentShelf() != "" {
		t.Fatal("idle completion failed to expire")
	}
	if len(m.routing.rows) != 1 || m.openAgentView("child") == nil {
		t.Fatal("expiry removed saved reader")
	}
}

func TestAgentShelfClicksAndDismissAtDifferentWidths(t *testing.T) {
	for _, width := range []int{20, 40, 100} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			m, _ := routingTestModel()
			t.Cleanup(m.watchCancel)
			m.width = width
			row := m.routing.rows[0]
			row.Title = "审查很长的中文任务描述 wrapping must not break clicks"
			row.Run.Status, row.Run.FinishedAt = "failed", now()
			m.applyChildUpdate(row)
			m.layout()
			for _, line := range strings.Split(m.renderAgentShelf(), "\n") {
				if lipgloss.Width(line) > width {
					t.Fatal("shelf overflow")
				}
			}
			frame := strings.Split(sanitizeANSI(m.View()), "\n")
			y := len(frame) - 1
			if !strings.Contains(frame[y], "[×]") {
				t.Fatalf("shelf not at bottom: %s", m.View())
			}
			_, cmd := m.handleMouse(tea.MouseMsg{X: 3, Y: y, Button: tea.MouseButtonLeft, Action: tea.MouseActionPress})
			if cmd == nil {
				t.Fatal("no reader click")
			}
			opened, ok := cmd().(agentViewOpenedMsg)
			if !ok || opened.err != nil || opened.snapshot.SessionID != "child" {
				t.Fatalf("wrong reader: %+v", opened)
			}
			m.handleMouse(tea.MouseMsg{X: width - 3, Y: y, Button: tea.MouseButtonLeft, Action: tea.MouseActionPress})
			m.syncAgentShelf()
			if m.renderAgentShelf() != "" || len(m.routing.rows) != 1 {
				t.Fatal("dismiss did not hide only the shelf row")
			}
			// A fresh run in the same session must reappear.
			row.Run.ID, row.Run.Status = "next-run", "running"
			m.applyChildUpdate(row)
			if m.renderAgentShelf() == "" {
				t.Fatal("new run remained dismissed")
			}
		})
	}
}

func TestAgentShelfOverflowPrioritizesApprovalAndKeepsHistory(t *testing.T) {
	m, _ := routingTestModel()
	t.Cleanup(m.watchCancel)
	m.routing.rows = nil
	for i := 0; i < 10; i++ {
		row := protocol.ChildSession{SessionID: protocol.SessionID(fmt.Sprint(i)), Title: fmt.Sprintf("child-%d", i), Run: protocol.RunView{ID: protocol.RunID(fmt.Sprint(i)), Status: "running"}}
		if i == 9 {
			row.Run.Status = "waiting_approval"
			row.Approval = &protocol.ApprovalView{ID: "approval"}
		}
		m.applyChildUpdate(row)
	}
	lines := m.agentShelfLines()
	if len(lines) != 5 || lines[1].target != "9" || lines[4].target != "" {
		t.Fatalf("unbounded or incorrect priority: %+v", lines)
	}
	if handled, cmd := m.clickAgentShelf(3, m.height-1); !handled || m.picker == nil {
		t.Fatalf("overflow did not open directory: %v", cmd)
	}
	if len(m.routing.rows) != 10 {
		t.Fatal("overflow removed sessions")
	}
}

func waitCell(t *testing.T, reason, status string) historyCell {
	t.Helper()
	out, err := json.Marshal(map[string]string{"reason": reason})
	if err != nil {
		t.Fatal(err)
	}
	return historyCell{kind: "tool", messageID: "wait", toolID: "wait-call", toolName: "WaitAgent", status: "success", text: string(out)}
}

func TestWaitAgentVisibility(t *testing.T) {
	for _, tc := range []struct {
		reason, status string
		visible        bool
	}{
		{"collaboration", "", false},
		{"user_input", "", false},
		{"no_pending_work", "", false},
		{"attention", "", true},
		{"unknown", "", true},
	} {
		t.Run(tc.reason+"/"+tc.status, func(t *testing.T) {
			item := waitCell(t, tc.reason, tc.status)
			if got := renderItemWidth(&item, 100); (got != "") != tc.visible {
				t.Fatalf("visible=%v: %q", tc.visible, got)
			}
		})
	}
	for _, status := range []string{"error", "denied", "cancelled", "interrupted"} {
		item := historyCell{kind: "tool", toolName: "WaitAgent", status: status, text: "wait diagnostic"}
		if got := renderItemWidth(&item, 100); !strings.Contains(got, "wait diagnostic") {
			t.Errorf("%s lost diagnostic: %q", status, got)
		}
	}
	item := historyCell{kind: "tool", toolName: "WaitAgent", status: "success", text: "invalid result"}
	if renderItemWidth(&item, 100) == "" {
		t.Fatal("unrecognized result hidden")
	}
}

func TestHiddenWaitPreservesTranscriptAndViewportGeometry(t *testing.T) {
	m := astraModel(t, 100, 30)
	first := historyCell{kind: "assistant", messageID: "first", text: "Before wait"}
	last := historyCell{kind: "assistant", messageID: "last", text: "After wait"}
	m.items = []historyCell{first, last}
	m.render()
	want := strings.Join(m.selGrid, "\n")
	wait := waitCell(t, "collaboration", "")
	m.items = []historyCell{first, wait, last}
	m.render()
	if got := strings.Join(m.selGrid, "\n"); got != want {
		t.Fatalf("hidden wait left gaps or shifted selection:\n%q\nwant:\n%q", got, want)
	}
	for _, target := range m.clickTargets {
		if target.id == "child" || target.id == "wait-call" {
			t.Fatalf("hidden wait has click target: %+v", target)
		}
	}
	m.confirmedItems = append([]historyCell(nil), m.items...)
	entries := transcriptReaderEntries(&m)
	if len(entries) != 3 || entries[1].ToolName != "WaitAgent" || entries[1].RawText != wait.text {
		t.Fatalf("full transcript lost wait record: %+v", entries)
	}
}

func TestHiddenWaitNativeHistoryRetainsLaterFailure(t *testing.T) {
	m := astraModel(t, 100, 30)
	wait := waitCell(t, "no_pending_work", "")
	ledger := historyLedger{}
	ledger.prime([]historyCell{wait})
	if text := ledger.plan([]historyCell{wait}, 100, false, m.renderLogItem, ""); text != "" {
		t.Fatalf("routine wait printed to scrollback: %q", text)
	}
	if !ledger.seen(wait, 0) {
		t.Fatal("hidden completed wait did not advance history")
	}
	ledger = historyLedger{}
	wait.status, wait.text = "running", ""
	ledger.prime([]historyCell{wait})
	ledger.plan([]historyCell{wait}, 100, false, m.renderLogItem, "")
	if ledger.seen(wait, 0) {
		t.Fatal("running wait was prematurely finalized")
	}
	wait.status, wait.text = "error", "wait failed"
	if text := ledger.plan([]historyCell{wait}, 100, false, m.renderLogItem, ""); !strings.Contains(text, "wait failed") {
		t.Fatalf("failure after hidden running wait disappeared: %q", text)
	}
}

func TestIndependentAgentCardsOpenTheirOwnSessions(t *testing.T) {
	for _, width := range []int{40, 100} {
		m, d := routingTestModel()
		t.Cleanup(m.watchCancel)
		d.clients["second"] = &recordingClient{snapshot: protocolSnapshot("second")}
		children := []protocol.ChildSession{
			{SessionID: "child", Title: "ONE", Run: protocol.RunView{Status: "running"}},
			{SessionID: "second", Title: "TWO", Run: protocol.RunView{Status: "waiting_approval"}},
		}
		m.items = []historyCell{agentTaskItem("running", nil, "", children[0]), agentTaskItem("running", nil, "", children[1])}
		m.width, m.height = width, 30
		m.layout()
		rows := strings.Split(sanitizeANSI(m.View()), "\n")
		for _, entry := range []struct{ title, id string }{{"ONE", "child"}, {"TWO", "second"}} {
			y := -1
			for i, line := range rows {
				if strings.Contains(line, entry.title) {
					y = i
					break
				}
			}
			if y < 0 {
				t.Fatalf("child not visible: %s", entry.title)
			}
			cmd := clickAt(&m, 8, y)
			if cmd == nil {
				t.Fatalf("click did not open %s", entry.id)
			}
			opened, ok := cmd().(agentViewOpenedMsg)
			if !ok || opened.err != nil || string(opened.snapshot.SessionID) != entry.id {
				t.Fatalf("wrong target for %s: %+v", entry.id, opened)
			}
		}
	}
}

func TestChildQuestionRemainsOwnedByChild(t *testing.T) {
	m, d := routingTestModel()
	child := protocol.ChildSession{SessionID: "child", ParentSessionID: "root", Run: protocol.RunView{ID: "child-run", Status: "waiting_question"}}
	child.Question = &protocol.QuestionRequest{ID: "question", Questions: []protocol.Question{{Question: "Which variant?", Header: "Variant", Options: []protocol.QuestionOption{{Label: "One"}, {Label: "Two"}}}}}
	m.applyChildUpdate(child)
	if pending := m.pendingChildInteraction(); pending == nil || pending.SessionID != "child" {
		t.Fatalf("pending owner: %+v", pending)
	}
	if !strings.Contains(m.pendingDecisionSummary(), "1 pending") {
		t.Fatalf("missing pending reminder: %s", m.pendingDecisionSummary())
	}
	if label := childInteractionLabel(child); strings.Contains(label, "approval") {
		t.Fatalf("%s mislabeled as approval", "question")
	}
	if m.question != nil || m.approval != nil {
		t.Fatal("background interaction replaced parent's foreground")
	}
	// /pending selects the child; its own snapshot supplies the foreground interaction.
	cmd := m.openPendingDecision()
	if cmd == nil {
		t.Fatal("pending interaction did not select child")
	}
	if len(d.clients["root"].submits) != 0 {
		t.Fatal("parent received child's decision")
	}
	child.Run.Status = "succeeded"
	m.applyChildUpdate(child)
	if m.pendingChildInteraction() != nil {
		t.Fatal("completed child kept pending interaction")
	}
}

func TestCollaborationCellIsNotUserOrRawJSON(t *testing.T) {
	for _, kind := range []string{"message", "final_result"} {
		text := protocol.EncodeCollaboration(protocol.CollaborationMessage{Kind: kind, AgentID: "child", Name: "researcher", Text: "report body", Outcome: "succeeded"})
		cell := historyCell{kind: "collaboration", text: text}
		out := renderItemWidth(&cell, 100)
		if strings.Contains(out, "Agent collaboration data") || strings.Contains(out, `"agent_id"`) || strings.Contains(out, "❯") {
			t.Fatalf("internal envelope rendered as user data: %s", out)
		}
		if kind == "message" {
			if out != "" {
				t.Fatalf("rendered routine collaboration: %s", out)
			}
			continue
		}
		if !strings.Contains(out, "researcher") {
			t.Fatalf("missing source: %s", out)
		}
		if !strings.Contains(out, "结果已交付") || strings.Contains(out, "report body") {
			t.Fatal("completion should be compact, with body in child details")
		}
	}
}

type mailboxHistoryDirectory struct {
	protocol.SessionDirectory
	pages map[uint64]protocol.TranscriptPage
}

func (d mailboxHistoryDirectory) ReadTranscript(_ context.Context, _ protocol.SessionID, before uint64, _ int) (protocol.TranscriptPage, error) {
	return d.pages[before], nil
}

func TestAgentMailboxInLiveChatAndSavedHistory(t *testing.T) {
	m, directory := routingTestModel()
	defer m.Close()
	mail := protocol.TranscriptItem{ID: "sync", Kind: "collaboration", Text: protocol.EncodeCollaboration(protocol.CollaborationMessage{Kind: "message", Text: "background text"})}
	send := protocol.TranscriptItem{ID: "call", Kind: "tool", Tool: "SendMessage", Status: "running", Args: []byte(`{"text":"background text"}`)}
	m.applyTranscript(nil)
	m.handleProtocolEvent(protocol.EventView{Kind: protocol.EventUserMessage, MessageID: mail.ID, Text: mail.Text, Transcript: &mail})
	m.handleProtocolEvent(protocol.EventView{Kind: protocol.EventToolStarted, Transcript: &send})
	if len(m.confirmedItems) != 0 {
		t.Fatalf("live traffic entered chat: %+v", m.confirmedItems)
	}
	send.Status, send.Text, send.Truncated = "error", "failed to send background text", true
	items := []protocol.TranscriptItem{mail, send}
	m.applyTranscript(items)
	entries := transcriptReaderEntries(&m)
	if len(entries) != 1 || entries[0].ID != "call" || strings.Contains(entries[0].Text, "background text") || entries[0].OutputMore {
		t.Fatalf("failed delivery exposed raw content: %+v", entries)
	}
	if items[1].Text != send.Text || string(items[1].Args) != string(send.Args) {
		t.Fatal("display projection modified the model transcript")
	}
	m.routing.directory = mailboxHistoryDirectory{SessionDirectory: directory, pages: map[uint64]protocol.TranscriptPage{
		0: {Items: []protocol.TranscriptItem{mail}, Before: 2, More: true},
		2: {Items: []protocol.TranscriptItem{{ID: "older", Kind: "user", Text: "earlier question"}}},
	}}
	page := m.loadAgentHistory(0)().(agentHistoryMsg)
	if !m.applyAgentHistory(page) || len(m.reader.entries) != 1 || m.reader.entries[0].ID != "older" {
		t.Fatalf("mailbox-only page masked earlier conversation: %+v", page)
	}
}
