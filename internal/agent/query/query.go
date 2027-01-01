package query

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
	"ccdp/internal/sandbox"
	"ccdp/internal/session"
	"ccdp/internal/session/archive"
	"ccdp/internal/skills"
)

const CommandOutputLimit = 512 << 10

// RuntimeSnapshot is the read-only boundary for typed queries. Config,
// permission state, sandbox state, catalog, and revision are captured together
// by the host under one lock generation.
type RuntimeSnapshot struct {
	View          protocol.SessionView
	History       []messages.Message
	Cfg           config.Config
	SandboxReady  bool
	SandboxDetail string
	SandboxRev    uint64
	SandboxLimits bool
	Providers     []string
	MCPNames      []string
	MCPTools      map[string][]string
	MCPServers    []mcp.ServerSnapshot
	Hooks         hooks.Config
	Skills        []skills.Skill
	Permissions   permissions.Snapshot
}

// Host defines the narrow read-only/command boundary required by the query service.
type Host interface {
	SessionID() string
	CaptureSnapshot(ctx context.Context) *RuntimeSnapshot
	BuildMemoryReport(cfg config.Config) (protocol.MemoryReport, error)
	ReadRecords() ([]session.Record, bool, error)
	ExportSnapshot() *archive.Snapshot
	SandboxAndWorkspace() (*sandbox.Sandbox, string)
	AuthorizeGitQuery(ctx context.Context, id protocol.CommandID, argv []string) error
	AuthorizeCommand(ctx context.Context, id protocol.CommandID, toolName string, args map[string]any, kind permissions.ToolKind) error
}

// Service renders read-only runtime queries, rewind reports, markdown exports,
// and executes bounded external/init/export command workers.
type Service struct {
	host Host
}

func New(host Host) *Service { return &Service{host: host} }

// Query returns one of the bounded, credential-free reports exposed by the
// typed command protocol.
func (s *Service) Query(ctx context.Context, kind protocol.QueryKind) (protocol.QueryReport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case <-ctx.Done():
		return protocol.QueryReport{}, ctx.Err()
	default:
	}

	snapshot := s.host.CaptureSnapshot(ctx)
	if snapshot == nil {
		return protocol.QueryReport{}, ctx.Err()
	}
	var text string
	var err error
	switch kind {
	case protocol.QueryGoal:
		text = goal.Report(snapshot.View.Goal)
	case protocol.QueryConfig:
		text = FormatConfig(snapshot)
	case protocol.QueryDoctor:
		text = FormatDoctor(snapshot)
	case protocol.QueryPermissions:
		var data []byte
		data, err = json.Marshal(BuildPermissionsReport(snapshot))
		text = string(data)
	case protocol.QueryMemory:
		var report protocol.MemoryReport
		report, err = s.host.BuildMemoryReport(snapshot.Cfg)
		if err == nil {
			var data []byte
			data, err = json.Marshal(report)
			text = string(data)
		}
	case protocol.QueryMCP:
		var data []byte
		data, err = json.Marshal(BuildMCPReport(snapshot.MCPServers))
		text = string(data)
	case protocol.QueryHooks:
		var data []byte
		data, err = json.Marshal(BuildHooksReport(snapshot.Hooks))
		text = string(data)
	case protocol.QuerySkills:
		var data []byte
		data, err = json.Marshal(BuildSkillsReport(snapshot.Skills))
		text = string(data)
	case protocol.QueryRewind:
		var report protocol.RewindReport
		report, err = s.BuildRewindReport(snapshot)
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
	return protocol.QueryReport{Kind: kind, Revision: snapshot.View.Revision, Text: BoundedOutput(text)}, nil
}

// ExportMarkdown renders the session using the same durable execution-log
// projection as CLI replay.
func (s *Service) ExportMarkdown() string {
	snapshot := s.host.ExportSnapshot()
	records, ok, err := s.host.ReadRecords()
	if ok {
		if err != nil {
			return archive.Markdown(snapshot) + "\nExecution log unavailable: " + err.Error() + "\n"
		}
		snapshot.Records = records
	}
	return archive.Markdown(snapshot)
}

func FormatConfig(s *RuntimeSnapshot) string {
	if s == nil {
		return ""
	}
	cfg := s.Cfg
	mode := s.Permissions.Mode
	if mode == "" {
		mode = permissions.Mode(cfg.PermissionMode)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "model:         %s\n", cfg.Model)
	fmt.Fprintf(&b, "reasoning_effort: %s\nverbosity: %s\n", cfg.ReasoningEffortFor(cfg.Model), cfg.Verbosity)
	fmt.Fprintf(&b, "base_url:      %s\n", RedactURL(cfg.ResolveProvider(cfg.Model).BaseURL))
	fmt.Fprintf(&b, "api_key:       %s\n", MaskKey(cfg.ResolveProvider(cfg.Model).APIKey))
	fmt.Fprintf(&b, "permission:    %s\n", mode)
	fmt.Fprintf(&b, "Seatbelt:      %s", s.SandboxDetail)
	if s.SandboxLimits {
		b.WriteString(" (limits: on)")
	}
	b.WriteString("\n")
	fmt.Fprintf(&b, "sandbox revision: %d\n", s.SandboxRev)
	fmt.Fprintf(&b, "workspace:     %s\n", cfg.Workspace)
	fmt.Fprintf(&b, "read/write roots: %s\n", strings.Join(append([]string{cfg.Workspace}, cfg.AdditionalDirectories...), ", "))
	fmt.Fprintf(&b, "read-only roots: %s\n", strings.Join(cfg.AdditionalReadOnlyDirectories, ", "))
	fmt.Fprintf(&b, "denied roots: %s\n", strings.Join(cfg.DisallowedDirectories, ", "))
	fmt.Fprintf(&b, "context_window:%d\n", s.View.Settings.ContextWindow)
	fmt.Fprintf(&b, "compact_thr:   %.0f%%\n", cfg.CompactThreshold*100)
	fmt.Fprintf(&b, "max_turns:     %d\n", cfg.MaxTurns)
	fmt.Fprintf(&b, "parallel tools per agent: %d\nconcurrent task agents: %d\nguardian concurrency: 1\n", cfg.MaxParallelTools, cfg.MaxConcurrentAgents)
	fmt.Fprintf(&b, "memory: %v; read-only: %v; automatic history extraction: %v\n", cfg.EnableProjectMemory, cfg.MemoryReadOnly || cfg.NoSessionPersistence, cfg.MemoryHistory)
	if cfg.EnableProjectMemory && cfg.NoSessionPersistence {
		b.WriteString("project memory writes: disabled (no session persistence)\n")
	}
	fmt.Fprintf(&b, "tools:         %d\n", len(s.View.Catalog.Tools))
	if len(s.Providers) > 0 {
		fmt.Fprintf(&b, "providers:     %d (%s)\n", len(s.Providers), strings.Join(s.Providers, ", "))
	} else {
		fmt.Fprintf(&b, "providers:     0\n")
	}
	fmt.Fprintf(&b, "mcp servers:   %d\n", len(s.MCPNames))
	fmt.Fprintf(&b, "hooks:         %d\n", countHooks(s.Hooks))
	fmt.Fprintf(&b, "skills:        %d\n", len(s.Skills))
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

func FormatDoctor(s *RuntimeSnapshot) string {
	if s == nil {
		return ""
	}
	cfg := s.Cfg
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
	workspaceWritable, _ := ProbeWritableDir(cfg.Workspace, ".ccdp-doctor-*")
	ok("workspace writable", workspaceWritable, "")
	sessionWritable, sessionDetail := ProbeWritableDir(cfg.SessionDir, ".ccdp-doctor-*")
	ok("session dir writable", sessionWritable, sessionDetail)
	ok("api key configured", cfg.APIKey != "", "")
	ok("base_url set", cfg.BaseURL != "", RedactURL(cfg.ResolveProvider(cfg.Model).BaseURL))
	path := cfg.SourcePath()
	if path == "" {
		path = config.ConfigPath()
	}
	ok("config file present", fileExists(path), path)
	ok("Seatbelt backend", s.SandboxReady, s.SandboxDetail)
	ok("tools loaded", len(s.View.Catalog.Tools) > 0, fmt.Sprintf("%d tools", len(s.View.Catalog.Tools)))
	if len(s.MCPNames) > 0 {
		ok("mcp servers", true, fmt.Sprintf("%d connected", len(s.MCPNames)))
	} else {
		ok("mcp servers", true, "none configured")
	}
	ok("skills loaded", true, fmt.Sprintf("%d skills", len(s.Skills)))
	return strings.TrimRight(b.String(), "\n")
}

func BuildPermissionsReport(s *RuntimeSnapshot) protocol.PermissionsReport {
	if s == nil {
		return protocol.PermissionsReport{}
	}
	mode := string(s.Permissions.Mode)
	if mode == "" {
		mode = s.Cfg.PermissionMode
	}
	return protocol.PermissionsReport{
		Mode:        mode,
		AlwaysAllow: append([]string(nil), s.Permissions.Policy.AlwaysAllow...),
		AlwaysDeny:  append([]string(nil), s.Permissions.Policy.AlwaysDeny...),
	}
}

const (
	maxSkillReportBodyBytes  = 16 << 10
	maxSkillReportTotalBytes = 320 << 10
	maxMCPToolSchemaBytes    = 8 << 10
	maxMCPReportTotalBytes   = 320 << 10
)

func BuildSkillsReport(all []skills.Skill) protocol.SkillsReport {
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

func BuildMCPReport(servers []mcp.ServerSnapshot) protocol.MCPReport {
	out := make([]protocol.MCPServerView, 0, len(servers))
	totalSchema := 0
	for _, srv := range servers {
		target := srv.Command
		if srv.BaseURL != "" {
			target = RedactURL(srv.BaseURL)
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

func BuildHooksReport(cfg hooks.Config) protocol.HooksReport {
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

func MaskKey(k string) string {
	if k == "" {
		return "(not set)"
	}
	if len(k) <= 8 {
		return "••••"
	}
	return k[:4] + "…" + k[len(k)-4:]
}

func ProbeWritableDir(path, pattern string) (bool, string) {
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

func RedactURL(raw string) string {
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

func BoundedOutput(value string) string {
	return truncateResult(value, CommandOutputLimit)
}

func truncateResult(s string, maxChars int) string {
	if maxChars <= 0 {
		return ""
	}
	if len(s) <= maxChars {
		return s
	}
	marker := fmt.Sprintf("\n…[output truncated at %d chars, %d more available]", maxChars, len(s)-maxChars)
	if len(marker) >= maxChars {
		return messages.TruncateUTF8(s, maxChars)
	}
	cut := messages.TruncateUTF8(s, maxChars-len(marker))
	return cut + marker
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}
