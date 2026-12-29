package desktop

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ccdp/internal/projectmemory"
	"ccdp/internal/protocol"

	"github.com/egoist/mygo/ui"
)

func TestDesktopSettingsMemoryCheckboxes(t *testing.T) {
	a, _, _ := testApp(t)
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(cfgPath, []byte(exampleSettings), 0o600); err != nil {
		t.Fatal(err)
	}
	a.configPath = cfgPath
	a.openSettings()
	tt := ui.NewTester(a.view, 1180, 800)
	// Memory defaults to enabled when omitted from config.json.
	for _, label := range []string{"通用", "后台历史提取与自动语义整理", "保存配置"} {
		if err := tt.Click(label); err != nil {
			t.Fatalf("click %q: %v", label, err)
		}
	}
	if a.settingsPage.problem != "" {
		t.Fatalf("settings save problem: %s", a.settingsPage.problem)
	}
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	var saved map[string]any
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	if saved["memory_history"] != true {
		t.Fatalf("saved memory flags: %v", saved)
	}
	// Turning memory off explicitly writes enable_project_memory: false.
	for _, label := range []string{"开启长期记忆（默认按项目隔离）", "保存配置"} {
		if err := tt.Click(label); err != nil {
			t.Fatalf("click %q: %v", label, err)
		}
	}
	raw, err = os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	saved = nil
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	if saved["enable_project_memory"] != false {
		t.Fatalf("expected enable_project_memory=false, got: %v", saved)
	}
}

func TestDesktopProjectRulesCreateEditAndDelete(t *testing.T) {
	a, _, _ := testApp(t)
	project := t.TempDir()
	a.openProjectPage(project, false)
	tt := ui.NewTester(a.view, 1180, 800)
	click := func(labels ...string) {
		t.Helper()
		for _, label := range labels {
			if err := tt.Click(label); err != nil {
				t.Fatalf("click %q: %v", label, err)
			}
		}
	}
	edit := func(label, text string) {
		t.Helper()
		click(label)
		tt.Key(ui.Cmd, ui.KeyA)
		tt.Type(text)
	}
	click("项目指令", "新建规则")
	edit("规则文件名输入框", "api")
	click("创建规则")
	const ruleBody = "---\npaths:\n  - \"internal/api/**/*.go\"\n---\nValidate all inputs."
	edit("规则内容输入框", ruleBody)
	click("保存规则")
	rulePath := filepath.Join(project, ".ccdp", "rules", "api.md")
	data, err := os.ReadFile(rulePath)
	if err != nil || string(data) != ruleBody {
		t.Fatalf("saved rule: %q %v", data, err)
	}
	click("删除规则")
	if _, err := os.Stat(rulePath); !os.IsNotExist(err) {
		t.Fatalf("rule was not deleted: %v", err)
	}
}

func TestDesktopProjectMemoryCRUDUsageAndConsolidate(t *testing.T) {
	a, conv, callbacks := testApp(t)
	project := t.TempDir()
	memDir := t.TempDir()
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	cfgJSON, _ := json.Marshal(map[string]any{"project_memory_dir": memDir})
	if err := os.WriteFile(cfgPath, cfgJSON, 0o600); err != nil {
		t.Fatal(err)
	}
	a.configPath = cfgPath

	var gotCmd protocol.Command
	conv.connected = true
	conv.view.Settings.Workspace = project
	conv.client = &fakeRuntime{
		view: conv.view,
		submit: func(cmd protocol.Command) (protocol.Receipt, error) {
			gotCmd = cmd
			return protocol.Receipt{Status: protocol.ReceiptScheduled}, nil
		},
	}

	a.openProjectPage(project, false)
	tt := ui.NewTester(a.view, 1180, 800)
	click := func(labels ...string) {
		t.Helper()
		for _, label := range labels {
			if err := tt.Click(label); err != nil {
				t.Fatalf("click %q: %v", label, err)
			}
		}
	}
	edit := func(label, text string) {
		t.Helper()
		click(label)
		tt.Key(ui.Cmd, ui.KeyA)
		tt.Type(text)
	}

	click("记忆", "新建记忆")
	// Secret guard surfaces error cleanly in desktop UI.
	edit("新记忆内容输入框", "Use token ghp_1234567890abcdefghij1234567890abcd for CI")
	click("保存新记忆")
	if !tt.HasText(projectmemory.ErrSecret.Error()) {
		t.Fatalf("secret error not displayed: %v", tt.Texts())
	}

	// Valid note persists and displays usage telemetry.
	edit("标题（可选）输入框", "包管理")
	edit("新记忆内容输入框", "统一使用 pnpm 安装依赖。")
	click("保存新记忆")
	store, err := projectmemory.Open(memDir, project, false)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := store.List()
	if err != nil || len(entries) != 1 || entries[0].Title != "包管理" {
		t.Fatalf("saved entries: %+v %v", entries, err)
	}
	store.RecordRead(context.Background(), entries[0].ID)
	click("刷新记忆")
	if !tt.HasText("读取 1 次") {
		t.Fatalf("read count not shown: %v", tt.Texts())
	}

	// Edit existing note and trigger dry-run consolidation.
	edit("记忆正文输入框", "统一使用 pnpm 安装与测试依赖。")
	click("保存记忆")
	updated, err := store.Read(entries[0].ID)
	if err != nil || !strings.Contains(updated.Body, "安装与测试") {
		t.Fatalf("edited note: %+v %v", updated, err)
	}

	click("预览整理")
	applyCallback(t, callbacks)
	tt.Frame()
	if gotCmd.Type != protocol.CommandProjectMemory || gotCmd.ProjectMemory == nil || gotCmd.ProjectMemory.Action != "consolidate" || !gotCmd.ProjectMemory.DryRun {
		t.Fatalf("unexpected consolidate command: %+v", gotCmd)
	}

	click("忘记记忆")
	if _, err := store.Read(entries[0].ID); !os.IsNotExist(err) {
		t.Fatalf("deleted memory still readable: %v", err)
	}
}
