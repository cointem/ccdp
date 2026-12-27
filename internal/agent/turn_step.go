package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"ccdp/internal/compaction"
	"ccdp/internal/events"
	"ccdp/internal/llm"
	"ccdp/internal/messages"
	"ccdp/internal/protocol"
	"ccdp/internal/sessionview"
	"ccdp/internal/tooling"
	"ccdp/internal/tools"
)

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
		if !state.attachmentsChecked && step.cfg.SupportsImagesFor(step.binding.model) && historyAttachmentBytes(step.history) > maxAttachmentBytes {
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
		for i, result := range results {
			message := messages.NewToolResult(calls[i], result.Output, result.IsError)
			a.services.evbus.Emit(events.TopicMessageAdded, events.MessageEvent{Role: string(message.Role), Content: message.Content})
		}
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
		sessionID: a.conversation.sessionID, sessionStartAt: a.conversation.sessionStartAt,
		skillStore: a.services.skills, isolated: a.children.childState != nil,
		modelSwitchMsg: a.conversation.modelSwitchMsg, interruptNote: a.turnMemory.interruptNote}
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
	return window > 0 && budget.TotalTokens > int(float64(window)*threshold) || attachments > maxAttachmentBytes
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
				req.Messages[i].Content = renderToolOutput(cleaned[j])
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
	return window > 0 && budget.TotalTokens <= int(float64(window)*threshold) && historyAttachmentBytes(cleaned) <= maxAttachmentBytes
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
	return a.contextUsedTokensLocked() > int(float64(a.contextWindowLocked())*a.services.cfg.CompactThreshold) || historyAttachmentBytes(a.historyLocked()) > maxAttachmentBytes
}

// activeModelLocked is the request model, including a fallback binding.
func (a *Agent) activeModelLocked() string {
	if a.modelsState.activeBinding.model != "" {
		return a.modelsState.activeBinding.model
	}
	if a.modelsState.activeModel != "" {
		return a.modelsState.activeModel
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
	base, baseLen := a.turnMemory.tokenBaseline.promptTokens, a.turnMemory.tokenBaseline.historyLen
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
