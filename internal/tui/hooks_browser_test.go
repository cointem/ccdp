package tui

import (
	"encoding/json"
	"strings"
	"testing"

	"ccdp/internal/protocol"
	tea "github.com/charmbracelet/bubbletea"
)

func TestHooksBrowserInteractiveNavigation(t *testing.T) {
	m := NewWithClient(nil, "", false)
	t.Cleanup(m.watchCancel)
	m.width = 90
	m.height = 24

	payload, err := json.Marshal(protocol.HooksReport{
		Events: []protocol.HookEventView{
			{
				Name:        "UserPromptSubmit",
				Description: "Before a user prompt is sent to the model",
			},
			{
				Name:        "PreToolUse",
				Description: "Before a tool executes",
				Hooks: []protocol.HookSpecView{
					{Matcher: "Bash|Write", Command: "./guard.sh", Timeout: 30, Source: "project"},
				},
			},
			{
				Name:        "Stop",
				Description: "When a turn is about to finish",
				Hooks: []protocol.HookSpecView{
					{Command: "osascript -e 'display notification \"done\"'", Source: "user"},
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	m.applyQueryReport(queryReportMsg{
		commandID: "cmd-hooks",
		report:    protocol.QueryReport{Kind: protocol.QueryHooks, Text: string(payload)},
	})

	if m.picker == nil || m.picker.action.Kind != selectorHooks {
		t.Fatalf("expected interactive hooks browser to open, got picker=%+v", m.picker)
	}
	if len(m.reports) != 0 {
		t.Fatalf("interactive /hooks browser should not dump static text into transcript reports: %+v", m.reports)
	}

	view := sanitizeANSI(m.renderHooksBrowser())
	for _, want := range []string{"Hook events", "3 events · 2 with hooks", "UserPromptSubmit", "PreToolUse", "1 hook", "Enter to open · Esc to go back"} {
		if !strings.Contains(view, want) {
			t.Fatalf("event list view missing %q:\n%s", want, view)
		}
	}

	// Move down to PreToolUse and press Enter to open its detail view.
	m.handlePickerKey(tea.KeyMsg{Type: tea.KeyDown})
	if m.picker.hooks.eventIndex != 1 {
		t.Fatalf("eventIndex = %d, want 1", m.picker.hooks.eventIndex)
	}
	m.handlePickerKey(tea.KeyMsg{Type: tea.KeyEnter})
	if !m.picker.hooks.inDetail {
		t.Fatal("Enter did not open event detail view")
	}

	detailView := sanitizeANSI(m.renderHooksBrowser())
	for _, want := range []string{"PreToolUse · 1 hook", "./guard.sh", "matcher: Bash|Write", "source: project", "timeout: 30s", "Esc to go back"} {
		if !strings.Contains(detailView, want) {
			t.Fatalf("detail view missing %q:\n%s", want, detailView)
		}
	}

	// First Esc returns to the Hook events list.
	m.handlePickerKey(tea.KeyMsg{Type: tea.KeyEsc})
	if m.picker == nil || m.picker.hooks.inDetail {
		t.Fatalf("first Esc should return to event list, got picker=%+v", m.picker)
	}

	// Second Esc closes the browser.
	m.handlePickerKey(tea.KeyMsg{Type: tea.KeyEsc})
	if m.picker != nil {
		t.Fatalf("second Esc should close hooks browser, got picker=%+v", m.picker)
	}
}
