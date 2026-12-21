package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"ccdp/internal/atomicfile"
	"ccdp/internal/fsops"
	"ccdp/internal/messages"
	"ccdp/internal/protocol"
	"ccdp/internal/session"
	"ccdp/internal/session/archive"
	"ccdp/internal/supervision"
)

// normalizeAgentControl establishes the command identity before any lookup or
// durable admission. Retries and first admissions must hash the same body.
// Keep text-only continuations in their existing representation so persisted
// command digests remain valid across upgrades.
func normalizeAgentControl(c protocol.AgentControl) (protocol.AgentControl, error) {
	if c.ID == "" {
		return c, errors.New("command id required")
	}
	if c.Action != "continue" {
		return c, nil
	}
	if c.Input != nil {
		cmd := protocol.Command{ID: c.ID, SessionID: c.SessionID, Type: protocol.CommandSubmitInput, Input: c.Input}
		normalized, err := cmd.Normalize()
		if err != nil {
			return c, err
		}
		c.Input = normalized.Input
		c.Text = c.Input.Text
	}
	if strings.TrimSpace(c.Text) == "" && (c.Input == nil || len(c.Input.Images) == 0) {
		return c, errors.New("continue requires a message")
	}
	return c, nil
}

func (s *SessionSupervisor) Control(ctx context.Context, c protocol.AgentControl) (protocol.RunView, error) {
	var err error
	c, err = normalizeAgentControl(c)
	if err != nil {
		return protocol.RunView{}, err
	}
	if c.Action == "followup" {
		return s.followupTask(ctx, c)
	}
	if c.Action == "stop_tree" && c.SessionID == protocol.SessionID(s.root.SessionID()) {
		return protocol.RunView{Status: "cancelled"}, s.stopTree(ctx, c.ID)
	}
	if c.Action == "continue" {
		prior := s.directory.Run(protocol.RunID("continue-" + string(c.ID)))
		if prior != nil {
			prior.mu.Lock()
			defer prior.mu.Unlock()
			if prior.fact.CommandDigest != messages.StableID("continue", c) {
				return prior.fact.Child.Run, errors.New("command id reused with different continuation")
			}
			return prior.fact.Child.Run, nil
		}
	}
	r, err := s.lookup(c.SessionID)
	if err != nil {
		return protocol.RunView{}, err
	}
	if c.Action == "continue" {
		if c.Input != nil {
			cmd := protocol.Command{ID: c.ID, SessionID: c.SessionID, Type: protocol.CommandSubmitInput, Input: c.Input}
			receipt, found, err := s.priorChildInputReceipt(ctx, r, cmd)
			if err != nil {
				return protocol.RunView{}, err
			}
			if found {
				r.mu.Lock()
				run := r.fact.Child.Run
				r.mu.Unlock()
				if receipt.Rejected() {
					return run, receipt.Error
				}
				return run, nil
			}
		}
		return s.continueRun(ctx, r, c)
	}
	r.mu.Lock()
	locked := true
	defer func() {
		if locked {
			r.mu.Unlock()
		}
	}()
	row := r.fact.Child
	if c.RunID != "" && c.RunID != row.Run.ID {
		return row.Run, protocol.ErrStaleRun
	}
	if c.Action == "cancel" {
		if row.Run.Active() {
			r.cancel()
			if row.Run.Status != "settling" {
				r.fact.Child.Run.Status = "stopping"
				row.Run.Status = "stopping"
				s.publishChild(r.fact.Child, nil)
			}
		}
		return row.Run, nil
	}
	if !row.Run.Active() || row.Run.Status == "settling" {
		return row.Run, errors.New("run settled; use continue")
	}
	if c.Action == "approve" && r.reviewApprovalReply != nil {
		if r.opts.NonInteractive || row.Approval == nil || row.Approval.ID != c.ApprovalID {
			return row.Run, errors.New("review approval is unavailable or stale")
		}
		select {
		case r.reviewApprovalReply <- c.Approve:
			return row.Run, nil
		default:
			return row.Run, errors.New("review approval already answered")
		}
	}
	if r.agent == nil {
		return row.Run, errors.New("child has not started")
	}
	cmd := protocol.Command{ID: c.ID, SessionID: row.SessionID}
	switch c.Action {
	case "send":
		if !isTaskChild(row.Purpose) {
			return row.Run, errors.New("guardian is read-only")
		}
		strategy := c.Strategy
		if strategy == "" {
			strategy = protocol.InputSteer
		}
		cmd = protocol.NewSubmitInput(c.ID, row.SessionID, protocol.InputID(c.ID), c.Text, strategy)
	case "interrupt":
		cmd.Type = protocol.CommandInterrupt
	case "approve":
		if r.opts.NonInteractive {
			return row.Run, errors.New("approval channel unavailable")
		}
		cmd.Type = protocol.CommandApproveTool
		cmd.Approval = &protocol.ApproveTool{ApprovalID: c.ApprovalID, Approve: c.Approve}
	default:
		return row.Run, errors.New("unsupported child control action")
	}
	child := r.agent
	r.beginRuntimeCommand()
	r.mu.Unlock()
	locked = false
	defer r.finishRuntimeCommand()
	receipt, err := child.Submit(ctx, cmd)
	if err == nil && receipt.Rejected() {
		err = fmt.Errorf("child command rejected: %v", receipt.Error)
	}
	return row.Run, err
}

// Model assignments follow the stable session. Interactive controls may still
// target a particular run and must retain their stale-run checks.
func (s *SessionSupervisor) followupTask(ctx context.Context, c protocol.AgentControl) (protocol.RunView, error) {
	cmd := protocol.NewSubmitInput(c.ID, c.SessionID, protocol.InputID(c.ID), c.Text, protocol.InputSteer)
	if _, err := cmd.Normalize(); err != nil {
		return protocol.RunView{}, err
	}
	// The idle path uses the original text-only continuation identity, including
	// its strategy, so calls persisted before this change remain replayable.
	c.Action = "continue"
	for {
		r, err := s.lookup(c.SessionID)
		if err != nil {
			return protocol.RunView{}, err
		}
		r.followupMu.Lock()
		if r != s.directory.Current(c.SessionID) {
			r.followupMu.Unlock()
			continue
		}
		run, err := s.admitFollowup(ctx, r, c, cmd)
		r.followupMu.Unlock()
		if err != nil && ctx.Err() == nil {
			// A desktop submission can concurrently win continuation admission.
			// Re-resolve this stable ID once its new run becomes visible.
			r.mu.Lock()
			handoff := r.handoff
			r.mu.Unlock()
			if handoff != nil {
				select {
				case <-handoff:
				case <-ctx.Done():
					return run, ctx.Err()
				}
			}
			if s.directory.Current(c.SessionID) != r {
				continue
			}
		}
		return run, err
	}
}

func (s *SessionSupervisor) admitFollowup(ctx context.Context, r *managedRun, c protocol.AgentControl, cmd protocol.Command) (protocol.RunView, error) {
	if s.directory.Run(protocol.RunID("continue-"+string(c.ID))) != nil {
		return s.Control(ctx, c)
	}
	receipt, found, err := s.priorChildInputReceipt(ctx, r, cmd)
	r.mu.Lock()
	row := r.fact.Child
	if err != nil || found {
		r.mu.Unlock()
		if receipt.Rejected() {
			return row.Run, receipt.Error
		}
		return row.Run, err
	}
	if !isTaskChild(row.Purpose) {
		r.mu.Unlock()
		return row.Run, errors.New("this child cannot receive assignments")
	}
	if !row.Run.Active() || row.Run.Status == "settling" || row.Run.Status == "stopping" {
		r.mu.Unlock()
		select {
		case <-ctx.Done():
			return row.Run, ctx.Err()
		case <-r.done:
			return s.Control(ctx, c)
		}
	}

	// Reserve the active run before releasing its lock. An otherwise idle
	// driver must observe this input before publishing its terminal result.
	r.beginRuntimeCommand()
	defer r.finishRuntimeCommand()
	child, started := r.agent, r.inputStarted
	if started && child != nil && len(r.fact.PendingMessages) == 0 {
		r.mu.Unlock()
		receipt, err := child.Submit(ctx, cmd)
		if err == nil && receipt.Rejected() {
			err = receipt.Error
		}
		return row.Run, err
	}

	reply, err := enqueueDormantMessageLocked(r, c.ID, c.Text, protocol.InputSteer)
	r.mu.Unlock()
	if err == nil {
		err = persistQueuedChildInput(r, c.ID, reply)
	}
	if err == nil && started && child != nil {
		err = s.flushChildMessages(ctx, r, child)
	}
	return row.Run, err
}

func (s *SessionSupervisor) continueRun(ctx context.Context, r *managedRun, c protocol.AgentControl) (protocol.RunView, error) {
	r.mu.Lock()
	row := r.fact.Child
	system := r.fact.SystemPrompt
	commandDigest := messages.StableID("continue", c)
	if r.fact.CommandID == string(c.ID) {
		if r.fact.CommandDigest != commandDigest {
			r.mu.Unlock()
			return row.Run, errors.New("command id reused with different continuation")
		}
		r.mu.Unlock()
		return row.Run, nil
	}
	memory := append([]session.Record(nil), r.memory...)
	blobs := r.memoryBlobs
	r.mu.Unlock()
	if !isTaskChild(row.Purpose) {
		return row.Run, errors.New("guardian cannot continue")
	}
	if row.Run.Active() {
		return row.Run, errors.New("agent is busy; use SendMessage for information, or wait before assigning the next task")
	}
	if row.MergeStatus == "merged" {
		return row.Run, errors.New("child changes were merged and its workspace retired; start a new task")
	}
	if c.RunID != "" && c.RunID != row.Run.ID {
		return row.Run, protocol.ErrStaleRun
	}
	select {
	case <-r.done:
	case <-ctx.Done():
		return row.Run, ctx.Err()
	}
	r.mu.Lock()
	if r.fact.DeliveryID != "" && !r.fact.UsageAccounted {
		reply := enqueueRunOutcomeLocked(r)
		r.mu.Unlock()
		if err := r.parent.waitChildRecord(reply); err != nil {
			return row.Run, err
		}
		r.mu.Lock()
		r.fact.UsageAccounted = true
	}
	r.mu.Unlock()
	cfg, opts, lease, catalog, hooks, err := s.prepare(r.parent, row.Purpose, system)
	if err != nil {
		return row.Run, err
	}
	var workspaceLease *atomicfile.Lock
	queued := false
	if row.BaselineID != "" {
		workspaceLease, err = fsops.LeaseWorkspace(row.Workspace)
		if err != nil {
			lease.Close()
			return row.Run, err
		}
		defer func() {
			if !queued {
				workspaceLease.Close()
			}
		}()
	}
	if row.Workspace != "" {
		if _, statErr := os.Stat(row.Workspace); statErr != nil {
			lease.Close()
			return row.Run, fmt.Errorf("child workspace unavailable: %w", statErr)
		}
		bindChildWorkspace(&cfg, &opts, row.WorkspaceMode, row.Workspace, cfg.Workspace)
		applyChildRole(&cfg, &opts, row.Role, row.WorkspaceMode)
	}
	opts.memoryResume, opts.memoryBlobs = memory, blobs
	var initial *archive.Snapshot
	if memory != nil {
		initial, err = archive.FromRecords(memory, string(row.SessionID))
	} else {
		initial, err = archive.Load(cfg.SessionDir, string(row.SessionID))
	}
	if err != nil {
		lease.Close()
		return row.Run, err
	}
	baseline, err := usageFromSession(initial.Usage)
	if err != nil {
		lease.Close()
		return row.Run, err
	}
	// A continuation starts a new run, never replays uncertain pending tools
	// or previously accepted inputs from the interrupted run.
	initial.PendingCommands = nil
	pendingMessages := initial.PendingInputs[:0]
	for _, input := range initial.PendingInputs {
		if input.Strategy == protocol.InputMessage {
			pendingMessages = append(pendingMessages, input)
		}
	}
	initial.PendingInputs = pendingMessages
	initial.Settings = nil
	cfg.SessionID = string(row.SessionID)
	runCtx, cancel := context.WithCancel(s.root.rootContext())
	row.Run = protocol.RunView{ID: protocol.RunID("continue-" + string(c.ID)), Status: "queued", WaitPolicy: "notify"}
	if row.Purpose == childPurposeReview {
		row.Run.WaitPolicy = "observe"
	}
	next := &managedRun{workspaceLease: workspaceLease, initialInput: c.Input, initialCommandID: c.ID, fact: session.ChildRunRecorded{Version: 1, Child: row, SystemPrompt: system, CommandID: string(c.ID), CommandDigest: commandDigest}, parent: r.parent, cfg: cfg, opts: opts, lease: lease, toolLease: catalog, preHooks: hooks, cancel: cancel, done: make(chan struct{})}
	bindChildGoal(&next.fact, opts)
	next.fact.UsageBaseline = baseline
	if err := s.reserveRun(next, r); err != nil {
		cancel()
		lease.Close()
		return row.Run, err
	}
	r.mu.Lock()
	// Only information crosses a cancelled run boundary. A queued assignment
	// belonged to that run, just like a steer already in the child's inbox.
	for _, input := range r.fact.PendingMessages {
		if input.Strategy == protocol.InputMessage {
			next.fact.PendingMessages = append(next.fact.PendingMessages, input)
		}
	}
	r.mu.Unlock()
	next.mu.Lock()
	reply := enqueueRunRecordLocked(next, "queued")
	next.mu.Unlock()
	err = next.parent.waitChildRecord(reply)
	s.finishRunAdmission(next, err)
	if err != nil {
		cancel()
		lease.Close()
		return row.Run, err
	}
	queued = true
	go s.execute(next, runCtx, c.Text, initial)
	return row.Run, nil
}

func (s *SessionSupervisor) lookup(id protocol.SessionID) (*managedRun, error) {
	return s.directory.Lookup(id)
}

func (s *SessionSupervisor) ListChildren(ctx context.Context) ([]protocol.ChildSession, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.recoveryErr != nil {
		return nil, s.recoveryErr
	}
	runs := s.directory.Children()
	rows := make([]protocol.ChildSession, 0, len(runs))
	for _, r := range runs {
		r.mu.Lock()
		rows = append(rows, s.childRowLocked(r))
		r.mu.Unlock()
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].CreatedAt.Equal(rows[j].CreatedAt) {
			return rows[i].SessionID < rows[j].SessionID
		}
		return rows[i].CreatedAt.Before(rows[j].CreatedAt)
	})
	return rows, nil
}

// childRowLocked projects a managed run into the enriched directory row the
// frontend consumes: bounded Title/Output, the notify delivery-pending flag,
// live capabilities, and any approval the child is currently blocked on. It is
// the single source of that enrichment, shared by ListChildren and the child
// event stream so a root watcher learns approval/capability changes from events
// rather than polling. Callers must hold r.mu; the child agent's own lock is
// taken internally.
func (s *SessionSupervisor) childRowLocked(r *managedRun) protocol.ChildSession {
	row := r.fact.Child
	row.Title = messages.TruncateUTF8(row.Title, 512)
	row.Run.Output = messages.TruncateUTF8(row.Run.Output, 2048)
	if !row.Run.Active() && r.done != nil {
		select {
		case <-r.done:
		default:
			row.Run.Status = "settling"
			row.Run.FinishedAt = time.Time{}
		}
	}
	row.DeliveryPending = row.Run.WaitPolicy == "notify" && !r.fact.Delivered
	row.Capabilities = protocol.AgentCapabilities{Observe: true, Continue: !row.Run.Active() && isTaskChild(row.Purpose) && row.MergeStatus != "merged", Cancel: row.Run.Active()}
	if row.Approval != nil && row.Purpose == childPurposeReview && r.agent == nil {
		row.Capabilities.Approve = !r.opts.NonInteractive
	}
	var live supervision.RuntimeStatus
	if r.agent != nil && row.Run.Active() {
		live = r.agent.RunStatus()
	}
	if r.agent != nil && row.Run.Status == "running" {
		row.Capabilities.Send = isTaskChild(row.Purpose)
		row.Capabilities.Interrupt = true
		row.Approval, row.Question = live.Approval, live.Question
		if row.Question != nil {
			row.Run.Status = "waiting_question"
		}
		if row.Approval != nil {
			row.Run.Status = "waiting_approval"
			row.Capabilities.Approve = !r.opts.NonInteractive
		}
	}
	// Fold the child's live usage into the row so a root watcher sees token
	// counts tick during the run instead of only at settlement. Usage() takes the
	// agent lock internally, so this stays outside the pendingApproval critical
	// section above. The baseline subtraction mirrors the cold-recovery path.
	if r.agent != nil && row.Run.Active() {
		u, b := live.Usage, r.fact.UsageBaseline
		row.Run.Usage = protocol.UsageSnapshot{
			InputTokens:  max(0, u.InputTokens-b.InputTokens),
			OutputTokens: max(0, u.OutputTokens-b.OutputTokens),
			CachedTokens: max(0, u.CachedTokens-b.CachedTokens),

			TurnCount: max(0, u.TurnCount-b.TurnCount),
		}
		row.Run.ToolUses = live.ToolUses
	}
	return row
}

func (s *SessionSupervisor) OpenReader(ctx context.Context, id protocol.SessionID) (protocol.SessionClient, error) {
	if id == protocol.SessionID(s.root.SessionID()) {
		return s.root, nil
	}
	r, err := s.lookup(id)
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	sid := r.fact.Child.SessionID
	runID := r.fact.Child.Run.ID
	r.mu.Unlock()
	return &managedClient{supervisor: s, run: r, id: sid, initialRun: runID}, nil
}
