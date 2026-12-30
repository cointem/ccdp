package tui

import (
	"fmt"
	"strconv"
	"strings"

	"ccdp/internal/protocol"
	tea "github.com/charmbracelet/bubbletea"
)

type sandboxEntryRef struct {
	kind string // "rw", "ro", or "deny"
	path string
}

type sandboxUIState struct {
	policy        protocol.SandboxPolicy
	runtime       protocol.SandboxRuntimeView
	selected      sandboxEntryRef
	lastIndex     int
	pendingCmd    protocol.CommandID
	pendingPolicy protocol.SandboxPolicy
	pendingNotice string
}

func (m *Model) sandboxState() *sandboxUIState {
	if m.sandbox == nil {
		m.sandbox = &sandboxUIState{}
	}
	return m.sandbox
}

func (m *Model) openSandboxBrowser() {
	runtime := protocol.SandboxRuntimeView{}
	if m.hasSnapshot {
		runtime = m.snapshot.SandboxRuntime
	}
	m.openSandboxBrowserAt(m.sandboxPolicy(), runtime, 0)
}

func (m *Model) openSandboxBrowserAt(policy protocol.SandboxPolicy, runtime protocol.SandboxRuntimeView, selected int) {
	st := m.sandboxState()
	if m.hasSnapshot && m.snapshot.Settings.Sandbox.Revision > policy.Revision {
		policy.Revision = m.snapshot.Settings.Sandbox.Revision
	}
	policy.AdditionalDirectories = append([]string(nil), policy.AdditionalDirectories...)
	policy.AdditionalReadOnlyDirectories = append([]string(nil), policy.AdditionalReadOnlyDirectories...)
	policy.DisallowedDirectories = append([]string(nil), policy.DisallowedDirectories...)
	st.policy = policy
	st.runtime = runtime

	var options []SelectorOption
	totalDirs := len(policy.AdditionalDirectories) + len(policy.AdditionalReadOnlyDirectories) + len(policy.DisallowedDirectories)
	if totalDirs == 0 {
		options = append(options, SelectorOption{
			ID:          "empty",
			Disabled:    true,
			Label:       "当前暂无额外目录规则",
			Description: "默认工作区可读写；可用 /sandbox add [--read-only] <dir> 或 /sandbox deny <dir> 添加",
		})
	} else {
		for i, dir := range policy.AdditionalDirectories {
			options = append(options, SelectorOption{
				ID:    fmt.Sprintf("rw:%d", i),
				Label: "[读写] " + sanitizeANSI(dir),
			})
		}
		for i, dir := range policy.AdditionalReadOnlyDirectories {
			options = append(options, SelectorOption{
				ID:    fmt.Sprintf("ro:%d", i),
				Label: "[只读] " + sanitizeANSI(dir),
			})
		}
		for i, dir := range policy.DisallowedDirectories {
			options = append(options, SelectorOption{
				ID:    fmt.Sprintf("deny:%d", i),
				Label: "[禁止] " + sanitizeANSI(dir),
			})
		}
	}
	if len(runtime.SessionGrants) > 0 {
		options = append(options, SelectorOption{
			ID:          "action:revoke-all",
			Label:       fmt.Sprintf("撤销全部会话临时授权（%d 项）", len(runtime.SessionGrants)),
			Description: "回收当前会话临时授予的额外目录访问权限",
		})
	}
	options = append(options,
		SelectorOption{
			ID:          "action:summary",
			Label:       "查看完整沙箱策略详情",
			Description: "在阅读器中查看工作区、网络代理、临时授权与运行状态",
		},
		SelectorOption{
			ID:          "action:doctor",
			Label:       "运行 Seatbelt 环境诊断",
			Description: "检查工作区、会话目录与 macOS Seatbelt 后端状态",
		},
	)

	title := fmt.Sprintf("沙箱目录策略 (rev %d) · 读写 %d · 只读 %d · 禁止 %d",
		policy.Revision, len(policy.AdditionalDirectories), len(policy.AdditionalReadOnlyDirectories), len(policy.DisallowedDirectories))
	if selected >= len(options) {
		selected = max(0, len(options)-1)
	}
	m.startSelectorAt(title, options, selected, true, selectorAction{Kind: selectorSandbox})
}

func (m *Model) findSandboxEntry(optionID string) (sandboxEntryRef, int, bool) {
	if m.sandbox == nil {
		return sandboxEntryRef{}, -1, false
	}
	kind, idxStr, ok := strings.Cut(optionID, ":")
	if !ok {
		return sandboxEntryRef{}, -1, false
	}
	idx, err := strconv.Atoi(idxStr)
	if err != nil || idx < 0 {
		return sandboxEntryRef{}, -1, false
	}
	p := m.sandbox.policy
	switch kind {
	case "rw":
		if idx < len(p.AdditionalDirectories) {
			return sandboxEntryRef{kind: "rw", path: p.AdditionalDirectories[idx]}, idx, true
		}
	case "ro":
		if idx < len(p.AdditionalReadOnlyDirectories) {
			return sandboxEntryRef{kind: "ro", path: p.AdditionalReadOnlyDirectories[idx]}, len(p.AdditionalDirectories) + idx, true
		}
	case "deny":
		if idx < len(p.DisallowedDirectories) {
			return sandboxEntryRef{kind: "deny", path: p.DisallowedDirectories[idx]}, len(p.AdditionalDirectories) + len(p.AdditionalReadOnlyDirectories) + idx, true
		}
	}
	return sandboxEntryRef{}, -1, false
}

func (m *Model) executeSandboxSelection(optionID string) tea.Cmd {
	if m.sandbox == nil {
		return nil
	}
	if ref, idx, ok := m.findSandboxEntry(optionID); ok {
		m.sandbox.lastIndex = idx
		return m.openSandboxDetail(ref)
	}
	switch optionID {
	case "action:revoke-all":
		return m.submitCommand(protocol.Command{
			Type:               protocol.CommandRevokeCapabilities,
			RevokeCapabilities: &protocol.RevokeCapabilities{All: true},
		}, "revoking session sandbox capabilities…")
	case "action:summary":
		return m.openSandboxSummaryReader()
	case "action:doctor":
		return m.runQuery(protocol.QueryDoctor, "Seatbelt diagnostics requested")
	}
	return nil
}

func (m *Model) openSandboxDetail(ref sandboxEntryRef) tea.Cmd {
	st := m.sandboxState()
	st.selected = ref
	busyNote := "Agent 运行期间暂不可修改沙箱目录策略"
	var options []SelectorOption
	if ref.kind != "rw" {
		desc := "授予该目录可读写与目录内 Unix socket 权限"
		if m.busy {
			desc = busyNote
		}
		options = append(options, SelectorOption{ID: "to-rw", Label: "改为可读写目录", Description: desc, Disabled: m.busy})
	}
	if ref.kind != "ro" {
		desc := "仅允许读取该目录，禁止写入"
		if m.busy {
			desc = busyNote
		}
		options = append(options, SelectorOption{ID: "to-ro", Label: "改为只读目录", Description: desc, Disabled: m.busy})
	}
	if ref.kind != "deny" {
		desc := "禁止读写该目录"
		if m.busy {
			desc = busyNote
		}
		options = append(options, SelectorOption{ID: "to-deny", Label: "改为禁止访问", Description: desc, Disabled: m.busy})
	}
	removeDesc := "从当前会话沙箱目录策略中移除该规则"
	if m.busy {
		removeDesc = busyNote
	}
	options = append(options,
		SelectorOption{ID: "remove", Label: "移除该目录规则", Description: removeDesc, Disabled: m.busy},
		SelectorOption{ID: "back", Label: "← 返回沙箱列表"},
	)

	kindLabel := map[string]string{"rw": "读写", "ro": "只读", "deny": "禁止"}[ref.kind]
	title := fmt.Sprintf("[%s] %s", kindLabel, truncateDisplay(sanitizeANSI(ref.path), 42))
	return m.startSelectorAt(title, options, 0, true, selectorAction{Kind: selectorSandboxDetail})
}

func (m *Model) executeSandboxDetail(optionID string) tea.Cmd {
	if m.sandbox == nil {
		return nil
	}
	ref := m.sandbox.selected
	if optionID == "back" {
		m.openSandboxBrowserAt(m.sandbox.policy, m.sandbox.runtime, m.sandbox.lastIndex)
		return nil
	}
	if optionID == "remove" {
		return m.openSandboxDeleteConfirm(ref)
	}
	if m.busy {
		m.openSandboxBrowserAt(m.sandbox.policy, m.sandbox.runtime, m.sandbox.lastIndex)
		m.modalErr = "/sandbox 修改在 Agent 运行期间不可用"
		return nil
	}
	next := cloneSandboxPolicy(m.sandbox.policy)
	next.AdditionalDirectories = removeString(next.AdditionalDirectories, ref.path)
	next.AdditionalReadOnlyDirectories = removeString(next.AdditionalReadOnlyDirectories, ref.path)
	next.DisallowedDirectories = removeString(next.DisallowedDirectories, ref.path)

	var purpose, notice string
	switch optionID {
	case "to-rw":
		next.AdditionalDirectories = append(next.AdditionalDirectories, ref.path)
		purpose = "additional writable directory change submitted"
		notice = "已改为可读写目录：" + truncateDisplay(sanitizeANSI(ref.path), 36)
	case "to-ro":
		next.AdditionalReadOnlyDirectories = append(next.AdditionalReadOnlyDirectories, ref.path)
		purpose = "additional read-only directory change submitted"
		notice = "已改为只读目录：" + truncateDisplay(sanitizeANSI(ref.path), 36)
	case "to-deny":
		next.DisallowedDirectories = append(next.DisallowedDirectories, ref.path)
		purpose = "disallowed directory change submitted"
		notice = "已改为禁止访问：" + truncateDisplay(sanitizeANSI(ref.path), 36)
	default:
		return nil
	}
	return m.submitSandboxMutation(next, purpose, notice)
}

func (m *Model) openSandboxDeleteConfirm(ref sandboxEntryRef) tea.Cmd {
	st := m.sandboxState()
	st.selected = ref
	kindLabel := map[string]string{"rw": "读写", "ro": "只读", "deny": "禁止"}[ref.kind]
	options := []SelectorOption{
		{ID: "confirm", Label: "确认移除", Description: fmt.Sprintf("[%s] %s", kindLabel, sanitizeANSI(ref.path))},
		{ID: "cancel", Label: "取消并返回列表"},
	}
	title := "确认移除目录规则「" + truncateDisplay(sanitizeANSI(ref.path), 34) + "」？"
	return m.startSelectorAt(title, options, 0, true, selectorAction{Kind: selectorSandboxDelete})
}

func (m *Model) executeSandboxDelete(optionID string) tea.Cmd {
	if m.sandbox == nil {
		return nil
	}
	if optionID != "confirm" {
		m.openSandboxBrowserAt(m.sandbox.policy, m.sandbox.runtime, m.sandbox.lastIndex)
		return nil
	}
	if m.busy {
		m.openSandboxBrowserAt(m.sandbox.policy, m.sandbox.runtime, m.sandbox.lastIndex)
		m.modalErr = "/sandbox 修改在 Agent 运行期间不可用"
		return nil
	}
	ref := m.sandbox.selected
	next := cloneSandboxPolicy(m.sandbox.policy)
	next.AdditionalDirectories = removeString(next.AdditionalDirectories, ref.path)
	next.AdditionalReadOnlyDirectories = removeString(next.AdditionalReadOnlyDirectories, ref.path)
	next.DisallowedDirectories = removeString(next.DisallowedDirectories, ref.path)
	return m.submitSandboxMutation(next, "sandbox directory removal submitted", "已移除目录规则："+truncateDisplay(sanitizeANSI(ref.path), 36))
}

func (m *Model) submitSandboxMutation(next protocol.SandboxPolicy, purpose, notice string) tea.Cmd {
	st := m.sandboxState()
	cmdID := nextUICommandID()
	st.pendingCmd = cmdID
	st.pendingPolicy = cloneSandboxPolicy(next)
	st.pendingNotice = notice
	cmd := m.submitCommand(protocol.Command{
		ID:            cmdID,
		Type:          protocol.CommandSetSandboxPolicy,
		SandboxPolicy: &protocol.SetSandboxPolicy{Policy: cloneSandboxPolicy(next)},
	}, purpose)
	if cmd == nil {
		st.pendingCmd = ""
		st.pendingNotice = ""
	}
	return cmd
}

func (m *Model) handleSandboxMutationReceipt(receipt protocol.Receipt) bool {
	if m.sandbox == nil || m.sandbox.pendingCmd == "" || m.sandbox.pendingCmd != receipt.CommandID {
		return false
	}
	st := m.sandbox
	nextPolicy := st.pendingPolicy
	notice := st.pendingNotice
	idx := st.lastIndex
	st.pendingCmd = ""
	st.pendingNotice = ""
	if receipt.Rejected() {
		m.openSandboxBrowserAt(st.policy, st.runtime, idx)
		if receipt.Error != nil && strings.TrimSpace(receipt.Error.Message) != "" {
			m.modalErr = receipt.Error.Message
		} else {
			m.modalErr = "更新沙箱目录策略失败"
		}
		return true
	}
	st.policy = nextPolicy
	total := len(nextPolicy.AdditionalDirectories) + len(nextPolicy.AdditionalReadOnlyDirectories) + len(nextPolicy.DisallowedDirectories)
	if total == 0 {
		idx = 0
	} else if idx >= total {
		idx = total - 1
	}
	st.lastIndex = idx
	m.openSandboxBrowserAt(st.policy, st.runtime, idx)
	if notice != "" {
		m.addNotice(Notice{Severity: NoticeInfo, Text: notice, Sticky: false})
	}
	return true
}

func (m *Model) clearSandboxPending(cmdID protocol.CommandID, errText string) {
	if m.sandbox == nil || m.sandbox.pendingCmd == "" || m.sandbox.pendingCmd != cmdID {
		return
	}
	st := m.sandbox
	idx := st.lastIndex
	st.pendingCmd = ""
	st.pendingNotice = ""
	m.openSandboxBrowserAt(st.policy, st.runtime, idx)
	if strings.TrimSpace(errText) != "" {
		m.modalErr = errText
	} else {
		m.modalErr = "更新沙箱目录策略失败"
	}
}

func (m *Model) openSandboxSummaryReader() tea.Cmd {
	if m.sandbox == nil {
		return nil
	}
	policy := m.sandbox.policy
	runtime := m.sandbox.runtime
	if m.hasSnapshot {
		runtime = m.snapshot.SandboxRuntime
	}
	return m.openTextReader("Sandbox · 当前策略详情", formatSandboxPolicy(m.workspace, policy, runtime), func(m *Model) {
		if m.sandbox != nil {
			m.openSandboxBrowserAt(m.sandbox.policy, m.sandbox.runtime, m.sandbox.lastIndex)
		}
	})
}

func cloneSandboxPolicy(p protocol.SandboxPolicy) protocol.SandboxPolicy {
	out := p
	out.AdditionalDirectories = make([]string, len(p.AdditionalDirectories))
	copy(out.AdditionalDirectories, p.AdditionalDirectories)
	out.AdditionalReadOnlyDirectories = make([]string, len(p.AdditionalReadOnlyDirectories))
	copy(out.AdditionalReadOnlyDirectories, p.AdditionalReadOnlyDirectories)
	out.DisallowedDirectories = make([]string, len(p.DisallowedDirectories))
	copy(out.DisallowedDirectories, p.DisallowedDirectories)
	return out
}
