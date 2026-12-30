package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"sort"
	"strings"

	"ccdp/internal/config"
	"ccdp/internal/goal"
	"ccdp/internal/hooks"
	"ccdp/internal/mcp"
	"ccdp/internal/messages"
	"ccdp/internal/permissions"
	"ccdp/internal/protocol"
	"ccdp/internal/session"
	"ccdp/internal/session/archive"
	"ccdp/internal/skills"
)

// queryRuntimeSnapshot is the read-only boundary for typed queries.  In
// particular, cfg, permission state, sandbox state, catalog and revision are
// captured while holding Agent.mu; report rendering must not call one of the
// older convenience methods that re-reads live state after that boundary.
type queryRuntimeSnapshot struct {
	view          protocol.SessionView
	history       []messages.Message
	cfg           config.Config
	sandboxReady  bool
	sandboxDetail string
	sandboxRev    uint64
	sandboxLimits bool
	providers     []string
	mcpNames      []string
	mcpTools      map[string][]string
	mcpServers    []mcp.ServerSnapshot
	hooks         hooks.Config
	skills        []skills.Skill
	permissions   permissions.Snapshot
}

// Query returns one of the bounded, credential-free reports exposed by the
// typed command protocol. It is deliberately read-only: report generation
// must not mutate session history or create a durable fact.
func (a *Agent) Query(ctx context.Context, kind protocol.QueryKind) (protocol.QueryReport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case <-ctx.Done():
		return protocol.QueryReport{}, ctx.Err()
	default:
	}

	snapshot := a.captureQuerySnapshot(ctx)
	if snapshot == nil {
		return protocol.QueryReport{}, ctx.Err()
	}
	var text string
	var err error
	switch kind {
	case protocol.QueryGoal:
		text = goal.Report(snapshot.view.Goal)
	case protocol.QueryConfig:
		text = formatQueryConfig(snapshot)
	case protocol.QueryDoctor:
		text = formatQueryDoctor(snapshot)
	case protocol.QueryPermissions:
		var data []byte
		data, err = json.Marshal(buildPermissionsReport(snapshot))
		text = string(data)
	case protocol.QueryMemory:
		var report protocol.MemoryReport
		report, err = a.buildMemoryReport(snapshot.cfg)
		if err == nil {
			var data []byte
			data, err = json.Marshal(report)
			text = string(data)
		}
	case protocol.QueryMCP:
		var data []byte
		data, err = json.Marshal(buildMCPReport(snapshot.mcpServers))
		text = string(data)
	case protocol.QueryHooks:
		var data []byte
		data, err = json.Marshal(buildHooksReport(snapshot.hooks))
		text = string(data)
	case protocol.QuerySkills:
		var data []byte
		data, err = json.Marshal(buildSkillsReport(snapshot.skills))
		text = string(data)
	case protocol.QueryRewind:
		var report protocol.RewindReport
		report, err = a.buildRewindReport(snapshot)
		if err == nil {
			var data []byte
			data, err = json.Marshal(report)
			text = string(data)
		}
	default:
		return protocol.QueryReport{}, fmt.Errorf("unknown query kind %q", kind)
	}
	if err != nil {
		return protocol.QueryReport{}, err
	}
	select {
	case <-ctx.Done():
		return protocol.QueryReport{}, ctx.Err()
	default:
	}
	return protocol.QueryReport{Kind: kind, Revision: snapshot.view.Revision, Text: boundedCommandOutput(text)}, nil
}

func (a *Agent) captureQuerySnapshot(ctx context.Context) *queryRuntimeSnapshot {
	if a == nil {
		return nil
	}
	select {
	case <-ctx.Done():
		return nil
	default:
	}
	// The settings publication lock spans cfg, policy, hooks, MCP and registry
	// swaps. Taking its read side before Agent.mu gives typed queries one
	// coherent generation even while a worker prepares a replacement.
	a.settingsCommitMu.RLock()
	defer a.settingsCommitMu.RUnlock()
	a.mu.Lock()
	defer a.mu.Unlock()
	select {
	case <-ctx.Done():
		return nil
	default:
	}
	view := a.snapshotLocked()
	history := messages.Clone(a.historyLocked())
	cfg := cloneConfig(a.services.cfg)
	var sandboxReady bool
	var sandboxDetail string
	var sandboxRevision uint64
	var limits bool
	if a.services.sandbox != nil {
		sandboxRevision = a.services.sandbox.Revision
		limits = a.services.sandbox.Limits != nil
		if err := a.services.sandbox.BackendError(); err != nil {
			sandboxDetail = err.Error()
		} else {
			sandboxReady = true
			sandboxDetail = "macOS Seatbelt is available"
		}
	} else {
		sandboxDetail = "sandbox policy is unavailable"
	}
	var mcpNames []string
	mcpTools := map[string][]string{}
	var mcpServers []mcp.ServerSnapshot
	if a.services.mcp != nil {
		mcpNames = a.services.mcp.Names()
		for name, names := range a.services.mcp.ToolNames() {
			mcpTools[name] = append([]string(nil), names...)
		}
		mcpServers = a.services.mcp.ServerSnapshots()
	}
	var loadedHooks hooks.Config
	if a.services.hooks != nil {
		loadedHooks = a.services.hooks.Snapshot()
	}
	var loadedSkills []skills.Skill
	if a.services.skills != nil {
		loadedSkills = a.services.skills.All()
	}
	var permissionSnapshot permissions.Snapshot
	if a.services.perms != nil {
		permissionSnapshot = a.services.perms.Snapshot()
	}
	return &queryRuntimeSnapshot{view: view, history: history, cfg: cfg, sandboxReady: sandboxReady,
		sandboxDetail: sandboxDetail, sandboxRev: sandboxRevision,
		sandboxLimits: limits, providers: a.services.models.Names(), mcpNames: append([]string(nil), mcpNames...),
		mcpTools: mcpTools, mcpServers: mcpServers, hooks: loadedHooks, skills: loadedSkills, permissions: permissionSnapshot}
}

func formatQueryConfig(s *queryRuntimeSnapshot) string {
	if s == nil {
		return ""
	}
	cfg := s.cfg
	mode := s.permissions.Mode
	if mode == "" {
		mode = permissions.Mode(cfg.PermissionMode)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "model:         %s\n", cfg.Model)
	fmt.Fprintf(&b, "reasoning_effort: %s\nverbosity: %s\n", cfg.ReasoningEffortFor(cfg.Model), cfg.Verbosity)
	fmt.Fprintf(&b, "base_url:      %s\n", redactURL(cfg.ResolveProvider(cfg.Model).BaseURL))
	fmt.Fprintf(&b, "api_key:       %s\n", maskKey(cfg.ResolveProvider(cfg.Model).APIKey))
	fmt.Fprintf(&b, "permission:    %s\n", mode)
	fmt.Fprintf(&b, "Seatbelt:      %s", s.sandboxDetail)
	if s.sandboxLimits {
		b.WriteString(" (limits: on)")
	}
	b.WriteString("\n")
	fmt.Fprintf(&b, "sandbox revision: %d\n", s.sandboxRev)
	fmt.Fprintf(&b, "workspace:     %s\n", cfg.Workspace)
	fmt.Fprintf(&b, "read/write roots: %s\n", strings.Join(append([]string{cfg.Workspace}, cfg.AdditionalDirectories...), ", "))
	fmt.Fprintf(&b, "read-only roots: %s\n", strings.Join(cfg.AdditionalReadOnlyDirectories, ", "))
	fmt.Fprintf(&b, "denied roots: %s\n", strings.Join(cfg.DisallowedDirectories, ", "))
	fmt.Fprintf(&b, "context_window:%d\n", s.view.Settings.ContextWindow)
	fmt.Fprintf(&b, "compact_thr:   %.0f%%\n", cfg.CompactThreshold*100)
	fmt.Fprintf(&b, "max_turns:     %d\n", cfg.MaxTurns)
	fmt.Fprintf(&b, "parallel tools per agent: %d\nconcurrent task agents: %d\nguardian concurrency: 1\n", cfg.MaxParallelTools, cfg.MaxConcurrentAgents)
	fmt.Fprintf(&b, "memory: %v; read-only: %v; automatic history extraction: %v\n", cfg.EnableProjectMemory, cfg.MemoryReadOnly || cfg.NoSessionPersistence, cfg.MemoryHistory)
	if cfg.EnableProjectMemory && cfg.NoSessionPersistence {
		b.WriteString("project memory writes: disabled (no session persistence)\n")
	}
	fmt.Fprintf(&b, "tools:         %d\n", len(s.view.Catalog.Tools))
	if len(s.providers) > 0 {
		fmt.Fprintf(&b, "providers:     %d (%s)\n", len(s.providers), strings.Join(s.providers, ", "))
	} else {
		fmt.Fprintf(&b, "providers:     0\n")
	}
	fmt.Fprintf(&b, "mcp servers:   %d\n", len(s.mcpNames))
	fmt.Fprintf(&b, "hooks:         %d\n", countHooks(s.hooks))
	fmt.Fprintf(&b, "skills:        %d\n", len(s.skills))
	path := cfg.SourcePath()
	if path == "" {
		path = config.ConfigPath()
	}
	fmt.Fprintf(&b, "config file:   %s\n", path)
	if report := cfg.SourceReport(); len(report.Fields) > 0 {
		b.WriteString("sources:\n")
		fields := make([]string, 0, len(report.Fields))
		for field := range report.Fields {
			fields = append(fields, field)
		}
		sort.Strings(fields)
		for _, field := range fields {
			p := report.Fields[field]
			if !p.Explicit {
				continue
			}
			fmt.Fprintf(&b, "  %s: %s\n", field, p.Source)
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

func formatQueryDoctor(s *queryRuntimeSnapshot) string {
	if s == nil {
		return ""
	}
	cfg := s.cfg
	var b strings.Builder
	ok := func(name string, pass bool, detail string) {
		status := "✓"
		if !pass {
			status = "✗"
		}
		if detail != "" {
			fmt.Fprintf(&b, "%s %s — %s\n", status, name, detail)
		} else {
			fmt.Fprintf(&b, "%s %s\n", status, name)
		}
	}
	st, statErr := os.Stat(cfg.Workspace)
	ok("workspace exists", statErr == nil && st.IsDir(), cfg.Workspace)
	workspaceWritable, _ := probeWritableDir(cfg.Workspace, ".ccdp-doctor-*")
	ok("workspace writable", workspaceWritable, "")
	sessionWritable, sessionDetail := probeWritableDir(cfg.SessionDir, ".ccdp-doctor-*")
	ok("session dir writable", sessionWritable, sessionDetail)
	ok("api key configured", cfg.APIKey != "", "")
	ok("base_url set", cfg.BaseURL != "", redactURL(cfg.ResolveProvider(cfg.Model).BaseURL))
	path := cfg.SourcePath()
	if path == "" {
		path = config.ConfigPath()
	}
	ok("config file present", fileExists(path), path)
	ok("Seatbelt backend", s.sandboxReady, s.sandboxDetail)
	ok("tools loaded", len(s.view.Catalog.Tools) > 0, fmt.Sprintf("%d tools", len(s.view.Catalog.Tools)))
	if len(s.mcpNames) > 0 {
		ok("mcp servers", true, fmt.Sprintf("%d connected", len(s.mcpNames)))
	} else {
		ok("mcp servers", true, "none configured")
	}
	ok("skills loaded", true, fmt.Sprintf("%d skills", len(s.skills)))
	return strings.TrimRight(b.String(), "\n")
}

func buildPermissionsReport(s *queryRuntimeSnapshot) protocol.PermissionsReport {
	if s == nil {
		return protocol.PermissionsReport{}
	}
	mode := string(s.permissions.Mode)
	if mode == "" {
		mode = s.cfg.PermissionMode
	}
	return protocol.PermissionsReport{
		Mode:        mode,
		AlwaysAllow: append([]string(nil), s.permissions.Policy.AlwaysAllow...),
		AlwaysDeny:  append([]string(nil), s.permissions.Policy.AlwaysDeny...),
	}
}

const (
	maxSkillReportBodyBytes  = 16 << 10
	maxSkillReportTotalBytes = 320 << 10
	maxMCPToolSchemaBytes    = 8 << 10
	maxMCPReportTotalBytes   = 320 << 10
)

func buildSkillsReport(all []skills.Skill) protocol.SkillsReport {
	sorted := make([]skills.Skill, len(all))
	copy(sorted, all)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].Source != sorted[j].Source {
			return sorted[i].Source == "project"
		}
		return sorted[i].Name < sorted[j].Name
	})
	views := make([]protocol.SkillView, 0, len(sorted))
	totalBody := 0
	for _, skill := range sorted {
		body := skill.Body
		remaining := max(0, maxSkillReportTotalBytes-totalBody)
		limit := min(maxSkillReportBodyBytes, remaining)
		if len(body) > limit {
			if limit == 0 {
				body = "…(已达报告体积上限，请直接打开文件查看)"
			} else {
				body = truncateResult(body, limit)
			}
		}
		totalBody += len(body)
		views = append(views, protocol.SkillView{
			Name:        skill.Name,
			Description: skill.Description,
			Body:        body,
			Source:      skill.Source,
			Path:        skill.Path,
		})
	}
	return protocol.SkillsReport{Skills: views}
}

func buildMCPReport(servers []mcp.ServerSnapshot) protocol.MCPReport {
	out := make([]protocol.MCPServerView, 0, len(servers))
	totalSchema := 0
	for _, srv := range servers {
		target := srv.Command
		if srv.BaseURL != "" {
			target = redactURL(srv.BaseURL)
		}
		toolsView := make([]protocol.MCPToolView, 0, len(srv.Tools))
		for _, def := range srv.Tools {
			schemaStr := ""
			if len(def.InputSchema) > 0 && totalSchema < maxMCPReportTotalBytes {
				if raw, err := json.MarshalIndent(def.InputSchema, "", "  "); err == nil {
					limit := min(maxMCPToolSchemaBytes, maxMCPReportTotalBytes-totalSchema)
					schemaStr = string(raw)
					if len(schemaStr) > limit {
						schemaStr = truncateResult(schemaStr, limit)
					}
					totalSchema += len(schemaStr)
				}
			}
			toolsView = append(toolsView, protocol.MCPToolView{
				Name:          def.Name,
				QualifiedName: protocol.MCPToolName(srv.Name, def.Name),
				Description:   def.Description,
				InputSchema:   schemaStr,
			})
		}
		out = append(out, protocol.MCPServerView{
			Name:      srv.Name,
			Transport: srv.Transport,
			Target:    target,
			Tools:     toolsView,
		})
	}
	return protocol.MCPReport{Servers: out}
}

func countHooks(cfg hooks.Config) int {
	total := 0
	for _, specs := range cfg {
		total += len(specs)
	}
	return total
}

func buildHooksReport(cfg hooks.Config) protocol.HooksReport {
	seen := make(map[string]bool, len(hooks.ValidEvents))
	order := make([]string, 0, len(hooks.ValidEvents)+len(cfg))
	for _, ev := range hooks.ValidEvents {
		order = append(order, ev)
		seen[ev] = true
	}
	var extra []string
	for ev, specs := range cfg {
		if !seen[ev] && len(specs) > 0 {
			extra = append(extra, ev)
		}
	}
	sort.Strings(extra)
	order = append(order, extra...)

	events := make([]protocol.HookEventView, 0, len(order))
	for _, ev := range order {
		specs := cfg[ev]
		views := make([]protocol.HookSpecView, 0, len(specs))
		for _, s := range specs {
			views = append(views, protocol.HookSpecView{
				Matcher: s.Matcher,
				Command: s.Command,
				Timeout: s.Timeout,
				Source:  s.Source,
			})
		}
		events = append(events, protocol.HookEventView{
			Name:        ev,
			Description: hooks.EventDescription(ev),
			Hooks:       views,
		})
	}
	return protocol.HooksReport{Events: events}
}

func maskKey(k string) string {
	if k == "" {
		return "(not set)"
	}
	if len(k) <= 8 {
		return "••••"
	}
	return k[:4] + "…" + k[len(k)-4:]
}

func probeWritableDir(path, pattern string) (bool, string) {
	if strings.TrimSpace(path) == "" {
		return false, "directory is not configured"
	}
	st, err := os.Stat(path)
	if err != nil {
		return false, path + " (does not exist)"
	}
	if !st.IsDir() {
		return false, path + " (not a directory)"
	}
	f, err := os.CreateTemp(path, pattern)
	if err != nil {
		return false, path
	}
	name := f.Name()
	closeErr := f.Close()
	removeErr := os.Remove(name)
	if closeErr != nil || removeErr != nil {
		return false, path
	}
	return true, path
}

func redactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u == nil {
		return raw
	}
	if u.User != nil {
		u.User = url.User("••••")
	}
	if q := u.Query(); len(q) > 0 {
		for key := range q {
			upper := strings.ToUpper(key)
			if strings.Contains(upper, "KEY") || strings.Contains(upper, "TOKEN") || strings.Contains(upper, "SECRET") || strings.Contains(upper, "PASSWORD") {
				q.Set(key, "••••")
			}
		}
		u.RawQuery = q.Encode()
	}
	return u.String()
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// History returns a copy of the conversation history.
func (a *Agent) History() []messages.Message {
	a.mu.Lock()
	defer a.mu.Unlock()
	return messages.Clone(a.historyLocked())
}

// ExportMarkdown uses the same durable execution-log projection as CLI replay.
func (a *Agent) ExportMarkdown() string {
	a.mu.Lock()
	snapshot := &archive.Snapshot{ID: a.conversation.sessionID, Model: a.services.cfg.Model, Workspace: a.services.cfg.Workspace, History: messages.Clone(a.historyLocked())}
	a.mu.Unlock()
	if p := a.persistenceHandle(); p != nil {
		records, err := p.Read(session.Beginning)
		if err != nil {
			return archive.Markdown(snapshot) + "\nExecution log unavailable: " + err.Error() + "\n"
		}
		snapshot.Records = records
	}
	return archive.Markdown(snapshot)
}

func (a *Agent) applyGeneration(cmd protocol.Command, owned ...bool) protocol.Receipt {
	if err := protocol.ValidateGeneration(valueOrEmpty(cmd.Generation.ReasoningEffort), valueOrEmpty(cmd.Generation.Verbosity)); err != nil {
		return a.rejectedReceipt(cmd, protocol.ErrorInvalidCommand, err.Error())
	}
	return a.applySettingsCommand(cmd, func(target *session.Settings) error {
		if cmd.Generation.ReasoningEffort != nil {
			target.ReasoningEffort = *cmd.Generation.ReasoningEffort
		}
		if cmd.Generation.Verbosity != nil {
			target.Verbosity = *cmd.Generation.Verbosity
		}
		target.GenerationOptionsSet = true
		return nil
	}, owned...)
}

func valueOrEmpty(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}
