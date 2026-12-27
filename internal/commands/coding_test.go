package commands

import "testing"

func TestCodingCommandsPreserveQuotedSelections(t *testing.T) {
	args, e := ParseLine(`/review --path "dir with spaces/a.go" --message "focus on cancel"`)
	if e != nil {
		t.Fatal(e)
	}
	w, e := ParseCodingWorkflow("review", args[1:])
	if e != nil {
		t.Fatal(e)
	}
	if w.Message != "focus on cancel" || len(w.Paths) != 1 || w.Paths[0] != "dir with spaces/a.go" {
		t.Fatalf("bad selection: %+v", w)
	}
	w, e = ParseCodingWorkflow("rewind", []string{"create", "before", "refactor"})
	if e != nil || w.Action != "create" || w.Message != "before refactor" {
		t.Fatalf("bad create: %+v %v", w, e)
	}
	w, e = ParseCodingWorkflow("rewind", []string{"prepare", "checkpoint-1", "--mode", "both", "--resolve", "a.go=target"})
	if e != nil || w.Resolutions["a.go"] != "target" {
		t.Fatalf("bad resolution: %+v %v", w, e)
	}
	if _, e = ParseCodingWorkflow("review", []string{"--local"}); e == nil {
		t.Fatal("review accepted unknown option")
	}
	if _, e = ParseCodingWorkflow("rewind", []string{"prepare", "checkpoint-1", "--scope", "typo"}); e == nil {
		t.Fatal("silently accepted unknown recovery scope")
	}
}
