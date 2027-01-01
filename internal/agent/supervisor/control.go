package supervisor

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
		return protocol.RunView{Status: "cancelled"}, s.StopTree(ctx, c.ID)
	}
	if c.Action == "continue" {
		prior := s.directory.Run(protocol.RunID("continue-" + string(c.ID)))
		if prior != nil {
			prior.Mu.Lock()
			defer prior.Mu.Unlock()
			if prior.Fact.CommandDigest != messages.StableID("continue", c) {
				return prior.Fact.Child.Run, errors.New("command id reused with different continuation")
			}
			return prior.Fact.Child.Run, nil
		}
	}
	r, err := s.Lookup(c.SessionID)
	if err != nil {
		return protocol.RunView{}, err
	}
	if c.Action == "continue" {
		if c.Input != nil {
			cmd := protocol.Command{ID: c.ID, SessionID: c.SessionID, Type: protocol.CommandSubmitInput, Input: c.Input}
			receipt, found, err := s.PriorChildInputReceipt(ctx, r, cmd)
			if err != nil {
				return protocol.RunView{}, err
			}
			if found {
				r.Mu.Lock()
				run := r.Fact.Child.Run
				r.Mu.Unlock()
				if receipt.Rejected() {
					return run, receipt.Error
				}
				return run, nil
			}
		}
		return s.continueRun(ctx, r, c)
	}
	r.Mu.Lock()
	locked := true
	defer func() {
		if locked {
			r.Mu.Unlock()
		}
	}()
	row := r.Fact.Child
	if c.RunID != "" && c.RunID != row.Run.ID {
		return row.Run, protocol.ErrStaleRun
	}
	if c.Action == "cancel" {
		if row.Run.Active() {
			r.Cancel()
			if row.Run.Status != "settling" {
				r.Fact.Child.Run.Status = "stopping"
				row.Run.Status = "stopping"
				s.PublishChild(r.Fact.Child, nil)
			}
		}
		return row.Run, nil
	}
	if !row.Run.Active() || row.Run.Status == "settling" {
		return row.Run, errors.New("run settled; use continue")
	}
	if c.Action == "approve" && r.ReviewApprovalReply != nil {
		if r.Prepared.NonInteractive || row.Approval == nil || row.Approval.ID != c.ApprovalID {
			return row.Run, errors.New("review approval is unavailable or stale")
		}
		select {
		case r.ReviewApprovalReply <- c.Approve:
			return row.Run, nil
		default:
			return row.Run, errors.New("review approval already answered")
		}
	}
	if r.Agent == nil {
		return row.Run, errors.New("child has not started")
	}
	cmd := protocol.Command{ID: c.ID, SessionID: row.SessionID}
	switch c.Action {
	case "send":
		if !IsTaskChild(row.Purpose) {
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
		if r.Prepared.NonInteractive {
			return row.Run, errors.New("approval channel unavailable")
		}
		cmd.Type = protocol.CommandApproveTool
		cmd.Approval = &protocol.ApproveTool{ApprovalID: c.ApprovalID, Approve: c.Approve}
	default:
		return row.Run, errors.New("unsupported child control action")
	}
	child := r.Agent
	r.BeginRuntimeCommand()
	r.Mu.Unlock()
	locked = false
	defer r.FinishRuntimeCommand()
	receipt, err := child.Submit(ctx, cmd)
	if err == nil && receipt.Rejected() {
		err = fmt.Errorf("child command rejected: %v", receipt.Error)
	}
	return row.Run, err
}

func (s *SessionSupervisor) followupTask(ctx context.Context, c protocol.AgentControl) (protocol.RunView, error) {
	cmd := protocol.NewSubmitInput(c.ID, c.SessionID, protocol.InputID(c.ID), c.Text, protocol.InputSteer)
	if _, err := cmd.Normalize(); err != nil {
		return protocol.RunView{}, err
	}
	c.Action = "continue"
	for {
		r, err := s.Lookup(c.SessionID)
		if err != nil {
			return protocol.RunView{}, err
		}
		r.FollowupMu.Lock()
		if r != s.directory.Current(c.SessionID) {
			r.FollowupMu.Unlock()
			continue
		}
		run, err := s.admitFollowup(ctx, r, c, cmd)
		r.FollowupMu.Unlock()
		if err != nil && ctx.Err() == nil {
			r.Mu.Lock()
			handoff := r.Handoff
			r.Mu.Unlock()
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

func (s *SessionSupervisor) admitFollowup(ctx context.Context, r *ManagedRun, c protocol.AgentControl, cmd protocol.Command) (protocol.RunView, error) {
	if s.directory.Run(protocol.RunID("continue-"+string(c.ID))) != nil {
		return s.Control(ctx, c)
	}
	receipt, found, err := s.PriorChildInputReceipt(ctx, r, cmd)
	r.Mu.Lock()
	row := r.Fact.Child
	if err != nil || found {
		r.Mu.Unlock()
		if receipt.Rejected() {
			return row.Run, receipt.Error
		}
		return row.Run, err
	}
	if !IsTaskChild(row.Purpose) {
		r.Mu.Unlock()
		return row.Run, errors.New("this child cannot receive assignments")
	}
	if !row.Run.Active() || row.Run.Status == "settling" || row.Run.Status == "stopping" {
		r.Mu.Unlock()
		select {
		case <-ctx.Done():
			return row.Run, ctx.Err()
		case <-r.Done:
			return s.Control(ctx, c)
		}
	}

	r.BeginRuntimeCommand()
	defer r.FinishRuntimeCommand()
	child, started := r.Agent, r.InputStarted
	if started && child != nil && len(r.Fact.PendingMessages) == 0 {
		r.Mu.Unlock()
		receipt, err := child.Submit(ctx, cmd)
		if err == nil && receipt.Rejected() {
			err = receipt.Error
		}
		return row.Run, err
	}

	reply, err := EnqueueDormantMessageLocked(r, c.ID, c.Text, protocol.InputSteer)
	r.Mu.Unlock()
	if err == nil {
		err = PersistQueuedChildInput(r, c.ID, reply)
	}
	if err == nil && started && child != nil {
		err = s.FlushChildMessages(ctx, r, child)
	}
	return row.Run, err
}

func (s *SessionSupervisor) continueRun(ctx context.Context, r *ManagedRun, c protocol.AgentControl) (protocol.RunView, error) {
	r.Mu.Lock()
	row := r.Fact.Child
	system := r.Fact.SystemPrompt
	commandDigest := messages.StableID("continue", c)
	if r.Fact.CommandID == string(c.ID) {
		if r.Fact.CommandDigest != commandDigest {
			r.Mu.Unlock()
			return row.Run, errors.New("command id reused with different continuation")
		}
		r.Mu.Unlock()
		return row.Run, nil
	}
	memory := append([]session.Record(nil), r.Memory...)
	blobs := r.MemoryBlobs
	r.Mu.Unlock()
	if !IsTaskChild(row.Purpose) {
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
	case <-r.Done:
	case <-ctx.Done():
		return row.Run, ctx.Err()
	}
	r.Mu.Lock()
	if r.Fact.DeliveryID != "" && !r.Fact.UsageAccounted {
		reply := EnqueueRunOutcomeLocked(r)
		r.Mu.Unlock()
		if err := r.Parent.WaitChildRecord(reply); err != nil {
			return row.Run, err
		}
		r.Mu.Lock()
		r.Fact.UsageAccounted = true
	}
	r.Mu.Unlock()
	prep, err := s.Prepare(r.Parent, row.Purpose, system)
	if err != nil {
		return row.Run, err
	}
	var workspaceLease *atomicfile.Lock
	queued := false
	if row.BaselineID != "" {
		workspaceLease, err = fsops.LeaseWorkspace(row.Workspace)
		if err != nil {
			prep.Lease.Close()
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
			prep.Lease.Close()
			return row.Run, fmt.Errorf("child workspace unavailable: %w", statErr)
		}
		BindWorkspace(&prep.Config, &prep, row.WorkspaceMode, row.Workspace, prep.Config.Workspace)
		ApplyRole(&prep.Config, &prep, row.Role, row.WorkspaceMode)
	}
	var initial *archive.Snapshot
	if memory != nil {
		initial, err = archive.FromRecords(memory, string(row.SessionID))
	} else {
		initial, err = archive.Load(prep.Config.SessionDir, string(row.SessionID))
	}
	if err != nil {
		prep.Lease.Close()
		return row.Run, err
	}
	baseline, err := s.hooks.UsageFromSession(initial.Usage)
	if err != nil {
		prep.Lease.Close()
		return row.Run, err
	}
	initial.PendingCommands = nil
	pendingMessages := initial.PendingInputs[:0]
	for _, input := range initial.PendingInputs {
		if input.Strategy == protocol.InputMessage {
			pendingMessages = append(pendingMessages, input)
		}
	}
	initial.PendingInputs = pendingMessages
	initial.Settings = nil
	prep.Config.SessionID = string(row.SessionID)
	runCtx, cancel := context.WithCancel(s.root.RootContext())
	row.Run = protocol.RunView{ID: protocol.RunID("continue-" + string(c.ID)), Status: "queued", WaitPolicy: "notify"}
	if row.Purpose == PurposeReview {
		row.Run.WaitPolicy = "observe"
	}
	next := &ManagedRun{
		WorkspaceLease: workspaceLease, InitialInput: c.Input, InitialCommandID: c.ID,
		Fact:        session.ChildRunRecorded{Version: 1, Child: row, SystemPrompt: system, CommandID: string(c.ID), CommandDigest: commandDigest},
		Parent:      r.Parent, Prepared: prep, Cancel: cancel, Done: make(chan struct{}),
		Memory: memory, MemoryBlobs: blobs,
	}
	bindChildGoal(&next.Fact, prep)
	next.Fact.UsageBaseline = baseline
	if err := s.ReserveRun(next, r); err != nil {
		cancel()
		prep.Lease.Close()
		return row.Run, err
	}
	r.Mu.Lock()
	for _, input := range r.Fact.PendingMessages {
		if input.Strategy == protocol.InputMessage {
			next.Fact.PendingMessages = append(next.Fact.PendingMessages, input)
		}
	}
	r.Mu.Unlock()
	next.Mu.Lock()
	reply := EnqueueRunRecordLocked(next, "queued")
	next.Mu.Unlock()
	err = next.Parent.WaitChildRecord(reply)
	s.FinishRunAdmission(next, err)
	if err != nil {
		cancel()
		prep.Lease.Close()
		return row.Run, err
	}
	queued = true
	go s.execute(next, runCtx, c.Text, initial)
	return row.Run, nil
}

func (s *SessionSupervisor) Lookup(id protocol.SessionID) (*ManagedRun, error) {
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
		r.Mu.Lock()
		rows = append(rows, s.childRowLocked(r))
		r.Mu.Unlock()
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].CreatedAt.Equal(rows[j].CreatedAt) {
			return rows[i].SessionID < rows[j].SessionID
		}
		return rows[i].CreatedAt.Before(rows[j].CreatedAt)
	})
	return rows, nil
}

func (s *SessionSupervisor) childRowLocked(r *ManagedRun) protocol.ChildSession {
	row := r.Fact.Child
	row.Title = messages.TruncateUTF8(row.Title, 512)
	row.Run.Output = messages.TruncateUTF8(row.Run.Output, 2048)
	if !row.Run.Active() && r.Done != nil {
		select {
		case <-r.Done:
		default:
			row.Run.Status = "settling"
			row.Run.FinishedAt = time.Time{}
		}
	}
	row.DeliveryPending = row.Run.WaitPolicy == "notify" && !r.Fact.Delivered
	row.Capabilities = protocol.AgentCapabilities{Observe: true, Continue: !row.Run.Active() && IsTaskChild(row.Purpose) && row.MergeStatus != "merged", Cancel: row.Run.Active()}
	if row.Approval != nil && row.Purpose == PurposeReview && r.Agent == nil {
		row.Capabilities.Approve = !r.Prepared.NonInteractive
	}
	var live supervision.RuntimeStatus
	if r.Agent != nil && row.Run.Active() {
		live = r.Agent.RunStatus()
	}
	if r.Agent != nil && row.Run.Status == "running" {
		row.Capabilities.Send = IsTaskChild(row.Purpose)
		row.Capabilities.Interrupt = true
		row.Approval, row.Question = live.Approval, live.Question
		if row.Question != nil {
			row.Run.Status = "waiting_question"
		}
		if row.Approval != nil {
			row.Run.Status = "waiting_approval"
			row.Capabilities.Approve = !r.Prepared.NonInteractive
		}
	}
	if r.Agent != nil && row.Run.Active() {
		u, b := live.Usage, r.Fact.UsageBaseline
		row.Run.Usage = protocol.UsageSnapshot{
			InputTokens:  max(0, u.InputTokens-b.InputTokens),
			OutputTokens: max(0, u.OutputTokens-b.OutputTokens),
			CachedTokens: max(0, u.CachedTokens-b.CachedTokens),
			TurnCount:    max(0, u.TurnCount-b.TurnCount),
		}
		row.Run.ToolUses = live.ToolUses
	}
	return row
}

func (s *SessionSupervisor) ChildRowLocked(r *ManagedRun) protocol.ChildSession {
	return s.childRowLocked(r)
}

func (s *SessionSupervisor) OpenReader(ctx context.Context, id protocol.SessionID) (protocol.SessionClient, error) {
	if id == protocol.SessionID(s.root.SessionID()) {
		return s.root, nil
	}
	r, err := s.Lookup(id)
	if err != nil {
		return nil, err
	}
	r.Mu.Lock()
	sid := r.Fact.Child.SessionID
	runID := r.Fact.Child.Run.ID
	r.Mu.Unlock()
	return &ManagedClient{supervisor: s, run: r, id: sid, initialRun: runID}, nil
}
