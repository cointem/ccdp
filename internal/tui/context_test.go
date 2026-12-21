package tui

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ccdp/internal/protocol"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/muesli/termenv"
)

// /context reports only authoritative numbers: the live context estimate, the
// model window, and cumulative request accounting. It must not fabricate a
// per-section split or print a percentage.
func TestRenderContextUsesHonestNumbers(t *testing.T) {
	m := astraModel(t, 80, 24)
	out := m.renderContext()
	for _, want := range []string{"window:", "200k", "in use:", "12.3k", "free:", "187.7k"} {
		if !strings.Contains(out, want) {
			t.Fatalf("context report missing %q:\n%s", want, out)
		}
	}
	for _, forbidden := range []string{"%", "system:", "tools:", "messages:"} {
		if strings.Contains(out, forbidden) {
			t.Fatalf("context report fabricated %q:\n%s", forbidden, out)
		}
	}
	if !strings.Contains(out, "[") || !strings.Contains(out, "]") {
		t.Fatalf("context report is missing the proportion bar:\n%s", out)
	}
}

// Without a reported window the view degrades gracefully instead of dividing by
// zero or inventing a limit.
func TestRenderContextWithoutWindow(t *testing.T) {
	m := astraModel(t, 80, 24)
	m.snapshot.Settings.ContextWindow = 0
	out := m.renderContext()
	if !strings.Contains(out, "unknown") {
		t.Fatalf("missing window should be reported as unknown:\n%s", out)
	}
	if strings.Contains(out, "[") {
		t.Fatalf("bar should be omitted without a window:\n%s", out)
	}
}

// The bar saturates at the window and shows any non-zero use as at least one cell.
func TestContextBarBounds(t *testing.T) {
	if got := contextBar(0, 100); strings.Count(got, "#") != 0 {
		t.Fatalf("zero use filled the bar: %q", got)
	}
	if got := contextBar(1, 100000); strings.Count(got, "#") != 1 {
		t.Fatalf("tiny use should fill exactly one cell: %q", got)
	}
	if got := contextBar(100, 100); strings.Count(got, "#") != 20 {
		t.Fatalf("full window should saturate the bar: %q", got)
	}
	if got := contextBar(500, 100); strings.Count(got, "#") != 20 {
		t.Fatalf("overflow should clamp to the bar width: %q", got)
	}
	if got := contextBar(10, 0); got != "" {
		t.Fatalf("no window should render no bar: %q", got)
	}
}

// Running /context pushes a system report into the transcript.
func TestContextCommandPushesReport(t *testing.T) {
	m := astraModel(t, 80, 24)
	m.runCommand("/context")
	var found bool
	for _, r := range m.reports {
		if r.kind == "system" && strings.Contains(r.text, "Context (model") {
			found = true
		}
	}
	if !found {
		t.Fatalf("/context did not push a context report; reports=%v", m.reports)
	}
}

func footerTextPosition(t *testing.T, m *Model, text string) (int, int) {
	t.Helper()
	rows := presentationRows(m.composeChrome().footer, m.width)
	for i, row := range rows {
		plain := stripANSI(row)
		if index := strings.Index(plain, text); index >= 0 {
			return lipgloss.Width(plain[:index]), m.height - len(rows) + i
		}
	}
	t.Fatalf("footer does not contain %q: %s", text, m.composeChrome().footer)
	return 0, 0
}

func TestContextPopoverAnchoredAndDoesNotMoveFrame(t *testing.T) {
	for _, width := range []int{40, 80, 120, 200} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			m := astraModel(t, width, 30)
			m.snapshot.Settings.Permission.Mode = "auto"
			m.snapshot.Settings.ReasoningEffort = "high"
			for i := 0; i < 50; i++ {
				m.items = append(m.items, historyCell{kind: "assistant", text: fmt.Sprintf("RECORD_%02d", i)})
			}
			m.layout()
			click := func(text string) {
				x, y := footerTextPosition(t, &m, text)
				m.handleMouse(tea.MouseMsg{X: x, Y: y, Button: tea.MouseButtonLeft, Action: tea.MouseActionPress})
				m.syncViewportHeight()
			}
			click("auto")
			if m.showContextDetail {
				t.Fatal("permission label opened context")
			}
			if m.picker == nil || m.picker.action.Kind != selectorMode {
				t.Fatal("permission label did not open mode selector")
			}
			m.handleKey(tea.KeyMsg{Type: tea.KeyEsc})
			m.syncViewportHeight()
			click("enter send")
			if m.showContextDetail {
				t.Fatal("hint opened context")
			}
			before := stripANSI(m.View())
			height, offset := m.viewport.Height, m.viewport.YOffset
			click("200k")
			if !m.showContextDetail {
				t.Fatal("context label did not open context")
			}
			if m.viewport.Height != height || m.viewport.YOffset != offset {
				t.Fatal("popover moved viewport")
			}
			after := strings.Split(stripANSI(m.View()), "\n")
			base := strings.Split(before, "\n")
			chrome := m.composeChrome()
			bottom := m.height - presentationHeight(chrome.input, width) - presentationHeight(chrome.footer, width)
			popupHeight := min(presentationHeight(chrome.surface, lipgloss.Width(chrome.surface)), bottom)
			top := bottom - popupHeight
			for i := range base {
				if (i < top || i >= bottom) && base[i] != after[i] {
					t.Fatalf("row %d moved", i)
				}
			}
			if width == 200 {
				anchor := 0
				for _, hit := range m.footerHitCells() {
					if hit.kind == "context" {
						anchor = hit.x
						break
					}
				}
				index := strings.Index(after[top], "╭")
				if index < 0 {
					t.Fatal("missing popup border")
				}
				if got := lipgloss.Width(after[top][:index]); got != anchor {
					t.Fatalf("popover x %d != anchor %d", got, anchor)
				}
			}
			m.handleKey(tea.KeyMsg{Type: tea.KeyEsc})
			m.syncViewportHeight()
			if stripANSI(m.View()) != before {
				t.Fatal("closing did not restore frame")
			}
		})
	}
}

func TestContextPopoverAnchorsOverEmptyRows(t *testing.T) {
	for _, width := range []int{80, 104, 120, 200} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			m := astraModel(t, width, 30)
			m.items = nil
			m.textarea.SetValue("")
			m.snapshot.Settings.Model.Model = "gpt-5.5"
			m.snapshot.Settings.ReasoningEffort = ""
			m.snapshot.Settings.Permission.Mode = "auto"
			m.snapshot.ContextUsedTokens = 0
			m.layout()
			before := stripANSI(m.View())
			x, y := footerTextPosition(t, &m, "0%")
			m.handleMouse(tea.MouseMsg{X: x, Y: y, Button: tea.MouseButtonLeft, Action: tea.MouseActionPress})
			m.syncViewportHeight()
			popupWidth := lipgloss.Width(m.renderContextDetailPopover())
			want := min(x, max(0, width-popupWidth))
			found := false
			for _, row := range strings.Split(stripANSI(m.View()), "\n") {
				if index := strings.Index(row, "╭"); index >= 0 {
					found = true
					if got := lipgloss.Width(row[:index]); got != want {
						t.Fatalf("empty row popup x=%d, want %d", got, want)
					}
				}
			}
			if !found {
				t.Fatal("popup not rendered")
			}
			m.handleKey(tea.KeyMsg{Type: tea.KeyEsc})
			m.syncViewportHeight()
			if stripANSI(m.View()) != before {
				t.Fatal("closing changed frame")
			}
		})
	}
}

func TestPermissionFooterClickOpensCurrentMode(t *testing.T) {
	for _, tc := range []struct{ mode, label string }{{"auto", "auto"}, {"manual", "manual"}} {
		t.Run(tc.label, func(t *testing.T) {
			m := astraModel(t, 80, 24)
			m.snapshot.Settings.Permission.Mode = tc.mode
			m.applySnapshot(m.snapshot)
			m.layout()
			x, y := footerTextPosition(t, &m, tc.label)
			m.handleMouse(tea.MouseMsg{X: x, Y: y, Button: tea.MouseButtonLeft, Action: tea.MouseActionPress})
			if m.showContextDetail || m.picker == nil || m.picker.action.Kind != selectorMode {
				t.Fatal("wrong click target")
			}
			if len(m.picker.Options) != 2 {
				t.Fatalf("permission choices: %d", len(m.picker.Options))
			}
			if got := m.picker.Options[m.picker.Index].ID; got != tc.mode {
				t.Fatalf("selected %s instead of %s", got, tc.mode)
			}
			if m.snapshot.Settings.Permission.Mode != tc.mode {
				t.Fatal("opening selector changed permissions")
			}
		})
	}
}

func TestFooterClickTogglesAndSwitchesPanels(t *testing.T) {
	for _, width := range []int{40, 80, 120} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			m := astraModel(t, width, 30)
			m.layout()
			_, labels := m.persistentStatusContent()
			click := func(label string) {
				x, y := footerTextPosition(t, &m, label)
				m.handleMouse(tea.MouseMsg{X: x, Y: y, Button: tea.MouseButtonLeft, Action: tea.MouseActionPress})
				m.syncViewportHeight()
			}
			for _, label := range []string{labels.model, labels.permission, "200k", "cache"} {
				click(label)
				if m.picker == nil && !m.showContextDetail {
					t.Fatalf("%s did not open", label)
				}
				click(label)
				if m.picker != nil || m.showContextDetail {
					t.Fatalf("%s did not close", label)
				}
			}
			click(labels.model)
			click(labels.permission)
			if m.picker == nil || m.picker.action.Kind != selectorMode {
				t.Fatal("did not switch to permissions")
			}
			click("200k")
			if m.picker != nil || !m.showContextDetail {
				t.Fatal("did not switch to context")
			}
			click(labels.model)
			if m.showContextDetail || m.picker == nil || m.picker.action.Kind != selectorModel {
				t.Fatal("did not switch to models")
			}
		})
	}
}

func newContextStatusModel(t *testing.T, used, window int) *Model {
	t.Helper()
	m := NewWithClient(nil, "", false)
	t.Cleanup(m.watchCancel)
	m.width = 80
	m.height = 24
	m.statusItems = []string{"context"}
	m.hasSnapshot = true
	m.snapshot = protocol.SessionView{
		Settings:          protocol.SettingsSnapshot{ContextWindow: window},
		ContextUsedTokens: used,
	}
	return &m
}

func TestContextStatusShowsUsedAndCapacity(t *testing.T) {
	tests := []struct {
		name       string
		used       int
		window     int
		want       string
		wantHidden bool
	}{
		{name: "normal", used: 12345, window: 200000, want: "12.3k/200k"},
		{name: "zero", used: 0, window: 200000, want: "0/200k"},
		{name: "under one percent", used: 999, window: 200000, want: "999/200k"},
		{name: "negative used clamps", used: -20, window: 200000, want: "0/200k"},
		{name: "over capacity", used: 250000, window: 200000, want: "250k/200k"},
		{name: "zero capacity", used: 12345, window: 0, wantHidden: true},
		{name: "negative capacity", used: 12345, window: -1, wantHidden: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := sanitizeANSI(newContextStatusModel(t, tt.used, tt.window).renderHeader())
			if tt.wantHidden {
				if strings.TrimSpace(got) != "" {
					t.Fatalf("header=%q, want context hidden", got)
				}
				return
			}
			if !strings.Contains(got, tt.want) {
				t.Fatalf("header=%q, want %q", got, tt.want)
			}
		})
	}
}

func TestContextStatusPrefersSnapshotOverUsage(t *testing.T) {
	m := newContextStatusModel(t, 42, 100000)
	m.usage = protocol.UsageSnapshot{InputTokens: 190000, OutputTokens: 9000}
	got := sanitizeANSI(m.renderHeader())
	if !strings.Contains(got, "42/100k") {
		t.Fatalf("header=%q, want snapshot context estimate", got)
	}
	if strings.Contains(got, "ctx:199k") {
		t.Fatalf("header=%q used cumulative usage instead of snapshot", got)
	}
}

func TestContextStatusWarnsAtEightyPercent(t *testing.T) {
	original := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.ANSI256)
	t.Cleanup(func() { lipgloss.SetColorProfile(original) })

	m := newContextStatusModel(t, 160000, 200000)
	want := fitLines(styleHeader.Render(styleContextWarn.Render("160k/200k")), m.width)
	if got := m.renderHeader(); got != want {
		t.Fatalf("warning header=%q, want styled warning=%q", got, want)
	}
}

func TestContextStatusFitsNarrowHeader(t *testing.T) {
	m := newContextStatusModel(t, 12345, 200000)
	m.width = 12
	got := m.renderHeader()
	if width := lipgloss.Width(got); width > m.width {
		t.Fatalf("header width=%d, want <=%d: %q", width, m.width, got)
	}
}

func TestFormatContextTokens(t *testing.T) {
	for _, tt := range []struct {
		value int
		want  string
	}{
		{value: -1, want: "0"},
		{value: 0, want: "0"},
		{value: 999, want: "999"},
		{value: 1000, want: "1k"},
		{value: 1234, want: "1.2k"},
		{value: 12000, want: "12k"},
	} {
		if got := formatContextTokens(tt.value); got != tt.want {
			t.Errorf("formatContextTokens(%d)=%q, want %q", tt.value, got, tt.want)
		}
	}
}

func TestSessionCacheStatus(t *testing.T) {
	cases := []struct {
		cache protocol.CacheStats
		want  string
	}{
		{protocol.CacheStats{}, "cache ?"},
		{protocol.CacheStats{Tracking: true}, "cache —"},
		{protocol.CacheStats{Tracking: true, InputTokens: 100, ReportedInputTokens: 100}, "cache 0%"},
		{protocol.CacheStats{Tracking: true, InputTokens: 1000, ReportedInputTokens: 1000, CachedTokens: 900}, "cache 90%"},
		{protocol.CacheStats{Tracking: true, InputTokens: 1000, ReportedInputTokens: 900, CachedTokens: 900}, "cache ?"},
		{protocol.CacheStats{Tracking: true, UnknownHistory: true, InputTokens: 1000, ReportedInputTokens: 1000, CachedTokens: 900}, "cache ?"},
	}
	for _, c := range cases {
		if got := cacheLabel(c.cache); got != c.want {
			t.Fatalf("%+v: %s want %s", c.cache, got, c.want)
		}
	}
	m := sugModel()
	m.width = 120
	m.hasSnapshot = true
	m.snapshot.Usage.Cache = protocol.CacheStats{Tracking: true, InputTokens: 1000, ReportedInputTokens: 1000, CachedTokens: 900}
	m.snapshot.Usage.InputTokens = 1000
	if !strings.Contains(sanitizeANSI(m.renderPersistentStatus()), "cache 90%") {
		t.Fatal("cache missing beside context")
	}
	if !strings.Contains(sanitizeANSI(m.renderContextDetailPopover()), "900 / 1,000") {
		t.Fatal("detail missing counters")
	}
}

func TestGoalCommandWhileBusyPreservesLiteralObjective(t *testing.T) {
	m := NewWithClient(nil, "/workspace", false)
	t.Cleanup(m.watchCancel)
	m.busy = true
	m.hasSnapshot = true
	m.snapshot = protocol.SessionView{SessionID: protocol.SessionID(m.sessionID), Revision: protocol.Revision{LogSeq: 90}}
	rec := &recordingClient{snapshot: m.snapshot}
	m.client = rec
	runSlash(t, &m, `/goal edit fix Bob's test`)
	if len(rec.submits) != 1 || rec.submits[0].Type != protocol.CommandGoal || rec.submits[0].Goal.Objective != "fix Bob's test" || rec.submits[0].ExpectedRevision != 0 {
		t.Fatalf("commands=%+v", rec.submits)
	}
}

func TestGoalQueryAndStatus(t *testing.T) {
	m := NewWithClient(nil, "/workspace", false)
	t.Cleanup(m.watchCancel)
	m.width = 120
	rec := &recordingClient{}
	m.client = rec
	runSlash(t, &m, "/goal")
	if len(rec.submits) != 1 || rec.submits[0].Query == nil || rec.submits[0].Query.Kind != protocol.QueryGoal {
		t.Fatalf("commands=%+v", rec.submits)
	}
	m.handleProtocolEvent(protocol.EventView{Kind: protocol.EventGoalChanged, Goal: &protocol.Goal{Objective: "ship", Status: protocol.GoalActive, TokenBudget: 500, TokensUsed: 120}})
	status := sanitizeANSI(m.renderStatus())
	if !strings.Contains(status, "goal active") || !strings.Contains(status, "120/500") {
		t.Fatal(status)
	}
	m.handleProtocolEvent(protocol.EventView{Kind: protocol.EventGoalChanged})
	if strings.Contains(m.renderStatus(), "goal active") {
		t.Fatal("cleared goal still visible")
	}
}

func sampleTasks() []protocol.TaskView {
	return []protocol.TaskView{
		{ID: "1", Title: "Draft the gap analysis", Status: "completed"},
		{ID: "2", Title: "Wire the checklist panel", Status: "in_progress"},
		{ID: "3", Title: "Ship the honest context view", Status: "pending"},
	}
}

// ctrl+t toggles the checklist on and off without disturbing the draft.
func TestCtrlTTogglesTaskPanel(t *testing.T) {
	m := astraModel(t, 80, 24)
	m.snapshot.Tasks = sampleTasks()
	draft := m.textarea.Value()
	if m.tasksVisible {
		t.Fatal("task panel should start hidden")
	}
	m.handleKey(tea.KeyMsg{Type: tea.KeyCtrlT})
	if !m.tasksVisible {
		t.Fatal("ctrl+t did not open the task panel")
	}
	m.handleKey(tea.KeyMsg{Type: tea.KeyCtrlT})
	if m.tasksVisible {
		t.Fatal("second ctrl+t did not close the task panel")
	}
	if m.textarea.Value() != draft {
		t.Fatalf("ctrl+t disturbed the draft: %q", m.textarea.Value())
	}
}

// A hidden panel or an empty task list renders nothing so it never reserves rows.
func TestTaskPanelRendersNothingWhenHiddenOrEmpty(t *testing.T) {
	m := astraModel(t, 80, 24)
	m.snapshot.Tasks = sampleTasks()
	if got := m.renderTasks(); got != "" {
		t.Fatalf("hidden panel rendered content: %q", sanitizeANSI(got))
	}
	m.tasksVisible = true
	m.snapshot.Tasks = nil
	if got := m.renderTasks(); got != "" {
		t.Fatalf("empty task list rendered content: %q", sanitizeANSI(got))
	}
}

// The visible panel shows one glyph per status plus a completion count, and every
// row is indented to match the composer's left padding.
func TestTaskPanelRendersGlyphsAndCounts(t *testing.T) {
	m := astraModel(t, 80, 24)
	m.snapshot.Tasks = sampleTasks()
	m.tasksVisible = true
	plain := sanitizeANSI(m.renderTasks())
	for _, want := range []string{"1/3 done", "✔", "●", "○", "Draft the gap analysis"} {
		if !strings.Contains(plain, want) {
			t.Fatalf("task panel missing %q:\n%s", want, plain)
		}
	}
	for _, line := range strings.Split(plain, "\n") {
		if line == "" {
			continue
		}
		if !strings.HasPrefix(line, " ") {
			t.Fatalf("task row is flush-left, want one-cell indent: %q", line)
		}
	}
}

// A long list is capped with a "+N more" summary rather than crowding the screen.
func TestTaskPanelCapsLongLists(t *testing.T) {
	m := astraModel(t, 80, 24)
	tasks := make([]protocol.TaskView, 0, maxTaskRows+5)
	for i := 0; i < maxTaskRows+5; i++ {
		tasks = append(tasks, protocol.TaskView{ID: string(rune('a' + i)), Title: "task", Status: "pending"})
	}
	m.snapshot.Tasks = tasks
	m.tasksVisible = true
	plain := sanitizeANSI(m.renderTasks())
	if !strings.Contains(plain, "+5 more") {
		t.Fatalf("overflow summary missing:\n%s", plain)
	}
	if got := strings.Count(plain, "\n") + 1; got != maxTaskRows+2 {
		t.Fatalf("panel should render header + %d rows + summary = %d lines, got %d:\n%s",
			maxTaskRows, maxTaskRows+2, got, plain)
	}
}

// Every new composer-adjacent panel (task checklist, reverse search, @-mention
// popup) must keep the frame inside the terminal at all acceptance sizes and
// preserve the always-visible model/context triplet.
func TestPanelsStayWithinTerminal(t *testing.T) {
	scenes := map[string]func(m *Model){
		"tasks": func(m *Model) {
			m.snapshot.Tasks = sampleTasks()
			m.tasksVisible = true
		},
		"search": func(m *Model) {
			m.history = []string{"fix the footer", "add a test"}
			m.historyIdx = len(m.history)
			m.startHistorySearch()
			m.handleHistorySearchKey(runeKey("foo"))
		},
		"mention": func(m *Model) {
			m.workspace = t.TempDir()
			os.WriteFile(filepath.Join(m.workspace, "README.md"), []byte("x"), 0o644)
			m.textarea.SetValue("explain @REA")
			m.textarea.CursorEnd()
			m.refreshFileMention()
		},
	}
	for _, size := range [][2]int{{24, 12}, {40, 16}, {80, 24}, {120, 40}} {
		for name, setup := range scenes {
			m := astraModel(t, size[0], size[1])
			setup(&m)
			m.layout()
			frame := m.View()
			if w, h := lipgloss.Width(frame), lipgloss.Height(frame); w > size[0] || h > size[1] {
				t.Errorf("%s %dx%d: frame %dx%d exceeds terminal:\n%s", name, size[0], size[1], w, h, sanitizeANSI(frame))
			}
			if plain := sanitizeANSI(frame); !strings.Contains(plain, "12.3k/200k") {
				t.Errorf("%s %dx%d: frame lost the context triplet:\n%s", name, size[0], size[1], plain)
			}
		}
	}
}
