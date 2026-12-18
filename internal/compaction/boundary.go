// Package compaction provides pure history boundary selection, token/attachment
// accounting, old tool-output pruning, and summary prompt rendering without
// accessing mutable Agent state.
package compaction

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"ccdp/internal/llm"
	"ccdp/internal/messages"
)

// RenderToolOutput appends a ReadOutput hint when a tool result was display-truncated.
func RenderToolOutput(message messages.Message) string {
	if !message.DisplayTruncated || message.OutputRef == nil || strings.Contains(message.Content, message.OutputRef.Hash) {
		return message.Content
	}
	return message.Content + fmt.Sprintf("\n[Output shortened. Original: %d bytes. ReadOutput output_id=%q offset=0 limit=16384]",
		message.OutputRef.Size, message.OutputRef.Hash)
}

// MessageAttachmentBytes returns the total byte size of image attachments on one message.
func MessageAttachmentBytes(message messages.Message) int64 {
	var total int64
	for _, image := range message.ImageAttachments {
		size := image.BlobSize
		if len(image.Data) > 0 {
			size = int64(len(image.Data))
		}
		total += size
	}
	return total
}

// HistoryAttachmentBytes sums attachment byte sizes across a message slice.
func HistoryAttachmentBytes(history []messages.Message) int64 {
	var total int64
	for _, message := range history {
		total += MessageAttachmentBytes(message)
	}
	return total
}

// EstimateMessageTokens estimates one history message's token footprint.
func EstimateMessageTokens(m messages.Message) int {
	total := llm.EstimateTokens(m.Content) + llm.EstimateTokens(m.ReasoningContent)
	if m.Role == messages.RoleTool {
		total += llm.EstimateTokens(RenderToolOutput(m)) - llm.EstimateTokens(m.Content)
	}
	if m.ToolUpdate != nil {
		encoded, _ := json.Marshal(m.ToolUpdate)
		total += llm.EstimateTokens(string(encoded))
	}
	for _, tc := range m.ToolCalls {
		total += llm.EstimateTokens(tc.Name + messages.MarshalArguments(tc.Arguments))
	}
	total = max(total, llm.EstimateProviderContentTokens(m.ProviderContent))
	total += len(m.ImageAttachments) * 4096 // rough provider-neutral image allowance
	return total + 4                        // per-message overhead
}

// EstimateHistoryTokens estimates the total token footprint of a history slice.
func EstimateHistoryTokens(history []messages.Message) int {
	total := 0
	for _, m := range history {
		total += EstimateMessageTokens(m)
	}
	return total
}

// Cut chooses a compaction boundary between complete tool groups. A user turn
// may span many groups; preserving the whole turn would prevent useful compaction.
func Cut(history []messages.Message, keep, budget int) int {
	suffix := make([]int, len(history)+1)
	for i := len(history) - 1; i >= 0; i-- {
		suffix[i] = suffix[i+1] + EstimateMessageTokens(history[i])
	}
	pending := make(map[string]bool)
	boundaries := []int{0}
	for i, m := range history {
		for _, call := range m.ToolCalls {
			pending[call.ID] = true
		}
		if m.Role == messages.RoleTool {
			delete(pending, m.ToolCallID)
		}
		if len(pending) == 0 {
			boundaries = append(boundaries, i+1)
		}
	}
	preferred := max(0, len(history)-keep)
	cut := 0
	for _, boundary := range boundaries {
		if boundary <= preferred {
			cut = boundary
		}
	}
	// KeepAfterCompact is a preference, not permission to retain an unbounded
	// tail. Whole completed groups can move into the summary when necessary.
	for _, boundary := range boundaries {
		if boundary >= cut && suffix[cut] > budget {
			cut = boundary
		}
	}
	return cut
}

// AttachmentCut advances a compaction boundary only across complete tool groups
// until the retained tail fits within budget attachment bytes.
func AttachmentCut(history []messages.Message, cut int, budget int64) int {
	pending := map[string]bool{}
	for i, message := range history {
		for _, call := range message.ToolCalls {
			pending[call.ID] = true
		}
		if message.Role == messages.RoleTool {
			delete(pending, message.ToolCallID)
		}
		if i+1 >= cut && len(pending) == 0 {
			cut = i + 1
			if HistoryAttachmentBytes(history[cut:]) <= budget {
				return cut
			}
		}
	}
	return cut
}

// SplitHistory partitions history into preserved leading system facts, the span
// to summarize, and the retained recent tail (preserving the latest real user input).
func SplitHistory(history []messages.Message, keep, budget int, maxAttachmentBytes int64) (head, toSummarize, keptTail []messages.Message, lastTs time.Time, ok bool) {
	if len(history) <= 1+keep && EstimateHistoryTokens(history) <= budget && HistoryAttachmentBytes(history) <= maxAttachmentBytes {
		return nil, nil, nil, time.Time{}, false
	}
	cut := Cut(history, keep, budget)
	// The request has a separate raw-attachment budget. Move complete older
	// groups into the summary even when their text fits in the context window.
	if HistoryAttachmentBytes(history[cut:]) > maxAttachmentBytes {
		cut = AttachmentCut(history, cut, maxAttachmentBytes)
	}
	if cut <= 0 {
		return nil, nil, nil, time.Time{}, false
	}
	headLen := 0
	for headLen < cut && history[headLen].Role == messages.RoleSystem {
		headLen++
	}
	head = messages.Clone(history[:headLen])
	toSummarize = messages.Clone(history[headLen:cut])
	keptTail = messages.Clone(history[cut:])
	// Preserve the latest real user input verbatim even if a long current turn
	// moved its completed tool groups into the summary.
	for i := len(history) - 1; i >= headLen; i-- {
		if history[i].Role != messages.RoleUser || history[i].InternalSource != "" || strings.HasPrefix(history[i].Content, SummaryPrefix) {
			continue
		}
		if i < cut {
			keptTail = append(messages.Clone(history[i:i+1]), keptTail...)
		}
		break
	}
	lastTs = history[cut-1].CreatedAt
	return head, toSummarize, keptTail, lastTs, len(toSummarize) > 0
}
