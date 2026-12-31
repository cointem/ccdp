package agent

import (
	"context"
	"errors"
	"fmt"
	"time"

	"ccdp/internal/messages"
	"ccdp/internal/prompt"
	"ccdp/internal/protocol"
	"ccdp/internal/session"
)

type controlCommand struct{ request runtimeCommand }

func (controlCommand) ownerControlMessage() {}
func isControlCommand(kind protocol.CommandType) bool {
	switch kind {
	case protocol.CommandInterrupt, protocol.CommandStop, protocol.CommandApproveTool, protocol.CommandAnswerQuestion:
		return true
	}
	return false
}

type rejectedCommand struct {
	receipt protocol.Receipt
	digest  string
}

// Pre-admission failures have no durable effect. The caller captures a receipt
// into a producer mailbox; only the owner merges it into command identity state.
func (a *Agent) rejectBeforeAdmission(cmd protocol.Command, code protocol.ErrorCode, text string) protocol.Receipt {
	digest, err := commandInputDigest(cmd)
	receipt := protocol.Receipt{CommandID: cmd.ID, SessionID: cmd.SessionID, Status: protocol.ReceiptRejected, Revision: a.revision(), Error: &protocol.CommandError{Code: code, Message: text}}
	if cmd.ID == "" || err != nil {
		return receipt
	}
	a.mu.Lock()
	if prior, ok := a.inbox.commands[cmd.ID]; ok && prior.hasReceipt && prior.digest == digest {
		a.mu.Unlock()
		return prior.receipt
	}
	for _, pending := range a.owner.rejections {
		if pending.receipt.CommandID == cmd.ID && pending.digest == digest {
			a.mu.Unlock()
			return pending.receipt
		}
	}
	select {
	case <-a.owner.done:
		a.mu.Unlock()
		return receipt
	default:
	}
	a.owner.rejections = append(a.owner.rejections, rejectedCommand{receipt, digest})
	a.mu.Unlock()
	a.ensureRun()
	select {
	case a.owner.control <- completionsReady{}:
	default:
	}
	return receipt
}
func (a *Agent) drainRejectedCommands() {
	a.mu.Lock()
	defer a.mu.Unlock()
	pending := a.owner.rejections
	a.owner.rejections = nil
	for _, row := range pending {
		id := row.receipt.CommandID
		entry, exists := a.inbox.commands[id]
		if exists && entry.digest != row.digest {
			continue
		}
		if !entry.hasReceipt {
			if a.inbox.commands == nil {
				a.inbox.commands = make(map[protocol.CommandID]seenCommand)
			}
			a.inbox.commands[id] = seenCommand{digest: row.digest, receipt: row.receipt, hasReceipt: true}
		}
	}
}

// Cancellation signals have a fixed turn identity and fire at most once per
// command ID. Conditional commands wait for owner-side revision validation.
func (a *Agent) captureCommandCancellation(cmd protocol.Command) (*uint64, context.CancelFunc) {
	if cmd.Type != protocol.CommandInterrupt && cmd.Type != protocol.CommandStop {
		return nil, nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if seq, ok := a.owner.cancellationSignals[cmd.ID]; ok {
		return &seq, nil
	}
	seq := a.sequences.turnSeq
	if a.owner.cancellationSignals == nil {
		a.owner.cancellationSignals = make(map[protocol.CommandID]uint64)
	}
	a.owner.cancellationSignals[cmd.ID] = seq
	if entry, seen := a.inbox.commands[cmd.ID]; (seen && entry.digest != "") || cmd.ExpectedRevision != 0 {
		return &seq, nil
	}
	return &seq, a.turn.turnCancel
}

func (a *Agent) applySubmitInput(cmd protocol.Command) protocol.Receipt {
	input := *cmd.Input
	if err := protocol.ValidateInputImages(input.Images); err != nil {
		return a.rejectedReceipt(cmd, protocol.ErrorInvalidCommand, err.Error())
	}
	// applySubmitInput is also used by the bounded /apply worker after it has
	// read a plan file, so it can be reached without a second Command.Normalize
	// call. Keep the protocol admission limit at this inner boundary as well;
	// otherwise that compatibility path could bypass the user-input bound.
	if len(input.Text) > protocol.MaxSubmitInputTextBytes {
		return a.rejectedReceipt(cmd, protocol.ErrorInvalidCommand,
			fmt.Sprintf("input text exceeds %d bytes", protocol.MaxSubmitInputTextBytes))
	}
	inputID := input.ID
	if inputID == "" {
		inputID = protocol.InputID(cmd.ID)
	}
	input.ID = inputID
	if input.Strategy == "" {
		input.Strategy = protocol.InputSteer
	}
	inputDigest, digestErr := submitInputDigest(input)
	if digestErr != nil {
		return a.rejectedReceipt(cmd, protocol.ErrorInvalidCommand, "encode input identity: "+digestErr.Error())
	}
	createdAt := time.Now().UTC()

	// Queue admission, durable delivery, and the corresponding history append
	// share one Agent projection barrier. Turn settlement cannot observe a
	// half-admitted input or overwrite the just-committed history cache.
	a.mu.Lock()
	if old, ok := a.inbox.inputs[inputID]; ok {
		if old.digest != inputDigest {
			a.mu.Unlock()
			return a.rejectedReceipt(cmd, protocol.ErrorInvalidCommand, "input id was already used for different text or strategy")
		}
		a.mu.Unlock()
		receipt := old.receipt
		receipt.CommandID = cmd.ID
		return receipt
	}
	turnSeq := a.sequences.turnSeq
	closing := a.lifecycle.closing || a.lifecycle.closed
	if !a.turn.busy && !a.lifecycle.settling && input.Strategy != protocol.InputMessage {
		// Initialize the new turn at admission, before any durable I/O. A
		// cancellation delivered after this lock must remain set through the
		// eventual start; runTurn deliberately does not reset it.
		a.turn.interruptFlag = false
	}
	a.mu.Unlock()
	if closing {
		return a.rejectedReceipt(cmd, protocol.ErrorClosed, "session is closed")
	}
	if err := a.persistenceFailure(); err != nil {
		return a.rejectedReceipt(cmd, protocol.ErrorInternal, fmt.Sprintf("session persistence unavailable: %v", err))
	}
	if turnSeq == 0 {
		turnSeq = 1
	}
	// Capture all referenced images at the durable-input boundary. The path is
	// only an input locator; subsequent requests use the frozen bytes/blob.
	var attachments []messages.ImageAttachment
	var captureErr error
	if input.Strategy != protocol.InputMessage {
		attachments, captureErr = a.freezeImageAttachments(input.Text)
	}
	if captureErr != nil {
		return a.rejectedReceipt(cmd, protocol.ErrorInvalidCommand, captureErr.Error())
	}
	// Clipboard locators are generated only after all user-supplied Markdown
	// paths have passed workspace checks. They are never opened as files.
	var imageBytes int
	for _, attachment := range attachments {
		imageBytes += len(attachment.Data)
	}
	for i, img := range input.Images {
		imageBytes += len(img.Data)
		if imageBytes > prompt.MaxAttachmentBytes {
			return a.rejectedReceipt(cmd, protocol.ErrorInvalidCommand, "images exceed total attachment limit")
		}
		path := fmt.Sprintf("ccdp-clipboard:%d", i+1)
		if input.Text != "" {
			input.Text += "\n"
		}
		input.Text += fmt.Sprintf("![Image %d](%s)", i+1, path)
		attachments = append(attachments, messages.ImageAttachment{Path: path, MediaType: img.MediaType, Data: append([]byte(nil), img.Data...)})
	}
	if err := a.persistInputWithDigest(string(inputID), input.Text, string(input.Strategy), fmt.Sprintf("turn-%d", turnSeq), createdAt, inputDigest, attachments...); err != nil {
		if errors.Is(err, session.ErrTooLarge) {
			// Input text is user-controlled data. A JSONL transaction which is
			// too large is a recoverable admission rejection (including escaped
			// control/HTML bytes that expand during JSON encoding), not evidence
			// that the session log is broken. Do not latch the runtime.
			return a.rejectedReceipt(cmd, protocol.ErrorInvalidCommand, "input exceeds the session transaction size limit")
		}
		a.markPersistenceFailure(err)
		return a.rejectedReceipt(cmd, protocol.ErrorInternal, fmt.Sprintf("persist input: %v", err))
	}

	a.mu.Lock()
	// A turn may settle while the durable admission is in flight. Re-read the
	// owner state after the commit so the input is either queued for that turn
	// or starts the next one, but never starts before it is durable.
	if a.lifecycle.closing || a.lifecycle.closed {
		a.mu.Unlock()
		// InputQueued is already durable, even if shutdown wins before delivery.
		r := a.receipt(cmd, protocol.ReceiptScheduled, protocol.OperationID(cmd.ID), nil)
		a.rememberSeenInput(inputID, inputDigest, r)
		return r
	}
	if a.turn.busy || a.lifecycle.settling || a.capabilities.settingsPreparing || input.Strategy == protocol.InputMessage {
		if a.inbox.inputAttachments == nil {
			a.inbox.inputAttachments = make(map[protocol.InputID]frozenInputAttachments)
		}
		a.inbox.inputAttachments[inputID] = frozenInputAttachments{Attachments: messages.CloneImageAttachments(attachments), Frozen: true}
		a.signalAgentActivityLocked()
		a.mu.Unlock()
		a.emitStatus("queued (will be delivered at a safe turn boundary)")
		r := a.receipt(cmd, protocol.ReceiptScheduled, protocol.OperationID(cmd.ID), nil)
		a.rememberSeenInput(inputID, inputDigest, r)
		a.publishState()
		return r
	}
	nextTurnID := fmt.Sprintf("turn-%d", a.sequences.turnSeq+1)
	a.mu.Unlock()
	if err := a.persistInputDelivered(string(inputID), nextTurnID); err != nil {
		a.markPersistenceFailure(err)
		r := a.receipt(cmd, protocol.ReceiptScheduled, protocol.OperationID(cmd.ID), nil)
		a.rememberSeenInput(inputID, inputDigest, r)
		return r
	}
	if err := a.persistenceHandle().ValidateProjection(); err != nil {
		a.markPersistenceFailure(err)
		r := a.receipt(cmd, protocol.ReceiptScheduled, protocol.OperationID(cmd.ID), nil)
		a.rememberSeenInput(inputID, inputDigest, r)
		return r
	}
	turnInput := newTurnInput(inputID, input.Text, input.Strategy, createdAt)
	turnInput.ImageAttachments = messages.CloneImageAttachments(attachments)
	turnInput.ImagesFrozen = true
	turnInput.historyAppended = true
	a.startTurnInput(turnInput)
	r := a.receipt(cmd, protocol.ReceiptScheduled, protocol.OperationID(cmd.ID), nil)
	a.rememberSeenInput(inputID, inputDigest, r)
	return r
}

// rememberSeenInput records the receipt and body digest for a durably admitted
// input so a resumed retry of the same input id is deduplicated.
func (a *Agent) rememberSeenInput(inputID protocol.InputID, inputDigest string, r protocol.Receipt) {
	a.mu.Lock()
	if a.inbox.inputs == nil {
		a.inbox.inputs = make(map[protocol.InputID]seenInput)
	}
	a.inbox.inputs[inputID] = seenInput{digest: inputDigest, receipt: r}
	a.mu.Unlock()
}

// ownerControl is a reliable lifecycle lane, independent of the execution
// context. Cancelling provider/tool work cannot discard finalization messages.
type ownerControl interface{ ownerControlMessage() }

// finalizeBarrier proves all earlier synchronous command handling has returned.
// Resource cleanup runs outside the loop, which remains available for results.
type finalizeBarrier struct{ ready chan struct{} }

func (finalizeBarrier) ownerControlMessage() {}

// turnCompleted transfers terminal publication and queued-input handoff to the
// owner. The sequence prevents a delayed completion from settling another turn.
type turnCompleted struct {
	sequence uint64
	saveErr  error
}

func (turnCompleted) ownerControlMessage() {}

// operationCompleted owns values returned by a command worker. Cancellation
// affects execution; it never removes this completion from the owner's inbox.
type operationCompleted struct {
	ctx          context.Context
	cancel       context.CancelFunc
	command      protocol.Command
	name, output string
	err          error
	exclusive    bool
}

type completionsReady struct{}

func (completionsReady) ownerControlMessage() {}

func (a *Agent) postOperationCompleted(result operationCompleted) {
	a.mu.Lock()
	a.owner.operations = append(a.owner.operations, result)
	a.mu.Unlock()
	a.ensureRun()
	select {
	case a.owner.control <- completionsReady{}:
	default:
	}
}

func (a *Agent) drainOperationCompletions() {
	a.mu.Lock()
	pending := a.owner.operations
	a.owner.operations = nil
	a.mu.Unlock()
	for _, result := range pending {
		a.settleOperation(result)
	}
}

// sessionClosingPrepared records resource cleanup before the child outbox.
// The worker retains the writer until the owner's acknowledgement.
type sessionClosingPrepared struct {
	outcome string
	result  chan error
}

func (sessionClosingPrepared) ownerControlMessage() {}

func (a *Agent) commitSessionClosing(outcome string) error {
	a.mu.Lock()
	pending := a.children.finalization
	a.mu.Unlock()
	var err error
	if pending != nil {
		err = a.cancelRunInputs(string(pending.request.Fact.Child.Run.ID))
	}
	if err != nil {
		outcome = "error"
	}
	return errors.Join(err, a.persistSessionClosed(outcome))
}

type historyAppendRequested struct {
	stepID   string
	messages []messages.Message
	result   chan error
}

func (historyAppendRequested) ownerControlMessage() {}

type inputClaimRequested struct {
	turnID   string
	strategy protocol.InputStrategy
	result   chan inputClaimResult
}

func (inputClaimRequested) ownerControlMessage() {}

type inputClaimResult struct {
	input     turnInput
	delivered bool
	err       error
}

func (a *Agent) commitHistoryAppend(request historyAppendRequested) error {
	return a.appendHistoryLockedForStep(request.stepID, request.messages...)
}

func (a *Agent) appendHistoryFromWorker(stepID string, msgs []messages.Message) error {
	request := historyAppendRequested{stepID: stepID, messages: messages.Clone(msgs), result: make(chan error, 1)}
	var err error

	a.ensureRun()
	select {
	case a.owner.control <- request:
	case <-a.owner.done:
		return session.ErrClosed
	}
	select {
	case err = <-request.result:
	case <-a.owner.done:
		return session.ErrClosed
	}

	return err
}

func (a *Agent) claimInputFromWorker(turnID string, strategy protocol.InputStrategy) (turnInput, bool, error) {
	a.ensureRun()
	request := inputClaimRequested{turnID: turnID, strategy: strategy, result: make(chan inputClaimResult, 1)}
	select {
	case a.owner.control <- request:
	case <-a.owner.done:
		return turnInput{}, false, session.ErrClosed
	}
	select {
	case outcome := <-request.result:
		return outcome.input, outcome.delivered, outcome.err
	case <-a.owner.done:
		return turnInput{}, false, session.ErrClosed
	}
}
