package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"ccdp/internal/config"
	"ccdp/internal/hooks"
	"ccdp/internal/messages"
	"ccdp/internal/protocol"
	"ccdp/internal/session"
	"ccdp/internal/session/archive"
	"ccdp/internal/session/journal"
)

func (a *Agent) openPersistenceMode(rejectExisting bool, parentID string, backend ...journal.BackendOptions) error {
	if a == nil || a.services.cfg == nil {
		return errors.New("agent: persistence requires an initialized agent")
	}
	a.mu.Lock()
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
	a.views.transcript = p.TranscriptView()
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

// commandInputDigest returns the stable identity used by CommandScheduled.
// It intentionally hashes the full normalized command body (including its
// payload), rather than a display name or operation ID.  The command body is
// never written to the session log, but the digest makes a resumed retry
// distinguish the original request from an ID collision.
func commandInputDigest(cmd protocol.Command) (string, error) {
	body, err := json.Marshal(cmd)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(body)
	return hex.EncodeToString(digest[:]), nil
}

// submitInputDigest uses the same canonical JSON encoding as command
// idempotency but excludes the command/session envelope. Input IDs are already
// the map key, so only the normalized input body needs to be retained for a
// live duplicate check. The submitted text therefore never remains in
// seenInputBody after admission.
func submitInputDigest(input protocol.SubmitInput) (string, error) {
	return commandInputDigest(protocol.Command{Type: protocol.CommandSubmitInput, Input: &input})
}

// persistCommandScheduled admits an asynchronous command before its worker is
// started. The digest is over the normalized protocol command, not a display
// label, so replay and Store deduplication can reject a reused ID with a
// different body without putting the command payload into the session log.
func (a *Agent) persistCommandScheduled(cmd protocol.Command, name string, sourceRevision uint64) error {
	p := a.persistenceHandle()
	if p == nil {
		return errors.New("agent: session persistence is unavailable")
	}
	digest, err := commandInputDigest(cmd)
	if err != nil {
		return fmt.Errorf("encode command admission: %w", err)
	}
	event := session.CommandScheduled{CommandID: string(cmd.ID), OperationID: string(cmd.ID), Name: name, InputDigest: digest, SourceRevision: sourceRevision}
	if err := a.persistenceFailure(); err != nil {
		return err
	}
	_, err = p.Commit(session.Batch{TransactionID: messages.StableID("command-scheduled", event), Events: []session.Event{event}})
	if err != nil {
		return a.toolJournalFailure(fmt.Errorf("agent: persist command admission: %w", err))
	}
	return nil
}

func (a *Agent) persistHistoryCommand(history []messages.Message, cmd protocol.Command) error {
	p := a.persistenceHandle()
	if p == nil {
		return errors.New("agent: session persistence is unavailable")
	}
	digest, err := commandInputDigest(cmd)
	if err != nil {
		return err
	}
	if err := a.persistenceFailure(); err != nil {
		return err
	}
	return p.PersistHistoryCommand(history, session.CommandScheduled{
		CommandID: string(cmd.ID), Name: string(cmd.Type), InputDigest: digest,
	})
}

// durableCommandState is read directly from the incremental raw projection.
// A scheduled command with no completion is an admitted operation whose
// external outcome is unknown; a completed command is terminal and can be
// replayed as an idempotent receipt.  The command payload itself is never
// recovered from the log.
type durableCommandState struct {
	scheduled      *session.CommandScheduled
	completed      *session.CommandCompleted
	digestMismatch bool
}

func (a *Agent) durableCommandState(cmd protocol.Command) (durableCommandState, error) {
	p := a.persistenceHandle()
	if p == nil {
		return durableCommandState{}, nil
	}
	digest, err := commandInputDigest(cmd)
	if err != nil {
		return durableCommandState{}, fmt.Errorf("encode command identity: %w", err)
	}
	return p.commandState(string(cmd.ID), digest)
}

// persistCommandCompletedWithOutput stores the bounded command output as a
// session artifact and commits its reference with the terminal fact. Blob
// publication and the event share the persistence mutex, so replay never
// observes a successful completion pointing at an unpublished output.
func (a *Agent) persistCommandCompletedWithOutput(event session.CommandCompleted, output string) error {
	p := a.persistenceHandle()
	if p == nil {
		return errors.New("agent: session persistence is unavailable")
	}
	if err := a.persistenceFailure(); err != nil {
		return err
	}
	err := p.CompleteCommandWithOutput(event, output)
	if err != nil {
		return a.toolJournalFailure(fmt.Errorf("agent: persist command completion: %w", err))
	}
	return nil
}

func (p *sessionPersistence) commandState(id, digest string) (durableCommandState, error) {
	s, err := p.Writer.CommandState(id, digest)
	return durableCommandState{scheduled: s.Scheduled, completed: s.Completed, digestMismatch: s.DigestMismatch}, err
}

func inputMessageID(inputID string) string {
	return protocol.InputMessageID(protocol.InputID(inputID))
}

// persistInput queues a durable inbox fact.  Runtime admission must call it
// before publishing queued inputs or starting a turn.
func (a *Agent) persistInput(inputID, text string, strategy string, turnID string, createdAt time.Time, attachments ...messages.ImageAttachment) error {
	return a.persistInputWithDigest(inputID, text, strategy, turnID, createdAt, "", attachments...)
}

func (a *Agent) persistInputWithDigest(inputID, text string, strategy string, turnID string, createdAt time.Time, digest string, attachments ...messages.ImageAttachment) error {
	p := a.persistenceHandle()
	if p == nil {
		return errors.New("agent: session persistence is unavailable")
	}
	return p.PersistInputQueuedWithDigest(inputID, text, strategy, turnID, createdAt, digest, attachments...)
}

func (a *Agent) persistInputDelivered(inputID, turnID string) error {
	p := a.persistenceHandle()
	if p == nil {
		return errors.New("agent: session persistence is unavailable")
	}
	return p.PersistInputDelivered(inputID, turnID)
}

func (a *Agent) persistHistory(history []messages.Message, turnID string) error {
	p := a.persistenceHandle()
	if p == nil {
		return errors.New("agent: session persistence is unavailable")
	}
	return p.PersistHistoryMessages(history, turnID)
}

type durableInput struct {
	digest       string
	body         protocol.SubmitInput
	delivered    bool
	cancelled    bool
	cancelReason string
}

// Input identity belongs to the session, including after its consuming run
// finishes or cancels. Both cold admission and child continuation use these facts.
func durableInputs(records []session.Record) map[protocol.InputID]*durableInput {
	inputs := make(map[protocol.InputID]*durableInput)
	for _, record := range records {
		switch event := session.EventPointer(record.Event).(type) {
		case *session.InputQueued:
			strategy := protocol.InputStrategy(event.Strategy)
			if strategy != protocol.InputSteer && strategy != protocol.InputFollowup && strategy != protocol.InputMessage {
				strategy = protocol.InputFollowup
			}
			id := protocol.InputID(event.InputID)
			inputs[id] = &durableInput{body: protocol.SubmitInput{ID: id, Text: event.Text, Strategy: strategy}, digest: event.InputDigest}
		case *session.InputDelivered:
			if input := inputs[protocol.InputID(event.InputID)]; input != nil {
				input.delivered = true
			}
		case *session.InputCancelled:
			if input := inputs[protocol.InputID(event.InputID)]; input != nil {
				input.cancelled = true
				input.cancelReason = event.Reason
			}
		}
	}
	return inputs
}

func (input *durableInput) inputDigest() (string, error) {
	if input.digest != "" {
		// This is the digest before clipboard locators were appended to Text.
		return input.digest, nil
	}
	return submitInputDigest(input.body)
}

func (input *durableInput) receipt(commandID protocol.CommandID, sessionID protocol.SessionID) protocol.Receipt {
	receipt := protocol.Receipt{CommandID: commandID, SessionID: sessionID, Status: protocol.ReceiptScheduled}
	if input.cancelled {
		reason := input.cancelReason
		if reason == "" {
			reason = "input was cancelled"
		}
		receipt.Status = protocol.ReceiptRejected
		receipt.Error = &protocol.CommandError{Code: protocol.ErrorInvalidState, Message: reason}
	} else if input.delivered {
		receipt.Status = protocol.ReceiptApplied
	}
	return receipt
}

// restoreInputDedup rebuilds input identity from durable queue facts. Cancelled
// identities remain terminal instead of being admitted under the same ID again.
func (a *Agent) restoreInputDedup() error {
	p := a.persistenceHandle()
	if p == nil {
		return errors.New("agent: session persistence is unavailable")
	}
	records, err := p.Read(session.Beginning)
	if err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for id, input := range durableInputs(records) {
		if id == "" {
			continue
		}
		digest, digestErr := input.inputDigest()
		if digestErr != nil {
			return fmt.Errorf("encode resumed input identity: %w", digestErr)
		}
		if a.inbox.inputs == nil {
			a.inbox.inputs = make(map[protocol.InputID]seenInput)
		}
		a.inbox.inputs[id] = seenInput{
			digest:  digest,
			receipt: input.receipt(protocol.CommandID(id), protocol.SessionID(a.conversation.sessionID)),
		}
	}
	return nil
}

func messageToSession(message messages.Message) (session.Message, error) {
	messages.EnsureID(&message)
	return session.EncodeMessage(message)
}

// persistSettingsFact is the narrow Agent-facing boundary for command and
// provider code that changes public session settings. It serializes with
// history/tool facts and never accepts credentials (session.Settings has no
// API-key or Authorization fields).
func (a *Agent) persistSettingsFact(settings session.Settings, revision uint64) error {
	p := a.persistenceHandle()
	if p == nil {
		return a.toolJournalFailure(errors.New("agent: session persistence is unavailable"))
	}
	if err := p.PersistSettingsSnapshot(settings, revision); err != nil {
		return a.toolJournalFailure(fmt.Errorf("agent: persist settings: %w", err))
	}
	return nil
}

func (a *Agent) sessionSettingsLocked() session.Settings {
	settings := session.Settings{}
	if a == nil {
		return settings
	}
	selected := a.modelsState.selected()
	settings.Model = selected.model
	if settings.Model == "" {
		settings.Model = a.activeModelLocked()
	}
	settings.Provider = selected.provider
	if settings.Provider == "" && selected.client != nil {
		settings.Provider = selected.client.Name()
	}
	settings.Endpoint = selected.endpoint
	if settings.Endpoint == "" {
		settings.Endpoint = a.services.cfg.BaseURL
	}
	if endpoint, err := sanitizeRequestEndpoint(settings.Endpoint); err == nil {
		settings.Endpoint = endpoint
	} else {
		settings.Endpoint = ""
	}
	settings.Workspace = a.services.cfg.Workspace
	settings.ProjectMemoryEnabled = a.services.cfg.EnableProjectMemory
	settings.MemoryReadOnly, settings.MemoryHistory = a.services.cfg.MemoryReadOnly, a.services.cfg.MemoryHistory
	settings.PermissionPolicy = a.services.cfg.PermissionMode
	settings.AlwaysAllow = append([]string(nil), a.services.cfg.AlwaysAllow...)
	settings.AlwaysDeny = append([]string(nil), a.services.cfg.AlwaysDeny...)
	settings.AdditionalDirectories = append([]string(nil), a.services.cfg.AdditionalDirectories...)
	settings.AdditionalReadOnlyDirectories = append([]string(nil), a.services.cfg.AdditionalReadOnlyDirectories...)
	settings.DisallowedDirectories = append([]string(nil), a.services.cfg.DisallowedDirectories...)
	settings.ContextWindow = a.services.cfg.ContextWindow
	settings.EffectiveContextWindow = a.contextWindowLocked()
	settings.CompactThreshold = a.services.cfg.CompactThreshold
	settings.MaxResultSizeBytes = a.services.cfg.MaxResultSizeBytes
	settings.MaxTurns = a.services.cfg.MaxTurns

	maxOutputTokens := a.services.cfg.MaxOutputTokensFor(settings.Model)
	settings.MaxOutputTokens = &maxOutputTokens
	settings.ReasoningEffort = a.services.cfg.ReasoningEffort
	settings.Verbosity = a.services.cfg.Verbosity
	settings.GenerationOptionsSet = true
	settings.MaxToolOutputBytesPerTurn = a.services.cfg.MaxToolOutputBytesPerTurn
	return settings
}

func (a *Agent) persistCommandCompletedFact(event session.CommandCompleted) error {
	p := a.persistenceHandle()
	if p == nil {
		return a.toolJournalFailure(errors.New("agent: session persistence is unavailable"))
	}
	if err := p.PersistCommandCompleted(event); err != nil {
		return a.toolJournalFailure(fmt.Errorf("agent: persist command completion: %w", err))
	}
	return nil
}

func (p *sessionPersistence) persistUsage(u protocol.UsageSnapshot) error {
	return p.Writer.PersistUsage(session.Usage{InputTokens: int64(u.InputTokens), OutputTokens: int64(u.OutputTokens), CachedTokens: int64(u.CachedTokens), TurnCount: int64(u.TurnCount), TotalTokens: int64(u.InputTokens) + int64(u.OutputTokens), Cache: u.Cache})
}

func openSessionPersistence(cfg *config.Config, sessionID string, createdAt time.Time) (*sessionPersistence, error) {
	return openSessionPersistenceMode(cfg, sessionID, createdAt, "agent", false)
}

func openSessionPersistenceMode(cfg *config.Config, sessionID string, createdAt time.Time, source string, rejectExisting bool) (*sessionPersistence, error) {
	return openSessionPersistenceModeWithParent(cfg, sessionID, createdAt, source, rejectExisting, "")
}

func openSessionPersistenceModeWithParent(cfg *config.Config, sessionID string, createdAt time.Time, source string, rejectExisting bool, parentID string, backend ...journal.BackendOptions) (*sessionPersistence, error) {
	if cfg == nil {
		return nil, errors.New("agent: nil config")
	}
	opts := journal.OpenOptions{
		SessionID: sessionID, SessionDir: cfg.SessionDir, CreatedAt: createdAt, Source: source, ParentID: parentID,
		NoSessionPersistence: cfg.NoSessionPersistence, RejectExisting: rejectExisting,
		InitialSettings: session.Settings{
			Workspace: cfg.Workspace, Model: cfg.Model, ProjectMemoryEnabled: cfg.EnableProjectMemory,
			MemoryReadOnly: cfg.MemoryReadOnly, MemoryHistory: cfg.MemoryHistory,
			PermissionPolicy: cfg.PermissionMode,
		},
	}
	if len(backend) > 0 {
		opts.Backend = backend[0]
	}
	w, err := journal.Open(opts)
	if err != nil {
		return nil, err
	}
	return &sessionPersistence{Writer: w}, nil
}

const maxHookFactOutputBytes = 64 << 10

// hookInvocation is the identity of one actual hook-manager invocation. A
// stage can contain several configured shell hooks, but the manager executes
// them as one ordered decision boundary; recording that boundary before and
// after the call preserves the external side-effect ordering without making
// the session log depend on hook implementation details.
type hookInvocation struct {
	HookID   string
	EffectID string
	Stage    string
}

// runHookWithJournal admits the hook boundary before calling the external
// runner and commits its complete result before returning it to the caller.
// A start failure never invokes the hook. A finish failure returns a deny so a
// decision-affecting caller cannot continue on an unconfirmed hook outcome;
// both failures poison the session's durable-work gate.
func (a *Agent) runHookWithJournal(ctx context.Context, stage string, run func(context.Context) hooks.Output) hooks.Output {
	if run == nil {
		return hooks.Output{Decision: hooks.DecisionDeny, Reason: "hook runner is unavailable"}
	}
	if a == nil || a.services.hooks == nil || !a.services.hooks.Has(stage) {
		return run(ctx)
	}
	invocation := hookInvocation{HookID: nextRuntimeID("hook"), EffectID: nextRuntimeID("hook-effect"), Stage: stage}
	if err := a.persistHookStarted(invocation); err != nil {
		a.markPersistenceFailure(err)
		return hooks.Output{Decision: hooks.DecisionDeny, Reason: "hook was not durably admitted: " + err.Error()}
	}
	out := run(ctx)
	if err := a.persistHookFinished(ctx, invocation, out); err != nil {
		a.markPersistenceFailure(err)
		return hooks.Output{Decision: hooks.DecisionDeny, Reason: "hook result was not durably recorded: " + err.Error()}
	}
	if out.Decision == hooks.DecisionNone && out.Reason != "" && (out.Continue == nil || *out.Continue) {
		a.emitStatus("%s", out.Reason)
	}
	// A false continuation is a sticky stop verdict, separate from the tool's
	// approval decision. Stop the live turn only after its hook fact is durable.
	if out.Continue != nil && !*out.Continue && stage != hooks.EventUserPromptSubmit {
		a.mu.Lock()
		liveTurn := a.turn.busy && a.turn.turnCtx != nil
		a.mu.Unlock()
		if liveTurn {
			reason := out.Reason
			if reason == "" {
				reason = "stopped by " + stage + " hook"
			}
			a.cancelWorkFromWorker(reason)
		}
	}
	return out
}

func (a *Agent) persistHookStarted(invocation hookInvocation) error {
	if invocation.HookID == "" || invocation.EffectID == "" || invocation.Stage == "" {
		return errors.New("agent: hook journal start identity is required")
	}
	return a.admitHook(invocation)
}

func (a *Agent) persistHookFinished(ctx context.Context, invocation hookInvocation, out hooks.Output) error {
	if invocation.HookID == "" || invocation.EffectID == "" || invocation.Stage == "" {
		return errors.New("agent: hook journal finish identity is required")
	}
	data, err := json.Marshal(out)
	if err != nil {
		return fmt.Errorf("agent: encode hook output: %w", err)
	}
	if len(data) > maxHookFactOutputBytes {
		return fmt.Errorf("agent: hook output exceeds %d bytes", maxHookFactOutputBytes)
	}
	p := a.persistenceHandle()
	if p == nil {
		return errors.New("agent: session persistence is unavailable")
	}
	// Hook output is a completion fact. It remains recordable after the hook's
	// context is cancelled; turning a known outcome into a persistence failure
	// would make ordinary user interruption indistinguishable from corruption.
	if ctx == nil {
		ctx = context.Background()
	}
	ref, err := p.PutBlob(context.Background(), data, "application/json")
	if err != nil {
		return fmt.Errorf("agent: persist hook output: %w", err)
	}
	status := "success"
	if ctx.Err() != nil {
		status = "cancelled"
	} else if out.Decision == hooks.DecisionDeny || out.Decision == hooks.DecisionBlock {
		status = "denied"
	}
	event := session.HookFinished{HookID: invocation.HookID, EffectID: invocation.EffectID, Stage: invocation.Stage, Status: status, Output: ref}
	if status == "denied" {
		event.Error = out.Reason
	}
	return a.settleHook(invocation, event)
}
