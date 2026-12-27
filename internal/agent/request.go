package agent

import (
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"ccdp/internal/fsops"
	"ccdp/internal/messages"
	"ccdp/internal/prompt"
	"ccdp/internal/session"
	"ccdp/internal/tools"
)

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

func (a *Agent) todoSection() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	states := make([]tools.TodoState, 0, len(a.conversation.durable.Tasks))
	for _, task := range a.conversation.durable.Tasks {
		states = append(states, tools.TodoState{ID: task.TaskID, Content: task.Title, Status: task.Status, Priority: task.Priority})
	}
	return tools.TodoSection(states)
}

const maxImageBytes = 20 * 1024 * 1024

// freezeImageAttachments captures each authorized local image exactly once at
// input admission. Later requests use these bytes, not a changed source file.
func (a *Agent) freezeImageAttachments(text string) ([]messages.ImageAttachment, error) {
	a.mu.Lock()
	workspaceDir := a.services.cfg.Workspace
	policy := a.services.sandbox.Snapshot()
	a.mu.Unlock()
	paths := prompt.ImagePaths(text)
	attachments := make([]messages.ImageAttachment, 0, len(paths))
	var used int64
	for _, path := range paths {
		data, mediaType, err := imageBytesAtBudget(workspaceDir, path, prompt.MaxAttachmentBytes-used, policy.ResolveRead)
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
	mime := prompt.ImageMediaType(path)
	if mime == "" {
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
