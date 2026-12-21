package tui

import (
	"fmt"
	"regexp"
	"strings"
	"time"

	"ccdp/internal/protocol"
	"github.com/charmbracelet/bubbles/textarea"
	"github.com/charmbracelet/lipgloss"
)

// composerState owns the state of its component within a session.
type composerState struct {
	lastEscape           time.Time
	textarea             textarea.Model
	clipboard            Clipboard
	clipboardReader      ClipboardReader
	pasteRequest         protocol.CommandID
	inputImages          []protocol.InputImage
	selectedImage        int
	inputRetry           *inputRetry
	historyImages        map[int][]protocol.InputImage
	expiredHistoryImages map[int]bool
	missingHistoryImages bool
	history              []string
	historyIdx           int
	historyDraft         *composerDraft
	// cmdSug is the live slash-command autocomplete list (popup above the
	// input) while the user is typing a command name after "/". cmdSugIdx is
	// the highlighted entry; navigation covers the complete result set while
	// the popup renders a small window around the selection.
	cmdSug    []string
	cmdSugIdx int

	// histSearch is the transient reverse-search state opened by ctrl+r. It is
	// nil except while the search prompt owns the key stream.
	histSearch *historySearch

	// fileMention is the transient @-completion popup for the trailing composer
	// token. It is nil except while a mention is being completed.
	fileMention *fileMention
	// pasteFold retains the original long paste while its compact preview is
	// shown near the composer. The underlying textarea always remains editable.
	pasteFold *pasteFoldState
}

// composerDraft preserves the unsent input while browsing submitted history.
type composerDraft struct {
	text          string
	images        []protocol.InputImage
	paste         *pasteFoldState
	missingImages bool
}

// replay distinguishes an unknown transport outcome from a confirmed refusal.
// The retained command is immutable and contains the complete submitted input.
type inputRetry struct {
	command protocol.Command
	replay  bool
}

func (m *Model) renderInput() string {
	if !m.composerVisible() {
		return ""
	}
	placeholder := ""
	if m.routing != nil && m.sessionID != m.routing.rootID {
		agentName := m.sessionID
		for _, row := range m.routing.rows {
			if string(row.SessionID) == m.sessionID {
				if t := childDisplayName(row); t != "" {
					agentName = t
				}
				break
			}
		}
		placeholder = fmt.Sprintf("Message %s directly... (Esc to return to main)", truncateDisplay(agentName, 20))
	} else {
		placeholder = composerPlaceholder
	}

	return m.composerState.render(m.width, placeholder)
}

func (m *composerState) render(width int, placeholder string) string {
	m.textarea.Placeholder = placeholder

	// A full-width background separates the transcript from the composer so the
	// input stays easy to find as output streams. The background is neutral: brand
	// colour is reserved for the cursor and header, which keeps the chrome calm
	// while a turn is running.
	composer := m.textarea.View()
	if m.pasteFold != nil && !m.pasteFold.Expanded {
		// The full literal remains in textarea.Value for submit/copy, but a
		// collapsed paste should not occupy five ordinary composer rows. Ctrl+E
		// switches back to the editable textarea without touching that source.
		composer = styleStatus.Render(truncateDisplay("  "+m.pasteFold.summary(), max(1, width-4)))
	}
	return paintComposerBackground(lipgloss.NewStyle().Background(colorInputBackground).
		Padding(0, 0, 1, 0).
		Width(max(1, width)).
		MaxWidth(width).
		Render(m.imageInputSummary(width) + composer))
}

// A nested viewport pads its rows after resetting SGR. An enclosing Lip Gloss
// background does not repaint those existing spaces. Restore the composer's
// background after each SGR sequence, preserving foreground/bold/reverse cursor
// attributes, and reset at the boundary so the footer is unaffected.
var composerSGR = regexp.MustCompile(`\x1b\[[0-9;:]*m`)

func paintComposerBackground(view string) string {
	sample := lipgloss.NewStyle().Background(colorInputBackground).Render(" ")
	background := strings.SplitN(sample, " ", 2)[0]
	if background == "" {
		return view
	} // NO_COLOR / ASCII output
	return background + composerSGR.ReplaceAllStringFunc(view, func(s string) string {
		return s + background
	}) + "\x1b[0m"
}

// renderCmdSuggest draws the slash-command autocomplete popup above the input
// while the user is typing a "/" command. The highlighted entry carries a ❯.
func (m *Model) renderCmdSuggest() string {
	if len(m.cmdSug) == 0 {
		return ""
	}
	start, end := m.cmdSuggestionWindow()
	visible := m.cmdSug[start:end]
	available := 72
	if m.width > 0 {
		available = max(4, m.width-6)
	}
	maxName := 0
	for _, name := range visible {
		if l := lipgloss.Width("/" + name); l > maxName {
			maxName = l
		}
	}
	maxName = min(maxName, max(1, available-4))
	var sb strings.Builder
	for i, name := range visible {
		absolute := start + i
		label := truncateDisplay("/"+name, maxName)
		label += strings.Repeat(" ", max(0, maxName-lipgloss.Width(label)))
		description := ""
		if entry, ok := commandCatalog.Lookup(name); ok {
			description = entry.Help
		} else if custom := m.findCustomCommand(name); custom != nil {
			description = "custom command · " + custom.source + " scope"
		}
		remaining := max(1, available-2-maxName-2)
		if description != "" {
			description = truncateDisplay(description, remaining)
		}
		line := label
		if description != "" {
			line += "  " + styleStatus.Render(description)
		}
		if absolute == m.cmdSugIdx {
			line = "❯ " + styleCmdSugSel.Render(line)
		} else {
			line = "  " + styleCmdSug.Render(line)
		}
		sb.WriteString(line)
		sb.WriteString("\n")
	}
	if len(m.cmdSug) > len(visible) {
		sb.WriteString("  " + styleCmdSug.Render(fmt.Sprintf("↑/↓ %d–%d of %d  ·  fn+↑/↓ jump",
			start+1, end, len(m.cmdSug))))
		sb.WriteString("\n")
	}
	return lipgloss.NewStyle().Border(lipgloss.RoundedBorder(), true, false, false, false).
		BorderForeground(colorBorder).
		Padding(0, 1).
		Render(strings.TrimRight(sb.String(), "\n")) + "\n"
}

func (m *Model) cmdSuggestionWindow() (start, end int) {
	pageSize := m.cmdSuggestionPageSize()
	end = min(len(m.cmdSug), pageSize)
	if m.cmdSugIdx >= end {
		end = min(len(m.cmdSug), m.cmdSugIdx+1)
		start = end - pageSize
	}
	return max(0, start), end
}

// Pending input previews are composer chrome, never transcript cells or
// transient notices. Local operations cover the gap before admission appears
// in a snapshot; the runtime queue also covers reconnects and other clients.
func (m Model) visiblePendingInputs() []protocol.InputView {
	var inputs []protocol.InputView
	seen := make(map[protocol.InputID]bool)
	delivered := make(map[protocol.InputID]bool)
	for _, op := range m.operations {
		if op.Type == protocol.CommandSubmitInput && op.TurnID != "" {
			delivered[op.InputID] = true
		}
	}
	appendInput := func(input protocol.InputView) {
		if input.Strategy == protocol.InputMessage || seen[input.ID] || delivered[input.ID] {
			return
		}
		// A user event may precede the state snapshot that removes this input.
		if pos, ok := m.positions[protocol.InputMessageID(input.ID)]; ok && m.confirmedItems[pos.confirmed].turnID != "" {
			return
		}
		seen[input.ID] = true
		inputs = append(inputs, input)
	}
	for _, input := range m.pendingInputs {
		appendInput(input)
	}
	for _, op := range m.activeInputOperations() {
		if op.TurnID != "" || !op.Recoverable || op.InputCommand == nil || op.SessionID.String() != m.sessionID {
			continue
		}
		input := op.InputCommand.Input
		text := input.Text
		if len(input.Images) > 0 {
			text += fmt.Sprintf(" [%d images]", len(input.Images))
		}
		appendInput(protocol.InputView{ID: op.InputID, Text: text, Strategy: input.Strategy})
	}
	return inputs
}

func (m Model) renderPendingInputs() string {
	inputs := m.visiblePendingInputs()
	if len(inputs) == 0 {
		return ""
	}
	// Bound the shelf so long drafts and multiple submissions cannot displace
	// the composer on small terminals. Full text stays in the queue/history.
	limit := min(3, max(1, m.height/6))
	rows := make([]string, 0, limit)
	for i, input := range inputs {
		if i >= limit {
			break
		}
		label := "queued"
		if input.Strategy == protocol.InputFollowup {
			label = "follow_up"
		}
		if i == limit-1 && len(inputs) > limit {
			label += fmt.Sprintf(" (+%d)", len(inputs)-limit)
		}
		text := strings.Join(strings.Fields(sanitizeANSI(input.Text)), " ")
		rows = append(rows, " "+styleHints.Render(truncateDisplay(label+" · "+text, max(1, m.width-2))))
	}
	return strings.Join(rows, "\n")
}
