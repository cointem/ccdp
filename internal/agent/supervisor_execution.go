package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	"ccdp/internal/config"
	"ccdp/internal/protocol"
	"ccdp/internal/session"
	"ccdp/internal/session/archive"
	"ccdp/internal/supervision"
	"ccdp/internal/tools"
)

func (s *SessionSupervisor) execute(r *managedRun, ctx context.Context, text string, initial *archive.Snapshot) {
	defer s.directory.WorkerDone()
	slots := r.parent.childSlotsForRun(r.fact.Child.Purpose)
	acquired := false
	defer func() {
		if acquired {
			slots.release()
		}
	}()
	defer func() {
		close(r.done)
		s.publishChildOutcome(r)
		s.deliver(r)
	}()
	defer s.directory.Settled(r)
	defer r.workspaceLease.Close()
	defer r.cancel()
	defer r.lease.Close()
	err := slots.acquire(ctx)
	acquired = err == nil
	if acquired && isTaskChild(r.fact.Child.Purpose) {
		r.parent.runChildHook(ctx, true, text)
		defer func() {
			cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			r.parent.runChildHook(cleanup, false, r.fact.Child.Run.Output)
		}()
	}
	if err == nil {
		r.mu.Lock()
		r.fact.Child.Run.Status = "starting"
		r.fact.Child.Run.StartedAt = time.Now().UTC()
		reply := enqueueRunRecordLocked(r, "starting")
		r.mu.Unlock()
		err = r.parent.waitChildRecord(reply)
		if err == nil {
			s.publishChildOutcome(r)
		}
	}
	var child *Agent
	var output string
	if err == nil && r.reviewCommand != nil {
		child, output, err = s.executeReview(r, ctx)
	} else {
		if err == nil {
			factory := childFactory{
				config: cloneConfig(&r.cfg), options: r.opts, initial: initial,
				history: r.forkHistory, historySource: r.parent,
				tools: r.toolLease, preHooks: r.preHooks,
				recoveryID: string(r.fact.Child.Run.ID) + "-recovery",
			}
			child, err = factory.openAgent(ctx)
		}
		// Release the copied prefix even if cancellation prevented construction.
		r.forkHistory = nil
		if err == nil {
			r.mu.Lock()
			r.agent = child
			r.fact.Child.Run.Status = "running"
			reply := enqueueRunRecordLocked(r, "running")
			r.mu.Unlock()
			err = r.parent.waitChildRecord(reply)
			if err == nil {
				s.publishChildOutcome(r)
			}
		}
		if err == nil {
			err = s.flushChildMessages(ctx, r, child)
			if err == nil {
				output, err = s.drive(r, child, ctx, text)
			}
		}
	}

	if child != nil {
		r.mu.Lock()
		r.fact.Child.Run.Status = "settling"
		r.mu.Unlock()
		finished, finishErr := s.finishChild(r, child, initial, output, err, ctx)
		err = errors.Join(err, finishErr, child.CloseContext(context.Background()))
		r.mu.Lock()
		if finished.Fact.Child.Run.ID != "" {
			finished.Fact.PendingMessages = append([]protocol.InputView(nil), r.fact.PendingMessages...)
			r.fact = finished.Fact
			if finished.Fact.Child.Run.Error != "" {
				r.err = errors.New(finished.Fact.Child.Run.Error)
			}
		}
		r.memory, r.memoryBlobs = finished.Records, finished.Artifacts
		r.mu.Unlock()
		final, _ := child.Snapshot(context.Background())
		r.mu.Lock()
		// The transcript is bounded; retaining History here would keep every
		// completed child runtime's full conversation resident indefinitely.
		final.History = nil
		r.final = final
		if finished.Records == nil {
			r.final = protocol.SessionView{SessionID: final.SessionID, Revision: final.Revision, Settings: final.Settings, SandboxRuntime: final.SandboxRuntime, Usage: final.Usage, ContextUsedTokens: final.ContextUsedTokens, LastTurn: final.LastTurn}
		}
		r.agent = nil
		if failure := child.PersistenceFailure(); failure != nil {
			r.executionBoundaryErr = failure
		}
		r.mu.Unlock()
	}
	r.mu.Lock()
	if child == nil {
		setRunOutcome(r, output, err, ctx)
	}
	if err != nil {
		r.err = err
		r.fact.Child.Run.Error = err.Error()
		if r.fact.Child.Run.Status == "succeeded" {
			r.fact.Child.Run.Status = "failed"
		}
	}
	reply := enqueueRunOutcomeLocked(r)
	r.mu.Unlock()
	persistErr := r.parent.waitChildRecord(reply)
	r.mu.Lock()
	if persistErr != nil {
		r.executionBoundaryErr = persistErr
		r.err = errors.Join(r.err, persistErr)
		r.fact.Child.Run.Status = "failed"
		r.fact.Child.Run.Error = r.err.Error()
	} else {
		r.fact.UsageAccounted = true
	}
	r.mu.Unlock()
	// Retain only immutable data after settlement. Cold continuation rebinds
	// capabilities explicitly, not by retaining closed providers and transports.
	r.mu.Lock()
	r.initialInput = nil
	r.opts = Options{}
	r.toolLease = nil
	r.preHooks = nil
	r.cfg = config.Config{}
	r.lease = nil
	r.mu.Unlock()
}

func (s *SessionSupervisor) drive(r *managedRun, child supervision.ChildRuntime, ctx context.Context, text string) (string, error) {
	return s.driveInput(r, child, ctx, text, "")
}

func (s *SessionSupervisor) driveInput(r *managedRun, child supervision.ChildRuntime, ctx context.Context, text, suffix string) (string, error) {
	cmd := protocol.NewSubmitInput(protocol.CommandID("run-input-"+string(r.fact.Child.Run.ID)+suffix), protocol.SessionID(child.SessionID()), protocol.InputID("run-input-"+string(r.fact.Child.Run.ID)+suffix), text, protocol.InputFollowup)
	if r.initialInput != nil && suffix == "" {
		cmd.ID = r.initialCommandID
		cmd.Input = r.initialInput
	}
	return supervision.Drive(ctx, child, cmd, childRunBoundary{supervisor: s, run: r, child: child})
}

// childRunBoundary serializes completion with follow-up admission. The driver
// cannot expose idle until this directory reservation changes to settling.
type childRunBoundary struct {
	supervisor *SessionSupervisor
	run        *managedRun
	child      supervision.ChildRuntime
}

// Deliver assignments accepted while the child waited for a worker slot only
// after the original task has been admitted. Both keep their durable input IDs.
func (b childRunBoundary) InputStarted(ctx context.Context) error {
	b.run.mu.Lock()
	b.run.inputStarted = true
	b.run.mu.Unlock()
	return b.supervisor.flushChildMessages(ctx, b.run, b.child)
}

func (b childRunBoundary) Publish(update protocol.Update) {
	b.run.mu.Lock()
	row := b.supervisor.childRowLocked(b.run)
	b.run.mu.Unlock()
	b.supervisor.publishChild(row, &update, b.run.parent)
}
func (b childRunBoundary) FinishIfIdle(ctx context.Context, prior protocol.TurnID) (protocol.SessionView, bool, error) {
	b.run.mu.Lock()
	defer b.run.mu.Unlock()
	view, err := b.child.Snapshot(ctx)
	if err != nil {
		return view, false, err
	}
	done := b.run.commandsInFlight == 0 && !view.Busy && view.LastTurn != nil && view.LastTurn.TurnID != prior && (!hasTurnStartingInput(view.PendingInputs) || view.LastTurn.Status != protocol.TurnSucceeded)
	if done {
		b.run.fact.Child.Run.FinishedAt = time.Now().UTC()
		b.run.fact.Child.Run.Status = "settling"
	}
	return view, done, nil
}

func (s *SessionSupervisor) deliver(r *managedRun) {
	// Recovery retries use this same path. A saved outbox can precede the
	// final cleanup hooks, so it alone is not a readiness signal.
	select {
	case <-r.done:
	default:
		return
	}
	r.mu.Lock()
	fact := r.fact
	r.mu.Unlock()
	if fact.Delivered || !fact.UsageAccounted || fact.Child.Run.Active() || fact.Child.Run.WaitPolicy != "notify" {
		return
	}
	closed := r.parent.childParentClosed()
	if closed {
		return
	}
	// Cancellation stops execution, but the completed child's outcome still
	// belongs in the parent's inbox. InputMessage never starts another turn.
	cursor := agentReadCursor{Agent: fact.Child.SessionID, View: "result", Run: fact.Child.Run.ID}
	page := protocol.AgentReadPage{AgentID: fact.Child.SessionID, View: "result", Outcome: fact.Child.Run.Status}
	body := fact.Child.Run.Output
	if fact.Child.Run.Error != "" {
		body += "\nError: " + fact.Child.Run.Error
	}
	budget := r.parent.childResultBudget()
	if budget <= 0 {
		budget = tools.DefaultOutputLimit
	}
	encoded, err := encodeAgentTextPage(page, cursor, body, false, budget)
	if err != nil {
		r.parent.markPersistenceFailure(err)
		return
	}
	if err = json.Unmarshal([]byte(encoded), &page); err != nil {
		r.parent.markPersistenceFailure(err)
		return
	}
	text := protocol.EncodeCollaboration(protocol.CollaborationMessage{Kind: "final_result", AgentID: fact.Child.SessionID, Name: fact.Child.Name, Text: page.Text, Outcome: fact.Child.Run.Status, Cursor: page.NextCursor})
	cmd := protocol.NewSubmitInput(protocol.CommandID(fact.DeliveryID), fact.Child.ParentSessionID, protocol.InputID(fact.DeliveryID), text, protocol.InputMessage)
	receipt, err := r.parent.AdmitMessage(cmd)
	if err == nil && !receipt.Rejected() {
		r.mu.Lock()
		r.fact.Delivered = true
		reply := enqueueRunRecordLocked(r, "delivered")
		r.mu.Unlock()
		err = r.parent.waitChildRecord(reply)
		if err != nil {
			r.mu.Lock()
			r.fact.Delivered = false
			r.mu.Unlock()
		}
		s.publishChildOutcome(r)
	}
}

// Reconcile the child's durable outbox with the parent's catalog. This is a
// read-only pass: constructing an observer never wakes a model or runs a tool.
func (s *SessionSupervisor) readChildOutboxes() {
	ctx := s.root.rootContext()
	for _, r := range s.directory.Runs() {
		if err := ctx.Err(); err != nil {
			s.recoveryErr = err
			return
		}
		if r.fact.UsageAccounted {
			continue
		}
		// An uncompleted run is reported as uncertain, never restarted. A
		// discovered terminal child outbox below replaces this synthetic result.
		if r.fact.Child.Run.Status == "unknown" {
			r.fact.DeliveryID = "child-result-" + string(r.fact.Child.Run.ID)
		}
		records := r.memory
		if records == nil {
			var err error
			records, _, _, err = s.readRecordedSessionRecords(ctx, r.fact.Child.SessionID)
			if err != nil {
				if !errors.Is(err, os.ErrNotExist) {
					r.fact.Child.Run.Error = fmt.Sprintf("child history unavailable: %v", err)
					r.err = err
				}
				continue
			} // a queued child may never have been constructed
		}
		found := false
		for _, record := range records {
			fact, ok := record.Event.(*session.ChildRunRecorded)
			if ok && fact.Child.Run.ID == r.fact.Child.Run.ID && fact.Child.SessionID == r.fact.Child.SessionID && fact.Child.ParentSessionID == r.fact.Child.ParentSessionID && !fact.Child.Run.Active() {
				pending := r.fact.PendingMessages
				r.fact = *fact
				r.fact.PendingMessages = pending
				found = true
			}
		}
		if !found {
			if snapshot, err := archive.FromRecords(records, string(r.fact.Child.SessionID)); err == nil {
				u, err := usageFromSession(snapshot.Usage)
				if err != nil {
					continue
				}
				b := r.fact.UsageBaseline
				r.fact.Child.Run.Usage = protocol.UsageSnapshot{InputTokens: max(0, u.InputTokens-b.InputTokens), OutputTokens: max(0, u.OutputTokens-b.OutputTokens), CachedTokens: max(0, u.CachedTokens-b.CachedTokens), TurnCount: max(0, u.TurnCount-b.TurnCount)}
			}
		}
	}
}

// Execution startup, not observation, owns recovery delivery. Every retry
// uses the original DeliveryID; parent command admission persists deduplication.
func (s *SessionSupervisor) startRecovery() {
	s.recoverOnce.Do(func() {
		if !s.directory.StartBackground() {
			return
		}
		go func() {
			defer s.directory.BackgroundDone()
			s.cleanupMergedWorkspaces()
			ticker := time.NewTicker(time.Second)
			defer ticker.Stop()
			for {
				runs := make([]*managedRun, 0, len(s.directory.Runs()))
				for _, r := range s.directory.Runs() {
					runs = append(runs, r)
				}
				for _, r := range runs {
					if s.root.rootContext().Err() != nil {
						return
					}
					select {
					case <-r.done:
					default:
						continue
					}
					r.mu.Lock()
					if r.fact.DeliveryID != "" && !r.fact.UsageAccounted {
						reply := enqueueRunOutcomeLocked(r)
						r.mu.Unlock()
						err := r.parent.waitChildRecord(reply)
						r.mu.Lock()
						if err != nil {
							r.err = err
						} else {
							r.fact.UsageAccounted = true
						}
					}
					r.mu.Unlock()
					s.deliver(r)
				}
				select {
				case <-s.root.rootContext().Done():
					return
				case <-ticker.C:
				}
			}
		}()
	})
}
