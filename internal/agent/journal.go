package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"ccdp/internal/config"
	"ccdp/internal/hooks"
	"ccdp/internal/messages"
	"ccdp/internal/protocol"
	"ccdp/internal/session"
	"ccdp/internal/session/journal"
)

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
