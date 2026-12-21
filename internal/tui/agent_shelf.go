package tui

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"ccdp/internal/protocol"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

const agentShelfGrace = 30 * time.Second

type agentShelfState struct {
	run       protocol.RunID
	deadline  time.Time
	dismissed bool
}

// Shelf visibility is frontend state. Hiding a row never deletes the session,
// cancels work, or acknowledges a result on behalf of the main agent.
func (m *Model) syncAgentShelf() {
	if m.routing == nil {
		return
	}
	if m.routing.agentShelf == nil {
		m.routing.agentShelf = make(map[protocol.SessionID]agentShelfState)
	}
	present := make(map[protocol.SessionID]bool, len(m.routing.rows))
	for _, row := range m.routing.rows {
		present[row.SessionID] = true
		s, exists := m.routing.agentShelf[row.SessionID]
		if !exists || s.run != row.Run.ID {
			s = agentShelfState{run: row.Run.ID}
		}
		if row.Run.Active() {
			s.deadline, s.dismissed = time.Time{}, false
		} else if s.deadline.IsZero() && string(row.SessionID) != m.sessionID && !s.dismissed {
			s.deadline = row.Run.FinishedAt.Add(agentShelfGrace)
			if row.Run.FinishedAt.IsZero() {
				s.deadline = now().Add(agentShelfGrace)
			}
		}
		m.routing.agentShelf[row.SessionID] = s
	}
	for id := range m.routing.agentShelf {
		if !present[id] {
			delete(m.routing.agentShelf, id)
		}
	}
}

func (m *Model) retainAgentShelf(id string) {
	if m.routing == nil {
		return
	}
	m.syncAgentShelf()
	if s, ok := m.routing.agentShelf[protocol.SessionID(id)]; ok {
		s.deadline, s.dismissed = time.Time{}, false
		m.routing.agentShelf[protocol.SessionID(id)] = s
	}
}

func (m *Model) releaseAgentShelf(id string) {
	if m.routing == nil {
		return
	}
	if s, ok := m.routing.agentShelf[protocol.SessionID(id)]; ok && !s.dismissed {
		s.deadline = now().Add(agentShelfGrace)
		m.routing.agentShelf[protocol.SessionID(id)] = s
	}
}

type agentShelfLine struct {
	text, target string
	canDismiss   bool
}

func (m *Model) agentShelfLines() []agentShelfLine {
	if m.routing == nil || m.width < 12 || m.height < 12 {
		return nil
	}
	var rows []protocol.ChildSession
	for _, row := range m.agentSpawnOrder() {
		// Internal guardians remain in the full directory, not the task shelf.
		if row.Purpose == "guardian" {
			continue
		}
		s, ok := m.routing.agentShelf[row.SessionID]
		viewed := string(row.SessionID) == m.sessionID
		visible := row.Run.Active() || viewed || (!s.dismissed && row.Run.SaveError != "")
		if !visible && !s.dismissed {
			deadline := s.deadline
			if !ok {
				deadline = row.Run.FinishedAt.Add(agentShelfGrace)
			}
			visible = !deadline.IsZero() && now().Before(deadline)
		}
		if visible {
			rows = append(rows, row)
		}
	}
	if len(rows) == 0 {
		return nil
	}
	// Keep the viewed row and actionable work reachable even with many agents.
	rank := func(r protocol.ChildSession) int {
		if string(r.SessionID) == m.sessionID {
			return 0
		}
		if childNeedsAttention(r) {
			return 1
		}
		if r.Run.Active() {
			return 2
		}
		return 3
	}
	sort.SliceStable(rows, func(i, j int) bool { return rank(rows[i]) < rank(rows[j]) })
	limit := min(3, max(1, m.height/6-1))
	main := "○ main · 点击切换 · Ctrl+A 全部"
	if m.sessionID == m.routing.rootID {
		main = "● main · 点击切换 · Ctrl+A 全部"
	}
	lines := []agentShelfLine{{text: main, target: m.routing.rootID}}
	for _, row := range rows[:min(limit, len(rows))] {
		status := map[string]string{"queued": "排队中", "starting": "准备中", "running": "运行中", "waiting_approval": "等待确认", "waiting_question": "等待回答", "settling": "正在保存", "partial": "部分完成", "succeeded": "运行结束", "failed": "失败", "cancelled": "已取消", "interrupted": "已中断"}[row.Run.Status]
		if status == "" {
			status = row.Run.Status
		}
		mark := "○"
		if row.Run.Active() || string(row.SessionID) == m.sessionID {
			mark = "●"
		}
		elapsed := ""
		if !row.Run.StartedAt.IsZero() {
			end := row.Run.FinishedAt
			if row.Run.Active() && end.IsZero() {
				end = now()
			}
			if !end.IsZero() {
				elapsed = " · " + formatElapsed(max(time.Duration(0), end.Sub(row.Run.StartedAt)))
			}
		}
		lines = append(lines, agentShelfLine{text: fmt.Sprintf("%s %s%s · %s", mark, status, elapsed, strings.Join(strings.Fields(childDisplayName(row)), " ")), target: string(row.SessionID), canDismiss: !row.Run.Active()})
	}
	if len(rows) > limit {
		lines = append(lines, agentShelfLine{text: fmt.Sprintf("… 另有 %d 个 · 点击查看全部", len(rows)-limit), target: ""})
	}
	return lines
}

func (m *Model) renderAgentShelf() string {
	var rendered []string
	for _, line := range m.agentShelfLines() {
		width := m.width - 2
		if line.canDismiss {
			width -= 4
		}
		text := truncateDisplay(displayLabel(line.text), width)
		if line.canDismiss {
			text += strings.Repeat(" ", max(0, width-lipgloss.Width(text))) + " [×]"
		}
		if line.target == m.sessionID {
			text = lipgloss.NewStyle().Bold(true).Render(text)
		} else {
			text = styleHints.Render(text)
		}
		rendered = append(rendered, " "+text)
	}
	return strings.Join(rendered, "\n")
}

func (m *Model) clickAgentShelf(x, y int) (bool, tea.Cmd) {
	lines := m.agentShelfLines()
	i := y - (m.height - len(lines))
	if i < 0 || i >= len(lines) || x < 1 || x >= m.width {
		return false, nil
	}
	line := lines[i]
	if line.canDismiss && x >= m.width-5 {
		s := m.routing.agentShelf[protocol.SessionID(line.target)]
		s.dismissed = true
		m.routing.agentShelf[protocol.SessionID(line.target)] = s
		if line.target == m.sessionID {
			return true, m.openAgentView(m.routing.rootID)
		}
		m.syncViewportHeight()
		return true, nil
	}
	if line.target == "" {
		return true, m.agentPicker()
	}
	return true, m.openAgentView(line.target)
}

type agentHistoryMsg struct {
	sessionID  string
	page       protocol.TranscriptPage
	err        error
	request    uint64
	generation uint64
}
type agentOutputMsg struct {
	sessionID, itemID string
	offset            int64
	page              protocol.OutputPage
	err               error
	request           uint64
	generation        uint64
}

func (m *Model) loadAgentHistory(before uint64) tea.Cmd {
	if m.routing == nil {
		return nil
	}
	id, directory, generation := m.sessionID, m.routing.directory, m.attachmentGeneration
	m.readerSeq++
	request := m.readerSeq
	m.readerRequest = request
	if m.reader != nil {
		m.reader.loading = true
		m.reader.request = request
	}
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		cursor := before
		for {
			page, err := directory.ReadTranscript(ctx, protocol.SessionID(id), cursor, 64)
			page.Items = protocol.ChatItems(page.Items)
			if err != nil || len(page.Items) != 0 || !page.More || page.Before == 0 || (cursor != 0 && page.Before >= cursor) {
				return agentHistoryMsg{sessionID: id, page: page, err: err, request: request, generation: generation}
			}
			cursor = page.Before
		}
	}
}
func (m *Model) loadAgentOutput(id string, offset int64) tea.Cmd {
	m.readerSeq++
	m.readerRequest = m.readerSeq
	return m.loadAgentOutputWithRequest(id, offset, m.readerRequest)
}
func (m *Model) loadAgentOutputWithRequest(id string, offset int64, request uint64) tea.Cmd {
	if m.routing == nil {
		return nil
	}
	sid, directory, generation := m.sessionID, m.routing.directory, m.attachmentGeneration
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		page, err := directory.ReadOutput(ctx, protocol.SessionID(sid), id, offset, readerPageSize)
		return agentOutputMsg{sessionID: sid, itemID: id, offset: offset, page: page, err: err, request: request, generation: generation}
	}
}
func (m *Model) applyAgentHistory(msg agentHistoryMsg) bool {
	if msg.generation != m.attachmentGeneration || msg.sessionID != m.sessionID || msg.request != 0 && msg.request != m.readerRequest {
		return false
	}
	if msg.err != nil {
		m.pushStatus("history: " + msg.err.Error())
		if m.reader != nil {
			m.reader.loading = false
			m.reader.errText = "history: " + msg.err.Error()
		}
		return false
	}
	entries := readerEntriesFromTranscript(msg.page.Items)
	if len(entries) == 0 {
		m.pushStatus("no saved history")
		if m.reader != nil {
			m.reader.loading = false
			m.reader.historyMore = false
		}
		return false
	}
	previous := m.reader
	r := &readerState{workspace: m.workspace, kind: readerTranscript, title: "Saved history", sessionID: protocol.SessionID(msg.sessionID), entries: entries, index: len(entries) - 1, request: msg.request, returnOffset: m.viewport.YOffset, returnFollow: m.followOutput, historyBefore: msg.page.Before, historyMore: msg.page.More}
	if previous != nil {
		r.screenEntered = previous.screenEntered
		r.returnOffset = previous.returnOffset
		r.returnFollow = previous.returnFollow
		// Retain only one newer page as a return target; history paging remains bounded.
		previous.returnReader = nil
		r.returnReader = previous
	}
	m.reader = r
	return true
}
func (m *Model) applyAgentOutput(msg agentOutputMsg) bool {
	if msg.generation != m.attachmentGeneration || msg.sessionID != m.sessionID || msg.request != 0 && msg.request != m.readerRequest {
		return false
	}
	if msg.err != nil {
		m.pushStatus("output: " + msg.err.Error())
		if m.reader != nil {
			m.reader.loading = false
			m.reader.errText = "output: " + msg.err.Error()
		}
		return false
	}
	r := m.reader
	if r != nil && r.kind == readerOutput && r.itemID == msg.itemID && r.request == msg.request {
		if msg.offset > r.pageOffset {
			r.previousOffsets = append(r.previousOffsets, r.pageOffset)
		} else if n := len(r.previousOffsets); n > 0 && msg.offset == r.previousOffsets[n-1] {
			r.previousOffsets = r.previousOffsets[:n-1]
		}
		r.text, r.rawText = msg.page.Text, msg.page.Text
		r.pageOffset = msg.offset
		r.next = msg.page.Next
		r.total = msg.page.Total
		r.more = msg.page.More
		r.loading = false
		r.errText = ""
		r.offset = 0
		r.cacheWidth = 0
		r.matches = nil
		r.locations = nil
		r.rebuildLines(max(1, r.width))
		if r.search != "" {
			r.matches = r.findMatches()
			r.selectMatch(0)
		}
		return false
	}
	m.setOutputReader(msg)
	return true
}
