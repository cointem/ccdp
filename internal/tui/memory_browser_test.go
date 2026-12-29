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

type captureMemoryClient struct {
	submitted []protocol.Command
}

func (c *captureMemoryClient) Snapshot(context.Context) (protocol.SessionView, error) {
	return protocol.SessionView{}, nil
}
func (c *captureMemoryClient) Watch(ctx context.Context, _ protocol.Cursor) (protocol.Subscription, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}
func (c *captureMemoryClient) Submit(_ context.Context, cmd protocol.Command) (protocol.Receipt, error) {
	c.submitted = append(c.submitted, cmd)
	return protocol.Receipt{CommandID: cmd.ID, Status: protocol.ReceiptScheduled}, nil
}
func (c *captureMemoryClient) Sessions() protocol.SessionDirectory { return nil }

func TestMemoryBrowserViewAndQuickDelete(t *testing.T) {
	client := &captureMemoryClient{}
	m := NewWithClient(client, "", false)
	t.Cleanup(m.watchCancel)
	m.width = 100
	m.height = 28

	payload, err := json.Marshal(protocol.MemoryReport{
		Enabled:    true,
		ReadOnly:   false,
		History:    false,
		ProjectDir: "/tmp/proj/memory",
		Entries: []protocol.MemoryEntryView{
			{
				Scope:     "project",
				ID:        "note-aaa",
				Title:     "包管理",
				Kind:      "feedback",
				Summary:   "统一使用 pnpm 安装依赖。",
				Body:      "统一使用 pnpm 安装依赖。\n\n**Why:** 避免 lockfile 冲突。",
				UpdatedAt: time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC),
				ReadCount: 2,
				Path:      "/tmp/proj/memory/note-aaa.md",
			},
			{
				Scope:     "user",
				ID:        "lang",
				Title:     "回复语言",
				Kind:      "user",
				Summary:   "默认中文回复。",
				Body:      "默认中文回复。",
				UpdatedAt: time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC),
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	m.applyQueryReport(queryReportMsg{
		commandID: "cmd-mem",
		report:    protocol.QueryReport{Kind: protocol.QueryMemory, Text: string(payload)},
	})

	if m.picker == nil || m.picker.action.Kind != selectorMemory {
		t.Fatalf("expected interactive memory browser, got %+v", m.picker)
	}
	view := sanitizeANSI(m.renderInlineSurface())
	for _, want := range []string{"记忆管理", "包管理", "读取 2 次", "d 删除", "预览语义整理"} {
		if !strings.Contains(view, want) {
			t.Fatalf("memory browser missing %q:\n%s", want, view)
		}
	}

	sendKey := func(msg tea.KeyMsg) tea.Cmd {
		t.Helper()
		next, cmd := m.Update(msg)
		switch v := next.(type) {
		case Model:
			m = v
		case *Model:
			m = *v
		default:
			t.Fatalf("unexpected model type %T", next)
		}
		return cmd
	}

	// Drive the full navigation via Bubble Tea's value-receiver Update so
	// Esc from reader -> detail -> list -> closed is verified across copies.
	initialReports := len(m.reports)
	sendKey(tea.KeyMsg{Type: tea.KeyEnter})
	if m.picker == nil || m.picker.action.Kind != selectorMemoryDetail {
		t.Fatalf("expected detail selector, got %+v", m.picker)
	}
	sendKey(tea.KeyMsg{Type: tea.KeyEnter})
	if m.reader == nil || !strings.Contains(m.reader.sourceText(), "避免 lockfile 冲突") {
		t.Fatalf("full note not opened in reader: %+v", m.reader)
	}
	if len(m.reports) != initialReports {
		t.Fatalf("viewing memory should not dump static report into transcript: %+v", m.reports)
	}
	sendKey(tea.KeyMsg{Type: tea.KeyEsc})
	if m.reader != nil || m.picker == nil || m.picker.action.Kind != selectorMemoryDetail {
		t.Fatalf("Esc from reader should return to detail selector, got reader=%v picker=%+v", m.reader, m.picker)
	}
	sendKey(tea.KeyMsg{Type: tea.KeyEsc})
	if m.picker == nil || m.picker.action.Kind != selectorMemory {
		t.Fatalf("Esc from detail should return to memory list, got %+v", m.picker)
	}

	// Move to user memory, press 'd' for quick delete confirm, Esc cancels back to list.
	sendKey(tea.KeyMsg{Type: tea.KeyDown})
	sendKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'d'}})
	if m.picker == nil || m.picker.action.Kind != selectorMemoryDelete {
		t.Fatalf("expected delete confirm on 'd', got %+v", m.picker)
	}
	sendKey(tea.KeyMsg{Type: tea.KeyEsc})
	if m.picker == nil || m.picker.action.Kind != selectorMemory || m.picker.Index != 1 {
		t.Fatalf("Esc from delete confirm should return to list at index 1, got %+v", m.picker)
	}

	// Press 'd' again on the focused user memory and confirm deletion.
	sendKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'d'}})
	cmd := sendKey(tea.KeyMsg{Type: tea.KeyEnter})
	if cmd == nil {
		t.Fatal("confirming delete returned nil tea.Cmd")
	}
	cmd()
	if len(client.submitted) != 1 {
		t.Fatalf("submitted=%d, want 1", len(client.submitted))
	}
	got := client.submitted[0]
	if got.Type != protocol.CommandProjectMemory || got.ProjectMemory == nil || got.ProjectMemory.Action != "delete" || got.ProjectMemory.Scope != "user" || got.ProjectMemory.ID != "lang" {
		t.Fatalf("unexpected delete command: %+v", got)
	}
	// Completing the delete operation returns directly to the refreshed memory list without dumping a report.
	if !m.handleMemoryDeleteResult(got.ID, false, "Deleted memory lang") {
		t.Fatal("delete completion was not handled by memory browser")
	}
	if m.picker == nil || m.picker.action.Kind != selectorMemory {
		t.Fatalf("expected memory browser to reopen after delete, got %+v", m.picker)
	}
	if len(m.memory.report.Entries) != 1 || m.memory.report.Entries[0].ID != "note-aaa" {
		t.Fatalf("deleted entry still present in list: %+v", m.memory.report.Entries)
	}
	if len(m.reports) != initialReports {
		t.Fatalf("delete completion should not dump report into transcript: %+v", m.reports)
	}
}
