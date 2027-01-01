package tui

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"ccdp/internal/permissions"
	"ccdp/internal/protocol"
	"github.com/charmbracelet/bubbles/spinner"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

func TestCyclePermissionModeImmediateResponse(t *testing.T) {
	m := astraModel(t, 80, 24)
	m.client = &recordingClient{snapshot: m.snapshot}
	m.layout()

	m.mode = permissions.ModeManual
	for _, want := range []permissions.Mode{permissions.ModeAuto, permissions.ModeManual, permissions.ModeAuto} {
		if cmd := m.cyclePermissionMode(); cmd == nil {
			t.Fatal("cyclePermissionMode should return submitCommand cmd")
		}
		if m.mode != want {
			t.Fatalf("expected %s immediately after cycle, got %s", want, m.mode)
		}
	}
}

func TestContextDetailPopoverToggle(t *testing.T) {
	m := astraModel(t, 80, 24)
	m.layout()

	if m.showContextDetail {
		t.Fatal("context detail popover should initially be closed")
	}

	// Toggle via Ctrl+K
	m.handleKey(tea.KeyMsg{Type: tea.KeyCtrlK})
	if !m.showContextDetail {
		t.Fatal("Ctrl+K should open context detail popover")
	}

	view := sanitizeANSI(m.View())
	if !strings.Contains(view, "Context Window") {
		t.Fatalf("popover view should contain 'Context Window', got:\n%s", view)
	}
	if !strings.Contains(view, "System Prompt") || !strings.Contains(view, "System Tools") {
		t.Fatalf("popover view should contain 4-tier breakdown, got:\n%s", view)
	}

	// Close via Esc
	m.handleKey(tea.KeyMsg{Type: tea.KeyEsc})
	if m.showContextDetail {
		t.Fatal("Esc should close context detail popover")
	}
}

func TestContextDetailZeroTokensNoMessages(t *testing.T) {
	m := astraModel(t, 80, 24)
	m.snapshot.ContextUsedTokens = 0
	m.snapshot.History = nil
	m.showContextDetail = true
	m.layout()

	view := sanitizeANSI(m.View())
	if !strings.Contains(view, "0 / 200,000 tokens") {
		t.Fatalf("popover should report 0 tokens, got:\n%s", view)
	}
	if strings.Contains(view, "<1%") || strings.Contains(view, " 1%") {
		t.Fatalf("popover should not show nonzero percentages when 0 tokens used, got:\n%s", view)
	}
	if !strings.Contains(view, "System Prompt") || !strings.Contains(view, "Messages") {
		t.Fatalf("popover should show tiers, got:\n%s", view)
	}
	if strings.Count(view, "0%") < 5 {
		t.Fatalf("popover should show 0%% for header and all tiers when 0 tokens, got:\n%s", view)
	}
}

func TestMouseClickInteractions(t *testing.T) {
	m := astraModel(t, 80, 24)
	m.client = &recordingClient{snapshot: m.snapshot}
	m.layout()

	// Click bottom-left (the visible model label)
	_, _ = m.handleMouse(tea.MouseMsg{
		X:      10,
		Y:      23, // footer line
		Button: tea.MouseButtonLeft,
		Action: tea.MouseActionPress,
	})
	if m.picker == nil || m.picker.action.Kind != selectorModel {
		t.Fatal("model label must open model selector")
	}
	if m.mode != permissions.ModeManual && m.mode != "" {
		t.Fatal("model click changed permissions")
	}
	m.picker = nil

	// Click the actual context metric rather than the footer hints.
	x, y := footerTextPosition(t, &m, "200k")
	m.handleMouse(tea.MouseMsg{
		X:      x,
		Y:      y,
		Button: tea.MouseButtonLeft,
		Action: tea.MouseActionPress,
	})
	if !m.showContextDetail {
		t.Fatal("clicking context area in footer should open context popover")
	}

	// Click anywhere while popover is open closes it
	m.handleMouse(tea.MouseMsg{
		X:      40,
		Y:      10,
		Button: tea.MouseButtonLeft,
		Action: tea.MouseActionPress,
	})
	if m.showContextDetail {
		t.Fatal("clicking while popover is open should close it")
	}
}

func TestPendingChildApprovalInline(t *testing.T) {
	m := astraModel(t, 80, 24)
	m.routing = &sessionRouting{
		rootID: "root-session",
		rows: []protocol.ChildSession{
			{
				SessionID: "child-worker-1",
				Title:     "Data Processor",
				Run:       protocol.RunView{Status: "waiting_approval"},
				Approval: &protocol.ApprovalView{
					ID:     "appr-123",
					Tool:   "Bash",
					Args:   json.RawMessage(`{"command":"rm -rf /tmp/cache"}`),
					Reason: "needs permission to clear cache",
				},
			},
		},
	}
	m.sessionID = "root-session"
	m.layout()

	child := m.pendingChildInteraction()
	if child == nil {
		t.Fatal("expected pendingChildInteraction to find child-worker-1")
	}

	view := sanitizeANSI(m.View())
	if !strings.Contains(view, "1 pending · /pending") {
		t.Fatalf("expected pending reminder in view, got:\n%s", view)
	}
	if strings.Contains(view, "rm -rf /tmp/cache") {
		t.Fatalf("background command stole the foreground surface:\n%s", view)
	}
	if m.manager.Target(&m) != FocusComposer || !strings.Contains(view, "draft") {
		t.Fatalf("background approval stole composer focus:\n%s", view)
	}
}

func TestCompletedChildCannotLeavePhantomPendingApproval(t *testing.T) {
	m := astraModel(t, 80, 24)
	m.routing = &sessionRouting{rootID: "root-session", rows: []protocol.ChildSession{{
		SessionID: "child-worker-1", Run: protocol.RunView{Status: "waiting_approval"},
		Approval: &protocol.ApprovalView{ID: "approval-1", Tool: "Bash"},
	}}}
	m.sessionID = "root-session"
	if m.pendingChildInteraction() == nil {
		t.Fatal("expected active child approval")
	}
	m.applyChildUpdate(protocol.ChildSession{SessionID: "child-worker-1", Run: protocol.RunView{Status: "succeeded"},
		Approval: &protocol.ApprovalView{ID: "approval-1", Tool: "Bash"}})
	if m.pendingChildInteraction() != nil || strings.Contains(m.pendingDecisionSummary(), "pending") {
		t.Fatal("terminal child retained a phantom pending approval")
	}
}

func TestToolCollapseExpand(t *testing.T) {
	m := astraModel(t, 80, 24)
	m.items = []historyCell{{kind: "tool", toolID: "call-1", toolName: "Bash", text: "output"}}
	before := m.renderLogItem(&m.items[0], 80)
	m.toggleToolExpanded("call-1")
	if m.detail == nil {
		t.Fatal("missing detail")
	}
	if after := m.renderLogItem(&m.items[0], 80); after != before {
		t.Fatal("detail changed transcript")
	}
	m.toggleToolExpanded("call-1")
	if m.detail != nil {
		t.Fatal("second click did not close")
	}
}

func TestModeCyclePositionStability(t *testing.T) {
	m := astraModel(t, 100, 24)
	m.layout()

	// Initial mode: manual
	line1 := sanitizeANSI(m.renderPersistentStatus())
	idxModel1 := strings.Index(line1, "deepseek-chat")

	// Switch to auto
	m.cyclePermissionMode()
	line2 := sanitizeANSI(m.renderPersistentStatus())
	idxModel2 := strings.Index(line2, "deepseek-chat")

	// Switch back to manual
	m.cyclePermissionMode()
	line3 := sanitizeANSI(m.renderPersistentStatus())
	idxModel3 := strings.Index(line3, "deepseek-chat")

	if idxModel1 != idxModel2 || idxModel2 != idxModel3 {
		t.Fatalf("model name shifted position across mode changes: %d, %d, %d\nline1: %s\nline2: %s\nline3: %s",
			idxModel1, idxModel2, idxModel3, line1, line2, line3)
	}
}

func TestDisabledPickerOptionStaysOpenWithoutSubmitting(t *testing.T) {
	m := sugModel()
	m.width, m.height = 80, 24
	options := []SelectorOption{
		{ID: "blocked", Label: "blocked", Description: "requires a provider", Disabled: true},
		{ID: "available", Label: "available"},
	}
	m.startSelectorAt("Select model", options, 0, true, selectorAction{Kind: selectorModel})
	client := m.client.(*recordingClient)

	_, cmd := m.handlePickerKey(tea.KeyMsg{Type: tea.KeyEnter})
	if cmd != nil {
		t.Fatal("disabled picker option returned a command")
	}
	if m.picker == nil {
		t.Fatal("disabled picker option closed the selector")
	}
	if got := client.submitCount(); got != 0 {
		t.Fatalf("disabled picker option submitted %d commands", got)
	}
	if m.modalErr != "requires a provider" {
		t.Fatalf("disabled option reason = %q", m.modalErr)
	}
}

func TestModelPickerMarksConfirmedBinding(t *testing.T) {
	m := sugModel()
	m.snapshot.Catalog.Providers[0].Models = []string{"confirmed-model", "other-model"}
	m.modelName = "confirmed-model"
	m.snapshot.Settings.Model.Model = "confirmed-model"
	m.hasSnapshot = true

	model, _ := m.runCommand("/model")
	*m = modelValue(t, model)
	if m.picker == nil || len(m.picker.Options) != 2 {
		t.Fatalf("model picker options = %#v", m.picker)
	}
	var confirmed, other SelectorOption
	for _, option := range m.picker.Options {
		switch option.ID {
		case "confirmed-model":
			confirmed = option
		case "other-model":
			other = option
		}
	}
	if !confirmed.Current {
		t.Fatalf("confirmed model not marked current: %#v", confirmed)
	}
	if other.Current {
		t.Fatalf("non-current model marked current: %#v", other)
	}
}

func TestFreshUserOperationRetiresOlderTerminalErrorNotice(t *testing.T) {
	m := sugModel()
	failed := protocol.NewSubmitInput("failed", protocol.SessionID(m.sessionID), "input-failed", "first", protocol.InputSteer)
	m.registerOperation(failed, "first message")
	m.updateOperation(failed.ID, OperationFailed, protocol.Receipt{CommandID: failed.ID,
		SessionID: failed.SessionID, Status: protocol.ReceiptRejected})
	m.addNotice(Notice{CommandID: failed.ID, Severity: NoticeError, Text: "first failed", Sticky: true})

	active := protocol.NewSubmitInput("active", protocol.SessionID(m.sessionID), "input-active", "second", protocol.InputSteer)
	m.submitCommand(active, "second message")
	for _, notice := range m.Notices() {
		if notice.CommandID != failed.ID {
			continue
		}
		t.Fatal("older terminal error notice remained after a new user operation")
	}
	if op, ok := m.operation(active.ID); !ok || !op.Active() {
		t.Fatalf("new user operation is not active: %#v, present=%v", op, ok)
	}
	if status := m.renderStatus(); status != "" && containsDisplay(status, "first failed") {
		t.Fatalf("older error still masks active operation: %q", status)
	}
}

func TestNoticeExpiryResumesAfterIdleQueue(t *testing.T) {
	m := sugModel()
	base := time.Unix(100, 0)
	previousNow := now
	now = func() time.Time { return base }
	defer func() { now = previousNow }()

	m.addNotice(Notice{Severity: NoticeInfo, Text: "first", CreatedAt: base,
		ExpiresAt: base.Add(time.Second)})
	// The normal notice ticker stops once this queue is empty.
	model, _ := m.Update(noticeTickMsg{at: base.Add(2 * time.Second)})
	*m = modelValue(t, model)
	if len(m.notices) != 0 {
		t.Fatalf("expired notice remained after idle tick: %#v", m.notices)
	}

	m.addNotice(Notice{Severity: NoticeInfo, Text: "second", CreatedAt: base.Add(2 * time.Second),
		ExpiresAt: base.Add(3 * time.Second)})
	now = func() time.Time { return base.Add(4 * time.Second) }
	model, _ = m.Update(spinner.TickMsg{})
	*m = modelValue(t, model)
	if len(m.notices) != 0 || noticeText(m) != "" {
		t.Fatalf("notice added after idle did not expire on spinner tick: notices=%#v status=%q", m.notices, noticeText(m))
	}
}

func containsDisplay(text, needle string) bool {
	return len(needle) > 0 && len(text) >= len(needle) &&
		stringContains(text, needle)
}

func stringContains(text, needle string) bool {
	for i := 0; i+len(needle) <= len(text); i++ {
		if text[i:i+len(needle)] == needle {
			return true
		}
	}
	return false
}

func TestCompactWarning(t *testing.T) {
	tests := []struct {
		name      string
		used      int
		window    int
		threshold float64
		wantLabel string
		wantOver  bool
	}{
		{name: "no window", used: 100, window: 0, threshold: 0.8},
		{name: "no threshold", used: 100, window: 1000, threshold: 0},
		{name: "below band", used: 5000, window: 10000, threshold: 0.8, wantLabel: ""},
		{name: "approaching", used: 7500, window: 10000, threshold: 0.8, wantLabel: "⚠ 5% to auto-compact"},
		{name: "over threshold", used: 8200, window: 10000, threshold: 0.8, wantLabel: "⚠ auto-compact now", wantOver: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			label, over := compactWarning(tt.used, tt.window, tt.threshold)
			if label != tt.wantLabel || over != tt.wantOver {
				t.Fatalf("compactWarning(%d,%d,%v) = (%q,%v), want (%q,%v)", tt.used, tt.window, tt.threshold, label, over, tt.wantLabel, tt.wantOver)
			}
		})
	}
}

func newContextThresholdModel(t *testing.T, used, window int, threshold float64) *Model {
	t.Helper()
	m := NewWithClient(nil, "", false)
	t.Cleanup(m.watchCancel)
	m.width = 80
	m.height = 24
	m.hasSnapshot = true
	m.snapshot = protocol.SessionView{
		Settings: protocol.SettingsSnapshot{
			Model:            protocol.ModelBinding{Model: "deepseek-chat"},
			ReasoningEffort:  "high",
			ContextWindow:    window,
			CompactThreshold: threshold,
		},
		ContextUsedTokens: used,
	}
	return &m
}

// TestCompactWarningKeepsConfirmedFooter guards that the new proximity warning is
// additive: it shows alongside, and never replaces, the confirmed model/effort/
// context triplet the acceptance tests lock in.
func TestCompactWarningKeepsConfirmedFooter(t *testing.T) {
	m := newContextThresholdModel(t, 190000, 200000, 0.95)
	plain := sanitizeANSI(m.renderPersistentStatus())
	for _, want := range []string{"deepseek-chat", "high", "200k", "auto-compact"} {
		if !strings.Contains(plain, want) {
			t.Fatalf("persistent status = %q, missing %q", plain, want)
		}
	}
}

func TestTurnStalled(t *testing.T) {
	fresh := &Model{}
	fresh.busy = true
	fresh.activity.UpdatedAt = time.Now()
	if fresh.turnStalled() {
		t.Fatal("fresh activity reported stalled")
	}
	stale := &Model{}
	stale.busy = true
	stale.activity.Phase = ActivityWaitingResponse
	stale.activity.UpdatedAt = time.Now().Add(-45 * time.Second)
	if !stale.turnStalled() {
		t.Fatal("45s model silence should show a waiting hint")
	}
	idle := &Model{}
	idle.busy = false
	idle.activity.UpdatedAt = time.Now().Add(-10 * time.Second)
	if idle.turnStalled() {
		t.Fatal("not busy should never report stalled")
	}
	zero := &Model{}
	zero.busy = true
	if zero.turnStalled() {
		t.Fatal("no activity timestamp should not report stalled before first event")
	}
}

func effortTestModel(t *testing.T) *Model {
	t.Helper()
	m := sugModel()
	m.width, m.height = 80, 24
	m.snapshot.Settings.ReasoningEffort = "medium"
	m.hasSnapshot = true
	next, _ := m.runCommand("/effort")
	v := modelValue(t, next)
	*m = v
	return m
}
func TestEffortHorizontalPreviewAnimationAndCommit(t *testing.T) {
	m := effortTestModel(t)
	client := m.client.(*recordingClient)
	if m.picker == nil || m.picker.action.Kind != selectorEffort || m.picker.Options[m.picker.Index].ID != "medium" {
		t.Fatal("did not open at confirmed effort")
	}
	initial := m.picker.Index
	m.handlePickerKey(tea.KeyMsg{Type: tea.KeyDown})
	if m.picker.Index != initial {
		t.Fatal("effort incorrectly uses vertical navigation")
	}
	_, cmd := m.handlePickerKey(tea.KeyMsg{Type: tea.KeyRight})
	if cmd == nil || m.picker.Options[m.picker.Index].ID != "high" {
		t.Fatal("right did not preview high")
	}
	if m.snapshot.Settings.ReasoningEffort != "medium" || client.submitCount() != 0 {
		t.Fatal("preview mutated effective settings")
	}
	firstFrame := sanitizeANSI(m.renderEffortSelector())
	token := m.picker.effortMotion.token
	for i := 0; i < effortMotionFrames; i++ {
		next, _ := m.Update(effortTickMsg{token: token})
		v := modelValue(t, next)
		*m = v
	}
	if firstFrame == sanitizeANSI(m.renderEffortSelector()) {
		t.Fatal("selection did not animate")
	}
	if m.advanceEffortMotion(effortTickMsg{token: token}) != nil {
		t.Fatal("animation did not stop")
	}
	_, commit := m.handlePickerKey(tea.KeyMsg{Type: tea.KeyEnter})
	if m.picker != nil || commit == nil {
		t.Fatal("Enter did not submit selection")
	}
	_ = commit()
	sent := client.submits[len(client.submits)-1]
	if sent.Type != protocol.CommandSetGeneration || sent.Generation.ReasoningEffort == nil || *sent.Generation.ReasoningEffort != "high" {
		t.Fatalf("wrong generation command: %+v", sent)
	}
	if m.snapshot.Settings.ReasoningEffort != "medium" {
		t.Fatal("unconfirmed setting leaked into footer")
	}
	if m.advanceEffortMotion(effortTickMsg{token: token}) != nil {
		t.Fatal("late animation reopened picker")
	}
}
func TestEffortCancelResetAndStaleAnimation(t *testing.T) {
	m := effortTestModel(t)
	m.textarea.SetValue("keep draft")
	m.handlePickerKey(tea.KeyMsg{Type: tea.KeyLeft})
	token := m.picker.effortMotion.token
	m.handlePickerKey(tea.KeyMsg{Type: tea.KeyEsc})
	if m.textarea.Value() != "keep draft" || m.client.(*recordingClient).submitCount() != 0 {
		t.Fatal("cancel lost draft or submitted")
	}
	m.runCommand("/effort")
	if m.advanceEffortMotion(effortTickMsg{token: token}) != nil {
		t.Fatal("old animation affected reopened picker")
	}
	m.handlePickerKey(tea.KeyMsg{Type: tea.KeyHome})
	_, cmd := m.handlePickerKey(tea.KeyMsg{Type: tea.KeyEnter})
	_ = cmd()
	sent := m.client.(*recordingClient).submits[0]
	if sent.Generation.ReasoningEffort == nil || *sent.Generation.ReasoningEffort != "none" {
		t.Fatal("Home did not select none")
	}
}
func TestEffortFramesFitAndOtherSelectorsStayVertical(t *testing.T) {
	for _, size := range [][2]int{{24, 12}, {40, 16}, {80, 24}, {120, 40}} {
		m := effortTestModel(t)
		m.width, m.height = size[0], size[1]
		m.layout()
		for i := range effortOptions {
			m.picker.Index = i
			frame := sanitizeANSI(m.View())
			if lipgloss.Width(frame) > size[0] || lipgloss.Height(frame) > size[1] {
				t.Fatalf("overflow at %v option %d", size, i)
			}
			if !strings.Contains(frame, effortOptions[i].ID) || !strings.Contains(frame, "Esc") {
				t.Fatalf("selection/exit hidden at %v: %s", size, frame)
			}
		}
	}
	m := effortTestModel(t)
	m.runCommand("/verbosity")
	old := m.picker.Index
	m.handlePickerKey(tea.KeyMsg{Type: tea.KeyRight})
	if m.picker.Index != old {
		t.Fatal("verbosity became horizontal")
	}
	m.handlePickerKey(tea.KeyMsg{Type: tea.KeyDown})
	if m.picker.Index != old+1 {
		t.Fatal("verbosity lost vertical navigation")
	}
}

func uiQuestionRequest() *protocol.QuestionRequest {
	options := []protocol.QuestionOption{{Label: "A", Description: "First"}, {Label: "B", Description: "Second"}}
	return &protocol.QuestionRequest{ID: "q-1", Questions: []protocol.Question{{Question: "Choose database", Header: "Database", Options: options}, {Question: "Choose features", Header: "Features", Options: options, MultiSelect: true}}}
}

func TestQuestionUIAnswersDoNotUseApproval(t *testing.T) {
	m := sugModel()
	m.width, m.height = 80, 24
	m.setQuestion(uiQuestionRequest())
	m.textarea.SetValue("preserved draft")
	key := func(msg tea.KeyMsg) tea.Cmd { _, cmd := m.handleQuestionKey(msg); return cmd }
	if (PanelManager{}).Target(m) != FocusQuestion {
		t.Fatal("question did not own input")
	}
	key(tea.KeyMsg{Type: tea.KeyDown})
	key(tea.KeyMsg{Type: tea.KeyEnter})
	if m.question.index != 1 || m.question.answers[0].Selected[0] != "B" {
		t.Fatal("single select lost")
	}
	if cmd := key(tea.KeyMsg{Type: tea.KeyEnter}); cmd != nil || m.question.errorText == "" {
		t.Fatal("empty multi select submitted")
	}
	key(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{' '}})
	key(tea.KeyMsg{Type: tea.KeyDown})
	key(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{' '}})
	key(tea.KeyMsg{Type: tea.KeyTab})
	key(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("支持中文")})
	cmd := key(tea.KeyMsg{Type: tea.KeyEnter})
	if cmd == nil {
		t.Fatal("missing answer command")
	}
	cmd()
	client := m.client.(*recordingClient)
	if len(client.submits) != 1 {
		t.Fatal("missing submission")
	}
	submitted := client.submits[0]
	if submitted.Type != protocol.CommandAnswerQuestion || submitted.Approval != nil {
		t.Fatal("answer routed through approval")
	}
	if len(submitted.Answer.Answers[1].Selected) != 2 || submitted.Answer.Answers[1].Text != "支持中文" {
		t.Fatalf("answer lost: %+v", submitted.Answer)
	}
	if key(tea.KeyMsg{Type: tea.KeyEnter}) != nil {
		t.Fatal("duplicate UI submission")
	}
	if m.textarea.Value() != "preserved draft" {
		t.Fatal("question consumed composer draft")
	}
}

func TestQuestionEscapeCancelsAndReturnsToComposer(t *testing.T) {
	m := sugModel()
	m.textarea.SetValue("composer draft")
	m.setQuestion(uiQuestionRequest())
	m.handleKey(tea.KeyMsg{Type: tea.KeyEnter})
	m.question.input.SetValue("partial answer")
	_, cmd := m.handleKey(tea.KeyMsg{Type: tea.KeyEsc})
	if cmd == nil {
		t.Fatal("escape did not cancel the question")
	}
	if _, duplicate := m.handleKey(tea.KeyMsg{Type: tea.KeyEsc}); duplicate != nil {
		t.Fatal("duplicate cancellation")
	}
	applyTeaCmd(m, cmd)
	submits := m.client.(*recordingClient).submits
	if len(submits) != 1 || submits[0].Type != protocol.CommandAnswerQuestion {
		t.Fatalf("expected one answer command, got %+v", submits)
	}
	if a := submits[0].Answer; a == nil || a.RequestID != "q-1" || !a.Cancelled || len(a.Answers) != 0 {
		t.Fatalf("expected cancellation without partial answers, got %+v", a)
	}
	if m.question != nil || m.textarea.Value() != "composer draft" || !m.composerVisible() {
		t.Fatal("cancellation did not return to the original composer")
	}
}

func TestDisconnectedQuestionPreservesDraftForReconnect(t *testing.T) {
	m := sugModel()
	m.setQuestion(uiQuestionRequest())
	m.question.input.SetValue("draft")
	m.watchDisconnected = true
	m.setQuestion(uiQuestionRequest())
	if m.question.input.Value() != "draft" {
		t.Fatal("snapshot reset draft")
	}
	_, cmd := m.handleQuestionKey(tea.KeyMsg{Type: tea.KeyEsc})
	if cmd != nil || m.questionActive() {
		t.Fatal("escape should defer locally without sending cancellation")
	}
	m.setQuestion(uiQuestionRequest())
	if m.questionActive() {
		t.Fatal("same snapshot reopened deferred question")
	}
	m.openPendingDecision()
	if !m.questionActive() || m.question.input.Value() != "draft" {
		t.Fatal("reopening lost the answer draft")
	}
	m.setQuestion(nil)
	if m.question != nil {
		t.Fatal("cancelled snapshot left modal open")
	}
}

func TestQuestionModalFitsTerminal(t *testing.T) {
	for _, width := range []int{40, 80, 120} {
		m := sugModel()
		m.width, m.height = width, 24
		request := uiQuestionRequest()
		request.Questions[0].Question = strings.Repeat("较长的问题文字 ", 20)
		m.setQuestion(request)
		rendered := m.renderQuestionInline()
		if lipgloss.Width(rendered) > width || lipgloss.Height(rendered) > m.height {
			t.Fatalf("modal %dx%d exceeds %dx%d", lipgloss.Width(rendered), lipgloss.Height(rendered), width, m.height)
		}
	}
}

func TestGenerationSlashCommands(t *testing.T) {
	for _, line := range []string{"/effort high", "/verbosity low", "/effort none"} {
		m := sugModel()
		_, cmd := m.runCommand(line)
		if cmd == nil {
			t.Fatalf("no command for %s", line)
		}
		cmd()
		command := m.client.(*recordingClient).submits[0]
		if command.Type != protocol.CommandSetGeneration {
			t.Fatal(command.Type)
		}
		if line == "/effort none" && (command.Generation.ReasoningEffort == nil || *command.Generation.ReasoningEffort != "none") {
			t.Fatal("none did not set override")
		}
	}
}

func TestMemoryCommandShowsSuccessReportAndDeduplicatedError(t *testing.T) {
	base := time.Unix(500, 0)
	prevNow := now
	now = func() time.Time { return base }
	defer func() { now = prevNow }()

	m := sugModel()
	// 1. Successful /memory extract displays its output report.
	_, teaCmd := m.runCommand("/memory extract")
	if teaCmd == nil {
		t.Fatal("expected tea.Cmd for /memory extract")
	}
	teaCmd()
	submits := m.client.(*recordingClient).submits
	okID := submits[len(submits)-1].ID
	m.applyReceipt(protocol.Receipt{CommandID: okID, SessionID: protocol.SessionID(m.sessionID), Status: protocol.ReceiptScheduled, OperationID: protocol.OperationID(okID)}, "")
	m.applyReceipt(protocol.Receipt{CommandID: okID, SessionID: protocol.SessionID(m.sessionID), Status: protocol.ReceiptApplied, OperationID: protocol.OperationID(okID)}, "")
	m.handleProtocolEvent(protocol.EventView{
		SessionID: protocol.SessionID(m.sessionID),
		Kind:      protocol.EventToolResult,
		Tool:      &protocol.ToolView{ID: protocol.CallID(okID), Name: "memory", Status: "success", Output: "Remembered 2 notes from completed history."},
	})
	if len(m.reports) != 1 || m.reports[0].kind != "system" || !strings.Contains(m.reports[0].text, "Remembered 2 notes") {
		t.Fatalf("expected memory success report in TUI, got %+v", m.reports)
	}

	// 2. Failed /memory extract emits exactly 1 error report (no empty-query-result,
	// no duplicate EventError), does not set turnFailed, and expires its status notice after 8s.
	_, teaCmd = m.runCommand("/memory extract")
	teaCmd()
	submits = m.client.(*recordingClient).submits
	failID := submits[len(submits)-1].ID
	m.applyReceipt(protocol.Receipt{CommandID: failID, SessionID: protocol.SessionID(m.sessionID), Status: protocol.ReceiptScheduled, OperationID: protocol.OperationID(failID)}, "")
	m.applyReceipt(protocol.Receipt{
		CommandID:   failID,
		SessionID:   protocol.SessionID(m.sessionID),
		Status:      protocol.ReceiptRejected,
		OperationID: protocol.OperationID(failID),
		Error:       &protocol.CommandError{Code: protocol.ErrorInternal, Message: "invalid memory extraction: unexpected EOF"},
	}, "")
	m.handleProtocolEvent(protocol.EventView{
		SessionID: protocol.SessionID(m.sessionID),
		Kind:      protocol.EventToolResult,
		Tool:      &protocol.ToolView{ID: protocol.CallID(failID), Name: "memory", Status: "error", Output: ""},
	})
	m.handleProtocolEvent(protocol.EventView{
		SessionID: protocol.SessionID(m.sessionID),
		Kind:      protocol.EventError,
		Text:      "memory: invalid memory extraction: unexpected EOF",
	})

	errReports := 0
	for _, r := range m.reports {
		if r.kind == "error" {
			errReports++
		}
	}
	if errReports != 1 {
		t.Fatalf("expected exactly 1 error report for failed /memory extract, got %d: %+v", errReports, m.reports)
	}
	if m.turnFailed {
		t.Fatal("non-turn slash command error should not mark turnFailed")
	}

	var errNotice *Notice
	for i := range m.notices {
		if m.notices[i].CommandID == failID && m.notices[i].Severity == NoticeError {
			errNotice = &m.notices[i]
			break
		}
	}
	if errNotice == nil {
		t.Fatalf("expected NoticeError for failed command, notices=%+v", m.notices)
	}
	if errNotice.Sticky {
		t.Fatalf("expected command NoticeError to auto-expire, got Sticky=true: %+v", errNotice)
	}
	if got := errNotice.ExpiresAt.Sub(errNotice.CreatedAt); got != errorNoticeDuration {
		t.Fatalf("NoticeError TTL = %v, want %v", got, errorNoticeDuration)
	}

	// 3. Submitting a new slash command immediately retires the previous error notice.
	_, nextCmd := m.runCommand("/compact")
	if nextCmd == nil {
		t.Fatal("expected tea.Cmd for /compact")
	}
	for _, n := range m.notices {
		if n.CommandID == failID {
			t.Fatalf("new slash command did not retire previous error notice: %+v", n)
		}
	}
}
