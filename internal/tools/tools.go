package tools

import (
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"strconv"

	"ccdp/internal/protocol"
	"ccdp/internal/toolschema"
)

// Tool is the interface implemented by every built-in tool.
type Tool interface {
	Name() string
	Description() string
	// Parameters returns a JSON Schema object for the tool's arguments.
	Parameters() map[string]any
	// Execute performs exactly one operation. args have already passed the
	// frozen definition's default preparation and validation.
	Execute(ctx *Context, args map[string]any) (Result, error)
}

// Result keeps execution output separate from its presentation and validation.
// An invalid Data value does not undo an otherwise successful operation.
type Result struct {
	Failure       *protocol.ToolFailure `json:",omitempty"`
	Process       *protocol.ProcessOutput
	CompletionIDs []string
	Text          string
	// FullText is the complete output when Text is a tool-selected preview.
	// The runtime saves it and supplies the standard ReadOutput continuation.
	FullText      string          `json:"-"`
	Data          json.RawMessage `json:",omitempty"`
	DataTruncated bool
	DataError     string
	Code          *protocol.CodeResult
}

// OutputDefiner declares the JSON schema of Result.Data, when present.
type OutputDefiner interface {
	OutputSchema() map[string]any
}

// InputDefiner supplies the original input schema for external tools whose
// advertised parameters also contain harness-owned authorization metadata.
type InputDefiner interface {
	InputSchema() map[string]any
}

// ProgramTool opts an implementation into RunCode. The registry freezes this
// host capability; a name or an external JSON schema cannot grant it.
type ProgramTool interface {
	ProgramCallable() bool
}

// RegisterBuiltins installs the standard tools and optional web tools.
func RegisterBuiltins(registry *Registry, enableWeb bool) {
	builtins := []Tool{
		NewBashTool(),
		NewProcessTool(),
		NewReadTool(),
		NewWriteTool(),
		NewEditTool(),
		NewGlobTool(),
		NewRgTool(),
		NewCodeNavigateTool(),
		NewLSTool(),
		NewTodoWriteTool(),
		NewCreateGoalTool(),
		NewGetGoalTool(),
		NewUpdateGoalTool(),
		NewAgentTool("SpawnAgent"),
		NewAgentTool("SendMessage"),
		NewAgentTool("FollowupAgent"),
		NewAgentTool("WaitAgent"),
		NewAgentTool("ListAgents"),
		NewAgentTool("ReadAgent"),
		NewAgentTool("StopAgent"),
		NewReadSkillTool(),
	}
	if enableWeb {
		registry.RegisterIn("web", NewWebFetchTool())
	}
	for _, t := range builtins {
		registry.RegisterIn("builtin", t)
	}
}

// StringArg extracts a string argument with a fallback.
func StringArg(args map[string]any, key, fallback string) string {
	if v, ok := args[key]; ok && v != nil {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return fallback
}

// IntArgChecked parses the integer forms produced by both the legacy JSON
// decoder (float64) and the strict UseNumber decoder (json.Number). It rejects
// fractional, non-finite, and out-of-range values instead of truncating them.
func IntArgChecked(args map[string]any, key string, fallback int) (int, error) {
	if v, ok := args[key]; ok && v != nil {
		switch n := v.(type) {
		case float64:
			if math.IsNaN(n) || math.IsInf(n, 0) {
				return fallback, fmt.Errorf("tools: %s must be a finite integer", key)
			}
			return checkedIntegerString(key, strconv.FormatFloat(n, 'g', -1, 64), fallback)
		case float32:
			if math.IsNaN(float64(n)) || math.IsInf(float64(n), 0) {
				return fallback, fmt.Errorf("tools: %s must be a finite integer", key)
			}
			return checkedIntegerString(key, strconv.FormatFloat(float64(n), 'g', -1, 32), fallback)
		case int:
			return n, nil
		case int8:
			return int(n), nil
		case int16:
			return int(n), nil
		case int32:
			return int(n), nil
		case int64:
			return checkedIntegerString(key, strconv.FormatInt(n, 10), fallback)
		case uint:
			return checkedIntegerString(key, strconv.FormatUint(uint64(n), 10), fallback)
		case uint8:
			return int(n), nil
		case uint16:
			return int(n), nil
		case uint32:
			return checkedIntegerString(key, strconv.FormatUint(uint64(n), 10), fallback)
		case uint64:
			return checkedIntegerString(key, strconv.FormatUint(n, 10), fallback)
		case json.Number:
			return checkedIntegerString(key, string(n), fallback)
		default:
			return fallback, fmt.Errorf("tools: %s must be an integer", key)
		}
	}
	return fallback, nil
}

func checkedIntegerString(key, value string, fallback int) (int, error) {
	rational, ok := new(big.Rat).SetString(value)
	if !ok || !rational.IsInt() {
		return fallback, fmt.Errorf("tools: %s must be an integer", key)
	}
	n := rational.Num()
	if !n.IsInt64() {
		return fallback, fmt.Errorf("tools: %s is outside int range", key)
	}
	value64 := n.Int64()
	maxInt := int64(^uint(0) >> 1)
	minInt := -maxInt - 1
	if value64 < minInt || value64 > maxInt {
		return fallback, fmt.Errorf("tools: %s is outside int range", key)
	}
	return int(value64), nil
}

// BoolArg extracts a boolean argument with a fallback (bool from JSON).
func BoolArg(args map[string]any, key string, fallback bool) bool {
	if v, ok := args[key]; ok && v != nil {
		if b, ok := v.(bool); ok {
			return b
		}
	}
	return fallback
}

// boundedToolString enforces the output admission limit at the final tool
// boundary, including status text appended after subprocess output.
func boundedToolString(ctx *Context, value string) string {
	limit := DefaultOutputLimit
	if ctx != nil && ctx.OutputLimit > 0 {
		limit = ctx.OutputLimit
	}
	if limit <= 0 || len(value) <= limit {
		return value
	}
	marker := "\n…[tool output truncated]"
	if limit <= len(marker) {
		return truncateUTF8(value, limit)
	}
	return truncateUTF8(value, limit-len(marker)) + marker
}

var capabilityArguments = func() *toolschema.Schema {
	schema, err := toolschema.Compile(map[string]any{"type": "object", "properties": map[string]any{"requested_capabilities": capabilityRequestSchema()}})
	if err != nil {
		panic(err)
	}
	return schema
}()

// WithCapabilityRequest adds the harness-owned authorization field to an
// external tool schema without mutating the extension's schema value.
func WithCapabilityRequest(schema map[string]any) map[string]any {
	copy := make(map[string]any, len(schema))
	for key, value := range schema {
		copy[key] = value
	}
	properties := map[string]any{}
	if source, ok := schema["properties"].(map[string]any); ok {
		for key, value := range source {
			properties[key] = value
		}
	}
	properties["requested_capabilities"] = capabilityRequestSchema()
	copy["properties"] = properties
	return copy
}

func capabilityRequestSchema() map[string]any {
	return map[string]any{
		"type": "array",
		"items": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"kind":      map[string]any{"type": "string", "enum": []string{"directory", "network", "local_service"}},
				"path":      map[string]any{"type": "string", "description": "Existing absolute directory whose writes and Unix socket access are requested."},
				"access":    map[string]any{"type": "string", "enum": []string{"write", "outbound"}},
				"direction": map[string]any{"type": "string", "enum": []string{"connect", "listen"}},
				"protocol":  map[string]any{"type": "string", "enum": []string{"tcp", "udp"}},
				"address":   map[string]any{"type": "string", "enum": []string{"localhost"}},
				"port":      map[string]any{"type": "integer", "minimum": 1, "maximum": 65535},
			},
			"required": []string{"kind"},
		},
		"description": "Extra sandbox capabilities for this invocation only: writes and Unix sockets in a specific directory, outbound network, or a localhost service with direction, protocol and port. Host files are readable by default except explicitly denied paths. Approval scope is one call or this session. Seatbelt matches localhost plus port and may include other host-local addresses on that port.",
	}
}

// executeText is an implementation helper, not a second tool interface.
// It collects text and declared data from a single operation.
func executeText(ctx *Context, args map[string]any, execute func(*Context) (string, error)) (Result, error) {
	var result Result
	if ctx == nil {
		ctx = &Context{}
	}
	local := ctx.WithArgs(args)
	local.dataResult = &result
	text, err := execute(local)
	result.Text = text
	return result, err
}
func (ctx *Context) recordData(value any, truncated bool) {
	if ctx.dataResult != nil {
		var err error
		ctx.dataResult.Data, err = json.Marshal(value)
		if err != nil {
			ctx.dataResult.DataError = err.Error()
		}
		ctx.dataResult.DataTruncated = truncated
	}
}
func objectOutput(properties map[string]any) map[string]any {
	return map[string]any{"type": "object", "properties": properties}
}
func scalarOutput(kind string) map[string]any { return map[string]any{"type": kind} }
func arrayOutput(item any) map[string]any     { return map[string]any{"type": "array", "items": item} }
func (*ReadTool) OutputSchema() map[string]any {
	return objectOutput(map[string]any{
		"path": scalarOutput("string"), "lines": arrayOutput(objectOutput(map[string]any{"number": scalarOutput("integer"), "text": scalarOutput("string")})),
		"preview": scalarOutput("string"),
		"offset":  scalarOutput("integer"), "end": scalarOutput("integer"), "next_offset": scalarOutput("integer"), "eof": scalarOutput("boolean"), "truncated": scalarOutput("boolean"),
	})
}
func (*ReadOutputTool) OutputSchema() map[string]any {
	return objectOutput(map[string]any{"text": scalarOutput("string"), "next": scalarOutput("integer"), "total": scalarOutput("integer"), "more": scalarOutput("boolean")})
}
func (*GlobTool) OutputSchema() map[string]any {
	return objectOutput(map[string]any{"paths": arrayOutput(scalarOutput("string")), "total": scalarOutput("integer"), "truncated": scalarOutput("boolean")})
}
func (*LSTool) OutputSchema() map[string]any {
	return objectOutput(map[string]any{"path": scalarOutput("string"), "entries": arrayOutput(objectOutput(map[string]any{"name": scalarOutput("string"), "is_dir": scalarOutput("boolean"), "size": scalarOutput("integer")})), "total": scalarOutput("integer"), "truncated": scalarOutput("boolean")})
}
func (*RgTool) OutputSchema() map[string]any {
	return objectOutput(map[string]any{"mode": scalarOutput("string"), "entries": arrayOutput(objectOutput(map[string]any{"path": scalarOutput("string"), "line": scalarOutput("integer"), "text": scalarOutput("string"), "match": scalarOutput("boolean"), "count": scalarOutput("integer")})), "offset": scalarOutput("integer"), "next_offset": scalarOutput("integer"), "truncated": scalarOutput("boolean"), "context_limited": scalarOutput("boolean"), "before": scalarOutput("integer"), "after": scalarOutput("integer")})
}

// The process view produces structured data once. Text is a separate compact
// presentation; neither programs nor the UI need to parse it back into state.
func processResult(result Result) Result {
	if result.Process != nil {
		result.Data = json.RawMessage(result.Text)
		result.DataTruncated = result.Process.Truncated
		result.Text = result.Process.Text()
	}
	return result
}
func (*BashTool) OutputSchema() map[string]any    { return processOutputSchema() }
func (*ProcessTool) OutputSchema() map[string]any { return processOutputSchema() }
func processOutputSchema() map[string]any {
	return objectOutput(map[string]any{"process_id": scalarOutput("string"), "result_id": scalarOutput("string"), "output_id": scalarOutput("string"), "status": scalarOutput("string"), "bytes_sent": scalarOutput("integer"), "eof": scalarOutput("boolean"), "exit_code": scalarOutput("integer"), "output": scalarOutput("string"), "output_tail": scalarOutput("string"), "offset": scalarOutput("integer"), "next_offset": scalarOutput("integer"), "log_path": scalarOutput("string"), "truncated": scalarOutput("boolean"), "warning": scalarOutput("string")})
}

func (ctx *Context) recordProcess(p protocol.ProcessOutput, claim bool) {
	if ctx.dataResult == nil {
		return
	}
	ctx.dataResult.Process = protocol.CloneProcessOutput(&p)
	ctx.dataResult.CompletionIDs = nil
	if claim && p.ResultID != "" {
		ctx.dataResult.CompletionIDs = []string{p.ID}
	}
}

type ReadOutputTool struct{}

func NewReadOutputTool() *ReadOutputTool { return &ReadOutputTool{} }
func (*ReadOutputTool) Name() string     { return "ReadOutput" }
func (*ReadOutputTool) Description() string {
	return "Read saved tool output by output_id, including full WebFetch text and retained logs of completed commands. offset and limit are bytes. Follow the returned offset to continue without rerunning the tool. Use Process to observe commands that are still running."
}
func (*ReadOutputTool) Parameters() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{
		"output_id": map[string]any{"type": "string", "minLength": 1},
		"offset":    map[string]any{"type": "integer", "minimum": 0, "default": 0},
		"limit":     map[string]any{"type": "integer", "minimum": 4, "maximum": 65536, "default": 16384},
	}, "required": []string{"output_id"}, "additionalProperties": false}
}
func (*ReadOutputTool) Execute(ctx *Context, args map[string]any) (Result, error) {
	return executeText(ctx, args, func(ctx *Context) (string, error) {
		if ctx.ReadOutput == nil {
			return "", fmt.Errorf("ReadOutput: session output reader is unavailable")
		}
		offset, err := IntArgChecked(args, "offset", 0)
		if err != nil {
			return "", err
		}
		limit, err := IntArgChecked(args, "limit", 16384)
		if err != nil {
			return "", err
		}
		page, err := ctx.ReadOutput(ctx, StringArg(args, "output_id", ""), int64(offset), limit)
		if err != nil {
			return "", err
		}
		// Keep continuation visible even when a requested page fills the output
		// budget. Data retains only source text, so its byte cursor never counts
		// the human-readable footer.
		for {
			footer := fmt.Sprintf("\n[bytes %d-%d of %d (end exclusive); EOF]", offset, page.Next, page.Total)
			if page.More {
				footer = fmt.Sprintf("\n[bytes %d-%d of %d (end exclusive); more content; continue with ReadOutput output_id=%q offset=%d]", offset, page.Next, page.Total, StringArg(args, "output_id", ""), page.Next)
			}
			available := ctx.outputLimit() - len(footer)
			if available < 0 {
				return "", fmt.Errorf("ReadOutput: output budget too small for pagination metadata")
			}
			if len(page.Text) <= available {
				ctx.recordData(page, page.More)
				return page.Text + footer, nil
			}
			page.Text = truncateUTF8(page.Text, available)
			if page.Text == "" {
				return "", fmt.Errorf("ReadOutput: output budget too small for metadata and content")
			}
			page.Next = int64(offset) + int64(len(page.Text))
			page.More = page.Next < page.Total
		}
	})
}

// Explicit opt-ins for ordinary operations. Session, plan, goal and agent
// control tools deliberately do not implement ProgramTool.
func (*ReadTool) ProgramCallable() bool         { return true }
func (*WriteTool) ProgramCallable() bool        { return true }
func (*EditTool) ProgramCallable() bool         { return true }
func (*GlobTool) ProgramCallable() bool         { return true }
func (*RgTool) ProgramCallable() bool           { return true }
func (*LSTool) ProgramCallable() bool           { return true }
func (*BashTool) ProgramCallable() bool         { return true }
func (*ProcessTool) ProgramCallable() bool      { return true }
func (*ReadOutputTool) ProgramCallable() bool   { return true }
func (*ReadSkillTool) ProgramCallable() bool    { return true }
func (*CodeNavigateTool) ProgramCallable() bool { return true }
func (*WebFetchTool) ProgramCallable() bool     { return true }
func (*CommandTool) ProgramCallable() bool      { return true }
