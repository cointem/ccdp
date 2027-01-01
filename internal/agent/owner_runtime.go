package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"ccdp/internal/jsonvalue"
	"ccdp/internal/messages"
	"ccdp/internal/protocol"
	"ccdp/internal/sandbox"
	"ccdp/internal/session"
	"ccdp/internal/tooling"
	"ccdp/internal/tools"
)

// The implementation is already pinned by the step lease. The owner rechecks
// admission and records ToolStarted before returning permission to dispatch.
type toolStartRequested struct {
	call    messages.ToolCall
	tool    tools.Tool
	journal toolJournalContext
	started bool
	result  chan error
}

func (toolStartRequested) ownerControlMessage() {}

func (a *Agent) admitToolStart(tc messages.ToolCall, tool tools.Tool, execution *toolJournalExecution) error {
	tc.Arguments = jsonvalue.Clone(tc.Arguments)
	request := toolStartRequested{call: tc, tool: tool, journal: execution.ctx, started: execution.started, result: make(chan error, 1)}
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

	if err == nil {
		execution.started = true
	}
	return err
}

func (a *Agent) acceptToolStart(request toolStartRequested) error {
	execution := &toolJournalExecution{ctx: request.journal, started: request.started}
	if err := a.admitToolStartOwned(request.call, request.tool, execution); err != nil {
		return err
	}
	a.mu.Lock()
	a.conversation.toolUses++
	a.mu.Unlock()
	return nil
}

type toolCompleted struct {
	fact   session.ToolFinished
	result chan error
}

func (toolCompleted) ownerControlMessage() {}

func (a *Agent) settleToolResult(fact session.ToolFinished) error {
	request := toolCompleted{fact: fact, result: make(chan error, 1)}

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

func (a *Agent) commitToolResult(request toolCompleted) error {
	if err := a.persistenceFailure(); err != nil {
		return err
	}
	p := a.persistenceHandle()
	if p == nil {
		return a.toolJournalFailure(session.ErrClosed)
	}
	fact := request.fact
	if _, err := p.Commit(session.Batch{
		TransactionID: messages.StableID("tool-finished", struct{ TurnID, StepID, CallID string }{fact.TurnID, fact.StepID, fact.CallID}),
		Events:        []session.Event{fact},
	}); err != nil {
		return a.toolJournalFailure(fmt.Errorf("agent: persist ToolFinished: %w", err))
	}
	return nil
}

type toolProjectionRequested struct {
	journal toolJournalContext
	calls   []messages.ToolCall
	results []tooling.Result
	result  chan toolProjectionResult
}

func (toolProjectionRequested) ownerControlMessage() {}

type toolProjectionResult struct {
	results []tooling.Result
	budget  session.Budget
	err     error
}

func (a *Agent) projectToolsOwned(request toolProjectionRequested) toolProjectionResult {
	a.mu.Lock()
	used := a.turn.outputBudget
	perResultLimit := a.services.cfg.MaxResultSizeBytes
	a.mu.Unlock()
	if request.journal.config != nil {
		perResultLimit = request.journal.config.MaxResultSizeBytes
	}
	raw := request.results
	a.mu.Lock()
	claimed := map[string]bool{}
	cancelled := a.turn.interruptFlag || a.turn.turnCtx != nil && a.turn.turnCtx.Err() != nil || request.journal.context != nil && request.journal.context.Err() != nil
	for i := range raw {
		r := &raw[i]
		originalProcess := r.Process
		if r.Process != nil {
			if p, ok := a.conversation.durable.Processes[r.Process.ID]; ok && p.State.Released {
				r.Process = protocol.CloneProcessOutput(r.Process)
				r.Process.Log = ""
				if !r.Process.Terminal() {
					ref := p.State.ProcessOutput.Reference()
					r.Process = &ref
				}
			}
		}
		if r.Process != nil && len(r.CompletionIDs) > 0 {
			if p, ok := a.conversation.durable.Processes[r.Process.ID]; ok && (p.Projected || claimed[r.Process.ID] || cancelled) {
				ref := r.Process.Reference()
				r.Process = &ref
				r.CompletionIDs = nil
			}
		}
		if r.Process != nil && len(r.CompletionIDs) > 0 {
			claimed[r.Process.ID] = true
		}
		if originalProcess != nil && originalProcess != r.Process {
			r.Output = strings.Replace(r.Output, originalProcess.Text(), r.Process.Text(), 1)
		}
		if r.Code != nil {
			code := *r.Code
			code.Completed = append([]protocol.ProcessOutput(nil), code.Completed...)
			r.Code = &code
			kept := make([]string, 0, len(code.Processes))
			for _, id := range code.Processes {
				if p, ok := a.conversation.durable.Processes[id]; !ok || !p.State.Released {
					kept = append(kept, id)
				}
			}
			r.Code.Processes = kept
			for i := range r.Code.Completed {
				id := r.Code.Completed[i].ID
				if p, ok := a.conversation.durable.Processes[id]; ok && p.State.Released {
					r.Code.Completed[i].Log = ""
				}
				claimed[id] = true
			}
			if cancelled {
				r.Code.Outputs = nil
				r.CompletionIDs = nil
			}
		}
	}
	a.mu.Unlock()
	results, budget, err := tooling.ApplyOutputBudget(request.calls, raw, perResultLimit, int64(request.journal.maxOutputBytes), int64(used))
	if err != nil {
		// The turn stops before another model request. Reuse the recovery
		// view for completed, unprojected calls so the next explicit input
		// can commit a legal history without rerunning their side effects.
		a.mu.Lock()
		a.conversation.recoveryHistory = a.conversation.durable.Recovered().History
		a.conversation.recoveryBase = len(a.conversation.durable.History)
		a.conversation.recoveryView = nil
		a.mu.Unlock()
		return toolProjectionResult{err: err}
	}
	if err := a.persistToolResultsProjected(request.journal, request.calls, results, budget); err != nil {
		return toolProjectionResult{results: results, budget: budget, err: err}
	}
	for _, result := range results {
		if !result.IsError && result.ObserveOutput != nil {
			result.ObserveOutput(result.Output)
		}
	}
	a.mu.Lock()
	a.turn.outputBudget = int(budget.Used)
	a.mu.Unlock()
	return toolProjectionResult{results: results, budget: budget}
}

func (a *Agent) projectToolsFromWorker(journal toolJournalContext, calls []messages.ToolCall, results []tooling.Result) toolProjectionResult {
	frozenCalls := messages.Clone([]messages.Message{{ToolCalls: calls}})[0].ToolCalls
	request := toolProjectionRequested{journal: journal, calls: frozenCalls, results: append([]tooling.Result(nil), results...), result: make(chan toolProjectionResult, 1)}

	a.ensureRun()
	select {
	case a.owner.control <- request:
	case <-a.owner.done:
		return toolProjectionResult{err: session.ErrClosed}
	}
	select {
	case result := <-request.result:
		return result
	case <-a.owner.done:
		return toolProjectionResult{err: session.ErrClosed}
	}
}

type sessionCapabilitiesRequested struct {
	version      capabilityPolicyVersion
	capabilities []protocol.CapabilityRequest
	result       chan sessionCapabilitiesResult
}

func (sessionCapabilitiesRequested) ownerControlMessage() {}

type sessionCapabilitiesResult struct {
	policy  *sandbox.Sandbox
	version capabilityPolicyVersion
	err     error
}

func (a *Agent) addSessionCapabilities(version capabilityPolicyVersion, requested []protocol.CapabilityRequest) (*sandbox.Sandbox, capabilityPolicyVersion, error) {
	request := sessionCapabilitiesRequested{version: version, capabilities: append([]protocol.CapabilityRequest(nil), requested...), result: make(chan sessionCapabilitiesResult, 1)}
	a.ensureRun()
	select {
	case a.owner.control <- request:
	case <-a.owner.done:
		return nil, version, session.ErrClosed
	}
	select {
	case result := <-request.result:
		return result.policy, result.version, result.err
	case <-a.owner.done:
		return nil, version, session.ErrClosed
	}
}

type guardianSlotRequested struct{ result chan bool }

func (guardianSlotRequested) ownerControlMessage() {}
func (a *Agent) takeGuardianSlotOwned() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.turn.guardianUses >= 3 {
		return false
	}
	a.turn.guardianUses++
	return true
}
func (a *Agent) takeGuardianSlot() bool {
	a.ensureRun()
	request := guardianSlotRequested{result: make(chan bool, 1)}
	select {
	case a.owner.control <- request:
	case <-a.owner.done:
		return false
	}
	select {
	case admitted := <-request.result:
		return admitted
	case <-a.owner.done:
		return false
	}
}

type toolsDiscoveredPrepared struct {
	version uint64
	schemas []session.ToolSchema
	result  chan error
}

func (toolsDiscoveredPrepared) ownerControlMessage() {}
func (a *Agent) installDiscoveredTools(request toolsDiscoveredPrepared) error {
	p := a.persistenceHandle()
	if p == nil {
		return session.ErrClosed
	}
	if err := p.PersistToolsDiscovered(request.version, request.schemas); err != nil {
		return a.toolJournalFailure(err)
	}
	a.mu.Lock()
	for _, schema := range request.schemas {
		a.discovery.discovered[schema.ToolID] = true
	}
	a.mu.Unlock()
	return nil
}
func (a *Agent) discoverToolsFromWorker(version uint64, schemas []session.ToolSchema) error {
	request := toolsDiscoveredPrepared{version: version, schemas: schemas, result: make(chan error, 1)}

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

type tasksPrepared struct {
	tasks  []session.Task
	result chan error
}

func (tasksPrepared) ownerControlMessage() {}
func (a *Agent) commitTasks(request tasksPrepared) error {
	p := a.persistenceHandle()
	if p == nil {
		return session.ErrClosed
	}
	return a.toolJournalFailure(p.PersistTasks(request.tasks))
}
func (a *Agent) saveTasksFromWorker(tasks []session.Task) error {
	request := tasksPrepared{tasks: tasks, result: make(chan error, 1)}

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

type hookStartedRequested struct {
	invocation hookInvocation
	result     chan error
}

func (hookStartedRequested) ownerControlMessage() {}

type hookFinishedPrepared struct {
	invocation hookInvocation
	fact       session.HookFinished
	result     chan error
}

func (hookFinishedPrepared) ownerControlMessage() {}

func (a *Agent) admitHook(invocation hookInvocation) error {
	if !a.lifecycle.constructionComplete {
		return a.commitHookStart(invocation)
	}
	a.ensureRun()
	request := hookStartedRequested{invocation: invocation, result: make(chan error, 1)}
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
func (a *Agent) commitHookStart(invocation hookInvocation) error {
	if err := a.persistenceFailure(); err != nil {
		return err
	}
	p := a.persistenceHandle()
	if p == nil {
		return session.ErrClosed
	}
	if _, err := p.Commit(session.Batch{TransactionID: messages.StableID("hook-started", invocation), Events: []session.Event{session.HookStarted{HookID: invocation.HookID, EffectID: invocation.EffectID, Stage: invocation.Stage}}}); err != nil {
		return fmt.Errorf("agent: persist HookStarted: %w", err)
	}
	return nil
}
func (a *Agent) settleHook(invocation hookInvocation, fact session.HookFinished) error {
	request := hookFinishedPrepared{invocation: invocation, fact: fact, result: make(chan error, 1)}
	if !a.lifecycle.constructionComplete {
		return a.commitHookResult(request)
	}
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
func (a *Agent) commitHookResult(request hookFinishedPrepared) error {
	if err := a.persistenceFailure(); err != nil {
		return err
	}
	p := a.persistenceHandle()
	if p == nil {
		return session.ErrClosed
	}
	if _, err := p.Commit(session.Batch{TransactionID: messages.StableID("hook-finished", request.invocation), Events: []session.Event{request.fact}}); err != nil {
		return fmt.Errorf("agent: persist HookFinished: %w", err)
	}
	return nil
}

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
		a.services.supervisor.CancelDelegated(a.SessionID())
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
	fallback, ok := a.modelsState.activateFallback()
	if !ok {
		return ""
	}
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
		a.turn.interruptNote = true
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
	a.turn.tokenBaseline.promptTokens, a.turn.tokenBaseline.historyLen = 0, 0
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
