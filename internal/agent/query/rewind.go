package query

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"ccdp/internal/changes"
	"ccdp/internal/compaction"
	"ccdp/internal/messages"
	"ccdp/internal/protocol"
	"ccdp/internal/session"
)

const (
	maxRewindReportEntries = 200
	maxRewindPromptRunes   = 2000
	maxRewindHintRunes     = 140
)

func (s *Service) BuildRewindReport(snapshot *RuntimeSnapshot) (protocol.RewindReport, error) {
	if snapshot == nil {
		return protocol.RewindReport{}, nil
	}
	var records []session.Record
	if recs, ok, err := s.host.ReadRecords(); ok {
		if err != nil {
			return protocol.RewindReport{}, err
		}
		records = recs
	}

	resolvedRoot := snapshot.Cfg.Workspace
	if resolvedRoot != "" {
		if resolved, err := filepath.EvalSymlinks(resolvedRoot); err == nil {
			resolvedRoot = resolved
		}
	}

	turnByMsgID := map[string]string{}
	turnFiles := map[string][]string{}
	for _, rec := range records {
		switch ev := rec.Event.(type) {
		case session.TurnStarted:
			indexTurnInputs(turnByMsgID, ev)
		case *session.TurnStarted:
			if ev != nil {
				indexTurnInputs(turnByMsgID, *ev)
			}
		case session.FileMutationRecorded:
			appendTurnFile(turnFiles, resolvedRoot, ev)
		case *session.FileMutationRecorded:
			if ev != nil {
				appendTurnFile(turnFiles, resolvedRoot, *ev)
			}
		}
	}

	pointByTurnID := map[string]session.RecoveryPointRecorded{}
	restoreFilesByCP := map[string][]string{}
	var points []session.RecoveryPointRecorded
	for _, p := range changes.RecoveryPoints(records) {
		if resolvedRoot != "" && p.Workspace != "" && p.Workspace != resolvedRoot {
			continue
		}
		points = append(points, p)
		restoreFilesByCP[p.ID] = uniqueMutationPaths(changes.MutationsAfter(records, p))
		if p.TurnID != "" {
			if prev, ok := pointByTurnID[p.TurnID]; !ok || (p.Before != "" && prev.Before == "") {
				pointByTurnID[p.TurnID] = p
			}
		}
	}

	var userIndices []int
	for i, msg := range snapshot.History {
		if msg.Role == messages.RoleUser && msg.InternalSource == "" && !strings.HasPrefix(msg.Content, compaction.SummaryPrefix) {
			userIndices = append(userIndices, i)
		}
	}

	linkedCP := map[string]bool{}
	entries := make([]protocol.RewindEntry, 0, len(userIndices)+len(points))
	for turnIdx := len(userIndices) - 1; turnIdx >= 0; turnIdx-- {
		msgIdx := userIndices[turnIdx]
		msg := snapshot.History[msgIdx]
		nextIdx := len(snapshot.History)
		if turnIdx+1 < len(userIndices) {
			nextIdx = userIndices[turnIdx+1]
		}
		turnID := turnByMsgID[msg.ID]
		promptText := strings.TrimSpace(msg.Content)
		if promptText == "" {
			if len(msg.ImageAttachments) > 0 {
				promptText = fmt.Sprintf("[图片 ×%d]", len(msg.ImageAttachments))
			} else {
				promptText = "(空消息)"
			}
		}
		id := msg.ID
		if id == "" {
			id = fmt.Sprintf("msg-%d", msgIdx)
		}
		entry := protocol.RewindEntry{
			ID:             id,
			Kind:           "turn",
			TurnNumber:     turnIdx + 1,
			MessageIndex:   msgIdx,
			Prompt:         TruncateRunes(promptText, maxRewindPromptRunes),
			AssistantHint:  extractAssistantHint(snapshot.History[msgIdx+1 : nextIdx]),
			CreatedAt:      msg.CreatedAt,
			TurnID:         turnID,
			TurnFiles:      turnFiles[turnID],
			TurnsDiscarded: len(userIndices) - turnIdx,
		}
		if cp, ok := pointByTurnID[turnID]; turnID != "" && ok {
			linkedCP[cp.ID] = true
			entry.CheckpointID = cp.ID
			entry.HasSnapshot = cp.Before != ""
			entry.RestoreFiles = restoreFilesByCP[cp.ID]
		}
		entries = append(entries, entry)
	}

	for _, cp := range points {
		if linkedCP[cp.ID] || cp.ID == "" || cp.History == "" {
			continue
		}
		summary := strings.TrimSpace(cp.Summary)
		if summary == "" {
			summary = cp.ID
		}
		entries = append(entries, protocol.RewindEntry{
			ID:           cp.ID,
			Kind:         "checkpoint",
			MessageIndex: -1,
			Prompt:       TruncateRunes(summary, maxRewindPromptRunes),
			CreatedAt:    cp.CreatedAt,
			TurnID:       cp.TurnID,
			CheckpointID: cp.ID,
			HasSnapshot:  cp.Before != "",
			RestoreFiles: restoreFilesByCP[cp.ID],
		})
	}

	sort.SliceStable(entries, func(i, j int) bool {
		ti, tj := entries[i].CreatedAt, entries[j].CreatedAt
		if !ti.IsZero() && !tj.IsZero() && !ti.Equal(tj) {
			return ti.After(tj)
		}
		return entries[i].Kind == "turn" && entries[j].Kind == "turn" && entries[i].MessageIndex > entries[j].MessageIndex
	})
	if len(entries) > maxRewindReportEntries {
		entries = entries[:maxRewindReportEntries]
	}
	return protocol.RewindReport{Entries: entries}, nil
}

func indexTurnInputs(dst map[string]string, ev session.TurnStarted) {
	for _, id := range ev.InputIDs {
		if id != "" {
			dst[protocol.InputMessageID(protocol.InputID(id))] = ev.TurnID
		}
	}
}

func appendTurnFile(dst map[string][]string, resolvedRoot string, ev session.FileMutationRecorded) {
	if ev.TurnID == "" || ev.Path == "" || (resolvedRoot != "" && ev.Workspace != "" && ev.Workspace != resolvedRoot) {
		return
	}
	for _, existing := range dst[ev.TurnID] {
		if existing == ev.Path {
			return
		}
	}
	dst[ev.TurnID] = append(dst[ev.TurnID], ev.Path)
}

func uniqueMutationPaths(mutations []session.FileMutationRecorded) []string {
	var paths []string
	seen := map[string]bool{}
	for _, m := range mutations {
		if m.Path != "" && !seen[m.Path] {
			seen[m.Path] = true
			paths = append(paths, m.Path)
		}
	}
	return paths
}

func extractAssistantHint(span []messages.Message) string {
	var tools []string
	seen := map[string]bool{}
	for _, msg := range span {
		if msg.Role != messages.RoleAssistant {
			continue
		}
		for _, raw := range strings.Split(msg.Content, "\n") {
			if line := strings.Join(strings.Fields(raw), " "); line != "" {
				return TruncateRunes(line, maxRewindHintRunes)
			}
		}
		for _, tc := range msg.ToolCalls {
			if tc.Name != "" && !seen[tc.Name] {
				seen[tc.Name] = true
				tools = append(tools, tc.Name)
			}
		}
	}
	if len(tools) == 0 {
		return ""
	}
	if len(tools) > 3 {
		return fmt.Sprintf("调用了 %s 等 %d 个工具", strings.Join(tools[:3], ", "), len(tools))
	}
	return "调用了 " + strings.Join(tools, ", ")
}
