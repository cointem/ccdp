package tui

import (
	"fmt"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

func TestDetailsOverlayAtClickedRecord(t *testing.T) {
	for _, kind := range []string{"tool", "thinking"} {
		for _, width := range []int{40, 80, 120} {
			for _, offset := range []int{0, 3} {
				t.Run(fmt.Sprintf("%s/%d/%d", kind, width, offset), func(t *testing.T) {
					m := astraModel(t, width, 30)
					for i := 0; i < 5; i++ {
						m.items = append(m.items, historyCell{kind: "assistant", text: fmt.Sprintf("before %d", i)})
					}
					m.items = append(m.items, historyCell{kind: kind, toolID: "target", toolName: "Bash", text: "DETAIL_CONTENT", status: "success"})
					for i := 0; i < 30; i++ {
						m.items = append(m.items, historyCell{kind: "assistant", text: fmt.Sprintf("after %d", i)})
					}
					m.layout()
					m.followOutput = false
					m.viewport.SetYOffset(offset)
					target := m.clickTargets[0]
					y := presentationHeight(m.headerPresentation(), width) + target.line - offset
					before := strings.Split(stripANSI(m.View()), "\n")
					h := m.viewport.Height
					clickAt(&m, 2, y)
					m.syncViewportHeight()
					after := strings.Split(stripANSI(m.View()), "\n")
					if m.detail == nil || m.detailRow != y || !strings.Contains(after[y], "[click to collapse]") {
						t.Fatalf("detail not at clicked row %d", y)
					}
					end := min(m.height-presentationHeight(m.composeChrome().input, width)-presentationHeight(m.composeChrome().footer, width), y+presentationHeight(m.renderDetailPopover(), width))
					if m.viewport.Height != h || m.viewport.YOffset != offset {
						t.Fatal("changed transcript layout")
					}
					for i := range before {
						if (i < y || i >= end) && before[i] != after[i] {
							t.Fatalf("uncovered row %d changed", i)
						}
					}
					m.handleKey(tea.KeyMsg{Type: tea.KeyEsc})
					if stripANSI(m.View()) != strings.Join(before, "\n") {
						t.Fatal("close did not restore original frame")
					}
				})
			}
		}
	}
}

func TestClickSecondThoughtOpensItsOwnContent(t *testing.T) {
	for _, withIDs := range []bool{false, true} {
		t.Run(fmt.Sprint(withIDs), func(t *testing.T) {
			m := astraModel(t, 100, 30)
			first := historyCell{kind: "thinking", text: "FIRST_THOUGHT", status: "completed"}
			second := historyCell{kind: "thinking", text: "SECOND_THOUGHT", status: "completed"}
			if withIDs {
				first.messageID = "reasoning:turn1"
				second.messageID = "reasoning:turn2"
			}
			m.items = []historyCell{first, {kind: "assistant", text: "first reply"}, {kind: "user", text: "second request"}, second}
			m.layout()
			var targets []clickTarget
			for _, target := range m.clickTargets {
				if target.kind == "thought" {
					targets = append(targets, target)
				}
			}
			if len(targets) != 2 || targets[0].id == targets[1].id {
				t.Fatalf("aliased thought targets: %+v", targets)
			}
			y := presentationHeight(m.headerPresentation(), m.width) + targets[1].line - m.viewport.YOffset
			clickAt(&m, 2, y)
			got := stripANSI(m.renderDetailPopover())
			if !strings.Contains(got, "SECOND_THOUGHT") || strings.Contains(got, "FIRST_THOUGHT") || m.detailRow != y {
				t.Fatalf("wrong thought at row %d: %s", m.detailRow, got)
			}
			m.items[3].text = "SECOND_THOUGHT_UPDATED"
			if got = m.renderDetailPopover(); !strings.Contains(got, "SECOND_THOUGHT_UPDATED") {
				t.Fatalf("refresh used wrong thought: %s", got)
			}
			m.handleKey(tea.KeyMsg{Type: tea.KeyEsc})
			y = presentationHeight(m.headerPresentation(), m.width) + targets[0].line - m.viewport.YOffset
			clickAt(&m, 2, y)
			if got = m.renderDetailPopover(); !strings.Contains(got, "FIRST_THOUGHT") || strings.Contains(got, "SECOND_THOUGHT") {
				t.Fatalf("first thought mismatch: %s", got)
			}
		})
	}
}

func TestOverlayRetainsBoundedDetailContents(t *testing.T) {
	for _, kind := range []string{"tool", "thinking"} {
		t.Run(kind, func(t *testing.T) {
			m := astraModel(t, 120, 60)
			lines := make([]string, 30)
			for i := range lines {
				lines[i] = fmt.Sprintf("original_line_%02d", i)
			}
			item := historyCell{kind: kind, toolID: "original", toolName: "Bash", toolArgsRaw: `{"command":"echo hello"}`, status: "success", text: strings.Join(lines, "\n")}
			m.items = []historyCell{item}
			m.layout()
			m.toggleToolExpanded("original")
			got := stripANSI(m.renderDetailPopover())
			limit := 25
			if kind == "tool" {
				limit = 20
				for _, want := range []string{"Ran", "├─ Arguments:", "└─ Output:", `{"command":"echo hello"}`} {
					if !strings.Contains(got, want) {
						t.Fatalf("missing original content %q: %s", want, got)
					}
				}
			}
			if !strings.Contains(got, "[click to collapse]") || !strings.Contains(got, lines[limit-1]) || strings.Contains(got, lines[limit]) || !strings.Contains(got, fmt.Sprintf("(%d more lines)", 30-limit)) {
				t.Fatalf("original preview boundaries changed: %s", got)
			}
			for _, unexpected := range []string{"Thought details", "Bash details", "wheel scroll", "Esc or click close"} {
				if strings.Contains(got, unexpected) {
					t.Fatalf("added detail text %q", unexpected)
				}
			}
			if m.items[0].text != item.text {
				t.Fatal("changed source")
			}
		})
	}
}

func TestLiveThoughtCannotOpenDetails(t *testing.T) {
	for _, status := range []string{"running", "streaming"} {
		m := astraModel(t, 100, 30)
		m.items = []historyCell{{kind: "thinking", toolID: "live", text: "first", status: status}}
		m.layout()
		for _, target := range m.clickTargets {
			if target.kind == "thought" {
				t.Fatal("live thought has a click target")
			}
		}
		m.toggleToolExpanded("live")
		if m.detail != nil {
			t.Fatal("live thought opened details")
		}
		before := m.View()
		m.handleMouse(tea.MouseMsg{X: 3, Y: presentationHeight(m.headerPresentation(), m.width), Button: tea.MouseButtonLeft, Action: tea.MouseActionPress})
		if m.detail != nil || m.View() != before {
			t.Fatal("click changed live thought")
		}
		m.items[0].text = "first\nsecond delta"
		m.render()
		if !strings.Contains(m.View(), "second delta") {
			t.Fatal("live text did not update inline")
		}
		m.items[0].status = "completed"
		m.render()
		if strings.Contains(m.View(), "second delta") {
			t.Fatal("completed thought did not collapse")
		}
		m.toggleToolExpanded("live")
		if m.detail == nil || !strings.Contains(m.renderDetailPopover(), "second delta") {
			t.Fatal("completed thought cannot be reopened")
		}
	}
}

func TestDiffWordLevelHighlight(t *testing.T) {
	diff := "diff --git a/foo.go b/foo.go\n--- a/foo.go\n+++ b/foo.go\n@@ -1,1 +1,1 @@\n-var totalCount = 10\n+var totalCount = 20\n"
	rendered := renderDiff(diff, 80)
	clean := sanitizeANSI(rendered)

	if !strings.Contains(clean, "var totalCount = 10") || !strings.Contains(clean, "var totalCount = 20") {
		t.Fatalf("clean text missing modified lines:\n%s", clean)
	}

	// Verify wordDiff function directly
	delSegs, addSegs := wordDiff("var totalCount = 10", "var totalCount = 20")
	if len(delSegs) == 0 || len(addSegs) == 0 {
		t.Fatalf("wordDiff returned empty segments")
	}

	foundChangedDel := false
	for _, s := range delSegs {
		if s.text == "10" && s.changed {
			foundChangedDel = true
		}
		if s.text == "totalCount" && s.changed {
			t.Errorf("totalCount should not be marked changed in deletion")
		}
	}
	if !foundChangedDel {
		t.Errorf("did not mark '10' as changed in deletion segments: %+v", delSegs)
	}

	foundChangedAdd := false
	for _, s := range addSegs {
		if s.text == "20" && s.changed {
			foundChangedAdd = true
		}
		if s.text == "totalCount" && s.changed {
			t.Errorf("totalCount should not be marked changed in addition")
		}
	}
	if !foundChangedAdd {
		t.Errorf("did not mark '20' as changed in addition segments: %+v", addSegs)
	}
}

func TestDiffTokenizeWords(t *testing.T) {
	tokens := tokenizeWords("foo.Bar_123 += (a + b)")
	expected := []string{"foo", ".", "Bar_123", " += (", "a", " + ", "b", ")"}
	if len(tokens) != len(expected) {
		t.Fatalf("token count mismatch: got %v, want %v", tokens, expected)
	}
	for i := range tokens {
		if tokens[i] != expected[i] {
			t.Errorf("token %d mismatch: got %q, want %q", i, tokens[i], expected[i])
		}
	}
}

func TestSelectorsGrowWithTerminalAndPageByVisibleRows(t *testing.T) {
	for _, height := range []int{16, 24, 40, 56} {
		m := astraModel(t, 100, height)
		options := make([]SelectorOption, 40)
		for i := range options {
			options[i] = SelectorOption{ID: fmt.Sprint(i), Label: fmt.Sprintf("model-%d", i)}
		}
		m.startSelectorAt("Model", options, 0, true, selectorAction{Kind: selectorModel})
		visible := m.pickerVisibleRows()
		if height >= 40 && visible <= 10 {
			t.Fatalf("tall terminal still limited to %d rows", visible)
		}
		m.handlePickerKey(tea.KeyMsg{Type: tea.KeyPgDown})
		if m.picker.Index != visible {
			t.Fatalf("page step %d != visible rows %d", m.picker.Index, visible)
		}
		m.layout()
		frame := sanitizeANSI(m.View())
		if !strings.Contains(frame, fmt.Sprintf("model-%d", visible)) || !strings.Contains(frame, "esc cancel") {
			t.Fatalf("selection or controls clipped: %s", frame)
		}
		if lipgloss.Height(frame) > height || lipgloss.Width(frame) > 100 {
			t.Fatal("frame overflow")
		}
	}
}

func TestApprovalAndContextUseLargeTerminalSpace(t *testing.T) {
	m := astraModel(t, 160, 56)
	m.approval = &approvalPrompt{Tool: "Bash", Command: strings.Repeat("command detail\n", 40)}
	if m.approvalVisibleRows() <= 8 {
		t.Fatal("approval retains fixed small height")
	}
	if lipgloss.Width(m.renderContextDetailPopover()) <= 54 {
		t.Fatal("context retains fixed small width")
	}
	m.width = 24
	if lipgloss.Width(m.renderContextDetailPopover()) > 24 {
		t.Fatal("narrow context overflows")
	}
}

func TestTransientPanelsPreserveBaseFrame(t *testing.T) {
	panels := map[string]func(*Model){
		"approval": func(m *Model) { m.deferredApproval = "" },
		"question": func(m *Model) { m.question.deferred = false },
		"model": func(m *Model) {
			m.startSelectorAt("Model", []SelectorOption{{ID: "one", Label: "one"}, {ID: "two", Label: "two"}}, 0, true, selectorAction{Kind: selectorModel})
		},
		"permission": func(m *Model) {
			m.startSelectorAt("Permission", []SelectorOption{{ID: "manual", Label: "manual"}}, 0, true, selectorAction{Kind: selectorMode})
		},
		"effort":  func(m *Model) { m.startGenerationSelector("effort") },
		"context": func(m *Model) { m.showContextDetail = true },
		"tasks":   func(m *Model) { m.snapshot.Tasks = sampleTasks(); m.tasksVisible = true },
		"history": func(m *Model) { m.history = []string{"previous input"}; m.startHistorySearch() },
		"exit":    func(m *Model) { m.exitConfirm = true },
		"tool":    func(m *Model) { m.toggleToolExpanded("tool") },
		"thought": func(m *Model) { m.toggleToolExpanded("thought") },
	}
	for _, width := range []int{24, 40, 80, 120, 200} {
		for name, open := range panels {
			t.Run(fmt.Sprintf("%d/%s", width, name), func(t *testing.T) {
				m := astraModel(t, width, 30)
				m.snapshot.Tasks = sampleTasks()
				if name == "approval" {
					m.approval = &approvalPrompt{ID: "decision", Tool: "Bash", Command: "command"}
					m.deferredApproval = m.approvalKey()
				}
				if name == "question" {
					m.setQuestion(uiQuestionRequest())
					m.question.deferred = true
					m.watchDisconnected = true // Offline Esc closes the panel without resolving the question.
				}
				m.items = []historyCell{{kind: "tool", toolID: "tool", toolName: "Bash", text: strings.Repeat("output\n", 50)}, {kind: "thinking", toolID: "thought", text: strings.Repeat("thought\n", 50)}}
				for i := 0; i < 50; i++ {
					m.items = append(m.items, historyCell{kind: "assistant", text: fmt.Sprintf("record %d", i)})
				}
				m.pushStatus("existing status")
				m.textarea.SetValue("draft\nsecond line")
				m.layout()
				m.followOutput = false
				m.viewport.SetYOffset(3)
				before := stripANSI(m.View())
				h, offset := m.viewport.Height, m.viewport.YOffset
				open(&m)
				m.syncViewportHeight()
				if m.viewport.Height != h || m.viewport.YOffset != offset {
					t.Fatal("panel moved transcript")
				}
				after := strings.Split(stripANSI(m.View()), "\n")
				base := strings.Split(before, "\n")
				chrome := m.composeChrome()
				bottom := m.height - presentationHeight(chrome.input, width) - presentationHeight(chrome.footer, width)
				if !m.composerVisible() {
					bottom = m.height - presentationHeight(chrome.footer, width)
				}
				top := max(0, bottom-presentationHeight(chrome.surface, width))
				if m.detail != nil {
					top = min(m.detailRow, bottom)
				}
				for i := 0; i < top; i++ {
					if after[i] != base[i] {
						t.Fatalf("uncovered row %d changed", i)
					}
				}
				m.handleKey(tea.KeyMsg{Type: tea.KeyEsc})
				m.syncViewportHeight()
				if got := stripANSI(m.View()); got != before {
					t.Fatalf("closing changed underlying frame:\nbefore=%s\nafter=%s", before, got)
				}
			})
		}
	}
}

func TestDetailMouseScrollDoesNotScrollTranscript(t *testing.T) {
	for _, kind := range []string{"tool", "thinking"} {
		t.Run(kind, func(t *testing.T) {
			m := astraModel(t, 80, 24)
			m.items = []historyCell{{kind: kind, toolID: "detail", toolName: "Bash", text: strings.Repeat("detail line\n", 80)}}
			m.layout()
			before := stripANSI(m.View())
			offset, height := m.viewport.YOffset, m.viewport.Height
			target := m.clickTargets[0]
			clickAt(&m, 2, presentationHeight(m.headerPresentation(), m.width)+target.line-offset)
			if m.detail == nil {
				t.Fatal("click did not open details")
			}
			m.handleMouse(tea.MouseMsg{Button: tea.MouseButtonWheelDown})
			if m.detail.offset == 0 {
				t.Fatal("detail did not scroll")
			}
			if m.viewport.YOffset != offset || m.viewport.Height != height {
				t.Fatal("background scrolled")
			}
			m.handleMouse(tea.MouseMsg{Button: tea.MouseButtonLeft, Action: tea.MouseActionPress})
			if m.detail != nil || stripANSI(m.View()) != before {
				t.Fatal("close did not restore exact frame")
			}
		})
	}
}

// A wide terminal should collapse the persistent state and the contextual hints
// onto a single space-between row, matching the calmer one-row chrome of the
// sibling CLIs. A narrow terminal keeps them stacked so the wrapped state and
// the context estimate both stay legible.
func TestFooterCollapsesToSingleRowWhenWide(t *testing.T) {
	m := astraModel(t, 80, 24)
	m.layout()
	footer := m.renderFooter()
	if height := lipgloss.Height(footer); height != 1 {
		t.Fatalf("wide footer should be one row, got %d:\n%s", height, sanitizeANSI(footer))
	}
	if width := lipgloss.Width(footer); width > m.width {
		t.Fatalf("collapsed footer exceeds terminal: %d > %d", width, m.width)
	}
	plain := sanitizeANSI(footer)
	if !strings.Contains(plain, "deepseek-chat") || !strings.Contains(plain, "12.3k/200k") {
		t.Fatalf("collapsed footer lost the state triplet: %q", plain)
	}
	if !strings.Contains(plain, "enter send") {
		t.Fatalf("collapsed footer lost the hints: %q", plain)
	}
	// Right-aligned hints must not crowd the state: at least one space between.
	if strings.Contains(plain, "200kenter") {
		t.Fatalf("state and hints are not separated: %q", plain)
	}
}

func TestFooterStacksWhenNarrow(t *testing.T) {
	m := astraModel(t, 40, 16)
	m.layout()
	plain := sanitizeANSI(m.renderFooter())
	if !strings.Contains(plain, "12.3k/200k") || !strings.Contains(plain, "enter send") {
		t.Fatalf("narrow footer dropped state or hints:\n%s", plain)
	}
}

// Every footer row aligns with the composer's one-cell left padding rather than
// sitting flush-left, and carries no invisible full-width trailing padding.
func TestFooterRowsAreIndentedAndTrimmed(t *testing.T) {
	for _, width := range []int{24, 40, 80, 120} {
		m := astraModel(t, width, 24)
		m.layout()
		for _, line := range strings.Split(sanitizeANSI(m.renderFooter()), "\n") {
			if line == "" {
				continue
			}
			if !strings.HasPrefix(line, " ") {
				t.Fatalf("width %d: footer row is flush-left, want one-cell indent: %q", width, line)
			}
			if strings.HasSuffix(line, " ") {
				t.Fatalf("width %d: footer row kept trailing padding: %q", width, line)
			}
		}
	}
}

// A modal owns Enter, so the footer must show only the persistent state and
// never advertise sending.
func TestFooterDropsHintsDuringModal(t *testing.T) {
	m := astraModel(t, 80, 24)
	m.setQuestion(uiQuestionRequest())
	m.layout()
	plain := strings.ToLower(sanitizeANSI(m.renderFooter()))
	if strings.Contains(plain, "enter send") {
		t.Fatalf("modal footer advertises sending: %q", plain)
	}
	if !strings.Contains(plain, "12.3k/200k") {
		t.Fatalf("modal footer lost the persistent state: %q", plain)
	}
}
