package tui

import (
	"fmt"
	"strconv"
	"strings"

	"ccdp/internal/protocol"
	tea "github.com/charmbracelet/bubbletea"
)

type forkUIState struct {
	pendingQueryCmd protocol.CommandID
	entries         []protocol.RewindEntry
}

func (m *Model) forkState() *forkUIState {
	if m.fork == nil {
		m.fork = &forkUIState{}
	}
	return m.fork
}

func (m *Model) startForkPicker() tea.Cmd {
	cmdID := nextUICommandID()
	st := m.forkState()
	st.pendingQueryCmd = cmdID
	cmd := m.runQueryWithID(cmdID, protocol.QueryRewind, "正在加载可分支的历史位置…")
	if cmd == nil {
		st.pendingQueryCmd = ""
	}
	return cmd
}

func (m *Model) consumeForkQuery(cmdID protocol.CommandID) bool {
	if m.fork == nil || m.fork.pendingQueryCmd == "" || m.fork.pendingQueryCmd != cmdID {
		return false
	}
	m.fork.pendingQueryCmd = ""
	return true
}

func (m *Model) openForkPicker(report protocol.RewindReport) {
	st := m.forkState()
	turns := make([]protocol.RewindEntry, 0, len(report.Entries))
	for _, e := range report.Entries {
		if e.Kind == "turn" && e.MessageIndex >= 0 {
			turns = append(turns, e)
		}
	}
	st.entries = turns
	nowTime := now()
	options := make([]SelectorOption, 0, len(turns)+1)
	options = append(options, SelectorOption{
		ID:          "full",
		Label:       "从当前完整历史分支",
		Description: "保留当前全部对话并创建新会话（默认）",
	})
	for i, e := range turns {
		options = append(options, SelectorOption{
			ID:    strconv.Itoa(i),
			Label: rewindEntryTag(e, nowTime) + "  " + rewindHeadline(e) + "\n" + forkSecondary(e),
		})
	}
	title := "分支新会话"
	if len(turns) > 0 {
		title = fmt.Sprintf("选择分支位置（共 %d 轮对话）", len(turns))
	}
	m.startSelectorAt(title, options, 0, true, selectorAction{Kind: selectorFork})
}

func (m *Model) executeForkSelection(optionID string) tea.Cmd {
	if optionID == "full" {
		return m.submitCommand(protocol.Command{
			Type: protocol.CommandFork,
			Fork: &protocol.Fork{Count: -1},
		}, "正在从完整历史分支新会话…")
	}
	if m.fork == nil {
		return nil
	}
	idx, err := strconv.Atoi(optionID)
	if err != nil || idx < 0 || idx >= len(m.fork.entries) {
		return nil
	}
	entry := m.fork.entries[idx]
	purpose := fmt.Sprintf("正在从第 %d 轮前分支新会话…", entry.TurnNumber)
	if entry.TurnNumber <= 0 {
		purpose = fmt.Sprintf("正在从消息 %d 分支新会话…", entry.MessageIndex)
	}
	return m.submitCommand(protocol.Command{
		Type: protocol.CommandFork,
		Fork: &protocol.Fork{Count: entry.MessageIndex},
	}, purpose)
}

func forkSecondary(e protocol.RewindEntry) string {
	status := "保留此前历史并创建新会话"
	if e.TurnNumber > 0 {
		status = fmt.Sprintf("从第 %d 轮前分支（保留前 %d 条消息）", e.TurnNumber, e.MessageIndex)
	}
	if hint := sanitizeANSI(strings.TrimSpace(e.AssistantHint)); hint != "" {
		return status + " · 助手: " + hint
	}
	return status
}
