package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"ccdp/internal/compaction"
	"ccdp/internal/config"
	"ccdp/internal/messages"
	"ccdp/internal/permissions"
	"ccdp/internal/protocol"
	"ccdp/internal/sandbox"
	"ccdp/internal/session"
	"ccdp/internal/tools"
	"ccdp/internal/workspace"
)

// ToolSearch discovers deferred tools by name or keywords (the tool_search /
// defer_loading idea from Codex and Claude Code). Tools with potentially large
// schemas (MCP servers, config custom tools) are not injected inline; the
// model calls ToolSearch to fetch their schemas, after which they become
// available for the rest of the session.
type toolSearchTool struct {
	ag *Agent
}

func (t *toolSearchTool) Name() string { return "ToolSearch" }

func (t *toolSearchTool) Description() string {
	return `Load a tool by exact name or an unambiguous keyword match. Its schema
appears in the next tool catalog and stays available for this session.
Ambiguous queries return up to five candidates; choose an exact name.`
}

func (t *toolSearchTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"name": map[string]any{
				"type":        "string",
				"minLength":   1,
				"description": "The exact tool name to load.",
			},
			"query": map[string]any{
				"type":        "string",
				"minLength":   1,
				"description": "Describe the task or enter a tool name. Related matches are ranked; select a candidate by name to load it.",
			},
		},
		"oneOf": []any{
			map[string]any{"required": []string{"name"}},
			map[string]any{"required": []string{"query"}},
		},
		"additionalProperties": false,
	}
}

func (t *toolSearchTool) Execute(ctx *tools.Context, args map[string]any) (tools.Result, error) {
	ctx = ctx.WithArgs(args)
	text, err := func() (string, error) {
		name := strings.TrimSpace(tools.StringArg(ctx.Args, "name", ""))
		query := strings.ToLower(strings.TrimSpace(tools.StringArg(ctx.Args, "query", "")))

		if (name == "") == (query == "") {
			return "", fmt.Errorf("ToolSearch: provide exactly one of name or query")
		}
		lease := t.ag.services.registry.Acquire()
		keywords := toolSearchWords(query)
		type candidate struct {
			name            string
			coverage, score int
		}
		var matches []candidate
		exact := false
		for _, n := range lease.Names() {
			if t.ag.children.childState != nil && t.ag.children.childState.allowed != nil && !t.ag.children.childState.allowed[n] {
				continue
			}
			if strings.EqualFold(n, name) || strings.EqualFold(n, query) {
				matches = []candidate{{name: n}}
				exact = true
				break
			}
			if name != "" {
				continue
			}
			definition, _ := lease.Definition(n)
			if definition.ValidationError() != nil {
				continue
			}
			coverage, score := scoreToolSearch(definition, keywords)
			if score > 0 {
				matches = append(matches, candidate{n, coverage, score})
			}
		}
		if len(matches) == 0 {
			if name != "" {
				return fmt.Sprintf("No available tool named %q in this session.", name), nil
			}
			return fmt.Sprintf("No available tool matches %q in this session.", query), nil
		}
		sort.SliceStable(matches, func(i, j int) bool {
			if matches[i].coverage != matches[j].coverage {
				return matches[i].coverage > matches[j].coverage
			}
			return matches[i].score > matches[j].score
		})
		load := exact || matches[0].coverage == len(keywords) && (len(matches) == 1 || matches[1].coverage < len(keywords))
		if load {
			matches = matches[:1]
		} else {
			matches = matches[:min(5, len(matches))]
		}

		var sb strings.Builder
		if name != "" {
			fmt.Fprintf(&sb, "Found tool %q:\n\n", name)
		} else {
			fmt.Fprintf(&sb, "Tools matching %q:\n\n", query)
		}
		for _, m := range matches {
			n := m.name
			definition, _ := lease.Definition(n)
			if err := definition.ValidationError(); err != nil {
				return "", fmt.Errorf("ToolSearch: %s is unavailable because its schema is invalid: %w", n, err)
			}
			description := definition.Description
			if !load {
				fmt.Fprintf(&sb, "%s: %s\n", n, truncateRunes(description, 240))
				continue
			}
			parameters := definition.Parameters
			schema, err := json.Marshal(parameters)
			if err != nil {
				return "", fmt.Errorf("ToolSearch: encode %s schema: %w", n, err)
			}
			limit := 50 << 10
			if ctx.OutputLimit > 0 {
				limit = min(limit, ctx.OutputLimit)
			}
			if len(schema)+len(description)+sb.Len()+100 > limit {
				return "", fmt.Errorf("ToolSearch: complete schema exceeds output budget; tool not loaded")
			}
			fmt.Fprintf(&sb, "Loaded %s: %s\nIts complete schema is available in the next tool catalog.", n, description)
			// Make the discovered tool available for the rest of the session.
			if err := t.ag.persistToolDiscovery(lease.Version(), n, description, parameters); err != nil {
				return "", err
			}
		}
		if !load {
			sb.WriteString("Use name to load a candidate.")
		}
		return sb.String(), nil
	}()
	return tools.Result{Text: text}, err
}

func toolSearchWords(s string) map[string]bool {
	words := make(map[string]bool)
	for _, word := range strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		switch word {
		case "a", "an", "the", "to", "for", "of", "and", "with", "in", "by":
		default:
			words[word] = true
		}
	}
	return words
}

// Require evidence in the name, primary purpose or input fields. Mentions in
// usage notes (e.g. Read explains Bash paths) are supporting evidence only.
func scoreToolSearch(def tools.Definition, query map[string]bool) (coverage, score int) {
	name := toolSearchWords(def.Name)
	purpose, _, _ := strings.Cut(def.Description, ".")
	primary := toolSearchWords(purpose)
	props, _ := def.Parameters["properties"].(map[string]any)
	for key := range props {
		if key != "requested_capabilities" {
			for word := range toolSearchWords(key) {
				primary[word] = true
			}
		}
	}
	description := toolSearchWords(def.Description)
	anchor := false
	for word := range query {
		switch {
		case name[word]:
			anchor = true
			score += 5
		case primary[word]:
			anchor = true
			score += 3
		case description[word]:
			score++
		default:
			continue
		}
		coverage++
	}
	if !anchor || coverage*2 < len(query) {
		return 0, 0
	}
	return coverage, score
}

// markDiscovered records that a deferred tool was surfaced via ToolSearch.
func (a *Agent) markDiscovered(name string) {
	a.mu.Lock()
	a.discovery.discovered[name] = true
	a.mu.Unlock()
}

// isDiscovered reports whether a deferred tool has been surfaced.
func (a *Agent) isDiscovered(name string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.discovery.discovered[name]
}

func (a *Agent) semanticNavigate(ctx context.Context, cfg config.Config, sb *sandbox.Sandbox, op, path string, line, character int) (string, error) {
	if path == "" {
		return "", fmt.Errorf("semantic navigation requires path")
	}
	keys := []string{}
	for key := range cfg.LanguageServers {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		server := cfg.LanguageServers[key]
		matches := false
		for _, ext := range server.Extensions {
			if strings.EqualFold(filepath.Ext(path), ext) {
				matches = true
			}
		}
		if !matches {
			continue
		}
		args := map[string]any{"command": formatExternalCommand(server.Argv), "language_server": key}
		if e := a.precheckCommand("Bash", args, permissions.KindShell); e != nil {
			return "", e
		}
		if e := a.authorizeCommand(ctx, protocol.CommandID(nextRuntimeID("lsp")), "Bash", args, permissions.KindShell); e != nil {
			return "", e
		}
		locations, e := workspace.LanguageQuery(ctx, cfg.Workspace, path, op, line, character, server, sb)
		if e != nil {
			return "", e
		}
		b, e := json.Marshal(map[string]any{"source": "lsp", "position_encoding": "utf-16", "locations": locations})
		return string(b), e
	}
	return "", fmt.Errorf("no trusted language server configured for %s; use Rg and Read", filepath.Ext(path))
}

func renderToolOutput(message messages.Message) string {
	return compaction.RenderToolOutput(message)
}

// readOutput grants access only to tool output referenced by this session.
// Request bodies, images, and another session's blobs are not output IDs.
func (a *Agent) readOutput(ctx context.Context, outputID string, offset int64, limit int) (protocol.OutputPage, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if outputID == "" {
		return protocol.OutputPage{}, errors.New("output_id is required; use the ID in a tool result")
	}
	if offset < 0 {
		return protocol.OutputPage{}, errors.New("negative output offset")
	}
	if err := ctx.Err(); err != nil {
		return protocol.OutputPage{}, err
	}
	p := a.persistenceHandle()
	if p == nil {
		return protocol.OutputPage{}, session.ErrClosed
	}
	ref, blobs, err := p.OutputArtifact(outputID)
	if err != nil {
		return protocol.OutputPage{}, err
	}
	if offset > ref.Size {
		return protocol.OutputPage{}, errors.New("offset is outside output")
	}
	if err := ctx.Err(); err != nil {
		return protocol.OutputPage{}, err
	}
	if blobs == nil {
		return protocol.OutputPage{}, errors.New("output artifact unavailable")
	}
	if limit <= 0 {
		limit = 16 << 10
	}
	limit = min(limit, 64<<10)
	// One lookahead byte identifies a split final rune; a tiny requested page
	// must still hold at least one complete UTF-8 character.
	data, err := blobs.ReadRange(ref, offset, max(limit+1, utf8.UTFMax))
	if err != nil {
		return protocol.OutputPage{}, err
	}
	page, err := outputPage(string(data), 0, limit)
	page.Next += offset
	page.Total = ref.Size
	page.More = page.Next < ref.Size
	return page, err
}

func outputPage(text string, offset int64, limit int) (protocol.OutputPage, error) {
	if offset < 0 || offset > int64(len(text)) {
		return protocol.OutputPage{}, errors.New("offset is outside output")
	}
	if limit <= 0 {
		limit = 16 << 10
	}
	limit = min(limit, 64<<10)
	start := int(offset)
	if start < len(text) && !utf8.RuneStart(text[start]) {
		return protocol.OutputPage{}, errors.New("offset is not a UTF-8 boundary")
	}
	end := min(len(text), start+limit)
	for end > start && end < len(text) && !utf8.RuneStart(text[end]) {
		end--
	}
	if end == start && start < len(text) {
		_, size := utf8.DecodeRuneInString(text[start:])
		end += size
	}
	return protocol.OutputPage{Text: text[start:end], Next: int64(end), Total: int64(len(text)), More: end < len(text)}, nil
}

// Output validation retains the full schema in the registry; model-facing
// descriptions need only field names and types for accessing result.data.
func outputShape(schema map[string]any) string {
	kind, _ := schema["type"].(string)
	switch kind {
	case "object":
		properties, ok := schema["properties"].(map[string]any)
		if !ok {
			break
		}
		fields := make([]string, 0, len(properties))
		for name, value := range properties {
			child, ok := value.(map[string]any)
			if !ok {
				return encodedShape(schema)
			}
			fields = append(fields, name+":"+outputShape(child))
		}
		slices.Sort(fields)
		return "{" + strings.Join(fields, ",") + "}"
	case "array":
		if item, ok := schema["items"].(map[string]any); ok {
			return "[" + outputShape(item) + "]"
		}
	case "string", "integer", "number", "boolean", "null":
		return kind
	}
	return encodedShape(schema)
}

func encodedShape(schema map[string]any) string {
	data, _ := json.Marshal(schema)
	return string(data)
}
