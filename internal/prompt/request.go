package prompt

import (
	"encoding/json"
	"net/url"
	"strings"

	"ccdp/internal/compaction"
	"ccdp/internal/config"
	"ccdp/internal/jsonvalue"
	"ccdp/internal/llm"
	"ccdp/internal/messages"
)

// EstimateToolsTokens estimates the wire cost of the tool schemas so the
// context-usage breakdown can split total tokens into messages / tools / system.
func EstimateToolsTokens(tools []llm.ToolDef) int {
	total := 0
	for _, t := range tools {
		total += llm.EstimateTokens(t.Function.Name + "\n" + t.Function.Description)
		if p, err := json.Marshal(t.Function.Parameters); err == nil {
			total += llm.EstimateTokens(string(p))
		}
		total += 12 // per-tool schema overhead
	}
	return total
}

func CloneToolDefs(src []llm.ToolDef) []llm.ToolDef {
	dst := make([]llm.ToolDef, len(src))
	for i, def := range src {
		dst[i] = def
		dst[i].Function.Parameters = jsonvalue.Clone(def.Function.Parameters)
	}
	return dst
}

// Build returns the projected request even if an attachment failed, for budget
// estimates. Callers must check the error before sending the request.
func Build(cfg config.Config, model, sys string, history []messages.Message, frozenTools []llm.ToolDef, load ImageLoader) (llm.CompletionRequest, error) {
	var imageErr error
	// Hard guarantee: never put an unpaired tool_call / tool message on the
	// wire, whatever a history rewrite left behind (providers 400).
	history = SanitizeToolPairs(history)
	msgs := make([]llm.ChatMessage, 0, len(history)+1)
	msgs = append(msgs, llm.ChatMessage{Role: "system", Content: sys})
	supportsImages := cfg.SupportsImagesFor(model)
	deepSeek := isDeepSeekModel(cfg, model)
	var imageBytes int64

	for _, m := range history {
		switch m.Role {
		case messages.RoleSystem:
			msgs = append(msgs, llm.ChatMessage{Role: "system", Content: m.Content, ToolUpdate: messages.CloneToolUpdate(m.ToolUpdate)})
		case messages.RoleUser:
			if !supportsImages {
				msgs = append(msgs, llm.ChatMessage{Role: "user", Content: omitImagesFromMessage(m)})
				continue
			}
			// Multi-modal: canonical inputs use their frozen attachment blobs.
			parts, used, hasImage, err := load.Parts(m, MaxAttachmentBytes-imageBytes)
			if imageErr == nil {
				imageErr = err
			}
			if hasImage && len(parts) > 0 {
				imageBytes += used
				msgs = append(msgs, llm.ChatMessage{Role: "user", Content: parts})
				continue
			}
			msgs = append(msgs, llm.ChatMessage{Role: "user", Content: m.Content})
		case messages.RoleAssistant:
			cm := llm.ChatMessage{Role: "assistant", Content: m.Content, ProviderOrigin: m.ProviderOrigin, ProviderWire: m.ProviderWire, ProviderContent: messages.CloneProviderBlocks(m.ProviderContent)}
			if deepSeek {
				cm.ReasoningContent = m.ReasoningContent
			}
			if len(m.ToolCalls) > 0 {
				cm.ToolCalls = WireToolCalls(m.ToolCalls)
			}
			msgs = append(msgs, cm)
		case messages.RoleTool:
			msgs = append(msgs, llm.ChatMessage{
				Role:       "tool",
				ToolCallID: m.ToolCallID,
				Content:    compaction.RenderToolOutput(m),
			})
		}
	}

	// Tool schemas are part of the same frozen step snapshot as the provider
	// binding and history. Never re-read the registry after admission.
	toolDefs := CloneToolDefs(frozenTools)

	req := llm.CompletionRequest{
		// The active model follows fallback switches and /model: the model
		// name must match the endpoint the request is sent to.
		Model:    model,
		Messages: msgs,
		Tools:    toolDefs,
		Stream:   true,
	}
	ApplyGeneration(cfg, &req)
	if limit := cfg.MaxOutputTokensFor(model); limit > 0 {
		req.MaxTokens = &limit
	}
	return req, imageErr
}

func WireToolCalls(calls []messages.ToolCall) []llm.ToolCall {
	out := make([]llm.ToolCall, 0, len(calls))
	for _, c := range calls {
		out = append(out, llm.ToolCall{
			ID:       c.ID,
			Type:     "function",
			Function: llm.Function{Name: c.Name, Arguments: llm.ArgumentsJSON(messages.MarshalArguments(c.Arguments))},
		})
	}
	return out
}

// SanitizeToolPairs repairs tool_call↔tool-result pairing after any history
// rewrite (compact, /remove, /rewind, fork, resume of an older snapshot).
// OpenAI-compatible endpoints reject requests where an
// assistant tool_calls message is not followed by a tool result for every
// call id, or where a tool message has no preceding call — a single dangling
// pair fails EVERY subsequent request and deadlocks the session.
//
// Rules:
//   - an assistant message keeps only the calls that have results immediately
//     following it; calls without results are answered with a synthetic tool
//     result so the protocol stays intact (matching the scheduler's interrupt
//     behavior);
//   - orphan tool results whose caller is gone are dropped;
//   - prose-only assistant messages survive untouched.
func SanitizeToolPairs(hist []messages.Message) []messages.Message {
	out := make([]messages.Message, 0, len(hist))
	for i := 0; i < len(hist); {
		m := hist[i]
		if m.Role != messages.RoleAssistant || len(m.ToolCalls) == 0 {
			if m.Role == messages.RoleTool {
				// Orphan result: its caller was dropped earlier.
				i++
				continue
			}
			out = append(out, m)
			i++
			continue
		}
		// Collect the consecutive tool results following this assistant.
		callIDs := make(map[string]bool, len(m.ToolCalls))
		for _, tc := range m.ToolCalls {
			callIDs[tc.ID] = true
		}
		j := i + 1
		answered := make(map[string]bool, len(m.ToolCalls))
		for j < len(hist) && hist[j].Role == messages.RoleTool && callIDs[hist[j].ToolCallID] {
			answered[hist[j].ToolCallID] = true
			j++
		}
		out = append(out, m)
		out = append(out, hist[i+1:j]...)
		// Synthetic results for calls that never got one (their result was
		// dropped, or the assistant message is the last thing in history).
		for _, tc := range m.ToolCalls {
			if !answered[tc.ID] {
				out = append(out, messages.NewToolResult(tc,
					"tool result unavailable after a history rewrite; execution state is unknown. Do not re-issue automatically.", true))
			}
		}
		i = j
	}
	return out
}

func isDeepSeekModel(cfg config.Config, model string) bool {
	endpoint, _ := cfg.EndpointFor(model)
	parsed, _ := url.Parse(endpoint)
	return strings.HasPrefix(strings.ToLower(cfg.APIModelFor(model)), "deepseek") || (parsed != nil && strings.EqualFold(parsed.Hostname(), "api.deepseek.com"))
}

func ApplyGeneration(cfg config.Config, req *llm.CompletionRequest) {
	req.ReasoningEffort, req.Verbosity = cfg.ReasoningEffortFor(req.Model), cfg.Verbosity
	req.NativeXHigh = req.ReasoningEffort == "xhigh" && cfg.SupportsReasoningEffort(req.Model, "xhigh")
	if isDeepSeekModel(cfg, req.Model) && req.ReasoningEffort != "" {
		req.Thinking = &llm.ThinkingConfig{Type: "enabled"}
		if req.ReasoningEffort == "none" {
			req.Thinking.Type = "disabled"
			req.ReasoningEffort = ""
		}
	}
}
