package tui

import (
	"fmt"

	"ccdp/internal/protocol"
	tea "github.com/charmbracelet/bubbletea"
)

func (m *Model) openHooksBrowser(report protocol.HooksReport) {
	m.hooksEvents = append([]protocol.HookEventView(nil), report.Events...)
	withHooks := 0
	options := make([]SelectorOption, 0, len(m.hooksEvents))
	for _, ev := range m.hooksEvents {
		badge := ""
		if n := len(ev.Hooks); n > 0 {
			withHooks++
			badge = fmt.Sprintf("  %d %s", n, hookCountWord(n))
		}
		label := sanitizeANSI(ev.Name) + badge
		if ev.Description != "" {
			label += "\n" + sanitizeANSI(ev.Description)
		}
		options = append(options, SelectorOption{ID: ev.Name, Label: label})
	}
	title := fmt.Sprintf("Hook events (%d events · %d with hooks)", len(m.hooksEvents), withHooks)
	m.startSelectorAt(title, options, 0, true, selectorAction{Kind: selectorHooks})
}

func (m *Model) openHooksEventDetail(eventName string) tea.Cmd {
	var ev protocol.HookEventView
	found := false
	for _, item := range m.hooksEvents {
		if item.Name == eventName {
			ev, found = item, true
			break
		}
	}
	if !found {
		return nil
	}
	var options []SelectorOption
	if len(ev.Hooks) == 0 {
		options = []SelectorOption{
			{
				ID: "empty", Disabled: true,
				Label: fmt.Sprintf("No hooks configured for %s\n~/.ccdp/config.json (user) · .ccdp/settings.json (project)\n{\"hooks\": {\"%s\": [\"./your-hook.sh\"]}}", ev.Name, ev.Name),
			},
			{ID: "back", Label: "← Back to hook events"},
		}
	} else {
		for i, spec := range ev.Hooks {
			matcher := spec.Matcher
			if matcher == "" {
				matcher = "*"
			}
			source := spec.Source
			if source == "" {
				source = "user"
			}
			timeout := 60
			if spec.Timeout > 0 {
				timeout = spec.Timeout
			}
			meta := fmt.Sprintf("matcher: %s · source: %s · timeout: %ds", matcher, source, timeout)
			options = append(options, SelectorOption{
				ID:       fmt.Sprintf("hook-%d", i),
				Label:    sanitizeANSI(spec.Command) + "\n" + meta,
				Disabled: true,
			})
		}
		options = append(options, SelectorOption{ID: "back", Label: "← Back to hook events"})
	}
	title := fmt.Sprintf("%s · %d %s", sanitizeANSI(ev.Name), len(ev.Hooks), hookCountWord(len(ev.Hooks)))
	return m.startSelectorAt(title, options, 0, true, selectorAction{Kind: selectorHooksDetail})
}

func hookCountWord(n int) string {
	if n == 1 {
		return "hook"
	}
	return "hooks"
}
