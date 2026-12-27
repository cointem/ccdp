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

	"ccdp/internal/events"
	"ccdp/internal/hooks"
	"ccdp/internal/llm"
	"ccdp/internal/messages"
	"ccdp/internal/protocol"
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
	a.conversation.goalTurnCalls = 0
	a.conversation.goalTurnSucceededTool = false
	a.conversation.goalTurnFailedExec = false
	a.conversation.turnGoalID = ""
	if a.conversation.durable.Goal != nil && a.conversation.durable.Goal.Status == protocol.GoalActive {
		a.conversation.turnGoalID = a.conversation.durable.Goal.ID
	}
	a.decisions.approvalCache = map[string]bool{}
	a.budget.outputBudget, a.turnMemory.guardianUses = 0, 0
	a.restorePrimaryBindingLocked()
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
		a.services.supervisor.cancelDelegated(a)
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
	if input.historyNotificationPending {
		a.services.evbus.Emit(events.TopicMessageAdded, events.MessageEvent{Role: string(userMessage.Role), Content: userMessage.Content})
	}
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
		if outcome.action == stepWait && a.children.childState == nil {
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
	a.restorePrimaryBindingLocked()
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
