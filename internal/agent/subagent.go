package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"ccdp/internal/protocol"
	"ccdp/internal/session"
	"ccdp/internal/supervision"
	"ccdp/internal/tools"
)

// childTask is the supervisor's internal launch specification. It is not a tool
// schema; review and guardian use internal delivery and system-prompt settings.
type childTask struct {
	Role          string
	WorkspaceMode string
	ContextMode   string
	Name          string
	WaitPolicy    string
	Description   string
	SystemPrompt  string
}

// SubagentDefaultSystem is the default system prompt for a task child. Child
// sessions do not reload project instructions; the parent already froze the
// effective configuration and the child constructor appends the usual
// workspace/runtime context.
const SubagentDefaultSystem = `Complete the task assigned by your parent within your inherited permissions.
Use the conversation history as background and verify current files before editing.
Coordinate with your parent via SendMessage when a discovery or blocker affects its work.
Your final answer is delivered automatically. Summarize the outcome, changed paths,
verification and any unfinished work. Only report actions you performed.`

func (a *Agent) spawnAgent(request tools.SpawnAgentRequest, callID string) (protocol.AgentReceipt, error) {
	if a.children.childState != nil {
		return protocol.AgentReceipt{}, errors.New("nested delegation is not available")
	}
	task := childTask{Description: request.Task, Name: request.Name, Role: request.Role, WorkspaceMode: request.Workspace, ContextMode: request.Context, WaitPolicy: "notify"}
	r, err := a.services.supervisor.launch(a, parentTurnContext(a), task, childPurposeTask, callID)
	if err != nil {
		return protocol.AgentReceipt{}, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return protocol.AgentReceipt{AgentID: r.fact.Child.SessionID, Status: "accepted"}, nil
}

// Guardian is an internal synchronous inspection, driven by the same supervisor.
func (a *Agent) runGuardianChild(ctx context.Context, description string) (string, error) {
	if a.children.childState != nil {
		return "", errors.New("nested guardian is not available")
	}
	if ctx == nil {
		ctx = parentTurnContext(a)
	}
	r, err := a.services.supervisor.launch(a, ctx, childTask{Description: description, SystemPrompt: GuardianSystem}, childPurposeGuardian, "")
	if err != nil {
		return "", err
	}
	<-r.done
	if err := a.persistenceFailure(); err != nil {
		return "", &guardianBoundaryError{fmt.Errorf("guardian outcome persistence failed: %w", err)}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.executionBoundaryErr != nil {
		return "", &guardianBoundaryError{r.executionBoundaryErr}
	}
	return r.fact.Child.Run.Output, r.err
}

func childControlTool(name string) bool {
	switch name {
	case "SpawnAgent", "FollowupAgent", "StopAgent", "ListAgents", "ReadAgent", "WaitAgent":
		return true
	}
	return false
}

func childMessageTool(tool tools.Tool) bool {
	t, ok := tool.(*tools.AgentTool)
	return ok && t.Name() == "SendMessage"
}

// The supervisor's durable run record temporarily owns mail while no child
// runtime owns its inbox. Admission on startup transfers it using the same ID.
// Caller holds r.mu and must unlock before waiting on the returned reply.
// A nil reply means the message was already queued.
func enqueueDormantMessageLocked(r *managedRun, id protocol.CommandID, text string, strategy protocol.InputStrategy) (<-chan error, error) {
	for _, input := range r.fact.PendingMessages {
		if input.ID == protocol.InputID(id) {
			if input.Text != text || input.Strategy != strategy {
				return nil, errors.New("message id reused")
			}
			return nil, nil
		}
	}
	if len(r.fact.PendingMessages) >= 64 {
		return nil, errors.New("child mailbox full; continue the child before sending more")
	}
	r.fact.PendingMessages = append(r.fact.PendingMessages, protocol.InputView{ID: protocol.InputID(id), Text: text, Strategy: strategy, State: "queued", CreatedAt: time.Now().UTC()})
	return enqueueRunRecordLocked(r, "mail-"+string(id)), nil
}

func persistQueuedChildInput(r *managedRun, id protocol.CommandID, reply <-chan error) error {
	if reply == nil {
		return nil
	}
	if err := r.parent.waitChildRecord(reply); err != nil {
		r.mu.Lock()
		defer r.mu.Unlock()
		for i, input := range r.fact.PendingMessages {
			if input.ID == protocol.InputID(id) {
				r.fact.PendingMessages = append(r.fact.PendingMessages[:i:i], r.fact.PendingMessages[i+1:]...)
				break
			}
		}
		return err
	}
	return nil
}

func (s *SessionSupervisor) flushChildMessages(ctx context.Context, r *managedRun, child supervision.ChildRuntime) error {
	for {
		r.mu.Lock()
		if len(r.fact.PendingMessages) == 0 {
			r.mu.Unlock()
			return nil
		}
		input := r.fact.PendingMessages[0]
		if input.Strategy == protocol.InputSteer && !r.inputStarted {
			r.mu.Unlock()
			return nil
		}
		r.mu.Unlock()
		cmd := protocol.NewSubmitInput(protocol.CommandID(input.ID), protocol.SessionID(child.SessionID()), input.ID, input.Text, input.Strategy)
		var receipt protocol.Receipt
		var submitErr error
		if input.Strategy == protocol.InputSteer {
			receipt, submitErr = child.Submit(ctx, cmd)
		} else {
			receipt, submitErr = child.AdmitMessage(cmd)
		}
		if submitErr != nil {
			return submitErr
		}
		if receipt.Rejected() {
			return fmt.Errorf("child mailbox admission: %v", receipt.Error)
		}
		r.mu.Lock()
		// Another delivery may already have acknowledged this stable input.
		// Never remove a newer message based on a delayed acknowledgement.
		if len(r.fact.PendingMessages) == 0 || r.fact.PendingMessages[0].ID != input.ID {
			r.mu.Unlock()
			continue
		}
		pending := r.fact.PendingMessages
		r.fact.PendingMessages = pending[1:]
		reply := enqueueRunRecordLocked(r, "mail-delivered-"+string(input.ID))
		r.mu.Unlock()
		if err := r.parent.waitChildRecord(reply); err != nil {
			r.mu.Lock()
			r.fact.PendingMessages = append([]protocol.InputView{input}, r.fact.PendingMessages...)
			r.mu.Unlock()
			return err
		}
		s.publishChildOutcome(r)
	}
}

// Reserve workspace-changing workflows against queued/running shared workers.
// Child admission uses the same supervisor lock. No file ownership service is
// introduced: this protects harness workflows, not arbitrary concurrent shells.
func (a *Agent) reserveWorkspaceMutation() (func(), error) {
	s := a.services.supervisor
	if s == nil {
		return func() {}, nil
	}
	return s.directory.ReserveWorkspace()
}

func hasTurnStartingInput(inputs []protocol.InputView) bool {
	for _, input := range inputs {
		if input.Strategy != protocol.InputMessage {
			return true
		}
	}
	return false
}

// Caller holds a.mu.
func (a *Agent) hasTurnStartingInputLocked() bool {
	return hasTurnStartingInput(a.conversation.durable.PendingInputViews())
}

func (a *Agent) consumeAgentMessages() error {
	for {
		_, ok, err := a.claimPendingInputAndAppend(fmt.Sprintf("turn-%d", a.currentTurnSeq()), protocol.InputMessage)
		if err != nil {
			return err
		}
		if !ok {
			return nil
		}
		// InputQueued already projected a collaboration cell. Consuming it must
		// not echo it as another user message.
	}
}

// The source identity and authority come from the calling runtime, never the
// message body. Only a parent/child edge is an addressable conversation.
func (a *Agent) sendAgentMessage(ctx context.Context, id protocol.CommandID, target, text string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if strings.TrimSpace(text) == "" || len(text) > 32<<10 {
		return errors.New("message must contain 1..32768 bytes")
	}
	if a.services.supervisor == nil {
		return errors.New("agent messaging unavailable")
	}
	sender := a.conversation.sessionID
	body := protocol.EncodeCollaboration(protocol.CollaborationMessage{Kind: "message", AgentID: protocol.SessionID(sender), Text: text})
	var recipient interface {
		SessionID() string
		AdmitMessage(protocol.Command) (protocol.Receipt, error)
	}
	if a.children.childState != nil {
		if !isTaskChild(a.children.childState.purpose) || target != "parent" {
			return errors.New("children may message only parent")
		}
		r, err := a.services.supervisor.lookup(protocol.SessionID(a.conversation.sessionID))
		if err != nil {
			return err
		}
		recipient = r.parent
	} else {
		// Persist the parent's outbox before crossing into the child. No
		// directory/run lock may be held while waiting on another owner.
	retryMailbox:
		a.services.supervisor.publicationMu.Lock()
		r := a.services.supervisor.directory.Current(protocol.SessionID(target))
		if r == nil {
			a.services.supervisor.publicationMu.Unlock()
			return errors.New("unknown child session")
		}
		r.mu.Lock()
		if pending := r.handoff; pending != nil {
			r.mu.Unlock()
			a.services.supervisor.publicationMu.Unlock()
			select {
			case <-pending:
				goto retryMailbox
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if r.parent != a || !isTaskChild(r.fact.Child.Purpose) {
			r.mu.Unlock()
			a.services.supervisor.publicationMu.Unlock()
			return errors.New("message target is not your task child")
		}
		a.services.supervisor.publicationMu.Unlock()
		reply, err := enqueueDormantMessageLocked(r, id, body, protocol.InputMessage)
		r.mu.Unlock()
		if err != nil {
			return err
		}
		if reply != nil {
			if err := persistQueuedChildInput(r, id, reply); err != nil {
				return err
			}
			a.services.supervisor.publishChildOutcome(r)
		}
		r.mu.Lock()
		child := r.agent
		running := r.fact.Child.Run.Status == "running"
		r.mu.Unlock()
		if child != nil && running {
			// A concurrent finish may close the child's inbox. The durable
			// parent outbox retains the message for its next continuation.
			_ = a.services.supervisor.flushChildMessages(ctx, r, child)
		}
		return nil
	}
	cmd := protocol.NewSubmitInput(id, protocol.SessionID(recipient.SessionID()), protocol.InputID(id), body, protocol.InputMessage)
	// Mail uses the reliable control lane even during settings preparation.
	// InputMessage never starts a model turn.
	receipt, admitErr := recipient.AdmitMessage(cmd)
	if admitErr != nil {
		return admitErr
	}
	if receipt.Rejected() {
		return fmt.Errorf("message rejected: %v", receipt.Error)
	}
	return nil
}

// AdmitMessage is the narrow mailbox capability used during cross-session
// settlement. It cannot start a turn or accept arbitrary control commands.
func (a *Agent) AdmitMessage(cmd protocol.Command) (protocol.Receipt, error) {
	normalized, err := cmd.Normalize()
	if err != nil {
		return protocol.Receipt{}, err
	}
	if normalized.Type != protocol.CommandSubmitInput || normalized.Input == nil || normalized.Input.Strategy != protocol.InputMessage || normalized.SessionID != protocol.SessionID(a.SessionID()) {
		return protocol.Receipt{}, errors.New("mailbox admission requires a message addressed to this session")
	}
	return a.admitInputFromWorker(normalized)
}

// mailboxAdmission bypasses ordinary command deferral, so a child reporting
// during a settings drain cannot deadlock the parent waiting for that child.
type mailboxAdmission struct {
	command protocol.Command
	result  chan protocol.Receipt
}

func (mailboxAdmission) ownerControlMessage() {}

func (a *Agent) admitInputFromWorker(normalized protocol.Command) (protocol.Receipt, error) {
	a.ensureRun()
	request := mailboxAdmission{command: normalized, result: make(chan protocol.Receipt, 1)}
	select {
	case a.owner.control <- request:
	case <-a.owner.done:
		return protocol.Receipt{}, session.ErrClosed
	}
	select {
	case receipt := <-request.result:
		return receipt, nil
	case <-a.owner.done:
		return protocol.Receipt{}, session.ErrClosed
	}
}

// Ordinary delegated work belongs to its parent task, not a detached job.
// Capture the runs under the directory lock so cancellation cannot target a
// subsequent follow-up which reuses the same agent identity.
func (s *SessionSupervisor) cancelDelegated(parent *Agent) {
	for _, run := range s.directory.Children() {
		if run.parent != parent {
			continue
		}
		run.mu.Lock()
		if run.fact.Child.Run.WaitPolicy == "notify" && run.fact.Child.Run.Active() && run.cancel != nil {
			run.cancel()
		}
		run.mu.Unlock()
	}
}

// Broadcast generation guarded by Agent.mu. Subscribe before checking state:
// an event arriving during the check closes this generation, so no wake is lost.
func (a *Agent) signalAgentActivityLocked() {
	if a.inbox.agentActivity != nil {
		close(a.inbox.agentActivity)
	}
	a.inbox.agentActivity = make(chan struct{})
}

func (a *Agent) hasPendingSteerLocked() bool {
	userHeadSeen := false
	for _, input := range a.conversation.durable.PendingInputViews() {
		if input.Strategy == protocol.InputMessage {
			continue
		}
		if !userHeadSeen && input.Strategy == protocol.InputSteer {
			return true
		}
		userHeadSeen = true
	}
	return false
}

func (a *Agent) steerWake() (bool, <-chan struct{}) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.hasPendingSteerLocked() {
		return true, nil
	}
	if a.inbox.agentActivity == nil {
		a.inbox.agentActivity = make(chan struct{})
	}
	return false, a.inbox.agentActivity
}

func (a *Agent) currentTurnIDLocked() string {
	if a.sequences.turnSeq == 0 {
		return ""
	}
	return fmt.Sprintf("turn-%d", a.sequences.turnSeq)
}

func (a *Agent) hasTurnWaitingOrPendingProcesses() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.conversation.durable.PendingProcessResults()) > 0 ||
		a.conversation.durable.HasTurnWaitingProcesses(a.currentTurnIDLocked())
}

func (a *Agent) waitAgentEvent(ctx context.Context) (string, error) {
	var waitingPhase protocol.RuntimePhase
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		a.mu.Lock()
		if a.inbox.agentActivity == nil {
			a.inbox.agentActivity = make(chan struct{})
		}
		changed := a.inbox.agentActivity
		userHeadSeen := false
		for _, input := range a.conversation.durable.PendingInputViews() {
			if input.Strategy == protocol.InputMessage {
				a.mu.Unlock()
				return "collaboration", nil
			}
			if !userHeadSeen && input.Strategy == protocol.InputSteer {
				a.mu.Unlock()
				return "user_input", nil
			}
			userHeadSeen = true
		}
		if len(a.conversation.durable.PendingProcessResults()) > 0 {
			a.mu.Unlock()
			return "process_completed", nil
		}
		waitingProcesses := a.conversation.durable.HasTurnWaitingProcesses(a.currentTurnIDLocked())
		a.mu.Unlock()
		if err := a.persistenceFailure(); err != nil {
			return "", err
		}
		activeAgents := false
		if a.services.supervisor != nil {
			rows, err := a.services.supervisor.ListChildren(ctx)
			if err != nil {
				return "", err
			}
			for _, row := range rows {
				if row.ParentSessionID != protocol.SessionID(a.conversation.sessionID) || row.Run.WaitPolicy != "notify" {
					continue
				}
				activeAgents = activeAgents || row.Run.Active() || row.DeliveryPending
				interactionID := ""
				if row.Approval != nil {
					interactionID = "approval:" + row.Approval.ID
				}
				if row.Question != nil {
					interactionID = "question:" + row.Question.ID
				}
				if interactionID != "" {
					a.mu.Lock()
					if a.inbox.agentAttention == nil {
						a.inbox.agentAttention = map[protocol.SessionID]string{}
					}
					fresh := a.inbox.agentAttention[row.SessionID] != interactionID
					a.inbox.agentAttention[row.SessionID] = interactionID
					a.mu.Unlock()
					if fresh {
						return "attention", nil
					}
				}
			}
		}
		if !activeAgents && !waitingProcesses {
			// A completion may have arrived after the inbox check.
			select {
			case <-changed:
				continue
			default:
				return "no_pending_work", nil
			}
		}
		nextPhase := protocol.PhaseWaitingProcesses
		if activeAgents {
			nextPhase = protocol.PhaseWaitingAgents
		}
		if waitingPhase != nextPhase {
			a.setPhase(nextPhase)
			waitingPhase = nextPhase
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-changed:
		}
	}
}
