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
	// cmdSug is the live slash-command / subcommand autocomplete list rendered
	// flush above the composer while the user is typing a "/" command.
	// cmdArgHint shows a single-line parameter usage hint once a command or
	// subcommand with free-form arguments is followed by whitespace.
	cmdSug     []cmdSuggestion
	cmdSugIdx  int
	cmdArgHint string
	cmdArgCmd  string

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

// cmdSuggestion is one entry in the live slash-command / subcommand palette.
type cmdSuggestion struct {
	Name        string
	Label       string
	InsertText  string
	Description string
	Meta        string
	HasChildren bool
	NeedsArgs   bool
}

// renderCmdSuggest draws the slash-command / subcommand palette flush above
// the composer with fixed two-column alignment and dynamic current-state hints.
func (m *Model) renderCmdSuggest() string {
	if len(m.cmdSug) == 0 && m.cmdArgHint == "" {
		return ""
	}
	width := 76
	if m.width > 0 {
		width = max(8, m.width)
	}
	inner := max(4, width-2)
	divider := styleDivider.Render(strings.Repeat("─", width))

	if len(m.cmdSug) == 0 {
		prefix := styleCmdSugSel.Render(truncateDisplay(m.cmdArgCmd, max(1, inner/2)))
		hint := ""
		if rem := inner - lipgloss.Width(prefix) - 4; rem > 0 {
			hint = "  " + styleCmdDesc.Render(truncateDisplay(m.cmdArgHint, rem))
		}
		return divider + "\n  " + prefix + hint
	}

	start, end := m.cmdSuggestionWindow()
	visible := m.cmdSug[start:end]

	// Compute a stable left-column width across the entire result set so
	// scrolling never makes the description column jump sideways.
	colWidth := 16
	for _, item := range m.cmdSug {
		if w := lipgloss.Width(item.Label); w > colWidth {
			colWidth = w
		}
	}
	maxCol := max(8, min(24, inner/2))
	colWidth = min(colWidth, maxCol)

	var sb strings.Builder
	sb.WriteString(divider)
	sb.WriteByte('\n')
	for i, item := range visible {
		absolute := start + i
		selected := absolute == m.cmdSugIdx

		labelText := truncateDisplay(item.Label, colWidth)
		pad := strings.Repeat(" ", max(0, colWidth-lipgloss.Width(labelText)))

		prefix := "  "
		labelStyle := styleCmdSug
		descStyle := styleCmdDesc
		metaStyle := styleStatus
		if selected {
			prefix = styleCmdSugSel.Render("❯") + " "
			labelStyle = styleCmdSugSel
			descStyle = styleCmdDescSel
			metaStyle = styleCmdMeta
		}

		sb.WriteString(" ")
		sb.WriteString(prefix)
		sb.WriteString(labelStyle.Render(labelText))
		sb.WriteString(pad)

		descBudget := max(0, inner-3-colWidth-2)
		if descBudget > 0 && (item.Description != "" || item.Meta != "") {
			sb.WriteString("  ")
			if item.Meta != "" {
				metaText := " · " + item.Meta
				metaWidth := lipgloss.Width(metaText)
				if item.Description != "" && metaWidth+4 < descBudget {
					sb.WriteString(descStyle.Render(truncateDisplay(item.Description, descBudget-metaWidth)))
					sb.WriteString(metaStyle.Render(metaText))
				} else if item.Description != "" {
					sb.WriteString(descStyle.Render(truncateDisplay(item.Description, descBudget)))
				} else {
					sb.WriteString(metaStyle.Render(truncateDisplay(item.Meta, descBudget)))
				}
			} else {
				sb.WriteString(descStyle.Render(truncateDisplay(item.Description, descBudget)))
			}
		}
		sb.WriteByte('\n')
	}
	if len(m.cmdSug) > len(visible) {
		pos := fmt.Sprintf("   %d–%d / %d · ↑/↓ 滚动 · PgUp/PgDn 翻页", start+1, end, len(m.cmdSug))
		sb.WriteString(styleHints.Render(truncateDisplay(pos, width)))
		sb.WriteByte('\n')
	}
	return strings.TrimRight(sb.String(), "\n")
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

func (m Model) visibleBackgroundProcesses() []protocol.ProcessState {
	var active []protocol.ProcessState
	for _, p := range m.snapshot.BackgroundProcesses {
		if p.Released || p.Terminal() || !p.Background {
			continue
		}
		active = append(active, p)
	}
	return active
}

func (m Model) renderBackgroundProcesses() string {
	procs := m.visibleBackgroundProcesses()
	if len(procs) == 0 {
		return ""
	}
	limit := min(3, max(1, m.height/6))
	rows := make([]string, 0, limit)
	for i, p := range procs {
		if i >= limit {
			break
		}
		label := "后台运行中"
		if i == limit-1 && len(procs) > limit {
			label += fmt.Sprintf(" (+%d)", len(procs)-limit)
		}
		summary := strings.TrimSpace(p.Description)
		if summary == "" {
			summary = strings.TrimSpace(p.Command)
		}
		if summary == "" {
			summary = p.ID
		}
		summary = strings.Join(strings.Fields(sanitizeANSI(summary)), " ")
		prefix := " " + styleToolRun.Render("•") + " "
		rows = append(rows, prefix+styleHints.Render(truncateDisplay(label+" · "+summary, max(1, m.width-3))))
	}
	return strings.Join(rows, "\n")
}
