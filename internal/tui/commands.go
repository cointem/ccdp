package tui

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"

	tea "github.com/charmbracelet/bubbletea"

	"ccdp/internal/commands"
	"ccdp/internal/permissions"
	"ccdp/internal/protocol"
)

// commandCatalog is the one source of command metadata. The autocomplete
// list is derived from it, so command parsing never depends on rendered help.
var commandCatalog = commands.Default()

var commandNames = commandCatalog.Names()

// isSlashCommand admits only known commands with parseable arguments. A slash
// prefix alone also occurs in source comments and paths; those remain literal
// messages, including their whitespace and any attached images.
func (m *Model) isSlashCommand(text string) bool {
	text = strings.TrimSpace(text)
	if !strings.HasPrefix(text, "/") || strings.HasPrefix(text, "//") {
		return false
	}
	name := text[1:]
	if end := strings.IndexFunc(name, unicode.IsSpace); end >= 0 {
		name = name[:end]
	}
	if canonical, ok := commandCatalog.Canonical(name); ok {
		// /goal intentionally accepts literal prose with unmatched quotes.
		if canonical == "goal" {
			return true
		}
	} else if m.findCustomCommand(name) == nil {
		return false
	}
	_, err := commands.ParseLine(text)
	return err == nil
}

// runCommand executes a slash command entered in the input box. Commands that
// need the tea runtime (e.g. quitting) return a tea.Cmd alongside the model.
func (m *Model) runCommand(text string) (tea.Model, tea.Cmd) {
	// Goal objectives are literal prose, including unmatched quotes and paths.
	trimmed := strings.TrimSpace(text)
	if prefix := strings.Fields(trimmed); len(prefix) > 0 && strings.EqualFold(prefix[0], "/goal") {
		return m.runGoalCommand(strings.TrimSpace(trimmed[len(prefix[0]):]))
	}
	fields, err := commands.ParseLine(text)
	if err != nil {
		m.pushLog("error", "command parse failed: "+err.Error())
		return m, nil
	}
	if len(fields) == 0 {
		return m, nil
	}
	cmd := strings.ToLower(strings.TrimPrefix(fields[0], "/"))
	args := fields[1:]
	if canonical, ok := commandCatalog.Canonical(cmd); ok {
		cmd = canonical
	}
	if m.routing != nil && m.sessionID != m.routing.rootID {
		switch cmd {
		case "pending", "tasks", "agents", "agent", "transcript", "help", "context", "quit":
		default:
			m.pushStatus("this command belongs to the main session; use /agent root first")
			return m, nil
		}
	}
	if entry, ok := commandCatalog.Lookup(cmd); ok && m.busy && entry.RejectWhenBusy {
		m.pushStatus("/" + entry.Name + " is unavailable while the agent is busy")
		return m, nil
	}

	switch cmd {
	case "pending":
		return m, m.openPendingDecision()
	case "tasks":
		m.tasksVisible = !m.tasksVisible
		return m, nil
	case "agents":
		return m, m.loadAgentCatalog(true)
	case "agent":
		return m, m.runAgentCommand(args)
	case "transcript":
		if len(args) != 0 {
			m.pushLog("error", "usage: /transcript (open the full read-only transcript)")
			return m, nil
		}
		return m, m.openTranscriptReader()
	case "help", "?":
		help := commandCatalog.Help()
		if names := m.customCommandNames(); len(names) > 0 {
			help += "\nLoaded custom commands: /" + strings.Join(names, ", /") + "\n"
		}
		m.pushLog("system", help)

	case "clear":
		return m, m.submitCommand(protocol.Command{Type: protocol.CommandClearConversation}, "history clear submitted")

	case "compact":
		return m, m.submitCommand(protocol.Command{Type: protocol.CommandCompact}, "compacting…")

	case "context":
		if len(args) != 0 {
			m.pushLog("error", "usage: /context")
			return m, nil
		}
		m.pushLog("system", m.renderContext())
		m.showContextDetail = true
		return m, nil

	case "mcp":
		return m, m.runQuery(protocol.QueryMCP, "MCP report requested")

	case "hooks":
		return m, m.runQuery(protocol.QueryHooks, "hooks report requested")

	case "init":
		if len(args) != 0 {
			m.pushLog("error", "usage: /init")
			return m, nil
		}
		return m, m.submitCommand(protocol.Command{Type: protocol.CommandInit, Init: &protocol.InitCommand{}}, "project instructions request submitted")

	case "mode":
		if len(args) == 0 {
			descriptions := map[permissions.Mode]string{
				permissions.ModeAuto:   "在已授权环境内自动执行开发任务",
				permissions.ModeManual: "文件修改与非只读命令前逐次确认",
			}
			options := make([]SelectorOption, len(permissions.ValidModes))
			selected := 0
			for i, mode := range permissions.ValidModes {
				if mode == m.mode {
					selected = i
				}
				options[i] = SelectorOption{ID: string(mode), Label: string(mode), Description: descriptions[mode],
					Current: mode == m.mode}
			}
			return m, m.startSelectorAt("选择审批模式", options, selected, true, selectorAction{Kind: selectorMode})
		}
		mode, err := permissions.ParseMode(args[0])
		if err != nil {
			m.pushLog("error", err.Error())
			return m, nil
		}
		policy := m.permissionPolicy()
		policy.Mode = string(mode)
		return m, m.submitCommand(protocol.Command{Type: protocol.CommandSetPermissionPolicy,
			PermissionPolicy: &protocol.SetPermissionPolicy{Policy: policy}}, "permission mode → "+string(mode))

	case "effort", "verbosity":
		if len(args) == 0 {
			return m, m.startGenerationSelector(cmd)
		}
		if len(args) != 1 {
			if cmd == "effort" {
				m.pushLog("error", "usage: /effort <none|minimal|low|medium|high|xhigh|max>")
			} else {
				m.pushLog("error", "usage: /"+cmd+" <value|default>")
			}
			return m, nil
		}
		value := args[0]
		if cmd == "verbosity" && value == "default" {
			value = ""
		}
		g := &protocol.SetGeneration{}
		if cmd == "effort" {
			g.ReasoningEffort = &value
		} else {
			g.Verbosity = &value
		}
		return m, m.submitCommand(protocol.Command{Type: protocol.CommandSetGeneration, Generation: g}, cmd+" updated")
	case "model":
		if len(args) == 0 {
			models := m.availableModels()
			selected := 0
			currentModel := m.modelName
			if m.hasSnapshot && m.snapshot.Settings.Model.Model != "" {
				currentModel = m.snapshot.Settings.Model.Model
			}
			for i, model := range models {
				if model == currentModel {
					selected = i
					break
				}
			}
			options := make([]SelectorOption, len(models))
			for i, model := range models {
				options[i] = SelectorOption{ID: model, Label: model, Current: model == currentModel}
			}
			return m, m.startSelectorAt("选择模型", options, selected, true, selectorAction{Kind: selectorModel})
		}
		return m, m.submitCommand(protocol.Command{Type: protocol.CommandSetModel,
			Model: &protocol.SetModel{Model: args[0]}}, "model → "+args[0])

	case "sandbox":
		if len(args) == 0 {
			runtime := protocol.SandboxRuntimeView{}
			if m.hasSnapshot {
				runtime = m.snapshot.SandboxRuntime
			}
			m.pushLog("system", formatSandboxPolicy(m.workspace, m.sandboxPolicy(), runtime))
			return m, m.runQuery(protocol.QueryDoctor, "Seatbelt diagnostics requested")
		}
		switch args[0] {
		case "revoke":
			if len(args) == 2 && args[1] == "all" {
				return m, m.submitCommand(protocol.Command{Type: protocol.CommandRevokeCapabilities,
					RevokeCapabilities: &protocol.RevokeCapabilities{All: true}}, "revoking session sandbox capabilities…")
			}
		case "add":
			if m.busy {
				m.pushStatus("/sandbox add is unavailable while the agent is busy")
				return m, nil
			}
			readOnly := false
			directory := ""
			switch {
			case len(args) == 2:
				directory = args[1]
			case len(args) == 3 && args[1] == "--read-only":
				readOnly = true
				directory = args[2]
			}
			if strings.TrimSpace(directory) == "" {
				m.pushLog("error", "usage: /sandbox add [--read-only] <directory>")
				return m, nil
			}
			if m.client == nil {
				m.pushLog("error", "/sandbox add requires a session protocol")
				return m, nil
			}
			policy := m.sandboxPolicy()
			if readOnly {
				policy.AdditionalDirectories = removeString(policy.AdditionalDirectories, directory)
				if !containsString(policy.AdditionalReadOnlyDirectories, directory) {
					policy.AdditionalReadOnlyDirectories = append(policy.AdditionalReadOnlyDirectories, directory)
				}
			} else {
				policy.AdditionalReadOnlyDirectories = removeString(policy.AdditionalReadOnlyDirectories, directory)
				if !containsString(policy.AdditionalDirectories, directory) {
					policy.AdditionalDirectories = append(policy.AdditionalDirectories, directory)
				}
			}
			label := "additional writable directory change submitted"
			if readOnly {
				label = "additional read-only directory change submitted"
			}
			return m, m.submitCommand(protocol.Command{Type: protocol.CommandSetSandboxPolicy,
				SandboxPolicy: &protocol.SetSandboxPolicy{Policy: policy}}, label)
		case "deny":
			if m.busy {
				m.pushStatus("/sandbox deny is unavailable while the agent is busy")
				return m, nil
			}
			if len(args) != 2 || strings.TrimSpace(args[1]) == "" {
				m.pushLog("error", "usage: /sandbox deny <directory>")
				return m, nil
			}
			if m.client == nil {
				m.pushLog("error", "/sandbox deny requires a session protocol")
				return m, nil
			}
			policy := m.sandboxPolicy()
			if !containsString(policy.DisallowedDirectories, args[1]) {
				policy.DisallowedDirectories = append(policy.DisallowedDirectories, args[1])
			}
			return m, m.submitCommand(protocol.Command{Type: protocol.CommandSetSandboxPolicy,
				SandboxPolicy: &protocol.SetSandboxPolicy{Policy: policy}}, "disallowed directory change submitted")
		}
		m.pushLog("error", "usage: /sandbox [add [--read-only] <directory> | deny <directory> | revoke all]")
		return m, nil

	case "rewind":
		if m.hasSnapshot && m.snapshot.Goal != nil && m.snapshot.Goal.Status == protocol.GoalActive {
			m.pushStatus("/rewind is unavailable while a goal is active; pause or stop /goal first")
			return m, nil
		}
		if len(args) == 0 {
			return m, m.runQuery(protocol.QueryRewind, "正在加载回退历史…")
		}
		if args[0] == "list" || args[0] == "create" || args[0] == "prepare" || args[0] == "apply" || args[0] == "recover" {
			workflow, err := commands.ParseCodingWorkflow(cmd, args)
			if err != nil {
				m.pushLog("error", err.Error())
				return m, nil
			}
			return m, m.submitCommand(protocol.Command{Type: protocol.CommandRunWorkflow, Workflow: &workflow}, "recovery workflow submitted")
		}

		n, err := strconv.Atoi(args[0])
		if err != nil || n < 0 {
			m.pushLog("error", "usage: /rewind [list | create [summary] | prepare <id> | apply <plan> | recover <plan> | <n>]")
			return m, nil
		}
		return m, m.submitCommand(protocol.Command{Type: protocol.CommandRewindConversation,
			Rewind: &protocol.RewindConversation{Count: n}}, fmt.Sprintf("rewinding to message %d…", n))

	case "fork":
		// /fork [n] — branch a new session from message n (pi's session tree).
		// No argument forks the whole history; the abandoned direction is
		// summarized by the model into the new session.
		n := -1
		if len(args) > 0 {
			v, err := strconv.Atoi(args[0])
			if err != nil || v < 0 {
				m.pushLog("error", "usage: /fork [n] (branch from message n; no arg = full copy)")
				return m, nil
			}
			n = v
		}
		return m, m.submitCommand(protocol.Command{Type: protocol.CommandFork,
			Fork: &protocol.Fork{Count: n}}, "forking session…")

	case "review":
		workflow, err := commands.ParseCodingWorkflow(cmd, args)
		if err != nil {
			m.pushLog("error", err.Error())
			return m, nil
		}
		return m, m.submitCommand(protocol.Command{Type: protocol.CommandRunWorkflow, Workflow: &workflow}, "/"+cmd)

	case "export":
		if len(args) > 1 {
			m.pushLog("error", "usage: /export [path]")
			return m, nil
		}
		path := ""
		if len(args) > 0 {
			path = args[0]
		}
		return m, m.submitCommand(protocol.Command{Type: protocol.CommandExport,
			Export: &protocol.ExportCommand{Path: path}}, "export request submitted")

	case "diff":
		m.pushStatus("loading diff…")
		return m, m.runDiff(args)

	case "skills":
		return m, m.runQuery(protocol.QuerySkills, "skills report requested")

	case "resume":
		// No argument → interactive picker over saved sessions.
		if len(args) == 0 {
			return m, m.startResumePicker()
		}
		return m, m.openResumeSession(args[0])

	case "config":
		if len(args) != 0 {
			m.pushLog("error", "usage: /config (use /model, /mode, /effort, or /verbosity to change settings)")
			return m, nil
		}
		return m, m.runQuery(protocol.QueryConfig, "configuration report requested")

	case "doctor":
		return m, m.runQuery(protocol.QueryDoctor, "diagnostics report requested")

	case "permissions":
		if len(args) == 0 {
			return m, m.runQuery(protocol.QueryPermissions, "permission report requested")
		}
		// /permissions allow|deny|remove <rule>
		switch args[0] {
		case "allow", "deny":
			if len(args) < 2 {
				m.pushLog("error", "usage: /permissions allow|deny <rule> (e.g. Bash:git status)")
				return m, nil
			}
			rule := strings.Join(args[1:], " ")
			if err := permissions.ValidatePermissionRule(args[0], rule); err != nil {
				m.pushLog("error", err.Error())
				return m, nil
			}
			if m.client == nil {
				m.pushLog("error", "/permissions requires a session protocol")
				return m, nil
			}
			policy := m.permissionPolicy()
			if args[0] == "allow" {
				if !containsString(policy.AlwaysAllow, rule) {
					policy.AlwaysAllow = append(policy.AlwaysAllow, rule)
				}
			} else if !containsString(policy.AlwaysDeny, rule) {
				policy.AlwaysDeny = append(policy.AlwaysDeny, rule)
			}
			return m, m.submitCommand(protocol.Command{Type: protocol.CommandSetPermissionPolicy,
				PermissionPolicy: &protocol.SetPermissionPolicy{Policy: policy}}, "permission rule change submitted")
		case "remove":
			if len(args) < 3 {
				m.pushLog("error", "usage: /permissions remove <allow|deny> <rule>")
				return m, nil
			}
			rule := strings.Join(args[2:], " ")
			if m.client == nil {
				m.pushLog("error", "/permissions requires a session protocol")
				return m, nil
			}
			policy := m.permissionPolicy()
			if args[1] == "allow" {
				policy.AlwaysAllow = removeString(policy.AlwaysAllow, rule)
			} else if args[1] == "deny" {
				policy.AlwaysDeny = removeString(policy.AlwaysDeny, rule)
			} else {
				m.pushLog("error", "usage: /permissions remove <allow|deny> <rule>")
				return m, nil
			}
			return m, m.submitCommand(protocol.Command{Type: protocol.CommandSetPermissionPolicy,
				PermissionPolicy: &protocol.SetPermissionPolicy{Policy: policy}}, "permission rule change submitted")
		default:
			m.pushLog("error", "usage: /permissions [allow|deny|remove <rule>]")
		}

	case "memory":
		if len(args) == 0 {
			return m, m.runQuery(protocol.QueryMemory, "memory report requested")
		}
		p := &protocol.ProjectMemoryCommand{}
		switch strings.ToLower(args[0]) {
		case "on", "off", "readonly":
			if len(args) == 1 {
				p.Action = map[string]string{"on": "enable", "off": "disable", "readonly": "readonly"}[strings.ToLower(args[0])]
			}
		case "consolidate":
			if len(args) == 1 {
				p.Action = "consolidate"
			} else if len(args) == 2 && args[1] == "--dry-run" {
				p.Action, p.DryRun = "consolidate", true
			}
		case "history":
			if len(args) == 2 && (args[1] == "on" || args[1] == "off") {
				p.Action = "history-" + args[1]
			}
		case "extract":
			if len(args) <= 2 {
				p.Action = "extract"
				if len(args) == 2 {
					p.ID = args[1]
				}
			}
		case "read", "delete":
			if len(args) == 2 {
				p.Action, p.ID = strings.ToLower(args[0]), args[1]
			}
		case "search":
			if len(args) > 1 {
				p.Action, p.Query = "search", strings.Join(args[1:], " ")
			}
		case "save":
			rest := args[1:]
			if len(rest) > 0 && rest[0] == "--user" {
				p.Scope = "user"
				rest = rest[1:]
			}
			if len(rest) > 0 {
				p.Action, p.Body = "save", strings.Join(rest, " ")
			}
		case "edit":
			if len(args) > 2 {
				old, replacement, ok := strings.Cut(strings.Join(args[2:], " "), "|")
				if ok {
					p.Action, p.ID, p.OldText, p.NewText = "edit", args[1], strings.TrimSpace(old), strings.TrimSpace(replacement)
				}
			}
		}
		if p.Action != "extract" {
			if scope, id, ok := strings.Cut(p.ID, ":"); ok {
				p.Scope, p.ID = scope, id
			}
		}
		if p.Action != "" {
			return m, m.submitCommand(protocol.Command{Type: protocol.CommandProjectMemory, ProjectMemory: p}, "memory command submitted")
		}
		m.pushLog("error", "usage: /memory [on|readonly|off|read <id>|search <text>|save [--user] <text>|edit <id> <old> | <new>|delete <id>|consolidate [--dry-run]|history on|off|extract [session-id]]")
		return m, nil

	case "reload":
		if len(args) != 0 {
			m.pushLog("error", "usage: /reload")
			return m, nil
		}
		return m, m.submitCommand(protocol.Command{Type: protocol.CommandReloadSettings,
			Reload: &protocol.ReloadCommand{}}, "settings reload submitted")

	case "trust":
		if len(args) > 1 || (len(args) == 1 && !strings.EqualFold(args[0], "revoke") && !strings.EqualFold(args[0], "untrust")) {
			m.pushLog("error", "usage: /trust [revoke]")
			return m, nil
		}
		revoke := len(args) == 1
		return m, m.submitCommand(protocol.Command{Type: protocol.CommandTrustProject,
			TrustProject: &protocol.TrustProjectCommand{Revoke: revoke}}, "project trust change submitted")

	case "quit", "exit":
		return m, m.requestQuit()

	default:
		// User-defined slash commands (markdown templates).
		if cc := m.findCustomCommand(cmd); cc != nil {
			return m, m.runCustomCommand(cc, args)
		}
		m.pushLog("error", "unknown command /"+cmd+" (try /help)")
	}
	return m, nil
}

// runDiff requests a read-only git diff through the typed external-command
// protocol. Provider-side policy, sandboxing and execution remain authoritative
// for workspace data; the TUI never shells out directly.
func (m *Model) runDiff(paths []string) tea.Cmd {
	args := []string{"diff"}
	if len(paths) > 0 {
		args = append(args, "--")
		args = append(args, paths...)
	}
	return m.submitCommand(protocol.Command{Type: protocol.CommandExternal,
		External: &protocol.ExternalCommand{Program: "git", Args: args}}, "diff request submitted")
}

// startResumePicker opens the interactive saved-session selector.
func (m *Model) startResumePicker() tea.Cmd {
	if m.ag == nil {
		m.pushLog("error", "resume requires an agent session opener")
		return nil
	}
	sessions, issues, err := m.savedSessions()
	if err != nil {
		m.pushLog("error", err.Error())
		return nil
	}
	if len(sessions) == 0 {
		if note := sessionListIssuesNote(issues); note != "" {
			m.pushLog("system", "no saved sessions could be resumed\n"+note)
		} else {
			m.pushLog("system", "no saved sessions to resume")
		}
		return nil
	}
	lines := make([]string, 0, len(sessions))
	for _, s := range sessions {
		title := s.Title
		if title == "" {
			title = "(no user message)"
		}
		lines = append(lines, fmt.Sprintf("%s  %s\n    %s  (%d messages)",
			s.ID, s.UpdatedAt.Format("2006-01-02 15:04"), title, len(s.History)))
	}
	options := make([]SelectorOption, len(sessions))
	for i, s := range sessions {
		options[i] = SelectorOption{ID: s.ID, Label: lines[i]}
	}
	return m.startSelectorAt("恢复历史会话", options, 0, true, selectorAction{Kind: selectorResume})
}

// renderContext visualizes how much of the model's context window the session
// currently occupies. It uses only authoritative numbers: the runtime's live
// context estimate and window, plus cumulative request accounting. It never
// invents a per-section (system/tools/messages) split, which the runtime does
// not track, and it shows proportion as a bar rather than a printed percentage.
func (m *Model) renderContext() string {
	model, usage := m.modelName, m.usage
	window, used := 0, usage.InputTokens+usage.OutputTokens
	if m.hasSnapshot {
		model = m.snapshot.Settings.Model.Model
		usage = m.snapshot.Usage
		window = m.snapshot.Settings.ContextWindow
		used = m.snapshot.ContextUsedTokens
	}
	if used < 0 {
		used = 0
	}
	var b strings.Builder
	b.WriteString("Context (model " + model + "):\n")
	if window > 0 {
		free := max(0, window-used)
		b.WriteString(fmt.Sprintf("  window:  %s tokens\n", formatContextTokens(window)))
		b.WriteString(fmt.Sprintf("  in use:  %s tokens  %s\n", formatContextTokens(used), contextBar(used, window)))
		b.WriteString(fmt.Sprintf("  free:    %s tokens\n", formatContextTokens(free)))
	} else {
		b.WriteString("  window:  unknown (model reported no limit)\n")
		b.WriteString(fmt.Sprintf("  in use:  %s tokens\n", formatContextTokens(used)))
	}
	b.WriteString("\n  Cumulative this session:\n")
	b.WriteString(fmt.Sprintf("    input:   %d\n", usage.InputTokens))
	b.WriteString(fmt.Sprintf("    output:  %d\n", usage.OutputTokens))
	if usage.CachedTokens > 0 {
		b.WriteString(fmt.Sprintf("    cached:  %d\n", usage.CachedTokens))
	}
	b.WriteString(fmt.Sprintf("    turns:   %d\n", usage.TurnCount))
	return b.String()
}

// contextBar draws a fixed-width proportion bar. Any non-zero use fills at
// least one cell so a nearly empty window is still visibly non-empty, and the
// bar saturates at the window rather than overflowing past it.
func contextBar(used, window int) string {
	if window <= 0 {
		return ""
	}
	const cells = 20
	filled := 0
	if used > 0 {
		filled = (used*cells + window - 1) / window
	}
	filled = min(cells, filled)
	return "[" + strings.Repeat("#", filled) + strings.Repeat("-", cells-filled) + "]"
}

// pushLog appends a message from the local UI (not the agent).
func (m *Model) pushLog(kind, text string) {
	m.addReport(historyCell{kind: kind, text: text})
	m.render()
	m.followOutput = true
	m.viewport.GotoBottom()
}

func formatSandboxPolicy(workspace string, policy protocol.SandboxPolicy, runtime protocol.SandboxRuntimeView) string {
	if workspace == "" {
		workspace = "(unavailable)"
	}
	list := func(values []string) string {
		if len(values) == 0 {
			return "(none)"
		}
		return "\n  - " + strings.Join(values, "\n  - ")
	}
	network := "enabled"
	if runtime.NetworkProxy != "" {
		network += " via trusted proxy " + runtime.NetworkProxy
	}
	grants := make([]string, 0, len(runtime.SessionGrants))
	for _, grant := range runtime.SessionGrants {
		grants = append(grants, formatApprovalCapability(grant))
	}
	status := "stable"
	if runtime.RevocationPending {
		status = "project execution quarantined; chat, saved outputs and cleanup remain available"
	} else if runtime.ExternalExecutionPossible {
		status = "local process descendants may retain an older Seatbelt policy; revoke/tighten may fail closed"
	}
	if runtime.State != "" {
		status = runtime.State + "; " + status
	}
	if runtime.Detail != "" {
		status += "; " + runtime.Detail
	}
	return fmt.Sprintf("Confirmed sandbox policy (revision %d)\nEnvironment: %s\nWorkspace: %s\nScratch/cache: %s\nAdditional writable roots:%s\nAdditional read-only roots:%s\nDenied roots:%s\nNetwork: %s\nSession-only grants:%s\nRuntime status: %s",
		policy.Revision, runtime.EnvironmentID, workspace, runtime.ScratchDir, list(policy.AdditionalDirectories),
		list(policy.AdditionalReadOnlyDirectories), list(policy.DisallowedDirectories), network, list(grants), status)
}
