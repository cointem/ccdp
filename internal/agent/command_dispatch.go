package agent

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"ccdp/internal/messages"
	"ccdp/internal/protocol"
	"ccdp/internal/workspace"
)

func (a *Agent) applyCommand(cmd protocol.Command) protocol.Receipt {
	return a.dispatchCommand(cmd, false)
}

func (a *Agent) dispatchCommand(cmd protocol.Command, owned bool) protocol.Receipt {
	return a.dispatchCommandForTurn(cmd, owned, nil)
}

func (a *Agent) dispatchCommandForTurn(cmd protocol.Command, owned bool, cancellationTurn *uint64) protocol.Receipt {
	normalized, err := cmd.Normalize()
	if err != nil {
		return a.rejectedReceipt(cmd, protocol.ErrorInvalidCommand, err.Error())
	}
	digest, err := commandInputDigest(normalized)
	if err != nil {
		return a.rejectedReceipt(normalized, protocol.ErrorInvalidCommand, "encode command identity: "+err.Error())
	}
	a.mu.Lock()
	if old, ok := a.inbox.seenReceipts[normalized.ID]; ok {
		if prior, exists := a.inbox.seenCommands[normalized.ID]; exists && prior != digest {
			a.mu.Unlock()
			return a.rejectedReceipt(normalized, protocol.ErrorInvalidCommand, "command id was already used for a different command")
		}
		a.mu.Unlock()
		return old
	}
	if normalized.SessionID != protocol.SessionID(a.conversation.sessionID) {
		a.mu.Unlock()
		return a.rejectedReceipt(normalized, protocol.ErrorWrongSession, "command targets another session")
	}
	if a.lifecycle.closing || a.lifecycle.closed {
		a.mu.Unlock()
		return a.rejectedReceipt(normalized, protocol.ErrorClosed, "session is closed")
	}
	a.mu.Unlock()
	// A resumed runtime has no in-memory command table.  Consult the typed
	// admission/completion projection before recording this body as a new
	// command.  The full body is compared by digest; it is never recovered from
	// the journal itself.
	state, stateErr := a.durableCommandState(normalized)
	if stateErr != nil {
		a.markPersistenceFailure(stateErr)
		return a.rejectedReceipt(normalized, protocol.ErrorInternal, "read durable command state: "+stateErr.Error())
	}
	if state.digestMismatch {
		return durableCommandConflictReceipt(a, normalized)
	}
	if state.scheduled != nil || state.completed != nil {
		return a.restoredCommandReceipt(normalized, state)
	}
	a.mu.Lock()
	// The original precondition belongs to first admission. A committed
	// command retry returns its durable receipt even after later log writes.
	current := a.revisionLocked()
	if normalized.ExpectedRevision != 0 && normalized.ExpectedRevision != current.LogSeq {
		a.mu.Unlock()
		return a.rejectedReceipt(normalized, protocol.ErrorStaleRevision, fmt.Sprintf("expected revision %d, current %d", normalized.ExpectedRevision, current.LogSeq))
	}
	a.inbox.seenCommands[normalized.ID] = digest
	a.mu.Unlock()

	if cancellationTurn != nil && *cancellationTurn != a.currentTurnSeq() {
		return a.receipt(normalized, protocol.ReceiptApplied, "", nil)
	}

	switch normalized.Type {
	case protocol.CommandGoal:
		return a.applyGoalCommand(normalized)
	case protocol.CommandSubmitInput:
		return a.applySubmitInput(normalized)
	case protocol.CommandSetGeneration:
		return a.applyGeneration(normalized, owned)
	case protocol.CommandAnswerQuestion:
		return a.applyAnswerQuestion(normalized)
	case protocol.CommandSetModel:
		return a.applySetModel(normalized, owned)
	case protocol.CommandSetPermissionPolicy:
		return a.applyPermissionPolicy(normalized, owned)
	case protocol.CommandSetSandboxPolicy:
		return a.applySandboxPolicy(normalized, owned)
	case protocol.CommandRevokeCapabilities:
		return a.applyRevokeCapabilities(normalized, owned)
	case protocol.CommandApproveTool:
		return a.applyApproveTool(normalized)
	case protocol.CommandInterrupt:
		a.interrupt()
		return a.receipt(normalized, protocol.ReceiptApplied, "", nil)
	case protocol.CommandStop:
		a.stopTurn()
		return a.receipt(normalized, protocol.ReceiptApplied, "", nil)
	case protocol.CommandClearConversation:
		if a.isBusy() {
			return a.rejectedReceipt(normalized, protocol.ErrorBusy, "cannot clear while a turn is running")
		}
		a.pauseGoal("conversation cleared")
		if err := a.clearHistoryCommand(normalized); err != nil {
			return a.rejectedReceipt(normalized, protocol.ErrorInternal, fmt.Sprintf("persist cleared history: %v", err))
		}
		receipt, _ := a.publishCommandReceipt(normalized, protocol.ReceiptApplied, "", nil, nil)
		return receipt
	case protocol.CommandRemoveMessages:
		if a.isBusy() {
			return a.rejectedReceipt(normalized, protocol.ErrorBusy, "cannot remove messages while a turn is running")
		}
		if err := a.removeMessagesCommand(normalized); err != nil {
			return a.rejectedReceipt(normalized, protocol.ErrorInternal, fmt.Sprintf("persist removed messages: %v", err))
		}
		receipt, _ := a.publishCommandReceipt(normalized, protocol.ReceiptApplied, "", nil, nil)
		return receipt
	case protocol.CommandRewindConversation:
		if a.isBusy() {
			return a.rejectedReceipt(normalized, protocol.ErrorBusy, "cannot rewind while a turn is running")
		}
		if err := a.rewindMessagesCommand(normalized); err != nil {
			return a.rejectedReceipt(normalized, protocol.ErrorInternal, fmt.Sprintf("persist rewound history: %v", err))
		}
		receipt, _ := a.publishCommandReceipt(normalized, protocol.ReceiptApplied, "", nil, nil)
		return receipt
	case protocol.CommandCompact:
		if a.isBusy() {
			return a.rejectedReceipt(normalized, protocol.ErrorBusy, "cannot compact while a turn is running")
		}
		return a.scheduleCompact(normalized)
	case protocol.CommandFork:
		if a.isBusy() {
			return a.rejectedReceipt(normalized, protocol.ErrorBusy, "cannot fork while a turn is running")
		}
		return a.scheduleFork(normalized)
	case protocol.CommandExternal:
		return a.applyExternalCommand(normalized)
	case protocol.CommandApply:
		return a.applyApplyCommand(normalized)
	case protocol.CommandCheckpoint:
		return a.applyCheckpointCommand(normalized)
	case protocol.CommandExport:
		return a.applyExportCommand(normalized)
	case protocol.CommandInit:
		return a.applyInitCommand(normalized)
	case protocol.CommandRunWorkflow:
		return a.applyWorkflowCommand(normalized)
	case protocol.CommandQuery:
		return a.applyQueryCommand(normalized)
	case protocol.CommandSetWorkspace:
		return a.applySetWorkspaceCommand(normalized)
	case protocol.CommandReloadSettings:
		return a.applyReloadSettingsCommand(normalized)
	case protocol.CommandTrustProject:
		return a.applyTrustProjectCommand(normalized)
	case protocol.CommandProjectMemory:
		return a.applyProjectMemoryCommand(normalized, owned)
	default:
		return a.rejectedReceipt(normalized, protocol.ErrorInvalidCommand, "unhandled command")
	}
}

// History commands persist a candidate projection before swapping it into
// the live Agent state, so a
// failed durable commit leaves both history and its token baseline untouched.
func (a *Agent) clearHistoryCommand(cmd protocol.Command) error {
	a.mu.Lock()
	candidate := make([]messages.Message, 0, len(a.historyLocked()))
	a.mu.Unlock()
	if err := a.persistHistoryCommand(candidate, cmd); err != nil {
		return err
	}
	a.mu.Lock()
	a.conversation.recoveryHistory = nil
	a.turnMemory.tokenBaseline.promptTokens = 0
	a.turnMemory.tokenBaseline.historyLen = 0
	a.mu.Unlock()
	a.emit(protocol.EventView{Kind: protocol.EventStateChanged})
	a.emitStatus("history cleared")
	a.publishState()
	return nil
}

func (a *Agent) removeMessagesCommand(cmd protocol.Command) error {
	n := cmd.Remove.Count
	a.mu.Lock()
	candidate := messages.Clone(a.historyLocked())
	if n > 0 && len(a.historyLocked()) > 0 {
		if n > len(candidate) {
			n = len(candidate)
		}
		candidate = sanitizeToolPairs(candidate[:len(candidate)-n])
	}
	a.mu.Unlock()
	if err := a.persistHistoryCommand(candidate, cmd); err != nil {
		return err
	}
	a.mu.Lock()
	a.conversation.recoveryHistory = nil
	a.turnMemory.tokenBaseline.promptTokens = 0
	a.turnMemory.tokenBaseline.historyLen = 0
	a.mu.Unlock()
	a.emit(protocol.EventView{Kind: protocol.EventStateChanged, Text: fmt.Sprintf("removed last %d message(s)", n)})
	a.publishState()
	return nil
}

func (a *Agent) rewindMessagesCommand(cmd protocol.Command) error {
	n := cmd.Rewind.Count
	a.mu.Lock()
	candidate := messages.Clone(a.historyLocked())
	if n < 0 {
		n = 0
	}
	if n > len(candidate) {
		n = len(candidate)
	}
	candidate = sanitizeToolPairs(candidate[:n])
	a.mu.Unlock()
	if err := a.persistHistoryCommand(candidate, cmd); err != nil {
		return err
	}
	a.mu.Lock()
	a.conversation.recoveryHistory = nil
	a.turnMemory.tokenBaseline.promptTokens = 0
	a.turnMemory.tokenBaseline.historyLen = 0
	a.mu.Unlock()
	a.emit(protocol.EventView{Kind: protocol.EventStateChanged, Text: fmt.Sprintf("rewound to message %d", n)})
	a.publishState()
	return nil
}

// Command handlers for runtime configuration and read-only queries.
func (a *Agent) applyQueryCommand(cmd protocol.Command) protocol.Receipt {
	if cmd.Query == nil {
		return a.rejectedReceipt(cmd, protocol.ErrorInvalidCommand, "query payload is required")
	}
	return a.scheduleOperation(cmd, "query:"+string(cmd.Query.Kind), func(ctx context.Context) (string, error) {
		report, err := a.Query(ctx, cmd.Query.Kind)
		if err != nil {
			return "", err
		}
		return report.Text, nil
	}, operationConcurrent)
}

func (a *Agent) applySetWorkspaceCommand(cmd protocol.Command) protocol.Receipt {
	if cmd.Workspace == nil {
		return a.rejectedReceipt(cmd, protocol.ErrorInvalidCommand, "workspace payload is required")
	}
	return a.scheduleCommandOperation(cmd, "cd", func(ctx context.Context) (string, error) {
		a.mu.Lock()
		path := cmd.Workspace.Path
		if !filepath.IsAbs(path) {
			path = filepath.Join(a.services.cfg.Workspace, path)
		}
		a.mu.Unlock()
		abs, err := filepath.Abs(path)
		if err != nil {
			return "", err
		}
		if err := a.setWorkspaceContext(ctx, abs); err != nil {
			return "", err
		}
		a.emitStatus("workspace → %s", abs)
		return "workspace → " + abs, nil
	})
}

func (a *Agent) applyReloadSettingsCommand(cmd protocol.Command) protocol.Receipt {
	if cmd.Reload == nil {
		return a.rejectedReceipt(cmd, protocol.ErrorInvalidCommand, "reload payload is required")
	}
	if cmd.Reload.UserPreferences {
		return a.reloadUserPreferences(cmd)
	}
	return a.scheduleCommandOperation(cmd, "reload", func(ctx context.Context) (string, error) {
		a.mu.Lock()
		workspace := a.services.cfg.Workspace
		a.mu.Unlock()
		if err := a.reloadSettingsContext(ctx, workspace); err != nil {
			return "", err
		}
		a.emitStatus("settings reloaded from .ccdp/settings.json")
		return "settings reloaded from .ccdp/settings.json", nil
	})
}

func (a *Agent) applyTrustProjectCommand(cmd protocol.Command) protocol.Receipt {
	if cmd.TrustProject == nil {
		return a.rejectedReceipt(cmd, protocol.ErrorInvalidCommand, "trust payload is required")
	}
	return a.scheduleCommandOperation(cmd, "trust", func(ctx context.Context) (string, error) {
		if err := a.trustProjectContext(ctx, cmd.TrustProject.Revoke); err != nil {
			return "", err
		}
		if cmd.TrustProject.Revoke {
			return "project trust revoked", nil
		}
		return "project trusted and executable settings reloaded", nil
	})
}

// Runtime sections are immutable history entries. Only a changed section is
// appended, preserving the complete previous request as a cacheable prefix.
// A repository snapshot belongs to a real user input and a read policy, not to
// tool completions or goal continuation messages.
func (step *stepRuntime) loadRuntimeContext(memory string, blocked bool) {
	previous := make(map[string]messages.Message)
	var input messages.Message
	for i := len(step.history) - 1; i >= 0; i-- {
		m := step.history[i]
		if strings.HasPrefix(m.InternalSource, "runtime_") {
			if _, seen := previous[m.InternalSource]; !seen {
				previous[m.InternalSource] = m
			}
		}
		if input.Role == "" && m.Role == messages.RoleUser && m.InternalSource == "" {
			input = m
		}
	}
	add := func(section, key, value string) {
		source := "runtime_" + section
		old, exists := previous[source]
		if value == "" {
			if !exists {
				return
			}
			value = "None."
		}
		content := "<runtime_context section=\"" + section + "\">\n" + value + "\n</runtime_context>"
		if exists && old.Content == content && old.ContextKey == key {
			return
		}
		m := messages.Message{Role: messages.RoleUser, InternalSource: source, ContextKey: key,
			Content: content, ImagesFrozen: true, CreatedAt: time.Now().UTC()}
		messages.EnsureID(&m)
		step.contextMessages = append(step.contextMessages, m)
	}
	access := fmt.Sprintf("Permission mode: %s. Outbound network=%t; local development TCP/UDP=%t. Unix sockets are allowed under writable project, scratch and cache roots. Use TMPDIR/XDG_RUNTIME_DIR for private temporary files and IPC. Build and package caches persist for this project and access scope. Global installs, host credentials and outside Unix sockets require explicit access.",
		step.cfg.PermissionMode, step.policy.NetworkAllowed(), step.policy.LocalDevelopmentNetwork)
	if blocked {
		access += "\nProject execution is unavailable pending environment cleanup. Conversation, saved outputs, diagnostics and process cleanup remain available. Do not retry project operations or request broader access."
	}
	add("access", "", access)
	if !blocked {
		policy := step.policy
		// Runtime paths and scratch revisions do not affect repository visibility.
		scope, _ := json.Marshal(struct {
			Workspace, InputID, Query                          string
			Denied, Private, Credentials, ReadOnly, Additional []string
		}{step.cfg.Workspace, input.ID, input.Content, policy.DisallowedDirs, policy.PrivateRoots,
			policy.CredentialDirs, policy.ReadOnlyDirs, policy.AdditionalDirs})
		key := fmt.Sprintf("%x", sha256.Sum256(scope))
		if previous["runtime_repository"].ContextKey != key {
			if info, err := workspace.CachedScan(step.cfg.Workspace, false); err == nil && info != nil {
				layout := info.RelevantRepoMap(120, input.Content, func(path string) bool {
					_, err := policy.ResolveRead(filepath.Join(step.cfg.Workspace, path))
					return err == nil
				})
				add("repository", key, "# Repository layout\nSnapshot at this input boundary; use Glob/LS/Rg for current paths and contents.\n"+layout)
			}
		}
	}
	add("memory", "", memory)
	add("todo", "", step.todoPrompt)
	add("goal", "", step.goalPrompt)
	if step.modelSwitchMsg != "" {
		add("model", "", step.modelSwitchMsg)
	}
	if step.interruptNote {
		// Two interruptions with the same text are distinct events.
		add("interrupt", fmt.Sprintf("%d", step.turn), "The previous turn was interrupted. Tools may have partially executed. Verify affected state before continuing.")
	}
}

// beginRuntimeCommand reserves a live run while its directory lock is released
// for a cross-owner call. The driver cannot settle an idle view until every
// admitted command has returned; completing the last call wakes that check.
// Caller holds r.mu.
func (r *managedRun) beginRuntimeCommand() {
	r.commandsInFlight++
	if r.commandChanges == nil {
		r.commandChanges = make(chan struct{}, 1)
	}
}
func (r *managedRun) finishRuntimeCommand() {
	r.mu.Lock()
	r.commandsInFlight--
	if r.commandsInFlight == 0 {
		select {
		case r.commandChanges <- struct{}{}:
		default:
		}
	}
	r.mu.Unlock()
}
func (b childRunBoundary) Changes() <-chan struct{} {
	b.run.mu.Lock()
	defer b.run.mu.Unlock()
	if b.run.commandChanges == nil {
		b.run.commandChanges = make(chan struct{}, 1)
	}
	return b.run.commandChanges
}
