package protocol

import (
	"fmt"
	"strings"
	"time"
)

// CommandExternal is the narrow external-command contract used by the
// user-facing /diff adapter. It is deliberately argv based and does not expose
// a shell string or an arbitrary executable path.
type ExternalCommand struct {
	Program string   `json:"program"`
	Args    []string `json:"args,omitempty"`
}

type ExportCommand struct {
	Path string `json:"path,omitempty"`
}

type InitCommand struct{}

// WorkflowKind identifies one of the small, runtime-owned workspace
// workflows. The set is intentionally closed: clients submit a semantic
// operation and the runtime owns its fixed, gated steps.
type WorkflowKind string

const (
	WorkflowReview  WorkflowKind = "review"
	WorkflowRestore WorkflowKind = "restore"
)

// WorkflowCommand is the typed payload for CommandRunWorkflow. WorkflowReview
// accepts an optional message with additional review instructions;
// WorkflowRestore create accepts an optional checkpoint summary in Message.
type WorkflowCommand struct {
	Parent      int               `json:"parent,omitempty"`
	Kind        WorkflowKind      `json:"kind"`
	Message     string            `json:"message,omitempty"`
	Action      string            `json:"action,omitempty"`
	Scope       string            `json:"scope,omitempty"`
	Base        string            `json:"base,omitempty"`
	Commit      string            `json:"commit,omitempty"`
	ID          string            `json:"id,omitempty"`
	Mode        string            `json:"mode,omitempty"`
	Paths       []string          `json:"paths,omitempty"`
	Resolutions map[string]string `json:"resolutions,omitempty"`
}

func (c WorkflowCommand) normalize() (WorkflowCommand, error) {
	switch c.Kind {
	case WorkflowReview:
		if err := validateCommandText("review message", c.Message, maxCommandSummary, false); err != nil {
			return WorkflowCommand{}, err
		}
		c.Message = strings.TrimSpace(c.Message)
		if c.Action != "" && c.Action != "list" && c.Action != "report" && c.Action != "save" {
			return WorkflowCommand{}, fmt.Errorf("unknown review action")
		}
		if (c.Action == "report" || c.Action == "save") && c.ID == "" {
			return WorkflowCommand{}, fmt.Errorf("review report requires id")
		}
		if (c.ID != "" && c.Action != "report" && c.Action != "save") || c.Mode != "" || len(c.Resolutions) > 0 {
			return WorkflowCommand{}, fmt.Errorf("review accepts scope, refs and paths only")
		}
		if c.Scope == "" {
			c.Scope = "uncommitted"
		}
		switch c.Scope {
		case "uncommitted", "staged", "branch", "commit":
		default:
			return WorkflowCommand{}, fmt.Errorf("unknown review scope %q", c.Scope)
		}
		if (c.Base != "" && c.Scope != "branch") || (c.Commit != "" && c.Scope != "commit") || (c.Parent != 0 && c.Scope != "commit") {
			return WorkflowCommand{}, fmt.Errorf("review refs do not match selected scope")
		}
		if c.Scope == "branch" && c.Base == "" {
			return WorkflowCommand{}, fmt.Errorf("branch review requires base")
		}
		if c.Scope == "commit" && c.Commit == "" {
			return WorkflowCommand{}, fmt.Errorf("commit review requires commit")
		}
	case WorkflowRestore:
		if c.Scope != "" && c.Scope != "agent" && c.Scope != "snapshot" {
			return WorkflowCommand{}, fmt.Errorf("restore scope must be agent or snapshot")
		}
		if c.Action == "" {
			c.Action = "list"
		}
		switch c.Action {
		case "list", "create", "prepare", "apply", "recover":
		default:
			return WorkflowCommand{}, fmt.Errorf("unknown action %q", c.Action)
		}
		if c.Action == "create" {
			if c.ID != "" {
				return WorkflowCommand{}, fmt.Errorf("checkpoint create accepts no id")
			}
			if err := validateCommandText("checkpoint summary", c.Message, maxCommandSummary, false); err != nil {
				return WorkflowCommand{}, err
			}
			c.Message = strings.TrimSpace(c.Message)
		} else if c.Action != "list" && c.ID == "" {
			return WorkflowCommand{}, fmt.Errorf("%s requires id", c.Action)
		}
		if c.Mode == "" {
			c.Mode = "code"
		}
		switch c.Mode {
		case "code", "conversation", "both":
		default:
			return WorkflowCommand{}, fmt.Errorf("unknown restore mode %q", c.Mode)
		}
	default:
		return WorkflowCommand{}, fmt.Errorf("protocol: unknown workflow kind %q", c.Kind)
	}
	for _, v := range []string{c.Action, c.Scope, c.Base, c.Commit, c.ID, c.Mode} {
		if err := validateCommandText("workflow argument", v, maxCommandPathBytes, false); err != nil {
			return WorkflowCommand{}, err
		}
	}
	if len(c.Resolutions) > 0 {
		if c.Action != "prepare" || c.Kind != WorkflowRestore {
			return WorkflowCommand{}, fmt.Errorf("resolutions require restore preparation")
		}
		choices := map[string]string{}
		for path, value := range c.Resolutions {
			if err := validateCommandText("resolution path", path, maxCommandPathBytes, true); err != nil {
				return WorkflowCommand{}, err
			}
			if value != "current" && value != "target" {
				return WorkflowCommand{}, fmt.Errorf("resolution must be current or target")
			}
			choices[path] = value
		}
		c.Resolutions = choices
	}
	if len(c.Paths) > 4096 || len(c.Resolutions) > 4096 {
		return WorkflowCommand{}, fmt.Errorf("too many selected changes")
	}
	c.Paths = append([]string(nil), c.Paths...)
	for _, v := range c.Paths {
		if err := validateCommandText("selected path", v, maxCommandPathBytes, true); err != nil {
			return WorkflowCommand{}, err
		}
	}
	return c, nil
}

// QueryKind selects one bounded, read-only runtime report. Queries are
// deliberately typed so a client cannot smuggle an arbitrary command through
// the report path; the Agent remains authoritative for all contents.
type QueryKind string

const (
	QueryConfig      QueryKind = "config"
	QueryDoctor      QueryKind = "doctor"
	QueryPermissions QueryKind = "permissions"
	QueryMemory      QueryKind = "memory"
	QueryMCP         QueryKind = "mcp"
	QueryHooks       QueryKind = "hooks"
	QuerySkills      QueryKind = "skills"
	QueryGoal        QueryKind = "goal"
	QueryRewind      QueryKind = "rewind"
)

type QueryCommand struct {
	Kind QueryKind `json:"kind"`
}

// QueryReport is the stable result returned by Agent.Query and echoed in the
// command operation's report event. Text is already bounded by the runtime;
// Revision lets clients discard a report that predates a newer session view.
type QueryReport struct {
	Kind     QueryKind `json:"kind"`
	Revision Revision  `json:"revision"`
	Text     string    `json:"text"`
}

// HooksReport is the structured JSON payload returned by QueryHooks so UIs can
// render an interactive hook-event browser without scraping formatted text.
type HooksReport struct {
	Events []HookEventView `json:"events"`
}

// HookEventView describes one lifecycle hook event and its configured handlers.
type HookEventView struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Hooks       []HookSpecView `json:"hooks,omitempty"`
}

// HookSpecView describes one configured hook command for display in /hooks.
type HookSpecView struct {
	Matcher string `json:"matcher,omitempty"`
	Command string `json:"command"`
	Timeout int    `json:"timeout,omitempty"`
	Source  string `json:"source,omitempty"`
}

// RewindReport is the structured JSON payload returned by QueryRewind so UIs
// can render an interactive rewind browser combining conversation turns,
// file mutations, and recovery checkpoints.
type RewindReport struct {
	Entries []RewindEntry `json:"entries"`
}

// RewindEntry describes one selectable point on the session rewind timeline.
type RewindEntry struct {
	ID             string    `json:"id"`
	Kind           string    `json:"kind"` // "turn" or "checkpoint"
	TurnNumber     int       `json:"turn_number,omitempty"`
	MessageIndex   int       `json:"message_index"`
	Prompt         string    `json:"prompt"`
	AssistantHint  string    `json:"assistant_hint,omitempty"`
	CreatedAt      time.Time `json:"created_at,omitempty"`
	TurnID         string    `json:"turn_id,omitempty"`
	CheckpointID   string    `json:"checkpoint_id,omitempty"`
	HasSnapshot    bool      `json:"has_snapshot,omitempty"`
	TurnFiles      []string  `json:"turn_files,omitempty"`
	RestoreFiles   []string  `json:"restore_files,omitempty"`
	TurnsDiscarded int       `json:"turns_discarded,omitempty"`
}

// MemoryReport is the structured JSON payload returned by QueryMemory so UIs
// can render an interactive memory browser without manual ID entry.
type MemoryReport struct {
	Enabled    bool              `json:"enabled"`
	ReadOnly   bool              `json:"read_only"`
	History    bool              `json:"history"`
	ProjectDir string            `json:"project_dir,omitempty"`
	UserDir    string            `json:"user_dir,omitempty"`
	Entries    []MemoryEntryView `json:"entries"`
}

// MemoryEntryView describes one saved durable memory note.
type MemoryEntryView struct {
	Scope         string    `json:"scope"` // "project" or "user"
	ID            string    `json:"id"`
	Title         string    `json:"title"`
	Kind          string    `json:"kind"`
	Summary       string    `json:"summary"`
	Body          string    `json:"body"`
	UpdatedAt     time.Time `json:"updated_at,omitempty"`
	ReadCount     int       `json:"read_count,omitempty"`
	SourceSession string    `json:"source_session,omitempty"`
	SourceTurn    string    `json:"source_turn,omitempty"`
	SourceCommand string    `json:"source_command,omitempty"`
	Path          string    `json:"path,omitempty"`
}

// PermissionsReport is the structured JSON payload returned by QueryPermissions
// so UIs can render an interactive permission rule manager.
type PermissionsReport struct {
	Mode        string   `json:"mode"`
	AlwaysAllow []string `json:"always_allow,omitempty"`
	AlwaysDeny  []string `json:"always_deny,omitempty"`
}

// SkillsReport is the structured JSON payload returned by QuerySkills so UIs
// can browse loaded skills and inspect their SKILL.md bodies in a reader.
type SkillsReport struct {
	Skills []SkillView `json:"skills"`
}

// SkillView describes one loaded skill for /skills browsing.
type SkillView struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Body        string `json:"body,omitempty"`
	Source      string `json:"source,omitempty"` // "project" or "user"
	Path        string `json:"path,omitempty"`
}

// MCPReport is the structured JSON payload returned by QueryMCP so UIs can
// render a two-level MCP server and tool browser.
type MCPReport struct {
	Servers []MCPServerView `json:"servers"`
}

// MCPServerView describes one connected MCP server and its advertised tools.
type MCPServerView struct {
	Name      string        `json:"name"`
	Transport string        `json:"transport,omitempty"` // "stdio" | "http" | "sse"
	Target    string        `json:"target,omitempty"`    // command or redacted base_url
	Tools     []MCPToolView `json:"tools,omitempty"`
}

// MCPToolView describes one tool exposed by an MCP server.
type MCPToolView struct {
	Name          string `json:"name"`
	QualifiedName string `json:"qualified_name"`
	Description   string `json:"description,omitempty"`
	InputSchema   string `json:"input_schema,omitempty"`
}

type TrustProjectCommand struct {
	Revoke bool `json:"revoke,omitempty"`
}

type ReloadCommand struct {
	UserPreferences       bool `json:"user_preferences,omitempty"`
	PermissionModeChanged bool `json:"permission_mode_changed,omitempty"`
}
type ProjectMemoryCommand struct {
	Action  string `json:"action"`
	Scope   string `json:"scope,omitempty"`
	ID      string `json:"id,omitempty"`
	Kind    string `json:"kind,omitempty"`
	Title   string `json:"title,omitempty"`
	Body    string `json:"body,omitempty"`
	Query   string `json:"query,omitempty"`
	OldText string `json:"old_text,omitempty"`
	NewText string `json:"new_text,omitempty"`
	DryRun  bool   `json:"dry_run,omitempty"`
}

const (
	maxExternalArgs      = 64
	maxExternalArgBytes  = 16 << 10
	maxExternalTotalSize = 128 << 10
	maxCommandPathBytes  = 4 << 10
	maxCommandSummary    = 4 << 10
)

func validateCommandText(field, value string, limit int, required bool) error {
	if required && strings.TrimSpace(value) == "" {
		return fmt.Errorf("protocol: %s is required", field)
	}
	if len(value) > limit {
		return fmt.Errorf("protocol: %s exceeds %d bytes", field, limit)
	}
	if strings.IndexByte(value, 0) >= 0 {
		return fmt.Errorf("protocol: %s contains NUL", field)
	}
	return nil
}

func (c ExternalCommand) normalize() (ExternalCommand, error) {
	c.Program = strings.ToLower(strings.TrimSpace(c.Program))
	if c.Program != "git" {
		return ExternalCommand{}, fmt.Errorf("protocol: external program %q is not allowed", c.Program)
	}
	if len(c.Args) > maxExternalArgs {
		return ExternalCommand{}, fmt.Errorf("protocol: external command has too many args")
	}
	total := len(c.Program)
	c.Args = append([]string(nil), c.Args...)
	for i, arg := range c.Args {
		if err := validateCommandText(fmt.Sprintf("external arg %d", i), arg, maxExternalArgBytes, false); err != nil {
			return ExternalCommand{}, err
		}
		total += len(arg)
	}
	if total > maxExternalTotalSize {
		return ExternalCommand{}, fmt.Errorf("protocol: external command exceeds %d bytes", maxExternalTotalSize)
	}
	return c, nil
}

func (c ExportCommand) normalize() (ExportCommand, error) {
	if err := validateCommandText("export path", c.Path, maxCommandPathBytes, false); err != nil {
		return ExportCommand{}, err
	}
	c.Path = strings.TrimSpace(c.Path)
	return c, nil
}
