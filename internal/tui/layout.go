package tui

import (
	"fmt"
	"os"
	"strings"

	"github.com/charmbracelet/lipgloss"
)

// presentationSegment lets View reserve rows from the bottom of the screen
// while keeping the recent transcript as the only elastic region. A segment
// may contain styled lines; measurement always uses terminal cells rather than
// bytes.
type presentationSegment struct {
	text      string
	mandatory bool
}

func presentationRows(text string, width int) []string {
	if text == "" {
		return nil
	}
	width = max(1, width)
	wrapped := lipgloss.NewStyle().Width(width).Render(text)
	rows := strings.Split(strings.TrimRight(wrapped, "\n"), "\n")
	if len(rows) == 1 && rows[0] == "" {
		return nil
	}
	return rows
}

func presentationHeight(text string, width int) int {
	return len(presentationRows(text, width))
}

// fitPresentation keeps the bottom controls visible and trims only the
// elastic transcript segment when a short terminal cannot show all history.
// Decision surfaces and persistent settings are mandatory, so their rows are
// retained even when the transcript has to collapse to its last line.
func fitPresentation(segments []presentationSegment, width, height int) string {
	if width <= 0 {
		width = 1
	}
	if height <= 0 {
		return ""
	}
	rows := make([][]string, len(segments))
	total := 0
	elastic := -1
	for i, segment := range segments {
		rows[i] = presentationRows(segment.text, width)
		total += len(rows[i])
		if !segment.mandatory && elastic < 0 {
			elastic = i
		}
	}
	if total < height && elastic >= 0 {
		// Only the transcript absorbs spare rows; controls stay bottom-aligned.
		rows[elastic] = append(rows[elastic], make([]string, height-total)...)
	}
	if total > height && elastic >= 0 {
		need := total - height
		if need >= len(rows[elastic]) {
			rows[elastic] = nil
		} else {
			rows[elastic] = rows[elastic][need:]
		}
	}
	// A very narrow terminal can still leave more rows than its height after
	// trimming the transcript (for example a multi-line composer). Preserve the
	// latest rows of the complete surface as a final safety valve; callers keep
	// the raw transcript and can reopen it in the reader.
	all := make([]string, 0, min(height, total))
	for _, segmentRows := range rows {
		all = append(all, segmentRows...)
	}
	if len(all) > height {
		all = all[len(all)-height:]
	}
	return strings.Join(all, "\n")
}

func wrapPersistentStatus(text string, width int) string {
	if text == "" {
		return ""
	}
	return strings.Join(presentationRows(text, max(1, width)), "\n")
}

// frameChrome is the one measurement/rendering contract for all bottom and
// header components. Both the viewport budget and View use these exact rows.
type frameChrome struct {
	header, tasks, surface, input, footer string
}

// Base chrome never depends on which transient panel currently owns focus.
func (m *Model) composeChrome() frameChrome {
	base := *m
	base.exitConfirm = false
	base.reader = nil
	base.detail = nil
	base.picker = nil
	base.question = nil
	base.approval = nil
	base.histSearch = nil
	base.showContextDetail = false
	base.cmdSug = nil
	base.cmdArgHint = ""
	base.fileMention = nil
	base.tasksVisible = false
	c := frameChrome{header: m.headerPresentation(), surface: m.bottomSurface(), input: base.renderInput(), footer: base.renderFooter()}
	// The one reserved row directly above the composer is the bottom-pane hint
	// lane: the status lane (activity, pending operations, notices) takes its
	// left edge, a command receipt ("effort → xhigh") fills in when the status
	// is quiet, and the copy toast is right-aligned. The row always exists, so
	// none of them shifts the transcript when it appears or expires.
	if c.input != "" {
		toast := ""
		if m.copiedToast != "" {
			toast = styleHints.Render(truncateDisplay(m.copiedToast, max(1, m.width)))
		}
		budget := max(1, m.width-lipgloss.Width(toast)-1)
		row := base.renderStatus()
		if row == "" {
			row = base.renderComposerFeedback(budget)
		} else if lipgloss.Width(row) > budget {
			row = truncateDisplay(row, budget)
		}
		if row != "" || toast != "" {
			pad := m.width - lipgloss.Width(row) - lipgloss.Width(toast)
			if row != "" && toast != "" && pad < 1 {
				pad = 1
			}
			row += strings.Repeat(" ", max(0, pad)) + toast
		}
		lane := row
		if goalRow := base.renderGoalBanner(m.width); goalRow != "" {
			lane = goalRow + "\n" + row
		}
		c.input = "\n" + lane + "\n" + c.input
		if pending := m.renderPendingInputs(); pending != "" {
			c.input = pending + "\n" + c.input
		}
		if bg := m.renderBackgroundProcesses(); bg != "" {
			c.input = bg + "\n" + c.input
		}
	}
	if !m.hasSnapshot {
		if state := base.renderPersistentStatus(); state != "" {
			c.footer = indentBlock(state) + "\n" + c.footer
		}
	}
	if shelf := m.renderAgentShelf(); shelf != "" {
		c.footer += "\n" + shelf
	}
	return c
}
func (c frameChrome) fixedHeight(width int) int {
	total := 0
	for _, text := range []string{c.header, c.tasks, c.input, c.footer} {
		total += presentationHeight(text, width)
	}
	return total
}
func (c frameChrome) segments(body string) []presentationSegment {
	return []presentationSegment{
		{text: c.header, mandatory: true}, {text: body},
		{text: c.tasks, mandatory: true},
		{text: c.surface, mandatory: true}, {text: c.input, mandatory: true}, {text: c.footer, mandatory: true},
	}
}

// layout recomputes viewport/input sizes after a resize.
func (m *Model) layout() {
	if m.width <= 0 || m.height <= 0 {
		return
	}
	m.textarea.SetWidth(max(1, m.width-1))
	m.textarea.SetHeight(m.desiredInputHeight())
	// Keep the no-popup baseline in terms of the same wrapped presentation
	// segments View uses. A fixed one-row guess causes the transcript anchor to
	// drift when the status/footer or composer wraps on a narrow terminal.
	m.baseVpH = max(1, m.height-m.fixedPresentationHeight())
	m.syncViewportHeight()
	m.viewport.Width = m.width
	m.render()
	if m.followOutput {
		m.viewport.GotoBottom()
	}
}

// fixedPresentationHeight measures the chrome that is present even when no
// popup is open. Optional decision, selector, and command-suggestion surfaces
// are measured separately so baseVpH remains a stable no-popup anchor.
func (m *Model) fixedPresentationHeight() int {
	if m == nil {
		return 0
	}
	width := m.width
	if width <= 0 {
		width = m.viewport.Width
	}
	width = max(1, width)
	return m.composeChrome().fixedHeight(width)
}

// headerPresentation is shared by View and the viewport row budget.
// A single source lets state changes (active child count,
// target selection, or a narrow route label) update the viewport immediately,
// without waiting for a terminal resize.
func (m *Model) headerPresentation() string {
	if m == nil {
		return ""
	}
	if m.inlineMode && !m.childDetailScreen() {
		if summary := m.pendingDecisionSummary(); summary != "" {
			return styleRunning.Render(summary)
		}
		return ""
	}
	// Compact header for the managed terminal frame:
	// ccdp │ ● main                                    ~/project/ccdp
	// Or when viewing subagent:
	// ccdp │ ◐ sec-auditor · running · 1/2             [Esc] Return to main
	brand := styleBrand.Bold(true).Render("ccdp")
	div := styleDivider.Render(" │ ")

	var leftCrumb string
	var right string

	isSubagent := m.routing != nil && m.sessionID != m.routing.rootID
	if isSubagent {
		dot := styleAgentRun.Render("◐")
		name := m.sessionID
		status := "running"
		for _, row := range m.routing.rows {
			if string(row.SessionID) == m.sessionID {
				if t := childDisplayName(row); t != "" {
					name = t
				}
				if s := strings.TrimSpace(row.Run.Status); s != "" {
					status = s
				}
				break
			}
		}
		crumb := lipgloss.NewStyle().Bold(true).Foreground(colorText).Render(displayLabel(name))
		if status != "" {
			crumb += styleHints.Render(" · " + displayLabel(status))
		}
		if idx, total := m.agentOrdinal(); idx > 0 && total > 1 {
			crumb += styleHints.Render(fmt.Sprintf(" · %d/%d", idx, total))
		}
		leftCrumb = dot + " " + crumb
		right = styleBrand.Render("[Esc] Return to main")
	} else {
		dot := styleToolOK.Render("●")
		crumb := lipgloss.NewStyle().Bold(true).Foreground(colorText).Render("main")
		var active, approvals int
		if m.routing != nil {
			for _, row := range m.routing.rows {
				if row.Run.Active() {
					active++
				}
				if row.Approval != nil || row.Question != nil {
					approvals++
				}
			}
		}
		if active > 0 {
			crumb += " " + styleHints.Render(fmt.Sprintf("(%d active · Ctrl+A)", active))
		}
		if approvals > 0 {
			crumb += " " + styleRunning.Render(fmt.Sprintf("(%d awaiting decision)", approvals))
		}
		leftCrumb = dot + " " + crumb
		ws := shortenPath(displayLabel(m.workspace))
		if ws != "" {
			right = styleHints.Render(truncateDisplay(ws, 36))
		}
	}

	left := brand + div + leftCrumb
	leftWidth := lipgloss.Width(stripANSI(left))
	rightWidth := lipgloss.Width(stripANSI(right))

	if m.width <= 0 {
		return left
	}
	if leftWidth+rightWidth+1 <= m.width {
		gap := m.width - leftWidth - rightWidth
		return left + strings.Repeat(" ", gap) + right
	}
	if leftWidth <= m.width {
		return left
	}
	return truncateDisplay(left, m.width)
}

func shortenPath(path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	home, err := os.UserHomeDir()
	if err == nil && home != "" && strings.HasPrefix(path, home) {
		return "~" + strings.TrimPrefix(path, home)
	}
	return path
}

func (m *Model) optionalPresentationHeight() int {
	if m == nil {
		return 0
	}
	width := m.width
	if width <= 0 {
		width = m.viewport.Width
	}
	return presentationHeight(m.composeChrome().surface, max(1, width))
}

// syncViewportHeight reserves exactly the rows occupied by the currently
// rendered decision/selector/suggestion surfaces. The measurements use the
// presentation helpers, so wrapped descriptions and multi-line hints consume
// their real terminal rows instead of a guessed popup constant.
func (m *Model) syncViewportHeight() {
	if m.height > 0 {
		// Status, routing, and footer rows can change without a WindowSizeMsg.
		// Refresh the baseline on every sync so a child target or a wrapped
		// notice never steals the first transcript row.
		m.baseVpH = max(1, m.height-m.fixedPresentationHeight())
	}
	h := m.baseVpH
	if h == 0 {
		if m.height > 0 {
			h = max(1, m.height-m.fixedPresentationHeight())
		} else {
			h = 20 // sane default before the first WindowSizeMsg
		}
	}
	if m.height <= 0 {
		// Before the first WindowSizeMsg the renderer has no terminal width or
		// height to measure against. Keep the constructor/test fallback usable;
		// real frames take the measured path below as soon as the window size is
		// known.
		if n := len(m.cmdSug); n > 0 {
			n = min(n, m.cmdSuggestionPageSize())
			if len(m.cmdSug) > n {
				n++
			}
			h -= n + 2
		} else if m.cmdArgHint != "" {
			h -= 2
		}
		if m.picker != nil && m.picker.inline {
			h -= m.pickerVisibleRows() + 3
		}
	} else {
		if !m.overlaySurface() {
			h -= m.optionalPresentationHeight()
		}
	}
	if h < 1 {
		h = 1
	}
	m.viewport.Height = h
}
