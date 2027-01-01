package llm

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
)

// This file implements the Anthropic Messages wire (POST /v1/messages + the
// Messages Events API) for the same Provider surface as the Chat Completions
// and Responses clients. It is wire-only and minimal: text, extended thinking,
// function calls and terminal usage. Auth uses the official x-api-key header.

// anthropicThinking requests thinking on the Messages wire. The only shape we
// send is adaptive: budget_tokens-style "enabled" thinking is rejected by
// current models, and depth is carried by anthropicOutputConfig instead.
type anthropicThinking struct {
	Type string `json:"type"`
}

// anthropicOutputConfig carries the request-level output controls; effort is
// the API-side reasoning depth (low|medium|high|max) paired with the
// effort-2025-11-24 beta header, and format carries structured JSON output.
type anthropicOutputConfig struct {
	Effort string                 `json:"effort,omitempty"`
	Format *anthropicOutputFormat `json:"format,omitempty"`
}

type anthropicOutputFormat struct {
	Type   string         `json:"type"`
	Schema map[string]any `json:"schema"`
}

// anthropicTool is an Anthropic function tool declaration.
type anthropicTool struct {
	DeferLoading bool           `json:"defer_loading,omitempty"`
	Name         string         `json:"name"`
	Description  string         `json:"description,omitempty"`
	InputSchema  map[string]any `json:"input_schema"`
}

// anthropicMessage is one entry of the top-level `messages` array.
type anthropicMessage struct {
	Role    string `json:"role"`
	Content any    `json:"content"`
}

// anthropicBodyRequest is the Messages Create payload we send. `stream` is
// always true; the adapter consumes the streaming Events API.
type anthropicBodyRequest struct {
	Model       string                 `json:"model"`
	MaxTokens   int                    `json:"max_tokens"`
	System      any                    `json:"system,omitempty"`
	Messages    []anthropicMessage     `json:"messages"`
	Tools       []anthropicTool        `json:"tools,omitempty"`
	Thinking    *anthropicThinking     `json:"thinking,omitempty"`
	OutputCfg   *anthropicOutputConfig `json:"output_config,omitempty"`
	Temperature *float64               `json:"temperature,omitempty"`
	TopP        *float64               `json:"top_p,omitempty"`
	Stream      bool                   `json:"stream"`
}

// anthropicDefaultMaxTokens is the fallback when the caller did not supply a
// max_tokens; Anthropic requires it and has no meaningful default.
const anthropicDefaultMaxTokens = 4096

// Beta headers required by the adaptive-thinking and effort controls. The
// effort scale (low|medium|high|max) is validated by the API; "none" sends no
// thinking block at all.
const (
	anthropicInterleavedThinkingBeta = "interleaved-thinking-2025-05-14"
	anthropicEffortBeta              = "effort-2025-11-24"
	anthropicInlineToolsBeta         = "inline-tools-2026-09-15"
	anthropicToolPlaceholder         = "__ccdp_deferred_placeholder__"
)

// anthropicEffort folds ccdp's effort scale into the four values the Messages
// API accepts for output_config.effort (minimal→low, xhigh→high); anything
// else, including "none", sends no thinking block at all.
func anthropicEffort(effort string) string {
	switch effort {
	case "none":
		return ""
	case "minimal", "low":
		return "low"
	case "medium":
		return "medium"
	case "high", "xhigh":
		return "high"
	case "max":
		return "max"
	default:
		return ""
	}
}

// anthropicBetaHeader returns the anthropic-beta value the marshaled body
// requires: adaptive thinking needs the interleaved-thinking beta and
// output_config.effort needs the effort beta. The deferred placeholder marks
// native catalog requests, which require the inline-tools beta from request one.
func anthropicBetaHeader(body []byte) string {
	var doc struct {
		Tools     []anthropicTool        `json:"tools"`
		Thinking  *json.RawMessage       `json:"thinking"`
		OutputCfg *anthropicOutputConfig `json:"output_config"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return ""
	}
	var betas []string
	for _, tool := range doc.Tools {
		if tool.Name == anthropicToolPlaceholder && tool.DeferLoading {
			betas = append(betas, anthropicInlineToolsBeta)
			break
		}
	}
	if doc.Thinking != nil {
		betas = append(betas, anthropicInterleavedThinkingBeta)
	}
	if doc.OutputCfg != nil && doc.OutputCfg.Effort != "" {
		betas = append(betas, anthropicEffortBeta)
	}
	return strings.Join(betas, ", ")
}

// Match a rejection of the feature itself. For example, an invalid schema
// inside a tool_addition is an ordinary validation error.
const (
	inlineToolFeature = `\b(?:tool_addition|tool_removal|defer_loading|` + anthropicInlineToolsBeta + `)\b`
	quotedFeature     = `["'\x60]?` + inlineToolFeature + `["'\x60]?`
	rejectionSubject  = `(?:content block type|content type|block type|type|variant|tag|beta(?: flag| header)?|field|parameter|value(?:\(s\)|s)?)`
)

var inlineToolRejection = regexp.MustCompile(`(?i)\b(?:unsupported|unknown|unrecognized|unexpected|invalid)\s+(?:` +
	rejectionSubject + `\s*[:=]?\s*)?` + quotedFeature + `|` +
	quotedFeature + `[\s:]+(?:is |are )?(?:unsupported|not supported|not permitted|not allowed|unrecognized|extra inputs are not permitted)\b`)

func rejectsAnthropicInlineTools(err error, body []byte) bool {
	var rejection *HTTPRejection
	if !errors.As(err, &rejection) || (rejection.StatusCode != http.StatusBadRequest && rejection.StatusCode != http.StatusUnprocessableEntity) {
		return false
	}
	return inlineToolRejection.MatchString(rejection.Message) && strings.Contains(anthropicBetaHeader(body), anthropicInlineToolsBeta)
}

// blocksForContent converts a ChatMessage content value (string or parts list)
// into Anthropic content blocks (text and base64 images).
func anthropicBlocks(content any) ([]map[string]any, error) {
	if content == nil {
		return []map[string]any{{"type": "text", "text": ""}}, nil
	}
	if s, ok := content.(string); ok {
		if strings.TrimSpace(s) == "" {
			return []map[string]any{{"type": "text", "text": ""}}, nil
		}
		return []map[string]any{{"type": "text", "text": s}}, nil
	}
	parts, ok := content.([]ContentPart)
	if !ok {
		// Prepared calls round-trip through JSON, so parts arrive as []any.
		raw, err := json.Marshal(content)
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &parts); err != nil {
			return nil, fmt.Errorf("llm: invalid Anthropic content: %w", err)
		}
	}
	blocks := make([]map[string]any, 0, len(parts))
	for _, p := range parts {
		switch p.Type {
		case "text":
			blocks = append(blocks, map[string]any{"type": "text", "text": p.Text})
		case "image", "image_url":
			if p.ImageURL == nil || p.ImageURL.URL == "" {
				return nil, fmt.Errorf("llm: image content requires a URL")
			}
			mediaType, data, err := parseDataURL(p.ImageURL.URL)
			if err != nil {
				return nil, err
			}
			blocks = append(blocks, map[string]any{
				"type": "image",
				"source": map[string]any{
					"type":       "base64",
					"media_type": mediaType,
					"data":       data,
				},
			})
		default:
			return nil, fmt.Errorf("llm: unsupported Anthropic content part %q", p.Type)
		}
	}
	return blocks, nil
}

// applyAnthropicCacheControl allocates cache breakpoints across the whole
// request. A breakpoint covers its prefix, so only the end of the contiguous
// stable system prefix needs one. Dynamic sections must not create additional
// system boundaries. History breakpoints reuse the first text and latest tool
// result without inventing empty text blocks for image-only messages.
func applyAnthropicCacheControl(system []map[string]any, metadata []SystemBlock, messages []anthropicMessage) {
	const maxBreakpoints = 4
	remaining := maxBreakpoints
	mark := func(block map[string]any) {
		if block == nil || remaining == 0 {
			return
		}
		if _, exists := block["cache_control"]; exists {
			return
		}
		block["cache_control"] = map[string]any{"type": "ephemeral"}
		remaining--
	}
	lastStable := -1
	for i, block := range metadata {
		if !block.Cacheable {
			break
		}
		if strings.TrimSpace(block.Text) != "" {
			lastStable = i
		}
	}
	if lastStable >= 0 {
		mark(system[lastStable])
	}
	if len(messages) == 0 {
		return
	}
	if first, ok := messages[0].Content.([]map[string]any); ok {
		for _, block := range first {
			if text, ok := block["text"].(string); block["type"] == "text" && ok && strings.TrimSpace(text) != "" {
				mark(block)
				break
			}
		}
	}
	if last, ok := messages[len(messages)-1].Content.([]map[string]any); ok {
		for i := len(last) - 1; i >= 0; i-- {
			if last[i]["type"] == "tool_result" || last[i]["type"] == "tool_addition" || last[i]["type"] == "tool_removal" {
				mark(last[i])
				break
			}
		}
	}
}

// toolUseBlock builds an Anthropic tool_use content block from a tool call.
func toolUseBlock(tc ToolCall) map[string]any {
	input := json.RawMessage(tc.Function.Arguments.String())
	return map[string]any{"type": "tool_use", "id": tc.ID, "name": tc.Function.Name, "input": input}
}

func (c *Client) anthropicToolProjection(req CompletionRequest) toolProjection {
	full := toolProjection{tools: req.Tools}
	if _, plain := c.plainAnthropicTools.Load(req.Model); plain {
		return full
	}
	projection := projectTools(req)
	// Inline tools need an initially active tool, and the placeholder name must
	// not shadow a real declaration.
	if len(projection.tools) == 0 {
		return full
	}
	for _, tool := range slices.Concat(req.Tools, projection.tools) {
		if tool.Function.Name == anthropicToolPlaceholder {
			return full
		}
	}
	// A real tool may have used the reserved name and then been removed. Its
	// historical definition would still replace the deferred placeholder.
	for _, update := range projection.updates {
		for _, tool := range update.Added {
			if tool.Name == anthropicToolPlaceholder {
				return full
			}
		}
	}
	return projection
}

// anthropicBody builds the Anthropic Messages request payload.
func (c *Client) anthropicBody(req CompletionRequest) ([]byte, error) {
	projection := c.anthropicToolProjection(req)
	var system strings.Builder
	messages := make([]anthropicMessage, 0, len(req.Messages)+4)
	var pending []anthropicMessage
	flush := func() { messages = append(messages, pending...); pending = nil }
	for i, m := range req.Messages {
		if update := projection.updates[i]; update != nil {
			var blocks []map[string]any
			redefined := make(map[string]bool)
			for _, tool := range update.Added {
				redefined[tool.Name] = true
			}
			for _, name := range update.Removed {
				if !redefined[name] {
					blocks = append(blocks, map[string]any{"type": "tool_removal", "tool": map[string]any{"type": "tool_reference", "name": name}})
				}
			}
			for _, tool := range update.Added {
				definition := anthropicTool{Name: tool.Name, Description: tool.Description, InputSchema: tool.Parameters}
				blocks = append(blocks, map[string]any{"type": "tool_addition", "tool": map[string]any{"type": "tool_definition", "definition": definition}})
			}
			if len(blocks) > 0 {
				pending = append(pending, anthropicMessage{Role: "system", Content: blocks})
			}
		}
		if m.ToolUpdate != nil && (m.Content == nil || contentString(m.Content) == "") {
			continue
		}
		// Do not insert a catalog update between tool_use and tool_result.
		if m.Role == "assistant" {
			flush()
		}
		switch m.Role {
		case "system":
			// Structured blocks replace only the leading prompt. Later
			// system messages carry session context and must still be sent.
			if i == 0 && len(req.SystemBlocks) > 0 {
				continue
			}
			if system.Len() > 0 {
				system.WriteString("\n\n")
			}
			system.WriteString(contentString(m.Content))
			continue
		case "tool":
			// Anthropic delivers tool results as `user` messages holding
			// tool_result blocks that must follow the assistant's tool_use.
			messages = append(messages, anthropicMessage{
				Role: "user",
				Content: []map[string]any{{
					"type":        "tool_result",
					"tool_use_id": m.ToolCallID,
					"content":     contentString(m.Content),
				}},
			})
			continue
		}
		if m.Role == "assistant" && m.ProviderWire == "anthropic" && m.ProviderOrigin != "" && m.ProviderOrigin == c.providerOrigin && len(m.ProviderContent) > 0 {
			var blocks []map[string]any
			for _, raw := range m.ProviderContent {
				var block map[string]any
				decoder := json.NewDecoder(strings.NewReader(string(raw)))
				decoder.UseNumber()
				if err := decoder.Decode(&block); err != nil {
					return nil, err
				}
				blocks = append(blocks, block)
			}
			messages = append(messages, anthropicMessage{Role: m.Role, Content: blocks})
			continue
		}
		blocks, err := anthropicBlocks(m.Content)
		if err != nil {
			return nil, err
		}
		// Reattach historical tool calls on the assistant message so resumed
		// conversations re-pair tool_use with their tool_result blocks.
		for _, tc := range m.ToolCalls {
			blocks = append(blocks, toolUseBlock(tc))
		}
		if len(blocks) == 0 {
			continue
		}
		messages = append(messages, anthropicMessage{Role: m.Role, Content: blocks})
	}

	flush()
	maxTokens := anthropicDefaultMaxTokens
	if req.MaxTokens != nil && *req.MaxTokens > 0 {
		maxTokens = *req.MaxTokens
	}

	// Anthropic accepts system as either a plain string (fallback) or an array
	// of content blocks. When the caller supplies structured SystemBlocks we
	// emit the array and mark the stable (cacheable) sections with
	// cache_control so a long session reuses their token cost on every turn.
	var systemValue any
	var systemBlocks []map[string]any
	if len(req.SystemBlocks) > 0 {
		sys := make([]map[string]any, 0, len(req.SystemBlocks))
		for _, b := range req.SystemBlocks {
			block := map[string]any{"type": "text", "text": b.Text}
			sys = append(sys, block)
		}
		if system.Len() > 0 {
			sys = append(sys, map[string]any{"type": "text", "text": system.String()})
		}
		systemBlocks = sys
		systemValue = sys
	} else if system.Len() > 0 {
		systemValue = system.String()
	}
	applyAnthropicCacheControl(systemBlocks, req.SystemBlocks, messages)

	br := anthropicBodyRequest{
		Model:     req.Model,
		MaxTokens: maxTokens,
		System:    systemValue,
		Messages:  messages,
		Stream:    true,
	}
	if len(projection.tools) > 0 {
		for _, t := range projection.tools {
			if t.Function.Name == "" {
				continue
			}
			br.Tools = append(br.Tools, anthropicTool{
				Name:        t.Function.Name,
				Description: t.Function.Description,
				InputSchema: t.Function.Parameters,
			})
		}
	}
	if projection.native {
		br.Tools = append(br.Tools, anthropicTool{Name: anthropicToolPlaceholder, Description: "Reserved placeholder. Never available. Never call this.", InputSchema: map[string]any{"type": "object", "properties": map[string]any{}, "required": []string{}}, DeferLoading: true})
	}
	effort := anthropicEffort(req.ReasoningEffort)
	if req.NativeXHigh && req.ReasoningEffort == "xhigh" {
		effort = "xhigh"
	}
	if effort != "" {
		br.Thinking = &anthropicThinking{Type: "adaptive"}
		br.OutputCfg = &anthropicOutputConfig{Effort: effort}
	} else if req.Thinking != nil && req.Thinking.Type == "enabled" {
		br.Thinking = &anthropicThinking{Type: "adaptive"}
	}
	if rf := c.activeResponseFormat(req); rf != nil {
		if br.OutputCfg == nil {
			br.OutputCfg = &anthropicOutputConfig{}
		}
		br.OutputCfg.Format = &anthropicOutputFormat{
			Type:   "json_schema",
			Schema: rf.Schema,
		}
	}
	br.Temperature = req.Temperature
	br.TopP = req.TopP
	return json.Marshal(br)
}

// parseDataURL extracts media type and base64 payload from a data URL.
func parseDataURL(raw string) (mediaType, data string, err error) {
	const prefix = "data:"
	if !strings.HasPrefix(raw, prefix) {
		return "", "", fmt.Errorf("llm: image URL is not a data URL")
	}
	rest := raw[len(prefix):]
	meta, payload, ok := strings.Cut(rest, ",")
	if !ok {
		return "", "", fmt.Errorf("llm: malformed image data URL")
	}
	meta, _, _ = strings.Cut(meta, ";") // drop any ;charset=...
	mediaType = meta
	if payload != "" {
		// Some providers pre-decode the base64; normalize the known padding.
		if dec, err := base64.StdEncoding.DecodeString(payload); err == nil {
			data = base64.StdEncoding.EncodeToString(dec)
		} else {
			data = payload
		}
	}
	return mediaType, data, nil
}

// --- SSE event shapes ---------------------------------------------------

type anthropicUsage struct {
	InputTokens  *int `json:"input_tokens"`
	OutputTokens *int `json:"output_tokens"`
	// Cache read/creation are pointers so an explicit zero ("the provider
	// reports no cache for this request") stays distinguishable from a payload
	// that omits the fields entirely (cache presence genuinely unknown).
	CacheReadInputTokens     *int `json:"cache_read_input_tokens"`
	CacheCreationInputTokens *int `json:"cache_creation_input_tokens"`
}

// intValue dereferences an optional usage counter, treating an absent field as
// zero. Callers that need to tell "absent" from "explicit zero" check the
// pointer directly; callers that only sum totals use this.
func intValue(v *int) int {
	if v == nil {
		return 0
	}
	return *v
}

type anthropicStreamMessage struct {
	Usage *anthropicUsage `json:"usage,omitempty"`
}

type anthropicStreamBlock struct {
	Type      string          `json:"type"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Text      string          `json:"text,omitempty"`
	Thinking  string          `json:"thinking,omitempty"`
	Signature string          `json:"signature,omitempty"`
	Data      string          `json:"data,omitempty"`
	Input     json.RawMessage `json:"input,omitempty"`
}

type anthropicStreamDelta struct {
	Type        string `json:"type"`
	Text        string `json:"text,omitempty"`
	Thinking    string `json:"thinking,omitempty"`
	PartialJSON string `json:"partial_json,omitempty"`
	Signature   string `json:"signature,omitempty"`
	StopReason  string `json:"stop_reason,omitempty"`
}

type anthropicErr struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

type anthropicEvent struct {
	Type         string                  `json:"type"`
	Message      *anthropicStreamMessage `json:"message,omitempty"`
	Index        int                     `json:"index"`
	ContentBlock *anthropicStreamBlock   `json:"content_block,omitempty"`
	Delta        *anthropicStreamDelta   `json:"delta,omitempty"`
	Usage        *anthropicUsage         `json:"usage,omitempty"`
	Error        *anthropicErr           `json:"error,omitempty"`
}

func anthropicFinishReason(s string) string {
	switch s {
	case "end_turn", "stop_sequence":
		return "stop"
	case "max_tokens":
		return "length"
	case "tool_use":
		return "tool_calls"
	default:
		if s == "" {
			return s
		}
		return s
	}
}

// anthropicStreamOnce is the Messages-wire counterpart of streamOnce. It shares
// the HTTP/retry classification (postStream) and returns the same shape so the
// owning stream loop is wire-agnostic.
func (c *Client) anthropicStreamOnce(ctx context.Context, body []byte, onDelta func(string), onReasoning func(string)) (result StreamResult, retryable bool, emitted bool, retryAfter time.Duration, err error) {
	hr, retryable, retryAfter, err := c.postStream(ctx, c.baseURL+"/messages", body)
	if err != nil {
		return StreamResult{}, retryable, false, retryAfter, err
	}
	defer hr.Body.Close()

	type slot struct {
		id, name string
		input    json.RawMessage
		args     strings.Builder
	}
	blockDone := observeBlocks(ctx)
	toolSlots := map[int]*slot{}
	callAt := func(idx int) *ToolCall {
		s := toolSlots[idx]
		if s == nil {
			return nil
		}
		// Some Messages endpoints supply the entire input in the start
		// event. Once deltas arrive they are authoritative, even if truncated.
		args := s.args.String()
		if args == "" {
			args = string(s.input)
		}
		return &ToolCall{ID: s.id, Index: idx, Type: "function", Function: Function{Name: s.name, Arguments: ArgumentsJSON(args)}}
	}
	providerBlocks := map[int]map[string]any{}
	// The thinking phase ends when a non-thinking block (text/tool_use) starts,
	// when the thinking block stops, or at message_delta — claude uses the first
	// text/tool_use block start to stop its thinking mode. Each boundary closes
	// the shared reasoning phase, which emits the empty text delta that lets the
	// runtime finalize the reasoning cell instead of keeping "thinking" active
	// through the whole reply.
	thinking := &reasoningPhase{onDelta: onDelta}

	// applyUsage normalizes Anthropic accounting into the shape the rest of the
	// pipeline assumes: PromptTokens is the whole prompt (cached and uncached),
	// and CachedTokens is the cached subset of it. Anthropic reports
	// input_tokens with cache reads and writes excluded, so treating it as the
	// prompt total understates the context and makes the cached/total ratio
	// meaningless (>100%). A usage block that carries neither input nor cache
	// fields (a real message_delta reports only output_tokens) is ignored
	// instead of zeroing the totals established at message_start.
	applyUsage := func(u *anthropicUsage) {
		if u == nil {
			return
		}
		hasInput := u.InputTokens != nil || u.CacheReadInputTokens != nil || u.CacheCreationInputTokens != nil
		if hasInput {
			result.PromptReported = true
			result.PromptTokens = intValue(u.InputTokens) + intValue(u.CacheReadInputTokens) + intValue(u.CacheCreationInputTokens)
		}
		if u.CacheReadInputTokens != nil {
			result.CachedTokens = *u.CacheReadInputTokens
			result.CacheReported = true
		}
	}

	var textBuffer, reasoningBuffer strings.Builder
	defer func() {
		result.Text = textBuffer.String()
		result.Reasoning = reasoningBuffer.String()
		result.ProviderWire = "anthropic"
		result.ProviderOrigin = c.providerOrigin
		indexes := make([]int, 0, len(providerBlocks))
		for index := range providerBlocks {
			indexes = append(indexes, index)
		}
		sort.Ints(indexes)
		for _, index := range indexes {
			block := providerBlocks[index]
			if s := toolSlots[index]; s != nil && s.args.Len() > 0 && block["type"] == "tool_use" {
				var input any
				decoder := json.NewDecoder(strings.NewReader(s.args.String()))
				decoder.UseNumber()
				if decoder.Decode(&input) == nil {
					block["input"] = input
				}
			}
			raw, _ := json.Marshal(block)
			result.ProviderContent = append(result.ProviderContent, raw)
		}
	}()
	emitDelta := func(s string) {
		if s == "" {
			return
		}
		textBuffer.WriteString(s)
		emitted = true
		thinking.markClosed()
		if onDelta != nil {
			onDelta(s)
		}
	}
	emitReasoning := func(s string) {
		if s == "" {
			return
		}
		reasoningBuffer.WriteString(s)
		emitted = true
		thinking.start()
		if onReasoning != nil {
			onReasoning(s)
		}
	}

	terminal := false
	scanner := bufio.NewScanner(hr.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
loop:
	for scanner.Scan() {
		select {
		case <-ctx.Done():
			return result, false, emitted, 0, ctx.Err()
		default:
		}
		line := strings.TrimSpace(scanner.Text())
		if line == "" || !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "[DONE]" {
			break loop
		}
		var ev anthropicEvent
		if json.Unmarshal([]byte(payload), &ev) != nil {
			continue
		}
		switch ev.Type {
		case "error":
			message := "anthropic error"
			kind := ""
			if ev.Error != nil && ev.Error.Message != "" {
				message = ev.Error.Message
				kind = ev.Error.Type
			}
			result.FinishReason = "error"
			return result, false, emitted, 0, structuredProviderError(message, kind, "")
		case "message_start":
			if ev.Message != nil {
				applyUsage(ev.Message.Usage)
			}
		case "content_block_start":
			if ev.ContentBlock != nil {
				var rawEvent struct {
					Block map[string]any `json:"content_block"`
				}
				decoder := json.NewDecoder(strings.NewReader(payload))
				decoder.UseNumber()
				_ = decoder.Decode(&rawEvent)
				block := rawEvent.Block
				if block["type"] == "tool_use" && block["input"] == nil {
					block["input"] = map[string]any{}
				}
				providerBlocks[ev.Index] = block
				switch ev.ContentBlock.Type {
				case "thinking", "redacted_thinking":
					thinking.start()
					if ev.ContentBlock.Type == "thinking" {
						emitReasoning(ev.ContentBlock.Thinking)
					}
				case "text":
					emitDelta(ev.ContentBlock.Text)
				case "tool_use":
					// claude stops thinking mode when a tool input block starts.
					thinking.end()
					toolSlots[ev.Index] = &slot{id: ev.ContentBlock.ID, name: ev.ContentBlock.Name, input: ev.ContentBlock.Input}
				}
			}
		case "content_block_stop":
			blockDone(ev.Index, callAt(ev.Index))
			// A thinking block ending also ends the thinking phase (a subsequent
			// text/tool_use block starts in the same break).
			thinking.end()
		case "content_block_delta":
			if ev.Delta == nil {
				continue
			}
			if block := providerBlocks[ev.Index]; block != nil {
				switch ev.Delta.Type {
				case "text_delta":
					block["text"], _ = block["text"].(string)
					block["text"] = block["text"].(string) + ev.Delta.Text
				case "thinking_delta":
					old, _ := block["thinking"].(string)
					block["thinking"] = old + ev.Delta.Thinking
				case "signature_delta":
					old, _ := block["signature"].(string)
					block["signature"] = old + ev.Delta.Signature
				}
			}
			switch ev.Delta.Type {
			case "text_delta":
				emitDelta(ev.Delta.Text)
			case "thinking_delta":
				emitReasoning(ev.Delta.Thinking)
			case "input_json_delta":
				if s := toolSlots[ev.Index]; s != nil {
					s.args.WriteString(ev.Delta.PartialJSON)
				}
			}
		case "message_delta":
			thinking.end()
			applyUsage(ev.Usage)
			if ev.Usage != nil && ev.Usage.OutputTokens != nil {
				result.CompletionReported = true
				result.CompletionTok = *ev.Usage.OutputTokens
			}
			if ev.Delta != nil && ev.Delta.StopReason != "" {
				result.FinishReason = anthropicFinishReason(ev.Delta.StopReason)
			}
		case "message_stop":
			terminal = true
			break loop
		}
	}

	// The stream can end while reasoning is still open (broken connection, or a
	// provider that sent no further boundary event): the caller must not be left
	// holding an unfinished thinking cell.
	thinking.end()

	// Materialize tool calls in content-block index order.
	indexes := make([]int, 0, len(toolSlots))
	for idx := range toolSlots {
		indexes = append(indexes, idx)
	}
	sort.Ints(indexes)
	for _, idx := range indexes {
		s := toolSlots[idx]
		if s.id == "" || s.name == "" {
			continue
		}
		result.ToolCalls = append(result.ToolCalls, *callAt(idx))
	}

	if serr := scanner.Err(); serr != nil {
		return result, true, emitted, 0, &RetryableError{Err: fmt.Errorf("llm: read stream: %w", serr)}
	}
	if ctx.Err() != nil {
		return result, false, emitted, 0, ctx.Err()
	}
	if !terminal {
		result.ToolCalls = nil
		return result, !emitted, emitted, 0, &RetryableError{Err: fmt.Errorf("llm: incomplete anthropic stream: %w", io.ErrUnexpectedEOF)}
	}
	return result, false, emitted, 0, nil
}
