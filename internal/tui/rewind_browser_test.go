package tui

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"ccdp/internal/protocol"
	tea "github.com/charmbracelet/bubbletea"
)

func TestRewindSlashCommandOpensQueryAndRespectsGoalActive(t *testing.T) {
	m, d := routingTestModel()

	m.textarea.SetValue("/rewind")
	_, cmd := m.submit()
	if cmd == nil {
		t.Fatal("expected /rewind to return a query command")
	}
	applyTeaCmd(&m, cmd)
	submits := d.clients["root"].submits
	if len(submits) != 1 || submits[0].Type != protocol.CommandQuery || submits[0].Query == nil || submits[0].Query.Kind != protocol.QueryRewind {
		t.Fatalf("expected CommandQuery(rewind), got %+v", submits)
	}

	m.hasSnapshot = true
	m.snapshot.Goal = &protocol.Goal{Objective: "ship", Status: protocol.GoalActive}
	m.textarea.SetValue("/rewind")
	_, cmd = m.submit()
	if cmd != nil {
		t.Fatal("expected /rewind to be blocked while goal is active")
	}
	if !strings.Contains(noticeText(&m), "goal") {
		t.Fatalf("expected goal-active notice, got %q", noticeText(&m))
	}
}

func TestRewindPickerEmptyReportShowsStatusWithoutRawBrackets(t *testing.T) {
	m := NewWithClient(nil, "", false)
	t.Cleanup(m.watchCancel)
	m.width, m.height = 90, 24

	payload, _ := json.Marshal(protocol.RewindReport{})
	m.applyQueryReport(queryReportMsg{
		commandID: "cmd-rewind-empty",
		report:    protocol.QueryReport{Kind: protocol.QueryRewind, Text: string(payload)},
	})
	if m.picker != nil || len(m.reports) != 0 {
		t.Fatalf("empty rewind report should not open picker or dump []: picker=%+v reports=%+v", m.picker, m.reports)
	}
	if !strings.Contains(noticeText(&m), "暂无可回退") {
		t.Fatalf("expected friendly empty status, got %q", noticeText(&m))
	}
}

func TestRewindPickerConversationFlowAndDraftRestore(t *testing.T) {
	m, d := routingTestModel()
	m.width, m.height = 96, 28

	nowRef := time.Now()
	payload, _ := json.Marshal(protocol.RewindReport{
		Entries: []protocol.RewindEntry{
			{
				ID:            "msg-2",
				Kind:          "turn",
				TurnNumber:    2,
				MessageIndex:  2,
				Prompt:        "你中间为啥主动followup了下",
				AssistantHint: "字节那边的子 agent 已经查到上半年净利润约 200 亿美元",
				CreatedAt:     nowRef.Add(-2 * time.Minute),
			},
			{
				ID:           "msg-1",
				Kind:         "turn",
				TurnNumber:   1,
				MessageIndex: 0,
				Prompt:       "帮我修一下 commands.go",
				CreatedAt:    nowRef.Add(-10 * time.Minute),
				CheckpointID: "checkpoint-1",
				RestoreFiles: []string{"internal/tui/commands.go"},
			},
		},
	})

	m.applyQueryReport(queryReportMsg{
		commandID: "cmd-rewind",
		report:    protocol.QueryReport{Kind: protocol.QueryRewind, Text: string(payload)},
	})
	if m.picker == nil || m.picker.action.Kind != selectorRewind {
		t.Fatalf("expected rewind selector, got %+v", m.picker)
	}
	listView := sanitizeANSI(m.renderInlineSurface())
	for _, want := range []string{"回退到历史位置", "#2", "你中间为啥主动followup了下", "无文件改动 · 仅对话", "#1", "可恢复代码"} {
		if !strings.Contains(listView, want) {
			t.Fatalf("list view missing %q:\n%s", want, listView)
		}
	}

	// Enter selects pure Q&A turn #2 -> opens action picker without code-restore options.
	m.handlePickerKey(tea.KeyMsg{Type: tea.KeyEnter})
	if m.picker == nil || m.picker.action.Kind != selectorRewindAction {
		t.Fatalf("expected action selector, got %+v", m.picker)
	}
	actionView := sanitizeANSI(m.renderInlineSurface())
	if strings.Contains(actionView, "恢复对话和代码") || !strings.Contains(actionView, "回退对话到此处") {
		t.Fatalf("unexpected pure Q&A action view:\n%s", actionView)
	}

	// Confirm "回退对话到此处" -> submits CommandRewindConversation and restores draft.
	_, cmd := m.handlePickerKey(tea.KeyMsg{Type: tea.KeyEnter})
	if cmd == nil {
		t.Fatal("expected CommandRewindConversation command")
	}
	applyTeaCmd(&m, cmd)
	submits := d.clients["root"].submits
	if len(submits) != 1 || submits[0].Type != protocol.CommandRewindConversation || submits[0].Rewind.Count != 2 {
		t.Fatalf("unexpected rewind command: %+v", submits)
	}
	if got := m.textarea.Value(); got != "你中间为啥主动followup了下" {
		t.Fatalf("composer draft = %q, want rewound prompt", got)
	}
}

func TestRewindPickerCodePrepareConfirmAndConflict(t *testing.T) {
	m, d := routingTestModel()
	m.width, m.height = 96, 28

	m.openRewindPicker(protocol.RewindReport{
		Entries: []protocol.RewindEntry{{
			ID:           "msg-1",
			Kind:         "turn",
			TurnNumber:   1,
			MessageIndex: 0,
			Prompt:       "修改 main.go",
			CheckpointID: "checkpoint-1",
			RestoreFiles: []string{"main.go"},
		}},
	})
	// Step 1 -> Step 2 (action picker with code restore options)
	m.handlePickerKey(tea.KeyMsg{Type: tea.KeyEnter})
	actionView := sanitizeANSI(m.renderInlineSurface())
	for _, want := range []string{"恢复对话和代码", "仅回退对话", "仅恢复代码"} {
		if !strings.Contains(actionView, want) {
			t.Fatalf("action view missing %q:\n%s", want, actionView)
		}
	}
	// Select "恢复对话和代码" -> submits prepare
	_, cmd := m.handlePickerKey(tea.KeyMsg{Type: tea.KeyEnter})
	applyTeaCmd(&m, cmd)
	prepCmd := d.clients["root"].submits[0]
	if prepCmd.Type != protocol.CommandRunWorkflow || prepCmd.Workflow.Action != "prepare" || prepCmd.Workflow.Mode != "both" {
		t.Fatalf("unexpected prepare command: %+v", prepCmd)
	}

	// Prepare result -> opens Step 3 confirm selector without polluting transcript reports.
	initialReports := len(m.reports)
	m.handleProtocolEvent(protocol.EventView{
		Kind: protocol.EventToolResult,
		Tool: &protocol.ToolView{
			ID:     protocol.CallID(prepCmd.ID),
			Name:   "restore",
			Status: "success",
			Output: `{"plan_id":"plan-42","mode":"both","edits":[{"path":"main.go"}]}`,
		},
	})
	if len(m.reports) != initialReports || m.picker == nil || m.picker.action.Kind != selectorRewindApply {
		t.Fatalf("expected apply confirm selector without extra report: picker=%+v reports=%d", m.picker, len(m.reports))
	}
	if view := sanitizeANSI(m.renderInlineSurface()); !strings.Contains(view, "main.go") {
		t.Fatalf("confirm view missing file path:\n%s", view)
	}

	// Confirm apply -> submits apply and restores draft upon completion.
	_, applyCmd := m.handlePickerKey(tea.KeyMsg{Type: tea.KeyEnter})
	applyTeaCmd(&m, applyCmd)
	ap := d.clients["root"].submits[1]
	if ap.Type != protocol.CommandRunWorkflow || ap.Workflow.Action != "apply" || ap.Workflow.ID != "plan-42" {
		t.Fatalf("unexpected apply command: %+v", ap)
	}
	m.handleProtocolEvent(protocol.EventView{
		Kind: protocol.EventToolResult,
		Tool: &protocol.ToolView{ID: protocol.CallID(ap.ID), Name: "restore", Status: "success", Output: "restored both to checkpoint-1"},
	})
	if got := m.textarea.Value(); got != "修改 main.go" {
		t.Fatalf("composer draft = %q, want %q", got, "修改 main.go")
	}

	// Conflict prepare result disables direct apply.
	m.rewind.prepareCmdID = "prep-conflict"
	m.handleProtocolEvent(protocol.EventView{
		Kind: protocol.EventToolResult,
		Tool: &protocol.ToolView{
			ID:     "prep-conflict",
			Name:   "restore",
			Status: "success",
			Output: `{"plan_id":"plan-c","mode":"code","edits":[{"path":"a.go","conflict":"modified externally"}]}`,
		},
	})
	if m.picker == nil || !m.picker.Options[0].Disabled {
		t.Fatalf("expected disabled conflict option, got %+v", m.picker)
	}
	_, _ = m.handlePickerKey(tea.KeyMsg{Type: tea.KeyEnter})
	if len(d.clients["root"].submits) != 2 {
		t.Fatalf("conflict enter must not submit apply: %+v", d.clients["root"].submits)
	}
}

func TestCodingReportFormatsRecoveryPointArraysAndNoDoubleEscRewind(t *testing.T) {
	if out := codingReport("[]"); out == "[]" || !strings.Contains(out, "暂无检查点") {
		t.Fatalf("codingReport(\"[]\") = %q", out)
	}
	listJSON := `[{"id":"checkpoint-1","before":"` + strings.Repeat("a", 64) + `","summary":"before release"}]`
	if out := codingReport(listJSON); !strings.Contains(out, "checkpoint-1") || !strings.Contains(out, "全量快照") {
		t.Fatalf("formatted checkpoint list unexpected: %q", out)
	}

	m, d := routingTestModel()
	m.textarea.SetValue("")
	m.handleKey(tea.KeyMsg{Type: tea.KeyEsc})
	m.handleKey(tea.KeyMsg{Type: tea.KeyEsc})
	if m.picker != nil || len(d.clients["root"].submits) != 0 {
		t.Fatalf("double Esc on empty composer must not trigger rewind")
	}
}
