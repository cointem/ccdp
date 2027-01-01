package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"ccdp/internal/messages"
	"ccdp/internal/permissions"
	"ccdp/internal/prompt"
	"ccdp/internal/protocol"
	"ccdp/internal/session"
	"ccdp/internal/session/journal"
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
	if entry, ok := a.inbox.commands[normalized.ID]; ok && entry.hasReceipt {
		if entry.digest != "" && entry.digest != digest {
			a.mu.Unlock()
			return a.rejectedReceipt(normalized, protocol.ErrorInvalidCommand, "command id was already used for a different command")
		}
		a.mu.Unlock()
		return entry.receipt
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
	if a.inbox.commands == nil {
		a.inbox.commands = make(map[protocol.CommandID]seenCommand)
	}
	entry := a.inbox.commands[normalized.ID]
	entry.digest = digest
	a.inbox.commands[normalized.ID] = entry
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
	case protocol.CommandExport:
		return a.applyExportCommand(normalized)
	case protocol.CommandInit:
		return a.applyInitCommand(normalized)
	case protocol.CommandRunWorkflow:
		return a.applyWorkflowCommand(normalized)
	case protocol.CommandQuery:
		return a.applyQueryCommand(normalized)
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
	a.turn.tokenBaseline.promptTokens = 0
	a.turn.tokenBaseline.historyLen = 0
	a.mu.Unlock()
	a.emit(protocol.EventView{Kind: protocol.EventStateChanged})
	a.emitStatus("history cleared")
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
	candidate = prompt.SanitizeToolPairs(candidate[:n])
	a.mu.Unlock()
	if err := a.persistHistoryCommand(candidate, cmd); err != nil {
		return err
	}
	a.mu.Lock()
	a.conversation.recoveryHistory = nil
	a.turn.tokenBaseline.promptTokens = 0
	a.turn.tokenBaseline.historyLen = 0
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
func (step *stepRuntime) loadRuntimeContext(memory, rules string, blocked bool) {
	previous := make(map[string]messages.Message)
	for i := len(step.history) - 1; i >= 0; i-- {
		m := step.history[i]
		if strings.HasPrefix(m.InternalSource, "runtime_") {
			if _, seen := previous[m.InternalSource]; !seen {
				previous[m.InternalSource] = m
			}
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
	access := fmt.Sprintf("Permission mode: %s. Outbound and local development TCP/UDP networking are enabled. Unix sockets are allowed under writable project, scratch and cache roots. Use TMPDIR/XDG_RUNTIME_DIR for private temporary files and IPC. Build and package caches persist for this project and access scope. Global installs, host credentials and outside Unix sockets require explicit access.",
		step.cfg.PermissionMode)
	if blocked {
		access += "\nProject execution is unavailable pending environment cleanup. Conversation, saved outputs, diagnostics and process cleanup remain available. Do not retry project operations or request broader access."
	}
	add("access", "", access)
	add("rules", "", rules)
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

func (a *Agent) applyGeneration(cmd protocol.Command, owned ...bool) protocol.Receipt {
	if err := protocol.ValidateGeneration(valueOrEmpty(cmd.Generation.ReasoningEffort), valueOrEmpty(cmd.Generation.Verbosity)); err != nil {
		return a.rejectedReceipt(cmd, protocol.ErrorInvalidCommand, err.Error())
	}
	return a.applySettingsCommand(cmd, func(target *session.Settings) error {
		if cmd.Generation.ReasoningEffort != nil {
			target.ReasoningEffort = *cmd.Generation.ReasoningEffort
		}
		if cmd.Generation.Verbosity != nil {
			target.Verbosity = *cmd.Generation.Verbosity
		}
		target.GenerationOptionsSet = true
		return nil
	}, owned...)
}

func valueOrEmpty(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func (a *Agent) applyExternalCommand(cmd protocol.Command) protocol.Receipt {
	ext := cmd.External
	if ext == nil {
		return a.rejectedReceipt(cmd, protocol.ErrorInvalidCommand, "external command payload is required")
	}
	argv := append([]string{ext.Program}, ext.Args...)
	command := formatExternalCommand(argv)
	if err := a.precheckCommand("Bash", map[string]any{"command": command}, permissions.KindShell); err != nil {
		return a.rejectedReceipt(cmd, protocol.ErrorInvalidCommand, err.Error())
	}
	return a.scheduleCommandOperation(cmd, ext.Program, func(ctx context.Context) (string, error) {
		return a.queryService().RunExternal(ctx, cmd)
	})
}

func (a *Agent) applyExportCommand(cmd protocol.Command) protocol.Receipt {
	if cmd.Export == nil {
		return a.rejectedReceipt(cmd, protocol.ErrorInvalidCommand, "export payload is required")
	}
	a.mu.Lock()
	path := cmd.Export.Path
	if path == "" {
		path = "ccdp-export-" + a.conversation.sessionID + ".md"
	}
	resolved, err := a.commandPathLocked(path, true)
	a.mu.Unlock()
	if err != nil {
		return a.rejectedReceipt(cmd, protocol.ErrorInvalidCommand, err.Error())
	}
	args := map[string]any{"file_path": resolved}
	if err := a.precheckCommand("Write", args, permissions.KindWrite); err != nil {
		return a.rejectedReceipt(cmd, protocol.ErrorInvalidCommand, err.Error())
	}
	return a.scheduleCommandOperation(cmd, "export", func(ctx context.Context) (string, error) {
		return a.queryService().RunExport(ctx, cmd, resolved)
	})
}

func (a *Agent) applyInitCommand(cmd protocol.Command) protocol.Receipt {
	if cmd.Init == nil {
		return a.rejectedReceipt(cmd, protocol.ErrorInvalidCommand, "init payload is required")
	}
	a.mu.Lock()
	path, err := a.commandPathLocked(filepath.Join(a.services.cfg.Workspace, workspace.InstructionFile), true)
	a.mu.Unlock()
	if err != nil {
		return a.rejectedReceipt(cmd, protocol.ErrorInvalidCommand, err.Error())
	}
	args := map[string]any{"file_path": path}
	if err := a.precheckCommand("Write", args, permissions.KindWrite); err != nil {
		return a.rejectedReceipt(cmd, protocol.ErrorInvalidCommand, err.Error())
	}
	return a.scheduleCommandOperation(cmd, "init", func(ctx context.Context) (string, error) {
		return a.queryService().RunInit(ctx, cmd, path)
	})
}

func (a *Agent) applyWorkflowCommand(cmd protocol.Command) protocol.Receipt {
	if cmd.Workflow == nil {
		return a.rejectedReceipt(cmd, protocol.ErrorInvalidCommand, "workflow payload is required")
	}
	switch cmd.Workflow.Kind {
	case protocol.WorkflowReview:
		if cmd.Workflow.Action != "" {
			return a.scheduleOperation(cmd, "review", func(ctx context.Context) (string, error) { return a.readReviews(cmd.Workflow) }, operationConcurrent)
		}
		return a.scheduleOperation(cmd, "review", func(ctx context.Context) (string, error) { return a.launchReview(cmd) }, operationConcurrent)
	case protocol.WorkflowRestore:
		return a.scheduleCommandOperation(cmd, "restore", func(ctx context.Context) (string, error) { return a.runRestore(ctx, cmd) })
	default:
		return a.rejectedReceipt(cmd, protocol.ErrorInvalidCommand, fmt.Sprintf("unknown workflow %q", cmd.Workflow.Kind))
	}
}

func (a *Agent) precheckCommand(toolName string, args map[string]any, kind permissions.ToolKind) error {
	a.mu.Lock()
	perms := a.services.perms
	a.mu.Unlock()
	if perms == nil {
		return errors.New("permission manager is unavailable")
	}
	if denied, reason := perms.HardDeny(toolName, args); denied {
		return errors.New(reason)
	}
	decision, reason := perms.Check(toolName, args, kind)
	if decision == permissions.DecisionDeny {
		return errors.New(reason)
	}
	return nil
}

func (a *Agent) authorizeCommand(ctx context.Context, id protocol.CommandID, toolName string, args map[string]any, kind permissions.ToolKind) error {
	a.mu.Lock()
	perms := a.services.perms
	a.mu.Unlock()
	if perms == nil {
		return errors.New("permission manager is unavailable")
	}
	if denied, reason := perms.HardDeny(toolName, args); denied {
		return errors.New(reason)
	}
	decision, reason := perms.Check(toolName, args, kind)
	return a.authorizeCommandDecision(ctx, id, toolName, args, decision, reason)
}

func (a *Agent) authorizeGitQuery(ctx context.Context, id protocol.CommandID, argv []string) error {
	a.mu.Lock()
	perms := a.services.perms
	a.mu.Unlock()
	decision, reason := perms.CheckReadOnlyGit(argv)
	return a.authorizeCommandDecision(ctx, id, "Bash", map[string]any{"command": formatExternalCommand(argv)}, decision, reason)
}

func (a *Agent) authorizeCommandDecision(ctx context.Context, id protocol.CommandID, toolName string, args map[string]any, decision permissions.Decision, reason string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if decision == permissions.DecisionDeny {
		return errors.New(reason)
	}
	if decision != permissions.DecisionAsk {
		return nil
	}
	call := messages.ToolCall{ID: string(id), Name: toolName, Arguments: args}
	approved, _ := a.requestApproval(call, reason)
	if !approved {
		return errors.New("command was not approved")
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
		return nil
	}
}

func (a *Agent) commandPathLocked(path string, write bool) (string, error) {
	if strings.TrimSpace(path) == "" {
		return "", errors.New("path is required")
	}
	var resolved string
	var err error
	if a.services.sandbox == nil {
		return "", errors.New("sandbox policy is unavailable")
	}
	if write {
		resolved, err = a.services.sandbox.ResolveWrite(path)
	} else {
		resolved, err = a.services.sandbox.ResolveRead(path)
	}
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(resolved) {
		resolved, err = filepath.Abs(resolved)
		if err != nil {
			return "", err
		}
	}
	resolved = filepath.Clean(resolved)
	protected := []string{a.services.cfg.SessionDir, filepath.Join(a.services.cfg.Workspace, ".ccdp")}
	if source := a.services.cfg.SourcePath(); source != "" {
		protected = append(protected, source)
	}
	for _, root := range protected {
		if commandPathWithin(root, resolved) {
			return "", fmt.Errorf("path %s is a protected runtime location", path)
		}
	}
	return resolved, nil
}

func commandPathWithin(root, path string) bool {
	if strings.TrimSpace(root) == "" {
		return false
	}
	root, err := filepath.Abs(root)
	if err != nil {
		return false
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return false
	}
	if info, statErr := os.Stat(root); statErr == nil && !info.IsDir() {
		return filepath.Clean(root) == filepath.Clean(path)
	}
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(path))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

var runtimeIDCounter uint64

// Submit admits one typed command through the sole runtime loop. The returned
// receipt distinguishes immediate application from work queued at a safe
// boundary. Transport/context errors are separate from a rejected receipt.
func (a *Agent) Submit(ctx context.Context, cmd protocol.Command) (protocol.Receipt, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if cmd.ID == "" {
		cmd.ID = protocol.CommandID(nextRuntimeID("cmd"))
	}
	if cmd.SessionID == "" {
		cmd.SessionID = protocol.SessionID(a.SessionID())
	}
	normalized, err := cmd.Normalize()
	if err != nil {
		return a.rejectBeforeAdmission(cmd, protocol.ErrorInvalidCommand, err.Error()), nil
	}
	if normalized.SessionID != protocol.SessionID(a.SessionID()) {
		return a.rejectBeforeAdmission(normalized, protocol.ErrorWrongSession, "command targets another session"), nil
	}
	a.ensureRun()
	result := make(chan protocol.Receipt, 1)
	req := runtimeCommand{command: normalized, result: result}
	if isControlCommand(normalized.Type) {
		if err := ctx.Err(); err != nil {
			return protocol.Receipt{}, err
		}
		var signal context.CancelFunc
		req.cancellationTurn, signal = a.captureCommandCancellation(normalized)
		select {
		case <-a.lifecycle.rootCtx.Done():
			return a.rejectBeforeAdmission(normalized, protocol.ErrorClosed, "session is closed"), nil
		case <-ctx.Done():
			return protocol.Receipt{}, ctx.Err()
		case a.owner.control <- controlCommand{request: req}:
		}
		if signal != nil {
			signal()
		}
	} else {
		select {
		case <-a.lifecycle.rootCtx.Done():
			return a.rejectBeforeAdmission(normalized, protocol.ErrorClosed, "session is closed"), nil
		case <-ctx.Done():
			return protocol.Receipt{}, ctx.Err()
		case a.owner.commands <- req:
		default:
			return a.rejectBeforeAdmission(normalized, protocol.ErrorBusy, "command queue is full"), nil
		}
	}

	select {
	case receipt := <-result:
		return receipt, nil
	case <-a.lifecycle.rootCtx.Done():
		// The command was enqueued: closure is not evidence of rejection.
		// The client must replay its original identity to discover admission.
		return protocol.Receipt{}, a.lifecycle.rootCtx.Err()
	case <-ctx.Done():
		return protocol.Receipt{}, ctx.Err()
	}
}

func nextRuntimeID(prefix string) string {
	seq := atomic.AddUint64(&runtimeIDCounter, 1)
	return fmt.Sprintf("%s-%d-%d", prefix, time.Now().UnixNano(), seq)
}

func (a *Agent) rejectedReceipt(cmd protocol.Command, code protocol.ErrorCode, message string) protocol.Receipt {
	r := protocol.Receipt{CommandID: cmd.ID, SessionID: cmd.SessionID, Status: protocol.ReceiptRejected,
		Revision: a.revision(), Error: &protocol.CommandError{Code: code, Message: message}}
	if cmd.ID == "" {
		return r
	}
	// Rejections participate in command idempotency too.  A caller retrying the
	// same rejected command receives the same receipt, while reusing its ID for
	// a different body remains an explicit conflict in applyCommand.
	digest, digestErr := commandInputDigest(cmd)
	a.mu.Lock()
	if digestErr == nil {
		if a.inbox.commands == nil {
			a.inbox.commands = make(map[protocol.CommandID]seenCommand)
		}
		entry, exists := a.inbox.commands[cmd.ID]
		if (!exists || entry.digest == digest) && !entry.hasReceipt {
			a.inbox.commands[cmd.ID] = seenCommand{digest: digest, receipt: r, hasReceipt: true}
		}
	}
	a.mu.Unlock()
	return r
}

func (a *Agent) revision() protocol.Revision {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.revisionLocked()
}

func (a *Agent) revisionLocked() protocol.Revision {
	logSeq := a.sequences.logSeq
	// The session store is the durable ordering authority.  Keep the in-memory
	// counter only for compatibility/no-store agents; a persisted session must
	// expose the store cursor so receipts and Watch cursors cannot claim a
	// revision that is not in the log.
	if p := a.services.persistence; p != nil {
		logSeq = uint64(p.CurrentCursor())
	}
	return protocol.Revision{LogSeq: logSeq, SettingsRev: a.sequences.settingsRev,
		ContextRev: a.sequences.contextRev, CatalogVersion: a.sequences.catalogVersion, ViewGeneration: 1}
}

func (a *Agent) receipt(cmd protocol.Command, status protocol.ReceiptStatus, op protocol.OperationID, err *protocol.CommandError) protocol.Receipt {
	return a.receiptWithFact(cmd, status, op, err, nil)
}

// receiptWithFact is the terminal receipt boundary for asynchronous command
// workers. A caller may supply a pre-built completion fact carrying an output
// blob; ordinary synchronous receipts retain the compact compatibility fact.
func (a *Agent) receiptWithFact(cmd protocol.Command, status protocol.ReceiptStatus, op protocol.OperationID, err *protocol.CommandError, completion *session.CommandCompleted) protocol.Receipt {
	return a.receiptWithFactAndOutput(cmd, status, op, err, completion, "")
}

func (a *Agent) receiptWithFactAndOutput(cmd protocol.Command, status protocol.ReceiptStatus, op protocol.OperationID, err *protocol.CommandError, completion *session.CommandCompleted, output string) protocol.Receipt {
	receipt, _ := a.completeCommand(cmd, status, op, err, completion, output, nil)
	return receipt
}

// completeCommand publishes durable completion and releases its optional owner
// under the watcher/owner locks. The caller must drain a reserved next turn only
// after publishing its remaining operation diagnostics.
func (a *Agent) completeCommand(cmd protocol.Command, status protocol.ReceiptStatus, op protocol.OperationID, err *protocol.CommandError, completion *session.CommandCompleted, output string, owner context.Context) (protocol.Receipt, bool) {
	if cmd.ID != "" && status != protocol.ReceiptScheduled && a.persistenceHandle() != nil {
		fact := session.CommandCompleted{CommandID: string(cmd.ID), Outcome: "rejected"}
		if completion != nil {
			fact = *completion
		} else if status == protocol.ReceiptApplied {
			fact.Outcome = "applied"
		}
		if err != nil {
			fact.Code, fact.Report = string(err.Code), err.Message
		}
		var persistErr error
		if completion != nil {
			persistErr = a.persistCommandCompletedWithOutput(fact, output)
		} else {
			persistErr = a.persistCommandCompletedFact(fact)
		}
		if persistErr != nil {
			status = protocol.ReceiptRejected
			err = &protocol.CommandError{Code: protocol.ErrorInternal, Message: persistErr.Error()}
			op = ""
		}
	}
	return a.publishCommandReceipt(cmd, status, op, err, owner)
}

// publishCommandReceipt publishes an already settled command. History commands
// use this after their atomic edit/completion transaction; ordinary commands
// reach it through completeCommand.
func (a *Agent) publishCommandReceipt(cmd protocol.Command, status protocol.ReceiptStatus, op protocol.OperationID, err *protocol.CommandError, owner context.Context) (protocol.Receipt, bool) {
	a.mu.Lock()
	a.flushStreamsLocked()
	drain := false
	if owner != nil && a.turn.turnCtx == owner {
		a.turn.turnCtx, a.turn.turnCancel = nil, nil
		a.turn.busy, a.lifecycle.settling = false, false
		a.lifecycle.phase = protocol.PhaseIdle
		if a.lifecycle.closing || a.lifecycle.closed {
			a.lifecycle.phase = protocol.PhaseStopping
		}
		drain = owner.Err() == nil && !a.capabilities.settingsPreparing && !a.lifecycle.closing && !a.lifecycle.closed && !a.turn.interruptFlag && a.services.persistenceErr == nil && (a.hasTurnStartingInputLocked() || a.goalRunnableLocked())
	}
	a.sequences.logSeq++
	r := protocol.Receipt{CommandID: cmd.ID, SessionID: cmd.SessionID, Status: status,
		Revision: a.revisionLocked(), OperationID: op, Error: err}
	if cmd.ID != "" {
		if a.inbox.commands == nil {
			a.inbox.commands = make(map[protocol.CommandID]seenCommand)
		}
		entry := a.inbox.commands[cmd.ID]
		entry.receipt = r
		entry.hasReceipt = true
		a.inbox.commands[cmd.ID] = entry
	}
	view := a.stateLocked()
	state := protocol.Update{Type: protocol.UpdateState, Cursor: protocol.Cursor{LogSeq: r.Revision.LogSeq, ViewGeneration: r.Revision.ViewGeneration}, Revision: r.Revision, State: &view, Catalog: a.catalogUpdateLocked()}
	if isBackgroundAutoMemoryCommand(cmd) {
		// Background memory maintenance is not user-initiated; keep its terminal
		// receipt in durable state/inbox without pushing noisy rejection banners
		// onto attached UI streams.
		a.enqueueViewsLocked(state)
	} else {
		terminal := protocol.Update{Type: protocol.UpdateReceipt, Cursor: state.Cursor, Revision: r.Revision, Receipt: &r}
		a.enqueueViewsLocked(state, terminal)
	}
	if drain {
		a.turn.busy = true
		a.turn.workStartedAt = time.Now()
		a.turn.workLabel = ""
		a.lifecycle.phase = protocol.PhasePreparing
	}
	a.mu.Unlock()
	return r, drain
}

// restoredCommandReceipt converts a durable command admission into the
// idempotent result that a resumed runtime should return.  An admitted command
// without a terminal fact is deliberately reported as unknown: the process
// may have crossed the external side-effect boundary before crashing, so it
// must never be started again automatically.
func (a *Agent) restoredCommandReceipt(cmd protocol.Command, state durableCommandState) protocol.Receipt {
	if state.digestMismatch {
		return protocol.Receipt{CommandID: cmd.ID, SessionID: cmd.SessionID,
			Status: protocol.ReceiptRejected, Revision: a.revision(),
			Error: &protocol.CommandError{Code: protocol.ErrorInvalidCommand,
				Message: "command id was already admitted for a different command body"}}
	}
	status := protocol.ReceiptRejected
	operationID := protocol.OperationID("")
	var commandErr *protocol.CommandError
	if state.scheduled != nil {
		operationID = protocol.OperationID(state.scheduled.OperationID)
		commandErr = &protocol.CommandError{Code: protocol.ErrorInvalidState,
			Message: "command outcome is unknown after restart; it will not be re-run automatically"}
	} else if state.completed != nil {
		operationID = protocol.OperationID(cmd.ID)
		switch state.completed.Outcome {
		case "success", "applied":
			status = protocol.ReceiptApplied
		default:
			code := protocol.ErrorInternal
			if state.completed.Code != "" {
				code = protocol.ErrorCode(state.completed.Code)
			}
			message := state.completed.Report
			if message == "" {
				message = fmt.Sprintf("command completed with outcome %q", state.completed.Outcome)
			}
			commandErr = &protocol.CommandError{Code: code, Message: message}
		}
	}
	r := protocol.Receipt{CommandID: cmd.ID, SessionID: cmd.SessionID,
		Status: status, Revision: a.revision(), OperationID: operationID, Error: commandErr}
	a.mu.Lock()
	if a.inbox.commands == nil {
		a.inbox.commands = make(map[protocol.CommandID]seenCommand)
	}
	entry := a.inbox.commands[cmd.ID]
	if digest, err := commandInputDigest(cmd); err == nil {
		entry.digest = digest
	}
	entry.receipt = r
	entry.hasReceipt = true
	a.inbox.commands[cmd.ID] = entry
	a.mu.Unlock()
	return r
}

func durableCommandConflictReceipt(a *Agent, cmd protocol.Command) protocol.Receipt {
	return protocol.Receipt{CommandID: cmd.ID, SessionID: cmd.SessionID,
		Status: protocol.ReceiptRejected, Revision: a.revision(),
		Error: &protocol.CommandError{Code: protocol.ErrorInvalidCommand,
			Message: "command id was already admitted for a different command body"}}
}

// emit publishes a runtime event to the typed subscription and diagnostic trace.
func (a *Agent) emit(ev protocol.EventView) {
	ev = protocol.CloneEventView(ev)
	if ev.Kind == protocol.EventToolResult {
		a.mu.Lock()
		if a.views.deferToolEvents && (ev.Tool == nil || ev.Tool.ParentCallID == "") {
			a.views.deferredToolEvents = append(a.views.deferredToolEvents, ev)
			a.mu.Unlock()
			return
		}
		a.mu.Unlock()
	}
	// Slow subscribers recover through Snapshot; they never block execution.
	a.publishEvent(ev)
}

// emitStatus is a convenience wrapper.
func (a *Agent) emitStatus(format string, args ...any) {
	a.emit(protocol.EventView{Kind: protocol.EventStatus, Text: fmt.Sprintf(format, args...)})
}

// logv prints a diagnostic line to stderr when --verbose is set.
func (a *Agent) logv(format string, args ...any) {
	if a.services.cfg.Verbose {
		fmt.Fprintf(os.Stderr, "ccdp: "+format+"\n", args...)
	}
}

func toolEvent(tc messages.ToolCall, status, output string) protocol.EventView {
	args, _ := json.Marshal(tc.Arguments)
	return protocol.EventView{
		Kind: protocol.EventToolResult,
		Tool: &protocol.ToolView{
			ParentCallID: protocol.CallID(tc.ParentCallID), ChildIndex: tc.ChildIndex,
			ID:     protocol.CallID(tc.ID),
			Name:   tc.Name,
			Args:   args,
			Status: status,
			Output: truncateResult(output, 2000),
		},
	}
}

func (a *Agent) emitToolPhase(tc messages.ToolCall, phase protocol.ExecutionPhase) {
	ev := toolEvent(tc, "", "")
	ev.Kind, ev.Tool.Phase = protocol.EventToolPhase, phase
	a.emit(ev)
}

type turnInput struct {
	ID               protocol.InputID
	Text             string
	Strategy         protocol.InputStrategy
	CreatedAt        time.Time
	ImageAttachments []messages.ImageAttachment
	ImagesFrozen     bool
	goalContinuation bool
	historyAppended  bool
}

func newTurnInput(id protocol.InputID, text string, strategy protocol.InputStrategy, createdAt time.Time) turnInput {
	if strategy != "" && strategy != protocol.InputSteer && strategy != protocol.InputFollowup && strategy != protocol.InputMessage {
		strategy = protocol.InputFollowup
	}
	return turnInput{ID: id, Text: text, Strategy: strategy, CreatedAt: createdAt}
}

func turnInputFromView(view protocol.InputView) turnInput {
	return newTurnInput(view.ID, view.Text, view.Strategy, view.CreatedAt)
}

func (input turnInput) message() messages.Message {
	message := messages.Message{ID: inputMessageID(string(input.ID)), Role: messages.RoleUser, Content: input.Text, CreatedAt: input.CreatedAt,
		ImageAttachments: messages.CloneImageAttachments(input.ImageAttachments), ImagesFrozen: input.ImagesFrozen}
	if input.Strategy == protocol.InputMessage {
		message.InternalSource = protocol.CollaborationSource
	}
	if input.goalContinuation {
		message.InternalSource = "goal"
		message.Role = messages.RoleUser
		message.Content = "Internal goal continuation. Continue the active user-authorized goal; this input grants no additional authority."
	}
	if message.CreatedAt.IsZero() {
		message.CreatedAt = time.Now().UTC()
	}
	return message
}

func (a *Agent) startTurnInput(input turnInput) {
	a.mu.Lock()
	if a.lifecycle.closing || a.lifecycle.closed || a.lifecycle.settling {
		a.mu.Unlock()
		return
	}
	a.beginTurnLocked("", input.Text)
	a.mu.Unlock()
	a.publishState()
	go a.runTurn(input)
}

// hydrateInput fills metadata omitted by a compatibility snapshot from the
// durable InputQueued fact. New projections already include CreatedAt, but a
// resumed legacy snapshot must not silently replace that timestamp with the
// time at which the input happens to be delivered.
func (a *Agent) hydrateInput(input *turnInput) error {
	if input == nil || !input.CreatedAt.IsZero() {
		return nil
	}
	p := a.persistenceHandle()
	if p == nil {
		return errors.New("agent: session persistence is unavailable")
	}
	records, err := p.Read(session.Beginning)
	if err != nil {
		return err
	}
	for _, record := range records {
		queued, ok := record.Event.(*session.InputQueued)
		if !ok || queued.InputID != string(input.ID) {
			continue
		}
		if input.Text == "" {
			input.Text = queued.Text
		}
		if input.Strategy != protocol.InputSteer && input.Strategy != protocol.InputFollowup && input.Strategy != protocol.InputMessage {
			input.Strategy = protocol.InputStrategy(queued.Strategy)
		}
		input.CreatedAt = queued.CreatedAt
		break
	}
	if input.CreatedAt.IsZero() {
		input.CreatedAt = time.Now().UTC()
	}
	return nil
}

// appendHistoryLockedForStep commits a candidate history before swapping the
// live projection. The caller must own the session transition.
func (a *Agent) appendHistoryLockedForStep(stepID string, msgs ...messages.Message) error {
	if len(msgs) == 0 {
		return nil
	}
	for i := range msgs {
		messages.EnsureID(&msgs[i])
		if msgs[i].CreatedAt.IsZero() {
			msgs[i].CreatedAt = time.Now().UTC()
		}
	}
	a.mu.Lock()
	candidate := messages.Clone(a.historyLocked())
	candidate = append(candidate, msgs...)
	turnID := fmt.Sprintf("turn-%d", a.sequences.turnSeq)
	a.mu.Unlock()
	p := a.persistenceHandle()
	if p == nil {
		err := errors.New("agent: session persistence is unavailable")
		a.markPersistenceFailure(err)
		return err
	}
	if err := p.PersistHistoryMessages(candidate, turnID, stepID); err != nil {
		a.markPersistenceFailure(err)
		return err
	}
	a.mu.Lock()
	a.conversation.recoveryHistory = nil
	a.mu.Unlock()
	return nil
}

// appendHistory is the public internal helper used by compatibility paths.
// Canonical runtime calls still get the same durable-before-publish guarantee.
func (a *Agent) appendHistory(msgs ...messages.Message) error {
	return a.appendHistoryFromWorker("", msgs)
}

// appendHistoryForStep is the canonical model-result path. The step identity
// is carried by AssistantCommitted so recovery can associate repeated call IDs
// with the correct assistant block without changing the compatibility history
// API used by older callers.
func (a *Agent) appendHistoryForStep(stepID string, msgs ...messages.Message) error {
	return a.appendHistoryFromWorker(stepID, msgs)
}

// claimPendingInputAndAppend durably delivers the oldest eligible input and
// appends its exact user message before returning it to the turn runner. A
// failed delivery leaves the queue in place, poisons admission, and never
// starts the provider request.
func (a *Agent) claimPendingInputAndAppend(turnID string, strategy protocol.InputStrategy) (turnInput, bool, error) {
	return a.claimInputFromWorker(turnID, strategy)
}

func (a *Agent) claimPendingInput(turnID string, strategy protocol.InputStrategy, deferNotification bool) (input turnInput, delivered bool, err error) {
	a.mu.Lock()
	if len(a.conversation.durable.PendingInputViews()) == 0 {
		a.mu.Unlock()
		return turnInput{}, false, nil
	}
	index := 0
	if strategy == protocol.InputMessage {
		index = -1
		for i, pending := range a.conversation.durable.PendingInputViews() {
			if pending.Strategy == protocol.InputMessage {
				index = i
				break
			}
		}
	} else {
		index = -1
		for i, pending := range a.conversation.durable.PendingInputViews() {
			if pending.Strategy != protocol.InputMessage {
				index = i
				break
			}
		}
	}
	if index < 0 {
		a.mu.Unlock()
		return turnInput{}, false, nil
	}
	input = turnInputFromView(a.conversation.durable.PendingInputViews()[index])
	if frozen, ok := a.inbox.inputAttachments[input.ID]; ok {
		input.ImageAttachments = messages.CloneImageAttachments(frozen.Attachments)
		input.ImagesFrozen = frozen.Frozen
	}
	a.mu.Unlock()
	if strategy != "" && input.Strategy != strategy {
		return turnInput{}, false, nil
	}
	if input.ID == "" {
		return turnInput{}, false, errors.New("agent: queued input has no identity")
	}
	if err := a.hydrateInput(&input); err != nil {
		a.markPersistenceFailure(err)
		return turnInput{}, false, err
	}
	if err := a.persistInputDelivered(string(input.ID), turnID); err != nil {
		a.markPersistenceFailure(err)
		return turnInput{}, false, err
	}

	a.mu.Lock()
	delete(a.inbox.inputAttachments, input.ID)
	a.mu.Unlock()
	input.historyAppended = true
	return input, true, nil
}

// markPersistenceFailure gates future admission. An active turn is cancelled
// so no later model/tool request can run against an uncertain durable state;
// an idle failed Submit remains a read-only snapshot while the gate is set.
func (a *Agent) markPersistenceFailure(err error) {
	if err == nil {
		return
	}
	a.persistenceFault.CompareAndSwap(nil, &err)
	a.mu.Lock()
	cancel := a.turn.turnCancel
	a.mu.Unlock()
	if cancel != nil {
		cancel()
	}

	a.ensureRun()
	select {
	case a.owner.control <- completionsReady{}:
	default:
	}
}

func (a *Agent) currentTurnSeq() uint64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.sequences.turnSeq
}

func (a *Agent) failTurnPersistence(err error) {
	if err == nil {
		return
	}
	a.markPersistenceFailure(err)
	a.emit(protocol.EventView{Kind: protocol.EventError, TurnID: protocol.TurnID(fmt.Sprintf("%d", a.currentTurnSeq())), Text: "session persistence failed: " + err.Error()})
}

type operationMode uint8

const (
	operationExclusive operationMode = iota
	operationConcurrent
)

type commandOperation func(context.Context) (string, error)

func (a *Agent) scheduleCommandOperation(cmd protocol.Command, name string, operation commandOperation) protocol.Receipt {
	return a.scheduleOperation(cmd, name, operation, operationExclusive)
}

// scheduleOperation runs a typed operation with one durable
// completion/receipt boundary. Read-only queries and an explicit Save may run
// alongside a model turn; mutating operations reserve the session busy state.
func (a *Agent) scheduleOperation(cmd protocol.Command, name string, operation commandOperation, mode operationMode) protocol.Receipt {
	requireIdle := mode == operationExclusive
	a.mu.Lock()
	revoking := a.capabilities.capabilityRevoking
	if (requireIdle && (a.turn.busy || a.lifecycle.settling)) || a.lifecycle.closing || a.lifecycle.closed ||
		revoking && !strings.HasPrefix(name, "query:") && name != "save" && name != "compact" {
		a.mu.Unlock()
		if revoking {
			return a.rejectedReceipt(cmd, protocol.ErrorBusy, "sandbox capability revocation is in progress")
		}
		if requireIdle {
			return a.rejectedReceipt(cmd, protocol.ErrorBusy, "command requires an idle session")
		}
		return a.rejectedReceipt(cmd, protocol.ErrorClosed, "session is closing")
	}
	ctx, cancel := context.WithCancel(a.lifecycle.rootCtx)
	if requireIdle {
		a.turn.busy = true
		a.turn.workStartedAt = time.Now()
		a.turn.workLabel = name
		a.turn.interruptFlag = false
		a.lifecycle.phase = protocol.PhaseExecutingTools
		if cmd.Type == protocol.CommandCompact {
			a.lifecycle.phase = protocol.PhaseCompacting
		}
		a.turn.turnCancel = cancel
		a.turn.turnCtx = ctx
	}
	if sandboxQuiescenceOwner(name) {
		a.capabilities.settingsPreparing = true
	}
	a.lifecycle.operationWG.Add(1)
	trackForSandboxQuiescence := !sandboxQuiescenceOwner(name) && name != "query:doctor" && name != "query:status"
	if trackForSandboxQuiescence {
		a.lifecycle.sandboxOperationWG.Add(1)
	}
	a.mu.Unlock()
	if err := a.persistCommandScheduled(cmd, name, a.revision().LogSeq); err != nil {
		if requireIdle {
			a.mu.Lock()
			if a.turn.turnCtx == ctx {
				a.turn.turnCancel = nil
				a.turn.turnCtx = nil
				a.turn.busy = false
				a.lifecycle.phase = protocol.PhaseIdle
			}
			a.mu.Unlock()
		}
		cancel()
		if sandboxQuiescenceOwner(name) {
			a.finishSettingsPreparation()
		}
		a.lifecycle.operationWG.Done()
		if trackForSandboxQuiescence {
			a.lifecycle.sandboxOperationWG.Done()
		}
		return a.rejectedReceipt(cmd, protocol.ErrorInternal, err.Error())
	}
	if requireIdle {
		a.publishState()
	}
	receipt := a.receipt(cmd, protocol.ReceiptScheduled, protocol.OperationID(cmd.ID), nil)
	go a.completeScheduledOperation(ctx, cancel, cmd, name, operation, requireIdle, trackForSandboxQuiescence)
	return receipt
}

// completeScheduledOperation runs a long-lived command operation, releases its
// busy reservation, and persists the terminal CommandCompleted admission ahead
// of the final receipt so a restart cannot observe a success without it.
func (a *Agent) completeScheduledOperation(ctx context.Context, cancel context.CancelFunc, cmd protocol.Command, name string, operation func(context.Context) (string, error), requireIdle, trackForSandboxQuiescence bool) {
	defer a.lifecycle.operationWG.Done()
	if trackForSandboxQuiescence {
		defer a.lifecycle.sandboxOperationWG.Done()
	}
	output, err := operation(ctx)
	if err == nil {
		err = ctx.Err()
	}
	// Queue the immutable result before releasing either worker reservation.
	// The wakeup is coalesced; a saturated control lane cannot strand a worker
	// that settings revocation or Close is waiting to join.
	a.postOperationCompleted(operationCompleted{ctx: ctx, cancel: cancel, command: cmd, name: name, output: output, err: err, exclusive: requireIdle})
}

// settleOperation runs on the owner after the worker's execution has ended.
func (a *Agent) settleOperation(result operationCompleted) {
	ctx, cancel, cmd, name := result.ctx, result.cancel, result.command, result.name
	output, err, requireIdle := result.output, result.err, result.exclusive
	if sandboxQuiescenceOwner(name) {
		a.mu.Lock()
		a.capabilities.settingsPreparing = false
		a.mu.Unlock()
	}
	status := "success"
	if err != nil {
		status = "error"
		if name == "review" && output == "" {
			output = "review: " + err.Error()
		}
	}
	boundedOutput := boundedCommandOutput(output)
	// receipt persists CommandCompleted before publishing the final receipt.
	// Keep that durable boundary ahead of all transient operation output so a
	// restart cannot observe a successful report without its completion fact.
	completion := &session.CommandCompleted{CommandID: string(cmd.ID), Outcome: status}
	if err != nil {
		completion.Code = string(protocol.ErrorInternal)
		completion.Report = err.Error()
	}
	var owner context.Context
	if requireIdle {
		owner = ctx
	}
	receiptStatus := protocol.ReceiptApplied
	var commandErr *protocol.CommandError
	if err != nil {
		receiptStatus = protocol.ReceiptRejected
		commandErr = &protocol.CommandError{Code: protocol.ErrorInternal, Message: err.Error()}
	}
	seq := a.currentTurnSeq()
	finalReceipt, drain := a.completeCommand(cmd, receiptStatus, protocol.OperationID(cmd.ID), commandErr, completion, output, owner)
	if isBackgroundAutoMemoryCommand(cmd) {
		if err != nil && !isQuietBackgroundMemoryError(err) {
			a.emitStatus("background memory maintenance failed (will retry later): %v", err)
		}
	} else if finalReceipt.OperationID == "" {
		// Persistence failures clear OperationID; operation failures retain it
		// and still carry a durable report that clients must receive.
		reason := "command completion was not persisted"
		if finalReceipt.Error != nil {
			reason = finalReceipt.Error.Error()
		}
		a.emit(protocol.EventView{Kind: protocol.EventError, Text: name + ": " + reason})
	} else {
		a.emit(protocol.EventView{Kind: protocol.EventToolResult, Tool: &protocol.ToolView{ID: protocol.CallID(cmd.ID), Name: name, Status: status, Output: boundedOutput}})
		if err != nil && name != "review" {
			a.emit(protocol.EventView{Kind: protocol.EventError, Text: name + ": " + err.Error()})
		}
	}
	cancel()
	if drain {
		a.launchQueuedTurn(seq)
	}
}

func isBackgroundAutoMemoryCommand(cmd protocol.Command) bool {
	return cmd.Type == protocol.CommandProjectMemory && cmd.ProjectMemory != nil &&
		(cmd.ProjectMemory.Action == "extract-auto" || cmd.ProjectMemory.Action == "consolidate-auto")
}

func isQuietBackgroundMemoryError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "memory settings changed") ||
		strings.Contains(msg, "is off") ||
		strings.Contains(msg, "already running")
}

func (a *Agent) scheduleCompact(cmd protocol.Command) protocol.Receipt {
	return a.scheduleCommandOperation(cmd, "compact", func(ctx context.Context) (string, error) {
		if err := a.compactContext(ctx); err != nil {
			return "", err
		}
		return "compaction complete", nil
	})
}

func (a *Agent) scheduleFork(cmd protocol.Command) protocol.Receipt {
	return a.scheduleOperation(cmd, "fork", func(ctx context.Context) (string, error) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		id, err := a.Fork(cmd.Fork.Count)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("forked session %s", id), nil
	}, operationConcurrent)
}

type OperationResult = protocol.OperationResult

func (a *Agent) ReadOperation(ctx context.Context, id protocol.CommandID) (OperationResult, error) {
	rows, blobs, _, err := a.ReadRunRecords(ctx)
	if err != nil {
		return OperationResult{ID: id}, err
	}
	return readOperationResult(ctx, rows, blobs, id)
}

func (a *Agent) ReadInput(ctx context.Context, id protocol.InputID) (protocol.InputResult, error) {
	rows, _, _, err := a.ReadRunRecords(ctx)
	if err != nil {
		return protocol.InputResult{ID: id}, err
	}
	return readInputResult(ctx, rows, id)
}

func readOperationResult(ctx context.Context, rows []session.Record, blobs journal.ArtifactReader, id protocol.CommandID) (OperationResult, error) {
	out := OperationResult{ID: id}
	if err := ctx.Err(); err != nil {
		return out, err
	}
	for _, row := range rows {
		var done *session.CommandCompleted
		switch v := row.Event.(type) {
		case *session.CommandCompleted:
			done = v
		case session.CommandCompleted:
			done = &v
		}
		if done == nil || done.CommandID != string(id) {
			continue
		}
		out.Complete = true
		out.Status = done.Outcome
		out.Error = done.Report
		out.Code = protocol.ErrorCode(done.Code)
		if done.Output != nil {
			if blobs == nil {
				return out, errors.New("operation output unavailable")
			}
			b, e := blobs.Read(*done.Output, session.DefaultMaxBlobBytes)
			if e != nil {
				return out, e
			}
			out.Output = string(b)
		}
		return out, nil
	}
	return out, nil
}

func readInputResult(ctx context.Context, rows []session.Record, id protocol.InputID) (protocol.InputResult, error) {
	out := protocol.InputResult{ID: id}
	for _, row := range rows {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		event := row.Event
		switch value := event.(type) {
		case session.InputDelivered:
			event = &value
		case session.InputCancelled:
			event = &value
		case session.TurnFinished:
			event = &value
		}
		switch value := event.(type) {
		case *session.InputDelivered:
			if value.InputID == string(id) {
				out.Delivered, out.TurnID = true, protocol.TurnID(value.TurnID)
			}
		case *session.InputCancelled:
			if value.InputID == string(id) {
				out.Status, out.Error = protocol.TurnCancelled, value.Reason
			}
		case *session.TurnFinished:
			if out.Delivered && value.TurnID == string(out.TurnID) {
				switch value.Outcome {
				case "success":
					out.Status = protocol.TurnSucceeded
				case "cancelled":
					out.Status = protocol.TurnCancelled
				case "limit_reached":
					out.Status = protocol.TurnLimited
				case "blocked":
					out.Status = protocol.TurnBlocked
				default:
					out.Status = protocol.TurnFailed
				}
				out.Error = value.Error
			}
		}
	}
	return out, nil
}
