package hooks

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestHookRunFreezesContextBeforePayloadMutation(t *testing.T) {
	first := t.TempDir()
	second := t.TempDir()
	if err := os.WriteFile(filepath.Join(first, "message"), []byte(`{"additionalContext":"first workspace"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(second, "message"), []byte(`{"additionalContext":"second workspace"}`), 0600); err != nil {
		t.Fatal(err)
	}
	m := NewManager(Config{EventPreToolUse: []HookSpec{{Command: "cat message"}}}, Options{SessionID: "s1", Workspace: first, Mode: "manual"})
	out := m.Run(context.Background(), EventPreToolUse, func(*Input) { m.SetContext("s2", second, "auto") })
	if out.AdditionalContext != "first workspace" {
		t.Fatalf("hook observed mutated context: %+v", out)
	}
	out = m.Run(context.Background(), EventPreToolUse, nil)
	if out.AdditionalContext != "second workspace" {
		t.Fatalf("subsequent hook did not observe updated context: %+v", out)
	}
}
