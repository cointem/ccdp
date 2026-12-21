package agent

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"ccdp/internal/messages"
	"ccdp/internal/protocol"
	"ccdp/internal/session"
	"ccdp/internal/session/archive"
	"ccdp/internal/session/journal"
)

func (a *Agent) openPersistenceMode(rejectExisting bool, backend ...journal.BackendOptions) error {
	if a == nil || a.services.cfg == nil {
		return errors.New("agent: persistence requires an initialized agent")
	}
	a.mu.Lock()
	parentID := a.conversation.parentID
	source := "agent"
	if a.children.childState != nil {
		source = a.children.childState.purpose
	}
	a.mu.Unlock()
	p, err := openSessionPersistenceModeWithParent(a.services.cfg, a.conversation.sessionID, a.conversation.createdAt, source, rejectExisting, parentID, backend...)
	if err != nil {
		a.mu.Lock()
		a.services.persistenceErr = err
		a.mu.Unlock()
		return err
	}
	if err := p.Writer.BindState(&a.conversation.durable, &a.mu); err != nil {
		_ = p.Close()
		return err
	}
	if _, err := usageFromSession(a.conversation.durable.Usage); err != nil {
		_ = p.Close()
		return err
	}
	a.mu.Lock()
	a.services.persistence = p
	a.transcript = p.TranscriptView()
	a.services.persistenceErr = nil
	a.mu.Unlock()
	return nil
}

func (a *Agent) closePersistence() error {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	p := a.services.persistence
	if p != nil {
		// Once the store is detached, revisionLocked falls back to logSeq.
		// Keep the durable cursor so the final idle/closed snapshot is not
		// rejected by observers as older than the last running snapshot.
		a.sequences.logSeq = max(a.sequences.logSeq, uint64(p.CurrentCursor()))
	}
	a.services.persistence = nil
	a.mu.Unlock()
	if p == nil {
		return nil
	}
	err := p.Close()
	if err != nil {
		a.mu.Lock()
		a.services.persistenceErr = err
		a.mu.Unlock()
	}
	return err
}

// persistSessionClosed records the lifecycle terminal fact before the store is
// released. Close is already past all turn/operation joins here, so this fact
// cannot race a producer and a replay can distinguish a clean close from a
// crash after SessionCreated.
func (a *Agent) persistSessionClosed(outcome string) error {
	if a == nil {
		return nil
	}
	if outcome == "" {
		outcome = "success"
	}
	p := a.persistenceHandle()
	if p == nil {
		return nil
	}
	return p.PersistClosed(outcome)
}

func (a *Agent) persistenceHandle() *sessionPersistence {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.services.persistence
}

// persistenceFailure reports a poisoned durable writer. Runtime admission
// uses this gate to stop accepting work after a synced commit failed; callers
// must not continue to start a turn against an uncertain log.
func (a *Agent) persistenceFailure() error {
	if a != nil {
		if fault := a.persistenceFault.Load(); fault != nil {
			return *fault
		}
	}
	if a == nil {
		return errors.New("agent: nil agent")
	}
	a.mu.Lock()
	err := a.services.persistenceErr
	p := a.services.persistence
	a.mu.Unlock()
	if err != nil {
		return err
	}
	if p != nil {
		return p.Failure()
	}
	return nil
}

// sessionPersistence adapts Agent domain values to its private journal writer.
type sessionPersistence struct{ *journal.Writer }

// memoryResumeEvents maps a caller-owned snapshot to typed facts while
// retaining existing message IDs and timestamps. This is the explicit in-memory resume path; disk sessions replay their JSONL log.
func memoryResumeEvents(snapshot archive.Snapshot) ([]session.Event, error) {
	_, importedAt := resumeTimestamps(snapshot)
	events := make([]session.Event, 0, len(snapshot.History)*2+len(snapshot.PendingInputs)+3)
	events = appendResumeStateFacts(events, snapshot)
	if err := appendResumeHistoryEvents(&events, snapshot); err != nil {
		return nil, err
	}
	events = appendResumePendingInputs(events, snapshot, importedAt)
	events = append(events, session.SessionImported{
		SessionID: snapshot.ID, FormatVersion: session.SchemaVersion, Source: "memory-resume", ImportedAt: importedAt,
		ParentID: snapshot.ParentID, BranchPoint: snapshot.BranchPoint, BranchSummary: snapshot.BranchSummary,
	})
	return events, nil
}

// resumeTimestamps reconciles the snapshot's creation and import timestamps.
func resumeTimestamps(snapshot archive.Snapshot) (createdAt, importedAt time.Time) {
	createdAt = snapshot.CreatedAt
	if createdAt.IsZero() {
		createdAt = snapshot.UpdatedAt
	}
	if createdAt.IsZero() {
		createdAt = time.Unix(0, 0).UTC()
	}
	importedAt = snapshot.UpdatedAt
	if importedAt.IsZero() {
		importedAt = createdAt
	}
	return createdAt, importedAt
}

// appendResumeStateFacts restores workspace/model/usage/memory/tasks/workflow
// state as durable facts.
func appendResumeStateFacts(events []session.Event, snapshot archive.Snapshot) []session.Event {
	if snapshot.Workspace != "" || snapshot.Model != "" {
		events = append(events, session.SettingsChanged{Revision: 1, Settings: session.Settings{Workspace: snapshot.Workspace, Model: snapshot.Model}})
	}
	if snapshot.Usage != (session.Usage{}) {
		events = append(events, session.UsageChanged{Revision: 1, Usage: snapshot.Usage})
	}
	if snapshot.Settings != nil {
		events = append(events, session.SettingsChanged{Revision: 1, Settings: *snapshot.Settings})
	}
	for _, command := range snapshot.PendingCommands {
		// The command payload is intentionally absent from the snapshot.  A
		// resumed no-session runtime can therefore expose the admitted operation
		// as unknown, but can never reconstruct and re-run its side effect.
		events = append(events, command)
	}
	if snapshot.Goal != nil {
		events = append(events, session.GoalChanged{Goal: protocol.CloneGoal(snapshot.Goal)})
		ids := make([]string, 0, len(snapshot.GoalAccountingIDs))
		for id, accounted := range snapshot.GoalAccountingIDs {
			if accounted {
				ids = append(ids, id)
			}
		}
		sort.Strings(ids)
		for _, id := range ids {
			events = append(events, session.GoalChanged{Goal: protocol.CloneGoal(snapshot.Goal), AccountingID: id})
		}
	}
	if len(snapshot.Tasks) > 0 {
		events = append(events, session.TasksChanged{Revision: 1, Tasks: append([]session.Task(nil), snapshot.Tasks...)})
	}
	return events
}

// appendResumeHistoryEvents preserves complete messages using the same typed
// history fact used by fork initialization, including user images and metadata.
func appendResumeHistoryEvents(events *[]session.Event, snapshot archive.Snapshot) error {
	for i, original := range snapshot.History {
		message := original
		converted, err := messageToSession(message)
		if err != nil {
			return fmt.Errorf("memory resume history[%d]: %w", i, err)
		}
		*events = append(*events, session.AssistantCommitted{TurnID: fmt.Sprintf("memory-resume-turn-%06d", i), Message: converted, ToolCalls: session.MessageToolCalls(converted)})
	}
	return nil
}

// appendResumePendingInputs restores queued inputs as InputQueued facts.
func appendResumePendingInputs(events []session.Event, snapshot archive.Snapshot, importedAt time.Time) []session.Event {
	for _, input := range snapshot.PendingInputs {
		if (strings.TrimSpace(input.Text) == "" && len(snapshot.PendingAttachments[string(input.ID)]) == 0) || input.ID == "" {
			continue
		}
		strategy := input.Strategy
		if strategy != protocol.InputSteer && strategy != protocol.InputFollowup && strategy != protocol.InputMessage {
			strategy = protocol.InputFollowup
		}
		created := input.CreatedAt
		if created.IsZero() {
			created = importedAt
		}
		var attachments []session.BlobRef
		for _, image := range snapshot.PendingAttachments[string(input.ID)] {
			attachments = append(attachments, session.BlobRef{Hash: image.BlobHash, Size: image.BlobSize, MediaType: image.MediaType})
		}
		events = append(events, session.InputQueued{
			InputID: string(input.ID), MessageID: inputMessageID(string(input.ID)), Text: input.Text,
			Strategy: string(strategy), CreatedAt: created, Attachments: attachments, ImagesFrozen: true,
		})
	}
	return events
}

// populateMemoryResume seeds the per-process MemoryStore used by
// --no-session-persistence Resume. There is no disk log to replay in that
// mode, so the caller's explicit snapshot must be converted into the same
// typed facts that a JSONL replay would expose before the owned-store replay
// boundary runs. It is intentionally a no-op for JSONL stores.
func (p *sessionPersistence) populateMemoryResume(snapshot *archive.Snapshot) error {
	if p == nil {
		return errors.New("agent: nil session persistence")
	}
	if snapshot == nil {
		return errors.New("agent: memory resume snapshot is required")
	}
	needed, err := p.Writer.NeedsMemoryResume(snapshot.ID)
	if err != nil {
		return err
	}
	if !needed {
		return nil
	}
	prepared := *snapshot
	prepared.History = messages.Clone(snapshot.History)
	prepared.PendingAttachments = make(map[string][]messages.ImageAttachment, len(snapshot.PendingAttachments))
	for _, message := range prepared.History {
		if _, err := p.Writer.EncodeMessage(message); err != nil {
			return err
		}
	}
	for id, images := range snapshot.PendingAttachments {
		images = messages.CloneImageAttachments(images)
		if _, err := p.Writer.EncodeMessage(messages.Message{Role: messages.RoleUser, ImageAttachments: images, ImagesFrozen: true}); err != nil {
			return err
		}
		prepared.PendingAttachments[id] = images
	}
	events, err := memoryResumeEvents(prepared)
	if err != nil {
		return err
	}
	if len(events) == 0 {
		return errors.New("agent: memory resume has no events")
	}
	baseID := messages.StableID("memory-resume", struct {
		ID            string
		CreatedAt     time.Time
		UpdatedAt     time.Time
		History       []messages.Message
		Usage         session.Usage
		PendingInputs []protocol.InputView
		ParentID      string
		BranchPoint   int
		BranchSummary string
	}{snapshot.ID, snapshot.CreatedAt, snapshot.UpdatedAt, snapshot.History, snapshot.Usage, snapshot.PendingInputs, snapshot.ParentID, snapshot.BranchPoint, snapshot.BranchSummary})
	for offset, chunk := 0, 0; offset < len(events); chunk++ {
		end := offset + 128
		if end > len(events) {
			end = len(events)
		}
		if _, err := p.Commit(session.Batch{
			TransactionID: fmt.Sprintf("%s-%04d", baseID, chunk),
			Events:        events[offset:end],
		}); err != nil {
			return err
		}
		offset = end
	}
	return nil
}

// restoreDiscoveredFromStore rebuilds deferred-tool discovery from typed
// ToolsDiscovered facts.  The diagnostics stream is intentionally ignored:
// text matching a trace line cannot prove that a schema was admitted.
func (a *Agent) restoreDiscoveredFromStore() {
	a.mu.Lock()
	p := a.services.persistence
	a.mu.Unlock()
	if p == nil {
		return
	}
	records, err := p.Read(session.Beginning)
	if err != nil {
		return
	}
	for _, record := range records {
		event, ok := record.Event.(*session.ToolsDiscovered)
		if !ok {
			continue
		}
		for _, tool := range event.Tools {
			if tool.ToolID != "" {
				a.markDiscovered(tool.ToolID)
			}
		}
	}
}
