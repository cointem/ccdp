package compaction

import (
	"strings"
	"testing"

	"ccdp/internal/messages"
)

func TestCutRespectsCompleteToolGroups(t *testing.T) {
	history := []messages.Message{
		{Role: messages.RoleUser, Content: "u1"},
		{Role: messages.RoleAssistant, ToolCalls: []messages.ToolCall{{ID: "c1", Name: "Read"}}},
		{Role: messages.RoleTool, ToolCallID: "c1", Content: "result"},
		{Role: messages.RoleAssistant, Content: "done"},
	}
	if cut := Cut(history, 2, 10000); cut != 1 {
		t.Fatalf("Cut(keep=2) = %d, want 1", cut)
	}
	if cut := Cut(history, 1, 10000); cut != 3 {
		t.Fatalf("Cut(keep=1) = %d, want 3", cut)
	}
}

func TestBuildRestoreSnippetBoundsFiles(t *testing.T) {
	tail := []messages.Message{{
		Role: messages.RoleAssistant,
		ToolCalls: []messages.ToolCall{
			{Name: "Read", Arguments: map[string]any{"file_path": "a.go"}},
			{Name: "Read", Arguments: map[string]any{"path": "b.go"}},
			{Name: "Read", Arguments: map[string]any{"file": "c.go"}},
			{Name: "Read", Arguments: map[string]any{"file_path": "d.go"}},
			{Name: "Read", Arguments: map[string]any{"file_path": "e.go"}},
			{Name: "Read", Arguments: map[string]any{"file_path": "f.go"}},
		},
	}}
	got := BuildRestoreSnippet([]string{"mcp__srv__z", "mcp__srv__a"}, "Tasks:\n- x", tail)
	if !strings.Contains(got, "mcp__srv__a, mcp__srv__z") {
		t.Fatalf("discovered tools not sorted: %s", got)
	}
	if strings.Contains(got, "f.go") || !strings.Contains(got, "e.go") {
		t.Fatalf("expected 5 recently touched files: %s", got)
	}
}

func TestTruncateToTokensEnforcesBudget(t *testing.T) {
	text := strings.Repeat("hello world ", 500)
	truncated := TruncateToTokens(text, 80)
	if !strings.HasPrefix(truncated, "\n[Earlier conversation excerpt truncated") {
		t.Fatalf("missing truncation marker: %q", truncated[:60])
	}
	if len(truncated) >= len(text) {
		t.Fatalf("expected shorter output")
	}
}
