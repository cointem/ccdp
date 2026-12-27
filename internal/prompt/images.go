package prompt

import (
	"encoding/base64"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"

	"ccdp/internal/llm"
	"ccdp/internal/messages"
)

// markdownImageRe matches ![alt](path) image references.
var markdownImageRe = regexp.MustCompile(`!\[[^\]]*\]\(([^)]+)\)`)

const MaxAttachmentBytes = 40 * 1024 * 1024

// ImagePaths lists image references in the same order used to bind frozen attachments.
func ImagePaths(text string) []string {
	matches := markdownImageRe.FindAllStringSubmatchIndex(text, -1)
	paths := make([]string, 0, len(matches))
	for _, m := range matches {
		paths = append(paths, strings.TrimSpace(text[m[2]:m[3]]))
	}
	return paths
}

// ImageLoader reads captured bytes by attachment identity, never by source path.
type ImageLoader func(messages.ImageAttachment) ([]byte, error)

// ImageMediaType returns the MIME type for supported local images, or an empty string.
func ImageMediaType(path string) string {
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
		return ""
	}
}

const UnsupportedImagePlaceholder = "[Image omitted: current model does not support image input]"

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
		sb.WriteString(UnsupportedImagePlaceholder)
		last = match[1]
	}
	sb.WriteString(message.Content[last:])
	return sb.String()
}

// Parts renders frozen attachment bytes into multi-modal content parts.
func (load ImageLoader) Parts(message messages.Message, budget int64) (parts []llm.ContentPart, used int64, hasImage bool, firstErr error) {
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
		if load == nil {
			return nil, 0, false, fmt.Errorf("cannot load frozen image %q without an image loader", path)
		}
		data, err := load(attachment)
		if err == nil && (budget-used) > 0 && int64(len(data)) <= budget-used {
			mediaType := attachment.MediaType
			if mediaType == "" {
				mediaType = ImageMediaType(path)
				if mediaType == "" {
					mediaType = "application/octet-stream"
				}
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
