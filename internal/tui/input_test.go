package tui

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"ccdp/internal/protocol"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

func runeKey(s string) tea.KeyMsg {
	return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(s)}
}

// ctrl+r opens reverse search; typing filters newest-first; Enter recalls the
// match into the composer without submitting; Esc cancels.
func TestHistorySearchRecallAndCancel(t *testing.T) {
	m := astraModel(t, 80, 24)
	m.history = []string{"fix the footer", "add a test", "fix the header"}
	m.historyIdx = len(m.history)

	m.handleKey(tea.KeyMsg{Type: tea.KeyCtrlR})
	if m.histSearch == nil {
		t.Fatal("ctrl+r did not open reverse search")
	}
	// Empty query previews the most recent entry.
	if got := m.historySearchSelected(); got != "fix the header" {
		t.Fatalf("default match = %q, want newest entry", got)
	}
	m.handleKey(runeKey("footer"))
	if got := m.historySearchSelected(); got != "fix the footer" {
		t.Fatalf("query 'footer' matched %q", got)
	}
	m.handleKey(runeKey("zzz"))
	if got := m.historySearchSelected(); got != "" {
		t.Fatalf("no-match query should select nothing, got %q", got)
	}
	if !strings.Contains(sanitizeANSI(m.renderHistorySearch()), "no match") {
		t.Fatalf("prompt should report no match:\n%s", sanitizeANSI(m.renderHistorySearch()))
	}
	// Backspace back to a real query, then Enter recalls it.
	for i := 0; i < 3; i++ {
		m.handleKey(tea.KeyMsg{Type: tea.KeyBackspace})
	}
	m.handleKey(tea.KeyMsg{Type: tea.KeyEnter})
	if m.histSearch != nil {
		t.Fatal("Enter should close reverse search")
	}
	if got := m.textarea.Value(); got != "fix the footer" {
		t.Fatalf("recalled draft = %q, want 'fix the footer'", got)
	}

	// Esc cancels without touching the draft.
	m.handleKey(tea.KeyMsg{Type: tea.KeyCtrlR})
	m.handleKey(tea.KeyMsg{Type: tea.KeyEsc})
	if m.histSearch != nil {
		t.Fatal("Esc should cancel reverse search")
	}
	if got := m.textarea.Value(); got != "fix the footer" {
		t.Fatalf("cancel changed the draft: %q", got)
	}
}

// ctrl+r is a no-op when there is no history to search.
func TestHistorySearchNoHistory(t *testing.T) {
	m := astraModel(t, 80, 24)
	m.history = nil
	m.handleKey(tea.KeyMsg{Type: tea.KeyCtrlR})
	if m.histSearch != nil {
		t.Fatal("reverse search opened with empty history")
	}
}

func TestTrailingToken(t *testing.T) {
	cases := map[string]string{
		"":                "",
		"hello":           "hello",
		"explain @src/ma": "@src/ma",
		"a b\tc":          "c",
		"multi\n@tok":     "@tok",
		"trailing space ": "",
	}
	for in, want := range cases {
		if got := trailingToken(in); got != want {
			t.Errorf("trailingToken(%q) = %q, want %q", in, got, want)
		}
	}
}

// @-completion lists one directory level, filters by prefix, sorts directories
// first, and drills into a selected directory.
func TestFileMentionCompletion(t *testing.T) {
	root := t.TempDir()
	mustMkdir := func(p string) { os.MkdirAll(filepath.Join(root, p), 0o755) }
	mustMkdir("internal/tui")
	mustMkdir("internal/agent")
	os.WriteFile(filepath.Join(root, "internal", "agent", "agent.go"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(root, "internal", "notes.md"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(root, "README.md"), []byte("x"), 0o644)

	m := astraModel(t, 80, 24)
	m.workspace = root

	// Typing "@internal/" lists that directory, directories first.
	m.textarea.SetValue("explain @internal/")
	m.textarea.CursorEnd()
	m.refreshFileMention()
	if m.fileMention == nil {
		t.Fatal("@internal/ did not open completion")
	}
	labels := make([]string, 0, len(m.fileMention.items))
	for _, it := range m.fileMention.items {
		labels = append(labels, it.label)
	}
	if strings.Join(labels, ",") != "agent/,tui/,notes.md" {
		t.Fatalf("unexpected listing order: %v", labels)
	}

	// Accepting the first (directory) candidate drills in.
	m.busy = true
	if _, cmd := m.handleKey(tea.KeyMsg{Type: tea.KeyTab}); cmd != nil {
		t.Fatal("Tab must complete the path without queueing the draft")
	}
	if got := m.textarea.Value(); got != "explain @internal/agent/" {
		t.Fatalf("drill-in value = %q", got)
	}
	if m.fileMention == nil {
		t.Fatal("directory accept should reopen completion for drill-in")
	}

	// A prefix filters the listing.
	m.textarea.SetValue("@READ")
	m.textarea.CursorEnd()
	m.refreshFileMention()
	if m.fileMention == nil || len(m.fileMention.items) != 1 || m.fileMention.items[0].label != "README.md" {
		t.Fatalf("prefix filter failed: %#v", m.fileMention)
	}
	m.acceptFileMention()
	if got := m.textarea.Value(); got != "@README.md" {
		t.Fatalf("file accept value = %q", got)
	}
	if m.fileMention != nil {
		t.Fatal("file accept should close completion")
	}
}

// A mention that resolves to nothing leaves the popup closed.
func TestFileMentionNoMatch(t *testing.T) {
	m := astraModel(t, 80, 24)
	m.workspace = t.TempDir()
	m.textarea.SetValue("@does-not-exist")
	m.textarea.CursorEnd()
	m.refreshFileMention()
	if m.fileMention != nil {
		t.Fatal("popup opened for a non-existent path")
	}
}

// closeExternalEditor folds the edited file back into the composer, trims the
// trailing newline editors add, and removes the staging file.
func TestCloseExternalEditor(t *testing.T) {
	m := astraModel(t, 80, 24)
	f, err := os.CreateTemp("", "ccdp-draft-*.md")
	if err != nil {
		t.Fatal(err)
	}
	path := f.Name()
	f.WriteString("line one\nline two\n")
	f.Close()

	m.closeExternalEditor(editorFinishedMsg{path: path})
	if got := m.textarea.Value(); got != "line one\nline two" {
		t.Fatalf("draft = %q, want trailing newline trimmed", got)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("staging file was not removed: %v", err)
	}
}

// A failed editor exit keeps the existing draft and cleans up the temp file.
func TestCloseExternalEditorError(t *testing.T) {
	m := astraModel(t, 80, 24)
	m.textarea.SetValue("keep me")
	f, _ := os.CreateTemp("", "ccdp-draft-*.md")
	path := f.Name()
	f.Close()
	m.closeExternalEditor(editorFinishedMsg{path: path, err: os.ErrPermission})
	if got := m.textarea.Value(); got != "keep me" {
		t.Fatalf("draft changed on editor error: %q", got)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("staging file was not removed on error: %v", err)
	}
}

// externalEditor honours $VISUAL over $EDITOR and splits extra arguments.
func TestExternalEditorResolution(t *testing.T) {
	t.Setenv("VISUAL", "code --wait")
	t.Setenv("EDITOR", "nano")
	name, args := externalEditor()
	if name != "code" || strings.Join(args, " ") != "--wait" {
		t.Fatalf("VISUAL should win: %q %v", name, args)
	}
	t.Setenv("VISUAL", "")
	name, args = externalEditor()
	if name != "nano" || len(args) != 0 {
		t.Fatalf("EDITOR fallback failed: %q %v", name, args)
	}
}

func TestInputOperationMatchesIdentityNotRepeatedText(t *testing.T) {
	for _, text := range []string{"你好", "继续", ""} {
		t.Run(text, func(t *testing.T) {
			m := astraModel(t, 80, 24)
			m.registerOperation(protocol.NewSubmitInput("new-command", "acceptance-root", "new-input", text, protocol.InputSteer), "message")
			old := protocol.TranscriptItem{ID: protocol.InputMessageID("old-input"), Kind: "user", TurnID: "1", Text: text}
			m.associateInputOperationsFromSnapshot(protocol.SessionView{Transcript: []protocol.TranscriptItem{old}})
			m.finishInputOperations("1", protocol.TurnSucceeded, "")
			if op := m.operations["new-command"]; !op.Active() || op.TurnID != "" {
				t.Fatalf("old input claimed new operation: %+v", op)
			}
			current := protocol.TranscriptItem{ID: protocol.InputMessageID("new-input"), Kind: "user", TurnID: "2", Text: "transformed or truncated text"}
			m.associateInputOperationsFromSnapshot(protocol.SessionView{Transcript: []protocol.TranscriptItem{old, current}})
			m.finishInputOperations("2", protocol.TurnSucceeded, "")
			if op := m.operations["new-command"]; op.Active() {
				t.Fatalf("operation still pending: %+v", op)
			}
		})
	}
}

func TestInputEventMatchesIdentityWithChangedText(t *testing.T) {
	m := astraModel(t, 80, 24)
	m.registerOperation(protocol.NewSubmitInput("new-command", "acceptance-root", "new-input", "", protocol.InputSteer), "message")
	for _, id := range []string{"", protocol.InputMessageID("other-input")} {
		m.associateInputOperationFromEvent(protocol.EventView{Kind: protocol.EventUserMessage, MessageID: id, TurnID: "1"})
		if m.operations["new-command"].TurnID != "" {
			t.Fatalf("input without matching identity claimed operation: %q", id)
		}
	}
	m.associateInputOperationFromEvent(protocol.EventView{Kind: protocol.EventUserMessage, MessageID: protocol.InputMessageID("new-input"), TurnID: "2", Text: "image locator"})
	m.finishInputOperations("2", protocol.TurnSucceeded, "")
	if m.operations["new-command"].Active() {
		t.Fatal("image submission still pending")
	}
}

func TestReviewUnicodeReverseSearchBackspace(t *testing.T) {
	m := sugModel()
	m.history = []string{"中文"}
	m.startHistorySearch()
	m.handleHistorySearchKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("中文")})
	m.handleHistorySearchKey(tea.KeyMsg{Type: tea.KeyBackspace})
	if !utf8.ValidString(m.histSearch.query) || m.histSearch.query != "中" {
		t.Fatalf("backspace query=%q valid=%v, want 中", m.histSearch.query, utf8.ValidString(m.histSearch.query))
	}
}

func TestReviewInputHistoryRestoresUnsentDraft(t *testing.T) {
	m := sugModel()
	m.history = []string{"old sent input"}
	m.historyIdx = len(m.history)
	m.textarea.SetValue("unsent draft")
	m.historyPrev()
	m.historyNext()
	if m.textarea.Value() != "unsent draft" {
		t.Fatalf("draft after up/down=%q", m.textarea.Value())
	}
}

func TestReviewQuestionPageScrollMovesLongBody(t *testing.T) {
	m := sugModel()
	m.width, m.height = 24, 12
	request := uiQuestionRequest()
	request.Questions[0].Question = strings.Repeat("Long question details. ", 40)
	m.setQuestion(request)
	before := m.renderQuestionInline()
	m.handleQuestionKey(tea.KeyMsg{Type: tea.KeyPgDown})
	after := m.renderQuestionInline()
	if before == after {
		t.Fatal("PgDown did not change visible question body")
	}
}

func TestFollowupStaysByComposerUntilConsumed(t *testing.T) {
	m := sugModel()
	m.width, m.height, m.busy = 80, 24, true
	m.textarea.SetValue("queued-next-request")
	_, cmd := m.handleKey(tea.KeyMsg{Type: tea.KeyTab})
	if cmd == nil || m.textarea.Value() != "" {
		t.Fatal("Tab did not submit and clear the composer")
	}
	id := m.operations[m.latestOperation].InputID
	checkPending := func() {
		t.Helper()
		m.layout()
		if got := m.visiblePendingInputs(); len(got) != 1 || got[0].ID != id {
			t.Fatalf("pending preview missing/duplicated: %+v", got)
		}
		if !strings.Contains(m.composeChrome().input, "queued-next-request") || strings.Count(m.View(), "queued-next-request") != 1 {
			t.Fatal("queued text must stay in composer chrome exactly once")
		}
		for _, cell := range m.items {
			if strings.Contains(cell.text, "queued-next-request") {
				t.Fatal("queued input entered scrollable transcript")
			}
		}
	}
	checkPending() // Includes the interval before the first receipt/snapshot.
	snapshot := m.snapshot
	snapshot.Busy, snapshot.Phase = true, protocol.PhaseStreaming
	snapshot.PendingInputs = []protocol.InputView{{ID: id, Text: "queued-next-request", Strategy: protocol.InputFollowup}}
	m.applySnapshot(snapshot)
	m.applyReceipt(protocol.Receipt{CommandID: m.latestOperation, SessionID: snapshot.SessionID, Status: protocol.ReceiptScheduled}, "message submitted")
	m.textarea.SetValue("new draft")
	for i := 0; i < 30; i++ {
		m.handleProtocolEvent(protocol.EventView{Kind: protocol.EventStream, Text: "more output", Transcript: &protocol.TranscriptItem{
			ID: fmt.Sprintf("output-%d", i), Kind: "assistant", TurnID: "turn-1", Text: "more output", Status: "completed",
		}})
	}
	m.handleProtocolEvent(protocol.EventView{Kind: protocol.EventTurnDone, TurnID: "turn-1"})
	checkPending() // Clearing notices and finishing the old turn cannot hide it.
	m.handleProtocolEvent(protocol.EventView{Kind: protocol.EventUserMessage, MessageID: protocol.InputMessageID(id), TurnID: "turn-2", Text: "queued-next-request"})
	if got := m.visiblePendingInputs(); len(got) != 0 {
		t.Fatalf("consumed input remained pinned ahead of snapshot: %+v", got)
	}
	last := m.items[len(m.items)-1]
	if last.messageID != protocol.InputMessageID(id) || last.turnID != "turn-2" || m.textarea.Value() != "new draft" {
		t.Fatalf("input misplaced or new draft overwritten: %+v", last)
	}
	// A late scheduled receipt cannot resurrect the consumed preview.
	m.applyReceipt(protocol.Receipt{CommandID: m.latestOperation, SessionID: snapshot.SessionID, Status: protocol.ReceiptScheduled, Revision: protocol.Revision{LogSeq: 9}}, "message submitted")
	if len(m.visiblePendingInputs()) != 0 {
		t.Fatal("late receipt resurrected consumed input")
	}
}

func TestPendingInputsRestoredFromSnapshotAndFitFrame(t *testing.T) {
	for _, size := range [][2]int{{24, 12}, {40, 16}, {80, 24}, {120, 40}} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			m := astraModel(t, size[0], size[1])
			snapshot := m.snapshot
			for i := 0; i < 5; i++ {
				snapshot.PendingInputs = append(snapshot.PendingInputs, protocol.InputView{ID: protocol.InputID(fmt.Sprint(i)), Strategy: protocol.InputFollowup, Text: strings.Repeat("中文长消息\n", 30)})
			}
			m.applySnapshot(snapshot)
			m.layout()
			view := m.View()
			if len(m.visiblePendingInputs()) != 5 || !strings.Contains(view, "follow_up") || !strings.Contains(view, "draft") {
				t.Fatalf("restored queue or composer missing: %q", view)
			}
			if lipgloss.Width(view) > size[0] || lipgloss.Height(view) > size[1] {
				t.Fatalf("pending queue overflowed %v", size)
			}
			snapshot.PendingInputs = nil
			m.applySnapshot(snapshot)
			if m.renderPendingInputs() != "" {
				t.Fatal("cleared runtime queue remained visible")
			}
		})
	}
}

func TestRejectedFollowupRestoresDraftWithoutPendingPreview(t *testing.T) {
	m := sugModel()
	m.busy = true
	m.textarea.SetValue("rejected draft")
	m.handleKey(tea.KeyMsg{Type: tea.KeyTab})
	m.applyReceipt(protocol.Receipt{CommandID: m.latestOperation, SessionID: protocol.SessionID(m.sessionID), Status: protocol.ReceiptRejected}, "")
	if len(m.visiblePendingInputs()) != 0 || m.textarea.Value() != "rejected draft" {
		t.Fatal("rejected input should only return to the composer")
	}
}

func TestConsumedInputStaysClearedAfterTurnFailure(t *testing.T) {
	for _, terminal := range []string{"error event", "failed snapshot", "cancelled snapshot"} {
		for _, nextDraft := range []string{"", "next message"} {
			t.Run(terminal+"/draft="+nextDraft, func(t *testing.T) {
				m := sugModel()
				client := m.client.(*recordingClient)
				m.textarea.SetValue("sent message")
				m.inputImages = []protocol.InputImage{clipboardPNG(t)}
				_, submit := m.submit()
				_ = submit()
				sent := client.submits[0]
				if m.textarea.Value() != "" || len(m.inputImages) != 0 {
					t.Fatal("submit did not clear composer")
				}
				m.applyReceipt(protocol.Receipt{CommandID: sent.ID, SessionID: sent.SessionID, Status: protocol.ReceiptScheduled}, "")
				m.handleProtocolEvent(protocol.EventView{Kind: protocol.EventUserMessage, SessionID: sent.SessionID, MessageID: protocol.InputMessageID(sent.Input.ID), TurnID: "1", Text: "sent message"})
				m.textarea.SetValue(nextDraft)
				if nextDraft != "" {
					m.inputImages = []protocol.InputImage{clipboardPNG(t)}
				}
				if terminal == "error event" {
					m.handleProtocolEvent(protocol.EventView{Kind: protocol.EventError, SessionID: sent.SessionID, TurnID: "1", Error: "LLM error: 401 Unauthorized"})
					m.handleProtocolEvent(protocol.EventView{Kind: protocol.EventTurnDone, SessionID: sent.SessionID, TurnID: "1"})
				} else {
					snapshot := m.snapshot
					snapshot.SessionID = sent.SessionID
					snapshot.Phase, snapshot.Busy = protocol.PhaseIdle, false
					outcome := protocol.TurnFailed
					if terminal == "cancelled snapshot" {
						outcome = protocol.TurnCancelled
					}
					snapshot.LastTurn = &protocol.TurnOutcome{TurnID: "turn-1", Status: outcome, Error: "401 Unauthorized"}
					m.applySnapshot(snapshot)
				}
				// Delayed command acknowledgements cannot restore or resurrect this input.
				m.applyReceipt(protocol.Receipt{CommandID: sent.ID, SessionID: sent.SessionID, Status: protocol.ReceiptScheduled}, "")
				if m.textarea.Value() != nextDraft {
					t.Fatalf("sent message restored over composer: %q", m.textarea.Value())
				}
				wantImages := 0
				if nextDraft != "" {
					wantImages = 1
				}
				if len(m.inputImages) != wantImages {
					t.Fatalf("composer attachments changed: %d", len(m.inputImages))
				}
				if m.pendingSubmissionCount() != 0 || m.pendingSubmissionCount() != 0 || m.inputRetry != nil {
					t.Fatal("consumed input retained as pending/retry")
				}
				if op := m.operations[sent.ID]; op.Active() {
					t.Fatal("turn did not close input operation")
				}
				// Re-entering the same text intentionally starts a fresh message.
				m.textarea.SetValue("sent message")
				_, again := m.submit()
				_ = again()
				if client.submits[len(client.submits)-1].ID == sent.ID {
					t.Fatal("new message reused consumed command ID")
				}
			})
		}
	}
}

func TestUnrecognizedSlashInputSubmitsLiteralMessage(t *testing.T) {
	inputs := []string{
		"//",
		"//help",
		"// we may only commit an entry from our own term\n    last := rf.lastLogIndex()\n    我看代码里还有啊",
		"  // preserve indentation\n    return false\n  ",
		"/* block comment */",
		"/unknown please explain this",
		"/unknown Bob's example",
		"/usr/bin/go test ./...",
		"/model \"unterminated",
		"/model trailing\\",
		"/\n",
	}
	for _, input := range inputs {
		for _, mode := range []struct {
			name     string
			busy     bool
			key      tea.KeyType
			strategy protocol.InputStrategy
		}{{"idle", false, tea.KeyEnter, protocol.InputSteer}, {"steer", true, tea.KeyEnter, protocol.InputSteer}, {"followup", true, tea.KeyTab, protocol.InputFollowup}} {
			t.Run(mode.name+"/"+input, func(t *testing.T) {
				m := sugModel()
				m.busy = mode.busy
				m.textarea.SetValue(input)
				m.refreshCmdSuggest()
				images := []protocol.InputImage{clipboardPNG(t)}
				m.inputImages = images
				_, cmd := m.handleKey(tea.KeyMsg{Type: mode.key})
				if cmd == nil {
					t.Fatalf("input was not submitted: %q", noticeText(m))
				}
				_ = cmd()
				client := m.client.(*recordingClient)
				if len(client.submits) != 1 || client.submits[0].Type != protocol.CommandSubmitInput {
					t.Fatalf("expected one ordinary message, got %#v", client.submits)
				}
				sent := client.submits[0].Input
				if sent.Text != input || sent.Strategy != mode.strategy || !reflect.DeepEqual(sent.Images, images) {
					t.Fatalf("message changed: %#v", sent)
				}
				if m.textarea.Value() != "" || len(m.inputImages) != 0 || len(m.history) != 1 || m.history[0] != input {
					t.Fatalf("draft/history not handled as a normal submission: %q / %#v", m.textarea.Value(), m.history)
				}
				for _, item := range m.items {
					if item.kind == "command" || item.kind == "error" {
						t.Fatalf("literal message produced command feedback: %#v", item)
					}
				}
			})
		}
	}
}

func TestUnrecognizedSlashInputRespectsDraftGuards(t *testing.T) {
	for _, guard := range []string{"disconnected", "expired images"} {
		t.Run(guard, func(t *testing.T) {
			m := sugModel()
			m.textarea.SetValue("// keep this draft")
			m.watchDisconnected = guard == "disconnected"
			m.missingHistoryImages = guard == "expired images"
			_, cmd := m.submit()
			if cmd != nil || m.textarea.Value() != "// keep this draft" || len(m.history) != 0 || noticeText(m) == "" {
				t.Fatalf("ordinary input guard bypassed: draft=%q, notice=%q", m.textarea.Value(), noticeText(m))
			}
		})
	}
}

func TestUnrecognizedSlashInputInChildSession(t *testing.T) {
	m, directory := routingTestModel()
	m = switchRoutingTest(t, m, "child")
	m.textarea.SetValue("// explain this code")
	_, cmd := m.submit()
	if cmd == nil {
		t.Fatalf("child message treated as a root command: %s", noticeText(&m))
	}
	_ = cmd()
	sent := directory.clients["child"].submits
	if len(sent) != 1 || sent[0].Input == nil || sent[0].Input.Text != "// explain this code" {
		t.Fatalf("message not routed to child: %#v", sent)
	}
}

func TestRecognizedSlashCommandsStillExecute(t *testing.T) {
	t.Run("builtin", func(t *testing.T) {
		m := sugModel()
		m.textarea.SetValue("  /MODEL \"test model\"  ")
		_, cmd := m.submit()
		if cmd == nil {
			t.Fatal("model command not scheduled")
		}
		_ = cmd()
		sent := m.client.(*recordingClient).submits
		if len(sent) != 1 || sent[0].Model == nil || sent[0].Model.Model != "test model" {
			t.Fatalf("builtin became ordinary text: %#v", sent)
		}
	})
	t.Run("alias", func(t *testing.T) {
		m := sugModel()
		m.textarea.SetValue("/?")
		m.submit()
		if len(m.client.(*recordingClient).submits) != 0 || len(m.items) != 2 || m.items[1].kind != "system" || !strings.Contains(m.items[1].text, "ccdp commands") {
			t.Fatal("help alias was not executed")
		}
	})
	t.Run("literal goal", func(t *testing.T) {
		m := sugModel()
		m.textarea.SetValue("/goal fix Bob's test")
		_, cmd := m.submit()
		if cmd == nil {
			t.Fatal("goal command not scheduled")
		}
		_ = cmd()
		sent := m.client.(*recordingClient).submits
		if len(sent) != 1 || sent[0].Goal == nil || sent[0].Goal.Objective != "fix Bob's test" {
			t.Fatalf("literal goal became ordinary text: %#v", sent)
		}
	})
	t.Run("custom", func(t *testing.T) {
		m := sugModel()
		path := filepath.Join(t.TempDir(), "triage.md")
		if err := os.WriteFile(path, []byte("Inspect $ARGUMENTS"), 0600); err != nil {
			t.Fatal(err)
		}
		m.customCmds = []customCommand{{name: "triage", path: path, source: "project"}}
		m.textarea.SetValue("/TRIAGE \"some file.go\"")
		_, cmd := m.submit()
		applyCustomCommandTeaCmd(t, m, cmd)
		sent := m.client.(*recordingClient).submits
		if len(sent) != 1 || sent[0].Input == nil || !strings.Contains(sent[0].Input.Text, "Inspect some file.go") {
			t.Fatalf("custom command not expanded: %#v", sent)
		}
	})
}

func TestSlashCompletionDoesNotCaptureCommentsOrWhitespace(t *testing.T) {
	for _, input := range []string{"//", "//help", "/\n", "/\u3000", "/model\n", "/usr/bin/go"} {
		m := sugModel()
		m.textarea.SetValue(input)
		m.refreshCmdSuggest()
		if len(m.cmdSug) != 0 {
			t.Errorf("%q opened command completion: %v", input, m.cmdSug)
		}
	}
}

// Unit tests inspect the pure planner; terminal_host and PTY tests exercise
// production delivery and acknowledgment separately.
func planTestHistory(m *Model) tea.Cmd { return m.planHistory() }
