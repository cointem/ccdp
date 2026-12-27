// Package hooks implements a Claude-Code-style hooks system: host shell
// commands that run at lifecycle points in the agent loop. Each hook receives
// a JSON payload on stdin describing the current context and can influence the
// loop:
//
//   - UserPromptSubmit: runs before a user message is sent to the model.
//     Returning {"decision":"block"} with a reason cancels the turn;
//     "additionalContext" is appended in the user turn stream (not top-level
//     system instructions).
//   - PreToolUse: runs before a tool executes. Returning
//     {"decision":"block"|"deny"} vetoes the call, {"decision":"allow"}
//     permits ordinary approval unless another hook asks or denies. An "ask"
//     decision escalates to the user after all non-denying hooks have run.
//   - PostToolUse / PostToolUseFailure: run after a tool succeeds or fails.
//     "additionalContext" is appended to the tool result.
//   - PreCompact / PostCompact: run around context compaction.
//   - Stop: runs when a turn is about to finish normally. Returning
//     {"decision":"block","reason":"..."} asks the agent to continue once
//     (with stop_hook_active=true on the follow-up check to avoid loops).
//   - SessionStart / SessionEnd, SubagentStart / SubagentStop.
//
// Two configuration shapes are accepted per event (and may be mixed across
// events), mirroring Claude Code:
//
//	"Stop": ["cmd ..."]                                          // simple
//	"PreToolUse": [{"matcher":"Bash", "hooks":[{"command":"cmd", "timeout":30}]}]
//
// The matcher filters hooks by tool name (exact, "A|B" alternatives, or a
// regular expression); hooks without a matcher run for every invocation.
// A hook exiting with code 2 blocks (denies) the operation with its stderr as
// the reason; any other non-zero exit, timeout, or invalid JSON fails open
// (records the diagnostic and continues), matching Claude Code and Codex.
package hooks

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"ccdp/internal/execution"
)

// Event names, mirroring Claude Code's hook event identifiers.
const (
	EventUserPromptSubmit   = "UserPromptSubmit"
	EventPreToolUse         = "PreToolUse"
	EventPostToolUse        = "PostToolUse"
	EventPostToolUseFailure = "PostToolUseFailure"
	EventPreCompact         = "PreCompact"
	EventPostCompact        = "PostCompact"
	EventStop               = "Stop"
	EventSessionStart       = "SessionStart"
	EventSessionEnd         = "SessionEnd"
	EventSubagentStart      = "SubagentStart"
	EventSubagentStop       = "SubagentStop"
)

// ValidEvents lists all supported hook events.
var ValidEvents = []string{
	EventUserPromptSubmit, EventPreToolUse, EventPostToolUse,
	EventPostToolUseFailure, EventPreCompact, EventPostCompact,
	EventStop, EventSessionStart, EventSessionEnd,
	EventSubagentStart, EventSubagentStop,
}

// EventDescription returns a concise human-readable description for a hook
// event (shown in the interactive /hooks browser).
func EventDescription(event string) string {
	switch event {
	case EventUserPromptSubmit:
		return "Before a user prompt is sent to the model (receives model capability and images)"
	case EventPreToolUse:
		return "Before a tool executes (can allow, ask, deny, or block)"
	case EventPostToolUse:
		return "After a tool succeeds (can append additionalContext to the result)"
	case EventPostToolUseFailure:
		return "After a tool execution fails"
	case EventPreCompact:
		return "Before context compaction runs"
	case EventPostCompact:
		return "After context compaction completes"
	case EventStop:
		return "When a turn is about to finish (can block once to continue)"
	case EventSessionStart:
		return "When a session starts or resumes"
	case EventSessionEnd:
		return "When a session closes"
	case EventSubagentStart:
		return "When a subagent is launched"
	case EventSubagentStop:
		return "When a subagent finishes"
	default:
		return "Custom lifecycle hook event"
	}
}

// ImageInput describes an image attached to a UserPromptSubmit prompt so host
// hooks (such as local OCR) can inspect the frozen image file directly.
type ImageInput struct {
	Path      string `json:"path,omitempty"`
	MediaType string `json:"media_type,omitempty"`
	FilePath  string `json:"file_path,omitempty"`
}

// Input is the JSON payload delivered to every hook on stdin.
type Input struct {
	SessionID           string         `json:"session_id"`
	TranscriptPath      string         `json:"transcript_path,omitempty"`
	CWD                 string         `json:"cwd"`
	PermissionMode      string         `json:"permission_mode"`
	Model               string         `json:"model,omitempty"`
	ModelSupportsImages *bool          `json:"model_supports_images,omitempty"`
	HookEventName       string         `json:"hook_event_name"`
	ToolName            string         `json:"tool_name,omitempty"`
	ToolInput           map[string]any `json:"tool_input,omitempty"`
	ToolResponse        string         `json:"tool_response,omitempty"`
	Message             string         `json:"message,omitempty"`         // UserPromptSubmit text / SubagentStart task
	Images              []ImageInput   `json:"images,omitempty"`          // UserPromptSubmit frozen image attachments
	SubagentResult      string         `json:"subagent_result,omitempty"` // SubagentStop output
	StopHookActive      bool           `json:"stop_hook_active,omitempty"`
}

// Decision is a hook verdict.
type Decision string

const (
	DecisionNone  Decision = ""
	DecisionAllow Decision = "allow"
	DecisionDeny  Decision = "deny"
	DecisionAsk   Decision = "ask"
	DecisionBlock Decision = "block" // UserPromptSubmit / Stop / exit code 2
)

// Output is what a hook may return via its JSON stdout.
type Output struct {
	Decision          Decision `json:"decision,omitempty"`
	Reason            string   `json:"reason,omitempty"`
	SystemMessage     string   `json:"systemMessage,omitempty"`
	AdditionalContext string   `json:"additionalContext,omitempty"`
	Continue          *bool    `json:"continue,omitempty"`
}

// HookSpec is one hook command with an optional tool-name matcher and
// per-hook timeout (seconds; 0 = manager default). Source is a runtime-only
// origin tag ("user" or "project") for display in /hooks.
type HookSpec struct {
	Matcher string `json:"matcher,omitempty"`
	Command string `json:"command"`
	Timeout int    `json:"timeout,omitempty"` // seconds
	Source  string `json:"-"`
}

// Config maps an event name to its hooks.
type Config map[string][]HookSpec

type structuredHookEntry struct {
	Command string `json:"command"`
	Timeout int    `json:"timeout,omitempty"`
}

type structuredHookGroup struct {
	Matcher string                `json:"matcher,omitempty"`
	Hooks   []structuredHookEntry `json:"hooks"`
}

// UnmarshalJSON accepts both the simple string form ("cmd") and the
// structured Claude form ({"matcher":…, "hooks":[{"command":…}]}), including
// mixed forms across different events in the same config.
func (c *Config) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*c = Config{}
		return nil
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &raw); err != nil {
		return fmt.Errorf("hooks: unsupported config shape (want [\"cmd\"] or [{matcher,hooks[]}]): %w", err)
	}
	out := make(Config, len(raw))
	for ev, entry := range raw {
		var simple []string
		if err := json.Unmarshal(entry, &simple); err == nil {
			for _, cmd := range simple {
				out[ev] = append(out[ev], HookSpec{Command: cmd})
			}
			continue
		}
		var groups []structuredHookGroup
		if err := json.Unmarshal(entry, &groups); err != nil {
			return fmt.Errorf("hooks: unsupported config shape for %q (want [\"cmd\"] or [{matcher,hooks[]}]): %w", ev, err)
		}
		for _, g := range groups {
			for _, h := range g.Hooks {
				out[ev] = append(out[ev], HookSpec{Matcher: g.Matcher, Command: h.Command, Timeout: h.Timeout})
			}
		}
	}
	*c = out
	return nil
}

// MarshalJSON preserves matchers and timeouts using the structured form while
// keeping plain command-only events in the readable string-slice form.
func (c Config) MarshalJSON() ([]byte, error) {
	out := make(map[string]any, len(c))
	for ev, specs := range c {
		plain := true
		for _, s := range specs {
			if s.Matcher != "" || s.Timeout > 0 {
				plain = false
				break
			}
		}
		if plain {
			cmds := make([]string, 0, len(specs))
			for _, s := range specs {
				cmds = append(cmds, s.Command)
			}
			out[ev] = cmds
			continue
		}
		var groups []structuredHookGroup
		for _, s := range specs {
			entry := structuredHookEntry{Command: s.Command, Timeout: s.Timeout}
			if n := len(groups); n > 0 && groups[n-1].Matcher == s.Matcher {
				groups[n-1].Hooks = append(groups[n-1].Hooks, entry)
			} else {
				groups = append(groups, structuredHookGroup{Matcher: s.Matcher, Hooks: []structuredHookEntry{entry}})
			}
		}
		out[ev] = groups
	}
	return json.Marshal(out)
}

// Manager runs configured hooks for a session.
type Manager struct {
	mu   sync.RWMutex
	cfg  Config
	opts Options
	path string // transcript path for the current session
}

// Options carries session-level context into hooks.
type Options struct {
	SessionID           string
	Workspace           string
	Mode                string
	Model               string
	ModelSupportsImages *bool
	Timeout             time.Duration
	Env                 []string // extra environment variables
	// OutputLimit bounds one hook's stdout/stderr admission.
	OutputLimit int
}

// NewManager builds a hook manager from a config.
func NewManager(cfg Config, opts Options) *Manager {
	if cfg == nil {
		cfg = Config{}
	}
	if opts.Timeout <= 0 {
		// 60s default: enough for lints/tests-as-hooks, far below Claude's
		// 10min which lets a stuck hook freeze the whole turn.
		opts.Timeout = 60 * time.Second
	}
	if opts.OutputLimit <= 0 {
		opts.OutputLimit = 64 * 1024
	}
	return &Manager{cfg: cfg, opts: opts}
}

// Update replaces the hook configuration (e.g. after settings reload).
func (m *Manager) Update(cfg Config) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cfg = cfg
}

// SetContext refreshes the mutable session values included in hook payloads.
// Agent state can change at runtime through /mode, /cd, /resume and /fork.
func (m *Manager) SetContext(sessionID, workspace, mode string) {
	m.mu.Lock()
	m.opts.SessionID = sessionID
	m.opts.Workspace = workspace
	m.opts.Mode = mode
	m.mu.Unlock()
}

// SetModel refreshes the active model and image capability exposed to hooks.
func (m *Manager) SetModel(model string, supportsImages bool) {
	m.mu.Lock()
	m.opts.Model = model
	v := supportsImages
	m.opts.ModelSupportsImages = &v
	m.mu.Unlock()
}

// SetTranscript records the session transcript path exposed to hooks.
func (m *Manager) SetTranscript(path string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.path = path
}

// Has reports whether any hook is configured for the event.
func (m *Manager) Has(event string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.cfg[event]) > 0
}

// Snapshot returns a detached copy of the currently active hook configuration.
func (m *Manager) Snapshot() Config {
	if m == nil {
		return Config{}
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make(Config, len(m.cfg))
	for ev, specs := range m.cfg {
		out[ev] = append([]HookSpec(nil), specs...)
	}
	return out
}

// List returns configured hook commands grouped by event (for /config UIs).
func (m *Manager) List() map[string][]string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := map[string][]string{}
	for ev, specs := range m.cfg {
		for _, s := range specs {
			label := s.Command
			if s.Matcher != "" {
				label = fmt.Sprintf("[%s] %s", s.Matcher, s.Command)
			}
			out[ev] = append(out[ev], label)
		}
	}
	return out
}

// baseInput builds the shared JSON payload.
func (m *Manager) baseInput(event string) Input {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return baseInputFrom(m.opts, m.path, event)
}

func baseInputFrom(opts Options, transcriptPath, event string) Input {
	var supportsImages *bool
	if opts.ModelSupportsImages != nil {
		v := *opts.ModelSupportsImages
		supportsImages = &v
	}
	return Input{
		SessionID:           opts.SessionID,
		TranscriptPath:      transcriptPath,
		CWD:                 opts.Workspace,
		PermissionMode:      opts.Mode,
		Model:               opts.Model,
		ModelSupportsImages: supportsImages,
		HookEventName:       event,
	}
}

func cloneHookOptions(opts Options) Options {
	clone := opts
	clone.Env = append([]string(nil), opts.Env...)
	if opts.ModelSupportsImages != nil {
		v := *opts.ModelSupportsImages
		clone.ModelSupportsImages = &v
	}
	return clone
}

// matcherCache caches compiled matcher regexes (matchers are static config).
var matcherCache sync.Map // string -> *regexp.Regexp

// matcherMatches reports whether a hook spec's matcher admits the tool name.
// Empty matcher matches everything; "A|B" is an alternatives list; anything
// else is treated as a regular expression (Claude Code's semantics).
func matcherMatches(matcher, toolName string) bool {
	if matcher == "" || toolName == "" {
		return true
	}
	if strings.Contains(matcher, "|") && !strings.ContainsAny(matcher, "()[]{}*+?^$\\.") {
		for alt := range strings.SplitSeq(matcher, "|") {
			if strings.TrimSpace(alt) == toolName {
				return true
			}
		}
		return false
	}
	reAny, _ := matcherCache.LoadOrStore(matcher, compileOrnil(matcher))
	re, _ := reAny.(*regexp.Regexp)
	if re == nil {
		return matcher == toolName
	}
	return re.MatchString(toolName)
}

func compileOrnil(pattern string) any {
	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil
	}
	return re
}

// Run executes every hook registered for event with the given mutation
// applied to the payload. Hooks whose matcher excludes the payload's tool
// name are skipped. The first vetoing decision is returned; additionalContext
// and systemMessage from all hooks are aggregated.
func (m *Manager) Run(ctx context.Context, event string, mutate func(*Input)) Output {
	// Callers outside a live turn (e.g. /compact before the first turn) may
	// pass a nil context; hooks must never panic on it.
	if ctx == nil {
		ctx = context.Background()
	}
	m.mu.RLock()
	specs := append([]HookSpec(nil), m.cfg[event]...)
	opts := cloneHookOptions(m.opts)
	transcriptPath := m.path
	m.mu.RUnlock()
	if len(specs) == 0 {
		return Output{}
	}

	in := baseInputFrom(opts, transcriptPath, event)
	if mutate != nil {
		mutate(&in)
	}

	var out Output
	for _, spec := range specs {
		if !matcherMatches(spec.Matcher, in.ToolName) {
			continue
		}
		hookTimeout := opts.Timeout
		if spec.Timeout > 0 {
			hookTimeout = time.Duration(spec.Timeout) * time.Second
		}
		res, blocked, err := m.runOne(ctx, spec.Command, hookTimeout, in, opts)
		if err != nil {
			// All hooks fail open on unexpected errors, timeouts, or malformed
			// output: only explicit exit code 2 or deny/block decisions veto.
			if out.Reason == "" {
				out.Reason = fmt.Sprintf("hook %q failed: %v", spec.Command, err)
			}
			continue
		}
		if blocked {
			// Exit code 2: veto with stderr as the reason.
			out.Decision = DecisionBlock
			if out.Continue == nil || *out.Continue {
				out.Reason = res.Reason
			}
			return out
		}
		if res.Continue != nil {
			if out.Continue == nil || !*res.Continue {
				value := *res.Continue
				out.Continue = &value
			}
			if !*res.Continue {
				out.Reason = res.Reason
			}
		}
		if res.Decision == DecisionDeny || res.Decision == DecisionBlock {
			out.Decision = res.Decision
			if out.Continue == nil || *out.Continue {
				out.Reason = res.Reason
			}
			return out
		}
		if res.Decision == DecisionAsk || res.Decision == DecisionAllow && out.Decision == DecisionNone {
			out.Decision = res.Decision
			if out.Continue == nil || *out.Continue {
				out.Reason = res.Reason
			}
		}
		if res.SystemMessage != "" {
			if out.SystemMessage != "" {
				out.SystemMessage += "\n" + res.SystemMessage
			} else {
				out.SystemMessage = res.SystemMessage
			}
		}
		if res.AdditionalContext != "" {
			out.AdditionalContext += res.AdditionalContext
		}
	}
	return out
}

// runOne executes a single hook command and parses its JSON output. The
// second return reports an exit code 2 (blocking) outcome.
func (m *Manager) runOne(ctx context.Context, command string, timeout time.Duration, in Input, opts Options) (Output, bool, error) {
	payload, err := json.Marshal(in)
	if err != nil {
		return Output{}, false, fmt.Errorf("hooks: marshal input: %w", err)
	}

	env := hookEnvironment(opts)
	res, err := execution.RunHostShell(execution.HostShellRequest{
		Context: ctx, Command: command, Dir: opts.Workspace, Timeout: timeout,
		Input: bytes.NewReader(payload), Env: env, OutputLimit: opts.OutputLimit,
	})
	if err != nil {
		return Output{}, false, fmt.Errorf("hook %q: %w", command, err)
	}
	if res.TimedOut {
		return Output{}, false, fmt.Errorf("hook %q timed out", command)
	}
	if res.ExitCode != 0 {
		if res.ExitCode == 2 {
			reason := strings.TrimSpace(res.Stderr)
			if reason == "" {
				reason = "blocked by hook (exit code 2)"
			}
			return Output{Decision: DecisionDeny, Reason: reason}, true, nil
		}
		msg := strings.TrimSpace(res.Stderr)
		if msg == "" {
			msg = fmt.Sprintf("exit %d", res.ExitCode)
		}
		return Output{}, false, fmt.Errorf("hook %q: %s", command, msg)
	}

	out := Output{}
	trimmed := strings.TrimSpace(res.Stdout)
	if trimmed == "" {
		return out, false, nil
	}
	if err := json.Unmarshal([]byte(trimmed), &out); err != nil {
		return Output{}, false, fmt.Errorf("hook %q returned invalid JSON: %w", command, err)
	}
	return out, false, nil
}

func hookEnvironment(opts Options) []string {
	// Hooks run directly on the host with the user's own environment (matching
	// Claude Code and Codex) so notifications, local tools, and webhooks work
	// without sandbox or credential-stripping interference. Project hooks are
	// gated by explicit project trust before admission.
	out := append([]string(nil), os.Environ()...)
	out = append(out, opts.Env...)
	out = append(out, "CCDP_PROJECT_DIR="+opts.Workspace, "CCDP_SESSION_ID="+opts.SessionID)
	return out
}

// PreToolUse runs the PreToolUse hooks for a tool call and returns the verdict.
func (m *Manager) PreToolUse(ctx context.Context, toolName string, args map[string]any) Output {
	return m.Run(ctx, EventPreToolUse, func(in *Input) {
		in.ToolName = toolName
		in.ToolInput = args
	})
}

// PostToolUse runs the PostToolUse hooks for a finished tool call.
func (m *Manager) PostToolUse(ctx context.Context, toolName string, args map[string]any, result string) Output {
	return m.Run(ctx, EventPostToolUse, func(in *Input) {
		in.ToolName = toolName
		in.ToolInput = args
		in.ToolResponse = result
	})
}

// PostToolUseFailure runs the PostToolUseFailure hooks for a failed tool call.
func (m *Manager) PostToolUseFailure(ctx context.Context, toolName string, args map[string]any, errMsg string) Output {
	return m.Run(ctx, EventPostToolUseFailure, func(in *Input) {
		in.ToolName = toolName
		in.ToolInput = args
		in.ToolResponse = errMsg
	})
}

// UserPromptSubmit runs the UserPromptSubmit hooks for a new user message.
func (m *Manager) UserPromptSubmit(ctx context.Context, message string, images ...ImageInput) Output {
	return m.Run(ctx, EventUserPromptSubmit, func(in *Input) {
		in.Message = message
		if len(images) > 0 {
			in.Images = append([]ImageInput(nil), images...)
		}
	})
}

// PreCompact runs the PreCompact hooks.
func (m *Manager) PreCompact(ctx context.Context) Output {
	return m.Run(ctx, EventPreCompact, nil)
}

// PostCompact runs the PostCompact hooks.
func (m *Manager) PostCompact(ctx context.Context) Output {
	return m.Run(ctx, EventPostCompact, nil)
}

// Stop runs the Stop hooks at the end of a turn. Passing active=true tells the
// hook that this turn already continued once due to a prior Stop hook.
func (m *Manager) Stop(ctx context.Context, active ...bool) Output {
	return m.Run(ctx, EventStop, func(in *Input) {
		in.StopHookActive = len(active) > 0 && active[0]
	})
}

// SessionStart runs the SessionStart hooks.
func (m *Manager) SessionStart(ctx context.Context) Output {
	return m.Run(ctx, EventSessionStart, nil)
}

// SessionEnd runs the SessionEnd hooks (session is shutting down).
func (m *Manager) SessionEnd(ctx context.Context) Output {
	return m.Run(ctx, EventSessionEnd, nil)
}

// SubagentStart runs the SubagentStart hooks when a sub-agent launches.
func (m *Manager) SubagentStart(ctx context.Context, task string) Output {
	return m.Run(ctx, EventSubagentStart, func(in *Input) {
		in.Message = task
	})
}

// SubagentStop runs the SubagentStop hooks after a sub-agent finishes.
func (m *Manager) SubagentStop(ctx context.Context, result string) Output {
	return m.Run(ctx, EventSubagentStop, func(in *Input) {
		in.SubagentResult = result
	})
}
