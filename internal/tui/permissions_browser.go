package tui

import (
	"fmt"
	"strconv"
	"strings"

	"ccdp/internal/permissions"
	"ccdp/internal/protocol"
	tea "github.com/charmbracelet/bubbletea"
)

type permissionsRuleRef struct {
	kind string // "allow" or "deny"
	rule string
}

type permissionsUIState struct {
	report        protocol.PermissionsReport
	selected      permissionsRuleRef
	lastIndex     int
	pendingCmd    protocol.CommandID
	pendingReport protocol.PermissionsReport
	pendingNotice string
}

func (m *Model) permissionsState() *permissionsUIState {
	if m.permissions == nil {
		m.permissions = &permissionsUIState{}
	}
	return m.permissions
}

func (m *Model) openPermissionsBrowser(report protocol.PermissionsReport) {
	m.openPermissionsBrowserAt(report, 0)
}

func (m *Model) openPermissionsBrowserAt(report protocol.PermissionsReport, selected int) {
	st := m.permissionsState()
	report.AlwaysAllow = append([]string(nil), report.AlwaysAllow...)
	report.AlwaysDeny = append([]string(nil), report.AlwaysDeny...)
	if report.Mode == "" {
		report.Mode = string(m.mode)
	}
	if report.Mode == "" {
		report.Mode = string(permissions.ModeAuto)
	}
	st.report = report

	var options []SelectorOption
	if len(report.AlwaysAllow) == 0 && len(report.AlwaysDeny) == 0 {
		options = append(options, SelectorOption{
			ID:          "empty",
			Disabled:    true,
			Label:       "当前暂无自定义 allow / deny 规则",
			Description: "使用 /permissions allow <规则> 或 /permissions deny <规则> 添加",
		})
	} else {
		for i, rule := range report.AlwaysAllow {
			options = append(options, SelectorOption{
				ID:    fmt.Sprintf("allow:%d", i),
				Label: "[允许] " + sanitizeANSI(rule),
			})
		}
		for i, rule := range report.AlwaysDeny {
			options = append(options, SelectorOption{
				ID:    fmt.Sprintf("deny:%d", i),
				Label: "[拒绝] " + sanitizeANSI(rule),
			})
		}
	}
	options = append(options, SelectorOption{
		ID:          "action:mode",
		Label:       "切换审批模式",
		Description: fmt.Sprintf("当前：%s（可切为 auto / manual）", report.Mode),
	})

	title := fmt.Sprintf("权限管理 · %s · 允许 %d / 拒绝 %d", report.Mode, len(report.AlwaysAllow), len(report.AlwaysDeny))
	if selected >= len(options) {
		selected = max(0, len(options)-1)
	}
	m.startSelectorAt(title, options, selected, true, selectorAction{Kind: selectorPermissions})
}

func (m *Model) findPermissionsRule(optionID string) (permissionsRuleRef, int, bool) {
	if m.permissions == nil {
		return permissionsRuleRef{}, -1, false
	}
	kind, idxStr, ok := strings.Cut(optionID, ":")
	if !ok {
		return permissionsRuleRef{}, -1, false
	}
	idx, err := strconv.Atoi(idxStr)
	if err != nil || idx < 0 {
		return permissionsRuleRef{}, -1, false
	}
	switch kind {
	case "allow":
		if idx < len(m.permissions.report.AlwaysAllow) {
			return permissionsRuleRef{kind: "allow", rule: m.permissions.report.AlwaysAllow[idx]}, idx, true
		}
	case "deny":
		if idx < len(m.permissions.report.AlwaysDeny) {
			return permissionsRuleRef{kind: "deny", rule: m.permissions.report.AlwaysDeny[idx]}, len(m.permissions.report.AlwaysAllow) + idx, true
		}
	}
	return permissionsRuleRef{}, -1, false
}

func (m *Model) executePermissionsSelection(optionID string) tea.Cmd {
	if m.permissions == nil {
		return nil
	}
	if ref, idx, ok := m.findPermissionsRule(optionID); ok {
		m.permissions.lastIndex = idx
		return m.openPermissionsDetail(ref)
	}
	if optionID == "action:mode" {
		m.permissions.lastIndex = len(m.permissions.report.AlwaysAllow) + len(m.permissions.report.AlwaysDeny)
		if len(m.permissions.report.AlwaysAllow) == 0 && len(m.permissions.report.AlwaysDeny) == 0 {
			m.permissions.lastIndex = 1
		}
		return m.openPermissionsModePicker()
	}
	return nil
}

func (m *Model) openPermissionsDetail(ref permissionsRuleRef) tea.Cmd {
	st := m.permissionsState()
	st.selected = ref
	switchLabel := "移至拒绝列表（Always deny）"
	kindLabel := "允许"
	if ref.kind == "deny" {
		switchLabel = "移至允许列表（Always allow）"
		kindLabel = "拒绝"
	}
	options := []SelectorOption{
		{ID: "switch", Label: switchLabel, Description: "切换该规则的允许/拒绝类别"},
		{ID: "delete", Label: "删除这条规则", Description: "从当前会话权限策略中移除"},
		{ID: "back", Label: "← 返回权限列表"},
	}
	title := fmt.Sprintf("[%s] %s", kindLabel, truncateDisplay(sanitizeANSI(ref.rule), 42))
	return m.startSelectorAt(title, options, 0, true, selectorAction{Kind: selectorPermissionsDetail})
}

func (m *Model) executePermissionsDetail(optionID string) tea.Cmd {
	if m.permissions == nil {
		return nil
	}
	ref := m.permissions.selected
	switch optionID {
	case "switch":
		next := m.permissions.report
		next.AlwaysAllow = append([]string(nil), next.AlwaysAllow...)
		next.AlwaysDeny = append([]string(nil), next.AlwaysDeny...)
		if ref.kind == "allow" {
			next.AlwaysAllow = removeString(next.AlwaysAllow, ref.rule)
			if !containsString(next.AlwaysDeny, ref.rule) {
				next.AlwaysDeny = append(next.AlwaysDeny, ref.rule)
			}
			return m.submitPermissionsMutation(next, "正在移至拒绝列表…", "已移至拒绝列表："+truncateDisplay(sanitizeANSI(ref.rule), 36))
		}
		next.AlwaysDeny = removeString(next.AlwaysDeny, ref.rule)
		if !containsString(next.AlwaysAllow, ref.rule) {
			next.AlwaysAllow = append(next.AlwaysAllow, ref.rule)
		}
		return m.submitPermissionsMutation(next, "正在移至允许列表…", "已移至允许列表："+truncateDisplay(sanitizeANSI(ref.rule), 36))
	case "delete":
		return m.openPermissionsDeleteConfirm(ref)
	case "back":
		m.openPermissionsBrowserAt(m.permissions.report, m.permissions.lastIndex)
		return nil
	}
	return nil
}

func (m *Model) openPermissionsDeleteConfirm(ref permissionsRuleRef) tea.Cmd {
	st := m.permissionsState()
	st.selected = ref
	kindLabel := "allow"
	if ref.kind == "deny" {
		kindLabel = "deny"
	}
	options := []SelectorOption{
		{ID: "confirm", Label: "确认删除", Description: fmt.Sprintf("%s: %s", kindLabel, sanitizeANSI(ref.rule))},
		{ID: "cancel", Label: "取消并返回列表"},
	}
	title := "确认删除权限规则「" + truncateDisplay(sanitizeANSI(ref.rule), 34) + "」？"
	return m.startSelectorAt(title, options, 0, true, selectorAction{Kind: selectorPermissionsDelete})
}

func (m *Model) executePermissionsDelete(optionID string) tea.Cmd {
	if m.permissions == nil {
		return nil
	}
	if optionID != "confirm" {
		m.openPermissionsBrowserAt(m.permissions.report, m.permissions.lastIndex)
		return nil
	}
	ref := m.permissions.selected
	next := m.permissions.report
	next.AlwaysAllow = append([]string(nil), next.AlwaysAllow...)
	next.AlwaysDeny = append([]string(nil), next.AlwaysDeny...)
	if ref.kind == "allow" {
		next.AlwaysAllow = removeString(next.AlwaysAllow, ref.rule)
	} else {
		next.AlwaysDeny = removeString(next.AlwaysDeny, ref.rule)
	}
	return m.submitPermissionsMutation(next, "正在删除权限规则…", "已删除规则："+truncateDisplay(sanitizeANSI(ref.rule), 36))
}

func modeSelectorOptions(current string) ([]SelectorOption, int) {
	descriptions := map[permissions.Mode]string{
		permissions.ModeAuto:   "在已授权环境内自动执行开发任务",
		permissions.ModeManual: "文件修改与非只读命令前逐次确认",
	}
	options := make([]SelectorOption, len(permissions.ValidModes))
	selected := 0
	for i, mode := range permissions.ValidModes {
		if string(mode) == current {
			selected = i
		}
		options[i] = SelectorOption{
			ID:          string(mode),
			Label:       string(mode),
			Description: descriptions[mode],
			Current:     string(mode) == current,
		}
	}
	return options, selected
}

func (m *Model) openPermissionsModePicker() tea.Cmd {
	if m.permissions == nil {
		return nil
	}
	options, selected := modeSelectorOptions(m.permissions.report.Mode)
	options = append(options, SelectorOption{ID: "back", Label: "← 返回权限列表"})
	return m.startSelectorAt("选择审批模式", options, selected, true, selectorAction{Kind: selectorPermissionsMode})
}

func (m *Model) executePermissionsMode(optionID string) tea.Cmd {
	if m.permissions == nil {
		return nil
	}
	if optionID == "back" {
		m.openPermissionsBrowserAt(m.permissions.report, m.permissions.lastIndex)
		return nil
	}
	next := m.permissions.report
	next.Mode = optionID
	return m.submitPermissionsMutation(next, "permission mode → "+optionID, "审批模式已切换为 "+optionID)
}

func (m *Model) submitPermissionsMutation(next protocol.PermissionsReport, purpose, notice string) tea.Cmd {
	st := m.permissionsState()
	allow := make([]string, len(next.AlwaysAllow))
	copy(allow, next.AlwaysAllow)
	deny := make([]string, len(next.AlwaysDeny))
	copy(deny, next.AlwaysDeny)
	policy := m.permissionPolicy()
	policy.Mode = next.Mode
	policy.AlwaysAllow = allow
	policy.AlwaysDeny = deny

	cmdID := nextUICommandID()
	st.pendingCmd = cmdID
	st.pendingReport = protocol.PermissionsReport{
		Mode:        next.Mode,
		AlwaysAllow: allow,
		AlwaysDeny:  deny,
	}
	st.pendingNotice = notice
	cmd := m.submitCommand(protocol.Command{
		ID:               cmdID,
		Type:             protocol.CommandSetPermissionPolicy,
		PermissionPolicy: &protocol.SetPermissionPolicy{Policy: policy},
	}, purpose)
	if cmd == nil {
		st.pendingCmd = ""
		st.pendingNotice = ""
	}
	return cmd
}

func (m *Model) handlePermissionsMutationReceipt(receipt protocol.Receipt) bool {
	if m.permissions == nil || m.permissions.pendingCmd == "" || m.permissions.pendingCmd != receipt.CommandID {
		return false
	}
	st := m.permissions
	nextReport := st.pendingReport
	notice := st.pendingNotice
	idx := st.lastIndex
	st.pendingCmd = ""
	st.pendingNotice = ""
	if receipt.Rejected() {
		m.openPermissionsBrowserAt(st.report, idx)
		if receipt.Error != nil && strings.TrimSpace(receipt.Error.Message) != "" {
			m.modalErr = receipt.Error.Message
		} else {
			m.modalErr = "更新权限策略失败"
		}
		return true
	}
	st.report = nextReport
	total := len(nextReport.AlwaysAllow) + len(nextReport.AlwaysDeny)
	if total == 0 {
		idx = 0
	} else if idx >= total {
		idx = total - 1
	}
	st.lastIndex = idx
	m.openPermissionsBrowserAt(st.report, idx)
	if notice != "" {
		m.addNotice(Notice{Severity: NoticeInfo, Text: notice, Sticky: false})
	}
	return true
}

func (m *Model) clearPermissionsPending(cmdID protocol.CommandID, errText string) {
	if m.permissions == nil || m.permissions.pendingCmd == "" || m.permissions.pendingCmd != cmdID {
		return
	}
	st := m.permissions
	idx := st.lastIndex
	st.pendingCmd = ""
	st.pendingNotice = ""
	m.openPermissionsBrowserAt(st.report, idx)
	if strings.TrimSpace(errText) != "" {
		m.modalErr = errText
	} else {
		m.modalErr = "更新权限策略失败"
	}
}
