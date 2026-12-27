package agent

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"ccdp/internal/config"
	"ccdp/internal/fsops"
	"ccdp/internal/llm"
	"ccdp/internal/messages"
	"ccdp/internal/sandbox"
	"ccdp/internal/session"
	"ccdp/internal/tools"
)

// estimateToolsTokens estimates the wire cost of the tool schemas so the
// context-usage breakdown can split total tokens into messages / tools / system.
func estimateToolsTokens(tools []llm.ToolDef) int {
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

func cloneToolDefs(src []llm.ToolDef) []llm.ToolDef {
	dst := make([]llm.ToolDef, len(src))
	for i, def := range src {
		dst[i] = def
		dst[i].Function.Parameters = cloneMap(def.Function.Parameters)
	}
	return dst
}

func (a *Agent) buildRequestFromConfig(cfg config.Config, policy *sandbox.Sandbox, model, sys string, history []messages.Message, frozenTools []llm.ToolDef) llm.CompletionRequest {
	// Hard guarantee: never put an unpaired tool_call / tool message on the
	// wire, whatever a history rewrite left behind (providers 400).
	history = sanitizeToolPairs(history)
	msgs := make([]llm.ChatMessage, 0, len(history)+1)
	msgs = append(msgs, llm.ChatMessage{Role: "system", Content: sys})
	supportsImages := cfg.SupportsImagesFor(model)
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
			parts, used, hasImage, _ := a.imageContentPartsForMessage(m, maxAttachmentBytes-imageBytes)
			if hasImage && len(parts) > 0 {
				imageBytes += used
				msgs = append(msgs, llm.ChatMessage{Role: "user", Content: parts})
				continue
			}
			msgs = append(msgs, llm.ChatMessage{Role: "user", Content: m.Content})
		case messages.RoleAssistant:
			cm := llm.ChatMessage{Role: "assistant", Content: m.Content, ProviderOrigin: m.ProviderOrigin, ProviderWire: m.ProviderWire, ProviderContent: messages.CloneProviderBlocks(m.ProviderContent)}
			if isDeepSeekModel(cfg, model) {
				cm.ReasoningContent = m.ReasoningContent
			}
			if len(m.ToolCalls) > 0 {
				cm.ToolCalls = wireToolCalls(m.ToolCalls)
			}
			msgs = append(msgs, cm)
		case messages.RoleTool:
			msgs = append(msgs, llm.ChatMessage{
				Role:       "tool",
				ToolCallID: m.ToolCallID,
				Content:    renderToolOutput(m),
			})
		}
	}

	// Tool schemas are part of the same frozen step snapshot as the provider
	// binding and history. Never re-read the registry after admission.
	toolDefs := cloneToolDefs(frozenTools)

	req := llm.CompletionRequest{
		// The active model follows fallback switches and /model: the model
		// name must match the endpoint the request is sent to.
		Model:           model,
		ReasoningEffort: cfg.ReasoningEffort,
		Verbosity:       cfg.Verbosity,
		Messages:        msgs,
		Tools:           toolDefs,
		Stream:          true,
	}
	applyGenerationRequest(cfg, &req)
	if limit := cfg.MaxOutputTokensFor(model); limit > 0 {
		req.MaxTokens = intPtr(limit)
	}
	return req
}

func wireToolCalls(calls []messages.ToolCall) []llm.ToolCall {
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

// sanitizeToolPairs repairs tool_call↔tool-result pairing after any history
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
func sanitizeToolPairs(hist []messages.Message) []messages.Message {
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

// truncateResult caps a tool result at maxChars, appending a marker when
// content was cut so the model knows the result was truncated.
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

// buildSystemBlocks contains only stable instructions and session identity.
// Runtime state is appended to history so it cannot invalidate the system and
// conversation prefix on every tool round.
func buildSystemBlocks(cfg config.Config, sessionStartAt time.Time, sessionID, instructions, skillsSection string) []llm.SystemBlock {
	blocks := make([]llm.SystemBlock, 0, 4)
	add := func(text string) {
		if text != "" {
			blocks = append(blocks, llm.SystemBlock{Text: text, Cacheable: true})
		}
	}
	add(cfg.SystemPrompt)
	add(skillsSection)
	if instructions != "" {
		add("# Project instructions\n\n" + instructions)
	}
	add(fmt.Sprintf("# Environment\n- Date: %s\n- Timezone: %s\n- OS: %s\n- Shell: %s\n- Workspace: %s\n- Session: %s",
		sessionStartAt.Format("2006-01-02 15:04:05"), time.Local.String(), runtime.GOOS, shellName(), cfg.Workspace, sessionID))
	return blocks
}

// joinSystemBlocks concatenates the ordered system sections into the single
// system string used by the chat/responses wires.
func joinSystemBlocks(blocks []llm.SystemBlock) string {
	var sb strings.Builder
	for i, b := range blocks {
		if i > 0 && !strings.HasPrefix(b.Text, "\n") {
			sb.WriteString("\n\n")
		}
		sb.WriteString(b.Text)
	}
	return sb.String()
}

func (a *Agent) todoSection() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	states := make([]tools.TodoState, 0, len(a.conversation.durable.Tasks))
	for _, task := range a.conversation.durable.Tasks {
		states = append(states, tools.TodoState{ID: task.TaskID, Content: task.Title, Status: task.Status, Priority: task.Priority})
	}
	return tools.TodoSection(states)
}

// shellName returns the user's shell for the environment section.
func shellName() string {
	if s := os.Getenv("SHELL"); s != "" {
		return s
	}
	return "/bin/sh"
}

// imageExts are the image formats we attach as multi-modal content parts.
var imageExts = map[string]bool{
	".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".webp": true,
}

// markdownImageRe matches ![alt](path) image references.
var markdownImageRe = regexp.MustCompile(`!\[[^\]]*\]\(([^)]+)\)`)

const (
	maxImageBytes      = 20 * 1024 * 1024
	maxAttachmentBytes = 40 * 1024 * 1024
)

// freezeImageAttachments captures each authorized local image exactly once at
// input admission. Later requests use these bytes, not a changed source file.
func (a *Agent) freezeImageAttachments(text string) ([]messages.ImageAttachment, error) {
	a.mu.Lock()
	workspaceDir := a.services.cfg.Workspace
	policy := a.services.sandbox.Snapshot()
	a.mu.Unlock()
	matches := markdownImageRe.FindAllStringSubmatchIndex(text, -1)
	attachments := make([]messages.ImageAttachment, 0, len(matches))
	var used int64
	for _, match := range matches {
		path := strings.TrimSpace(text[match[2]:match[3]])
		data, mediaType, err := imageBytesAtBudget(workspaceDir, path, maxAttachmentBytes-used, policy.ResolveRead)
		if err != nil {
			return nil, fmt.Errorf("capture image %q: %w", path, err)
		}
		attachments = append(attachments, messages.ImageAttachment{Path: path, MediaType: mediaType, Data: data})
		used += int64(len(data))
	}
	return attachments, nil
}

func imageBytesAtBudget(workspaceDir, path string, budget int64, authorize func(string) (string, error)) ([]byte, string, error) {
	ext := strings.ToLower(filepath.Ext(path))
	if !imageExts[ext] {
		return nil, "", fmt.Errorf("unsupported image extension %q", ext)
	}
	abs := path
	if !filepath.IsAbs(abs) {
		abs = filepath.Join(workspaceDir, abs)
	}
	root, err := filepath.Abs(workspaceDir)
	if err != nil {
		return nil, "", err
	}
	abs, err = filepath.Abs(abs)
	if err != nil {
		return nil, "", err
	}
	rel, err := filepath.Rel(root, abs)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil, "", fmt.Errorf("image path escapes workspace")
	}
	file, err := fsops.OpenAuthorizedRegular(root, abs, authorize)
	if err != nil {
		return nil, "", err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, "", err
	}
	if info.Size() > maxImageBytes {
		return nil, "", fmt.Errorf("image %q exceeds per-file limit", path)
	}
	if budget <= 0 || info.Size() > budget {
		return nil, "", fmt.Errorf("image %q exceeds total attachment limit", path)
	}
	readLimit := int64(maxImageBytes)
	if budget < readLimit {
		readLimit = budget
	}
	// Include one sentinel byte so a file that grows after Stat is rejected,
	// while never allocating beyond the remaining total attachment budget.
	data, err := io.ReadAll(io.LimitReader(file, readLimit+1))
	if err != nil {
		return nil, "", err
	}
	if len(data) > maxImageBytes {
		return nil, "", fmt.Errorf("image %q exceeds per-file limit", path)
	}
	if int64(len(data)) > budget {
		return nil, "", fmt.Errorf("image %q exceeds total attachment limit", path)
	}
	mime := map[string]string{
		".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg",
		".gif": "image/gif", ".webp": "image/webp",
	}[ext]
	return data, mime, nil
}

func (a *Agent) frozenImageBytes(attachment messages.ImageAttachment) ([]byte, error) {
	if attachment.BlobHash == "" {
		return append([]byte(nil), attachment.Data...), nil
	}
	p := a.persistenceHandle()
	if p == nil {
		return nil, errors.New("agent: image artifact store is unavailable")
	}
	artifacts, err := p.RequestArtifacts()
	if err != nil {
		return nil, err
	}
	return artifacts.Read(session.BlobRef{Hash: attachment.BlobHash, Size: attachment.BlobSize, MediaType: attachment.MediaType}, maxImageBytes)
}

func imageMediaType(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	default:
		return "application/octet-stream"
	}
}

const unsupportedImagePlaceholder = "[Image omitted: current model does not support image input]"

// omitImagesFromMessage replaces frozen image markdown markers with an explicit
// text placeholder when the active model does not support image input. Session
// history and attachment blobs stay untouched so switching back to a vision
// model restores full visual context.
func omitImagesFromMessage(message messages.Message) string {
	if !message.ImagesFrozen {
		return message.Content
	}
	matches := markdownImageRe.FindAllStringSubmatchIndex(message.Content, -1)
	if len(matches) == 0 {
		return message.Content
	}
	var sb strings.Builder
	last := 0
	for _, match := range matches {
		sb.WriteString(message.Content[last:match[0]])
		sb.WriteString(unsupportedImagePlaceholder)
		last = match[1]
	}
	sb.WriteString(message.Content[last:])
	return sb.String()
}

// imageContentPartsForMessage renders frozen attachment bytes into multi-modal content parts.
func (a *Agent) imageContentPartsForMessage(message messages.Message, budget int64) (parts []llm.ContentPart, used int64, hasImage bool, firstErr error) {
	if !message.ImagesFrozen {
		return nil, 0, false, nil
	}
	matches := markdownImageRe.FindAllStringSubmatchIndex(message.Content, -1)
	if len(matches) == 0 {
		return []llm.ContentPart{{Type: "text", Text: message.Content}}, 0, false, nil
	}
	last := 0
	attachmentIndex := 0
	for _, match := range matches {
		if match[0] > last {
			parts = append(parts, llm.ContentPart{Type: "text", Text: message.Content[last:match[0]]})
		}
		marker := message.Content[match[0]:match[1]]
		path := strings.TrimSpace(message.Content[match[2]:match[3]])
		found := -1
		for i := attachmentIndex; i < len(message.ImageAttachments); i++ {
			if message.ImageAttachments[i].Path == path || message.ImageAttachments[i].Path == "" {
				found = i
				break
			}
		}
		if found < 0 {
			parts = append(parts, llm.ContentPart{Type: "text", Text: marker})
			if firstErr == nil {
				firstErr = fmt.Errorf("frozen image %q has no captured attachment", path)
			}
			last = match[1]
			continue
		}
		attachmentIndex = found + 1
		attachment := message.ImageAttachments[found]
		data, err := a.frozenImageBytes(attachment)
		if err == nil && (budget-used) > 0 && int64(len(data)) <= budget-used {
			mediaType := attachment.MediaType
			if mediaType == "" {
				mediaType = imageMediaType(path)
			}
			parts = append(parts, llm.ContentPart{Type: "image_url", ImageURL: &struct {
				URL string `json:"url"`
			}{URL: "data:" + mediaType + ";base64," + base64.StdEncoding.EncodeToString(data)}})
			used += int64(len(data))
			hasImage = true
		} else {
			parts = append(parts, llm.ContentPart{Type: "text", Text: marker})
			if err == nil {
				err = fmt.Errorf("image %q exceeds total attachment limit", path)
			}
			if firstErr == nil {
				firstErr = err
			}
		}
		last = match[1]
	}
	if last < len(message.Content) {
		parts = append(parts, llm.ContentPart{Type: "text", Text: message.Content[last:]})
	}
	return parts, used, hasImage, firstErr
}
