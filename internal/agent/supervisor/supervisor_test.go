package supervisor

import (
	"encoding/json"
	"testing"

	"ccdp/internal/protocol"
)

func TestResolveChildTaskAndEncodePage(t *testing.T) {
	task, err := ResolveChildTask(ChildTask{})
	if err != nil || task.Role != "worker" || task.WorkspaceMode != "shared" || task.ContextMode != "fork" {
		t.Fatalf("unexpected defaults: %+v err=%v", task, err)
	}
	if _, err := ResolveChildTask(ChildTask{Role: "invalid"}); err == nil {
		t.Fatal("expected error for invalid role")
	}
	raw, err := EncodeAgentTextPage(protocol.AgentReadPage{AgentID: "a1", View: "result"}, AgentReadCursor{Agent: "a1", View: "result"}, "hello world", false, 512)
	if err != nil {
		t.Fatal(err)
	}
	var page protocol.AgentReadPage
	if err := json.Unmarshal([]byte(raw), &page); err != nil || page.Text != "hello world" || page.More {
		t.Fatalf("unexpected encoded page: %+v err=%v", page, err)
	}
}
