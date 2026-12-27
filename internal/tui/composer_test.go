package tui

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ccdp/internal/protocol"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

func TestComposerStaysAtBottomAcrossStatusAndPanels(t *testing.T) {
	for _, size := range [][2]int{{40, 16}, {80, 24}, {120, 40}} {
		m := astraModel(t, size[0], size[1])
		m.textarea.Reset()
		assertBottom := func() {
			t.Helper()
			m.layout()
			view := m.View()
			rows := strings.Split(sanitizeANSI(view), "\n")
			if lipgloss.Height(view) != size[1] {
				t.Fatalf("frame no longer fills %v", size)
			}
			inputRow := -1
			for i, row := range rows {
				if strings.Contains(row, "Ask CCDP") {
					inputRow = i
				}
			}
			want := size[1] - presentationHeight(m.renderFooter(), size[0]) - 2
			if inputRow != want {
				t.Fatalf("%v: composer row %d, want %d", size, inputRow, want)
			}
		}
		assertBottom()
		m.pushStatus("permission mode → manual")
		assertBottom()
		m.busy = true
		assertBottom()
		m.busy = false
		m.runCommand("/effort")
		m.layout()
		if !strings.Contains(sanitizeANSI(m.View()), "▲") {
			t.Fatal("effort pointer missing")
		}
		m.handlePickerKey(tea.KeyMsg{Type: tea.KeyEsc})
		assertBottom()
	}
}

// A slash command that only adjusts state answers the submission rather than the
// conversation. Its receipt belongs to the hint row directly above the composer:
// it must not be written into the transcript and must not be rendered in the
// status lane, where it reads as one more row of output.
func TestAdjustmentReceiptStaysInComposerLane(t *testing.T) {
	m := sugModel()
	m.width, m.height = 80, 24
	baseline := m.composeChrome().fixedHeight(m.width)

	applyTeaCmd(m, m.executeSelectorAction(selectorAction{Kind: selectorEffort}, "xhigh"))

	chrome := m.composeChrome()
	if status := sanitizeANSI(m.renderStatus()); strings.Contains(status, "effort → xhigh") {
		t.Fatalf("adjustment receipt leaked into the status lane: %q", status)
	}
	if !strings.Contains(sanitizeANSI(chrome.input), "effort → xhigh") {
		t.Fatalf("adjustment receipt missing from the composer lane: %q", chrome.input)
	}
	if rows := strings.Split(sanitizeANSI(chrome.input), "\n"); len(rows) < 2 || rows[0] != "" || !strings.HasPrefix(rows[1], "effort → xhigh") {
		t.Fatalf("receipt row is not the leftmost row above the composer: %q", chrome.input)
	}
	for _, item := range m.items {
		if strings.Contains(item.text, "effort → xhigh") {
			t.Fatalf("adjustment receipt was written into the transcript: %#v", item)
		}
	}
	if height := m.composeChrome().fixedHeight(m.width); height != baseline {
		t.Fatalf("receipt reflowed the chrome: height %d, want %d", height, baseline)
	}
}

func TestDoubleEscapeClearsDraftWithoutInterrupting(t *testing.T) {
	for _, busy := range []bool{false, true} {
		m := astraModel(t, 80, 24)
		m.busy = busy
		text := strings.Repeat("draft\n", 10)
		m.textarea.SetValue(text)
		m.recordPastedText(text)
		m.inputImages = []protocol.InputImage{clipboardPNG(t)}
		m.history, m.historyIdx = []string{"previous input"}, 0
		m.historyDraft = &composerDraft{text: "saved draft"}
		m.missingHistoryImages = true
		m.inputRetry = &inputRetry{}
		m.pasteRequest = "late-paste"
		m.layout()
		esc := tea.KeyMsg{Type: tea.KeyEsc}
		if _, cmd := m.handleKey(esc); cmd != nil || m.textarea.Value() != text || len(m.inputImages) != 1 {
			t.Fatal("first Escape must preserve the draft without interrupting")
		}
		if _, cmd := m.handleKey(esc); cmd != nil || m.hasInputDraft() || m.interruptRequested {
			t.Fatal("second Escape must clear the draft without interrupting")
		}
		if m.pasteFold != nil || m.inputRetry != nil || m.historyDraft != nil || m.historyIdx != len(m.history) || m.textarea.Height() != 1 {
			t.Fatal("clearing left stale composer state")
		}
		m.applyClipboardRead(clipboardReadMsg{request: "late-paste", content: ClipboardContent{Text: "stale"}})
		if m.hasInputDraft() || len(m.history) != 1 {
			t.Fatal("late paste resurrected the draft or input history was erased")
		}
	}
}

func TestDoubleEscapeRequiresConsecutivePresses(t *testing.T) {
	for _, interrupt := range []string{"key", "timeout", "modal"} {
		t.Run(interrupt, func(t *testing.T) {
			m := astraModel(t, 80, 24)
			m.textarea.SetValue("keep me")
			esc := tea.KeyMsg{Type: tea.KeyEsc}
			m.handleKey(esc)
			switch interrupt {
			case "key":
				m.handleKey(tea.KeyMsg{Type: tea.KeyLeft})
			case "timeout":
				m.lastEscape = time.Now().Add(-doubleEscapeInterval - time.Second)
			case "modal":
				m.approval = &approvalPrompt{ID: "approval", Tool: "Bash"}
				m.handleKey(esc)
			}
			m.handleKey(esc)
			if m.textarea.Value() != "keep me" {
				t.Fatal("unrelated or expired Escape cleared the draft")
			}
			m.handleKey(esc)
			if m.hasInputDraft() {
				t.Fatal("a fresh double Escape did not clear the draft")
			}
		})
	}
}

func TestDoubleEscapeHandlesCompletionAndImageOnlyDrafts(t *testing.T) {
	for _, text := range []string{"/mo", ""} {
		m := astraModel(t, 80, 24)
		m.textarea.SetValue(text)
		m.inputImages = []protocol.InputImage{clipboardPNG(t)}
		m.refreshCmdSuggest()
		m.handleKey(tea.KeyMsg{Type: tea.KeyEsc})
		if len(m.cmdSug) != 0 || !m.hasInputDraft() {
			t.Fatal("first Escape must dismiss completion and preserve the draft")
		}
		m.handleKey(tea.KeyMsg{Type: tea.KeyEsc})
		if m.hasInputDraft() {
			t.Fatal("second Escape did not clear the draft")
		}
		m.busy = true
		m.handleKey(tea.KeyMsg{Type: tea.KeyEsc})
		if !m.interruptRequested {
			t.Fatal("Escape with an empty composer no longer interrupts")
		}
	}
}

func TestPackedDoubleEscapeRespectsModalFocus(t *testing.T) {
	m := astraModel(t, 80, 24)
	m.textarea.SetValue("keep while approving")
	m.approval = &approvalPrompt{ID: "approval", Tool: "Bash"}
	esc := tea.KeyMsg{Type: tea.KeyEsc, Alt: true}
	m.handleKey(esc)
	if m.approvalActive() || !m.hasInputDraft() {
		t.Fatal("packed Escape must dismiss the modal and preserve the draft")
	}
	m.handleKey(esc)
	if m.hasInputDraft() {
		t.Fatal("packed double Escape did not clear the draft")
	}
}

func TestComposerKeepsBlankGapWithFullTranscript(t *testing.T) {
	for _, width := range []int{40, 80, 120} {
		for _, panel := range []string{"none", "context", "thought"} {
			t.Run(fmt.Sprintf("%d/%s", width, panel), func(t *testing.T) {
				m := astraModel(t, width, 30)
				for i := 0; i < 60; i++ {
					m.items = append(m.items, historyCell{kind: "assistant", text: fmt.Sprintf("output %d", i)})
				}
				m.items = append(m.items, historyCell{kind: "thinking", toolID: "thought", text: strings.Repeat("details\n", 50)})
				m.layout()
				switch panel {
				case "context":
					m.showContextDetail = true
				case "thought":
					m.toggleToolExpanded("thought")
				}
				m.syncViewportHeight()
				rows := strings.Split(stripANSI(m.View()), "\n")
				chrome := m.composeChrome()
				gap := len(rows) - presentationHeight(chrome.footer, width) - presentationHeight(chrome.input, width)
				if gap < 0 || strings.TrimSpace(rows[gap]) != "" {
					t.Fatalf("missing blank row above composer: %q", rows)
				}
				if presentationHeight(chrome.input, width) != presentationHeight(m.renderInput(), width)+2 {
					t.Fatal("two-row gap not reserved in layout")
				}
			})
		}
	}
}

func TestComposerCodexLayout(t *testing.T) {
	for _, width := range []int{24, 40, 80, 120} {
		m := astraModel(t, width, 24)
		m.textarea.Reset()
		m.layout()
		empty := strings.Split(sanitizeANSI(m.renderInput()), "\n")
		if len(empty) != 2 || strings.TrimSpace(empty[1]) != "" {
			t.Fatalf("width %d: want one input row above a trailing blank row: %q", width, empty)
		}
		if !strings.HasPrefix(empty[0], "› Ask CCDP") {
			t.Fatalf("unexpected prompt: %q", empty[0])
		}
		m.textarea.SetValue("first line\n中文第二行\nthird line")
		m.syncInputHeight()
		view := sanitizeANSI(m.renderInput())
		if strings.Count(view, "›") != 1 {
			t.Fatalf("repeated prompt: %q", view)
		}
		for _, line := range strings.Split(view, "\n") {
			if lipgloss.Width(line) != width {
				t.Fatalf("width %d: row has width %d: %q", width, lipgloss.Width(line), line)
			}
		}
		if !strings.Contains(view, "  中文第二行") {
			t.Fatalf("continuation lost gutter: %q", view)
		}
	}
}

func TestComposerBackgroundInheritedByText(t *testing.T) {
	ta := newTextarea()
	for name, style := range map[string]lipgloss.Style{
		"text": ta.FocusedStyle.Text, "placeholder": ta.FocusedStyle.Placeholder,
		"prompt": ta.FocusedStyle.Prompt, "cursor line": ta.FocusedStyle.CursorLine,
	} {
		if style.Inherit(ta.FocusedStyle.Base).GetBackground() != colorInputBackground {
			t.Fatalf("%s does not use composer background", name)
		}
	}
}

func TestDecisionInitialFocusAndDeferredDraft(t *testing.T) {
	m := sugModel()
	m.textarea.SetValue("unfinished draft")
	m.approval = &approvalPrompt{ID: "first", Tool: "Bash", Command: "echo first"}
	if m.selectedApprovalChoice() != 0 || !strings.Contains(m.renderApprovalInline(), "❯ Allow once") {
		t.Fatal("initial approval focus missing")
	}
	m.handleKey(tea.KeyMsg{Type: tea.KeyEsc})
	if m.approvalActive() || !m.composerVisible() || m.textarea.Value() != "unfinished draft" {
		t.Fatal("dismissal must preserve decision and draft")
	}
	m.openPendingDecision()
	if !m.approvalActive() || m.selectedApprovalChoice() != 0 {
		t.Fatal("reopened approval must focus Allow once")
	}
	_, cmd := m.handleKey(tea.KeyMsg{Type: tea.KeyEnter})
	if cmd == nil || !m.approvalPending {
		t.Fatal("explicit selection must submit and stay pending")
	}
	receipt := cmd().(commandReceiptMsg)
	m.approval = &approvalPrompt{ID: "second", Tool: "Bash", Command: "echo second"}
	m.applyReceipt(receipt.receipt, receipt.purpose)
	if m.approval == nil || m.approval.ID != "second" || m.selectedApprovalChoice() != 0 {
		t.Fatal("late receipt must preserve next approval and its initial focus")
	}
}

func TestApprovalReceiptClearsDecisionNoticeWithoutClobberingRuntimeActivity(t *testing.T) {
	m := sugModel()
	m.approval = &approvalPrompt{ID: "first", Tool: "Bash"}
	m.pendingApprovalKey = m.approvalKey()
	m.approvalPending = true
	m.pendingApprovalCommand = "approve-1"
	m.addNotice(Notice{Severity: NoticeDecision, Text: "awaiting approval…", Sticky: true})
	m.setActivity(Activity{SessionID: protocol.SessionID(m.sessionID), Phase: ActivityRunningTool, Label: "正在运行工具"})
	m.applyReceipt(protocol.Receipt{CommandID: "approve-1", SessionID: protocol.SessionID(m.sessionID), Status: protocol.ReceiptApplied}, "approval submitted")
	if m.approval != nil || m.approvalPending {
		t.Fatal("approval should close after its receipt")
	}
	for _, notice := range m.notices {
		if notice.Severity == NoticeDecision {
			t.Fatal("resolved approval notice remained visible")
		}
	}
	if m.activity.Phase != ActivityRunningTool || m.activity.Label != "正在运行工具" {
		t.Fatalf("late receipt replaced runtime activity: %#v", m.activity)
	}
}

func TestDisconnectedDecisionDoesNotBecomePending(t *testing.T) {
	m := sugModel()
	m.watchDisconnected = true
	m.approval = &approvalPrompt{ID: "first", Tool: "Bash"}
	m.selectApprovalChoice(1)
	if _, cmd := m.handleApprovalKey(tea.KeyMsg{Type: tea.KeyEnter}); cmd != nil || m.approvalPending {
		t.Fatal("offline approval must remain retryable")
	}
	m.textarea.SetValue("offline draft")
	if _, cmd := m.submit(); cmd != nil || m.textarea.Value() != "offline draft" {
		t.Fatal("offline input must remain in composer")
	}
	if cmd := m.requestInterrupt(); cmd != nil || m.interruptRequested {
		t.Fatal("offline interruption must not become permanently pending")
	}
}

func TestReconnectIsBoundedAndScoped(t *testing.T) {
	m := sugModel()
	for i := 1; i <= 5; i++ {
		if m.scheduleReconnect() == nil || m.watchRetry != i {
			t.Fatalf("retry %d not scheduled", i)
		}
	}
	if m.scheduleReconnect() != nil {
		t.Fatal("automatic retries must be bounded")
	}
	if _, cmd := m.update(reconnectMsg{sessionID: "other", generation: m.watchGeneration}); cmd != nil {
		t.Fatal("stale session retry must not attach")
	}
	if _, cmd := m.update(reconnectMsg{sessionID: m.sessionID, generation: m.watchGeneration}); cmd == nil {
		t.Fatal("current session retry must attach")
	} else {
		m.handleWatchOpened(cmd().(watchOpenedMsg))
	}
	if m.client.(*recordingClient).submitCount() != 0 {
		t.Fatal("reconnect must never replay commands")
	}
	if m.subscription != nil {
		_ = m.subscription.Close()
	}
}

func TestBottomPaneApprovalDimensions(t *testing.T) {
	for _, size := range [][2]int{{120, 40}, {80, 24}, {40, 16}, {24, 12}} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			m := astraModel(t, size[0], size[1])
			m.approval = &approvalPrompt{ID: "long", Tool: "Bash", Command: strings.Repeat("中英文 very long command\n", 40) + "END_SENTINEL"}
			m.layout()
			m.handleApprovalKey(tea.KeyMsg{Type: tea.KeyEnd})
			view := m.View()
			if m.renderInput() != "" {
				t.Fatal("approval must replace composer")
			}
			if !strings.Contains(view, "END_SENTINEL") || !strings.Contains(view, "confirm") {
				t.Fatalf("review end and controls must stay visible: %q", view)
			}
			if lipgloss.Height(view) > size[1] || lipgloss.Width(view) > size[0] {
				t.Fatalf("frame overflow: %dx%d", lipgloss.Width(view), lipgloss.Height(view))
			}
		})
	}
}

func TestQuitRunningRequiresExplicitConfirmation(t *testing.T) {
	m := sugModel()
	m.busy = true
	m.textarea.SetValue("draft")
	if m.requestQuit() != nil || !m.exitConfirm {
		t.Fatal("running work requires confirmation")
	}
	if _, cmd := m.handleKey(tea.KeyMsg{Type: tea.KeyEnter}); cmd != nil {
		t.Fatal("Enter must not confirm exit")
	}
	m.handleKey(tea.KeyMsg{Type: tea.KeyEsc})
	if m.exitConfirm || m.textarea.Value() != "draft" {
		t.Fatal("cancel exit must preserve draft")
	}
}

func TestBusyTabQueuesFollowup(t *testing.T) {
	m := sugModel()
	m.busy = true
	m.textarea.SetValue("next turn")
	_, cmd := m.handleKey(tea.KeyMsg{Type: tea.KeyTab})
	if cmd == nil {
		t.Fatal("expected submission")
	}
	cmd()
	client := m.client.(*recordingClient)
	if len(client.submits) != 1 || client.submits[0].Input.Strategy != protocol.InputFollowup {
		t.Fatal("followup must use protocol strategy")
	}
}

func TestCommandCompletionOverlaysWithoutMovingHistory(t *testing.T) {
	for _, width := range []int{40, 80, 200} {
		m := astraModel(t, width, 30)
		m.items = nil
		for i := 0; i < 50; i++ {
			m.items = append(m.items, historyCell{kind: "assistant", text: fmt.Sprintf("RECORD_%02d", i)})
		}
		m.textarea.SetValue("/")
		m.layout()
		before := strings.Split(sanitizeANSI(m.View()), "\n")
		height, offset := m.viewport.Height, m.viewport.YOffset
		m.refreshCmdSuggest()
		m.syncViewportHeight()
		if m.viewport.Height != height || m.viewport.YOffset != offset {
			t.Fatal("opening completion resized or scrolled history")
		}
		chrome := m.composeChrome()
		footerHeight := presentationHeight(chrome.footer, width)
		bottom := m.height - presentationHeight(m.renderInput(), width) - footerHeight
		top := bottom - presentationHeight(chrome.surface, width)
		after := strings.Split(sanitizeANSI(m.View()), "\n")
		for row := range before {
			if row >= top && row < bottom {
				continue
			}
			if before[row] != after[row] {
				t.Fatalf("width %d: row %d moved outside overlay (top=%d bottom=%d)", width, row, top, bottom)
			}
		}
		m.handleKey(tea.KeyMsg{Type: tea.KeyEsc})
		m.syncViewportHeight()
		restored := strings.Split(sanitizeANSI(m.View()), "\n")
		for i := 0; i < bottom; i++ {
			if restored[i] != before[i] {
				t.Fatalf("closing completion did not restore row %d", i)
			}
		}
	}
}

func TestExternalEditorReturnsDraftToOriginalSession(t *testing.T) {
	m, _ := routingTestModel()
	m = switchRoutingTest(t, m, "child")
	m.textarea.SetValue("child unsent draft")
	m = switchRoutingTest(t, m, "root")
	m.textarea.SetValue("root draft")
	navigate := m.openAgentView("child")

	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	t.Setenv("VISUAL", "/usr/bin/true")
	if m.openExternalEditor() == nil {
		t.Fatal("editor unavailable")
	}
	files, err := filepath.Glob(filepath.Join(dir, "ccdp-draft-*.md"))
	if err != nil || len(files) != 1 {
		t.Fatalf("staged files=%v error=%v", files, err)
	}
	if err := os.WriteFile(files[0], []byte("edited root draft"), 0600); err != nil {
		t.Fatal(err)
	}
	msg := editorFinishedMsg{path: files[0], sessionID: m.sessionID, generation: m.attachmentGeneration}
	next, _ := m.Update(navigate())
	m = modelValue(t, next)
	next, _ = m.Update(agentViewResetMsg{generation: m.routing.generation})
	m = modelValue(t, next)
	next, _ = m.Update(msg)
	m = modelValue(t, next)
	if m.textarea.Value() != "child unsent draft" {
		t.Fatal("root edit replaced the child draft")
	}
	m = switchRoutingTest(t, m, "root")
	defer m.Close()
	if m.textarea.Value() != "edited root draft" {
		t.Fatal("edited root draft was lost")
	}
	if _, err := os.Stat(msg.path); !os.IsNotExist(err) {
		t.Fatal("editor staging file was not removed")
	}
}

func TestExternalEditorOldAttachmentCannotOverwriteDraft(t *testing.T) {
	m, _ := routingTestModel()
	defer m.Close()
	path := filepath.Join(t.TempDir(), "draft.md")
	if err := os.WriteFile(path, []byte("old attachment draft"), 0600); err != nil {
		t.Fatal(err)
	}
	msg := editorFinishedMsg{path: path, sessionID: m.sessionID, generation: m.attachmentGeneration}
	m.attachmentGeneration++
	m.textarea.SetValue("new attachment draft")
	m.closeExternalEditor(msg)
	if m.textarea.Value() != "new attachment draft" {
		t.Fatal("stale editor return replaced the current attachment draft")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("stale editor staging file was not removed")
	}
}

func TestExternalEditorSurvivesWorkspaceState(t *testing.T) {
	m, _ := routingTestModel()
	defer m.Close()
	m.textarea.SetValue("original draft")
	path := filepath.Join(t.TempDir(), "draft.md")
	if err := os.WriteFile(path, []byte("edited draft"), 0600); err != nil {
		t.Fatal(err)
	}
	msg := editorFinishedMsg{path: path, sessionID: m.sessionID, generation: m.attachmentGeneration}
	m = applyTestWorkspaceState(t, m)
	next, _ := m.Update(msg)
	m = modelValue(t, next)
	if m.textarea.Value() != "edited draft" {
		t.Fatal("workspace state discarded the edited draft")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("editor staging file was not removed")
	}
}
