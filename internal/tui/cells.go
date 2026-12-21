package tui

import (
	"fmt"
	"path/filepath"
	"strings"

	"ccdp/internal/protocol"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

// historyCell is one rendered entry in the conversation viewport.
type historyCell struct {
	revision     uint64
	kind         string // user | command | assistant | system | welcome | tool | status | error | thinking
	text         string
	textOffset   int // byte offset of text in the original message
	toolID       string
	parentCallID string
	childIndex   int
	status       string // running | success | error | denied
	// messageID is set for confirmed history entries. Local report entries use
	// reportAnchor/reportIndex to retain their position when a later snapshot
	// rebuilds the confirmed transcript.
	messageID string
	turnID    protocol.TurnID // associates transient errors with their durable turn outcome
	// reportID is a process-local stable identity for a local command/report.
	// It is separate from runtime message IDs so a report cannot collide with a
	// server-owned transcript message.
	reportID     string
	reportAnchor string
	reportIndex  int

	toolName      string
	toolArgs      map[string]any
	toolArgsRaw   string
	toolTruncated bool
	process       *protocol.ProcessState
	processMerged bool

	// agent carries the child session spawned by a SpawnAgent tool call,
	// resolved by ParentCallID == toolID from the routing directory. It is
	// attached at compose time so both the managed live tail and the
	// native-scrollback flush render the same compact agent marker instead of
	// dumping the child's final answer as ordinary tool output.
	agent *protocol.ChildSession

	// Display cache compares source content, including equal-length corrections.
	sanitized       string
	sanitizedSource string
}

func (c *historyCell) cleanText() string {
	if c.sanitizedSource != c.text {
		c.sanitized = sanitizeANSI(c.text)
		c.sanitizedSource = c.text
	}
	if c.textOffset > 0 {
		return fmt.Sprintf("[已省略前 %d 字节；显示最新内容]\n", c.textOffset) + c.sanitized
	}
	return c.sanitized
}

// CellStore owns ordered protocol source and local reports. Views and terminal
// history consume projections of these cells; neither is a source of truth.
type CellStore struct {
	positions      map[string]cellPosition
	items          []historyCell
	confirmedItems []historyCell
	reports        []historyCell
	sequence       uint64
	versions       map[string]cellSourceVersion
}
type cellSourceVersion struct {
	kind, text, status, name, args string
	process                        uint64
	processMerged                  bool
	truncated                      bool
	textOffset                     int
	revision                       uint64
}

type cellPosition struct{ confirmed, display int }

func (s *CellStore) reconcileVersions() {
	next := make(map[string]cellSourceVersion, len(s.items))
	for i := range s.items {
		cell := &s.items[i]
		key := itemIdentity(*cell, i)
		source := cellSourceVersion{kind: cell.kind, text: cell.text, status: cell.status,
			name: cell.toolName, args: cell.toolArgsRaw, truncated: cell.toolTruncated, textOffset: cell.textOffset, process: processVersion(*cell), processMerged: cell.processMerged}
		old := s.versions[key]
		source.revision = old.revision
		if source != old || source.revision == 0 {
			s.sequence++
			source.revision = s.sequence
		}
		cell.revision = source.revision
		next[key] = source
	}
	s.versions = next
}
func (m *CellStore) compose() {
	// Reports are anchored at insertion time to the nearest confirmed message
	// (or to its ordinal when an event has no durable message id). Merge them
	// around the confirmed layer so a resync cannot move a /config result or an
	// error behind all later turns.
	buckets := make(map[int][]historyCell)
	for _, report := range m.reports {
		position := report.reportIndex
		if position < 0 {
			position = 0
		}
		if report.reportAnchor != "" {
			position = len(m.confirmedItems)
			for i, item := range m.confirmedItems {
				if item.messageID == report.reportAnchor {
					position = i + 1
					break
				}
			}
		}
		if position > len(m.confirmedItems) {
			position = len(m.confirmedItems)
		}
		buckets[position] = append(buckets[position], report)
	}
	m.items = make([]historyCell, 0, len(m.confirmedItems)+len(m.reports))
	for i := 0; i <= len(m.confirmedItems); i++ {
		m.items = append(m.items, buckets[i]...)
		if i < len(m.confirmedItems) {
			m.items = append(m.items, m.confirmedItems[i])
		}
	}
	m.positions = make(map[string]cellPosition, len(m.confirmedItems))
	for i, cell := range m.confirmedItems {
		if cell.messageID != "" {
			m.positions[cell.messageID] = cellPosition{confirmed: i, display: -1}
		}
	}
	for i, cell := range m.items {
		if pos, ok := m.positions[cell.messageID]; ok {
			pos.display = i
			m.positions[cell.messageID] = pos
		}
	}
	for i := range m.items {
		cell := &m.items[i]
		if cell.toolName == "Process" && cell.process != nil {
			_, cell.processMerged = m.positions[cell.process.Origin]
		}
	}
	m.reconcileVersions()
}

// replace updates one stable cell without rebuilding the complete transcript.
// Snapshot/reorder operations still go through compose.
func (s *CellStore) replace(cell historyCell) bool {
	pos, ok := s.positions[cell.messageID]
	if !ok || pos.display < 0 || pos.confirmed >= len(s.confirmedItems) || pos.display >= len(s.items) {
		return false
	}
	if s.confirmedItems[pos.confirmed].messageID != cell.messageID || s.items[pos.display].messageID != cell.messageID {
		return false
	}
	if cell.toolName == "Process" && cell.process != nil {
		_, cell.processMerged = s.positions[cell.process.Origin]
	}
	source := cellSourceVersion{kind: cell.kind, text: cell.text, status: cell.status, name: cell.toolName, args: cell.toolArgsRaw, truncated: cell.toolTruncated, textOffset: cell.textOffset, process: processVersion(cell), processMerged: cell.processMerged}
	key := itemIdentity(cell, pos.display)
	old := s.versions[key]
	source.revision = old.revision
	if source != old || source.revision == 0 {
		s.sequence++
		source.revision = s.sequence
	}
	cell.revision = source.revision
	s.versions[key] = source
	s.confirmedItems[pos.confirmed] = cell
	s.items[pos.display] = cell
	return true
}

func processVersion(cell historyCell) uint64 {
	if cell.process == nil {
		return 0
	}
	return cell.process.Revision
}

// Explicit wrapping preserves the gutter and background when the terminal is narrow.
func renderUserCell(text string, width int) string {
	width = max(1, width)
	lines := wrapDisplay(strings.TrimRight(text, "\n"), max(1, width-3))
	rows := []string{""}
	for i, line := range lines {
		prefix := "  "
		if i == 0 {
			prefix = "› "
		}
		rows = append(rows, prefix+line)
	}
	rows = append(rows, "")
	return lipgloss.NewStyle().Background(colorInputBackground).Foreground(colorText).Width(width).MaxWidth(width).Render(strings.Join(rows, "\n"))
}

func renderAssistantCell(text string, width int, workspace ...string) string {
	body := renderMarkdown(text, max(1, width-2), workspace...)
	if strings.TrimSpace(body) == "" {
		return ""
	}
	lines := wrapDisplay(body, max(1, width-2))
	for i, line := range lines {
		prefix := "  "
		if i == 0 {
			prefix = styleStatus.Render("• ")
		}
		lines[i] = prefix + line
	}
	return strings.Join(lines, "\n")
}

func displayToolPath(path, workspace string) string {
	if path == "" || workspace == "" || !filepath.IsAbs(path) {
		return path
	}
	rel, err := filepath.Rel(workspace, path)
	if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return rel
	}
	return path
}

func explorationComplete(p toolPresentation) bool {
	if !isReadOnlyTool(p.Name) {
		return false
	}
	switch strings.ToLower(p.Status) {
	case "success", "done", "completed", "complete":
		return true
	}
	return false
}

func renderExplorationCell(p toolPresentation, width int) string {
	action := "Read"
	switch strings.ToLower(p.Name) {
	case "ls", "list", "listdir":
		action = "List"
	case "glob", "grep", "search", "find":
		action = "Search"
	}
	detail := toolArgumentSummary(p.Name, p.Args, p.Arguments)
	rows := []string{}
	if !p.ContinuesExploration {
		rows = append(rows, styleStatus.Render("• ")+styleAssistant.Bold(true).Render("Explored"))
	}
	for i, line := range wrapDisplay(action+" "+detail, max(1, width-4)) {
		prefix := "    "
		if i == 0 {
			prefix = "  └ "
		}
		rows = append(rows, styleStatus.Render(prefix)+styleToolOutput.Render(line))
	}
	return strings.Join(rows, "\n")
}

// Keep both the start and the outcome of command output, with an exact local
// omitted count. Upstream truncation is advertised separately.
func commandOutputPreview(output string, limit int, width int, truncated bool) []string {
	lines := strings.Split(strings.TrimRight(output, "\n"), "\n")
	if output == "" {
		lines = []string{"(no output)"}
	}
	selected := lines
	if len(lines) > limit {
		head := (limit + 1) / 2
		tail := limit / 2
		selected = append(append(append([]string{}, lines[:head]...), fmt.Sprintf("… +%d lines · /transcript", len(lines)-limit)), lines[len(lines)-tail:]...)
	}
	rows := []string{}
	for i, line := range selected {
		prefix := "    "
		if i == 0 {
			prefix = "  └ "
		}
		rows = append(rows, styleStatus.Render(prefix)+styleToolOutput.Render(ansi.Truncate(line, max(1, width-4), "…")))
	}
	if truncated {
		rows = append(rows, styleHints.Render("    … full output · /transcript"))
	}
	return rows
}

// Only confirmed writes get a preview. Edit arguments are replacement fragments,
// so omit absolute line numbers rather than claiming they start at file line 1.
func renderFileChangePreview(p toolPresentation, width int) string {
	if toolStatusIsFailure(strings.ToLower(p.Status)) || !toolStatusComplete(p.Status) || isUnifiedDiff(p.Output) {
		return ""
	}
	var lines []diffLine
	switch strings.ToLower(p.Name) {
	case "write":
		content, ok := p.Args["content"].(string)
		if !ok || content == "" {
			return ""
		}
		for i, line := range strings.Split(strings.TrimSuffix(content, "\n"), "\n") {
			lines = append(lines, diffLine{kind: diffContext, newNo: i + 1, text: " " + sanitizeANSI(line)})
		}
	case "edit":
		if edits, ok := p.Args["edits"].([]any); ok {
			for _, raw := range edits {
				if edit, ok := raw.(map[string]any); ok {
					for _, pair := range []struct {
						key    string
						kind   diffLineKind
						prefix string
					}{{"old_text", diffDeletion, "-"}, {"new_text", diffAddition, "+"}} {
						text, _ := edit[pair.key].(string)
						if text != "" {
							for _, line := range strings.Split(strings.TrimSuffix(text, "\n"), "\n") {
								lines = append(lines, diffLine{kind: pair.kind, text: pair.prefix + sanitizeANSI(line)})
							}
						}
					}
				}
			}
			break
		}
		old, ok := p.Args["old_string"].(string)
		if !ok {
			return ""
		}
		updated, ok := p.Args["new_string"].(string)
		if !ok {
			return ""
		}
		for _, part := range []struct {
			text   string
			kind   diffLineKind
			prefix string
		}{{old, diffDeletion, "-"}, {updated, diffAddition, "+"}} {
			if part.text == "" {
				continue
			}
			for _, line := range strings.Split(strings.TrimSuffix(part.text, "\n"), "\n") {
				lines = append(lines, diffLine{kind: part.kind, text: part.prefix + sanitizeANSI(line)})
			}
		}
	default:
		return ""
	}
	label := "file contents"
	if strings.EqualFold(p.Name, "Edit") {
		label = "replacement preview"
	}
	rows := []string{styleHints.Render("  " + label)}
	selected := lines
	if len(lines) > 8 {
		selected = append(append(append([]diffLine{}, lines[:4]...),
			diffLine{kind: diffHunk, text: fmt.Sprintf("    … +%d lines · /transcript", len(lines)-8)}),
			lines[len(lines)-4:]...)
	}
	for _, line := range selected {
		if strings.EqualFold(p.Name, "Write") && line.kind == diffContext {
			rows = append(rows, styleAssistant.Render(ansi.Truncate(fmt.Sprintf("  %4d  %s", line.newNo, strings.TrimPrefix(line.text, " ")), max(1, width), "…")))
		} else {
			rows = append(rows, renderDiffLine(line, width))
		}
	}

	return strings.Join(rows, "\n")
}
func toolStatusComplete(status string) bool {
	switch strings.ToLower(status) {
	case "success", "done", "completed", "complete":
		return true
	}
	return false
}

func renderCollaborationCell(text string) string {
	message, ok := protocol.DecodeCollaboration(text)
	if !ok || message.Kind != "final_result" {
		return ""
	}
	name := displayLabel(message.Name)
	if name == "" {
		name = shortID(displayLabel(string(message.AgentID)))
	}
	_, _, label := agentMarkerStatus(message.Outcome)
	if label == "Done" {
		label = "已完成"
	}
	return styleStatus.Render(fmt.Sprintf("· %s：%s · 结果已交付", name, label))
}
