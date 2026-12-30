package tui

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"ccdp/internal/protocol"
	tea "github.com/charmbracelet/bubbletea"
)

type captureBrowserClient struct {
	submitted []protocol.Command
}

func (c *captureBrowserClient) Snapshot(context.Context) (protocol.SessionView, error) {
	return protocol.SessionView{}, nil
}
func (c *captureBrowserClient) Watch(ctx context.Context, _ protocol.Cursor) (protocol.Subscription, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}
func (c *captureBrowserClient) Submit(_ context.Context, cmd protocol.Command) (protocol.Receipt, error) {
	c.submitted = append(c.submitted, cmd)
	return protocol.Receipt{CommandID: cmd.ID, Status: protocol.ReceiptApplied}, nil
}
func (c *captureBrowserClient) Sessions() protocol.SessionDirectory { return nil }

func sendBrowserKey(t *testing.T, m *Model, msg tea.KeyMsg) tea.Cmd {
	t.Helper()
	next, cmd := m.Update(msg)
	switch v := next.(type) {
	case Model:
		*m = v
	case *Model:
		*m = *v
	default:
		t.Fatalf("unexpected model type %T", next)
	}
	return cmd
}

func TestForkPickerSelectsFullOrTurn(t *testing.T) {
	client := &captureBrowserClient{}
	m := NewWithClient(client, "", false)
	t.Cleanup(m.watchCancel)
	m.width = 100
	m.height = 28

	next, cmd := m.runCommand("/fork")
	m = modelValue(t, next)
	if cmd == nil {
		t.Fatal("/fork should submit a rewind query to build the branch-point picker")
	}
	cmd()
	if len(client.submitted) != 1 || client.submitted[0].Type != protocol.CommandQuery || client.submitted[0].Query == nil || client.submitted[0].Query.Kind != protocol.QueryRewind {
		t.Fatalf("expected QueryRewind for /fork, got %+v", client.submitted)
	}
	queryCmdID := client.submitted[0].ID

	payload, err := json.Marshal(protocol.RewindReport{
		Entries: []protocol.RewindEntry{
			{ID: "turn-2", Kind: "turn", TurnNumber: 2, MessageIndex: 4, Prompt: "修复登录校验", AssistantHint: "已更新 auth.go", CreatedAt: time.Now().Add(-2 * time.Minute)},
			{ID: "cp-only", Kind: "checkpoint", CheckpointID: "cp-1", Prompt: "manual snapshot"},
			{ID: "turn-1", Kind: "turn", TurnNumber: 1, MessageIndex: 0, Prompt: "初始化项目", CreatedAt: time.Now().Add(-10 * time.Minute)},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	m.applyQueryReport(queryReportMsg{
		commandID: queryCmdID,
		report:    protocol.QueryReport{Kind: protocol.QueryRewind, Text: string(payload)},
	})
	if m.picker == nil || m.picker.action.Kind != selectorFork {
		t.Fatalf("expected selectorFork, got %+v", m.picker)
	}
	if len(m.picker.Options) != 3 {
		t.Fatalf("expected full option + 2 turns (skipping standalone checkpoint), got %d options", len(m.picker.Options))
	}
	view := sanitizeANSI(m.renderInlineSurface())
	for _, want := range []string{"选择分支位置", "从当前完整历史分支", "修复登录校验", "初始化项目"} {
		if !strings.Contains(view, want) {
			t.Fatalf("fork picker missing %q:\n%s", want, view)
		}
	}

	// Move to turn-2 (index 1) and confirm fork.
	sendBrowserKey(t, &m, tea.KeyMsg{Type: tea.KeyDown})
	forkCmd := sendBrowserKey(t, &m, tea.KeyMsg{Type: tea.KeyEnter})
	if forkCmd == nil {
		t.Fatal("confirming fork returned nil tea.Cmd")
	}
	forkCmd()
	if len(client.submitted) != 2 {
		t.Fatalf("expected 2 submitted commands, got %d", len(client.submitted))
	}
	got := client.submitted[1]
	if got.Type != protocol.CommandFork || got.Fork == nil || got.Fork.Count != 4 {
		t.Fatalf("expected CommandFork{Count: 4}, got %+v", got)
	}
}

func TestPermissionsBrowserQuickDeleteSwitchAndMode(t *testing.T) {
	client := &captureBrowserClient{}
	m := NewWithClient(client, "", false)
	t.Cleanup(m.watchCancel)
	m.width = 100
	m.height = 28

	payload, err := json.Marshal(protocol.PermissionsReport{
		Mode:        "auto",
		AlwaysAllow: []string{"Bash:go test *"},
		AlwaysDeny:  []string{"Bash:git push*"},
	})
	if err != nil {
		t.Fatal(err)
	}
	m.applyQueryReport(queryReportMsg{
		commandID: "cmd-perm",
		report:    protocol.QueryReport{Kind: protocol.QueryPermissions, Text: string(payload)},
	})
	if m.picker == nil || m.picker.action.Kind != selectorPermissions {
		t.Fatalf("expected selectorPermissions, got %+v", m.picker)
	}
	view := sanitizeANSI(m.renderInlineSurface())
	for _, want := range []string{"权限管理", "[允许] Bash:go test *", "[拒绝] Bash:git push*", "d 删除"} {
		if !strings.Contains(view, want) {
			t.Fatalf("permissions browser missing %q:\n%s", want, view)
		}
	}

	// Open detail on allow rule, switch to deny.
	sendBrowserKey(t, &m, tea.KeyMsg{Type: tea.KeyEnter})
	if m.picker == nil || m.picker.action.Kind != selectorPermissionsDetail {
		t.Fatalf("expected selectorPermissionsDetail, got %+v", m.picker)
	}
	cmd := sendBrowserKey(t, &m, tea.KeyMsg{Type: tea.KeyEnter})
	if cmd == nil {
		t.Fatal("switching permission rule returned nil tea.Cmd")
	}
	receiptMsg, ok := cmd().(commandReceiptMsg)
	if !ok {
		t.Fatalf("expected commandReceiptMsg, got %T", cmd())
	}
	if len(client.submitted) != 1 || client.submitted[0].Type != protocol.CommandSetPermissionPolicy {
		t.Fatalf("unexpected command: %+v", client.submitted)
	}
	pol := client.submitted[0].PermissionPolicy.Policy
	if pol.AlwaysAllow == nil || len(pol.AlwaysAllow) != 0 || len(pol.AlwaysDeny) != 2 {
		t.Fatalf("expected non-nil empty AlwaysAllow and 2 AlwaysDeny, got %+v", pol)
	}
	m.applyReceipt(receiptMsg.receipt, receiptMsg.purpose)
	if m.picker == nil || m.picker.action.Kind != selectorPermissions {
		t.Fatalf("expected refreshed permissions browser after receipt, got %+v", m.picker)
	}
	if len(m.permissions.report.AlwaysAllow) != 0 || len(m.permissions.report.AlwaysDeny) != 2 {
		t.Fatalf("permissions report not updated: %+v", m.permissions.report)
	}

	// Quick delete with 'd', then Esc back to list, then confirm delete.
	sendBrowserKey(t, &m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'d'}})
	if m.picker == nil || m.picker.action.Kind != selectorPermissionsDelete {
		t.Fatalf("expected selectorPermissionsDelete on 'd', got %+v", m.picker)
	}
	sendBrowserKey(t, &m, tea.KeyMsg{Type: tea.KeyEsc})
	if m.picker == nil || m.picker.action.Kind != selectorPermissions {
		t.Fatalf("Esc should return to permissions list, got %+v", m.picker)
	}
	sendBrowserKey(t, &m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'d'}})
	delCmd := sendBrowserKey(t, &m, tea.KeyMsg{Type: tea.KeyEnter})
	if delCmd == nil {
		t.Fatal("confirming delete returned nil tea.Cmd")
	}
	delReceipt := delCmd().(commandReceiptMsg)
	m.applyReceipt(delReceipt.receipt, delReceipt.purpose)
	if len(m.permissions.report.AlwaysDeny) != 1 {
		t.Fatalf("expected 1 remaining deny rule, got %+v", m.permissions.report.AlwaysDeny)
	}
}

func TestSandboxBrowserConvertRemoveSummaryAndDoctor(t *testing.T) {
	client := &captureBrowserClient{}
	m := NewWithClient(client, "/tmp/project", false)
	t.Cleanup(m.watchCancel)
	m.width = 100
	m.height = 28
	m.hasSnapshot = true
	m.snapshot.Settings.Sandbox = protocol.SandboxPolicy{
		AdditionalDirectories:         []string{"/tmp/shared"},
		AdditionalReadOnlyDirectories: []string{"/tmp/ref"},
		DisallowedDirectories:         []string{"/tmp/secret"},
		Revision:                      5,
	}
	m.snapshot.SandboxRuntime = protocol.SandboxRuntimeView{
		EnvironmentID: "env-1",
		SessionGrants: []protocol.CapabilityRequest{{Kind: "directory", Access: "write", Path: "/tmp/extra"}},
	}

	next, cmd := m.runCommand("/sandbox")
	m = modelValue(t, next)
	if cmd != nil {
		t.Fatalf("opening /sandbox browser should not submit immediately, got %v", cmd)
	}
	if m.picker == nil || m.picker.action.Kind != selectorSandbox {
		t.Fatalf("expected selectorSandbox, got %+v", m.picker)
	}
	view := sanitizeANSI(m.renderInlineSurface())
	for _, want := range []string{"沙箱目录策略", "[读写] /tmp/shared", "[只读] /tmp/ref", "[禁止] /tmp/secret", "撤销全部会话临时授权", "查看完整沙箱策略详情", "运行 Seatbelt 环境诊断"} {
		if !strings.Contains(view, want) {
			t.Fatalf("sandbox browser missing %q:\n%s", want, view)
		}
	}

	// Open detail on /tmp/shared and convert to read-only (option 0: "改为只读目录").
	sendBrowserKey(t, &m, tea.KeyMsg{Type: tea.KeyEnter})
	if m.picker == nil || m.picker.action.Kind != selectorSandboxDetail {
		t.Fatalf("expected selectorSandboxDetail, got %+v", m.picker)
	}
	mutCmd := sendBrowserKey(t, &m, tea.KeyMsg{Type: tea.KeyEnter})
	if mutCmd == nil {
		t.Fatal("converting writable dir to read-only returned nil tea.Cmd")
	}
	receipt := mutCmd().(commandReceiptMsg)
	if len(client.submitted) != 1 || client.submitted[0].Type != protocol.CommandSetSandboxPolicy {
		t.Fatalf("expected CommandSetSandboxPolicy, got %+v", client.submitted)
	}
	gotPol := client.submitted[0].SandboxPolicy.Policy
	if len(gotPol.AdditionalDirectories) != 0 || len(gotPol.AdditionalReadOnlyDirectories) != 2 {
		t.Fatalf("unexpected converted sandbox policy: %+v", gotPol)
	}
	m.applyReceipt(receipt.receipt, receipt.purpose)
	if m.picker == nil || m.picker.action.Kind != selectorSandbox {
		t.Fatalf("expected refreshed sandbox browser, got %+v", m.picker)
	}

	// Open summary reader and return with Esc.
	for i, opt := range m.picker.Options {
		if opt.ID == "action:summary" {
			m.picker.Index = i
			break
		}
	}
	sendBrowserKey(t, &m, tea.KeyMsg{Type: tea.KeyEnter})
	if m.reader == nil || !strings.Contains(m.reader.sourceText(), "Confirmed sandbox policy") {
		t.Fatalf("expected sandbox summary in reader, got %+v", m.reader)
	}
	sendBrowserKey(t, &m, tea.KeyMsg{Type: tea.KeyEsc})
	if m.reader != nil || m.picker == nil || m.picker.action.Kind != selectorSandbox {
		t.Fatalf("Esc from summary reader should return to sandbox browser, got reader=%v picker=%+v", m.reader, m.picker)
	}

	// Trigger Seatbelt diagnostics.
	for i, opt := range m.picker.Options {
		if opt.ID == "action:doctor" {
			m.picker.Index = i
			break
		}
	}
	docCmd := sendBrowserKey(t, &m, tea.KeyMsg{Type: tea.KeyEnter})
	if docCmd == nil {
		t.Fatal("Seatbelt diagnostics option returned nil tea.Cmd")
	}
	docCmd()
	last := client.submitted[len(client.submitted)-1]
	if last.Type != protocol.CommandQuery || last.Query == nil || last.Query.Kind != protocol.QueryDoctor {
		t.Fatalf("expected QueryDoctor, got %+v", last)
	}
}

func TestSkillsBrowserAndReader(t *testing.T) {
	client := &captureBrowserClient{}
	m := NewWithClient(client, "", false)
	t.Cleanup(m.watchCancel)
	m.width = 100
	m.height = 28

	payload, err := json.Marshal(protocol.SkillsReport{
		Skills: []protocol.SkillView{
			{Name: "deploy", Source: "project", Description: "发布检查清单", Path: "/repo/.ccdp/skills/deploy", Body: "# Deploy\n\n先跑测试再发布。"},
			{Name: "notes", Source: "user", Description: "个人笔记模板", Path: "/home/.ccdp/skills/notes", Body: "# Notes"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	m.applyQueryReport(queryReportMsg{
		commandID: "cmd-skills",
		report:    protocol.QueryReport{Kind: protocol.QuerySkills, Text: string(payload)},
	})
	if m.picker == nil || m.picker.action.Kind != selectorSkills {
		t.Fatalf("expected selectorSkills, got %+v", m.picker)
	}
	view := sanitizeANSI(m.renderInlineSurface())
	for _, want := range []string{"Skills", "[项目] deploy", "发布检查清单", "[用户] notes"} {
		if !strings.Contains(view, want) {
			t.Fatalf("skills browser missing %q:\n%s", want, view)
		}
	}

	sendBrowserKey(t, &m, tea.KeyMsg{Type: tea.KeyEnter})
	if m.reader == nil || !strings.Contains(m.reader.sourceText(), "先跑测试再发布") {
		t.Fatalf("expected skill body in reader, got %+v", m.reader)
	}
	sendBrowserKey(t, &m, tea.KeyMsg{Type: tea.KeyEsc})
	if m.reader != nil || m.picker == nil || m.picker.action.Kind != selectorSkills || m.picker.Index != 0 {
		t.Fatalf("Esc from skill reader should return to skills browser at index 0, got reader=%v picker=%+v", m.reader, m.picker)
	}
}

func TestMCPBrowserTwoLevelAndToolReader(t *testing.T) {
	client := &captureBrowserClient{}
	m := NewWithClient(client, "", false)
	t.Cleanup(m.watchCancel)
	m.width = 100
	m.height = 28

	payload, err := json.Marshal(protocol.MCPReport{
		Servers: []protocol.MCPServerView{
			{
				Name:      "exa",
				Transport: "http",
				Target:    "https://mcp.exa.ai/mcp",
				Tools: []protocol.MCPToolView{
					{
						Name:          "web_search",
						QualifiedName: "mcp__exa__web_search",
						Description:   "Search the web with filters",
						InputSchema:   "{\n  \"type\": \"object\"\n}",
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	m.applyQueryReport(queryReportMsg{
		commandID: "cmd-mcp",
		report:    protocol.QueryReport{Kind: protocol.QueryMCP, Text: string(payload)},
	})
	if m.picker == nil || m.picker.action.Kind != selectorMCP {
		t.Fatalf("expected selectorMCP, got %+v", m.picker)
	}
	view := sanitizeANSI(m.renderInlineSurface())
	for _, want := range []string{"MCP 服务", "exa", "1 个工具", "https://mcp.exa.ai/mcp"} {
		if !strings.Contains(view, want) {
			t.Fatalf("MCP server browser missing %q:\n%s", want, view)
		}
	}

	// Level 1 -> Level 2 (tools list).
	sendBrowserKey(t, &m, tea.KeyMsg{Type: tea.KeyEnter})
	if m.picker == nil || m.picker.action.Kind != selectorMCPTools {
		t.Fatalf("expected selectorMCPTools, got %+v", m.picker)
	}
	toolsView := sanitizeANSI(m.renderInlineSurface())
	for _, want := range []string{"web_search", "Search the web with filters"} {
		if !strings.Contains(toolsView, want) {
			t.Fatalf("MCP tools browser missing %q:\n%s", want, toolsView)
		}
	}

	// Level 2 -> Reader (tool schema & description).
	sendBrowserKey(t, &m, tea.KeyMsg{Type: tea.KeyEnter})
	if m.reader == nil || !strings.Contains(m.reader.sourceText(), "mcp__exa__web_search") || !strings.Contains(m.reader.sourceText(), `"type": "object"`) {
		t.Fatalf("expected MCP tool details in reader, got %+v", m.reader)
	}

	// Reader -> Esc -> Level 2 -> Esc -> Level 1.
	sendBrowserKey(t, &m, tea.KeyMsg{Type: tea.KeyEsc})
	if m.reader != nil || m.picker == nil || m.picker.action.Kind != selectorMCPTools {
		t.Fatalf("Esc from tool reader should return to tools list, got reader=%v picker=%+v", m.reader, m.picker)
	}
	sendBrowserKey(t, &m, tea.KeyMsg{Type: tea.KeyEsc})
	if m.picker == nil || m.picker.action.Kind != selectorMCP {
		t.Fatalf("Esc from tools list should return to server list, got %+v", m.picker)
	}
}
