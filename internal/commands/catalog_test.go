package commands

import "testing"

func TestDefaultCatalogHasStableCommandSurface(t *testing.T) {
	catalog := Default()
	names := catalog.Names()
	if len(names) != 34 {
		t.Fatalf("default command surface has %d spellings, want 34", len(names))
	}
	for _, removed := range []string{
		"/cost", "/next", "/plan",
		"/index", "/agent-history", "/agent-output", "/status", "/statusline", "/reconnect", "/pwd", "/cd",
		"/pr-comments", "/github", "/commit-push-pr", "/deliver", "/apply", "/merge", "/details",
		"/remove", "/checkpoint", "/add-dir", "/disallowed-dir", "/git", "/providers", "/commands",
		"/parent", "/root", "/stop-tree",
	} {
		if _, ok := catalog.Lookup(removed); ok {
			t.Fatalf("removed %s command is still registered", removed)
		}
	}
	if canonical, ok := catalog.Canonical("/exit"); !ok || canonical != "quit" {
		t.Fatalf("exit alias resolved to %q, %v; want quit", canonical, ok)
	}
	if entry, ok := catalog.Lookup("/config"); !ok || entry.Name != "config" {
		t.Fatalf("config lookup failed: %#v, %v", entry, ok)
	}
	if catalog.ShouldTranscript("permissions", []string{"allow", "Bash:go test"}) {
		t.Fatal("permissions allow should be transient")
	}
	if !catalog.ShouldTranscript("config", nil) {
		t.Fatal("plain config should produce a report")
	}
	if entry, ok := catalog.Lookup("/transcript"); !ok || entry.Name != "transcript" || entry.RejectWhenBusy || entry.Transcript {
		t.Fatalf("transcript should be transient and available while busy: %#v", entry)
	}
	if got := catalog.Suggestions("pen"); len(got) != 1 || got[0] != "pending" {
		t.Fatalf("suggestions = %#v, want pending", got)
	}
	if matched := catalog.Match("model"); len(matched) == 0 || matched[0].Name != "model" {
		t.Fatalf("Match(model) = %#v, want model first", matched)
	}
	if matched := catalog.Match("ex"); len(matched) == 0 || matched[0].Name != "export" {
		t.Fatalf("Match(ex) = %#v, want export first (canonical prefix before alias)", matched)
	}
	if matched := catalog.Match("exit"); len(matched) == 0 || matched[0].Name != "quit" {
		t.Fatalf("Match(exit) = %#v, want quit via exact alias", matched)
	}
	if subs := catalog.MatchSubcommands("sandbox", "add"); len(subs) != 2 || subs[0].Name != "add" {
		t.Fatalf("MatchSubcommands(sandbox, add) = %#v", subs)
	}
}

func TestCatalogOwnsEntrySlices(t *testing.T) {
	aliases := []string{"old"}
	transient := []string{"set"}
	catalog := New([]Entry{{Name: "config", Aliases: aliases, TransientSubcommands: transient}})
	aliases[0] = "mutated"
	transient[0] = "mutated"
	entry, ok := catalog.Lookup("config")
	if !ok || len(entry.Aliases) != 1 || entry.Aliases[0] != "old" || entry.TransientSubcommands[0] != "set" {
		t.Fatalf("catalog entry changed through caller slices: %#v", entry)
	}
	entry.Aliases[0] = "changed"
	entry.TransientSubcommands[0] = "changed"
	again, _ := catalog.Lookup("config")
	if again.Aliases[0] != "old" || again.TransientSubcommands[0] != "set" {
		t.Fatalf("lookup did not return a copy: %#v", again)
	}
}

func TestBusyCommandAdmission(t *testing.T) {
	catalog := Default()
	for _, name := range []string{"compact", "rewind", "resume", "fork", "clear", "reload", "trust", "init"} {
		if entry, ok := catalog.Lookup(name); !ok || !entry.RejectWhenBusy {
			t.Errorf("/%s should be rejected while busy", name)
		}
	}
	for _, name := range []string{"model", "effort", "mode", "pending", "context"} {
		if entry, ok := catalog.Lookup(name); !ok || entry.RejectWhenBusy {
			t.Errorf("/%s should remain available while busy", name)
		}
	}
}
