package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"ccdp/internal/messages"
	"ccdp/internal/permissions"
	"ccdp/internal/protocol"
	"ccdp/internal/session"
	"ccdp/internal/supervision"
)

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
