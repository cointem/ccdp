package tui

import (
	"fmt"
	"strings"

	"ccdp/internal/protocol"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

type hooksBrowserState struct {
	events      []protocol.HookEventView
	eventIndex  int
	eventOffset int
	inDetail    bool
	hookIndex   int
	hookOffset  int
}

func (m *Model) openHooksBrowser(report protocol.HooksReport) {
	options := make([]SelectorOption, 0, len(report.Events))
	for _, ev := range report.Events {
		options = append(options, SelectorOption{ID: ev.Name, Label: ev.Name, Description: ev.Description})
	}
	state := &hooksBrowserState{events: append([]protocol.HookEventView(nil), report.Events...)}
	m.picker = &selectorPanel{
		Selector: Selector{Title: "Hook events", Options: options},
		action:   selectorAction{Kind: selectorHooks},
		hooks:    state,
		inline:   true,
	}
	m.modalErr = ""
	m.syncViewportHeight()
}

func (m *Model) handleHooksBrowserKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if m.picker == nil || m.picker.hooks == nil {
		return m, nil
	}
	h := m.picker.hooks
	key := msg.String()
	switch key {
	case "ctrl+c", "q":
		m.picker = nil
		m.syncViewportHeight()
		return m, restoreMouseCmd()
	case "esc":
		if h.inDetail {
			h.inDetail = false
			return m, nil
		}
		m.picker = nil
		m.syncViewportHeight()
		return m, restoreMouseCmd()
	case "left", "h", "backspace":
		if h.inDetail {
			h.inDetail = false
		}
		return m, nil
	case "enter", "right", "l":
		if !h.inDetail && len(h.events) > 0 {
			h.inDetail = true
			h.hookIndex = 0
			h.hookOffset = 0
		}
		return m, nil
	}

	pageSize := max(1, m.hooksBrowserVisibleItems(h))
	if h.inDetail {
		total := 0
		if h.eventIndex >= 0 && h.eventIndex < len(h.events) {
			total = len(h.events[h.eventIndex].Hooks)
		}
		if total == 0 {
			return m, nil
		}
		switch key {
		case "up", "k", "mousewheelup", "wheelup":
			h.hookIndex = max(0, h.hookIndex-1)
		case "down", "j", "mousewheeldown", "wheeldown":
			h.hookIndex = min(total-1, h.hookIndex+1)
		case "pgup", "ctrl+u":
			h.hookIndex = max(0, h.hookIndex-pageSize)
		case "pgdown", "ctrl+d":
			h.hookIndex = min(total-1, h.hookIndex+pageSize)
		case "home", "g":
			h.hookIndex = 0
		case "end", "G":
			h.hookIndex = total - 1
		}
		h.hookOffset = clampHookOffset(h.hookIndex, h.hookOffset, total, pageSize)
		return m, nil
	}

	total := len(h.events)
	if total == 0 {
		return m, nil
	}
	switch key {
	case "up", "k", "mousewheelup", "wheelup":
		h.eventIndex = max(0, h.eventIndex-1)
	case "down", "j", "mousewheeldown", "wheeldown":
		h.eventIndex = min(total-1, h.eventIndex+1)
	case "pgup", "ctrl+u":
		h.eventIndex = max(0, h.eventIndex-pageSize)
	case "pgdown", "ctrl+d":
		h.eventIndex = min(total-1, h.eventIndex+pageSize)
	case "home", "g":
		h.eventIndex = 0
	case "end", "G":
		h.eventIndex = total - 1
	}
	h.eventOffset = clampHookOffset(h.eventIndex, h.eventOffset, total, pageSize)
	m.picker.Index = h.eventIndex
	return m, nil
}

func clampHookOffset(index, offset, total, visible int) int {
	if total <= visible || visible <= 0 {
		return 0
	}
	if index < offset {
		offset = index
	}
	if index >= offset+visible {
		offset = index - visible + 1
	}
	return min(max(0, offset), total-visible)
}

func (m *Model) hooksBrowserTotalHeight() int {
	footerH := presentationHeight(m.renderFooter(), m.width)
	if m.height <= 0 {
		return 24
	}
	return max(10, m.height-footerH)
}

func (m *Model) hooksBrowserVisibleItems(h *hooksBrowserState) int {
	// Reserve: top rule (1) + title (1) + subtitle (1) + blank (1) +
	// optional top/bottom "more" rows (2) + blank (1) + footer hint (1) = 8.
	avail := max(2, m.hooksBrowserTotalHeight()-8)
	return max(1, avail/2)
}

func (m *Model) renderHooksBrowser() string {
	if m == nil || m.picker == nil || m.picker.hooks == nil {
		return ""
	}
	h := m.picker.hooks
	width := max(20, m.width)
	totalH := m.hooksBrowserTotalHeight()

	styleRule := lipgloss.NewStyle().Foreground(theme.Accent)
	styleTitle := lipgloss.NewStyle().Foreground(theme.Accent).Bold(true)
	styleEventName := lipgloss.NewStyle().Foreground(theme.Accent).Bold(true)
	styleEventCount := lipgloss.NewStyle().Foreground(theme.Success)
	styleSelTitle := lipgloss.NewStyle().Foreground(theme.Text).Background(theme.Selection).Bold(true)
	styleSelDesc := lipgloss.NewStyle().Foreground(theme.Muted).Background(theme.Selection)
	styleFooterHint := lipgloss.NewStyle().Foreground(theme.Muted).Italic(true)

	rule := styleRule.Render(strings.Repeat("─", width))

	if h.inDetail && h.eventIndex >= 0 && h.eventIndex < len(h.events) {
		return m.renderHooksEventDetail(h, width, totalH, rule, styleTitle, styleEventName, styleEventCount, styleSelTitle, styleSelDesc, styleFooterHint)
	}

	withHooks := 0
	for _, ev := range h.events {
		if len(ev.Hooks) > 0 {
			withHooks++
		}
	}

	header := []string{
		rule,
		"  " + styleTitle.Render("Hook events"),
		"  " + styleHints.Render(fmt.Sprintf("%d events · %d with hooks · host shell · fail-open", len(h.events), withHooks)),
		"",
	}
	footer := []string{
		"",
		"  " + styleFooterHint.Render("Enter to open · Esc to go back"),
	}

	bodyBudget := max(2, totalH-len(header)-len(footer))
	total := len(h.events)
	hasScroll := total*2 > bodyBudget
	innerWidth := width - 2
	if hasScroll {
		innerWidth = max(16, width-4)
	}

	listBudget := bodyBudget
	visible := max(1, listBudget/2)
	if hasScroll {
		// Reserve up to 2 lines for "↑ N more" / "↓ N more" indicators.
		visible = max(1, (listBudget-2)/2)
	}
	h.eventOffset = clampHookOffset(h.eventIndex, h.eventOffset, total, visible)
	start := h.eventOffset
	end := min(total, start+visible)

	var body []string
	if start > 0 {
		body = append(body, "    "+styleHints.Render(fmt.Sprintf("↑ %d more", start)))
	}
	for i := start; i < end; i++ {
		ev := h.events[i]
		badge := ""
		if n := len(ev.Hooks); n > 0 {
			word := "hook"
			if n > 1 {
				word = "hooks"
			}
			badge = fmt.Sprintf("  %d %s", n, word)
		}
		name := sanitizeANSI(ev.Name)
		desc := sanitizeANSI(ev.Description)
		if i == h.eventIndex {
			line1 := truncateDisplay("  ❯ "+name+badge, innerWidth)
			line2 := truncateDisplay("    "+desc, innerWidth)
			body = append(body,
				styleSelTitle.Width(innerWidth).Render(line1),
				styleSelDesc.Width(innerWidth).Render(line2),
			)
		} else {
			line1Text := truncateDisplay(name+badge, max(1, innerWidth-4))
			styledName := styleEventName.Render(truncateDisplay(name, max(1, innerWidth-4)))
			if badge != "" && lipgloss.Width(name)+lipgloss.Width(badge) <= innerWidth-4 {
				styledName += styleEventCount.Render(badge)
			} else if badge != "" {
				styledName = styleEventName.Render(line1Text)
			}
			line2 := styleHints.Render(truncateDisplay(desc, max(1, innerWidth-4)))
			body = append(body, "    "+styledName, "    "+line2)
		}
	}
	if end < total {
		body = append(body, "    "+styleHints.Render(fmt.Sprintf("↓ %d more", total-end)))
	}

	for len(body) < bodyBudget {
		body = append(body, "")
	}
	if len(body) > bodyBudget {
		body = body[:bodyBudget]
	}

	if hasScroll {
		body = attachHookScrollbar(body, innerWidth, width, start, end, total)
	}

	rows := make([]string, 0, totalH)
	rows = append(rows, header...)
	rows = append(rows, body...)
	rows = append(rows, footer...)
	return strings.Join(rows, "\n")
}

func (m *Model) renderHooksEventDetail(
	h *hooksBrowserState,
	width, totalH int,
	rule string,
	styleTitle, styleEventName, styleEventCount, styleSelTitle, styleSelDesc, styleFooterHint lipgloss.Style,
) string {
	ev := h.events[h.eventIndex]
	countLabel := "0 hooks"
	if len(ev.Hooks) == 1 {
		countLabel = "1 hook"
	} else if len(ev.Hooks) > 1 {
		countLabel = fmt.Sprintf("%d hooks", len(ev.Hooks))
	}
	header := []string{
		rule,
		"  " + styleTitle.Render(sanitizeANSI(ev.Name)) + styleHints.Render(" · "+countLabel),
		"  " + styleHints.Render(truncateDisplay(sanitizeANSI(ev.Description), max(1, width-4))),
		"",
	}
	hint := "Esc to go back"
	if len(ev.Hooks) > 1 {
		hint = "↑↓ navigate · Esc to go back"
	}
	footer := []string{
		"",
		"  " + styleFooterHint.Render(hint),
	}

	bodyBudget := max(2, totalH-len(header)-len(footer))
	var body []string

	if len(ev.Hooks) == 0 {
		body = []string{
			"  " + styleSystem.Render("No hooks configured for this event."),
			"",
			"  " + styleHints.Render(fmt.Sprintf(`Configure under "hooks.%s" in:`, ev.Name)),
			"    " + styleEventName.Render("~/.ccdp/config.json") + styleHints.Render("   user-wide (active immediately)"),
			"    " + styleEventName.Render(".ccdp/settings.json") + styleHints.Render("   project-scoped (requires /trust)"),
			"",
			"  " + styleHints.Render("Example:"),
			"    " + styleMarkdownCode.Render(fmt.Sprintf(`{"hooks": {"%s": ["./your-hook.sh"]}}`, ev.Name)),
		}
	} else {
		total := len(ev.Hooks)
		hasScroll := total*2 > bodyBudget
		innerWidth := width - 2
		if hasScroll {
			innerWidth = max(16, width-4)
		}
		visible := max(1, bodyBudget/2)
		if hasScroll {
			visible = max(1, (bodyBudget-2)/2)
		}
		h.hookOffset = clampHookOffset(h.hookIndex, h.hookOffset, total, visible)
		start := h.hookOffset
		end := min(total, start+visible)
		if start > 0 {
			body = append(body, "    "+styleHints.Render(fmt.Sprintf("↑ %d more", start)))
		}
		for i := start; i < end; i++ {
			spec := ev.Hooks[i]
			matcher := spec.Matcher
			if matcher == "" {
				matcher = "*"
			}
			source := spec.Source
			if source == "" {
				source = "user"
			}
			timeout := "60s"
			if spec.Timeout > 0 {
				timeout = fmt.Sprintf("%ds", spec.Timeout)
			}
			meta := fmt.Sprintf("matcher: %s · source: %s · timeout: %s", matcher, source, timeout)
			cmdText := sanitizeANSI(spec.Command)
			if i == h.hookIndex {
				body = append(body,
					styleSelTitle.Width(innerWidth).Render(truncateDisplay("  ❯ "+cmdText, innerWidth)),
					styleSelDesc.Width(innerWidth).Render(truncateDisplay("    "+meta, innerWidth)),
				)
			} else {
				body = append(body,
					"    "+styleSystem.Render(truncateDisplay(cmdText, max(1, innerWidth-4))),
					"    "+styleHints.Render(truncateDisplay(meta, max(1, innerWidth-4))),
				)
			}
		}
		if end < total {
			body = append(body, "    "+styleHints.Render(fmt.Sprintf("↓ %d more", total-end)))
		}
		for len(body) < bodyBudget {
			body = append(body, "")
		}
		if len(body) > bodyBudget {
			body = body[:bodyBudget]
		}
		if hasScroll {
			body = attachHookScrollbar(body, innerWidth, width, start, end, total)
		}
	}

	for len(body) < bodyBudget {
		body = append(body, "")
	}
	if len(body) > bodyBudget {
		body = body[:bodyBudget]
	}

	rows := make([]string, 0, totalH)
	rows = append(rows, header...)
	rows = append(rows, body...)
	rows = append(rows, footer...)
	return strings.Join(rows, "\n")
}

func attachHookScrollbar(lines []string, innerWidth, fullWidth, start, end, total int) []string {
	n := len(lines)
	if n < 3 || total <= 0 {
		return lines
	}
	trackRows := n - 2
	thumbSize := max(1, trackRows*(end-start)/total)
	thumbStart := 0
	if maxOff := total - (end - start); maxOff > 0 && trackRows > thumbSize {
		thumbStart = start * (trackRows - thumbSize) / maxOff
	}
	out := make([]string, n)
	for i, line := range lines {
		if lipgloss.Width(line) > fullWidth-2 {
			line = truncateDisplay(line, max(1, fullWidth-2))
		}
		pad := max(1, fullWidth-1-lipgloss.Width(line))
		glyph := "│"
		switch {
		case i == 0:
			glyph = "↑"
		case i == n-1:
			glyph = "↓"
		case i-1 >= thumbStart && i-1 < thumbStart+thumbSize:
			glyph = "┃"
		}
		out[i] = line + strings.Repeat(" ", pad) + styleDivider.Render(glyph)
	}
	return out
}
