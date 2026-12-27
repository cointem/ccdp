package projectmemory

import (
	"fmt"
	"strings"
	"testing"

	"ccdp/internal/session"
)

func TestMemoryHistoryEligibilityAndSteeredCorrections(t *testing.T) {
	var rows []session.Record
	add := func(e session.Event) { rows = append(rows, session.Record{Seq: uint64(len(rows) + 1), Event: e}) }
	settings := session.Settings{Workspace: "/project", ProjectMemoryEnabled: false, MemoryHistory: true}
	add(&session.SettingsChanged{Settings: settings})
	for n := 1; n <= 3; n++ {
		id := fmt.Sprintf("turn-%d", n)
		add(&session.InputQueued{InputID: id, Text: "old preference"})
		add(&session.InputDelivered{InputID: id, TurnID: id})
		add(&session.TurnStarted{TurnID: id})
		if n == 2 {
			add(&session.InputQueued{InputID: "steer", Text: "Correction: use the new preference."})
			add(&session.InputDelivered{InputID: "steer", TurnID: id})
		}
		if n < 3 {
			add(&session.TurnFinished{TurnID: id, Outcome: "success"})
		}
		settings.ProjectMemoryEnabled = true
		add(&session.SettingsChanged{Settings: settings})
	}
	turns, _ := SelectHistoryTurns(rows, 0, true, func(w string) bool { return w == "/project" })
	if len(turns) != 1 || turns[0].ID != "turn-2" || !strings.Contains(turns[0].Text, "Correction:") {
		t.Fatalf("off/incomplete turns included or steer lost: %+v", turns)
	}
	add(&session.ConversationRewound{})
	turns, _ = SelectHistoryTurns(rows, 0, true, func(string) bool { return true })
	if len(turns) != 0 {
		t.Fatal("rewound history extracted")
	}
}
