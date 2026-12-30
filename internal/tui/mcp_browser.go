package tui

import (
	"fmt"
	"strconv"
	"strings"

	"ccdp/internal/protocol"
	tea "github.com/charmbracelet/bubbletea"
)

type mcpUIState struct {
	report      protocol.MCPReport
	serverIndex int
	toolIndex   int
}

func (m *Model) mcpState() *mcpUIState {
	if m.mcp == nil {
		m.mcp = &mcpUIState{}
	}
	return m.mcp
}

func (m *Model) openMCPBrowser(report protocol.MCPReport) {
	m.openMCPBrowserAt(report, 0)
}

func (m *Model) openMCPBrowserAt(report protocol.MCPReport, selected int) {
	st := m.mcpState()
	st.report = report

	totalTools := 0
	for _, srv := range report.Servers {
		totalTools += len(srv.Tools)
	}

	var options []SelectorOption
	if len(report.Servers) == 0 {
		options = append(options, SelectorOption{
			ID:          "empty",
			Disabled:    true,
			Label:       "当前未连接任何 MCP 服务",
			Description: "可在 ~/.ccdp/config.json 或 .ccdp/settings.json 的 mcp_servers 中配置",
		})
	} else {
		for i, srv := range report.Servers {
			transport := srv.Transport
			if transport == "" {
				transport = "stdio"
			}
			label := fmt.Sprintf("%s  · %s · %d 个工具", sanitizeANSI(srv.Name), sanitizeANSI(transport), len(srv.Tools))
			if target := sanitizeANSI(strings.TrimSpace(srv.Target)); target != "" {
				label += "\n" + target
			}
			options = append(options, SelectorOption{
				ID:    strconv.Itoa(i),
				Label: label,
			})
		}
	}

	title := fmt.Sprintf("MCP 服务（%d 个已连接 · 共 %d 个工具）", len(report.Servers), totalTools)
	if selected >= len(options) {
		selected = max(0, len(options)-1)
	}
	m.startSelectorAt(title, options, selected, true, selectorAction{Kind: selectorMCP})
}

func (m *Model) executeMCPServerSelection(optionID string) tea.Cmd {
	if m.mcp == nil {
		return nil
	}
	idx, err := strconv.Atoi(optionID)
	if err != nil || idx < 0 || idx >= len(m.mcp.report.Servers) {
		return nil
	}
	m.mcp.serverIndex = idx
	return m.openMCPServerTools(idx, 0)
}

func (m *Model) openMCPServerTools(serverIdx, selected int) tea.Cmd {
	if m.mcp == nil || serverIdx < 0 || serverIdx >= len(m.mcp.report.Servers) {
		return nil
	}
	m.mcp.serverIndex = serverIdx
	srv := m.mcp.report.Servers[serverIdx]

	var options []SelectorOption
	if len(srv.Tools) == 0 {
		options = append(options, SelectorOption{
			ID:          "empty",
			Disabled:    true,
			Label:       "该服务当前未声明任何工具",
			Description: sanitizeANSI(srv.Target),
		})
	} else {
		for i, tool := range srv.Tools {
			label := sanitizeANSI(tool.Name)
			if desc := sanitizeANSI(strings.Join(strings.Fields(tool.Description), " ")); desc != "" {
				label += "\n" + desc
			}
			options = append(options, SelectorOption{
				ID:    strconv.Itoa(i),
				Label: label,
			})
		}
	}
	options = append(options, SelectorOption{ID: "back", Label: "← 返回 MCP 服务列表"})

	transport := srv.Transport
	if transport == "" {
		transport = "stdio"
	}
	title := fmt.Sprintf("MCP · %s（%s · %d 个工具）", sanitizeANSI(srv.Name), sanitizeANSI(transport), len(srv.Tools))
	if selected >= len(options) {
		selected = max(0, len(options)-1)
	}
	return m.startSelectorAt(title, options, selected, true, selectorAction{Kind: selectorMCPTools})
}

func (m *Model) executeMCPToolSelection(optionID string) tea.Cmd {
	if m.mcp == nil {
		return nil
	}
	if optionID == "back" {
		m.openMCPBrowserAt(m.mcp.report, m.mcp.serverIndex)
		return nil
	}
	if m.mcp.serverIndex < 0 || m.mcp.serverIndex >= len(m.mcp.report.Servers) {
		return nil
	}
	srv := m.mcp.report.Servers[m.mcp.serverIndex]
	idx, err := strconv.Atoi(optionID)
	if err != nil || idx < 0 || idx >= len(srv.Tools) {
		return nil
	}
	m.mcp.toolIndex = idx
	return m.openMCPToolReader(srv, srv.Tools[idx])
}

func (m *Model) openMCPToolReader(srv protocol.MCPServerView, tool protocol.MCPToolView) tea.Cmd {
	title := fmt.Sprintf("MCP · %s / %s", sanitizeANSI(srv.Name), sanitizeANSI(tool.Name))
	return m.openTextReader(title, formatMCPToolText(srv, tool), func(m *Model) {
		if m.mcp != nil {
			m.openMCPServerTools(m.mcp.serverIndex, m.mcp.toolIndex)
		}
	})
}

func formatMCPToolText(srv protocol.MCPServerView, tool protocol.MCPToolView) string {
	var out strings.Builder
	fmt.Fprintf(&out, "Tool: %s\n", tool.Name)
	if tool.QualifiedName != "" {
		fmt.Fprintf(&out, "Qualified Name: %s\n", tool.QualifiedName)
	}
	transport := srv.Transport
	if transport == "" {
		transport = "stdio"
	}
	fmt.Fprintf(&out, "Server: %s (%s)\n", srv.Name, transport)
	if srv.Target != "" {
		fmt.Fprintf(&out, "Target: %s\n", srv.Target)
	}
	if desc := strings.TrimSpace(tool.Description); desc != "" {
		fmt.Fprintf(&out, "\n%s\n", desc)
	}
	if schema := strings.TrimSpace(tool.InputSchema); schema != "" {
		fmt.Fprintf(&out, "\nInput Schema:\n%s\n", schema)
	}
	return strings.TrimRight(out.String(), "\n")
}
