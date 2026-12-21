package tui

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"ccdp/internal/protocol"
	"github.com/charmbracelet/lipgloss"
	"github.com/muesli/termenv"
)

type captureClipboard struct {
	text string
	err  error
}

type contextBlockingClipboard struct{}

func (contextBlockingClipboard) WriteAllContext(ctx context.Context, _ string) error {
	<-ctx.Done()
	return ctx.Err()
}

func inlineTestModel() *Model {
	m := sugModel()
	m.inlineMode = true
	return m
}

func (c *captureClipboard) WriteAllContext(_ context.Context, text string) error {
	c.text = text
	return c.err
}

func TestScrollStateClampsAndKeepsSelectionVisible(t *testing.T) {
	var state ScrollState
	state.Set(3, 20)
	state.Move(100)
	if state.Offset != 17 {
		t.Fatalf("offset=%d, want max 17", state.Offset)
	}
	state.PageUp()
	if state.Offset != 14 {
		t.Fatalf("page up offset=%d, want 14", state.Offset)
	}
	state.EnsureVisible(1)
	if state.Offset != 1 {
		t.Fatalf("ensure visible offset=%d, want 1", state.Offset)
	}
	state.End()
	state.Set(5, 2)
	if state.Offset != 0 || state.MaxOffset() != 0 {
		t.Fatalf("resize did not clamp: %#v", state)
	}
}

func TestPickerSanitizesANSIInTitleAndOptions(t *testing.T) {
	m := sugModel()
	m.width, m.height = 80, 20
	m.startSelectorAt("Pick \x1b]52;c;secret\a", []SelectorOption{{ID: "one", Label: "safe \x1b[2Jentry"}}, 0, false, selectorAction{Kind: selectorModel})
	out := m.renderInlineSurface()
	if strings.ContainsRune(out, '\x1b') || strings.ContainsRune(out, '\a') {
		t.Fatalf("picker leaked terminal controls: %q", out)
	}
	if !strings.Contains(out, "safe") || !strings.Contains(out, "entry") {
		t.Fatalf("picker lost sanitized option text: %q", out)
	}
	m.picker.inline = true
	out = m.renderInlineSurface()
	if strings.ContainsRune(out, '\x1b') || strings.ContainsRune(out, '\a') {
		t.Fatalf("inline picker leaked terminal controls: %q", out)
	}
}

func TestManagedHistoryRemainsVisibleAfterFlush(t *testing.T) {
	m := inlineTestModel()
	m.width, m.height = 80, 24
	m.items = []historyCell{{kind: "assistant", messageID: "old", text: "old answer"}}
	m.inline.forgetAll()
	m.inline.prime(m.items)
	m.inline.showInitialFrame()
	m.layout()
	if got := m.View(); !strings.Contains(got, "old answer") {
		t.Fatalf("initial managed frame hid existing history: %q", got)
	}
	m.items = append(m.items, historyCell{kind: "user", messageID: "new", text: "new prompt"})
	m.turnDone = false
	if cmd := planTestHistory(m); cmd == nil {
		t.Fatal("new complete user unit should be queued to native scrollback")
	}
	m.layout()
	if got := m.View(); !strings.Contains(got, "old answer") {
		t.Fatalf("visible history disappeared after flush: %q", got)
	}
}

func TestInlineInitialHistoryIsFullyCommittedBeforeTailDrops(t *testing.T) {
	m := inlineTestModel()
	m.width, m.height = 80, 24
	m.items = make([]historyCell, 48)
	for i := range m.items {
		m.items[i] = historyCell{kind: "assistant", messageID: "history-" + strconv.Itoa(i), text: "history line " + strconv.Itoa(i)}
	}
	m.inline.forgetAll()
	m.inline.prime(m.items)
	m.inline.showInitialFrame()
	m.layout()
	if got := m.View(); !strings.Contains(got, "history line 47") || strings.Contains(got, "history line 0") {
		t.Fatalf("initial live frame should show only the bounded tail: %q", got)
	}
	if cmd := planTestHistory(m); cmd == nil {
		t.Fatal("initial history was not sent to native scrollback")
	}
	if len(m.inline.printed) != len(m.items) {
		t.Fatalf("committed %d of %d initial history items", len(m.inline.printed), len(m.items))
	}
	if cmd := planTestHistory(m); cmd != nil {
		t.Fatal("initial history was emitted twice")
	}
}

func TestInlineStableIDsDoNotCollapseEqualText(t *testing.T) {
	m := inlineTestModel()
	m.width, m.height = 80, 24
	m.inline.forgetAll()
	m.inline.prime(nil)
	m.inline.showBaseline = false
	m.turnDone = true
	m.items = []historyCell{
		{kind: "assistant", messageID: "a-1", text: "same answer"},
		{kind: "assistant", messageID: "a-2", text: "same answer"},
	}
	if cmd := planTestHistory(m); cmd == nil {
		t.Fatal("first equal-text batch should be emitted")
	}
	if cmd := planTestHistory(m); cmd != nil {
		t.Fatal("replaying equal-text batch with stable IDs emitted twice")
	}
	m.items = append(m.items, historyCell{kind: "assistant", messageID: "a-3", text: "same answer"})
	if cmd := planTestHistory(m); cmd == nil {
		t.Fatal("a distinct stable ID must be emitted even with equal content")
	}
}

func TestInlineLongStreamPrintsPrefixThenOnlyFinalDelta(t *testing.T) {
	m := inlineTestModel()
	m.width, m.height = 80, 24
	m.inline.forgetAll()
	m.inline.prime(nil)
	m.inline.showBaseline = false
	m.streaming = true
	m.turnDone = false
	m.items = []historyCell{{kind: "assistant", messageID: "stream-1", status: "streaming", text: strings.Repeat("x", inlinePrefixBytes)}}
	if cmd := planTestHistory(m); cmd == nil {
		t.Fatal("long active stream prefix was not emitted")
	}
	if got := m.inline.offsets["message:stream-1"]; got <= 0 || got >= len(m.items[0].text) {
		t.Fatalf("stream offset=%d, want a committed prefix with a live tail", got)
	}
	m.items[0].text += "tail"
	m.turnDone = true
	m.items[0].status = "completed"
	if cmd := planTestHistory(m); cmd == nil {
		t.Fatal("final stream delta was not emitted")
	}
	if _, ok := m.inline.offsets["message:stream-1"]; ok {
		t.Fatal("finalized stream retained an active offset")
	}
}

func TestInlineLongStreamKeepsSentenceTailAcrossChunks(t *testing.T) {
	m := inlineTestModel()
	m.width, m.height = 24, 24
	m.inline.forgetAll()
	m.inline.prime(nil)
	m.inline.showBaseline = false
	m.streaming = true
	m.turnDone = false
	m.items = []historyCell{{kind: "assistant", messageID: "stream-1", status: "streaming", text: "hello " + strings.Repeat("longrun", 400) + "world"}}
	if cmd := planTestHistory(m); cmd == nil {
		t.Fatal("long stream prefix was not emitted")
	}
	offset := m.inline.offsets["message:stream-1"]
	if offset <= 0 || offset >= len(m.items[0].text) {
		t.Fatalf("stream prefix offset=%d, text bytes=%d; want a committed prefix and live tail", offset, len(m.items[0].text))
	}
	m.layout()
	if !strings.Contains(m.View(), "world") {
		t.Fatalf("live frame lost the sentence tail: %q", m.View())
	}
	m.turnDone = true
	m.items[0].status = "completed"
	if cmd := planTestHistory(m); cmd == nil {
		t.Fatal("final sentence suffix was not emitted")
	}
}

func TestInlineInterruptedStreamRemainsIdentified(t *testing.T) {
	m := inlineTestModel()
	m.inline.prime(nil)
	m.items = []historyCell{{kind: "assistant", messageID: "stream-interrupted", status: "interrupted", text: "partial"}}
	if planTestHistory(m) == nil {
		t.Fatal("interrupted output lost")
	}
	if planTestHistory(m) != nil {
		t.Fatal("interrupted output duplicated")
	}
}

func TestReaderCopyUsesRawHostClipboardText(t *testing.T) {
	m := inlineTestModel()
	copy := &captureClipboard{}
	m.clipboard = copy
	raw := "  answer\n\x1b[31mnot rendered\x1b[0m\n你好🙂"
	m.reader = &readerState{rawText: raw}
	cmd := m.copyReaderSource()
	if cmd == nil {
		t.Fatal("copy command was nil")
	}
	model, _ := m.Update(cmd())
	updated := modelValue(t, model)
	m = &updated
	if copy.text != raw {
		t.Fatalf("clipboard text=%q, want raw %q", copy.text, raw)
	}
	if noticeText(m) != "copied to clipboard" {
		t.Fatalf("copy status=%q", noticeText(m))
	}
}

func TestCopyReportsAdapterError(t *testing.T) {
	m := inlineTestModel()
	m.clipboard = &captureClipboard{err: errors.New("no pasteboard")}
	m.reader = &readerState{rawText: "answer"}
	cmd := m.copyReaderSource()
	if cmd == nil {
		t.Fatal("copy command was nil")
	}
	model, _ := m.Update(cmd())
	updated := modelValue(t, model)
	m = &updated
	if !strings.Contains(noticeText(m), "copy failed") {
		t.Fatalf("copy error status=%q", noticeText(m))
	}
}

func TestCopyTimesOutAndDoesNotCrossSessionToast(t *testing.T) {
	previous := clipboardWriteTimeout
	clipboardWriteTimeout = 10 * time.Millisecond
	defer func() { clipboardWriteTimeout = previous }()

	m := inlineTestModel()
	m.sessionID = "session-a"
	m.reportGeneration = 4
	m.clipboard = contextBlockingClipboard{}
	m.reader = &readerState{rawText: "answer"}
	cmd := m.copyReaderSource()
	if cmd == nil {
		t.Fatal("copy command was nil")
	}
	// The result is produced after the bounded context expires. A session
	// switch before delivery must discard the stale notice.
	m.sessionID = "session-b"
	model, _ := m.Update(cmd())
	updated := modelValue(t, model)
	m = &updated
	if noticeText(m) != "" {
		t.Fatalf("stale clipboard result crossed session boundary: %q", noticeText(m))
	}
}

func TestCopyCommandIsRemoved(t *testing.T) {
	m := inlineTestModel()
	m.confirmedItems = []historyCell{{kind: "assistant", text: "answer", messageID: "answer-1"}}
	m.clipboard = &captureClipboard{}
	if _, cmd := m.runCommand("/copy"); cmd != nil {
		t.Fatal("/copy should no longer return a clipboard command")
	}
	if _, ok := commandCatalog.Lookup("copy"); ok {
		t.Fatal("/copy should be gone from the command catalog")
	}
}

func TestBusyMutationUsesCatalogAdmission(t *testing.T) {
	m := sugModel()
	m.busy = true
	before := m.client.(*recordingClient).submitCount()
	_, cmd := m.runCommand("/clear")
	if cmd != nil || m.client.(*recordingClient).submitCount() != before {
		t.Fatal("busy /clear bypassed catalog admission")
	}
	if !strings.Contains(noticeText(m), "busy") {
		t.Fatalf("busy rejection status=%q", noticeText(m))
	}
}

func TestProtocolSnapshotKeepsRawMessageForCopy(t *testing.T) {
	m := NewWithClient(&recordingClient{snapshot: protocolSnapshot("copy-session", protocol.MessageView{
		ID: "assistant-1", Role: "assistant", Content: "你好🙂",
	})}, t.TempDir(), false)
	if len(m.confirmedItems) != 1 || m.confirmedItems[0].messageID != "assistant-1" {
		t.Fatalf("snapshot history missing stable message: %#v", m.confirmedItems)
	}
	if m.confirmedItems[0].text != "你好🙂" {
		t.Fatal("snapshot did not preserve wide/emoji content")
	}
}

func TestStableMessageIDsSurviveResyncWithoutReprint(t *testing.T) {
	client := &recordingClient{snapshot: protocolSnapshot("s", protocol.MessageView{ID: "a", Role: "assistant", Content: "done"})}
	m := NewWithClient(client, t.TempDir(), false)
	if cmd := planTestHistory(&m); cmd == nil {
		t.Fatal("initial stable history should be emitted to native scrollback")
	}
	if cmd := planTestHistory(&m); cmd != nil {
		t.Fatal("replaying initial baseline emitted history twice")
	}
	s := client.snapshot
	s.Revision.LogSeq++
	m.applySnapshot(s)
	if cmd := planTestHistory(&m); cmd != nil {
		t.Fatal("identical resync reprinted stable history")
	}
	if len(m.items) != 1 || m.items[0].messageID != "a" {
		t.Fatalf("resync changed stable history: %#v", m.items)
	}
	_ = protocol.CommandInterrupt
}

func TestHighlightCodeBasic(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	t.Setenv("TERM", "xterm-256color")
	lines := []string{
		"package main",
		"",
		"func main() {",
		"\tprintln(\"hello\")",
		"}",
	}

	// Dark theme
	darkRes := highlightCode(lines, "go", true)
	if len(darkRes) != len(lines) {
		t.Fatalf("expected %d lines, got %d", len(lines), len(darkRes))
	}
	// Verify that ANSI escape codes are present in non-empty lines
	if !strings.ContainsRune(darkRes[0], '\x1b') {
		t.Errorf("expected ANSI escape sequences in highlighted code: %q", darkRes[0])
	}

	// Sanitizing ANSI should yield the original text
	for i, l := range darkRes {
		if clean := sanitizeANSI(l); clean != lines[i] {
			t.Errorf("line %d stripped text mismatch: got %q, want %q", i, clean, lines[i])
		}
	}

	// Light theme
	lightRes := highlightCode(lines, "go", false)
	if len(lightRes) != len(lines) {
		t.Fatalf("expected %d lines for light theme, got %d", len(lines), len(lightRes))
	}

	// Unknown language should return nil
	unknownRes := highlightCode(lines, "unknown_lang_xyz", true)
	if unknownRes != nil {
		t.Errorf("expected nil for unknown language, got %v", unknownRes)
	}

	// Plaintext / text should return nil
	for _, plain := range []string{"text", "txt", "plain", "plaintext", "output", "none"} {
		if res := highlightCode(lines, plain, true); res != nil {
			t.Errorf("expected nil for %s, got %v", plain, res)
		}
	}

	// Empty lines should return nil
	if res := highlightCode(nil, "go", true); res != nil {
		t.Errorf("expected nil for empty lines, got %v", res)
	}
}

func TestHighlightCodeCache(t *testing.T) {
	lines := []string{"x := 1", "y := 2"}
	res1 := highlightCode(lines, "go", true)
	res2 := highlightCode(lines, "go", true)
	if len(res1) != len(res2) {
		t.Fatalf("cache result line count mismatch")
	}
	for i := range res1 {
		if res1[i] != res2[i] {
			t.Errorf("cache result mismatch at line %d: %q vs %q", i, res1[i], res2[i])
		}
	}
}

func TestRenderMarkdownWithSyntaxHighlighting(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	t.Setenv("TERM", "xterm-256color")
	md := "```go\nvar a int = 42\n```"
	rendered := renderMarkdown(md, 80)
	// Check that gutter is present and keyword is present
	clean := sanitizeANSI(rendered)
	if !strings.Contains(clean, "var a int = 42") {
		t.Fatalf("rendered markdown missing code text: %q", clean)
	}
	if !strings.Contains(rendered, "\x1b[") {
		t.Fatalf("rendered markdown missing ANSI styling: %q", rendered)
	}
}

func TestHighlightCacheBoundsRetainedBytes(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	t.Setenv("TERM", "xterm")
	highlightMu.Lock()
	oldCache, oldLRU, oldBytes := highlightCache, highlightLRU, highlightCacheBytes
	highlightCache = make(map[highlightKey]*list.Element)
	highlightLRU = list.New()
	highlightCacheBytes = 0
	highlightMu.Unlock()
	t.Cleanup(func() {
		highlightMu.Lock()
		highlightCache, highlightLRU, highlightCacheBytes = oldCache, oldLRU, oldBytes
		highlightMu.Unlock()
	})
	for i := 0; i < 100; i++ {
		source := fmt.Sprintf("// %d %s", i, strings.Repeat("x", 60000))
		if len(highlightCode([]string{source}, "go", true)) != 1 {
			t.Fatal("highlight failed")
		}
	}
	highlightMu.Lock()
	before := highlightLRU.Len()
	bytes := highlightCacheBytes
	highlightMu.Unlock()
	if bytes > maxHighlightCacheBytes || before >= 100 {
		t.Fatalf("cache not bounded: bytes=%d entries=%d", bytes, before)
	}
	large := "// " + strings.Repeat("x", maxHighlightEntryBytes)
	if len(highlightCode([]string{large}, "go", true)) != 1 {
		t.Fatal("large block was not rendered")
	}
	highlightMu.Lock()
	defer highlightMu.Unlock()
	if highlightLRU.Len() != before {
		t.Fatal("large block was retained")
	}
}

// Styled chrome must remain one row even with long provider labels, Unicode
// paths, and multi-line status events. Wrapping here hides the input controls.
func TestThemeChromeStaysWithinTerminal(t *testing.T) {
	original := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.ANSI256)
	t.Cleanup(func() { lipgloss.SetColorProfile(original) })
	for _, width := range []int{20, 40, 64, 80, 120} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			m := NewWithClient(nil, strings.Repeat("/项目/代码", 8), false)
			t.Cleanup(m.watchCancel)
			m.width, m.height = width, 24
			m.modelName = strings.Repeat("provider/模型", 8)
			m.pushStatus("Reading…\n" + strings.Repeat("进展", 100) + "\x1b[2J")
			m.busy = true
			m.turnStarted = time.Now().Add(-75 * time.Second)
			m.layout()
			for name, output := range map[string]string{
				"header": m.renderHeader(), "status": m.renderStatus(), "footer": m.renderFooter(),
			} {
				if !utf8.ValidString(output) || lipgloss.Width(output) > width || lipgloss.Height(output) != 1 {
					t.Errorf("%s exceeds %d-column row: %q", name, width, output)
				}
				if strings.Contains(output, "\x1b[2J") {
					t.Errorf("%s kept an injected terminal command", name)
				}
			}
		})
	}
}

func TestWelcomeReflowsAndCommitsOnce(t *testing.T) {
	for _, width := range []int{16, 24, 48, 64, 100} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			m := NewWithClient(&recordingClient{snapshot: protocol.SessionView{SessionID: "fresh"}}, "/代码/ccdp", false)
			t.Cleanup(m.watchCancel)
			m.width, m.height = width, 28
			m.layout()
			if len(m.items) != 1 || m.items[0].kind != "welcome" {
				t.Fatalf("fresh session missing welcome: %+v", m.items)
			}
			welcome := renderItemWidth(&m.items[0], width-2)
			if lipgloss.Width(welcome) > width-2 || !strings.Contains(welcome, "ccdp") {
				t.Fatalf("welcome does not fit: %q", welcome)
			}
			if planTestHistory(&m) == nil {
				t.Fatal("welcome not committed to scrollback")
			}
			m.width = max(16, width/2)
			m.layout()
			if planTestHistory(&m) != nil {
				t.Fatal("resize duplicated the committed welcome")
			}
		})
	}
}

func TestBusyFrameLeavesRoomForComposerAndSuggestions(t *testing.T) {
	m := NewWithClient(nil, "/ccdp", false)
	t.Cleanup(m.watchCancel)
	m.width, m.height = 64, 20
	m.busy = true
	m.items = []historyCell{{kind: "assistant", text: strings.Repeat("streamed line\n", 60)}}
	m.textarea.SetValue("/")
	m.layout()
	m.refreshCmdSuggest()
	if got := lipgloss.Height(m.View()); got > m.height {
		t.Fatalf("suggestions pushed composer out of terminal: %d > %d", got, m.height)
	}
	if !strings.Contains(m.View(), "❯") {
		t.Fatal("busy frame lost composer")
	}
}

func TestWelcomeStaysCompactAtEveryTerminalSize(t *testing.T) {
	for _, size := range [][2]int{{16, 12}, {48, 24}, {48, 32}, {80, 24}, {88, 32}, {120, 40}} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			m := NewWithClient(nil, "/workspace/ccdp", false)
			t.Cleanup(m.watchCancel)
			m.width, m.height = size[0], size[1]
			m.items = []historyCell{welcomeItem(m.workspace)}
			m.layout()
			banner := m.renderLogItem(&m.items[0], m.width-2)
			if lipgloss.Height(banner) > m.viewport.Height || lipgloss.Width(banner) > m.width-2 {
				t.Fatalf("welcome does not fit %v: %dx%d", size, lipgloss.Width(banner), lipgloss.Height(banner))
			}
			if !strings.Contains(banner, "ccdp") || lipgloss.Height(m.View()) > m.height {
				t.Fatal("welcome lost brand or pushed composer off-screen")
			}
			if lipgloss.Height(banner) > 5 {
				t.Fatal("default welcome must leave room for conversation")
			}
			if strings.ContainsAny(sanitizeANSI(banner), "▀▄█") {
				t.Fatal("default welcome unexpectedly rendered the full mascot")
			}
		})
	}
}

func TestLinkScannerSpansLabelColumns(t *testing.T) {
	line := styleAssistant.Render("see ") + renderTerminalLink("docs", "https://example.com/x")
	spans := (&linkScanner{}).spans(line)
	if len(spans) != 1 {
		t.Fatalf("spans=%d, want 1 (%#v)", len(spans), spans)
	}
	got := spans[0]
	if got.target != "https://example.com/x" {
		t.Fatalf("target=%q", got.target)
	}
	// "see " is 4 cells and the label "docs" is 4 more.
	if got.start != 4 || got.end != 8 {
		t.Fatalf("span=(%d,%d), want (4,8)", got.start, got.end)
	}
}

func TestLinkScannerCarriesWrappedLabel(t *testing.T) {
	scanner := &linkScanner{}
	first := scanner.spans(osc8Prefix + "https://example.com/x" + osc8Terminator + "first")
	if len(first) != 1 || first[0].start != 0 || first[0].end != 5 {
		t.Fatalf("first row spans=%#v", first)
	}
	// The label continues on the next row; the destination stays pending so the
	// continuation cells remain clickable.
	second := scanner.spans("second" + closeOSC8)
	if len(second) != 1 || second[0].start != 0 || second[0].end != 6 {
		t.Fatalf("second row spans=%#v", second)
	}
	if second[0].target != "https://example.com/x" {
		t.Fatalf("continuation target=%q", second[0].target)
	}
	// Once closed, later rows are ordinary text again.
	if rest := scanner.spans("plain text"); len(rest) != 0 {
		t.Fatalf("spans leaked past the closing sequence: %#v", rest)
	}
}

func TestLinkScannerParsesParamsAndBelTerminator(t *testing.T) {
	line := "\x1b]8;id=42;https://example.com/y\a" + "label" + closeOSC8
	spans := (&linkScanner{}).spans(line)
	if len(spans) != 1 || spans[0].target != "https://example.com/y" || spans[0].end != 5 {
		t.Fatalf("spans=%#v", spans)
	}
}

func TestLinkScannerWideLabelColumns(t *testing.T) {
	line := renderTerminalLink("文档", "https://example.com/z")
	spans := (&linkScanner{}).spans(line)
	if len(spans) != 1 || spans[0].start != 0 || spans[0].end != 4 {
		t.Fatalf("wide label spans=%#v", spans)
	}
}

// TestClickOnLinkOpensDestination pins the reason the TUI resolves link clicks
// itself: mouse reporting is enabled, so the terminal never turns a click on a
// hyperlink into navigation.
func TestClickOnLinkOpensDestination(t *testing.T) {
	opened := stubLinkOpener(t)
	m := inlineTestModel()
	m.viewport.Style = lipgloss.NewStyle().Padding(0, 1)
	m.width, m.height = 80, 24
	m.items = []historyCell{{kind: "assistant", messageID: "a1", text: "see [docs](https://example.com/x) now"}}
	m.layout()

	if len(m.linkTargets) != 1 {
		t.Fatalf("linkTargets=%#v, want exactly one", m.linkTargets)
	}
	link := m.linkTargets[0]
	headerH := presentationHeight(m.headerPresentation(), m.width)
	leftPad := m.viewport.Style.GetHorizontalFrameSize() / 2
	y := headerH + (link.row - m.viewport.YOffset)
	x := leftPad + link.start

	cmd := clickAt(m, x, y)
	if cmd == nil {
		t.Fatal("click on the link label returned no command")
	}
	model, _ := m.Update(cmd())
	updated := modelValue(t, model)
	if len(*opened) != 1 || (*opened)[0] != "https://example.com/x" {
		t.Fatalf("opened=%v, want the link destination", *opened)
	}
	if status := noticeText(&updated); status != "" {
		t.Fatalf("successful open raised a notice: %q", status)
	}

	// The last label cell is inside the span; the cell after it is not.
	if end := clickAt(m, leftPad+link.end, y); end != nil {
		t.Fatal("click past the label end still resolved a command")
	}
	if before := clickAt(m, leftPad+link.start-1, y); before != nil {
		t.Fatal("click before the label start still resolved a command")
	}
	if len(*opened) != 1 {
		t.Fatalf("off-label clicks opened %v", *opened)
	}
}

// TestLinkLaunchFailureSurfacesNotice keeps a click from failing silently when
// no platform opener exists.
func TestLinkLaunchFailureSurfacesNotice(t *testing.T) {
	opened := stubLinkOpener(t)
	*opened = nil
	linkOpener = func(string) error { return errors.New("no opener") }

	m := inlineTestModel()
	model, _ := m.Update(linkOpenMsg{target: "https://example.com/x", err: errors.New("no opener")})
	updated := modelValue(t, model)
	if status := noticeText(&updated); !strings.Contains(status, "https://example.com/x") {
		t.Fatalf("failure notice=%q, want the destination", status)
	}
}

// stubLinkOpener replaces the process launcher so a test click records its
// destination instead of starting a real application.
func stubLinkOpener(t *testing.T) *[]string {
	t.Helper()
	previous := linkOpener
	opened := &[]string{}
	linkOpener = func(target string) error {
		*opened = append(*opened, target)
		return nil
	}
	t.Cleanup(func() { linkOpener = previous })
	return opened
}
