package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"ccdp/internal/protocol"
	"ccdp/internal/session"
	"ccdp/internal/session/journal"
)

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
		revoking && !strings.HasPrefix(name, "query:") && name != "save" && name != "compact" && cmd.Type != protocol.CommandSetWorkspace {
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
	if finalReceipt.OperationID == "" {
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
