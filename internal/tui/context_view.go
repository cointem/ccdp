package tui

import (
	"fmt"
	"strconv"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

func (m *Model) renderContextDetailPopover() string {
	if m == nil {
		return ""
	}
	width := min(60, max(8, m.width-4))
	innerWidth := width - 4

	window := 0
	used := 0
	if m.hasSnapshot {
		window = m.snapshot.Settings.ContextWindow
		used = m.snapshot.ContextUsedTokens
	}
	if used == 0 && m.routing != nil && m.sessionID != m.routing.rootID {
		for _, row := range m.routing.rows {
			if string(row.SessionID) == m.sessionID {
				tokens := row.Run.Usage.InputTokens + row.Run.Usage.OutputTokens
				if tokens > 0 {
					used = tokens
				}
				break
			}
		}
	}
	if window == 0 && m.routing != nil {
		if root, ok := m.routing.views[m.routing.rootID]; ok && root.snapshot.Settings.ContextWindow > 0 {
			window = root.snapshot.Settings.ContextWindow
		}
	}
	if used < 0 {
		used = 0
	}
	pct := 0
	if window > 0 {
		pct = int(float64(used) * 100.0 / float64(window))
	}

	titleText := "Context Window"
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
		titleText = fmt.Sprintf("Context (%s)", truncateDisplay(agentName, 18))
	}

	titleLeft := styleModalTitle.Render(titleText)
	titleRight := styleRunning.Render(fmt.Sprintf("%d%%", pct))
	titleGap := max(1, innerWidth-lipgloss.Width(stripANSI(titleLeft))-lipgloss.Width(stripANSI(titleRight)))
	headerRow := titleLeft + strings.Repeat(" ", titleGap) + titleRight

	tokensText := ""
	if window > 0 {
		tokensText = fmt.Sprintf("%s / %s tokens", formatNumber(used), formatNumber(window))
	} else {
		tokensText = fmt.Sprintf("%s tokens (no limit)", formatNumber(used))
	}
	tokensRow := styleStatus.Render(tokensText)

	toolsCount := 0
	msgCount := 0
	sysTokens := 0
	toolsTokens := 0
	msgTokens := 0
	if m.hasSnapshot {
		toolsCount = len(m.snapshot.Catalog.Tools)
		msgCount = m.snapshot.HistoryLength
		// The runtime splits used tokens into messages / tools / system
		// (system = the whole system message, incl. repo layout and project
		// instructions). The three always sum to ContextUsedTokens.
		sysTokens = m.snapshot.SystemTokens
		toolsTokens = m.snapshot.ToolsTokens
		msgTokens = m.snapshot.MessagesTokens
	}
	// Degenerate fallback when the split is absent: attribute everything to the
	// system prompt so the bar still fills to the reported total.
	if used > 0 && sysTokens+toolsTokens+msgTokens == 0 {
		sysTokens = used
	}

	sysPct := 0
	toolsPct := 0
	msgPct := 0
	if window > 0 && used > 0 {
		sysPct = int(float64(sysTokens) * 100.0 / float64(window))
		toolsPct = int(float64(toolsTokens) * 100.0 / float64(window))
		msgPct = int(float64(msgTokens) * 100.0 / float64(window))
	}

	barWidth := innerWidth
	var progressBar string
	if window > 0 && barWidth > 0 && used > 0 {
		sysW := int(float64(sysTokens) * float64(barWidth) / float64(window))
		toolsW := int(float64(toolsTokens) * float64(barWidth) / float64(window))
		msgW := int(float64(msgTokens) * float64(barWidth) / float64(window))
		if sysTokens > 0 && sysW == 0 {
			sysW = 1
		}
		if toolsTokens > 0 && toolsW == 0 {
			toolsW = 1
		}
		if msgTokens > 0 && msgW == 0 {
			msgW = 1
		}
		totalW := sysW + toolsW + msgW
		if totalW > barWidth {
			msgW = max(0, barWidth-sysW-toolsW)
			totalW = sysW + toolsW + msgW
		}
		emptyW := max(0, barWidth-totalW)
		progressBar = styleToolOK.Render(strings.Repeat("█", sysW)) +
			styleBrand.Render(strings.Repeat("█", toolsW)) +
			styleRunning.Render(strings.Repeat("█", msgW)) +
			styleDivider.Render(strings.Repeat("░", emptyW))
	} else {
		progressBar = styleDivider.Render(strings.Repeat("░", barWidth))
	}

	renderLine := func(bulletStyle lipgloss.Style, label string, valPct int, hasContent bool) string {
		bullet := bulletStyle.Render("• ")
		left := bullet + styleToolOutput.Render(label)
		right := ""
		if valPct <= 0 {
			if hasContent && used > 0 {
				right = styleHints.Render("<1%")
			} else {
				right = styleHints.Render("0%")
			}
		} else {
			right = styleStatus.Render(fmt.Sprintf("%2d%%", valPct))
		}
		gap := max(1, innerWidth-lipgloss.Width(stripANSI(left))-lipgloss.Width(stripANSI(right)))
		return left + strings.Repeat(" ", gap) + right
	}

	sysLine := renderLine(styleToolOK, "System Prompt", sysPct, used > 0)
	toolsLine := renderLine(styleBrand, "System Tools", toolsPct, toolsCount > 0 && used > 0)
	msgLine := renderLine(styleRunning, "Messages", msgPct, msgCount > 0 && used > 0)

	hintRow := styleHints.Render("Esc or click to close")

	body := strings.Join([]string{
		headerRow,
		tokensRow,
		progressBar,
		"",
		sysLine,
		toolsLine,
		msgLine,
		"",
		styleStatus.Render(cacheDetail(m.sessionCache())),
		styleStatus.Render("Current session only; excludes subagents"),
		"",
		hintRow,
	}, "\n")

	return lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(colorBorder).
		Padding(0, 1).
		Width(width).
		MaxWidth(max(1, m.width)).
		Render(body)
}

func formatNumber(n int) string {
	if n < 0 {
		return "0"
	}
	s := strconv.Itoa(n)
	if len(s) <= 3 {
		return s
	}
	var res []byte
	rem := len(s) % 3
	if rem > 0 {
		res = append(res, s[:rem]...)
	}
	for i := rem; i < len(s); i += 3 {
		if len(res) > 0 {
			res = append(res, ',')
		}
		res = append(res, s[i:i+3]...)
	}
	return string(res)
}

func (m *Model) detailAvailableRows() int {
	// Leave room for the stable composer/footer and the card's title/hint.
	base := *m
	base.detail = nil
	chrome := base.composeChrome()
	return max(1, m.height-presentationHeight(chrome.input, m.width)-presentationHeight(chrome.footer, m.width)-m.detailRow)
}

func (m *Model) detailRows() int { return m.detailAvailableRows() }

func (m *Model) moveDetail(delta int) {
	if m.detail == nil {
		return
	}
	for i := range m.items {
		item := &m.items[i]
		id := detailIdentity(item, i)
		if id == m.detail.itemID {
			m.detail.text = m.detailContent(item)
			break
		}
	}
	m.detail.lineViewport = m.detailRows()
	m.detail.lines = presentationRows(m.detail.text, max(1, m.width))
	m.detail.offset = min(m.detail.maxOffset(), max(0, m.detail.offset+delta))
}

func (m *Model) renderDetailPopover() string {
	if m.detail == nil {
		return ""
	}
	m.moveDetail(0)
	r := m.detail
	end := min(len(r.lines), r.offset+r.lineViewport)
	return strings.Join(r.lines[r.offset:end], "\n")
}

func (m *Model) handleDetailKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc", "ctrl+c":
		m.detail = nil
	case "up", "k":
		m.moveDetail(-1)
	case "down", "j":
		m.moveDetail(1)
	case "pgup", "ctrl+u":
		m.moveDetail(-m.detailRows())
	case "pgdown", "ctrl+d":
		m.moveDetail(m.detailRows())
	case "home":
		m.detail.offset = 0
	case "end":
		m.moveDetail(len(m.detail.text) + 1)
	case "ctrl+o":
		m.detail = nil
		return m, m.openTranscriptReader()
	}
	return m, nil
}

func (m *Model) detailContent(item *historyCell) string {
	text := renderThinkingDetails(item, m.width)
	if item.kind == "tool" {
		p := toolPresentationFromItem(item)
		for _, key := range []string{"file_path", "path", "directory"} {
			if path, ok := p.Args[key].(string); ok {
				p.Args[key] = displayToolPath(path, m.workspace)
			}
		}
		p.Expanded = true
		text = renderToolPresentation(p, m.width)
		if item.toolName == "RunCode" {
			for i := range m.items {
				child := &m.items[i]
				if child.parentCallID == item.toolID && child.turnID == item.turnID {
					cp := toolPresentationFromItem(child)
					cp.Expanded = true
					text += "\n\n" + renderToolPresentation(cp, m.width)
				}
			}
		}
	}

	return text
}

// Reasoning has a transcript ID, not a tool call ID. Use that stable identity
// for both click targets and live refresh so different turns cannot alias.
func detailIdentity(item *historyCell, index int) string {
	if item.kind == "thinking" {
		if item.messageID != "" {
			return "thinking:" + item.messageID
		}
		if item.toolID == "" {
			return "thinking:local:" + strconv.Itoa(index)
		}
	}
	return item.toolID
}
