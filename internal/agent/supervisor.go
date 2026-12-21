package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"ccdp/internal/atomicfile"
	"ccdp/internal/config"
	"ccdp/internal/fsops"
	"ccdp/internal/mcp"
	"ccdp/internal/messages"
	"ccdp/internal/plugin"
	"ccdp/internal/protocol"
	"ccdp/internal/session"
	"ccdp/internal/session/journal"
	"ccdp/internal/supervision"
	"ccdp/internal/tools"
)

// SessionSupervisor adapts application resources to the independent run directory.
// Each session owner writes its own log. Cross-owner waits release run and
// directory locks; publicationMu only orders short admission/view transitions.
type SessionSupervisor struct {
	directory      supervision.Supervisor[*managedRun]
	publicationMu  sync.Mutex // orders admission and child view publication, never held over I/O
	root           supervisorRoot
	sessionDir     string
	memory         bool
	memoryChildren map[protocol.RunID]memoryRunRecords
	recoveryErr    error
	recoverOnce    sync.Once
}

type managedRun struct {
	followupMu           sync.Mutex    // serialize parent assignments across idle-to-running admission
	inputStarted         bool          // the original assignment has reached the child
	handoff              chan struct{} // previous run mailbox waits for continuation admission
	commandsInFlight     int
	commandChanges       chan struct{}
	reviewOutcome        protocol.ExecutionOutcome
	workspaceLease       *atomicfile.Lock
	reviewApprovalReply  chan bool
	reviewCommand        *protocol.Command
	initialInput         *protocol.SubmitInput
	initialCommandID     protocol.CommandID
	forkHistory          []messages.Message
	mu                   sync.Mutex
	fact                 session.ChildRunRecorded
	parent               childParent
	agent                supervision.ChildRuntime
	cancel               context.CancelFunc
	done                 chan struct{}
	cfg                  config.Config
	opts                 Options
	lease                *mcp.StepLease
	toolLease            *tools.Lease
	preHooks             []plugin.PreToolHook
	final                protocol.SessionView
	memory               []session.Record
	memoryBlobs          journal.ArtifactAccess
	err                  error
	executionBoundaryErr error
}

func newSessionSupervisor(root *Agent, memoryChildren map[protocol.RunID]memoryRunRecords) *SessionSupervisor {
	s := &SessionSupervisor{root: root, sessionDir: root.services.cfg.SessionDir, memory: root.services.cfg.NoSessionPersistence, memoryChildren: memoryChildren}
	ctx := root.rootContext()
	if err := ctx.Err(); err != nil {
		s.recoveryErr = err
		return s
	}
	firstSeen := make(map[protocol.RunID]session.Cursor)
	currentRun := make(map[protocol.SessionID]session.Cursor)
	if p := root.persistenceHandle(); p != nil {
		if records, err := p.Read(session.Beginning); err == nil {
			for _, record := range records {
				if err := ctx.Err(); err != nil {
					s.recoveryErr = err
					return s
				}
				if fact, ok := record.Event.(*session.ChildRunRecorded); ok && fact.Child.ParentSessionID == protocol.SessionID(root.conversation.sessionID) {
					copy := *fact
					if copy.Child.Run.Active() {
						copy.Child.Run.Status = "unknown"
						copy.Child.Run.Error = "previous process ended before this run settled"
					}
					done := make(chan struct{})
					close(done)
					r := &managedRun{fact: copy, parent: root, done: done}
					if saved, ok := memoryChildren[copy.Child.Run.ID]; ok {
						r.memory, r.memoryBlobs = saved.records, saved.blobs
					}
					if firstSeen[copy.Child.Run.ID] == 0 {
						firstSeen[copy.Child.Run.ID] = record.Seq
					}
					// A delayed delivery receipt for an older run must not move
					// the session pointer backwards after a continuation was queued.
					if firstSeen[copy.Child.Run.ID] >= currentRun[copy.Child.SessionID] {
						s.directory.Restore(copy.Child, r, true)
						currentRun[copy.Child.SessionID] = firstSeen[copy.Child.Run.ID]
					}
					s.directory.Restore(copy.Child, r, false)
				}
			}
		} else {
			s.recoveryErr = err
		}
	}
	s.readChildOutboxes()
	for _, run := range s.directory.Children() {
		s.projectOutstandingWork(s.childRowLocked(run))
	}
	return s
}

func (a *Agent) Sessions() protocol.SessionDirectory { return a.services.supervisor }

// SetChildInteraction is an application-owned human input capability. Merely
// opening an observer must never enable approvals.
func (a *Agent) SetChildInteraction(enabled bool) {
	if a.services.supervisor == nil {
		return
	}
	a.services.supervisor.directory.SetInteractive(enabled)
}

func (s *SessionSupervisor) reserveRun(r, previous *managedRun) error {
	s.publicationMu.Lock()
	defer s.publicationMu.Unlock()
	if err := s.directory.Reserve(r.fact.Child, r, previous); err != nil {
		return err
	}
	if previous != nil {
		previous.mu.Lock()
		previous.handoff = make(chan struct{})
		previous.mu.Unlock()
	}
	return nil
}
func (s *SessionSupervisor) finishRunAdmission(r *managedRun, err error) {
	s.publicationMu.Lock()
	defer s.publicationMu.Unlock()
	previous := s.directory.Current(r.fact.Child.SessionID)
	s.directory.FinishAdmission(r.fact.Child.SessionID, r, err)
	if previous != nil {
		previous.mu.Lock()
		if previous.handoff != nil {
			close(previous.handoff)
			previous.handoff = nil
		}
		previous.mu.Unlock()
	}
	if err == nil {
		r.mu.Lock()
		row := s.childRowLocked(r)
		r.mu.Unlock()
		s.publishChild(row, nil, r.parent)
	}

}

func (s *SessionSupervisor) close() {
	for _, r := range s.directory.CloseAdmission() {
		r.mu.Lock()
		if r.cancel != nil {
			r.cancel()
		}
		r.mu.Unlock()
	}
	_ = s.directory.Wait(context.Background(), true)
}

// revokeCapabilities cancels every descendant run owned by this supervisor
// and joins its child Agents before a parent capability revocation commits.
// A child may outlive the parent tool step (notify mode) while retaining the
// frozen capability ceiling from that step, so waiting only for the parent
// turn is not sufficient.
func (s *SessionSupervisor) revokeCapabilities(ctx context.Context) error {
	if s == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	runs, _ := s.directory.StopAdmission(false)
	for _, run := range runs {
		run.mu.Lock()
		if run.cancel != nil {
			run.cancel()
		}
		run.mu.Unlock()
	}

	var revokeErr error
	// The execution owner finalizes each cancelled child, including its outbox.
	// Closing a child here could release its writer before FinishRun admission.
	if err := s.directory.Wait(ctx, false); err != nil {
		revokeErr = errors.Join(revokeErr, fmt.Errorf("wait for child runs: %w", err))
	}
	if revokeErr != nil {
		return revokeErr
	}
	s.directory.ReopenAdmission()
	return nil
}

func (s *SessionSupervisor) stopTree(ctx context.Context, id protocol.CommandID) error {
	runs, err := s.directory.StopAdmission(true)
	if err != nil {
		return err
	}
	for _, r := range runs {
		r.mu.Lock()
		if r.cancel != nil {
			r.cancel()
		}
		r.mu.Unlock()
	}
	defer s.directory.ReopenAdmission()
	receipt, err := s.root.Submit(ctx, protocol.Command{ID: id, SessionID: protocol.SessionID(s.root.SessionID()), Type: protocol.CommandStop})
	if err != nil {
		return err
	}
	if receipt.Rejected() {
		return errors.New("root rejected tree stop")
	}
	if err := s.root.WaitChildren(ctx); err != nil {
		return err
	}
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		view, err := s.root.Snapshot(ctx)
		if err != nil {
			return err
		}
		if !view.Busy {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// WaitChildren lets headless clients keep the application alive until explicit
// background work settles. Observing a terminal page does not call this.
func (a *Agent) WaitChildren(ctx context.Context) error {
	if a.services.supervisor == nil {
		return nil
	}
	s := a.services.supervisor
	for {
		runs := s.directory.Children()
		active := false
		for _, r := range runs {
			select {
			case <-r.done:
			default:
				active = true
				select {
				case <-r.done:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
		}
		if !active {
			return nil
		}
	}
}

func (parent *Agent) prepareChild(purpose, system string) (config.Config, Options, *mcp.StepLease, *tools.Lease, []plugin.PreToolHook, error) {
	parent.settingsCommitMu.Lock()
	defer parent.settingsCommitMu.Unlock()
	cfg, opts, err := childOptionsFromParent(parent, purpose)
	if err != nil {
		return cfg, opts, nil, nil, nil, err
	}
	parent.mu.Lock()
	var lease *mcp.StepLease
	var catalog *tools.Lease
	var hooks []plugin.PreToolHook
	expired := false
	if step := parent.children.childStep; step != nil && parent.turn.busy && step.turn == parent.sequences.turnSeq {
		lease = step.mcpLease.Retain()
		expired = step.mcpLease != nil && lease == nil
		catalog = step.toolLease
		hooks = append(hooks, step.preHooks...)
	} else if parent.services.mcp != nil {
		lease = parent.services.mcp.AcquireStep(parent.services.registry)
		catalog = lease.Tools
		hooks = parent.services.gohooks.SnapshotPreTool()
	} else {
		catalog = parent.services.registry.Acquire()
		hooks = parent.services.gohooks.SnapshotPreTool()
	}
	parent.mu.Unlock()
	if expired {
		return cfg, opts, nil, nil, nil, errors.New("parent step lease ended while preparing child; retry at the next safe boundary")
	}
	if lease != nil {
		catalog = lease.Tools
	}
	if system == "" {
		system = SubagentDefaultSystem
	}
	if purpose == childPurposeGuardian {
		system = GuardianSystem
	}
	cfg.SystemPrompt = system
	opts.goalOwner, opts.goalOwnerID = parent.goalAccount()
	return cfg, opts, lease, catalog, hooks, nil
}

func (s *SessionSupervisor) prepare(parent childParent, purpose, system string) (config.Config, Options, *mcp.StepLease, *tools.Lease, []plugin.PreToolHook, error) {
	cfg, opts, lease, catalog, hooks, err := parent.prepareChild(purpose, system)
	if err != nil {
		return cfg, opts, lease, catalog, hooks, err
	}
	opts.Supervisor = s
	opts.RootContext = s.root.rootContext()
	opts.NonInteractive = !s.directory.Interactive() || purpose == childPurposeGuardian
	return cfg, opts, lease, catalog, hooks, nil
}

func (s *SessionSupervisor) launch(parent *Agent, ctx context.Context, task childTask, purpose string, callID string) (*managedRun, error) {
	return s.launchWithReview(parent, ctx, task, purpose, callID, nil)
}

func (s *SessionSupervisor) launchWithReview(parent *Agent, ctx context.Context, task childTask, purpose string, callID string, review *protocol.Command) (*managedRun, error) {
	if ctx == nil {
		ctx = parent.lifecycle.rootCtx
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if purpose == childPurposeGuardian {
		task.Role, task.WorkspaceMode, task.ContextMode = "explorer", "shared", "fresh"
	}
	var taskErr error
	task, taskErr = resolveChildTask(task)
	if taskErr != nil {
		return nil, taskErr
	}
	if strings.TrimSpace(task.Description) == "" {
		return nil, errors.New("child: description is required")
	}
	cfg, opts, lease, catalog, hooks, err := s.prepare(parent, purpose, task.SystemPrompt)
	if err != nil {
		return nil, err
	}
	policy := task.WaitPolicy
	if policy == "" {
		policy = "join"
	}
	if policy != "join" && policy != "notify" && policy != "observe" {
		lease.Close()
		return nil, errors.New("child: wait_policy must be join or notify")
	}
	sid := protocol.SessionID(newSessionID())
	cfg.SessionID = string(sid)
	var childWorkspace, baselineID string
	var workspaceLease *atomicfile.Lock
	queued := false
	if isTaskChild(purpose) {
		childWorkspace, baselineID, err = parent.prepareChildWorkspace(ctx, task, &cfg, &opts)
		if err != nil {
			lease.Close()
			return nil, err
		}
		if baselineID != "" {
			workspaceLease, err = fsops.LeaseWorkspace(childWorkspace)
			if err != nil {
				lease.Close()
				return nil, err
			}
			defer func() {
				if !queued {
					_ = parent.removeChildWorkspace(context.Background(), childWorkspace)
					workspaceLease.Close()
				}
			}()
		}
	}
	parent.mu.Lock()
	turnID := fmt.Sprintf("%d", parent.sequences.turnSeq)
	parent.mu.Unlock()
	row := protocol.ChildSession{SessionID: sid, RootSessionID: protocol.SessionID(s.root.SessionID()), ParentSessionID: protocol.SessionID(parent.conversation.sessionID),
		Role: task.Role, WorkspaceMode: task.WorkspaceMode, Name: task.Name, Workspace: childWorkspace, BaselineID: baselineID,
		DelegationID: protocol.DelegationID(nextRuntimeID("delegation")), ParentTurnID: protocol.TurnID(turnID), ParentCallID: protocol.CallID(callID),
		Title: task.Description, Purpose: purpose, CreatedAt: time.Now().UTC(),
		Run: protocol.RunView{ID: protocol.RunID(nextRuntimeID("run")), Status: "queued", WaitPolicy: policy}}
	if policy == "notify" {
		ctx = s.root.rootContext()
	}
	runCtx, cancel := context.WithCancel(ctx)
	r := &managedRun{workspaceLease: workspaceLease, reviewCommand: review, fact: session.ChildRunRecorded{Version: 1, Child: row, SystemPrompt: cfg.SystemPrompt},
		parent: parent, cfg: cfg, opts: opts, lease: lease, toolLease: catalog, preHooks: hooks, cancel: cancel, done: make(chan struct{})}
	bindChildGoal(&r.fact, opts)
	if err := s.reserveRun(r, nil); err != nil {
		cancel()
		lease.Close()
		return nil, err
	}
	r.mu.Lock()
	reply := enqueueRunRecordLocked(r, "queued")
	r.mu.Unlock()
	err = r.parent.waitChildRecord(reply)
	s.finishRunAdmission(r, err)
	if err != nil {
		cancel()
		lease.Close()
		return nil, err
	}
	queued = true
	if task.ContextMode == "fork" {
		parent.mu.Lock()
		r.forkHistory = cloneForkHistory(parent.conversation.durable.History)
		parent.mu.Unlock()
	}
	go s.execute(r, runCtx, task.Description, nil)
	return r, nil
}

// Caller holds r.mu so enqueue freezes the fact before another transition.
// The caller must unlock before waiting for the owner's acknowledgement.
func enqueueRunRecordLocked(r *managedRun, transition string) <-chan error {
	return r.parent.enqueueChildRecord(supervision.RunRecord{TransactionID: "child-" + string(r.fact.Child.Run.ID) + "-" + transition, Fact: r.fact})
}

func setRunOutcome(r *managedRun, output string, err error, ctx context.Context) {
	failure, saveFailure := "", ""
	if err != nil {
		failure = err.Error()
	}
	var saveErr *reviewSaveError
	if errors.As(err, &saveErr) {
		saveFailure = saveErr.Error()
	}
	supervision.SetOutcome(&r.fact, output, failure, saveFailure, r.reviewOutcome, errors.Is(err, context.Canceled) || ctx.Err() != nil, time.Now().UTC())
	r.err = err
}

// Terminal catalog acknowledgement follows per-attempt accounting. Recovery
// retries inspect its durable marker and never charge aggregate run usage again.
// Caller holds r.mu, unlocks before waiting, then sets UsageAccounted under
// r.mu only after a successful acknowledgement.
func enqueueRunOutcomeLocked(r *managedRun) <-chan error {
	// Every descendant attempt was already charged by the root owner. The
	// terminal catalog receipt must not write another absolute UsageChanged:
	// doing so could replace newer parent usage with a captured older total.
	return r.parent.enqueueChildRecord(supervision.RunRecord{TransactionID: "child-outcome-" + string(r.fact.Child.Run.ID), Fact: r.fact, Terminal: true})
}
