package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"ccdp/internal/messages"
	"ccdp/internal/permissions"
	"ccdp/internal/prompt"
	"ccdp/internal/protocol"
	"ccdp/internal/session"
	"ccdp/internal/supervision"
)

// sessionOwner serializes command admission and turn handoff. Its control lane
// outlives execution cancellation so shutdown can drain reliable completions.
// Agent.mu protects read views and producer mailboxes; business
// transitions and durable projection updates execute in this loop.
type sessionOwner struct {
	decisions           []*decisionRequest
	activeDecision      *decisionRequest
	commands            chan runtimeCommand
	control             chan ownerControl
	stop                chan struct{}
	started             chan struct{}
	done                chan struct{}
	once                sync.Once
	deferred            []runtimeCommand              // ordered admission while a settings candidate is prepared
	barriers            []finalizeBarrier             // released only after the candidate settles
	operations          []operationCompleted          // inbox append/take protected by Agent.mu
	childRecords        []childRecordRequest          // reliable FIFO; append/take protected by Agent.mu
	cancellationSignals map[protocol.CommandID]uint64 // producer signal identity, protected by Agent.mu
	rejections          []rejectedCommand             // producer mailbox, protected by Agent.mu
	childAccounted      map[string]bool               // durable terminal markers, owner access only
}

func newSessionOwner() *sessionOwner {
	return &sessionOwner{
		commands: make(chan runtimeCommand, 64),
		control:  make(chan ownerControl, 16),
		stop:     make(chan struct{}),
		started:  make(chan struct{}),
		done:     make(chan struct{}),
	}
}

// Run is the agent's main command loop. It is the sole consumer of commands.
// Run is idempotent: callers may start it explicitly, while the first Submit
// also starts it when needed.
func (a *Agent) Run() {
	a.owner.once.Do(func() {
		a.mu.Lock()
		a.refreshSnapshotLocked()
		a.mu.Unlock()
		close(a.owner.started)
		if a.services.supervisorOwner && a.services.supervisor != nil {
			a.services.supervisor.StartRecovery()
		}
		defer close(a.owner.done)
		controlBurst := 0
		for {
			a.installPersistenceFailureOwned()
			a.drainRejectedCommands()
			a.drainChildRecords()
			a.drainOperationCompletions()
			a.drainViews()
			for _, barrier := range a.owner.barriers {
				close(barrier.ready)
			}
			a.owner.barriers = nil
			commands := a.owner.commands
			if len(a.owner.deferred) >= cap(a.owner.commands) {
				commands = nil
			}
			select {
			case <-a.owner.stop:
				return
			default:
			}
			// Control messages bypass even a full deferred ordinary-command queue.
			if controlBurst < 8 {
				select {
				case message := <-a.owner.control:
					a.handleOwnerControl(message, false)
					controlBurst++
					continue
				default:
				}
			}
			if len(a.owner.deferred) > 0 && !a.settingsPreparationPending() {
				req := a.owner.deferred[0]
				a.owner.deferred[0] = runtimeCommand{}
				a.owner.deferred = a.owner.deferred[1:]
				a.dispatchOwned(req)
				controlBurst = 0
				continue
			}
			select {
			case <-a.owner.stop:
				return
			case message := <-a.owner.control:
				a.handleOwnerControl(message, false)
				controlBurst++
			case req := <-commands:
				a.drainOperationCompletions()
				a.dispatchOwned(req)
				controlBurst = 0
			}
		}
	})
}

func (a *Agent) dispatchOwned(req runtimeCommand) {
	if settingsMutationCommand(req.command.Type) && a.settingsPreparationPending() {
		a.owner.deferred = append(a.owner.deferred, req)
		return
	}
	var receipt protocol.Receipt
	if a.lifecycle.rootCtx.Err() != nil {
		receipt = a.rejectedReceipt(req.command, protocol.ErrorClosed, "session is closed")
	} else {
		receipt = a.dispatchCommandForTurn(req.command, true, req.cancellationTurn)
	}
	a.refreshSnapshotOwned()
	a.drainViews()
	select {
	case req.result <- receipt:
	default:
	}
}

func (a *Agent) handleOwnerControl(message ownerControl, preparing bool) {
	defer a.refreshSnapshotOwned()
	switch message := message.(type) {
	case controlCommand:
		a.drainRejectedCommands()
		a.dispatchOwned(message.request)
	case quiescenceRequested:
		scope, err := a.beginSandboxQuiescence(message.ctx, message.closeMCP)
		replyOwned(a, message.result, quiescenceResult{scope, err})
	case quiescenceAborted:
		a.abortQuiescenceOwned(message.revision)
		close(message.done)
	case auxiliaryFactPrepared:
		replyOwned(a, message.result, a.commitAuxiliaryOwned(message))
	case turnStartRequested:
		replyOwned(a, message.result, a.persistTurnStarted(message.turnID, message.stepID, message.inputID))
	case closeStarted:
		a.beginCloseOwned()
		a.refreshSnapshotOwned()
		close(message.done)
	case writerCloseRequested:
		replyOwned(a, message.result, a.closePersistence())
	case closeFinished:
		a.finishCloseOwned(message.err)
		close(message.done)
	case compactionFailed:
		a.rememberCompactFailureOwned(message)
		close(message.done)
	case runInputsCancelled:
		replyOwned(a, message.result, a.cancelRunInputs(message.runID))
	case sessionCapabilitiesRequested:
		policy, version, err := a.addSessionCapabilitiesOwned(message.version, message.capabilities)
		replyOwned(a, message.result, sessionCapabilitiesResult{policy: policy, version: version, err: err})
	case guardianSlotRequested:
		replyOwned(a, message.result, a.takeGuardianSlotOwned())
	case toolsDiscoveredPrepared:
		replyOwned(a, message.result, a.installDiscoveredTools(message))
	case tasksPrepared:
		replyOwned(a, message.result, a.commitTasks(message))
	case historyReplacementPrepared:
		replyOwned(a, message.result, a.installHistoryReplacement(message))
	case hookStartedRequested:
		replyOwned(a, message.result, a.commitHookStart(message.invocation))
	case hookFinishedPrepared:
		replyOwned(a, message.result, a.commitHookResult(message))
	case turnOutcomePrepared:
		replyOwned(a, message.result, a.settleTurnOutcome(message))
	case turnCleanupRequested:
		replyOwned(a, message.result, a.prepareTurnCleanup())
	case turnPhaseChanged:
		a.setPhaseOwned(message.phase)
		a.refreshSnapshotOwned()
		close(message.done)
	case fallbackRequested:
		replyOwned(a, message.result, a.selectFallback())
	case turnNoteRecorded:
		a.recordTurnNote(message)
		a.refreshSnapshotOwned()
		close(message.done)
	case goalTransitionRequested:
		replyOwned(a, message.result, a.applyGoalTransition(message))
	case goalAttemptCompleted:
		replyOwned(a, message.result, a.accountGoalFinishedOwned(message.manifest, message.attempt, true))
	case sharedAttemptCompleted:
		replyOwned(a, message.result, a.accountSharedAttempt(message.attempt))
	case mailboxAdmission:
		replyOwned(a, message.result, a.applySubmitInput(message.command))
	case stepRequested:
		step, err := a.captureStepOwned()
		replyOwned(a, message.result, stepResult{step: step, err: err})
	case stepReleased:
		a.clearStepContext(message.turn, message.step)
		a.refreshSnapshotOwned()
		close(message.done)
	case toolStartRequested:
		replyOwned(a, message.result, a.acceptToolStart(message))
	case processFactRequested:
		replyOwned(a, message.result, a.commitProcessFact(message))
	case processProjectionRequested:
		replyOwned(a, message.result, a.projectPendingProcessesOwned())
	case toolCompleted:
		replyOwned(a, message.result, a.commitToolResult(message))
	case toolProjectionRequested:
		replyOwned(a, message.result, a.projectToolsOwned(message))
	case requestPrepared:
		replyOwned(a, message.result, a.commitPreparedRequest(message))
	case historyAppendRequested:
		replyOwned(a, message.result, a.commitHistoryAppend(message))
	case inputClaimRequested:
		input, delivered, err := a.claimPendingInput(message.turnID, message.strategy, true)
		replyOwned(a, message.result, inputClaimResult{input: input, delivered: delivered, err: err})
	case *decisionRequest:
		a.enqueueDecision(message)
	case decisionCancelled:
		a.cancelDecision(message.request)
	case requestCompleted:
		settlement, err := a.settleRequestCompleted(message)
		replyOwned(a, message.result, requestSettlementResult{settlement: settlement, err: err})
	case viewsReady:
		a.drainViews()
	case streamsReady:
		a.mu.Lock()
		if a.views.streamTimerGeneration == message.generation {
			a.flushStreamsLocked()
		}
		a.mu.Unlock()
		a.drainViews()
	case watchRequested:
		a.registerWatch(message)
	case watchRemoved:
		a.viewHubOwned().Remove(message.id)
		a.refreshSnapshotOwned()
		close(message.done)
	case viewsClosed:
		a.mu.Lock()
		a.flushStreamsLocked()
		a.mu.Unlock()
		a.drainViews()
		a.viewHubOwned().Close()
		a.refreshSnapshotOwned()
		close(message.done)
	case settingsCandidateInstall:
		replyOwned(a, message.result, a.installSettingsCandidate(message))
	case sessionClosingPrepared:
		replyOwned(a, message.result, a.commitSessionClosing(message.outcome))
	case childOutboxPrepared:
		replyOwned(a, message.result, a.commitChildOutbox(message))
	case completionsReady:
		a.drainChildRecords()
		a.drainOperationCompletions()
	case turnCompleted:
		a.completeTurn(message)
	case finalizeBarrier:
		a.drainChildRecords()
		a.drainOperationCompletions()
		if preparing {
			a.owner.barriers = append(a.owner.barriers, message)
		} else {
			close(message.ready)
		}
	}
}

type closeStarted struct{ done chan struct{} }

func (closeStarted) ownerControlMessage() {}

type writerCloseRequested struct{ result chan error }

func (writerCloseRequested) ownerControlMessage() {}

type closeFinished struct {
	err  error
	done chan struct{}
}

func (closeFinished) ownerControlMessage() {}

func (a *Agent) beginCloseOwned() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.lifecycle.closing = true
	if a.children.finalization != nil && !a.turn.busy {
		a.lifecycle.phase = protocol.PhaseFinalizing
	} else {
		a.lifecycle.phase = protocol.PhaseStopping
	}
	a.turn.interruptFlag = true
	if a.turn.turnCancel != nil {
		a.turn.turnCancel()
	}
}

func (a *Agent) finishCloseOwned(err error) {
	a.mu.Lock()
	a.lifecycle.closeErr = err
	a.lifecycle.closed = true
	a.lifecycle.phase = protocol.PhaseClosed
	a.mu.Unlock()
	a.publishState()
	a.drainViews()
}

type quiescenceRequested struct {
	ctx      context.Context
	closeMCP bool
	result   chan quiescenceResult
}
type quiescenceResult struct {
	scope *sandboxQuiescence
	err   error
}

func (quiescenceRequested) ownerControlMessage() {}

type quiescenceAborted struct {
	revision uint64
	done     chan struct{}
}

func (quiescenceAborted) ownerControlMessage() {}

func (a *Agent) requestQuiescence(ctx context.Context, closeMCP bool) (*sandboxQuiescence, error) {
	r := quiescenceRequested{ctx: ctx, closeMCP: closeMCP, result: make(chan quiescenceResult, 1)}
	a.ensureRun()
	select {
	case a.owner.control <- r:
	case <-a.owner.done:
		return nil, session.ErrClosed
	}
	select {
	case out := <-r.result:
		return out.scope, out.err
	case <-a.owner.done:
		return nil, session.ErrClosed
	}
}
func (a *Agent) abortQuiescence(revision uint64) {
	r := quiescenceAborted{revision, make(chan struct{})}
	select {
	case a.owner.control <- r:
	case <-a.owner.done:
		return
	}
	select {
	case <-r.done:
	case <-a.owner.done:
	}
}
func (a *Agent) abortQuiescenceOwned(revision uint64) {
	a.mu.Lock()
	uncertain := a.services.sandbox != nil && a.services.sandbox.ExternalExecutionPossible()
	resume := !uncertain && a.capabilities.capabilityRevision == revision
	if resume {
		a.capabilities.capabilityRevision++
		a.capabilities.revocationRevision++
	}
	a.mu.Unlock()
	if resume {
		_ = a.resumeSandboxAdmission()
	}
}

// Persistence failure is a one-way concurrent signal, like context cancellation.
// Producers latch it and cancel execution immediately; only the owner installs
// the corresponding business state before acknowledging or publishing a view.
func (a *Agent) installPersistenceFailureOwned() {
	fault := a.persistenceFault.Load()
	if fault == nil {
		return
	}
	a.mu.Lock()
	if a.services.persistenceErr == nil {
		a.services.persistenceErr = *fault
	}
	if a.turn.busy {
		a.turn.interruptFlag = true
	}
	a.mu.Unlock()
}

// Prepared bookkeeping facts never grant model/tool execution. These distinct
// domain events may be prepared by workspace workers; their commit remains on
// the session owner, including after cancellation while workers are joining.
type auxiliaryFactPrepared struct {
	transactionID string
	fact          session.Event
	result        chan auxiliaryCommitResult
}
type auxiliaryCommitResult struct {
	commit session.CommitResult
	err    error
}

func (auxiliaryFactPrepared) ownerControlMessage() {}

func (a *Agent) commitAuxiliaryOwned(r auxiliaryFactPrepared) auxiliaryCommitResult {
	p := a.persistenceHandle()
	if p == nil {
		return auxiliaryCommitResult{err: session.ErrClosed}
	}
	result, err := p.CommitEvents(r.transactionID, r.fact)
	return auxiliaryCommitResult{result, err}
}
func (a *Agent) commitAuxiliary(transactionID string, fact session.Event) (session.CommitResult, error) {
	switch fact.(type) {
	case session.RecoveryPointRecorded, session.FileMutationRecorded, session.RestoreRecorded, session.ReviewRecorded, session.DeliveryRecorded:
	default:
		return session.CommitResult{}, fmt.Errorf("unsupported workspace settlement %T", fact)
	}
	// Event codec freezes slices/maps before crossing the owner boundary.
	frozen, err := session.CloneEvent(fact)
	if err != nil {
		return session.CommitResult{}, err
	}
	r := auxiliaryFactPrepared{transactionID: transactionID, fact: frozen, result: make(chan auxiliaryCommitResult, 1)}

	a.ensureRun()
	select {
	case a.owner.control <- r:
	case <-a.owner.done:
		return session.CommitResult{}, session.ErrClosed
	}
	select {
	case out := <-r.result:
		return out.commit, out.err
	case <-a.owner.done:
		return session.CommitResult{}, session.ErrClosed
	}
}

type turnStartRequested struct {
	turnID, stepID, inputID string
	result                  chan error
}

func (turnStartRequested) ownerControlMessage() {}
func (a *Agent) startTurnJournal(turnID, stepID, inputID string) error {
	r := turnStartRequested{turnID, stepID, inputID, make(chan error, 1)}
	select {
	case a.owner.control <- r:
	case <-a.owner.done:
		return session.ErrClosed
	}
	select {
	case err := <-r.result:
		return err
	case <-a.owner.done:
		return session.ErrClosed
	}
}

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

type decisionKind uint8

const (
	decisionTool decisionKind = iota
	decisionQuestion
)

// A decision owns one immutable request and one buffered response. The session
// loop owns the queue and visible modal; workers never hold a lock while waiting
// for a person. Cancellation removes even a request still waiting in the queue.
type decisionRequest struct {
	kind         decisionKind
	ctx          context.Context
	call         messages.ToolCall
	reason       string
	capabilities []protocol.CapabilityRequest
	accessKey    string
	question     *protocol.QuestionRequest
	result       chan decisionResult
}

func (*decisionRequest) ownerControlMessage() {}

type decisionResult struct {
	approval approvalAnswer
	answer   protocol.AnswerQuestion
	err      error
}
type decisionCancelled struct{ request *decisionRequest }

func (decisionCancelled) ownerControlMessage() {}

func (a *Agent) decisionContext() context.Context {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.turn.turnCtx != nil {
		return a.turn.turnCtx
	}
	return a.lifecycle.rootCtx
}

func (a *Agent) awaitDecision(request *decisionRequest) decisionResult {
	if request.ctx == nil {
		request.ctx = context.Background()
	}
	request.result = make(chan decisionResult, 1)
	a.ensureRun()
	select {
	case a.owner.control <- request:
	case <-request.ctx.Done():
		return decisionResult{err: request.ctx.Err()}
	case <-a.owner.done:
		return decisionResult{err: session.ErrClosed}
	}
	select {
	case result := <-request.result:
		return result
	case <-a.owner.done:
		return decisionResult{err: session.ErrClosed}
	case <-request.ctx.Done():
		// Cancellation cannot abandon a published approval or its durable outcome.
		select {
		case a.owner.control <- decisionCancelled{request}:
		case <-a.owner.done:
			return decisionResult{err: session.ErrClosed}
		}
		select {
		case result := <-request.result:
			return result
		case <-a.owner.done:
			return decisionResult{err: session.ErrClosed}
		}
	}
}

func (a *Agent) enqueueDecision(request *decisionRequest) {
	if len(a.owner.decisions) >= 128 {
		request.result <- decisionResult{err: errors.New("too many pending interactive requests")}
		return
	}
	a.owner.decisions = append(a.owner.decisions, request)
	a.activateDecision()
}

func (a *Agent) activateDecision() {
	for a.owner.activeDecision == nil && len(a.owner.decisions) > 0 {
		request := a.owner.decisions[0]
		a.owner.decisions[0] = nil
		a.owner.decisions = a.owner.decisions[1:]
		if err := request.ctx.Err(); err != nil {
			request.result <- decisionResult{err: err}
			continue
		}
		if a.persistenceFailure() != nil {
			request.result <- decisionResult{err: a.persistenceFailure()}
			continue
		}
		switch request.kind {
		case decisionTool:
			if request.accessKey != "" {
				a.mu.Lock()
				answer, cached := a.decisions.resourceDecisions[request.accessKey]
				a.mu.Unlock()
				if cached {
					request.result <- decisionResult{approval: answer}
					continue
				}
			}
			key := permissions.SessionKey(request.call.Name, request.call.Arguments)
			a.mu.Lock()
			approved, cached := a.decisions.approvalCache[key]
			a.mu.Unlock()
			if cached && len(request.capabilities) == 0 {
				request.result <- decisionResult{approval: approvalAnswer{approve: approved}}
				continue
			}
			fact := toolApprovalRequest(a, request.call, request.reason, request.capabilities)
			if err := a.persistApprovalRequested(fact); err != nil {
				request.result <- decisionResult{err: err}
				continue
			}
			reason := request.reason
			if len(request.capabilities) > 0 {
				reason = strings.TrimSpace(reason + "\n" + formatCapabilityRequests(request.capabilities))
			}
			args, _ := json.Marshal(request.call.Arguments)
			pending := &protocol.ApprovalView{ID: request.call.ID, CallID: protocol.CallID(request.call.ID), Tool: request.call.Name, Args: args, Reason: reason, Capabilities: append([]protocol.CapabilityRequest(nil), request.capabilities...), PolicyRev: fact.PolicyRevision}
			a.mu.Lock()
			a.decisions.pendingApproval = pending
			a.decisions.approvalJournalID = fact.ApprovalID
			a.decisions.approvalResp = make(chan approvalAnswer, 1)
			a.decisions.approvalResolving = false
			a.mu.Unlock()
			a.owner.activeDecision = request
			a.publishState()
			a.emit(protocol.EventView{Kind: protocol.EventApprovalRequest, Approval: pending})
		case decisionQuestion:
			a.mu.Lock()
			a.decisions.pendingQuestion = request.question
			a.decisions.questionResp = make(chan protocol.AnswerQuestion, 1)
			a.mu.Unlock()
			a.owner.activeDecision = request
			a.publishState()
			a.emit(protocol.EventView{Kind: protocol.EventQuestionRequest, Question: request.question})
		}
	}
}

// Called after the command's durable resolution, before another modal is made
// visible. A queued identical tool call sees the cache from this resolution.
func (a *Agent) finishPendingDecision(kind decisionKind, result decisionResult) {
	request := a.owner.activeDecision
	if request == nil || request.kind != kind {
		return
	}
	a.mu.Lock()
	switch kind {
	case decisionTool:
		if result.err == nil && request.accessKey != "" && (!result.approval.approve || result.approval.capabilityScope == protocol.CapabilityScopeSession) {
			a.cacheResourceDecisionLocked(request.accessKey, result.approval)
		}
		if result.err == nil && len(request.capabilities) == 0 {
			if a.decisions.approvalCache == nil {
				a.decisions.approvalCache = make(map[string]bool)
			}
			a.decisions.approvalCache[permissions.SessionKey(request.call.Name, request.call.Arguments)] = result.approval.approve
		}
		a.decisions.pendingApproval, a.decisions.approvalResp, a.decisions.approvalResolving = nil, nil, false
		a.decisions.approvalJournalID = ""
	case decisionQuestion:
		a.decisions.pendingQuestion, a.decisions.questionResp = nil, nil
	}
	a.mu.Unlock()
	a.owner.activeDecision = nil
	a.publishState()
	a.refreshSnapshotOwned()
	request.result <- result
	a.activateDecision()
}

func (a *Agent) cacheResourceDecisionLocked(key string, answer approvalAnswer) {
	if len(a.decisions.resourceDecisions) >= 128 {
		for old := range a.decisions.resourceDecisions {
			delete(a.decisions.resourceDecisions, old)
			break
		}
	}
	if a.decisions.resourceDecisions == nil {
		a.decisions.resourceDecisions = map[string]approvalAnswer{}
	}
	a.decisions.resourceDecisions[key] = answer
}

func (a *Agent) cancelDecision(request *decisionRequest) {
	if a.owner.activeDecision != request {
		for i, queued := range a.owner.decisions {
			if queued == request {
				copy(a.owner.decisions[i:], a.owner.decisions[i+1:])
				a.owner.decisions[len(a.owner.decisions)-1] = nil
				a.owner.decisions = a.owner.decisions[:len(a.owner.decisions)-1]
				request.result <- decisionResult{err: request.ctx.Err()}
				return
			}
		}
		return // An answer already won; its buffered result remains authoritative.
	}
	result := decisionResult{err: request.ctx.Err()}
	switch request.kind {
	case decisionTool:
		a.mu.Lock()
		id := a.decisions.approvalJournalID
		a.mu.Unlock()
		if err := a.persistApprovalResolved(session.ApprovalResolution{ApprovalID: id, Decision: "cancel", Reason: "interrupted", ResolvedBy: "runtime"}); err != nil {
			result.err = err
		}
		a.emitStatus("approval skipped (interrupted)")
	}
	a.finishPendingDecision(request.kind, result)
}

type goalTransition uint8

const (
	goalApplyPending goalTransition = iota
	goalRecordResponse
	goalAdmitAttempt
	goalCreate
	goalUpdate
	goalPause
	goalCancelWork
)

type goalTransitionRequested struct {
	transition       goalTransition
	id, text, status string
	toolCalls        int
	budget           *int64
	result           chan goalTransitionResult
}

func (goalTransitionRequested) ownerControlMessage() {}

type goalTransitionResult struct {
	goal     *protocol.Goal
	admitted bool
	err      error
}

func (a *Agent) requestGoalTransition(request goalTransitionRequested) goalTransitionResult {
	request.result = make(chan goalTransitionResult, 1)
	a.ensureRun()
	select {
	case a.owner.control <- request:
	case <-a.owner.done:
		return goalTransitionResult{err: session.ErrClosed}
	}
	select {
	case result := <-request.result:
		return result
	case <-a.owner.done:
		return goalTransitionResult{err: session.ErrClosed}
	}
}
func (a *Agent) applyGoalTransition(request goalTransitionRequested) (result goalTransitionResult) {
	switch request.transition {
	case goalApplyPending:
		result.err = a.applyPendingGoalEditOwned()
	case goalRecordResponse:
		a.recordGoalResponseOwned(request.text, request.toolCalls)
	case goalAdmitAttempt:
		result.admitted = a.admitGoalAttemptOwned(request.id)
	case goalCreate:
		result.goal, result.err = (goalToolControl{agent: a}).createGoalOwned(request.text, request.budget)
	case goalUpdate:
		result.goal, result.err = (goalToolControl{agent: a, goalID: request.id}).updateGoalOwned(request.status, request.text)
	case goalPause:
		a.pauseGoal(request.text)
	case goalCancelWork:
		a.cancelWork(request.text)
	}
	return result
}
func (a *Agent) applyPendingGoalEdit() error {
	return a.requestGoalTransition(goalTransitionRequested{transition: goalApplyPending}).err
}
func (a *Agent) recordGoalResponse(text string, toolCalls int) {
	a.requestGoalTransition(goalTransitionRequested{transition: goalRecordResponse, text: text, toolCalls: toolCalls})
}
func (a *Agent) admitGoalAttempt(id string) bool {
	return a.requestGoalTransition(goalTransitionRequested{transition: goalAdmitAttempt, id: id}).admitted
}
func (a *Agent) pauseGoalFromWorker(reason string) {
	a.requestGoalTransition(goalTransitionRequested{transition: goalPause, text: reason})
}
func (a *Agent) cancelWorkFromWorker(reason string) {
	a.requestGoalTransition(goalTransitionRequested{transition: goalCancelWork, text: reason})
}
func (c goalToolControl) CreateGoal(objective string, budget *int64) (*protocol.Goal, error) {
	if budget != nil {
		value := *budget
		budget = &value
	}
	result := c.agent.requestGoalTransition(goalTransitionRequested{transition: goalCreate, text: objective, budget: budget})
	return result.goal, result.err
}
func (c goalToolControl) UpdateGoal(status, reason string) (*protocol.Goal, error) {
	result := c.agent.requestGoalTransition(goalTransitionRequested{transition: goalUpdate, id: c.goalID, status: status, text: reason})
	return result.goal, result.err
}

type goalAttemptCompleted struct {
	manifest session.RequestManifest
	attempt  session.Attempt
	result   chan error
}

func (goalAttemptCompleted) ownerControlMessage() {}
func (a *Agent) settleGoalAttempt(manifest session.RequestManifest, attempt session.Attempt) error {
	request := goalAttemptCompleted{manifest: manifest, attempt: attempt, result: make(chan error, 1)}

	a.ensureRun()
	select {
	case a.owner.control <- request:
	case <-a.owner.done:
		return session.ErrClosed
	}
	select {
	case err := <-request.result:
		return err
	case <-a.owner.done:
		return session.ErrClosed
	}
}

type sharedAttemptCompleted struct {
	attempt session.Attempt
	result  chan error
}

func (sharedAttemptCompleted) ownerControlMessage() {}
func (a *Agent) settleSharedAttempt(attempt session.Attempt) error {
	a.ensureRun()
	request := sharedAttemptCompleted{attempt: attempt, result: make(chan error, 1)}
	select {
	case a.owner.control <- request:
	case <-a.owner.done:
		return session.ErrClosed
	}
	select {
	case err := <-request.result:
		return err
	case <-a.owner.done:
		return session.ErrClosed
	}
}

type childRecordRequest struct {
	record supervision.RunRecord
	result chan error
}

// Enqueue is nonblocking with respect to the owner and its journal. Sources
// serialize their captures under the run lock; the owner drains this FIFO even
// after execution cancellation, before its shutdown barriers are released.
func (a *Agent) enqueueChildRecord(record supervision.RunRecord) <-chan error {
	result := make(chan error, 1)
	frozen, err := record.Freeze()
	if err != nil {
		result <- err
		return result
	}

	a.ensureRun()
	a.mu.Lock()
	select {
	case <-a.owner.done:
		a.mu.Unlock()
		result <- session.ErrClosed
		return result
	default:
	}
	a.owner.childRecords = append(a.owner.childRecords, childRecordRequest{record: frozen, result: result})
	select {
	case a.owner.control <- completionsReady{}:
	default:
	}
	a.mu.Unlock()
	return result
}

func (a *Agent) drainChildRecords() {
	a.mu.Lock()
	pending := a.owner.childRecords
	a.owner.childRecords = nil
	a.mu.Unlock()
	for _, request := range pending {
		err := a.commitChildRecord(request.record)
		request.result <- err
	}
}

func (a *Agent) waitChildRecord(reply <-chan error) error {
	select {
	case err := <-reply:
		return err
	case <-a.owner.done:
		select {
		case err := <-reply:
			return err
		default:
			return session.ErrClosed
		}
	}
}

func (a *Agent) commitChildRecord(record supervision.RunRecord) error {
	p := a.persistenceHandle()
	if p == nil {
		return errors.New("child: parent persistence unavailable")
	}
	accounted := a.owner.childAccounted
	if accounted == nil {
		records, err := p.Read(session.Beginning)
		if err != nil {
			return err
		}
		accounted = make(map[string]bool)
		for _, row := range records {
			if fact, ok := row.Event.(*session.ChildRunRecorded); ok && fact.UsageAccounted {
				accounted[string(fact.Child.Run.ID)] = true
			}
		}
		a.owner.childAccounted = accounted
	}
	key := string(record.Fact.Child.Run.ID)
	if record.Terminal && accounted[key] {
		return nil
	}
	if record.Terminal || accounted[key] {
		record.Fact.UsageAccounted = true
	}
	_, err := p.CommitEvents(record.TransactionID, record.Fact)
	if err == nil && record.Fact.UsageAccounted {
		accounted[key] = true
	}
	return err
}
