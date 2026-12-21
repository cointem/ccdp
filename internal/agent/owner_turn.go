package agent

import (
	"context"
	"errors"
	"fmt"
	"time"

	"ccdp/internal/messages"
	"ccdp/internal/protocol"
	"ccdp/internal/session"
)

func (a *Agent) isBusy() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.turn.busy || a.lifecycle.settling
}

func (a *Agent) setPhase(phase protocol.RuntimePhase) {
	a.ensureRun()
	request := turnPhaseChanged{phase: phase, done: make(chan struct{})}
	select {
	case a.owner.control <- request:
	case <-a.owner.done:
		return
	}
	select {
	case <-request.done:
	case <-a.owner.done:
	}
}

func (a *Agent) setPhaseOwned(phase protocol.RuntimePhase) {
	a.mu.Lock()
	if !a.lifecycle.closed {
		a.lifecycle.phase = phase
	}
	a.mu.Unlock()
	a.publishState()
}

func (a *Agent) stopTurn() {
	a.cancelWork("stopped by user")
	a.mu.Lock()
	a.lifecycle.phase = protocol.PhaseStopping
	a.mu.Unlock()
	a.emitStatus("stop requested")
	a.publishState()
}

type stepRequested struct{ result chan stepResult }

func (stepRequested) ownerControlMessage() {}

type stepResult struct {
	step stepRuntime
	err  error
}
type stepReleased struct {
	turn, step uint64
	done       chan struct{}
}

func (stepReleased) ownerControlMessage() {}

func (a *Agent) requestStepRuntime() (stepRuntime, error) {
	a.ensureRun()
	request := stepRequested{result: make(chan stepResult, 1)}
	select {
	case a.owner.control <- request:
	case <-a.owner.done:
		return stepRuntime{}, session.ErrClosed
	}
	// The caller always receives an admitted lease, including on cancellation,
	// and releases it through its normal step cleanup. No abandoned lease reply.
	select {
	case result := <-request.result:
		return result.step, result.err
	case <-a.owner.done:
		// A completed owner may already have transferred a lease to this
		// buffered reply. The receiver still owns releasing that lease.
		select {
		case result := <-request.result:
			return result.step, result.err
		default:
			return stepRuntime{}, session.ErrClosed
		}
	}
}

func (a *Agent) clearStepContext(turn, step uint64) {
	a.mu.Lock()
	if a.children.childStep != nil && a.children.childStep.turn == turn && a.children.childStep.step == step {
		a.children.childStep = nil
	}
	a.mu.Unlock()
}

type turnOutcomePrepared struct {
	sequence uint64
	err      error
	duration time.Duration
	result   chan error
}

func (turnOutcomePrepared) ownerControlMessage() {}

type turnCleanupRequested struct{ result chan turnCleanupResult }

func (turnCleanupRequested) ownerControlMessage() {}

type turnCleanupResult struct {
	sequence uint64
	err      error
}

type turnPhaseChanged struct {
	phase protocol.RuntimePhase
	done  chan struct{}
}

func (turnPhaseChanged) ownerControlMessage() {}

type fallbackRequested struct{ result chan string }

func (fallbackRequested) ownerControlMessage() {}

type turnNoteRecorded struct {
	interrupted bool
	done        chan struct{}
}

func (turnNoteRecorded) ownerControlMessage() {}

func (a *Agent) finishTurnOutcome(sequence uint64, turnErr error, duration time.Duration) error {
	request := turnOutcomePrepared{sequence: sequence, err: turnErr, duration: duration, result: make(chan error, 1)}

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
func (a *Agent) settleTurnOutcome(request turnOutcomePrepared) error {
	a.mu.Lock()
	if request.sequence != a.sequences.turnSeq {
		a.mu.Unlock()
		return fmt.Errorf("turn completion identity changed")
	}
	turnID := protocol.TurnID(fmt.Sprint(request.sequence))
	if a.lifecycle.lastTurn == nil {
		a.lifecycle.lastTurn = &protocol.TurnOutcome{TurnID: turnID, Status: protocol.TurnRunning}
	}
	if request.err != nil {
		a.lifecycle.lastTurn.Status, a.lifecycle.lastTurn.Error = protocol.TurnFailed, request.err.Error()
		var stop *turnStopError
		if errors.As(request.err, &stop) {
			a.lifecycle.lastTurn.Status = stop.status
		}
	}
	a.settleTurnLocked(turnID, nil)
	result := *a.lifecycle.lastTurn
	a.mu.Unlock()
	if result.Status != protocol.TurnSucceeded && a.services.supervisor != nil {
		a.services.supervisor.cancelDelegated(a)
	}
	outcome := "success"
	switch result.Status {
	case protocol.TurnFailed:
		outcome = "error"
	case protocol.TurnCancelled:
		outcome = "cancelled"
	case protocol.TurnLimited, protocol.TurnBlocked:
		outcome = string(result.Status)
	}
	return a.persistTurnFinished(fmt.Sprintf("turn-%d", request.sequence), outcome, result.Error, request.duration)
}

func (a *Agent) prepareTurnCleanup() turnCleanupResult {
	a.mu.Lock()
	if a.turn.turnCancel != nil {
		a.turn.turnCancel()
	}
	a.turn.turnCancel, a.turn.turnCtx = nil, nil
	sequence := a.sequences.turnSeq
	if a.children.childStep != nil && a.children.childStep.turn == sequence {
		a.children.childStep = nil
	}
	a.mu.Unlock()
	a.finishGoalTurnOwned()
	return turnCleanupResult{sequence: sequence}
}

func (a *Agent) selectFallback() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	fallback := a.modelsState.fallbackBinding
	if a.modelsState.usedFallback || fallback.client == nil {
		return ""
	}
	a.modelsState.usedFallback = true
	a.services.client, a.modelsState.activeModel = fallback.client, fallback.model
	fallback.version = a.modelsState.activeBinding.version + 1
	a.modelsState.activeBinding = fallback
	return fallback.model
}
func (a *Agent) requestFallback() string {
	request := fallbackRequested{result: make(chan string, 1)}
	a.ensureRun()
	select {
	case a.owner.control <- request:
	case <-a.owner.done:
		return ""
	}
	select {
	case model := <-request.result:
		return model
	case <-a.owner.done:
		return ""
	}
}

func (a *Agent) recordTurnNote(request turnNoteRecorded) {
	a.mu.Lock()
	if request.interrupted {
		a.turnMemory.interruptNote = true
	}
	a.mu.Unlock()
}
func (a *Agent) postTurnNote(request turnNoteRecorded) {
	request.done = make(chan struct{})
	a.ensureRun()
	select {
	case a.owner.control <- request:
	case <-a.owner.done:
		return
	}
	select {
	case <-request.done:
	case <-a.owner.done:
	}
}

// Artifact preparation runs outside the state loop. Admission receives the
// frozen manifest only after its blob has been written and verified.
type requestPrepared struct {
	ctx      context.Context
	manifest session.RequestManifest
	result   chan error
}

func (requestPrepared) ownerControlMessage() {}

func (a *Agent) admitPreparedRequest(ctx context.Context, manifest session.RequestManifest) error {
	request := requestPrepared{ctx: ctx, manifest: manifest, result: make(chan error, 1)}

	a.ensureRun()
	select {
	case a.owner.control <- request:
	case <-ctx.Done():
		return ctx.Err()
	case <-a.owner.done:
		return session.ErrClosed
	}
	// Once queued, consume the admission result even if the execution context
	// expires. An accepted RequestPrepared must not be mistaken for no admission.
	select {
	case err := <-request.result:
		return err
	case <-a.owner.done:
		return session.ErrClosed
	}
}

func (a *Agent) commitPreparedRequest(request requestPrepared) error {
	if err := request.ctx.Err(); err != nil {
		return err
	}
	if err := a.persistenceFailure(); err != nil {
		return err
	}
	a.mu.Lock()
	closing := a.lifecycle.closing || a.lifecycle.closed
	a.mu.Unlock()
	if closing {
		return context.Canceled
	}
	p := a.persistenceHandle()
	if p == nil {
		return session.ErrClosed
	}
	if _, err := p.Commit(session.Batch{TransactionID: "request-prepared-" + request.manifest.RequestID, Events: []session.Event{session.RequestPrepared{Manifest: request.manifest}}}); err != nil {
		return fmt.Errorf("agent: persist RequestPrepared: %w", err)
	}
	return nil
}

type historyReplacementPrepared struct {
	ctx     context.Context
	history []messages.Message
	source  string
	turnID  string
	compact bool
	result  chan error
}

func (historyReplacementPrepared) ownerControlMessage() {}

func historySource(history []messages.Message) string {
	return messages.StableID("history-source", history)
}

func (a *Agent) replaceHistoryFromWorker(request historyReplacementPrepared) error {
	request.history = messages.Clone(request.history)

	request.result = make(chan error, 1)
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
func (a *Agent) installHistoryReplacement(request historyReplacementPrepared) error {
	if request.ctx != nil {
		if err := request.ctx.Err(); err != nil {
			return err
		}
	}
	a.mu.Lock()
	stale := request.source != "" && historySource(a.historyLocked()) != request.source
	turnID := request.turnID
	if turnID == "" {
		turnID = fmt.Sprintf("turn-%d", a.sequences.turnSeq)
	}
	a.mu.Unlock()
	if stale {
		return errors.New("conversation changed while compaction was being prepared")
	}
	p := a.persistenceHandle()
	if p == nil {
		return a.toolJournalFailure(session.ErrClosed)
	}
	if err := p.PersistHistoryMessages(request.history, turnID); err != nil {
		return a.toolJournalFailure(err)
	}
	a.mu.Lock()
	a.conversation.recoveryHistory = nil
	a.turnMemory.tokenBaseline.promptTokens, a.turnMemory.tokenBaseline.historyLen = 0, 0
	if request.compact {
		a.lifecycle.compactFailure = nil
	}
	a.mu.Unlock()
	return nil
}

// A failed automatic summary suppresses only the exact state it tried. The
// worker reports the identity and diagnostic; the owner validates current
// state before installing the retry suppression.
type compactionFailed struct {
	key, reason string
	done        chan struct{}
}

func (compactionFailed) ownerControlMessage() {}

func (a *Agent) rememberCompactFailure(key string, reason error) {
	if key == "" || reason == nil {
		return
	}
	request := compactionFailed{key: key, reason: reason.Error(), done: make(chan struct{})}

	a.ensureRun()
	select {
	case a.owner.control <- request:
	case <-a.owner.done:
		return
	}
	select {
	case <-request.done:
	case <-a.owner.done:
	}
}
func (a *Agent) rememberCompactFailureOwned(request compactionFailed) {
	a.mu.Lock()
	if a.compactFailureKeyLocked() == request.key {
		a.lifecycle.compactFailure = &compactFailureState{key: request.key, reason: request.reason}
	}
	a.mu.Unlock()
}
