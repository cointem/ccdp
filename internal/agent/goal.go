package agent

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"ccdp/internal/goal"
	"ccdp/internal/messages"
	"ccdp/internal/protocol"
	"ccdp/internal/session"
	"ccdp/internal/tooling"
)

// Goal mutations use the existing persistence barrier. There is one owner and
// one scheduling path, shared with normal queued inputs.
func (a *Agent) changeGoal(change func(*protocol.Goal) (*protocol.Goal, error)) (*protocol.Goal, error) {
	if err := a.persistenceFailure(); err != nil {
		return nil, err
	}
	a.mu.Lock()
	old := protocol.CloneGoal(a.conversation.durable.Goal)
	a.mu.Unlock()
	next, err := change(protocol.CloneGoal(old))
	if err != nil {
		return nil, err
	}
	if next != nil {
		next.UpdatedAt = time.Now().UTC()
	}
	if err := a.persistGoalLocked(next); err != nil {
		return nil, err
	}
	a.mu.Lock()
	if old == nil || next == nil || old.ID != next.ID || (old.Status != protocol.GoalActive && next.Status == protocol.GoalActive) {
		a.goal.emptyTurns = 0
		a.goal.execFailureTurns = 0
	}
	a.mu.Unlock()
	return protocol.CloneGoal(next), nil
}

func (a *Agent) publishGoal() {
	a.mu.Lock()
	g := protocol.CloneGoal(a.conversation.durable.Goal)
	a.mu.Unlock()
	if g != nil && g.Status != protocol.GoalActive {
		a.cancelGoalChildren(g.ID)
	}
	a.publishState()
	a.emit(protocol.EventView{Kind: protocol.EventGoalChanged, Goal: g})
}

func (a *Agent) applyGoalCommand(cmd protocol.Command) protocol.Receipt {
	if a.children.childState != nil {
		return a.rejectedReceipt(cmd, protocol.ErrorInvalidCommand, "goals are managed by the parent session")
	}
	c := *cmd.Goal
	a.mu.Lock()
	busy := a.turn.busy || a.lifecycle.settling
	a.mu.Unlock()
	if c.Action == "resume" && !busy {
		ready, err := a.recoverGoalAccountingState()
		if err != nil {
			return a.rejectedReceipt(cmd, protocol.ErrorInvalidCommand, "cannot resume goal: "+err.Error())
		}
		if !ready {
			a.publishGoal()
			a.mu.Lock()
			reason := a.conversation.durable.Goal.Reason
			a.mu.Unlock()
			return a.rejectedReceipt(cmd, protocol.ErrorInvalidCommand, "cannot resume goal: "+reason)
		}
	}
	clearedID := ""
	_, err := a.changeGoal(func(g *protocol.Goal) (*protocol.Goal, error) {
		if c.Action == "set" {
			if g != nil && g.Status != protocol.GoalComplete {
				return nil, errors.New("an unfinished goal exists; edit or clear it first")
			}
			return goal.New(nextRuntimeID("goal"), c.Objective, c.TokenBudget, time.Now()), nil
		}
		if c.Action == "clear" && g != nil {
			clearedID = g.ID
		}
		return goal.Apply(g, c, busy)
	})
	if err != nil {
		return a.rejectedReceipt(cmd, protocol.ErrorInvalidCommand, err.Error())
	}
	if c.Action == "pause" || c.Action == "clear" {
		a.interrupt()
	}
	if clearedID != "" {
		a.cancelGoalChildren(clearedID)
	}
	a.publishGoal()
	if c.Action == "set" || c.Action == "resume" {
		a.kickGoal()
	}
	return a.receipt(cmd, protocol.ReceiptApplied, "", nil)
}

func (a *Agent) goalRunnableLocked() bool {
	return a.conversation.durable.Goal != nil && a.conversation.durable.Goal.Status == protocol.GoalActive && a.children.childState == nil && !a.lifecycle.closing && !a.lifecycle.closed && !a.turn.interruptFlag && a.services.persistenceErr == nil
}

func (a *Agent) kickGoal() {
	a.mu.Lock()
	if a.turn.busy || a.lifecycle.settling || a.lifecycle.closing || a.lifecycle.closed {
		a.mu.Unlock()
		return
	}
	a.turn.interruptFlag = false
	if !a.goalRunnableLocked() {
		a.mu.Unlock()
		return
	}
	a.turn.busy = true
	a.lifecycle.settling = true
	seq := a.sequences.turnSeq
	a.mu.Unlock()
	a.launchQueuedTurn(seq)
}

// Called while the terminal publication still owns the next-turn reservation.
func (a *Agent) launchGoalTurn() bool {
	a.mu.Lock()
	if !a.goalRunnableLocked() {
		a.mu.Unlock()
		return false
	}
	// Input can arrive after the queue was checked but before this reservation.
	for _, pending := range a.conversation.durable.PendingInputViews() {
		if pending.Strategy != protocol.InputMessage {
			seq := a.sequences.turnSeq
			a.mu.Unlock()
			return a.launchQueuedTurn(seq)
		}
	}
	input := turnInput{ID: protocol.InputID(nextRuntimeID("goal-input")), Text: "Continue working toward the active goal.", CreatedAt: time.Now().UTC(), goalContinuation: true}
	a.beginTurnLocked("", input.Text)
	a.mu.Unlock()
	a.publishState()
	go a.runTurn(input)
	return true
}

func (a *Agent) applyPendingGoalEditOwned() error {
	a.mu.Lock()
	pending := a.conversation.durable.Goal != nil && a.conversation.durable.Goal.PendingObjective != ""
	a.mu.Unlock()
	if !pending {
		return nil
	}
	updated, err := a.changeGoal(func(g *protocol.Goal) (*protocol.Goal, error) {
		if g != nil && g.PendingObjective != "" {
			g.Objective = g.PendingObjective
			g.PendingObjective = ""
			if g.Status == protocol.GoalComplete {
				g.Status = protocol.GoalActive
				g.Reason = ""
			}
		}
		return g, nil
	})
	if err == nil {
		if updated != nil && updated.Status == protocol.GoalActive {
			if appendErr := a.appendHistoryLockedForStep("", messages.Message{
				Role:           messages.RoleUser,
				InternalSource: "runtime_goal_edit",
				Content:        goal.UpdatedSteering(updated),
				CreatedAt:      time.Now().UTC(),
			}); appendErr != nil {
				return appendErr
			}
		}
		a.publishGoal()
	}
	return err
}

func (a *Agent) pauseGoal(reason string) {
	a.mu.Lock()
	active := a.conversation.durable.Goal != nil && a.conversation.durable.Goal.Status == protocol.GoalActive
	a.mu.Unlock()
	if !active {
		return
	}
	_, err := a.changeGoal(func(g *protocol.Goal) (*protocol.Goal, error) {
		if g != nil && g.Status == protocol.GoalActive {
			g.Status = protocol.GoalPaused
			g.Reason = reason
		}
		return g, nil
	})
	if err != nil {
		a.markPersistenceFailure(err)
		return
	}
	a.publishGoal()
}

func (a *Agent) goalBeforeStep() bool {
	if err := a.applyPendingGoalEdit(); err != nil {
		a.markPersistenceFailure(err)
		return false
	}
	owner, id := a.goalAccount()
	return goalBeforeAttempt(owner, id)
}

// Retry admission must not apply a pending objective edit: the prepared request
// still contains the previous step's objective. Keep its captured goal binding
// while checking the owner's current status and remaining budget.
var errGoalStopped = errors.New("goal stopped before model attempt")

func goalBeforeAttempt(owner goalAccountTarget, id string) bool {
	if owner == nil {
		return true
	}
	return owner.admitGoalAttempt(id)
}

func (owner *Agent) admitGoalAttemptOwned(id string) bool {
	owner.mu.Lock()
	g := protocol.CloneGoal(owner.conversation.durable.Goal)
	maxTurns := owner.services.cfg.MaxTurns
	owner.mu.Unlock()
	if g == nil || g.ID != id || g.Status != protocol.GoalActive {
		return false
	}
	reason := goal.LimitReason(g, maxTurns)
	if reason == "" {
		return true
	}
	_, err := owner.changeGoal(func(current *protocol.Goal) (*protocol.Goal, error) {
		if current != nil && current.ID == id && current.Status == protocol.GoalActive {
			current.Status = protocol.GoalBudgetLimited
			current.Reason = reason
		}
		return current, nil
	})
	if err != nil {
		owner.markPersistenceFailure(err)
	}
	owner.publishGoal()
	return false
}

// Goal ownership is inherited by delegated work for accounting only.
func (a *Agent) goalAccount() (goalAccountTarget, string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.goal.owner != nil {
		return a.goal.owner, a.goal.ownerID
	}
	if a.conversation.durable.Goal != nil && a.conversation.durable.Goal.Status == protocol.GoalActive {
		return a, a.conversation.durable.Goal.ID
	}
	if a.goal.turnID != "" {
		return a, a.goal.turnID
	}
	return nil, ""
}

func (a *Agent) goalPrompt() string {
	owner, id := a.goalAccount()
	if owner == nil {
		return ""
	}
	g := owner.goalSnapshot()
	if g == nil || g.ID != id {
		return ""
	}
	return goal.Prompt(g, owner != a)
}

func (a *Agent) recordGoalToolResults(calls []messages.ToolCall, results []tooling.Result) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.goal.turnID == "" {
		return
	}
	for i, result := range results {
		name := ""
		if i < len(calls) {
			name = calls[i].Name
		}
		if name == "UpdateGoal" || name == "GetGoal" {
			continue
		}
		if !result.IsError {
			a.goal.turnSucceededTool = true
			a.goal.execFailureTurns = 0
			continue
		}
		if name == "Bash" || name == "RunCode" {
			a.goal.turnFailedExec = true
		}
	}
}

func (a *Agent) finishGoalTurnOwned() {
	if err := a.applyPendingGoalEditOwned(); err != nil {
		a.markPersistenceFailure(err)
		return
	}
	a.mu.Lock()
	id := a.goal.turnID
	started := a.turn.workStartedAt
	outcome := a.lifecycle.lastTurn
	stopped := a.turn.interruptFlag || a.lifecycle.closing
	calls := a.goal.turnCalls
	succeededTool := a.goal.turnSucceededTool
	failedExec := a.goal.turnFailedExec
	execFailures := a.goal.execFailureTurns
	if succeededTool {
		execFailures = 0
	} else if failedExec && !stopped {
		execFailures++
	}
	a.goal.execFailureTurns = execFailures
	a.goal.turnSucceededTool = false
	a.goal.turnFailedExec = false
	a.goal.turnID = ""
	a.mu.Unlock()
	if id == "" {
		return
	}
	_, err := a.changeGoal(func(g *protocol.Goal) (*protocol.Goal, error) {
		if g == nil || g.ID != id {
			return g, nil
		}
		if !started.IsZero() {
			g.ActiveTimeSeconds += time.Since(started).Seconds()
		}
		if g.Status == protocol.GoalActive {
			switch {
			case stopped:
				g.Status = protocol.GoalPaused
				g.Reason = "execution interrupted"
			case outcome != nil && (outcome.Status == protocol.TurnFailed || outcome.Status == protocol.TurnBlocked || outcome.Status == protocol.TurnLimited):
				g.Status = protocol.GoalBlocked
				g.Reason = outcome.Error
			case execFailures >= 3:
				g.Status = protocol.GoalBlocked
				g.Reason = "repeated tool execution failures across 3 consecutive turns"
			case calls == 0:
				g.Status = protocol.GoalBlocked
				g.Reason = "turn ended without a model request"
			}
		}
		return g, nil
	})
	if err != nil {
		a.markPersistenceFailure(err)
	} else {
		a.publishGoal()
	}
}

func (a *Agent) recordGoalResponseOwned(text string, toolCalls int) {
	a.mu.Lock()
	if a.conversation.durable.Goal == nil || a.conversation.durable.Goal.Status != protocol.GoalActive {
		a.mu.Unlock()
		return
	}
	if strings.TrimSpace(text) == "" && toolCalls == 0 {
		a.goal.emptyTurns++
	} else {
		a.goal.emptyTurns = 0
	}
	empty := a.goal.emptyTurns >= 3
	a.mu.Unlock()
	if empty {
		_, err := a.changeGoal(func(g *protocol.Goal) (*protocol.Goal, error) {
			if g != nil && g.Status == protocol.GoalActive {
				g.Status = protocol.GoalBlocked
				g.Reason = "three consecutive empty model responses"
			}
			return g, nil
		})
		if err != nil {
			a.markPersistenceFailure(err)
		}
		a.publishGoal()
	}
}

// A terminal tool result is itself the final report; no unbudgeted extra model
// request is needed solely to restate it.
func (a *Agent) reportStoppedGoal() {
	a.mu.Lock()
	g := protocol.CloneGoal(a.conversation.durable.Goal)
	id := a.goal.turnID
	a.mu.Unlock()
	if g == nil || g.ID != id || g.Status == protocol.GoalActive || g.Reason == "" {
		return
	}
	text := fmt.Sprintf("目标已停止（%s）：%s\n已消耗 Token：%d", goal.StatusLabel(g.Status), g.Reason, g.TokensUsed)
	if g.TokenBudget > 0 {
		text = fmt.Sprintf("目标已停止（%s）：%s\n已消耗 Token：%d / %d", goal.StatusLabel(g.Status), g.Reason, g.TokensUsed, g.TokenBudget)
	}
	switch g.Status {
	case protocol.GoalBudgetLimited:
		text += "\n提示：可使用 `/goal budget <数额|off>` 调整预算，然后 `/goal resume` 继续。"
	case protocol.GoalPaused, protocol.GoalBlocked:
		text += "\n提示：可使用 `/goal resume` 继续，或 `/goal clear` 清除。"
	}
	msg := messages.Message{Role: messages.RoleAssistant, Content: text, CreatedAt: time.Now().UTC()}
	if err := a.appendHistory(msg); err != nil {
		a.markPersistenceFailure(err)
		return
	}
	a.emit(protocol.EventView{Kind: protocol.EventStream, Text: text})
}

type goalToolControl struct {
	agent  *Agent
	goalID string
}

func (c goalToolControl) GetGoal() (*protocol.Goal, error) {
	var owner goalAccountTarget = c.agent
	if c.agent.goal.owner != nil {
		owner = c.agent.goal.owner
	}
	return owner.goalSnapshot(), nil
}

func (c goalToolControl) createGoalOwned(objective string, budget *int64) (*protocol.Goal, error) {
	if c.agent.children.childState != nil {
		return nil, errors.New("child agents cannot create goals")
	}
	result, err := c.agent.changeGoal(func(g *protocol.Goal) (*protocol.Goal, error) {
		if g != nil && g.Status != protocol.GoalComplete {
			return nil, errors.New("an unfinished goal already exists")
		}
		return goal.New(nextRuntimeID("goal"), strings.TrimSpace(objective), budget, time.Now()), nil
	})
	if err == nil {
		c.agent.mu.Lock()
		c.agent.goal.turnID = result.ID
		c.agent.mu.Unlock()
		c.agent.publishGoal()
	}
	return result, err
}

func (c goalToolControl) updateGoalOwned(status, reason string) (*protocol.Goal, error) {
	if c.agent.children.childState != nil {
		return nil, errors.New("child agents cannot update goals")
	}
	if status == string(protocol.GoalComplete) && c.agent.goalChildrenActive() {
		return nil, errors.New("wait for or stop active child agents before completing the goal")
	}
	g, err := c.agent.changeGoal(func(g *protocol.Goal) (*protocol.Goal, error) {
		if g == nil || g.ID != c.goalID {
			return nil, errors.New("goal no longer matches this model step")
		}
		if g.Status != protocol.GoalActive {
			return nil, fmt.Errorf("goal is %s; only the user may resume it", g.Status)
		}
		switch protocol.GoalStatus(status) {
		case protocol.GoalComplete, protocol.GoalBlocked, protocol.GoalPaused:
		default:
			return nil, errors.New("invalid goal status")
		}
		if strings.TrimSpace(reason) == "" {
			return nil, errors.New("goal status requires evidence or a reason")
		}
		g.Status = protocol.GoalStatus(status)
		g.Reason = reason
		return g, nil
	})
	if err == nil {
		c.agent.publishGoal()
		if status != string(protocol.GoalComplete) && c.agent.services.supervisor != nil {
			c.agent.services.supervisor.CancelDelegated(c.agent.SessionID())
		}
	}
	return g, err
}

func (a *Agent) restoreGoal() error {
	_, err := a.changeGoal(goal.Restore)
	return err
}

func (a *Agent) goalWorkAllowed() bool {
	owner, id := a.goalAccount()
	if owner == nil {
		return true
	}
	goal := owner.goalSnapshot()
	return goal != nil && goal.ID == id && goal.Status == protocol.GoalActive
}

// The caller is the session owner. For an owner request the returned event joins
// AttemptFinished in the same transaction, closing the crash window between
// recording provider usage and charging the goal.
func (a *Agent) prepareGoalAccountingLocked(manifest session.RequestManifest, attempt session.Attempt) (*session.GoalChanged, error) {
	if manifest.GoalID == "" {
		return nil, nil
	}
	a.mu.Lock()
	g := protocol.CloneGoal(a.conversation.durable.Goal)
	sessionID := a.conversation.sessionID
	key := manifest.SessionID + ":" + attempt.AttemptID
	counted := a.conversation.durable.GoalAccountingIDs[key]
	a.mu.Unlock()
	if manifest.GoalSessionID != sessionID || g == nil || g.ID != manifest.GoalID || counted {
		return nil, nil
	}
	if manifest.SessionID == "" || attempt.AttemptID == "" || attempt.RequestID != manifest.RequestID {
		return nil, errors.New("goal accounting request identity mismatch")
	}
	if err := goal.Charge(g, attempt.GoalTokens, attempt.GoalTokensEstimated, time.Now()); err != nil {
		return nil, err
	}
	return &session.GoalChanged{Goal: g, AccountingID: key}, nil
}

// Called only after the accounting event commits, on the session owner.
func (a *Agent) applyGoalAccounting(fact session.GoalChanged) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.goal.turnCalls++
}

// Child attempts have their durable completion in another session log. The
// request's captured owner binding plus the stable accounting id lets startup
// complete a missed transfer without charging a request twice.
func (a *Agent) accountGoalFinished(manifest session.RequestManifest, attempt session.Attempt, publish bool) error {
	if publish {
		return a.settleGoalAttempt(manifest, attempt)
	}
	return a.accountGoalFinishedOwned(manifest, attempt, false)
}

func (a *Agent) accountGoalFinishedOwned(manifest session.RequestManifest, attempt session.Attempt, publish bool) error {
	fact, err := a.prepareGoalAccountingLocked(manifest, attempt)
	if err == nil && fact != nil {
		p := a.persistenceHandle()
		if p == nil {
			err = errors.New("goal persistence unavailable")
		} else {
			_, err = p.Commit(session.Batch{TransactionID: "goal-attempt-" + fact.AccountingID, Events: []session.Event{*fact}})
		}
		if err == nil {
			a.applyGoalAccounting(*fact)
		}
	}
	if err != nil {
		a.markPersistenceFailure(err)
		return err
	}
	if fact != nil && publish {
		a.publishGoal()
	}
	return nil
}

// recoverGoalAccounting reads only children assigned to this specific goal.
// A damaged child blocks the goal but does not make the parent session
// unavailable; only failures of the parent journal abort construction.
func (a *Agent) recoverGoalAccounting() error {
	_, err := a.recoverGoalAccountingState()
	return err
}

// The ready result distinguishes unreadable child accounting from a failure
// of the parent journal. Construction tolerates the former; resume cannot.
func (a *Agent) recoverGoalAccountingState() (ready bool, err error) {
	ctx := a.rootContext()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	a.mu.Lock()
	goalID := ""
	if a.conversation.durable.Goal != nil {
		goalID = a.conversation.durable.Goal.ID
	}
	rootID := a.conversation.sessionID
	a.mu.Unlock()
	if goalID == "" {
		return true, nil
	}
	p := a.persistenceHandle()
	if p == nil {
		return false, errors.New("goal recovery persistence unavailable")
	}
	records, err := p.Read(session.Beginning)
	if err != nil {
		return false, err
	}
	visited := map[string]bool{}
	var visit func(string, []session.Record) error
	visit = func(id string, records []session.Record) error {
		if visited[id] {
			return nil
		}
		visited[id] = true
		childIDs := make(map[string]bool)
		for _, record := range records {
			if err := ctx.Err(); err != nil {
				return err
			}
			switch fact := record.Event.(type) {
			case *session.ChildRunRecorded:
				if string(fact.Child.ParentSessionID) == id && fact.Child.SessionID != "" && fact.GoalSessionID == rootID && fact.GoalID == goalID {
					childIDs[string(fact.Child.SessionID)] = true
				}
			}
		}
		entries, err := a.requestAccountingAttempts(id, records, func(manifest session.RequestManifest) bool {
			return manifest.GoalSessionID == rootID && manifest.GoalID == goalID
		})
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			if entry.recovered && id == rootID {
				if err := a.accountRecoveredOwnAttempt(entry); err != nil {
					return err
				}
			}
			if entry.recovered && id != rootID {
				if err := a.accountSharedAttempt(entry.attempt); err != nil {
					return err
				}
			}
			if err := a.accountGoalFinished(entry.manifest, entry.attempt, false); err != nil {
				return err
			}
		}
		for childID := range childIDs {
			if visited[childID] {
				continue
			}
			childRecords, _, _, err := a.services.supervisor.ReadRecordedSessionRecords(ctx, protocol.SessionID(childID))
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return fmt.Errorf("goal recovery child %s: %w", childID, err)
			}
			if err := visit(childID, childRecords); err != nil {
				return err
			}
		}
		return nil
	}
	err = visit(rootID, records)
	if err == nil {
		return true, nil
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if a.persistenceFailure() != nil {
		return false, err
	}
	_, persistErr := a.changeGoal(func(goal *protocol.Goal) (*protocol.Goal, error) {
		if goal != nil && goal.ID == goalID {
			goal.Status = protocol.GoalBlocked
			goal.Reason = "Goal accounting recovery incomplete: " + err.Error()
		}
		return goal, nil
	})
	return false, persistErr
}

func bindChildGoal(fact *session.ChildRunRecorded, opts Options) {
	fact.GoalSessionID, fact.GoalID = "", ""
	if opts.goalOwner != nil && opts.goalOwnerID != "" {
		fact.GoalSessionID, fact.GoalID = opts.goalOwner.SessionID(), opts.goalOwnerID
	}
}

// goalAccountTarget is the authority delegated to descendant requests. A child
// can read the objective, check its captured budget binding, and transfer a
// completed attempt by durable identity. It cannot mutate the parent's goal or
// reach its config, journal, or locks.
type goalAccountTarget interface {
	SessionID() string
	goalSnapshot() *protocol.Goal
	admitGoalAttempt(id string) bool
	accountGoalFinished(session.RequestManifest, session.Attempt, bool) error
	persistenceFailure() error
}

func (a *Agent) goalSnapshot() *protocol.Goal {
	a.mu.Lock()
	defer a.mu.Unlock()
	return protocol.CloneGoal(a.conversation.durable.Goal)
}

// snapshotGoalRuns releases the supervisor lock before inspecting any run.
// Run ownership is checked under run.mu, never while Agent.mu is held.
func (a *Agent) snapshotGoalRuns() []*managedRun {
	if a.services.supervisor == nil {
		return nil
	}
	runs := make([]*managedRun, 0, len(a.services.supervisor.Directory().Runs()))
	for _, run := range a.services.supervisor.Directory().Runs() {
		runs = append(runs, run)
	}
	return runs
}

// cancelGoalChildren stops every active descendant charged to this goal,
// regardless of join/notify/observe policy. Runs belonging to another goal or
// ordinary work are unaffected, including runs reusing a child session id.
func (a *Agent) cancelGoalChildren(id string) {
	if id == "" {
		return
	}
	for _, run := range a.snapshotGoalRuns() {
		run.Mu.Lock()
		if run.Prepared.GoalOwner == a && run.Prepared.GoalOwnerID == id && run.Fact.Child.Run.Active() && run.Cancel != nil {
			run.Cancel()
		}
		run.Mu.Unlock()
	}
}

func (a *Agent) goalChildrenActive() bool {
	a.mu.Lock()
	id := ""
	if a.conversation.durable.Goal != nil {
		id = a.conversation.durable.Goal.ID
	}
	a.mu.Unlock()
	if id == "" {
		return false
	}
	for _, run := range a.snapshotGoalRuns() {
		run.Mu.Lock()
		active := run.Prepared.GoalOwner == a && run.Prepared.GoalOwnerID == id && run.Fact.Child.Run.Active()
		run.Mu.Unlock()
		if active {
			return true
		}
	}
	return false
}

// persistGoal commits the goal before callers publish the new runtime state.
func (a *Agent) persistGoal(goal *protocol.Goal) error {
	return a.persistGoalLocked(goal)
}

// persistGoalLocked requires session ownership; it does not mutate a.goal.
func (a *Agent) persistGoalLocked(goal *protocol.Goal) error {
	p := a.persistenceHandle()
	if p == nil {
		return a.toolJournalFailure(errors.New("agent: session persistence is unavailable"))
	}
	if err := p.PersistGoal(goal); err != nil {
		return a.toolJournalFailure(fmt.Errorf("agent: persist goal: %w", err))
	}
	return nil
}
