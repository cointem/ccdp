package tui

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"ccdp/internal/protocol"
	tea "github.com/charmbracelet/bubbletea"
)

type rewindUIState struct {
	entries         []protocol.RewindEntry
	selected        protocol.RewindEntry
	prepareCmdID    protocol.CommandID
	prepareMode     string
	applyMode       string
	draftCmdID      protocol.CommandID
	draftPrompt     string
}

func (m *Model) rewindState() *rewindUIState {
	if m.rewind == nil {
		m.rewind = &rewindUIState{}
	}
	return m.rewind
}

func (m *Model) openRewindPicker(report protocol.RewindReport) {
	if len(report.Entries) == 0 {
		m.pushStatus("当前会话暂无可回退的对话记录或检查点")
		return
	}
	st := m.rewindState()
	st.entries = append([]protocol.RewindEntry(nil), report.Entries...)
	nowTime := now()
	options := make([]SelectorOption, len(st.entries))
	for i, e := range st.entries {
		options[i] = SelectorOption{
			ID:    e.ID,
			Label: rewindEntryTag(e, nowTime) + "  " + rewindHeadline(e) + "\n" + rewindSecondary(e),
		}
	}
	m.startSelectorAt("回退到历史位置", options, 0, true, selectorAction{Kind: selectorRewind})
}

func (m *Model) openRewindActionPicker(entryID string) tea.Cmd {
	if m.rewind == nil {
		return nil
	}
	var entry protocol.RewindEntry
	found := false
	for _, e := range m.rewind.entries {
		if e.ID == entryID {
			entry, found = e, true
			break
		}
	}
	if !found {
		return nil
	}
	m.rewind.selected = entry
	var options []SelectorOption
	if entry.CheckpointID != "" && (len(entry.RestoreFiles) > 0 || entry.HasSnapshot) {
		options = append(options,
			SelectorOption{ID: "both", Label: "恢复对话和代码", Description: "同时回退对话历史和相关文件（先预览）"},
			SelectorOption{ID: "conversation", Label: "仅回退对话", Description: "只回退对话历史，保留当前文件"},
			SelectorOption{ID: "code", Label: "仅恢复代码", Description: "只还原相关文件，保留当前对话（先预览）"},
		)
	} else {
		desc := "回到此提问之前，并将原文回填到输入框"
		if entry.Kind != "turn" {
			desc = "将对话历史恢复到该检查点状态"
		}
		options = append(options, SelectorOption{ID: "conversation", Label: "回退对话到此处", Description: desc})
	}
	options = append(options,
		SelectorOption{ID: "back", Label: "返回列表", Description: "重新选择历史位置"},
		SelectorOption{ID: "cancel", Label: "取消"},
	)
	title := "回退方式 · " + truncateDisplay(rewindHeadline(entry), 36)
	return m.startSelectorAt(title, options, 0, true, selectorAction{Kind: selectorRewindAction})
}

func (m *Model) executeRewindAction(actionID string) tea.Cmd {
	if m.rewind == nil {
		return nil
	}
	entry := m.rewind.selected
	switch actionID {
	case "back":
		m.openRewindPicker(protocol.RewindReport{Entries: m.rewind.entries})
		return nil
	case "cancel":
		return nil
	case "conversation":
		if entry.Kind == "turn" && entry.MessageIndex >= 0 {
			cmdID := nextUICommandID()
			m.rememberRewindDraft(cmdID, entry)
			cmd := m.submitCommand(protocol.Command{
				ID:     cmdID,
				Type:   protocol.CommandRewindConversation,
				Rewind: &protocol.RewindConversation{Count: entry.MessageIndex},
			}, fmt.Sprintf("已回退到第 %d 轮前", entry.TurnNumber))
			if cmd == nil {
				m.clearRewindPending(cmdID)
			}
			return cmd
		}
		if entry.CheckpointID == "" {
			return nil
		}
		return m.submitRewindPrepare(entry, "conversation")
	case "both", "code":
		if entry.CheckpointID == "" {
			m.pushLog("error", "该位置没有可恢复的代码检查点")
			return nil
		}
		return m.submitRewindPrepare(entry, actionID)
	}
	return nil
}

func (m *Model) submitRewindPrepare(entry protocol.RewindEntry, mode string) tea.Cmd {
	scope := ""
	if mode != "conversation" && len(entry.RestoreFiles) == 0 && entry.HasSnapshot {
		scope = "snapshot"
	}
	cmdID := nextUICommandID()
	st := m.rewindState()
	st.prepareCmdID = cmdID
	st.prepareMode = mode
	workflow := protocol.WorkflowCommand{
		Kind: protocol.WorkflowRestore, Action: "prepare", ID: entry.CheckpointID, Mode: mode, Scope: scope,
	}
	cmd := m.submitCommand(protocol.Command{ID: cmdID, Type: protocol.CommandRunWorkflow, Workflow: &workflow}, "正在预览恢复方案…")
	if cmd == nil {
		st.prepareCmdID = ""
	}
	return cmd
}

func (m *Model) handleRewindPrepareResult(cmdID protocol.CommandID, isErr bool, output string) bool {
	if m.rewind == nil || m.rewind.prepareCmdID == "" || m.rewind.prepareCmdID != cmdID {
		return false
	}
	mode := m.rewind.prepareMode
	m.rewind.prepareCmdID = ""
	delete(m.operationReports, cmdID)
	if isErr {
		return false
	}
	var plan struct {
		PlanID string `json:"plan_id"`
		Mode   string `json:"mode"`
		Edits  []struct {
			Path     string `json:"path"`
			Conflict string `json:"conflict"`
		} `json:"edits"`
	}
	if json.Unmarshal([]byte(strings.TrimSpace(output)), &plan) != nil || plan.PlanID == "" {
		return false
	}
	if plan.Mode == "" {
		plan.Mode = mode
	}
	m.rewind.applyMode = plan.Mode

	var files, conflicts []string
	for _, edit := range plan.Edits {
		if edit.Conflict != "" {
			conflicts = append(conflicts, edit.Path+": "+edit.Conflict)
		} else {
			files = append(files, edit.Path)
		}
	}
	var options []SelectorOption
	if len(conflicts) > 0 {
		options = []SelectorOption{
			{ID: "conflict", Label: "存在冲突，无法自动恢复", Description: strings.Join(conflicts, "; "), Disabled: true},
			{ID: "cancel", Label: "取消", Description: "可改用 /rewind prepare " + m.rewind.selected.CheckpointID + " --resolve 处理"},
		}
	} else {
		summary := "无文件变更"
		if len(files) > 0 {
			summary = "将恢复: " + formatRewindFiles(files, 4)
		}
		options = []SelectorOption{
			{ID: plan.PlanID, Label: "确认执行恢复\n" + summary},
			{ID: "cancel", Label: "取消"},
		}
	}
	m.startSelectorAt("确认恢复方案 · "+plan.Mode, options, 0, true, selectorAction{Kind: selectorRewindApply})
	return true
}

func (m *Model) executeRewindApply(optionID string) tea.Cmd {
	if optionID == "" || optionID == "cancel" || m.rewind == nil {
		return nil
	}
	cmdID := nextUICommandID()
	if m.rewind.applyMode == "both" || m.rewind.applyMode == "conversation" {
		m.rememberRewindDraft(cmdID, m.rewind.selected)
	}
	workflow := protocol.WorkflowCommand{Kind: protocol.WorkflowRestore, Action: "apply", ID: optionID}
	cmd := m.submitCommand(protocol.Command{ID: cmdID, Type: protocol.CommandRunWorkflow, Workflow: &workflow}, "正在执行恢复…")
	if cmd == nil {
		m.clearRewindPending(cmdID)
	}
	return cmd
}

func (m *Model) rememberRewindDraft(cmdID protocol.CommandID, e protocol.RewindEntry) {
	if e.Kind != "turn" {
		return
	}
	p := strings.TrimSpace(e.Prompt)
	if p == "" || p == "(空消息)" || strings.HasPrefix(p, "[图片 ×") {
		return
	}
	st := m.rewindState()
	st.draftCmdID, st.draftPrompt = cmdID, e.Prompt
}

func (m *Model) clearRewindPending(cmdID protocol.CommandID) {
	if m.rewind == nil {
		return
	}
	if m.rewind.prepareCmdID == cmdID {
		m.rewind.prepareCmdID = ""
	}
	if m.rewind.draftCmdID == cmdID {
		m.rewind.draftCmdID, m.rewind.draftPrompt = "", ""
	}
}

func (m *Model) applyRewindDraftIfMatching(cmdID protocol.CommandID, succeeded bool) {
	if m.rewind == nil || m.rewind.draftCmdID == "" || m.rewind.draftCmdID != cmdID {
		return
	}
	draft := m.rewind.draftPrompt
	m.rewind.draftCmdID, m.rewind.draftPrompt = "", ""
	if !succeeded || draft == "" || strings.TrimSpace(m.textarea.Value()) != "" {
		return
	}
	m.textarea.SetValue(draft)
	m.textarea.CursorEnd()
	m.syncInputHeight()
	m.refreshCmdSuggest()
}

func rewindHeadline(e protocol.RewindEntry) string {
	if line := sanitizeANSI(strings.Join(strings.Fields(e.Prompt), " ")); line != "" {
		return line
	}
	return e.ID
}

func rewindEntryTag(e protocol.RewindEntry, ref time.Time) string {
	tag := "◆ 检查点"
	switch {
	case e.Kind == "turn" && e.TurnNumber > 0:
		tag = fmt.Sprintf("#%d", e.TurnNumber)
	case strings.HasPrefix(e.TurnID, "restore-"):
		tag = "↺ 恢复前备份"
	case e.HasSnapshot:
		tag = "★ 手动快照"
	}
	if ts := formatRewindRelativeTime(e.CreatedAt, ref); ts != "" {
		return tag + " " + ts
	}
	return tag
}

func rewindSecondary(e protocol.RewindEntry) string {
	status := "无文件改动 · 仅对话"
	switch {
	case e.CheckpointID != "" && len(e.RestoreFiles) > 0:
		status = "可恢复代码 (" + formatRewindFiles(e.RestoreFiles, 2) + ")"
	case e.CheckpointID != "" && e.HasSnapshot:
		status = "全量快照 · 可恢复代码和对话"
	case len(e.TurnFiles) > 0:
		status = "本轮改了 " + formatRewindFiles(e.TurnFiles, 2) + " · 仅对话"
	}
	if hint := sanitizeANSI(strings.TrimSpace(e.AssistantHint)); hint != "" {
		return status + " · 助手: " + hint
	}
	return status
}

func formatRewindFiles(files []string, limit int) string {
	n := min(len(files), limit)
	shown := make([]string, n)
	for i := 0; i < n; i++ {
		shown[i] = sanitizeANSI(files[i])
	}
	if len(files) > limit {
		return fmt.Sprintf("%s 等 %d 个文件", strings.Join(shown, ", "), len(files))
	}
	return strings.Join(shown, ", ")
}

func formatRewindRelativeTime(t, ref time.Time) string {
	if t.IsZero() {
		return ""
	}
	d := max(0, ref.Sub(t))
	switch {
	case d < time.Minute:
		return "刚刚"
	case d < time.Hour:
		return fmt.Sprintf("%dm前", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh前", int(d.Hours()))
	default:
		return t.Local().Format("01-02 15:04")
	}
}
