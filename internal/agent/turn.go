package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"ccdp/internal/compaction"
	"ccdp/internal/config"
	"ccdp/internal/execution"
	"ccdp/internal/hooks"
	"ccdp/internal/llm"
	"ccdp/internal/mcp"
	"ccdp/internal/messages"
	"ccdp/internal/prompt"
	"ccdp/internal/protocol"
	"ccdp/internal/sandbox"
	"ccdp/internal/session"
	"ccdp/internal/sessionview"
	"ccdp/internal/skills"
	"ccdp/internal/tooling"
	"ccdp/internal/tools"
	"ccdp/internal/workspace"
)

// beginTurnLocked is shared by user input, queued input and goal continuation.
// Admission owns the busy reservation and cancellation flags before this call.
func (a *Agent) beginTurnLocked(label, text string) {
	a.turn.turnCtx, a.turn.turnCancel = context.WithCancel(a.lifecycle.rootCtx)
	if a.turn.interruptFlag {
		a.turn.turnCancel()
	}
	a.sequences.turnSeq++
	a.lifecycle.turnWG.Add(1)
	a.turn.busy = true
	a.lifecycle.settling = false
	a.lifecycle.phase = protocol.PhasePreparing
	a.turn.workStartedAt = time.Now()
	a.turn.workLabel = label
	a.lifecycle.lastTurn = &protocol.TurnOutcome{TurnID: protocol.TurnID(fmt.Sprintf("%d", a.sequences.turnSeq)), Status: protocol.TurnRunning}
	a.goal.turnCalls = 0
	a.goal.turnSucceededTool = false
	a.goal.turnFailedExec = false
	a.goal.turnID = ""
	if a.conversation.durable.Goal != nil && a.conversation.durable.Goal.Status == protocol.GoalActive {
		a.goal.turnID = a.conversation.durable.Goal.ID
	}
	a.decisions.approvalCache = map[string]bool{}
	a.turn.outputBudget, a.turn.guardianUses = 0, 0
	a.modelsState.restorePrimary()
}

// interrupted reports whether the current turn was interrupted or stopped.
func (a *Agent) interrupted() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.turn.interruptFlag
}

// interrupt cancels preparation, hooks, model calls and tools for this turn.
func (a *Agent) interrupt() {
	a.cancelWork("interrupted by user")
}

func (a *Agent) cancelWork(reason string) {
	a.pauseGoal(reason)
	a.mu.Lock()
	a.turn.interruptFlag = true
	cancel := a.turn.turnCancel
	a.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if a.services.supervisor != nil {
		a.services.supervisor.CancelDelegated(a.SessionID())
	}
}

// runTurn processes one user message through the full agent loop:
// Infer → ToolDispatch → ApprovalGate → Compact.
func (a *Agent) runTurn(input turnInput) {
	var turnErr error
	a.mu.Lock()
	startedAt := a.turn.workStartedAt
	turnCtx := a.turn.turnCtx
	a.mu.Unlock()
	if startedAt.IsZero() {
		startedAt = time.Now()
	}
	defer a.lifecycle.turnWG.Done()
	// Completion is enqueued before Done. The owner retains the busy reservation
	// through terminal publication; Close drains the completion lane after Wait.
	defer a.turnFinished()
	text := input.Text
	userMessage := input.message()
	// Turn lifecycle facts are admitted before hooks, history publication, or
	// any provider/tool side effect. The first model step is reserved here; a
	// later beginStep uses the same monotonically increasing sequence.
	a.mu.Lock()
	turnSeq := a.sequences.turnSeq
	firstStep := a.sequences.stepSeq + 1
	a.mu.Unlock()
	turnID := fmt.Sprintf("turn-%d", turnSeq)
	turnStarted := false
	if err := a.startTurnJournal(turnID, fmt.Sprintf("step-%d", firstStep), string(input.ID)); err != nil {
		a.failTurnPersistence(err)
		return
	}
	turnStarted = true
	defer func() {
		if !turnStarted {
			return
		}
		if err := a.finishTurnOutcome(turnSeq, turnErr, time.Since(startedAt)); err != nil {
			a.failTurnPersistence(err)
		}
	}()

	finishCheckpoint, checkpointErr := a.beginAutomaticCheckpoint(turnCtx, turnID, text, userMessage.ID)
	if checkpointErr != nil {
		if errors.Is(checkpointErr, context.Canceled) || errors.Is(checkpointErr, context.DeadlineExceeded) {
			return
		}
		turnErr = fmt.Errorf("checkpoint: %w", checkpointErr)
		a.emit(protocol.EventView{Kind: protocol.EventError, Text: turnErr.Error()})
		return
	}
	defer func() {
		// The model has finished. Snapshot sealing and session persistence can
		// take time, but must not keep advertising a live response stream.
		a.setPhase(protocol.PhaseFinalizing)
		finishCheckpoint()
	}()

	// Preparation and hooks share the cancellable lifetime of the turn.
	hookCtx := turnCtx
	var promptHookContext string
	if !input.goalContinuation {
		hookImages, cleanupHookImages := a.materializeHookImages(userMessage.ImageAttachments)
		ho := a.runHookWithJournal(hookCtx, hooks.EventUserPromptSubmit, func(hctx context.Context) hooks.Output {
			return a.services.hooks.UserPromptSubmit(hctx, text, hookImages...)
		})
		cleanupHookImages()
		// A hook killed by user cancellation is a cancelled turn, not a hook
		// policy rejection. Durable recording failures retain their failure gate.
		if hookCtx.Err() != nil {
			return
		}
		if ho.SystemMessage != "" {
			a.emitStatus("%s", ho.SystemMessage)
		}
		if ho.Continue != nil && !*ho.Continue {
			a.cancelWorkFromWorker(ho.Reason)
		}
		if ho.Decision == hooks.DecisionBlock || ho.Decision == hooks.DecisionDeny {
			reason := ho.Reason
			if reason == "" {
				reason = "blocked by UserPromptSubmit hook"
			}
			a.emit(protocol.EventView{Kind: protocol.EventUserMessage, Text: text, MessageID: userMessage.ID})
			turnErr = errors.New(reason)
			a.emit(protocol.EventView{Kind: protocol.EventError, Text: reason})
			return
		} else if ho.Continue != nil && !*ho.Continue {
			// {"continue": false} from a hook stops the agent loop entirely
			// (Claude Code hook semantics).
			reason := ho.Reason
			if reason == "" {
				reason = "stopped by UserPromptSubmit hook"
			}
			a.emit(protocol.EventView{Kind: protocol.EventUserMessage, Text: text, MessageID: userMessage.ID})
			turnErr = errors.New(reason)
			a.emit(protocol.EventView{Kind: protocol.EventError, Text: reason})
			return
		} else {
			promptHookContext = ho.AdditionalContext
		}
	}
	if !input.goalContinuation {
		a.emit(protocol.EventView{Kind: protocol.EventUserMessage, Text: text, MessageID: userMessage.ID})
	}
	if !input.historyAppended {
		if err := a.appendHistory(userMessage); err != nil {
			a.failTurnPersistence(err)
			return
		}
	}
	if strings.TrimSpace(promptHookContext) != "" {
		// Append hook context in the user turn stream (marked internal so it
		// stays out of the display transcript) instead of RoleSystem, which
		// would relocate into top-level system prompts and bust Anthropic cache.
		if err := a.appendHistory(hookContextMessage(promptHookContext)); err != nil {
			a.failTurnPersistence(err)
			return
		}
	}

	steps := 0
	continueCount := 0
	stopHookActive := false
	preparation := stepPreparation{}
	for {
		if a.interrupted() {
			a.postTurnNote(turnNoteRecorded{interrupted: true})
			a.emitStatus("turn interrupted")
			return
		}
		if !a.goalBeforeStep() {
			a.reportStoppedGoal()
			return
		}
		cfg := a.configSnapshot()
		if cfg.MaxTurns > 0 && steps >= cfg.MaxTurns {
			turnErr = &turnStopError{status: protocol.TurnLimited, reason: fmt.Sprintf("model step limit reached (%d); task completion was not confirmed", cfg.MaxTurns)}
			a.emitStatus("%s", turnErr)
			return
		}
		a.setPhase(protocol.PhasePreparing)
		prepared, err := a.prepareStep(turnCtx, &preparation)
		if err != nil {
			if errors.Is(err, errGoalStopped) {
				a.reportStoppedGoal()
				return
			}
			if a.interrupted() || turnCtx.Err() != nil && errors.Is(err, turnCtx.Err()) {
				return
			}
			var inputErr *stepInputError
			if errors.As(err, &inputErr) {
				turnErr = err
				a.emit(protocol.EventView{Kind: protocol.EventError, Text: err.Error()})
			} else {
				a.failTurnPersistence(err)
			}
			return
		}
		steps++
		a.emitStatus("thinking…")
		outcome := a.runStep(turnCtx, prepared, &continueCount, &preparation.fallback)
		if outcome.action == stepInvalidToolCall {
			if a.interrupted() {
				a.postTurnNote(turnNoteRecorded{interrupted: true})
				return
			}
			if turnCtx.Err() != nil {
				return
			}
			if preparation.toolCallError == nil && (cfg.MaxTurns <= 0 || steps < cfg.MaxTurns) {
				preparation.toolCallError = outcome.err
				a.emitStatus("工具调用格式有误，正在请求模型重新生成…")
				continue
			}
			a.emit(protocol.EventView{Kind: protocol.EventError, Text: outcome.err.Error()})
		}
		if outcome.action == stepRecoverContext && !preparation.contextRecovered {
			preparation.contextRecovered = true
			changed, recoveryErr := a.prepareContextForRequest(turnCtx, prepared.request, true, prepared.runtime)
			if a.interrupted() || turnCtx.Err() != nil {
				if a.interrupted() {
					a.postTurnNote(turnNoteRecorded{interrupted: true})
				}
				return
			}
			if errors.Is(recoveryErr, errGoalStopped) {
				a.reportStoppedGoal()
				return
			}
			if recoveryErr != nil {
				outcome.err = recoveryErr
			}
			if recoveryErr == nil && changed {
				continue
			}
		}
		if outcome.err != nil {
			turnErr = outcome.err
			if outcome.action == stepRecoverContext {
				a.emit(protocol.EventView{Kind: protocol.EventError, Text: outcome.err.Error()})
			}
			return
		}
		if outcome.action == stepRetry {
			// Model fallback rebuilds the request, but does not consume new input.
			preparation.compactChecked = false
			continue
		}
		if outcome.action == stepContinue {
			preparation = stepPreparation{}
			continue
		}
		if outcome.action == stepWait && (a.children.childState == nil || a.hasTurnWaitingOrPendingProcesses()) {
			// runStep has released every frozen lease before the parent waits.
			reason, err := a.waitAgentEvent(turnCtx)
			if err != nil {
				if turnCtx.Err() == nil || !errors.Is(err, turnCtx.Err()) {
					turnErr = err
				}
				return
			}
			if reason != "no_pending_work" {
				preparation = stepPreparation{}
				continue
			}
		}
		if a.services.hooks != nil && a.services.hooks.Has(hooks.EventStop) && !a.interrupted() && turnCtx.Err() == nil && turnErr == nil {
			ho := a.runHookWithJournal(turnCtx, hooks.EventStop, func(hctx context.Context) hooks.Output {
				return a.services.hooks.Stop(hctx, stopHookActive)
			})
			if ho.SystemMessage != "" {
				a.emitStatus("%s", ho.SystemMessage)
			}
			if !stopHookActive && (ho.Decision == hooks.DecisionBlock || ho.Decision == hooks.DecisionDeny) && (ho.Continue == nil || *ho.Continue) && turnCtx.Err() == nil && !a.interrupted() {
				stopHookActive = true
				note := strings.TrimSpace(ho.Reason)
				if extra := strings.TrimSpace(ho.AdditionalContext); extra != "" {
					if note != "" {
						note += "\n"
					}
					note += extra
				}
				if note == "" {
					note = "Stop hook requested continuation before finishing."
				}
				if err := a.appendHistory(hookContextMessage(note)); err != nil {
					a.failTurnPersistence(err)
					return
				}
				preparation = stepPreparation{}
				continue
			}
		}
		return
	}
}

func hookContextMessage(text string) messages.Message {
	return messages.Message{
		Role:           messages.RoleUser,
		InternalSource: "runtime_hook",
		Content:        "<hook_context>\n" + strings.TrimSpace(text) + "\n</hook_context>",
		ImagesFrozen:   true,
		CreatedAt:      time.Now().UTC(),
	}
}

func (a *Agent) materializeHookImages(attachments []messages.ImageAttachment) ([]hooks.ImageInput, func()) {
	if len(attachments) == 0 || a.services.hooks == nil || !a.services.hooks.Has(hooks.EventUserPromptSubmit) {
		return nil, func() {}
	}
	sessionDir := ""
	if p := a.persistenceHandle(); p != nil {
		sessionDir = p.Dir()
	}
	var tempFiles []string
	cleanup := func() {
		for _, path := range tempFiles {
			_ = os.Remove(path)
		}
	}
	out := make([]hooks.ImageInput, 0, len(attachments))
	for _, att := range attachments {
		item := hooks.ImageInput{Path: att.Path, MediaType: att.MediaType}
		hash := att.BlobHash
		if hash == "" && len(att.Data) > 0 && sessionDir != "" {
			sum := sha256.Sum256(att.Data)
			hash = hex.EncodeToString(sum[:])
		}
		if sessionDir != "" && hash != "" {
			blobPath := filepath.Join(sessionDir, "blobs", hash)
			if info, err := os.Stat(blobPath); err == nil && !info.IsDir() {
				item.FilePath = blobPath
			}
		}
		if item.FilePath == "" {
			if data, err := a.frozenImageBytes(att); err == nil && len(data) > 0 {
				if f, err := os.CreateTemp("", "ccdp-hook-img-*"+imageExtForMediaType(att.MediaType)); err == nil {
					if _, werr := f.Write(data); werr == nil && f.Close() == nil {
						item.FilePath = f.Name()
						tempFiles = append(tempFiles, f.Name())
					} else {
						_ = f.Close()
						_ = os.Remove(f.Name())
					}
				}
			}
		}
		out = append(out, item)
	}
	return out, cleanup
}

func imageExtForMediaType(mediaType string) string {
	switch strings.ToLower(strings.TrimSpace(mediaType)) {
	case "image/png":
		return ".png"
	case "image/jpeg":
		return ".jpg"
	case "image/gif":
		return ".gif"
	case "image/webp":
		return ".webp"
	default:
		return ".img"
	}
}

type turnStopError struct {
	status protocol.TurnOutcomeStatus
	reason string
}

func (e *turnStopError) Error() string { return e.reason }

// settleTurnLocked records the terminal outcome while the turn still owns the
// lifecycle lock. This is deliberately done before publishState and TurnDone:
// a watcher must never observe Busy=false with a running LastTurn, and an old
// terminal event must not be interpreted as belonging to a newly admitted turn.
// The caller must hold a.mu.
func (a *Agent) settleTurnLocked(turnID protocol.TurnID, saveErr error) {
	if a.lifecycle.lastTurn == nil || a.lifecycle.lastTurn.TurnID != turnID {
		a.lifecycle.lastTurn = &protocol.TurnOutcome{TurnID: turnID, Status: protocol.TurnRunning}
	}
	outcome := a.lifecycle.lastTurn
	switch {
	case saveErr != nil:
		outcome.Status = protocol.TurnFailed
		outcome.Error = "session persistence failed: " + saveErr.Error()
	case a.services.persistenceErr != nil:
		outcome.Status = protocol.TurnFailed
		outcome.Error = "session persistence failed: " + a.services.persistenceErr.Error()
	case outcome.Status == protocol.TurnFailed || outcome.Status == protocol.TurnLimited || outcome.Status == protocol.TurnBlocked:
		// Preserve the provider/tool error already observed for this turn.
	case outcome.Status == protocol.TurnCancelled || a.turn.interruptFlag || a.lifecycle.closing || a.lifecycle.closed || a.turn.turnCtx != nil && a.turn.turnCtx.Err() != nil:
		outcome.Status = protocol.TurnCancelled
		outcome.Error = ""
	default:
		outcome.Status = protocol.TurnSucceeded
		outcome.Error = ""
	}
}

// handleStreamError classifies a provider-stream failure and resolves it. It
// returns true when the caller should retry the step against the fallback model
// (only for transient provider failures while the per-turn fallback budget is
// unused); false ends the turn after emitting the error or interruption signal.
func (a *Agent) handleStreamError(streamErr error, model string, allowFallback bool, fallback **fallbackRecord) bool {
	if errors.Is(streamErr, errGoalStopped) {
		a.reportStoppedGoal()
		return false
	}
	if isRequestJournalFailure(streamErr) {
		a.emit(protocol.EventView{Kind: protocol.EventError, Text: "request journal error: " + streamErr.Error()})
		return false
	}
	if a.interrupted() {
		a.postTurnNote(turnNoteRecorded{interrupted: true})
		a.emitStatus("stream interrupted")
		return false
	}
	// Only fall back on transient provider failures (429/5xx/transport). Client
	// rejections such as 404 (model unavailable) or 401/403 must surface directly.
	if allowFallback && canFallbackStreamError(streamErr) {
		if target := a.requestFallback(); target != "" {
			if fallback != nil {
				*fallback = &fallbackRecord{primaryModel: model, primaryErr: streamErr, fallbackTo: target}
			}
			a.emitStatus("primary model %s failed (%v) — falling back to %s", model, streamErr, target)
			return true
		}
	}
	var prior *fallbackRecord
	if fallback != nil {
		prior = *fallback
	}
	a.emit(protocol.EventView{Kind: protocol.EventError, Text: formatStreamError(model, streamErr, prior).Error()})
	return false
}

func canFallbackStreamError(err error) bool {
	_, retryable := llm.RetryAfter(err)
	return retryable
}

func formatStreamError(model string, streamErr error, prior *fallbackRecord) error {
	if prior != nil {
		return fmt.Errorf("LLM error (%s): %w; fallback (%s) also failed: %v",
			prior.primaryModel, prior.primaryErr, model, streamErr)
	}
	return fmt.Errorf("LLM error: %w", streamErr)
}

// turnFinished settles worker-owned goal work, then transfers the
// terminal boundary to the owner without depending on the execution context.
func (a *Agent) turnFinished() {
	request := turnCleanupRequested{result: make(chan turnCleanupResult, 1)}
	a.ensureRun()
	a.owner.control <- request
	result := <-request.result
	// The worker releases its reservation only after reliable terminal handoff.
	a.owner.control <- turnCompleted{sequence: result.sequence, saveErr: result.err}
}

// completeTurn is called only by the command owner. Busy remains reserved
// until this handler publishes the terminal boundary and claims the next input.
func (a *Agent) completeTurn(completion turnCompleted) {
	a.mu.Lock()
	if completion.sequence != a.sequences.turnSeq || !a.turn.busy {
		a.mu.Unlock()
		return
	}
	a.mu.Unlock()
	completedTurnSeq, saveErr := completion.sequence, completion.saveErr
	turnID := protocol.TurnID(fmt.Sprintf("%d", completedTurnSeq))
	// Keep the owner in a terminal hand-off state while LastTurn, phase, and
	// the explicit terminal event are made consistent. New Submit calls see
	// settling and are durably queued instead of racing this event.
	a.mu.Lock()
	a.lifecycle.settling = true
	a.turn.busy = false
	if a.lifecycle.closing || a.lifecycle.closed {
		a.lifecycle.phase = protocol.PhaseStopping
	} else {
		a.lifecycle.phase = protocol.PhaseIdle
	}
	a.modelsState.restorePrimary()
	a.settleTurnLocked(turnID, saveErr)
	a.mu.Unlock()
	if saveErr != nil {
		a.emit(protocol.EventView{Kind: protocol.EventError, TurnID: turnID, Text: "session persistence failed: " + saveErr.Error()})
	}
	// If a queued input was present at the terminal boundary, publishTerminal
	// keeps busy=true as a reservation and returns true. If none was present,
	// it has already made the session idle and published the complete boundary;
	// the old turn must not write state again after a new command is admitted.
	if !a.publishTerminal(turnID) {
		return
	}

	a.launchQueuedTurn(completedTurnSeq)
}

// idleAfterTurn resets the owner to a non-busy terminal phase under the lock.
func (a *Agent) idleAfterTurn() {
	a.mu.Lock()
	a.turn.busy = false
	a.lifecycle.settling = false
	if a.lifecycle.closing || a.lifecycle.closed {
		a.lifecycle.phase = protocol.PhaseStopping
	} else {
		a.lifecycle.phase = protocol.PhaseIdle
	}
	a.mu.Unlock()
}

// launchQueuedTurn claims the oldest queued input and starts it as the next
// turn under the owner lock. The caller must already hold the busy reservation
// (from publishTerminal or a compaction reservation) so a competing turn cannot
// start. When no input is available, or cancellation/persistence stalls it, the
// session is left idle and false is returned.
func (a *Agent) launchQueuedTurn(completedTurnSeq uint64) bool {
	nextTurnID := fmt.Sprintf("turn-%d", completedTurnSeq+1)
	next, ok, err := a.claimPendingInput(nextTurnID, "", true)
	if err != nil {
		a.markPersistenceFailure(err)
		a.idleAfterTurn()
		a.emit(protocol.EventView{Kind: protocol.EventError, Text: "queued input delivery failed: " + err.Error()})
		a.publishState()
		return false
	}
	if !ok {
		if a.launchGoalTurn() {
			return true
		}
		a.idleAfterTurn()
		a.publishState()
		return false
	}
	a.mu.Lock()
	if a.lifecycle.closing || a.lifecycle.closed || a.turn.interruptFlag || a.services.persistenceErr != nil {
		// The durable delivery is retained in history, but cancellation wins
		// over starting another provider request. The input is not re-queued.
		a.turn.busy = false
		a.lifecycle.settling = false
		if !a.lifecycle.closing && !a.lifecycle.closed {
			a.lifecycle.phase = protocol.PhaseIdle
		}
		a.mu.Unlock()
		a.publishState()
		return false
	}
	a.beginTurnLocked("", next.Text)
	a.mu.Unlock()
	a.publishState()
	go a.runTurn(next)
	return true
}

type fallbackRecord struct {
	primaryModel string
	primaryErr   error
	fallbackTo   string
}

// A retry keeps the same input boundary. A new response/tool round starts a
// new boundary, allowing at most one steer before its next provider request.
type stepPreparation struct {
	inputsClaimed      bool
	steerClaimed       bool
	compactChecked     bool
	attachmentsChecked bool
	contextRecovered   bool
	toolCallError      error
	fallback           *fallbackRecord
}

type preparedStep struct {
	runtime stepRuntime
	request llm.CompletionRequest
	call    llm.PreparedCall
}

type stepAction uint8

const (
	stepDone stepAction = iota
	stepContinue
	stepRetry
	stepWait
	stepRecoverContext
	stepInvalidToolCall
)

type stepOutcome struct {
	action stepAction
	err    error
}

// prepareStep is the only running-turn inbox consumer. Collaboration messages
// are drained first; a follow-up at the head of the user queue blocks later
// steers. Compaction can take time, so check that boundary again before freezing
// the final request, without consuming a second steer.
func (a *Agent) prepareStep(ctx context.Context, state *stepPreparation) (preparedStep, error) {
	if !state.inputsClaimed {
		if err := a.consumeStepInputs(state); err != nil {
			return preparedStep{}, err
		}
	}
	for {
		if err := ctx.Err(); err != nil {
			return preparedStep{}, err
		}
		if !a.goalBeforeStep() {
			return preparedStep{}, errGoalStopped
		}
		step, err := a.beginStepChecked()
		if err != nil {
			return preparedStep{}, err
		}
		if !state.attachmentsChecked && step.cfg.SupportsImagesFor(step.binding.model) && historyAttachmentBytes(step.history) > prompt.MaxAttachmentBytes {
			state.attachmentsChecked = true
			a.releaseStepContext(step)
			if err := a.compactContextMode(ctx, false); err != nil {
				return preparedStep{}, &stepInputError{err: fmt.Errorf("prepare attachments: %w", err)}
			}
			if !state.inputsClaimed {
				if err := a.consumeStepInputs(state); err != nil {
					return preparedStep{}, err
				}
			}
			continue
		}
		req, err := a.buildRequestForStepChecked(step)
		if err != nil {
			a.releaseStepContext(step)
			return preparedStep{}, err
		}
		if state.toolCallError != nil {
			// The malformed batch cannot be replayed as native tool calls.
			// Give the model the validation error for this request only.
			req.Messages = append(req.Messages, llm.ChatMessage{
				Role:    "user",
				Content: fmt.Sprintf("The previous tool-call batch failed validation: %s. No calls from that batch ran. Reissue the needed calls with complete JSON objects.", state.toolCallError),
			})
		}
		if !state.compactChecked {
			state.compactChecked = true
			if a.needsContextPreparation(req, step) {
				a.releaseStepContext(step)
				a.emitStatus("context near limit, compacting…")
				if _, err := a.prepareContextForRequest(ctx, req, false, step); err != nil {
					return preparedStep{}, &stepInputError{err: fmt.Errorf("prepare context: %w", err)}
				}
				if !state.inputsClaimed {
					if err := a.consumeStepInputs(state); err != nil {
						return preparedStep{}, err
					}
				}
				continue
			}
		}
		call, err := a.prepareProviderCall(step.binding, req)
		if err != nil {
			a.releaseStepContext(step)
			if errors.Is(err, llm.ErrContextWindowExceeded) && !state.contextRecovered {
				state.contextRecovered = true
				changed, recoveryErr := a.prepareContextForRequest(ctx, req, true, step)
				if recoveryErr != nil {
					return preparedStep{}, &stepInputError{err: fmt.Errorf("prepare context: %w", recoveryErr)}
				}
				if changed {
					if !state.inputsClaimed {
						if err := a.consumeStepInputs(state); err != nil {
							return preparedStep{}, err
						}
					}
					continue
				}
			}
			detail := safeAttemptError(err, "", step.binding.endpoint)
			if detail == "" {
				detail = "request preparation failed"
			}
			return preparedStep{}, &stepInputError{err: fmt.Errorf("request preparation failed: %s", detail)}
		}
		state.inputsClaimed = true
		return preparedStep{runtime: step, request: req, call: call}, nil
	}
}

func (a *Agent) consumeStepInputs(state *stepPreparation) error {
	if err := a.projectPendingProcesses(); err != nil {
		return err
	}
	if err := a.consumeAgentMessages(); err != nil {
		return err
	}
	if state.steerClaimed {
		return nil
	}
	next, ok, err := a.claimPendingInputAndAppend(fmt.Sprintf("turn-%d", a.currentTurnSeq()), protocol.InputSteer)
	if err != nil {
		return err
	}
	if ok {
		state.steerClaimed = true
		a.emit(protocol.EventView{Kind: protocol.EventUserMessage, Text: next.Text, MessageID: next.message().ID})
		a.emitStatus("steered your message into the running turn")
	}
	return nil
}

// runStep owns the frozen request lease until its response and all tool results
// have been committed. Every return releases it; waiting for child work belongs
// to runTurn, after this function has returned.
func (a *Agent) runStep(ctx context.Context, prepared preparedStep, continueCount *int, fallback **fallbackRecord) stepOutcome {
	step := prepared.runtime
	defer a.releaseStepContext(step)
	var streamed strings.Builder
	var segments []messages.StreamSegment
	segmentKind := ""
	addSegment := func(kind, delta string) {
		if delta == "" {
			segmentKind = ""
			return
		}
		if segmentKind != kind {
			segments = append(segments, messages.StreamSegment{Kind: kind})
			segmentKind = kind
		}
		segments[len(segments)-1].Bytes += len(delta)
	}
	purpose := "main"
	if a.children.childState != nil && a.children.childState.purpose != "" {
		purpose = a.children.childState.purpose
	}
	metadata := requestJournalMetadata{
		Config: step.cfg, SettingsRevision: step.settingsRev,
		ContextRevision: step.contextRev, CatalogVersion: step.catalogVersion,
		Turn: step.turn, Step: step.step, HistoryLen: len(step.history),
	}
	a.setPhase(protocol.PhaseStreaming)
	var reads earlyReads
	defer reads.discard()
	streamCtx := llm.WithToolObserver(ctx, func() func(llm.ToolCall) { return reads.observe(ctx, a, step) })
	res, streamErr := a.streamPrepared(streamCtx, purpose, prepared.call, metadata, func(delta string) {
		addSegment("assistant", delta)
		streamed.WriteString(delta)
		a.emit(protocol.EventView{Kind: protocol.EventStream, Text: delta})
	}, func(delta string) {
		addSegment("thinking", delta)
		a.emit(protocol.EventView{Kind: protocol.EventReasoning, Text: delta})
	})
	a.setPhase(protocol.PhasePreparing)
	if streamErr != nil {
		if !a.interrupted() && ctx.Err() != nil && errors.Is(streamErr, ctx.Err()) {
			return stepOutcome{}
		}
		empty := len(segments) == 0 && res.Text == "" && res.Reasoning == ""
		if empty && errors.Is(streamErr, llm.ErrContextWindowExceeded) && !a.interrupted() {
			return stepOutcome{action: stepRecoverContext, err: fmt.Errorf("LLM error: %w", streamErr)}
		}
		if a.handleStreamError(streamErr, step.binding.model, empty, fallback) {
			return stepOutcome{action: stepRetry}
		}
		if !a.interrupted() && !errors.Is(streamErr, errGoalStopped) {
			var prior *fallbackRecord
			if fallback != nil {
				prior = *fallback
			}
			return stepOutcome{err: formatStreamError(step.binding.model, streamErr, prior)}
		}
		return stepOutcome{}
	}
	callText := res.Text
	if callText == "" {
		callText = streamed.String()
	}
	calls, toolCallErr := tooling.DecodeCalls(res.ToolCalls)
	if toolCallErr != nil {
		if err := a.appendHistoryForStep(fmt.Sprintf("step-%d", step.step), messages.Message{Role: messages.RoleAssistant, Content: callText}); err != nil {
			a.failTurnPersistence(err)
			return stepOutcome{err: err}
		}
		return stepOutcome{action: stepInvalidToolCall, err: fmt.Errorf("invalid tool call: %w", toolCallErr)}
	}
	a.recordGoalResponse(callText, len(calls))
	assistant := messages.AssistantWithTools(callText, calls)
	assistant.ReasoningContent = res.Reasoning
	assistant.ProviderOrigin = res.ProviderOrigin
	assistant.ProviderWire = res.ProviderWire
	assistant.ProviderContent = res.ProviderContent
	if sessionview.ValidStreamSegments(segments, callText, res.Reasoning) {
		assistant.StreamSegments = segments
	}
	if err := a.appendHistoryForStep(fmt.Sprintf("step-%d", step.step), assistant); err != nil {
		a.failTurnPersistence(err)
		return stepOutcome{err: err}
	}
	if len(calls) == 0 {
		if res.FinishReason == "length" && *continueCount < 3 {
			*continueCount++
			a.emitStatus("reply hit the token limit — continuing…")
			if err := a.appendHistory(messages.Message{Role: messages.RoleUser, InternalSource: "reply_continuation", Content: "Continue your reply from where you left off.", CreatedAt: time.Now()}); err != nil {
				a.failTurnPersistence(err)
				return stepOutcome{err: err}
			}
			return stepOutcome{action: stepContinue}
		}
		return stepOutcome{action: stepWait}
	}
	results, deferredEvents, toolErr := a.executeToolCallsForStep(calls, step, res, reads.confirmed(res))
	if err := a.persistenceFailure(); err != nil {
		a.failTurnPersistence(err)
		return stepOutcome{err: err}
	}
	if toolErr == nil {
		a.recordGoalToolResults(calls, results)
	}
	for _, event := range deferredEvents {
		a.emit(event)
	}
	if toolErr != nil {
		a.emit(protocol.EventView{Kind: protocol.EventError, Text: toolErr.Error()})
		return stepOutcome{err: toolErr}
	}
	if a.repeatedAccessDenial(step.turn, results) {
		note := "Stopped repeated requests for the same denied access. No further operation was started. Change the authorization in /permissions or /sandbox, or continue with a task that uses the available access."
		a.emitStatus("%s", note)
		if err := a.appendHistory(messages.Message{Role: messages.RoleAssistant, Content: note, CreatedAt: time.Now()}); err != nil {
			return stepOutcome{err: err}
		}
		return stepOutcome{err: &turnStopError{status: protocol.TurnBlocked, reason: note}}
	}
	return stepOutcome{action: stepContinue}
}

// Count model rounds, not concurrent calls in one batch. Success, a different
// resource, a new user turn, or a policy epoch change breaks the sequence.
func (a *Agent) repeatedAccessDenial(turn uint64, results []tooling.Result) bool {
	key := ""
	for _, result := range results {
		candidate := ""
		if result.IsError && result.Failure != nil {
			candidate = result.Failure.DecisionKey
		}
		if result.Code != nil && result.Code.Calls > 0 && result.Code.Calls == result.Code.Denied {
			candidate = result.Code.DenialKey
		}
		if candidate == "" {
			key = ""
			break
		}
		if key != "" && key != candidate {
			key = ""
			break
		}
		key = candidate
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if turn != a.decisions.denialTurn || key != a.decisions.denialKey || key == "" {
		a.decisions.denialRounds = 0
	}
	a.decisions.denialTurn, a.decisions.denialKey = turn, key
	if key != "" {
		a.decisions.denialRounds++
	}
	return a.decisions.denialRounds >= 3
}

// snapshotContextRequest reads the current prompt inputs for manual/attachment
// compaction without starting a step, draining inputs, or recording a tool
// catalog update in history. A failed compaction therefore leaves history intact.
func (a *Agent) snapshotContextRequest() (stepRuntime, llm.CompletionRequest, error) {
	a.settingsCommitMu.RLock()
	a.mu.Lock()
	step := stepRuntime{cfg: cloneConfig(a.services.cfg), binding: a.modelsState.activeBinding,
		history: messages.Clone(a.historyLocked()), policy: a.services.sandbox.Snapshot(),
		sessionID: a.conversation.sessionID, sessionStartAt: a.conversation.createdAt,
		skillStore: a.services.skills, isolated: a.children.childState != nil,
		modelSwitchMsg: a.conversation.modelSwitchMsg, interruptNote: a.turn.interruptNote}
	if step.binding.model == "" {
		step.binding.model = a.activeModelLocked()
	}
	var lease *tools.Lease
	if a.services.registry != nil {
		lease = a.services.registry.Acquire()
	}
	a.mu.Unlock()
	if lease != nil {
		step.tools = a.toolDefsSnapshotFromLease(lease)
	}
	a.settingsCommitMu.RUnlock()
	step.goalPrompt = a.goalPrompt()
	step.todoPrompt = a.todoSection()
	if err := a.loadStepExternalContext(&step); err != nil {
		return stepRuntime{}, llm.CompletionRequest{}, err
	}
	return step, a.buildRequestForStep(step), nil
}

// prepareContextForRequest uses the same complete request accounting as
// provider admission, including instructions, schemas, images and output room.
// The caller rebuilds its frozen request if this returns true.
func (a *Agent) prepareContextForRequest(ctx context.Context, req llm.CompletionRequest, force bool, frozen ...stepRuntime) (bool, error) {
	if !force && !a.needsContextPreparation(req, frozen...) {
		return false, nil
	}
	return a.reduceContext(ctx, false, &req, force, frozen...)
}

// checkContextCandidate rebuilds only the history portion using the frozen
// step's image policy and provider settings. All other request fields remain
// byte-for-byte the captured request's values.
func (a *Agent) checkContextCandidate(history []messages.Message, req llm.CompletionRequest, step stepRuntime, window int) error {
	step.history = history
	rebuilt, err := a.buildRequestForStepChecked(step)
	if err != nil {
		return err
	}
	if len(req.Messages) == 0 || len(rebuilt.Messages) == 0 {
		return &llm.AdmissionError{Cause: llm.ErrContextWindowExceeded, Detail: "cannot rebuild a context candidate without its frozen system message"}
	}
	rebuilt.Messages[0] = req.Messages[0]
	req.Messages = rebuilt.Messages
	budget := frozenRequestBudget(step.binding.client, req, window)
	if window > 0 && budget.TotalTokens > window {
		return &llm.AdmissionError{Cause: llm.ErrContextWindowExceeded, Budget: budget, Limit: window,
			Detail: "the shortened conversation still exceeds the context window; existing history kept"}
	}
	_, err = llm.AdmitRequest(step.binding.client, req)
	return err
}

func (a *Agent) needsContextPreparation(req llm.CompletionRequest, frozen ...stepRuntime) bool {
	a.mu.Lock()
	window, threshold := a.contextWindowLocked(), a.services.cfg.CompactThreshold
	provider := a.modelsState.activeBinding.client
	attachments := historyAttachmentBytes(a.historyLocked())
	a.mu.Unlock()
	if len(frozen) > 0 {
		window, threshold, provider = contextWindowForStep(frozen[0]), frozen[0].cfg.CompactThreshold, frozen[0].binding.client
		attachments = historyAttachmentBytes(frozen[0].history)
	}
	budget := frozenRequestBudget(provider, req, window)
	if threshold <= 0 || threshold > 1 {
		threshold = .8
	}
	return window > 0 && budget.TotalTokens > int(float64(window)*threshold) || attachments > prompt.MaxAttachmentBytes
}

func (a *Agent) cleanedRequestFits(req llm.CompletionRequest, old, cleaned []messages.Message, force bool, step stepRuntime) bool {
	// Only tool result text changed. Preserve every frozen request field,
	// including provider-native assistant blocks, and update results in order.
	req.Messages = append([]llm.ChatMessage(nil), req.Messages...)
	next := 0
	for i := range req.Messages {
		if req.Messages[i].Role != string(messages.RoleTool) {
			continue
		}
		for next < len(old) {
			j := next
			next++
			if old[j].Role == messages.RoleTool && old[j].ToolCallID == req.Messages[i].ToolCallID {
				req.Messages[i].Content = compaction.RenderToolOutput(cleaned[j])
				break
			}
		}
	}
	window, threshold, provider := contextWindowForStep(step), step.cfg.CompactThreshold, step.binding.client
	if threshold <= 0 || threshold > 1 {
		threshold = .8
	}
	if force {
		threshold = 1
	}
	budget := frozenRequestBudget(provider, req, window)
	return window > 0 && budget.TotalTokens <= int(float64(window)*threshold) && historyAttachmentBytes(cleaned) <= prompt.MaxAttachmentBytes
}

func contextWindowForStep(step stepRuntime) int {
	model := step.binding.model
	if model == "" {
		model = step.cfg.Model
	}
	window := step.cfg.ContextWindowFor(model)
	if caps, ok := llm.ProviderCapabilitiesOf(step.binding.client); ok && caps.ContextWindow > 0 && (window <= 0 || caps.ContextWindow < window) {
		window = caps.ContextWindow
	}
	return window
}

func frozenRequestBudget(provider llm.Provider, req llm.CompletionRequest, window int) llm.RequestBudget {
	caps, _ := llm.ProviderCapabilitiesOf(provider)
	if req.MaxTokens == nil && caps.ContextWindow <= 0 && window > 0 {
		reserve := min(4096, max(1, window/4))
		if caps.MaxOutputTokens > 0 {
			reserve = min(reserve, caps.MaxOutputTokens)
		}
		req.MaxTokens = &reserve
	}
	budget, _ := llm.AdmitRequest(provider, req)
	return budget
}

// needsCompact reports whether the conversation has grown past the configured
// fraction of the model's context window.
func (a *Agent) needsCompact() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.contextUsedTokensLocked() > int(float64(a.contextWindowLocked())*a.services.cfg.CompactThreshold) || historyAttachmentBytes(a.historyLocked()) > prompt.MaxAttachmentBytes
}

// activeModelLocked is the request model, including a fallback binding.
func (a *Agent) activeModelLocked() string {
	if a.modelsState.activeBinding.model != "" {
		return a.modelsState.activeBinding.model
	}
	if a.services.cfg != nil {
		return a.services.cfg.Model
	}
	return ""
}

func (a *Agent) contextWindowLocked() int {
	window := a.services.cfg.ContextWindowFor(a.activeModelLocked())
	if caps, ok := llm.ProviderCapabilitiesOf(a.modelsState.activeBinding.client); ok && caps.ContextWindow > 0 && (window <= 0 || caps.ContextWindow < window) {
		window = caps.ContextWindow
	}
	return window
}

func historyAttachmentBytes(history []messages.Message) int64 {
	return compaction.HistoryAttachmentBytes(history)
}

// estimateTokens approximates the prompt size of the current history. When the
// provider reported a real prompt-token count (anchored at baselineLen history
// messages by recordUsage), that real number is the base and only the messages
// added since are estimated locally (Codex's BodyAfterPrefix approach) — far
// more accurate than estimating the whole history, and it implicitly accounts
// for the system prompt and tool schemas.
func (a *Agent) estimateTokens() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	base, baseLen := a.turn.tokenBaseline.promptTokens, a.turn.tokenBaseline.historyLen
	if base > 0 && baseLen <= len(a.historyLocked()) {
		for _, m := range a.historyLocked()[baseLen:] {
			base += estimateMessageTokens(m)
		}
		return base
	}
	for _, m := range a.historyLocked() {
		base += estimateMessageTokens(m)
	}
	return base
}

// estimateMessageTokens estimates one history message's token footprint.
func estimateMessageTokens(m messages.Message) int {
	return compaction.EstimateMessageTokens(m)
}

func (a *Agent) applySetModel(cmd protocol.Command, owned ...bool) protocol.Receipt {
	requested := strings.TrimSpace(cmd.Model.Model)
	return a.applySettingsCommand(cmd, func(target *session.Settings) error {
		target.Model = requested
		if effort := cmd.Model.ReasoningEffort; effort != "" {
			target.ReasoningEffort = effort
			target.GenerationOptionsSet = true
		}
		return nil
	}, owned...)
}

func (a *Agent) applyBindingLocked(binding modelBinding) {
	if binding.model != a.modelsState.activeBinding.model {
		a.conversation.modelSwitchMsg = "# Model\nYou have been switched to the model \"" + binding.model + "\". Adjust your responses to its capabilities."
	}
	a.modelsState.setPrimary(binding)
	a.services.cfg.Model = binding.model
	a.services.baseCfg.Model = binding.model
}

func (a *Agent) beginStep() stepRuntime {
	step, _ := a.beginStepChecked()
	return step
}

// beginStepChecked captures the step runtime that becomes visible to the next
// provider request. It holds settingsCommitMu so a step boundary never observes a
// half-applied settings change racing on the command loop.
func (a *Agent) beginStepChecked() (stepRuntime, error) {
	step, err := a.requestStepRuntime()
	if err != nil {
		return stepRuntime{}, err
	}
	if err := a.loadStepExternalContext(&step); err != nil {
		return stepRuntime{}, err
	}
	if len(step.contextMessages) > 0 {
		if err := a.appendHistoryForStep(fmt.Sprintf("step-%d", step.step), step.contextMessages...); err != nil {
			a.releaseStepContext(step)
			return stepRuntime{}, err
		}
		step.history = append(step.history, step.contextMessages...)
		step.contextMessages = nil
	}
	return step, nil
}

func (a *Agent) captureStepOwned() (stepRuntime, error) {
	a.settingsCommitMu.Lock()
	a.mu.Lock()
	closing := a.lifecycle.closing || a.lifecycle.closed
	a.mu.Unlock()
	if closing {
		a.settingsCommitMu.Unlock()
		return stepRuntime{}, errors.New("session is closing")
	}
	step, lease := a.captureStepRuntime()
	step.tools = a.toolDefsSnapshotFromLease(lease)
	if err := a.recordStepTools(&step); err != nil {
		releaseStepLease(step)
		a.clearStepContext(step.turn, step.step)
		a.settingsCommitMu.Unlock()
		return stepRuntime{}, err
	}
	step.goalPrompt = a.goalPrompt()
	step.todoPrompt = a.todoSection()
	a.mu.Lock()
	a.views.toolsTokensEstimate = prompt.EstimateToolsTokens(step.tools)
	a.mu.Unlock()
	a.settingsCommitMu.Unlock()
	return step, nil
}

// captureStepRuntime snapshots the step along with every mutable parent input a
// Task/guardian can inherit, freezing the registry and tool lease at the same
// lock boundary as cfg/provider/history. Registry reads are taken once here so a
// plugin/MCP update during streaming cannot mix a new schema with this step's
// binding.
func (a *Agent) captureStepRuntime() (stepRuntime, *tools.Lease) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sequences.stepSeq++
	a.goal.stepID = ""
	if a.conversation.durable.Goal != nil {
		a.goal.stepID = a.conversation.durable.Goal.ID
	}
	var lease *tools.Lease
	var mcpLease *mcp.StepLease
	if a.services.mcp != nil {
		mcpLease = a.services.mcp.AcquireStep(a.services.registry)
		lease = mcpLease.Tools
	} else if a.services.registry != nil {
		// Capture implementations at the same boundary as cfg/provider/history.
		// The lease remains valid even if a plugin or MCP server replaces its
		// visible name while this request is streaming.
		lease = a.services.registry.Acquire()
	}
	step := stepRuntime{binding: a.modelsState.activeBinding, cfg: cloneConfig(a.services.cfg), history: messages.Clone(a.historyLocked()),
		turn: a.sequences.turnSeq, step: a.sequences.stepSeq, settingsRev: a.sequences.settingsRev, contextRev: a.sequences.contextRev,
		catalogVersion: a.sequences.catalogVersion, sessionID: a.conversation.sessionID, sessionStartAt: a.conversation.createdAt,
		skillStore: a.services.skills, isolated: a.children.childState != nil, modelSwitchMsg: a.conversation.modelSwitchMsg, interruptNote: a.turn.interruptNote, toolLease: lease, mcpLease: mcpLease}
	step.policy = a.services.sandbox.Snapshot()
	var frozenModels *llm.ModelRegistry
	if a.services.models != nil {
		frozenModels = a.services.models.Freeze()
	}
	var registryNames []string
	if lease != nil {
		registryNames = lease.Names()
	}
	a.children.childStep = &childStepSnapshot{
		mcpLease:      mcpLease,
		cfg:           cloneConfig(&step.cfg),
		binding:       step.binding,
		models:        frozenModels,
		registryNames: append([]string(nil), registryNames...),
		toolLease:     lease,
		turn:          step.turn,
		step:          step.step,
		revision:      step.settingsRev,
	}
	a.conversation.modelSwitchMsg = ""
	a.turn.interruptNote = false
	return step, lease
}

// loadStepExternalContext captures the instructions, skill index, and tool
// definitions at the step boundary so a file edit during provider preparation
// cannot change the request after admission. An input-load failure releases the
// frozen state and is reported as a user-retryable stepInputError.
func (a *Agent) loadStepExternalContext(step *stepRuntime) error {
	a.mu.Lock()
	blocked := a.capabilities.capabilityRevoking
	a.mu.Unlock()
	if blocked || execution.CheckEnvironment(step.policy) != nil {
		step.systemBlocks = prompt.SystemBlocks(step.cfg, step.sessionStartAt, step.sessionID, "", "")
		step.loadRuntimeContext("", "", true)
		return nil
	}
	instructions, inputErr := workspace.LoadInstructionsChecked(step.cfg.Workspace, step.policy.ResolveRead)
	if inputErr != nil {
		a.releaseStepContext(*step)
		return &stepInputError{err: fmt.Errorf("load project instructions: %w", inputErr)}
	}
	step.instructions = instructions
	pathRules, inputErr := workspace.LoadPathRulesChecked(step.cfg.Workspace, step.policy.ResolveRead)
	if inputErr != nil {
		a.releaseStepContext(*step)
		return &stepInputError{err: fmt.Errorf("load project rules: %w", inputErr)}
	}
	skillStore := step.skillStore
	if skillStore != nil && !step.isolated {
		home, _ := os.UserHomeDir()
		if inputErr := skillStore.LoadChecked(step.policy.ResolveRead, filepath.Join(home, ".ccdp", "skills"), filepath.Join(step.cfg.Workspace, ".ccdp", "skills")); inputErr != nil {
			a.releaseStepContext(*step)
			return &stepInputError{err: fmt.Errorf("load skills: %w", inputErr)}
		}
		step.skillsSection = skillStore.SkillsSection()
	}
	step.systemBlocks = prompt.SystemBlocks(step.cfg, step.sessionStartAt, step.sessionID, step.instructions, step.skillsSection)
	memory, inputErr := projectMemorySection(step.cfg)
	if inputErr != nil {
		a.releaseStepContext(*step)
		return &stepInputError{err: fmt.Errorf("load project memory: %w", inputErr)}
	}
	rulesSection := workspace.RenderMatchedRules(pathRules, touchedWorkspacePaths(step.cfg.Workspace, step.history))
	step.loadRuntimeContext(memory, rulesSection, false)
	return nil
}

func touchedWorkspacePaths(workspaceRoot string, history []messages.Message) []string {
	absRoot, err := filepath.Abs(workspaceRoot)
	if err != nil {
		return nil
	}
	seen := map[string]bool{}
	var paths []string
	record := func(raw string) {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			return
		}
		var rel string
		if filepath.IsAbs(raw) {
			r, rerr := filepath.Rel(absRoot, raw)
			if rerr != nil || !filepath.IsLocal(r) {
				return
			}
			rel = filepath.ToSlash(r)
		} else {
			cleaned := filepath.Clean(raw)
			if !filepath.IsLocal(cleaned) {
				return
			}
			rel = filepath.ToSlash(cleaned)
		}
		if rel == "." || rel == "" || seen[rel] {
			return
		}
		seen[rel] = true
		paths = append(paths, rel)
	}
	for _, m := range history {
		for _, tc := range m.ToolCalls {
			for _, key := range []string{"file_path", "path", "file"} {
				if p, ok := tc.Arguments[key].(string); ok {
					record(p)
				}
			}
		}
	}
	return paths
}

// releaseStepContext releases a step's frozen lease and clears its child-session
// snapshot once the request has finished or preparation must be rebuilt.
func (a *Agent) releaseStepContext(step stepRuntime) {
	releaseStepLease(step)

	request := stepReleased{turn: step.turn, step: step.step, done: make(chan struct{})}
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

type stepRuntime struct {
	policy          *sandbox.Sandbox
	goalPrompt      string
	todoPrompt      string
	contextMessages []messages.Message
	systemBlocks    []llm.SystemBlock
	skillStore      *skills.Store
	isolated        bool
	binding         modelBinding
	cfg             config.Config
	history         []messages.Message
	turn            uint64
	step            uint64
	settingsRev     uint64
	contextRev      uint64
	catalogVersion  uint64
	sessionID       string
	sessionStartAt  time.Time
	modelSwitchMsg  string
	interruptNote   bool
	instructions    string
	skillsSection   string
	tools           []llm.ToolDef
	toolLease       *tools.Lease
	mcpLease        *mcp.StepLease
}

// stepInputError marks a bounded external prompt input (instructions, skill
// metadata, or a frozen attachment) that cannot be admitted for this request.
// It is a user-retryable input problem, not evidence that the session log is
// corrupt; callers must fail only this turn and leave the persistence gate
// usable for a subsequent fix/retry.
type stepInputError struct{ err error }

func (e *stepInputError) Error() string {
	if e == nil || e.err == nil {
		return "step input is unavailable"
	}
	return e.err.Error()
}

func (e *stepInputError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.err
}

// buildRequestForStep also supports best-effort budget estimates. Provider
// admission uses buildRequestForStepChecked to reject missing frozen images.
func (a *Agent) buildRequestForStep(step stepRuntime) llm.CompletionRequest {
	req, _ := a.buildRequestForStepChecked(step)
	return req
}

func (a *Agent) buildRequestForStepChecked(step stepRuntime) (llm.CompletionRequest, error) {
	history := step.history
	if len(step.contextMessages) > 0 {
		history = append(append([]messages.Message(nil), history...), step.contextMessages...)
	}
	req, err := prompt.Build(step.cfg, step.binding.model, prompt.JoinSystemBlocks(step.systemBlocks), history, step.tools, a.frozenImageBytes)
	req.SystemBlocks = append([]llm.SystemBlock(nil), step.systemBlocks...)
	if err != nil {
		return req, &stepInputError{err: fmt.Errorf("frozen input image: %w", err)}
	}
	return req, nil
}

// toolDefsSnapshotFromLease converts one registry view into provider-neutral wire
// declarations. The discovered/deferred decision is copied before reading the
// registry so the callback never re-enters Agent.mu.
func (a *Agent) toolDefsSnapshotFromLease(lease *tools.Lease) []llm.ToolDef {
	if lease == nil {
		return nil
	}
	a.mu.Lock()
	deferred := make(map[string]bool, len(a.discovery.deferTools))
	for name, value := range a.discovery.deferTools {
		deferred[name] = value
	}
	discovered := make(map[string]bool, len(a.discovery.discovered))
	for name, value := range a.discovery.discovered {
		discovered[name] = value
	}
	a.mu.Unlock()
	a.mu.Lock()
	blocked := a.capabilities.capabilityRevoking
	policy := a.services.sandbox.Snapshot()
	a.mu.Unlock()
	blocked = blocked || execution.CheckEnvironment(policy) != nil
	schemas := lease.SchemasFiltered(func(name string) bool {
		if blocked {
			tool, _ := lease.Get(name)
			_, process := tool.(*tools.ProcessTool)
			if !controlTool(tool, nil) && !process {
				return false
			}
		}

		if a.children.childState != nil && a.children.childState.allowed != nil && !a.children.childState.allowed[name] {
			return false
		}
		if discovered[name] {
			return true
		}
		if deferred[name] {
			return false
		}
		if protocol.IsMCPToolName(name) {
			tool, _ := lease.Get(name)
			return mcp.IsExaSearch(tool)
		}
		return true
	})
	defs := make([]llm.ToolDef, 0, len(schemas))
	for _, schema := range schemas {
		fn, ok := schema["function"].(map[string]any)
		if !ok {
			continue
		}
		name, _ := fn["name"].(string)
		description, _ := fn["description"].(string)
		parameters, _ := fn["parameters"].(map[string]any)
		if name == "" {
			continue
		}
		tool, _ := lease.Get(name)
		if blocked {
			if _, process := tool.(*tools.ProcessTool); process {
				parameters = cloneMap(parameters)
				if properties, ok := parameters["properties"].(map[string]any); ok {
					if action, ok := properties["action"].(map[string]any); ok {
						action["enum"] = []any{"read", "wait", "stop"}
					}
				}
			}
		}
		if _, codeEnabled := lease.Get("RunCode"); codeEnabled {
			if def, ok := lease.Definition(name); ok && def.OutputSchema != nil {
				description += "\nRunCode result.data: " + prompt.OutputShape(def.OutputSchema)
			}
		}
		defs = append(defs, llm.ToolDef{Type: "function", Function: llm.FuncDef{
			Name: name, Description: description, Parameters: cloneMap(parameters),
		}})
	}
	return defs
}

// executeToolCallsForStep runs the batch of tool calls admitted this step and
// returns them in call order with any events deferred while they were in
// flight. A reply cut off by the token limit never executes its "salvaged" but
// incomplete calls; those are returned as errors so the model re-issues them.
func (a *Agent) executeToolCallsForStep(calls []messages.ToolCall, step stepRuntime, res llm.StreamResult, reads []*earlyRead) ([]tooling.Result, []protocol.EventView, error) {
	a.mu.Lock()
	a.views.deferToolEvents = true
	a.views.deferredToolEvents = nil
	a.mu.Unlock()
	journal := toolJournalContextForStep(step)
	journal.reads = reads
	var results []tooling.Result
	var err error
	if res.FinishReason == "length" && len(calls) > 0 {
		a.emitStatus("reply truncated by the token limit — voiding %d incomplete tool call(s)", len(calls))
		results = make([]tooling.Result, len(calls))
		for i, tc := range calls {
			out := "not executed: the assistant message hit the token limit before this tool call finished streaming, " +
				"so its arguments may be incomplete. Re-issue the tool call with the full arguments."
			results[i] = tooling.Result{Output: out, IsError: true}
			if err := a.finishUnexecutedToolWithStatus(withToolCallIndex(journal, i), tc, out, true, "denied"); err != nil {
				results[i].Output = "session persistence failed: " + err.Error()
			}
			results[i].Status = "denied"
			a.emit(toolEvent(tc, "denied", "voided (message truncated)"))
		}
		_, err = a.projectToolResults(journal, calls, results)
	} else {
		results, err = a.dispatchToolsForContext(calls, journal)
	}
	a.mu.Lock()
	a.views.deferToolEvents = false
	deferredToolEvents := append([]protocol.EventView(nil), a.views.deferredToolEvents...)
	a.views.deferredToolEvents = nil
	a.mu.Unlock()
	return results, deferredToolEvents, err
}
