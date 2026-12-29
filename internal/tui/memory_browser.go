package tui

import (
	"fmt"
	"strings"

	"ccdp/internal/protocol"
	tea "github.com/charmbracelet/bubbletea"
)

type memoryUIState struct {
	report             protocol.MemoryReport
	selected           protocol.MemoryEntryView
	lastIndex          int
	pendingDeleteCmd   protocol.CommandID
	pendingDeleteScope string
	pendingDeleteID    string
	pendingDeleteTitle string
}

func (m *Model) memoryState() *memoryUIState {
	if m.memory == nil {
		m.memory = &memoryUIState{}
	}
	return m.memory
}

func (m *Model) openMemoryBrowser(report protocol.MemoryReport) {
	m.openMemoryBrowserAt(report, 0)
}

func (m *Model) openMemoryBrowserAt(report protocol.MemoryReport, selected int) {
	st := m.memoryState()
	st.report = report

	mode := "off"
	if report.Enabled {
		if report.ReadOnly {
			mode = "readonly"
		} else {
			mode = "auto"
		}
	}
	historyLabel := "关"
	if report.History {
		historyLabel = "开"
	}
	projectCount, userCount := 0, 0
	for _, e := range report.Entries {
		if e.Scope == "user" {
			userCount++
		} else {
			projectCount++
		}
	}

	var options []SelectorOption
	if !report.Enabled {
		options = append(options,
			SelectorOption{
				ID:       "empty",
				Disabled: true,
				Label:    "长期记忆当前已关闭",
				Description: "选择下方「开启长期记忆」即可恢复（持久化到 ~/.ccdp/config.json）",
			},
			SelectorOption{ID: "action:enable", Label: "开启长期记忆（auto）", Description: "允许自动读写并在下次启动保持开启"},
		)
	} else {
		if len(report.Entries) == 0 {
			options = append(options, SelectorOption{
				ID:          "empty",
				Disabled:    true,
				Label:       "当前暂无已保存记忆",
				Description: "可直接对话说“记住……”，或使用 /memory save <内容>",
			})
		} else {
			for _, e := range report.Entries {
				scopeLabel := "项目"
				if e.Scope == "user" {
					scopeLabel = "用户"
				}
				meta := fmt.Sprintf("[%s·%s] %s", scopeLabel, e.Kind, sanitizeANSI(e.Title))
				if !e.UpdatedAt.IsZero() {
					meta += "  · " + e.UpdatedAt.UTC().Format("2006-01-02")
				}
				if e.ReadCount > 0 {
					meta += fmt.Sprintf(" · 读取 %d 次", e.ReadCount)
				}
				summary := sanitizeANSI(strings.TrimSpace(e.Summary))
				label := meta
				if summary != "" {
					label += "\n" + summary
				}
				options = append(options, SelectorOption{
					ID:    memoryEntryOptionID(e.Scope, e.ID),
					Label: label,
				})
			}
		}
		if !report.ReadOnly && projectCount > 0 {
			options = append(options,
				SelectorOption{ID: "action:consolidate-dry", Label: "预览语义整理", Description: "不修改文件，先预览合并与清理建议"},
				SelectorOption{ID: "action:consolidate", Label: "执行语义整理", Description: "合并重复、绝对化日期并清理过期项目记忆"},
			)
		}
		options = append(options, SelectorOption{
			ID:          "action:mode",
			Label:       "切换记忆模式",
			Description: fmt.Sprintf("当前：%s（可切为 auto / readonly / off）", mode),
		})
		if !report.ReadOnly {
			nextLabel := "开启后台历史提取与自动整理"
			if report.History {
				nextLabel = "关闭后台历史提取与自动整理"
			}
			options = append(options, SelectorOption{
				ID:          "action:history",
				Label:       nextLabel,
				Description: fmt.Sprintf("当前：%s（同步保存到 ~/.ccdp/config.json）", historyLabel),
			})
		}
	}

	title := fmt.Sprintf("记忆管理 · %s", mode)
	if report.Enabled {
		title = fmt.Sprintf("记忆管理 · %s · 后台整理 %s · 项目 %d / 用户 %d", mode, historyLabel, projectCount, userCount)
	}
	if selected >= len(options) {
		selected = max(0, len(options)-1)
	}
	m.startSelectorAt(title, options, selected, true, selectorAction{Kind: selectorMemory})
}

func memoryEntryOptionID(scope, id string) string {
	return "entry:" + scope + ":" + id
}

func (m *Model) findMemoryEntry(optionID string) (protocol.MemoryEntryView, bool) {
	if m.memory == nil {
		return protocol.MemoryEntryView{}, false
	}
	rest, ok := strings.CutPrefix(optionID, "entry:")
	if !ok {
		return protocol.MemoryEntryView{}, false
	}
	scope, id, ok := strings.Cut(rest, ":")
	if !ok {
		return protocol.MemoryEntryView{}, false
	}
	for _, e := range m.memory.report.Entries {
		if e.Scope == scope && e.ID == id {
			return e, true
		}
	}
	return protocol.MemoryEntryView{}, false
}

func (m *Model) executeMemorySelection(optionID string) tea.Cmd {
	if m.memory == nil {
		return nil
	}
	if entry, ok := m.findMemoryEntry(optionID); ok {
		return m.openMemoryDetail(entry)
	}
	switch optionID {
	case "action:enable":
		return m.submitCommand(protocol.Command{
			Type:          protocol.CommandProjectMemory,
			ProjectMemory: &protocol.ProjectMemoryCommand{Action: "enable"},
		}, "长期记忆已开启")
	case "action:consolidate-dry":
		return m.submitCommand(protocol.Command{
			Type:          protocol.CommandProjectMemory,
			ProjectMemory: &protocol.ProjectMemoryCommand{Action: "consolidate", DryRun: true},
		}, "正在预览语义整理…")
	case "action:consolidate":
		return m.submitCommand(protocol.Command{
			Type:          protocol.CommandProjectMemory,
			ProjectMemory: &protocol.ProjectMemoryCommand{Action: "consolidate"},
		}, "正在执行语义整理…")
	case "action:mode":
		return m.openMemoryModePicker()
	case "action:history":
		action, purpose := "history-on", "已开启后台历史提取与自动整理"
		if m.memory.report.History {
			action, purpose = "history-off", "已关闭后台历史提取与自动整理"
		}
		return m.submitCommand(protocol.Command{
			Type:          protocol.CommandProjectMemory,
			ProjectMemory: &protocol.ProjectMemoryCommand{Action: action},
		}, purpose)
	}
	return nil
}

func (m *Model) openMemoryDetail(entry protocol.MemoryEntryView) tea.Cmd {
	st := m.memoryState()
	st.selected = entry
	if idx := m.findMemoryEntryIndex(entry.Scope, entry.ID); idx >= 0 {
		st.lastIndex = idx
	}
	scopeLabel := "项目"
	if entry.Scope == "user" {
		scopeLabel = "用户"
	}
	options := []SelectorOption{
		{ID: "view", Label: "查看完整正文", Description: "在阅读器中查看全文、路径和来源（Esc 返回）"},
	}
	if !st.report.ReadOnly {
		options = append(options, SelectorOption{
			ID:          "delete",
			Label:       "删除（忘记）这条记忆",
			Description: "清除正文并记录墓碑，防止后台提取复活",
		})
	}
	options = append(options, SelectorOption{ID: "back", Label: "← 返回记忆列表"})

	date := ""
	if !entry.UpdatedAt.IsZero() {
		date = " · " + entry.UpdatedAt.UTC().Format("2006-01-02")
	}
	title := fmt.Sprintf("%s · %s·%s%s", truncateDisplay(sanitizeANSI(entry.Title), 32), scopeLabel, entry.Kind, date)
	return m.startSelectorAt(title, options, 0, true, selectorAction{Kind: selectorMemoryDetail})
}

func (m *Model) executeMemoryDetail(optionID string) tea.Cmd {
	if m.memory == nil {
		return nil
	}
	entry := m.memory.selected
	switch optionID {
	case "view":
		return m.openMemoryReader(entry)
	case "delete":
		return m.openMemoryDeleteConfirm(entry)
	case "back":
		m.openMemoryBrowserAt(m.memory.report, m.memory.lastIndex)
		return nil
	}
	return nil
}

func (m *Model) openMemoryDeleteConfirm(entry protocol.MemoryEntryView) tea.Cmd {
	st := m.memoryState()
	st.selected = entry
	if idx := m.findMemoryEntryIndex(entry.Scope, entry.ID); idx >= 0 {
		st.lastIndex = idx
	}
	options := []SelectorOption{
		{ID: "confirm", Label: "确认删除", Description: fmt.Sprintf("%s:%s（清除正文并防复活）", entry.Scope, entry.ID)},
		{ID: "cancel", Label: "取消并返回列表"},
	}
	title := "确认忘记「" + truncateDisplay(sanitizeANSI(entry.Title), 32) + "」？"
	return m.startSelectorAt(title, options, 0, true, selectorAction{Kind: selectorMemoryDelete})
}

func (m *Model) findMemoryEntryIndex(scope, id string) int {
	if m.memory == nil {
		return -1
	}
	for i, e := range m.memory.report.Entries {
		if e.Scope == scope && e.ID == id {
			return i
		}
	}
	return -1
}

func (m *Model) executeMemoryDelete(optionID string) tea.Cmd {
	if m.memory == nil {
		return nil
	}
	if optionID != "confirm" {
		m.openMemoryBrowserAt(m.memory.report, m.memory.lastIndex)
		return nil
	}
	entry := m.memory.selected
	st := m.memoryState()
	if idx := m.findMemoryEntryIndex(entry.Scope, entry.ID); idx >= 0 {
		st.lastIndex = idx
	}
	cmdID := nextUICommandID()
	st.pendingDeleteCmd = cmdID
	st.pendingDeleteScope = entry.Scope
	st.pendingDeleteID = entry.ID
	st.pendingDeleteTitle = entry.Title
	cmd := m.submitCommand(protocol.Command{
		ID:   cmdID,
		Type: protocol.CommandProjectMemory,
		ProjectMemory: &protocol.ProjectMemoryCommand{
			Action: "delete",
			Scope:  entry.Scope,
			ID:     entry.ID,
		},
	}, fmt.Sprintf("正在删除记忆 %s:%s", entry.Scope, entry.ID))
	if cmd == nil {
		st.pendingDeleteCmd = ""
	}
	return cmd
}

func (m *Model) handleMemoryDeleteResult(cmdID protocol.CommandID, isErr bool, output string) bool {
	if m.memory == nil || m.memory.pendingDeleteCmd == "" || m.memory.pendingDeleteCmd != cmdID {
		return false
	}
	st := m.memory
	scope, id, title, idx := st.pendingDeleteScope, st.pendingDeleteID, st.pendingDeleteTitle, st.lastIndex
	st.pendingDeleteCmd = ""
	st.pendingDeleteScope = ""
	st.pendingDeleteID = ""
	st.pendingDeleteTitle = ""
	delete(m.operationReports, cmdID)
	if isErr {
		m.openMemoryBrowserAt(st.report, idx)
		if msg := strings.TrimSpace(output); msg != "" {
			m.modalErr = msg
		} else {
			m.modalErr = "删除记忆失败"
		}
		return true
	}
	filtered := make([]protocol.MemoryEntryView, 0, len(st.report.Entries))
	for _, e := range st.report.Entries {
		if e.Scope == scope && e.ID == id {
			continue
		}
		filtered = append(filtered, e)
	}
	st.report.Entries = filtered
	if idx >= len(filtered) && len(filtered) > 0 {
		idx = len(filtered) - 1
	} else if len(filtered) == 0 {
		idx = 0
	}
	st.lastIndex = idx
	m.openMemoryBrowserAt(st.report, idx)
	m.addNotice(Notice{Severity: NoticeInfo, Text: "已忘记「" + truncateDisplay(sanitizeANSI(title), 28) + "」", Sticky: false})
	return true
}

func (m *Model) clearMemoryDeletePending(cmdID protocol.CommandID, errText string) {
	if m.memory == nil || m.memory.pendingDeleteCmd == "" || m.memory.pendingDeleteCmd != cmdID {
		return
	}
	m.handleMemoryDeleteResult(cmdID, true, errText)
}

func (m *Model) openMemoryModePicker() tea.Cmd {
	if m.memory == nil {
		return nil
	}
	report := m.memory.report
	options := []SelectorOption{
		{ID: "enable", Label: "auto", Description: "自动读写长期记忆（默认）", Current: report.Enabled && !report.ReadOnly},
		{ID: "readonly", Label: "readonly", Description: "仅读取，不自动写入", Current: report.Enabled && report.ReadOnly},
		{ID: "disable", Label: "off", Description: "关闭长期记忆", Current: !report.Enabled},
		{ID: "back", Label: "← 返回记忆列表"},
	}
	return m.startSelectorAt("选择记忆模式（同步保存到 config.json）", options, 0, true, selectorAction{Kind: selectorMemoryMode})
}

func (m *Model) executeMemoryMode(optionID string) tea.Cmd {
	if m.memory == nil {
		return nil
	}
	if optionID == "back" {
		m.openMemoryBrowser(m.memory.report)
		return nil
	}
	return m.submitCommand(protocol.Command{
		Type:          protocol.CommandProjectMemory,
		ProjectMemory: &protocol.ProjectMemoryCommand{Action: optionID},
	}, "记忆模式 → "+optionID)
}

func (m *Model) openMemoryReader(entry protocol.MemoryEntryView) tea.Cmd {
	text := formatMemoryEntryText(entry)
	m.mouseReleasePending = false
	m.readerSeq++
	m.readerRequest = m.readerSeq
	title := fmt.Sprintf("Memory · %s (%s:%s)", sanitizeANSI(entry.Title), entry.Scope, entry.ID)
	m.reader = &readerState{
		workspace:    m.workspace,
		kind:         readerOutput,
		title:        title,
		sessionID:    protocol.SessionID(m.sessionID),
		text:         text,
		rawText:      text,
		total:        int64(len(text)),
		request:      m.readerRequest,
		returnOffset: m.viewport.YOffset,
		returnFollow: m.followOutput,
		onClose: func(m *Model) {
			if m.memory != nil {
				m.openMemoryDetail(entry)
			}
		},
	}
	return m.enterReaderScreen()
}

func formatMemoryEntryText(entry protocol.MemoryEntryView) string {
	var out strings.Builder
	scopeLabel := "project"
	if entry.Scope == "user" {
		scopeLabel = "user"
	}
	fmt.Fprintf(&out, "%s (%s:%s, %s)\n", entry.Title, scopeLabel, entry.ID, entry.Kind)
	if entry.Path != "" {
		fmt.Fprintf(&out, "Path: %s\n", entry.Path)
	}
	if !entry.UpdatedAt.IsZero() {
		fmt.Fprintf(&out, "Updated: %s", entry.UpdatedAt.UTC().Format("2006-01-02 15:04:05Z"))
		if entry.ReadCount > 0 {
			fmt.Fprintf(&out, " · Reads: %d", entry.ReadCount)
		}
		out.WriteString("\n")
	}
	sources := strings.TrimSpace(strings.Join([]string{entry.SourceSession, entry.SourceTurn, entry.SourceCommand}, " "))
	if sources != "" {
		fmt.Fprintf(&out, "Source: %s\n", sources)
	}
	out.WriteString("\n")
	out.WriteString(strings.TrimSpace(entry.Body))
	return out.String()
}
