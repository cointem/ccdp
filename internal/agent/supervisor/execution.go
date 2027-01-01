package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	agentreview "ccdp/internal/agent/review"
	"ccdp/internal/permissions"
	"ccdp/internal/protocol"
	"ccdp/internal/session"
	"ccdp/internal/session/archive"
	"ccdp/internal/supervision"
	"ccdp/internal/tools"
)

func (s *SessionSupervisor) execute(r *ManagedRun, ctx context.Context, text string, initial *archive.Snapshot) {
	defer s.directory.WorkerDone()
	releaseSlot, err := r.Parent.AcquireSlot(ctx, r.Fact.Child.Purpose)
	acquired := err == nil
	defer func() {
		if acquired && releaseSlot != nil {
			releaseSlot()
		}
	}()
	defer func() {
		close(r.Done)
		s.PublishChildOutcome(r)
		s.deliver(r)
	}()
	defer s.directory.Settled(r)
	defer r.WorkspaceLease.Close()
	defer r.Cancel()
	defer r.Prepared.Lease.Close()
	if acquired && IsTaskChild(r.Fact.Child.Purpose) {
		r.Parent.RunChildHook(ctx, true, text)
		defer func() {
			cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			r.Parent.RunChildHook(cleanup, false, r.Fact.Child.Run.Output)
		}()
	}
	if err == nil {
		r.Mu.Lock()
		r.Fact.Child.Run.Status = "starting"
		r.Fact.Child.Run.StartedAt = time.Now().UTC()
		reply := EnqueueRunRecordLocked(r, "starting")
		r.Mu.Unlock()
		err = r.Parent.WaitChildRecord(reply)
		if err == nil {
			s.PublishChildOutcome(r)
		}
	}
	var child ChildHandle
	var output string
	if err == nil && r.ReviewCommand != nil {
		child, output, err = s.executeReview(r, ctx)
	} else {
		if err == nil {
			prep := r.Prepared
			prep.Config = prep.Config.Clone()
			child, err = r.Parent.OpenChild(ctx, OpenRequest{
				Supervisor:    s,
				Prepared:      prep,
				Initial:       initial,
				History:       r.ForkHistory,
				HistorySource: r.Parent,
				MemoryResume:  r.Memory,
				MemoryBlobs:   r.MemoryBlobs,
				RecoveryID:    string(r.Fact.Child.Run.ID) + "-recovery",
			})
		}
		r.ForkHistory = nil
		if err == nil {
			r.Mu.Lock()
			r.Agent = child
			r.Fact.Child.Run.Status = "running"
			reply := EnqueueRunRecordLocked(r, "running")
			r.Mu.Unlock()
			err = r.Parent.WaitChildRecord(reply)
			if err == nil {
				s.PublishChildOutcome(r)
			}
		}
		if err == nil {
			err = s.FlushChildMessages(ctx, r, child)
			if err == nil {
				output, err = s.drive(r, child, ctx, text)
			}
		}
	}

	if child != nil {
		r.Mu.Lock()
		r.Fact.Child.Run.Status = "settling"
		r.Mu.Unlock()
		finished, finishErr := s.finishChild(r, child, initial, output, err, ctx)
		err = errors.Join(err, finishErr, child.CloseContext(context.Background()))
		r.Mu.Lock()
		if finished.Fact.Child.Run.ID != "" {
			finished.Fact.PendingMessages = append([]protocol.InputView(nil), r.Fact.PendingMessages...)
			r.Fact = finished.Fact
			if finished.Fact.Child.Run.Error != "" {
				r.Err = errors.New(finished.Fact.Child.Run.Error)
			}
		}
		r.Memory, r.MemoryBlobs = finished.Records, finished.Artifacts
		r.Mu.Unlock()
		final, _ := child.Snapshot(context.Background())
		r.Mu.Lock()
		final.History = nil
		r.Final = final
		if finished.Records == nil {
			r.Final = protocol.SessionView{SessionID: final.SessionID, Revision: final.Revision, Settings: final.Settings, SandboxRuntime: final.SandboxRuntime, Usage: final.Usage, ContextUsedTokens: final.ContextUsedTokens, LastTurn: final.LastTurn}
		}
		r.Agent = nil
		if failure := child.PersistenceFailure(); failure != nil {
			r.ExecutionBoundaryErr = failure
		}
		r.Mu.Unlock()
	}
	r.Mu.Lock()
	if child == nil {
		SetRunOutcome(r, output, err, ctx)
	}
	if err != nil {
		r.Err = err
		r.Fact.Child.Run.Error = err.Error()
		if r.Fact.Child.Run.Status == "succeeded" {
			r.Fact.Child.Run.Status = "failed"
		}
	}
	reply := EnqueueRunOutcomeLocked(r)
	r.Mu.Unlock()
	persistErr := r.Parent.WaitChildRecord(reply)
	r.Mu.Lock()
	if persistErr != nil {
		r.ExecutionBoundaryErr = persistErr
		r.Err = errors.Join(r.Err, persistErr)
		r.Fact.Child.Run.Status = "failed"
		r.Fact.Child.Run.Error = r.Err.Error()
	} else {
		r.Fact.UsageAccounted = true
	}
	r.Mu.Unlock()
	r.Mu.Lock()
	r.InitialInput = nil
	r.Prepared = PreparedChild{}
	r.Mu.Unlock()
}

func (s *SessionSupervisor) finishChild(r *ManagedRun, child supervision.ChildRuntime, initial *archive.Snapshot, output string, executionErr error, executionCtx context.Context) (supervision.FinishResult, error) {
	r.Mu.Lock()
	request := supervision.FinishRequest{Fact: r.Fact, Output: output, Outcome: r.ReviewOutcome, Cancelled: executionCtx.Err() != nil || errors.Is(executionErr, context.Canceled)}
	r.Mu.Unlock()
	if executionErr != nil {
		request.Error = executionErr.Error()
	}
	var saveErr *agentreview.SaveError
	if errors.As(executionErr, &saveErr) {
		request.SaveError = saveErr.Error()
	}
	if initial != nil {
		baseline, err := s.hooks.UsageFromSession(initial.Usage)
		if err != nil {
			return supervision.FinishResult{}, err
		}
		request.Baseline = baseline
	}
	if request.Fact.Child.BaselineID != "" {
		request.Capture = r.Parent.ChildResultCapture()
	}
	return child.FinishRun(context.Background(), request)
}

func (s *SessionSupervisor) drive(r *ManagedRun, child supervision.ChildRuntime, ctx context.Context, text string) (string, error) {
	return s.driveInput(r, child, ctx, text, "")
}

func (s *SessionSupervisor) driveInput(r *ManagedRun, child supervision.ChildRuntime, ctx context.Context, text, suffix string) (string, error) {
	cmd := protocol.NewSubmitInput(protocol.CommandID("run-input-"+string(r.Fact.Child.Run.ID)+suffix), protocol.SessionID(child.SessionID()), protocol.InputID("run-input-"+string(r.Fact.Child.Run.ID)+suffix), text, protocol.InputFollowup)
	if r.InitialInput != nil && suffix == "" {
		cmd.ID = r.InitialCommandID
		cmd.Input = r.InitialInput
	}
	return supervision.Drive(ctx, child, cmd, ChildRunBoundary{Supervisor: s, Run: r, Child: child})
}

// ChildRunBoundary serializes completion with follow-up admission. The driver
// cannot expose idle until this directory reservation changes to settling.
type ChildRunBoundary struct {
	Supervisor *SessionSupervisor
	Run        *ManagedRun
	Child      supervision.ChildRuntime
}

func (b ChildRunBoundary) Changes() <-chan struct{} {
	b.Run.Mu.Lock()
	defer b.Run.Mu.Unlock()
	if b.Run.CommandChanges == nil {
		b.Run.CommandChanges = make(chan struct{}, 1)
	}
	return b.Run.CommandChanges
}

func (b ChildRunBoundary) InputStarted(ctx context.Context) error {
	b.Run.Mu.Lock()
	b.Run.InputStarted = true
	b.Run.Mu.Unlock()
	return b.Supervisor.FlushChildMessages(ctx, b.Run, b.Child)
}

func (b ChildRunBoundary) Publish(update protocol.Update) {
	b.Run.Mu.Lock()
	row := b.Supervisor.childRowLocked(b.Run)
	b.Run.Mu.Unlock()
	b.Supervisor.PublishChild(row, &update, b.Run.Parent)
}

func (b ChildRunBoundary) FinishIfIdle(ctx context.Context, prior protocol.TurnID) (protocol.SessionView, bool, error) {
	b.Run.Mu.Lock()
	defer b.Run.Mu.Unlock()
	view, err := b.Child.Snapshot(ctx)
	if err != nil {
		return view, false, err
	}
	done := b.Run.CommandsInFlight == 0 && !view.Busy && view.LastTurn != nil && view.LastTurn.TurnID != prior && (!hasTurnStartingInput(view.PendingInputs) || view.LastTurn.Status != protocol.TurnSucceeded)
	if done {
		b.Run.Fact.Child.Run.FinishedAt = time.Now().UTC()
		b.Run.Fact.Child.Run.Status = "settling"
	}
	return view, done, nil
}

func (s *SessionSupervisor) Deliver(r *ManagedRun) { s.deliver(r) }

func (s *SessionSupervisor) deliver(r *ManagedRun) {
	select {
	case <-r.Done:
	default:
		return
	}
	r.Mu.Lock()
	fact := r.Fact
	r.Mu.Unlock()
	if fact.Delivered || !fact.UsageAccounted || fact.Child.Run.Active() || fact.Child.Run.WaitPolicy != "notify" {
		return
	}
	if r.Parent.IsClosed() {
		return
	}
	cursor := AgentReadCursor{Agent: fact.Child.SessionID, View: "result", Run: fact.Child.Run.ID}
	page := protocol.AgentReadPage{AgentID: fact.Child.SessionID, View: "result", Outcome: fact.Child.Run.Status}
	body := fact.Child.Run.Output
	if fact.Child.Run.Error != "" {
		body += "\nError: " + fact.Child.Run.Error
	}
	budget := r.Parent.ChildResultBudget()
	if budget <= 0 {
		budget = tools.DefaultOutputLimit
	}
	encoded, err := EncodeAgentTextPage(page, cursor, body, false, budget)
	if err != nil {
		r.Parent.MarkPersistenceFailure(err)
		return
	}
	if err = json.Unmarshal([]byte(encoded), &page); err != nil {
		r.Parent.MarkPersistenceFailure(err)
		return
	}
	text := protocol.EncodeCollaboration(protocol.CollaborationMessage{Kind: "final_result", AgentID: fact.Child.SessionID, Name: fact.Child.Name, Text: page.Text, Outcome: fact.Child.Run.Status, Cursor: page.NextCursor})
	cmd := protocol.NewSubmitInput(protocol.CommandID(fact.DeliveryID), fact.Child.ParentSessionID, protocol.InputID(fact.DeliveryID), text, protocol.InputMessage)
	receipt, err := r.Parent.AdmitMessage(cmd)
	if err == nil && !receipt.Rejected() {
		r.Mu.Lock()
		r.Fact.Delivered = true
		reply := EnqueueRunRecordLocked(r, "delivered")
		r.Mu.Unlock()
		err = r.Parent.WaitChildRecord(reply)
		if err != nil {
			r.Mu.Lock()
			r.Fact.Delivered = false
			r.Mu.Unlock()
		}
		s.PublishChildOutcome(r)
	}
}

func (s *SessionSupervisor) readChildOutboxes() {
	ctx := s.root.RootContext()
	for _, r := range s.directory.Runs() {
		if err := ctx.Err(); err != nil {
			s.recoveryErr = err
			return
		}
		if r.Fact.UsageAccounted {
			continue
		}
		if r.Fact.Child.Run.Status == "unknown" {
			r.Fact.DeliveryID = "child-result-" + string(r.Fact.Child.Run.ID)
		}
		records := r.Memory
		if records == nil {
			var err error
			records, _, _, err = s.ReadRecordedSessionRecords(ctx, r.Fact.Child.SessionID)
			if err != nil {
				if !errors.Is(err, os.ErrNotExist) {
					r.Fact.Child.Run.Error = fmt.Sprintf("child history unavailable: %v", err)
					r.Err = err
				}
				continue
			}
		}
		found := false
		for _, record := range records {
			fact, ok := record.Event.(*session.ChildRunRecorded)
			if ok && fact.Child.Run.ID == r.Fact.Child.Run.ID && fact.Child.SessionID == r.Fact.Child.SessionID && fact.Child.ParentSessionID == r.Fact.Child.ParentSessionID && !fact.Child.Run.Active() {
				pending := r.Fact.PendingMessages
				r.Fact = *fact
				r.Fact.PendingMessages = pending
				found = true
			}
		}
		if !found {
			if snapshot, err := archive.FromRecords(records, string(r.Fact.Child.SessionID)); err == nil {
				u, err := s.hooks.UsageFromSession(snapshot.Usage)
				if err != nil {
					continue
				}
				b := r.Fact.UsageBaseline
				r.Fact.Child.Run.Usage = protocol.UsageSnapshot{InputTokens: max(0, u.InputTokens-b.InputTokens), OutputTokens: max(0, u.OutputTokens-b.OutputTokens), CachedTokens: max(0, u.CachedTokens-b.CachedTokens), TurnCount: max(0, u.TurnCount-b.TurnCount)}
			}
		}
	}
}

func (s *SessionSupervisor) StartRecovery() {
	s.recoverOnce.Do(func() {
		if !s.directory.StartBackground() {
			return
		}
		go func() {
			defer s.directory.BackgroundDone()
			s.CleanupMergedWorkspaces()
			ticker := time.NewTicker(time.Second)
			defer ticker.Stop()
			for {
				runs := make([]*ManagedRun, 0, len(s.directory.Runs()))
				for _, r := range s.directory.Runs() {
					runs = append(runs, r)
				}
				for _, r := range runs {
					if s.root.RootContext().Err() != nil {
						return
					}
					select {
					case <-r.Done:
					default:
						continue
					}
					r.Mu.Lock()
					if r.Fact.DeliveryID != "" && !r.Fact.UsageAccounted {
						reply := EnqueueRunOutcomeLocked(r)
						r.Mu.Unlock()
						err := r.Parent.WaitChildRecord(reply)
						r.Mu.Lock()
						if err != nil {
							r.Err = err
						} else {
							r.Fact.UsageAccounted = true
						}
					}
					r.Mu.Unlock()
					s.deliver(r)
				}
				select {
				case <-s.root.RootContext().Done():
					return
				case <-ticker.C:
				}
			}
		}()
	})
}

func (s *SessionSupervisor) executeReview(r *ManagedRun, ctx context.Context) (ChildHandle, string, error) {
	var child ChildHandle
	policy := r.Parent.ChildPolicy()
	ctx = agentreview.WithSource(ctx, r.Prepared.Config.Workspace, policy)
	preparationCtx := agentreview.WithGitAuthorization(ctx, func(ctx context.Context, args map[string]any) error {
		return s.AuthorizeReviewGit(r, ctx, args)
	})
	output, outcome, err := r.Parent.RunReviewWith(preparationCtx, *r.ReviewCommand, func(runCtx context.Context, prompt string) (string, error) {
		prep := r.Prepared
		prep.Config = prep.Config.Clone()
		agentreview.BindInstructions(&prep.Config)
		prep.Config.SessionID = string(r.Fact.Child.SessionID)
		var openErr error
		child, openErr = r.Parent.OpenChild(runCtx, OpenRequest{
			Supervisor: s,
			Prepared:   prep,
		})
		if openErr != nil {
			return "", openErr
		}
		r.Mu.Lock()
		r.Agent = child
		r.Fact.Child.Workspace = prep.Config.Workspace
		r.Fact.Child.Run.Status = "running"
		reply := EnqueueRunRecordLocked(r, "running")
		r.Mu.Unlock()
		if err := r.Parent.WaitChildRecord(reply); err != nil {
			return "", err
		}
		s.PublishChildOutcome(r)
		if err := s.FlushChildMessages(ctx, r, child); err != nil {
			return "", err
		}
		raw, err := s.drive(r, child, runCtx, prompt)
		if err == nil && strings.TrimSpace(raw) == "" && child.CanFinalizeReview(runCtx) {
			r.Mu.Lock()
			r.Fact.Child.Run.FinishedAt = time.Time{}
			r.Fact.Child.Run.Status = "running"
			r.Mu.Unlock()
			raw, err = s.driveInput(r, child, runCtx, "请基于已经完成的检查输出最终 Markdown 报告，明确尚未检查的部分。不要继续调用工具。", "-final-report")
		}
		return raw, err
	})
	r.Mu.Lock()
	r.ReviewOutcome = outcome
	r.Mu.Unlock()
	if child == nil {
		prep := r.Prepared
		prep.Config = prep.Config.Clone()
		agentreview.BindInstructions(&prep.Config)
		var createErr error
		child, createErr = r.Parent.OpenChild(ctx, OpenRequest{
			Supervisor: s,
			Prepared:   prep,
		})
		err = errors.Join(err, createErr)
		if child != nil {
			r.Mu.Lock()
			r.Agent = child
			r.Mu.Unlock()
		}
	}
	if child != nil {
		if output == "" && err != nil {
			output = "审查未完成：" + err.Error()
		}
		err = errors.Join(err, child.AppendReviewReport(string(r.ReviewCommand.ID), output))
		child.PublishState()
	}
	return child, output, err
}

func (s *SessionSupervisor) AuthorizeReviewGit(r *ManagedRun, ctx context.Context, args map[string]any) error {
	p := r.Prepared.Permissions
	if denied, reason := p.HardDeny("Bash", args); denied {
		return errors.New(reason)
	}
	decision, reason := p.Check("Bash", args, permissions.KindShell)
	if decision == permissions.DecisionDeny {
		return errors.New(reason)
	}
	if decision != permissions.DecisionAsk {
		return ctx.Err()
	}
	if r.Prepared.NonInteractive {
		return fmt.Errorf("review preparation requires approval: %s", reason)
	}
	raw, _ := json.Marshal(args)
	reply := make(chan bool, 1)
	r.Mu.Lock()
	r.ReviewApprovalReply = reply
	r.Fact.Child.Approval = &protocol.ApprovalView{ID: s.hooks.NextRuntimeID("review-approval"), Tool: "Bash", Reason: reason, Args: raw}
	r.Fact.Child.Run.Status = "waiting_approval"
	row := s.childRowLocked(r)
	r.Mu.Unlock()
	s.PublishChild(row, nil)
	defer func() {
		r.Mu.Lock()
		r.ReviewApprovalReply, r.Fact.Child.Approval = nil, nil
		r.Fact.Child.Run.Status = "starting"
		row := s.childRowLocked(r)
		r.Mu.Unlock()
		s.PublishChild(row, nil)
	}()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case approved := <-reply:
		if !approved {
			return errors.New("review preparation was not approved")
		}
		return ctx.Err()
	}
}
