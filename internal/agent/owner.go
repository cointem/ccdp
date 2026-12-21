package agent

import (
	"context"
	"fmt"
	"sync"

	"ccdp/internal/protocol"
	"ccdp/internal/session"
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
		a.lifecycle.runStartedFlag = true
		a.refreshSnapshotLocked()
		a.mu.Unlock()
		close(a.owner.started)
		if a.services.supervisorOwner && a.services.supervisor != nil {
			a.services.supervisor.startRecovery()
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
		scope, err := a.beginSandboxQuiescence(message.ctx, message.closeMCP, message.allowPending)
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
		if a.publications.streamTimerGeneration == message.generation {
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
	if a.finalization != nil && !a.turn.busy {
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
	ctx          context.Context
	closeMCP     bool
	allowPending bool
	result       chan quiescenceResult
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

func (a *Agent) requestQuiescence(ctx context.Context, closeMCP bool, allowPending ...bool) (*sandboxQuiescence, error) {
	allow := len(allowPending) > 0 && allowPending[0]

	r := quiescenceRequested{ctx: ctx, closeMCP: closeMCP, allowPending: allow, result: make(chan quiescenceResult, 1)}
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
