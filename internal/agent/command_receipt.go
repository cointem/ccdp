package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sync/atomic"
	"time"

	"ccdp/internal/messages"
	"ccdp/internal/protocol"
	"ccdp/internal/session"
)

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
	terminal := protocol.Update{Type: protocol.UpdateReceipt, Cursor: state.Cursor, Revision: r.Revision, Receipt: &r}
	a.enqueueViewsLocked(state, terminal)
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
