package agent

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"ccdp/internal/events"
	"ccdp/internal/llm"
	"ccdp/internal/messages"
	"ccdp/internal/protocol"
	"ccdp/internal/session"
)

// requestCompleted contains only the immutable accounting input. Provider
// content and tool calls stay with the worker; their estimate is frozen here.
// This reliable message outlives the request's execution context.
type requestCompleted struct {
	attempt       requestAttempt
	usage         llm.StreamResult
	callErr       error
	goalTokens    int64
	goalEstimated bool
	result        chan requestSettlementResult
}

func (requestCompleted) ownerControlMessage() {}

type requestSettlement struct {
	attempt     session.Attempt
	manifest    session.RequestManifest
	usage       protocol.UsageSnapshot
	applied     bool
	goalChanged bool
}
type requestSettlementResult struct {
	settlement requestSettlement
	err        error
}

func (a *Agent) finishRequestAttempt(attempt requestAttempt, result llm.StreamResult, callErr error) error {
	if a == nil {
		return errors.New("agent: nil agent")
	}
	tokens, estimated := goalAttemptTokens(attempt.estimatedInput, result)
	if llm.RejectedBeforeExecution(callErr) {
		tokens, estimated = 0, false
	}
	completed := requestCompleted{
		attempt: requestAttempt{AttemptID: attempt.AttemptID, RequestID: attempt.RequestID, apiKey: attempt.apiKey, historyLen: attempt.historyLen},
		usage:   llm.StreamResult{PromptTokens: result.PromptTokens, CompletionTok: result.CompletionTok, CachedTokens: result.CachedTokens, CacheReported: result.CacheReported},
		callErr: callErr, goalTokens: tokens, goalEstimated: estimated,
		result: make(chan requestSettlementResult, 1),
	}
	var settled requestSettlement
	var err error

	a.ensureRun()
	select {
	case a.owner.control <- completed:
	case <-a.owner.done:
		return session.ErrClosed
	}
	select {
	case outcome := <-completed.result:
		settled, err = outcome.settlement, outcome.err
	case <-a.owner.done:
		return session.ErrClosed
	}

	if err != nil {
		return err
	}
	// Cross-session accounting and arbitrary plugin callbacks run outside the
	// owner. A subscriber may synchronously Submit back into this session.
	if err := a.accountDescendantAttempt(settled.attempt); err != nil {
		return err
	}
	if settled.goalChanged {
		a.publishGoal()
	}
	if attempt.goalOwner != nil && attempt.goalOwner != a {
		if err := attempt.goalOwner.accountGoalFinished(settled.manifest, settled.attempt, true); err != nil {
			return err
		}
	}
	if settled.applied && a.services.evbus != nil {
		a.services.evbus.Emit(events.TopicUsageUpdated, events.UsageEvent{
			InputTokens: settled.usage.InputTokens, OutputTokens: settled.usage.OutputTokens,
			TurnCount: settled.usage.TurnCount,
		})
	}
	return nil
}

func (a *Agent) settleRequestCompleted(completed requestCompleted) (requestSettlement, error) {
	attempt, result, callErr := completed.attempt, completed.usage, completed.callErr
	if a == nil {
		return requestSettlement{}, errors.New("agent: nil agent")
	}
	if strings.TrimSpace(attempt.AttemptID) == "" || strings.TrimSpace(attempt.RequestID) == "" {
		return requestSettlement{}, a.poisonRequestJournal(errors.New("agent: request attempt identity is required"))
	}
	if result.PromptTokens < 0 || result.CompletionTok < 0 || result.CachedTokens < 0 {
		return requestSettlement{}, a.poisonRequestJournal(errors.New("agent: provider usage must not be negative"))
	}
	if err := a.persistenceFailure(); err != nil {
		return requestSettlement{}, err
	}
	p := a.persistenceHandle()
	if p == nil {
		err := a.poisonRequestJournal(errors.New("agent: session persistence is unavailable"))
		return requestSettlement{}, err
	}
	manifest, err := p.CommittedRequestManifest(attempt.RequestID)
	if err != nil {
		err = a.poisonRequestJournal(err)
		return requestSettlement{}, err
	}
	if manifest.SessionID != "" && p.Identity() != "" && manifest.SessionID != p.Identity() {
		err := a.poisonRequestJournal(errors.New("agent: prepared request session mismatch"))
		return requestSettlement{}, err
	}
	inputTokens, outputTokens, cachedTokens := result.PromptTokens, result.CompletionTok, result.CachedTokens
	outcome := "success"
	if callErr != nil {
		if isRequestContextAbort(callErr) {
			outcome = "cancelled"
		} else {
			outcome = "error"
		}
	}
	cache := protocol.CacheStats{Tracking: true, InputTokens: inputTokens}
	if result.CacheReported && cachedTokens >= 0 && cachedTokens <= inputTokens {
		cache.CachedTokens = cachedTokens
		cache.ReportedInputTokens = inputTokens
	}
	usage := session.Usage{
		Cache:       cache,
		InputTokens: int64(inputTokens), OutputTokens: int64(outputTokens),
		CachedTokens: int64(cachedTokens), TotalTokens: int64(inputTokens) + int64(outputTokens),
		TurnCount: 1,
	}
	a.mu.Lock()
	currentUsage := a.runtimeUsageLocked()
	a.mu.Unlock()
	goalTokens, goalEstimated := completed.goalTokens, completed.goalEstimated
	finishedAt := time.Now().UTC()
	attemptEvent := session.AttemptFinished{Attempt: session.Attempt{
		GoalTokens: goalTokens, GoalTokensEstimated: goalEstimated,
		AttemptID: attempt.AttemptID, RequestID: attempt.RequestID,
		SessionID: manifest.SessionID, TurnID: manifest.TurnID,
		StepID: manifest.StepID, Purpose: manifest.Purpose,
		Provider: manifest.Provider, Model: manifest.Model,
		Endpoint: manifest.Endpoint, Outcome: outcome,
		Error: safeAttemptError(callErr, attempt.apiKey, manifest.Endpoint),
		Usage: usage, FinishedAt: finishedAt,
	}}
	if prior, ok := p.Writer.CompletedAttempt(attempt.RequestID); ok {
		retry := attemptEvent.Attempt
		retry.FinishedAt = prior.FinishedAt
		if retry != prior {
			return requestSettlement{}, a.poisonRequestJournal(errors.New("agent: request already settled with different data"))
		}
		return requestSettlement{attempt: prior, manifest: manifest, usage: currentUsage}, nil
	}
	candidate, err := addRuntimeUsage(currentUsage, usage, true)
	if err != nil {
		return requestSettlement{}, a.poisonRequestJournal(err)
	}
	absolute := session.Usage{
		InputTokens: int64(candidate.InputTokens), OutputTokens: int64(candidate.OutputTokens),
		CachedTokens: int64(candidate.CachedTokens), Cache: candidate.Cache, TotalTokens: int64(candidate.InputTokens + candidate.OutputTokens),
		TurnCount: int64(candidate.TurnCount),
	}
	revision := uint64(p.CurrentCursor() + 1)
	facts := []session.Event{attemptEvent, session.UsageChanged{Revision: revision, Usage: absolute}}
	var goalFact *session.GoalChanged
	if manifest.GoalSessionID == a.conversation.sessionID && manifest.GoalID != "" {
		goalFact, err = a.prepareGoalAccountingLocked(manifest, attemptEvent.Attempt)
		if err != nil {
			return requestSettlement{}, a.poisonRequestJournal(err)
		}
		if goalFact != nil {
			facts = append(facts, *goalFact)
		}
	}
	if _, err := p.Commit(session.Batch{
		TransactionID: "attempt-finished-" + attempt.AttemptID,
		Events:        facts,
	}); err != nil {
		err = a.poisonRequestJournal(fmt.Errorf("agent: persist AttemptFinished: %w", err))
		return requestSettlement{}, err
	}
	if goalFact != nil {
		a.applyGoalAccounting(*goalFact)
	}
	a.mu.Lock()
	// Main requests establish the same prompt-token baseline the old usage
	// path established. Guardian/sub-agent callers can retain their separate
	// history baseline by using their own purpose.
	if callErr == nil && (manifest.Purpose == "main" || manifest.Purpose == "chat" || manifest.Purpose == "completion" || manifest.Purpose == "task" || manifest.Purpose == "guardian") {
		a.turnMemory.tokenBaseline.promptTokens = inputTokens
		a.turnMemory.tokenBaseline.historyLen = attempt.historyLen
	}
	a.mu.Unlock()
	// Publish the committed projection before returning to the worker, which
	// performs cross-session transfers and invokes arbitrary plugin callbacks.
	a.emit(protocol.EventView{Kind: protocol.EventUsage, Usage: &candidate})
	return requestSettlement{applied: true, attempt: attemptEvent.Attempt, manifest: manifest, usage: candidate, goalChanged: goalFact != nil}, nil
}

type accountingAttempt struct {
	manifest  session.RequestManifest
	attempt   session.Attempt
	recovered bool
}

// RequestPrepared and AttemptFinished are the accounting lifecycle for both
// token accounting and goal budgets. Recovery must include requests whose provider outcome
// was never committed, using the upper bound captured before execution.
func (a *Agent) requestAccountingAttempts(id string, records []session.Record, include func(session.RequestManifest) bool) ([]accountingAttempt, error) {
	manifests := map[string]session.RequestManifest{}
	finished := map[string]bool{}
	var order []string
	for _, record := range records {
		switch fact := session.EventPointer(record.Event).(type) {
		case *session.RequestPrepared:
			if fact.Manifest.SessionID == id {
				if _, exists := manifests[fact.Manifest.RequestID]; !exists {
					order = append(order, fact.Manifest.RequestID)
				}
				manifests[fact.Manifest.RequestID] = fact.Manifest
			}
		case *session.AttemptFinished:
			finished[fact.Attempt.RequestID] = true
		}
	}
	var attempts []accountingAttempt
	for _, record := range records {
		if fact, ok := session.EventPointer(record.Event).(*session.AttemptFinished); ok {
			manifest := manifests[fact.Attempt.RequestID]
			if include == nil || include(manifest) {
				attempts = append(attempts, accountingAttempt{manifest: manifest, attempt: fact.Attempt})
			}
		}
	}
	for _, requestID := range order {
		manifest := manifests[requestID]
		if finished[requestID] || include != nil && !include(manifest) || a.requestAdmittedInProcess(id, requestID) {
			continue
		}
		if manifest.ReservedUsage == nil {
			return nil, fmt.Errorf("request %s in session %s has unknown usage and no durable settlement bound", requestID, id)
		}
		usage := *manifest.ReservedUsage
		usage.Cache = protocol.CacheStats{Tracking: true, InputTokens: int(usage.InputTokens)}
		usage.TurnCount = 1
		attempts = append(attempts, accountingAttempt{manifest: manifest, recovered: true, attempt: session.Attempt{
			AttemptID: messages.StableID("recovered", []string{id, requestID}), RequestID: requestID,
			SessionID: id, TurnID: manifest.TurnID, StepID: manifest.StepID, Purpose: manifest.Purpose,
			Provider: manifest.Provider, Model: manifest.Model, Endpoint: manifest.Endpoint,
			Outcome: "unknown", Error: "process ended before provider usage was committed; settled at the reserved upper bound",
			Usage: usage, UsageEstimated: true, GoalTokens: usage.TotalTokens, GoalTokensEstimated: true,
		}})
	}
	return attempts, nil
}

// Only the current writer knows which requests belong to this process. A
// child's log can be read during a live goal resume, so consult its writer too.
func (a *Agent) requestAdmittedInProcess(sessionID, requestID string) bool {
	var owner interface{ RequestAdmitted(string) bool } = a
	if sessionID != a.conversation.sessionID {
		if a.services.supervisor == nil {
			return false
		}
		run := a.services.supervisor.directory.Current(protocol.SessionID(sessionID))
		if run == nil {
			return false
		}
		run.mu.Lock()
		owner = run.agent
		run.mu.Unlock()
		if owner == nil {
			return false
		}
	}
	return owner.RequestAdmitted(requestID)
}

// Root-local unknown attempts commit their completion, usage and goal charge
// together. Descendants transfer the same stable recovery ID through existing
// shared usage/goal accounting and can commit it locally if later reopened.
func (a *Agent) accountRecoveredOwnAttempt(entry accountingAttempt) error {
	p := a.persistenceHandle()
	if p == nil {
		return errors.New("request recovery persistence unavailable")
	}
	if p.RequestFinished(entry.attempt.RequestID) || p.RequestAdmitted(entry.attempt.RequestID) {
		return nil
	}
	a.mu.Lock()
	u := a.runtimeUsageLocked()
	a.mu.Unlock()
	charge := entry.attempt.Usage
	charge.TurnCount = 1
	u, err := addRuntimeUsage(u, charge, true)
	if err != nil {
		return a.poisonRequestJournal(err)
	}
	entry.attempt.FinishedAt = time.Now().UTC()
	goalFact, err := a.prepareGoalAccountingLocked(entry.manifest, entry.attempt)
	if err != nil {
		return a.poisonRequestJournal(err)
	}
	facts := []session.Event{session.AttemptFinished{Attempt: entry.attempt}, session.UsageChanged{Usage: session.Usage{
		InputTokens: int64(u.InputTokens), OutputTokens: int64(u.OutputTokens), CachedTokens: int64(u.CachedTokens),
		TotalTokens: int64(u.InputTokens) + int64(u.OutputTokens), Cache: u.Cache, TurnCount: int64(u.TurnCount),
	}}}
	if goalFact != nil {
		facts = append(facts, *goalFact)
	}
	if _, err := p.CommitEvents("recover-request-"+entry.attempt.RequestID, facts...); err != nil {
		return a.poisonRequestJournal(err)
	}
	if goalFact != nil {
		a.applyGoalAccounting(*goalFact)
	}
	a.mu.Lock()
	a.mu.Unlock()
	a.emit(protocol.EventView{Kind: protocol.EventUsage, Usage: &u})
	a.emitStatus("recovered request %s; token usage estimated conservatively for %d input and %d output tokens", entry.attempt.RequestID, charge.InputTokens, charge.OutputTokens)
	return nil
}
