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

func TestExtractionAndConsolidationSchemasAndFenceUnwrap(t *testing.T) {
	// Verify both schemas satisfy strict JSON Schema rules (additionalProperties=false and all properties required).
	var checkStrict func(path string, node map[string]any)
	checkStrict = func(path string, node map[string]any) {
		if typ, _ := node["type"].(string); typ == "object" {
			if ap, ok := node["additionalProperties"].(bool); !ok || ap {
				t.Fatalf("%s missing additionalProperties=false", path)
			}
			props, _ := node["properties"].(map[string]any)
			req, _ := node["required"].([]string)
			reqSet := map[string]bool{}
			for _, k := range req {
				reqSet[k] = true
			}
			for k, child := range props {
				if !reqSet[k] {
					t.Fatalf("%s property %q missing from required", path, k)
				}
				if sub, ok := child.(map[string]any); ok {
					checkStrict(path+"."+k, sub)
				}
			}
		}
		if items, ok := node["items"].(map[string]any); ok {
			checkStrict(path+"[]", items)
		}
	}
	checkStrict("extraction", ExtractionSchema())
	checkStrict("consolidation", ConsolidationSchema())

	pending := []HistoryTurn{{ID: "turn-1", Text: "USER: always run go test -race\n"}}
	fencedExtraction := "```json\n{\"notes\":[{\"id\":\"\",\"turn_id\":\"turn-1\",\"title\":\"Race tests\",\"kind\":\"feedback\",\"body\":\"Always run ```go test -race```.\"}]}\n```"
	notes, err := ParseExtraction(fencedExtraction, pending)
	if err != nil || len(notes) != 1 || notes[0].Title != "Race tests" {
		t.Fatalf("fenced extraction failed: notes=%+v err=%v", notes, err)
	}
	if _, err := ParseExtraction("Here is the JSON:\n"+fencedExtraction, pending); err == nil {
		t.Fatal("expected prose before fenced extraction to be rejected")
	}
	if _, err := ParseExtraction(fencedExtraction+"\nextra", pending); err == nil {
		t.Fatal("expected trailing prose after fenced extraction to be rejected")
	}

	fencedConsolidation := "```json\n{\"merges\":[],\"updates\":[{\"id\":\"n1\",\"title\":\"T\",\"kind\":\"project\",\"body\":\"Updated\"}],\"retires\":[]}\n```"
	plan, err := ParseConsolidation(fencedConsolidation)
	if err != nil || len(plan.Updates) != 1 || plan.Updates[0].ID != "n1" {
		t.Fatalf("fenced consolidation failed: plan=%+v err=%v", plan, err)
	}
	if _, err := ParseConsolidation("{\"merges\":[],\"updates\":[],\"retires\":[],\"unknown\":1}"); err == nil {
		t.Fatal("expected unknown field in consolidation to be rejected")
	}
}
