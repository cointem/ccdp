package tui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"ccdp/internal/protocol"
	tea "github.com/charmbracelet/bubbletea"
)

func TestTerminalBarrierWaitsForCompleteUnderlyingWrite(t *testing.T) {
	var output bytes.Buffer
	host := NewTerminalHost(&output)
	_, marker, done := host.barrier()
	input := "history\r\n" + marker + "draft"
	for i := range input {
		if _, err := host.Write([]byte(input[i : i+1])); err != nil {
			t.Fatal(err)
		}
		if i < len("history\r\n")+len(marker)-1 {
			select {
			case <-done:
				t.Fatal("acknowledged before barrier reached writer")
			default:
			}
		}
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if output.String() != "history\r\ndraft" {
		t.Fatalf("leaked marker or lost bytes: %q", output.String())
	}
}

type shortTerminalWriter struct{}

func (shortTerminalWriter) Write(p []byte) (int, error) { return 0, nil }
func TestTerminalWriteFailureIsNotAcknowledgedAsSuccess(t *testing.T) {
	h := NewTerminalHost(shortTerminalWriter{})
	_, marker, done := h.barrier()
	if _, err := h.Write([]byte("history" + marker)); !errors.Is(err, io.ErrShortWrite) {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, io.ErrShortWrite) {
		t.Fatal(err)
	}
}

type hostProbe struct {
	host *TerminalHost
	ack  bool
	err  error
}

func (m hostProbe) Init() tea.Cmd {
	model := Model{terminal: m.host}
	return model.printHistory(inlinePrintMsg{generation: 1, batch: 1, text: "HISTORY_ONCE"})
}
func (m hostProbe) View() string { return "› draft" }
func (m hostProbe) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	if ack, ok := msg.(inlinePrintedMsg); ok {
		m.ack = true
		m.err = ack.err
		return m, tea.Quit
	}
	return m, nil
}
func TestBubbleTeaBackendAcknowledgesActualHistoryWrite(t *testing.T) {
	var output bytes.Buffer
	h := NewTerminalHost(&output)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	p := tea.NewProgram(hostProbe{host: h}, tea.WithContext(ctx), tea.WithInput(nil), tea.WithOutput(h), tea.WithoutSignalHandler())
	model, err := p.Run()
	if err != nil {
		t.Fatal(err)
	}
	result := model.(hostProbe)
	if !result.ack || result.err != nil {
		t.Fatalf("missing write acknowledgment: %#v", result)
	}
	if strings.Count(output.String(), "HISTORY_ONCE") != 1 || strings.Contains(output.String(), "ccdp-") {
		t.Fatalf("bad terminal output: %q", output.String())
	}
}

func TestHistoryLedgerCommitsOnlyMatchingWriteAcknowledgment(t *testing.T) {
	m := inlineTestModel()
	m.routing = &sessionRouting{generation: 4}
	m.terminal = NewTerminalHost(io.Discard)
	m.inline.forgetAll()
	m.inline.prime(nil)
	m.inline.showBaseline = false
	m.items = []historyCell{{kind: "user", messageID: "u1", text: "hello"}}
	cmd := m.flushInline()
	if cmd == nil || m.delivery.pending == nil {
		t.Fatal("missing prepared batch")
	}
	if m.inline.seen(m.items[0], 0) {
		t.Fatal("marked committed before write")
	}
	msg := cmd().(inlinePrintMsg)
	if err := m.acknowledgeHistory(inlinePrintedMsg{generation: 3, batch: msg.batch}); err != nil {
		t.Fatal(err)
	}
	if m.inline.seen(m.items[0], 0) {
		t.Fatal("stale ack committed history")
	}
	if m.flushInline() != nil {
		t.Fatal("duplicate pending batch")
	}
	if err := m.acknowledgeHistory(inlinePrintedMsg{generation: 4, batch: msg.batch}); err != nil {
		t.Fatal(err)
	}
	if !m.inline.seen(m.items[0], 0) || m.delivery.pending != nil {
		t.Fatal("matching ack did not commit")
	}
}

// Force OS-style short reads through Bubble Tea's real input parser, rather
// than fabricating the KeyMsgs whose shape depends on the read boundary.
type terminalChunkReader struct{ chunks []string }

func (r *terminalChunkReader) Read(p []byte) (int, error) {
	if len(r.chunks) == 0 {
		return 0, io.EOF
	}
	n := copy(p, r.chunks[0])
	r.chunks[0] = r.chunks[0][n:]
	if r.chunks[0] == "" {
		r.chunks = r.chunks[1:]
	}
	return n, nil
}

func TestTerminalSplitMouseDoesNotEnterComposer(t *testing.T) {
	const report = "\x1b[<65;62;14M"
	for split := 1; split < len(report); split++ {
		t.Run(report[:split], func(t *testing.T) {
			m := NewWithClient(nil, t.TempDir(), false)
			m.textarea.SetValue("draft")
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			p := NewProgram(m, tea.WithContext(ctx), tea.WithoutRenderer(), tea.WithoutSignalHandler(),
				tea.WithInput(&terminalChunkReader{chunks: []string{report[:split], report[split:], "!", "\x03", "\x03"}}))
			final, err := p.Run()
			if err != nil {
				t.Fatal(err)
			}
			got := modelValue(t, final)
			if got.textarea.Value() != "draft!" {
				t.Fatalf("mouse report leaked into draft: %q", got.textarea.Value())
			}
			if got.mouseX != 61 || got.mouseY != 13 {
				t.Fatalf("mouse report was not dispatched: (%d,%d)", got.mouseX, got.mouseY)
			}
		})
	}
}

type terminalInputProbe struct{ messages []tea.Msg }

func (m terminalInputProbe) Init() tea.Cmd { return nil }
func (m terminalInputProbe) View() string  { return "" }
func (m terminalInputProbe) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	if batch, ok := msg.(terminalInputBatchMsg); ok {
		var next tea.Model = m
		var cmds []tea.Cmd
		for _, item := range batch {
			var cmd tea.Cmd
			next, cmd = next.Update(item)
			cmds = append(cmds, cmd)
		}
		return next, tea.Batch(cmds...)
	}
	if key, ok := msg.(tea.KeyMsg); ok && key.Type == tea.KeyCtrlCloseBracket {
		return m, tea.Quit
	}
	switch msg.(type) {
	case tea.KeyMsg, tea.MouseMsg:
		m.messages = append(m.messages, msg)
	}
	return m, nil
}

func readTerminalMessages(t *testing.T, repair bool, chunks ...string) []tea.Msg {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	options := []tea.ProgramOption{tea.WithContext(ctx), tea.WithoutRenderer(), tea.WithoutSignalHandler(),
		tea.WithOutput(io.Discard), tea.WithInput(&terminalChunkReader{chunks: append(chunks, "\x1d")})}
	var program *tea.Program
	if repair {
		input := &terminalInput{send: func(msg tea.Msg) { program.Send(msg) }}
		options = append(options, tea.WithFilter(input.filter))
	}
	program = tea.NewProgram(terminalInputProbe{}, options...)
	final, err := program.Run()
	if err != nil {
		t.Fatal(err)
	}
	return final.(terminalInputProbe).messages
}

func TestTerminalSplitMouseMatchesNativeEvents(t *testing.T) {
	// Compare reconstructed events against the actual library's decoder,
	// including modifiers, drag motion, release and extended buttons.
	for _, button := range []int{0, 1, 2, 3, 4, 8, 16, 28, 32, 35, 64, 65, 66, 67, 92, 128, 129, 130, 131, 160, 163} {
		for _, end := range []string{"M", "m"} {
			report := fmt.Sprintf("\x1b[<%d;62;14%s", button, end)
			want := readTerminalMessages(t, false, report)
			for split := 1; split < len(report); split++ {
				got := readTerminalMessages(t, true, report[:split], report[split:])
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("%q split at %d:\n got %#v\nwant %#v", report, split, got, want)
				}
			}
		}
	}
}

func TestTerminalMouseBurstAcrossReadBuffer(t *testing.T) {
	const report = "\x1b[<65;62;14M"
	// Position the report at every possible offset in Bubble Tea's 256-byte
	// buffer. A long wheel burst exercises its leftover-data path as well.
	for padding := 0; padding < 256; padding++ {
		got := readTerminalMessages(t, true, strings.Repeat("x", padding)+strings.Repeat(report, 100)+"end")
		var text strings.Builder
		count := 0
		for _, msg := range got {
			switch msg := msg.(type) {
			case tea.MouseMsg:
				count++
				if msg.Button != tea.MouseButtonWheelDown || msg.X != 61 || msg.Y != 13 {
					t.Fatalf("incorrect mouse event: %#v", msg)
				}
			case tea.KeyMsg:
				text.WriteString(string(msg.Runes))
			}
		}
		if count != 100 || text.String() != strings.Repeat("x", padding)+"end" {
			t.Fatalf("padding %d: %d mouse events, text %q", padding, count, text.String())
		}
	}
}

func TestTerminalMouseRepairPreservesKeyboardAndPaste(t *testing.T) {
	for _, chunks := range [][]string{
		{"[<65;62;14M"}, // Literal text is never stripped.
		{"\x1b[200~[<65;62;14M\x1b[<65;62;14M\x1b[201~"},
		{"\x1b[200~", "\x1b[<65;", "62;14M", "\x1b[201~"},
		{"中文", "\x1b[A", "\x1b[B", "\x1b[D", "\x1b[C", "\x1bx", "\x1b\r"},
		{"\x1b", "\x1b"}, // Double Escape must still clear the draft.
		{"\x1b\x1b"},
		{"\x1b[", "not-a-report"},
		{"\x1b[<", "65;2;x"},
		{"\x1b[<", strings.Repeat("9", 1000)},
		{"\x1b[", "\x1b[<64;1;1M"},
	} {
		want := readTerminalMessages(t, false, chunks...)
		got := readTerminalMessages(t, true, chunks...)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%q:\n got %#v\nwant %#v", chunks, got, want)
		}
	}
}

func TestTerminalMouseBytewiseAndTextSuffix(t *testing.T) {
	const report = "\x1b[<64;62;14M"
	want := readTerminalMessages(t, false, report, "中文")
	for _, chunks := range [][]string{
		strings.Split(report+"中文", ""),
		{"\x1b[", "<64;62;14M中文"},
	} {
		got := readTerminalMessages(t, true, chunks...)
		// KeyRunes grouping may differ; concatenate only the typed suffix.
		if len(got) < 2 || !reflect.DeepEqual(got[0], want[0]) {
			t.Fatalf("missing reconstructed mouse: %#v", got)
		}
		var suffix strings.Builder
		for _, msg := range got[1:] {
			key, ok := msg.(tea.KeyMsg)
			if !ok || key.Alt || key.Paste {
				t.Fatalf("bad suffix: %#v", msg)
			}
			suffix.WriteString(string(key.Runes))
		}
		if suffix.String() != "中文" {
			t.Fatalf("lost suffix: %q", suffix.String())
		}
	}
}

func TestTerminalEscapeTimeoutAndStaleTimers(t *testing.T) {
	for _, key := range []tea.KeyMsg{{Type: tea.KeyEsc}, {Type: tea.KeyRunes, Alt: true, Runes: []rune{'['}}} {
		timeouts := make(chan tea.Msg, 4)
		input := &terminalInput{send: func(msg tea.Msg) { timeouts <- msg }}
		defer input.flush()
		if got := input.filter(nil, key); got != nil {
			t.Fatalf("prefix was not held: %#v", got)
		}
		stale := terminalInputTimeoutMsg(input.serial)
		// Unrelated rendering must not flush the sequence into the composer.
		resize := tea.WindowSizeMsg{Width: 80, Height: 24}
		if got := input.filter(nil, resize); got != resize {
			t.Fatalf("resize changed: %#v", got)
		}
		select {
		case timeout := <-timeouts:
			if got := input.filter(nil, timeout); !reflect.DeepEqual(got, key) {
				t.Fatalf("standalone key not restored: %#v", got)
			}
		case <-time.After(time.Second):
			t.Fatal("standalone key never flushed")
		}
		input.filter(nil, key)
		if got := input.filter(nil, stale); got != nil || input.prefix == "" {
			t.Fatalf("stale timeout flushed new input: %#v", got)
		}
	}
}

// Run by testdata/pty_smoke.py in an OS PTY, never during the normal test suite.
func TestPTYRearchitectureFixture(t *testing.T) {
	if os.Getenv("CCDP_TUI_PTY_FIXTURE") != "1" {
		t.Skip("PTY driver only")
	}
	snapshot := protocolSnapshot("pty-root")
	snapshot.Settings.ContextWindow = 200000
	snapshot.Transcript = []protocol.TranscriptItem{
		{ID: "u", Kind: "user", Text: "Inspect the files"},
		{ID: "a", Kind: "assistant", Status: "completed", Text: "I will inspect the project. 中文保持可读。"},
		{ID: "r1", Kind: "tool", Tool: "Read", CallID: "read-one", Status: "success", Args: json.RawMessage(`{"file_path":"/workspace/ccdp/main.go"}`), Text: "package main"},
		{ID: "r2", Kind: "tool", Tool: "Read", CallID: "read-two", Status: "success", Args: json.RawMessage(`{"file_path":"/workspace/ccdp/go.mod"}`), Text: "module ccdp"},
		{ID: "b", Kind: "tool", Tool: "Bash", CallID: "exec", Status: "success", Args: json.RawMessage(`{"command":"go test ./..."}`), Text: "first\nsecond\nthird\nfourth\nfifth\nsixth\nlast"},
		{ID: "done", Kind: "assistant", Status: "completed", Text: "PTY_RESULT_COMPLETE\n[file.go](src/file.go)"},
	}
	snapshot.Transcript = append(snapshot.Transcript, protocol.TranscriptItem{ID: "spawn-one", Kind: "tool", Tool: "SpawnAgent", CallID: "spawn-one", Status: "success"}, protocol.TranscriptItem{ID: "spawn-two", Kind: "tool", Tool: "SpawnAgent", CallID: "spawn-two", Status: "success"})
	client := &recordingClient{snapshot: snapshot}
	m := NewWithClient(client, "/workspace/ccdp", false)
	childOne, childTwo := protocolSnapshot("child-one"), protocolSnapshot("child-two")
	childOne.Transcript = []protocol.TranscriptItem{{ID: "one-answer", Kind: "assistant", Text: "CHILD_ONE_VIEW", Status: "completed"}}
	childTwo.Transcript = []protocol.TranscriptItem{{ID: "two-answer", Kind: "assistant", Text: "CHILD_TWO_VIEW", Status: "completed"}}
	m.installSessionRouting(&testSessionDirectory{clients: map[protocol.SessionID]*recordingClient{
		"pty-root": client, "child-one": {snapshot: childOne}, "child-two": {snapshot: childTwo},
	}, rows: []protocol.ChildSession{
		{SessionID: "child-one", ParentSessionID: "pty-root", ParentCallID: "spawn-one", Title: "FIRST_AGENT", Run: protocol.RunView{Status: "running"}},
		{SessionID: "child-two", ParentSessionID: "pty-root", ParentCallID: "spawn-two", Title: "SECOND_AGENT", Run: protocol.RunView{Status: "running"}},
	}})
	m.inline.prime(m.items)
	m.inline.showInitialFrame()
	go func() {
		time.Sleep(500 * time.Millisecond)
		live := snapshot
		live.Transcript = append(append([]protocol.TranscriptItem(nil), snapshot.Transcript...),
			protocol.TranscriptItem{ID: "dynamic-user", Kind: "user", Text: "LIVE_USER_MESSAGE"},
			protocol.TranscriptItem{ID: "dynamic-answer", Kind: "assistant", Status: "running", Text: "LIVE_STREAM"})
		live.Revision.LogSeq += 1
		client.publish(protocol.Update{Type: protocol.UpdateState, State: statePointer(live)})
		time.Sleep(500 * time.Millisecond)
		complete := live
		complete.Transcript = append([]protocol.TranscriptItem(nil), live.Transcript...)
		complete.Transcript[len(complete.Transcript)-1].Text = "LIVE_RESULT_COMPLETE"
		complete.Transcript[len(complete.Transcript)-1].Status = "completed"
		complete.Transcript = append(complete.Transcript, protocol.TranscriptItem{ID: "thought-detail", Kind: "thinking", Status: "completed", Text: strings.Repeat("DETAIL_SENTINEL\n", 80)})
		complete.Revision.LogSeq += 1
		client.mu.Lock()
		client.snapshot = complete
		client.mu.Unlock()
		client.publish(protocol.Update{Type: protocol.UpdateState, State: statePointer(complete)})
	}()
	final, err := NewProgram(m).Run()
	if err != nil {
		t.Fatal(err)
	}
	var current Model
	switch value := final.(type) {
	case Model:
		current = value
	case *Model:
		current = *value
	default:
		t.Fatalf("unexpected model %T", final)
	}
	if err := current.Close(); err != nil {
		t.Fatal(err)
	}
	if current.delivery.pending != nil {
		t.Fatal("unacknowledged history at exit")
	}
	if want := os.Getenv("CCDP_TUI_PTY_EXPECT_DRAFT"); want != "" && current.textarea.Value() != want {
		t.Fatalf("terminal input changed draft: got %q, want %q", current.textarea.Value(), want)
	}
}

func TestFooterDoesNotPresentDefaultEffortAsPermissionMode(t *testing.T) {
	m := sugModel()
	m.width = 100
	m.hasSnapshot = true
	m.snapshot.Settings.Permission.Mode = "manual"
	m.snapshot.Settings.ReasoningEffort = ""
	text := sanitizeANSI(m.renderPersistentStatus())
	if strings.Contains(text, "default") || strings.Count(text, "manual") != 1 {
		t.Fatalf("ambiguous footer: %s", text)
	}
	m.snapshot.Settings.ReasoningEffort = "high"
	if !strings.Contains(sanitizeANSI(m.renderPersistentStatus()), "high") {
		t.Fatal("explicit reasoning effort lost")
	}
}

func TestFooterKeepsDefaultPermissionAfterSwitchingBack(t *testing.T) {
	m := sugModel()
	m.width = 100
	m.hasSnapshot = true
	m.snapshot.Settings.ReasoningEffort = "default"
	for _, mode := range []string{"manual", "auto", "manual"} {
		m.snapshot.Settings.Permission.Mode = mode
		text := sanitizeANSI(m.renderPersistentStatus())
		if strings.Count(text, mode) != 1 {
			t.Fatalf("permission mode %q should appear exactly once: %s", mode, text)
		}
		if mode == "manual" && strings.Contains(text, "default") {
			t.Fatalf("default effort should stay hidden: %s", text)
		}
	}
}

func TestSnapshotClearsApprovalNoticeBeforeReceipt(t *testing.T) {
	m := sugModel()
	m.handleProtocolEvent(protocol.EventView{Kind: protocol.EventApprovalRequest, Approval: &protocol.ApprovalView{ID: "a", Tool: "Bash"}})
	snapshot := m.snapshot
	snapshot.Approval = nil
	snapshot.Phase = protocol.PhaseIdle
	m.applySnapshot(snapshot)
	if strings.Contains(m.renderStatus(), "approval") || len(m.visibleNotices()) != 0 {
		t.Fatal("resolved decision left stale notice")
	}
}

func TestInitialApprovalEnterAllowsOnce(t *testing.T) {
	m := sugModel()
	client := m.client.(*recordingClient)
	m.approval = &approvalPrompt{ID: "a", Tool: "Bash", Command: "cat input.txt"}
	_, cmd := m.handleApprovalKey(tea.KeyMsg{Type: tea.KeyEnter})
	if cmd == nil {
		t.Fatal("initial focused choice did not submit")
	}
	cmd()
	request := client.submits[len(client.submits)-1].Approval
	if request == nil || !request.Approve || request.Remember {
		t.Fatal("initial choice was not Allow once")
	}
}

func TestFileLinkIsClickableAndEscapedInRenderedTranscript(t *testing.T) {
	for _, path := range []string{"/tmp/项目/file.go", "src/file.go"} {
		m := sugModel()
		m.workspace = "/tmp/project"
		item := historyCell{kind: "assistant", text: "See [file.go](" + path + ")"}
		rendered := m.renderLogItem(&item, 40)
		target := terminalLinkTarget(path, m.workspace)
		if target == "" || !strings.Contains(rendered, "\x1b]8;;"+target+"\x1b\\") || !strings.Contains(rendered, "\x1b]8;;\x1b\\") {
			t.Fatalf("missing bounded hyperlink: %q", rendered)
		}
		if strings.Contains(sanitizeANSI(rendered), "file://") {
			t.Fatal("URL unnecessarily repeated in visible text")
		}
	}
	for _, target := range []string{"javascript:alert(1)", "https://site/\x1b]0;injected\a"} {
		if terminalLinkTarget(target) != "" {
			t.Fatal("unsafe terminal destination accepted")
		}
	}
}

func TestWritePreviewDoesNotLookLikeDeletion(t *testing.T) {
	out := sanitizeANSI(renderFileChangePreview(toolPresentation{Name: "Write", Status: "success", Args: map[string]any{"content": "first\nsecond\n"}}, 80))
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "-") {
			t.Fatalf("false deletion: %q", line)
		}
	}
	if !strings.Contains(out, "1  first") {
		t.Fatal("content line number lost")
	}
}
