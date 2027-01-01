package supervisor

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	agentreview "ccdp/internal/agent/review"
	"ccdp/internal/atomicfile"
	"ccdp/internal/changes"
	"ccdp/internal/config"
	"ccdp/internal/fsops"
	"ccdp/internal/mcp"
	"ccdp/internal/messages"
	"ccdp/internal/permissions"
	"ccdp/internal/protocol"
	"ccdp/internal/sandbox"
	"ccdp/internal/session"
	"ccdp/internal/session/archive"
	"ccdp/internal/session/journal"
	"ccdp/internal/supervision"
	"ccdp/internal/tools"
)

const (
	PurposeTask     = "task"
	PurposeGuardian = "guardian"
	PurposeReview   = "review"
)

// IsTaskChild reports whether purpose represents a task/review child that can
// receive messages and continuations.
func IsTaskChild(purpose string) bool {
	return purpose == PurposeTask || purpose == PurposeReview
}

// ChildTask is the supervisor's internal launch specification.
type ChildTask struct {
	Role          string
	WorkspaceMode string
	ContextMode   string
	Name          string
	WaitPolicy    string
	Description   string
	SystemPrompt  string
}

// MemoryRunRecords retains immutable records and blobs for an in-memory child run.
type MemoryRunRecords struct {
	Records []session.Record
	Blobs   journal.ArtifactAccess
}

// PreparedChild carries frozen configuration and opaque host options produced
// by Parent.PrepareChild and consumed by Parent.OpenChild.
type PreparedChild struct {
	Config                config.Config
	Permissions           *permissions.Manager
	NonInteractive        bool
	ReadOnlyWorkspace     bool
	AllowedTools          map[string]bool
	InheritedCapabilities []protocol.CapabilityRequest
	GoalOwner             any
	GoalOwnerID           string
	GoalSessionID         string
	Lease                 *mcp.StepLease
	ToolLease             *tools.Lease
	Opaque                any // host-owned runtime options (e.g. agent.Options)
}

// OpenRequest carries all frozen inputs needed by Parent.OpenChild to construct
// or resume a child runtime.
type OpenRequest struct {
	Supervisor    *SessionSupervisor
	Prepared      PreparedChild
	Initial       *archive.Snapshot
	History       []messages.Message
	HistorySource HistoryArtifactSource
	MemoryResume  []session.Record
	MemoryBlobs   journal.ArtifactAccess
	RecoveryID    string
}

// HistoryArtifactSource borrows read access to source blobs when forking.
type HistoryArtifactSource interface {
	HistoryArtifacts() (journal.ArtifactReader, error)
}

// ChildHandle is the runtime interface for an executing child session.
type ChildHandle interface {
	supervision.ChildRuntime
	CloseContext(context.Context) error
	PersistenceFailure() error
	AppendReviewReport(cmdID, output string) error
	PublishState()
	CanFinalizeReview(ctx context.Context) bool
}

// WorkspaceHost defines the narrow workspace/coding/git operations needed to
// materialize and clean up isolated child workspaces.
type WorkspaceHost interface {
	ConfigSnapshot() config.Config
	SandboxSnapshot() *sandbox.Sandbox
	CodingStore() *changes.Store
	CaptureCoding(ctx context.Context) (changes.Snapshot, error)
	ResolveGitRef(ctx context.Context, ref string) (string, error)
	PrecheckShell(args map[string]any) error
	AuthorizeShell(ctx context.Context, id protocol.CommandID, args map[string]any) error
	NextRuntimeID(prefix string) string
	EmitStatus(format string, args ...any)
}

// Parent defines the application capabilities needed by child preparation,
// workspace isolation, and result delivery.
type Parent interface {
	HistoryArtifactSource
	WorkspaceHost
	SessionID() string
	RootContext() context.Context
	TurnSeq() uint64
	ForkHistory() []messages.Message
	AdmitMessage(protocol.Command) (protocol.Receipt, error)
	IsClosed() bool
	ChildPolicy() *sandbox.Sandbox
	ChildResultCapture() supervision.ResultCapture
	ChildResultBudget() int
	AcquireSlot(ctx context.Context, purpose string) (release func(), err error)
	PrepareChild(purpose, system string) (PreparedChild, error)
	OpenChild(ctx context.Context, req OpenRequest) (ChildHandle, error)
	RunChildHook(ctx context.Context, start bool, text string)
	RunReviewWith(ctx context.Context, cmd protocol.Command, execute func(context.Context, string) (string, error)) (string, protocol.ExecutionOutcome, error)
	EnqueueChildRecord(supervision.RunRecord) <-chan error
	WaitChildRecord(<-chan error) error
	MarkPersistenceFailure(error)
	SignalChildActivity()
	PublishState()
	RemoveChildWorkspace(ctx context.Context, dir string) error
}

// Root defines the root directory observer and cleanup owner.
type Root interface {
	protocol.SessionClient
	supervision.RunRecordReader
	SessionID() string
	WaitChildren(context.Context) error
	RootContext() context.Context
	ReadInitialRecords() ([]session.Record, error)
	SignalChildActivity()
	PublishChildUpdate(protocol.Update)
	RemoveChildWorkspace(context.Context, string) error
	RemoveMergedWorkspace(context.Context, protocol.ChildSession) error
	EmitStatus(format string, args ...any)
}

// RuntimeHooks supplies pure package helpers owned by the host runtime.
type RuntimeHooks struct {
	NewSessionID        func() string
	NextRuntimeID       func(prefix string) string
	UsageFromSession    func(session.Usage) (protocol.UsageSnapshot, error)
	ReadOperationResult func(ctx context.Context, rows []session.Record, blobs journal.ArtifactReader, id protocol.CommandID) (protocol.OperationResult, error)
	ReadInputResult     func(ctx context.Context, rows []session.Record, id protocol.InputID) (protocol.InputResult, error)
	PriorInputReceipt   func(records []session.Record, cmd protocol.Command, stopped bool) (protocol.Receipt, bool, error)
}

// SessionSupervisor adapts application resources to the independent run directory.
// Each session owner writes its own log. Cross-owner waits release run and
// directory locks; publicationMu only orders short admission/view transitions.
type SessionSupervisor struct {
	directory      supervision.Supervisor[*ManagedRun]
	publicationMu  sync.Mutex // orders admission and child view publication, never held over I/O
	root           Root
	hooks          RuntimeHooks
	sessionDir     string
	memory         bool
	memoryChildren map[protocol.RunID]MemoryRunRecords
	recoveryErr    error
	recoverOnce    sync.Once
}

// ManagedRun holds the per-run orchestration state tracked by SessionSupervisor.
type ManagedRun struct {
	FollowupMu           sync.Mutex    // serialize parent assignments across idle-to-running admission
	InputStarted         bool          // the original assignment has reached the child
	Handoff              chan struct{} // previous run mailbox waits for continuation admission
	CommandsInFlight     int
	CommandChanges       chan struct{}
	ReviewOutcome        protocol.ExecutionOutcome
	WorkspaceLease       *atomicfile.Lock
	ReviewApprovalReply  chan bool
	ReviewCommand        *protocol.Command
	InitialInput         *protocol.SubmitInput
	InitialCommandID     protocol.CommandID
	ForkHistory          []messages.Message
	Mu                   sync.Mutex
	Fact                 session.ChildRunRecorded
	Parent               Parent
	Agent                ChildHandle
	Cancel               context.CancelFunc
	Done                 chan struct{}
	Prepared             PreparedChild
	Final                protocol.SessionView
	Memory               []session.Record
	MemoryBlobs          journal.ArtifactAccess
	Err                  error
	ExecutionBoundaryErr error
}

// BeginRuntimeCommand reserves a live run while its directory lock is released
// for a cross-owner call. Caller holds r.Mu.
func (r *ManagedRun) BeginRuntimeCommand() {
	r.CommandsInFlight++
	if r.CommandChanges == nil {
		r.CommandChanges = make(chan struct{}, 1)
	}
}

func (r *ManagedRun) FinishRuntimeCommand() {
	r.Mu.Lock()
	r.CommandsInFlight--
	if r.CommandsInFlight == 0 {
		select {
		case r.CommandChanges <- struct{}{}:
		default:
		}
	}
	r.Mu.Unlock()
}

// New constructs a SessionSupervisor and restores prior child run records from root.
func New(root Root, rootParent Parent, sessionDir string, noPersistence bool, memoryChildren map[protocol.RunID]MemoryRunRecords, hooks RuntimeHooks) *SessionSupervisor {
	s := &SessionSupervisor{
		root:           root,
		hooks:          hooks,
		sessionDir:     sessionDir,
		memory:         noPersistence,
		memoryChildren: memoryChildren,
	}
	ctx := root.RootContext()
	if err := ctx.Err(); err != nil {
		s.recoveryErr = err
		return s
	}
	firstSeen := make(map[protocol.RunID]session.Cursor)
	currentRun := make(map[protocol.SessionID]session.Cursor)
	if records, err := root.ReadInitialRecords(); err == nil {
		for _, record := range records {
			if err := ctx.Err(); err != nil {
				s.recoveryErr = err
				return s
			}
			if fact, ok := record.Event.(*session.ChildRunRecorded); ok && fact.Child.ParentSessionID == protocol.SessionID(root.SessionID()) {
				copy := *fact
				if copy.Child.Run.Active() {
					copy.Child.Run.Status = "unknown"
					copy.Child.Run.Error = "previous process ended before this run settled"
				}
				done := make(chan struct{})
				close(done)
				r := &ManagedRun{Fact: copy, Parent: rootParent, Done: done}
				if saved, ok := memoryChildren[copy.Child.Run.ID]; ok {
					r.Memory, r.MemoryBlobs = saved.Records, saved.Blobs
				}
				if firstSeen[copy.Child.Run.ID] == 0 {
					firstSeen[copy.Child.Run.ID] = record.Seq
				}
				if firstSeen[copy.Child.Run.ID] >= currentRun[copy.Child.SessionID] {
					s.directory.Restore(copy.Child, r, true)
					currentRun[copy.Child.SessionID] = firstSeen[copy.Child.Run.ID]
				}
				s.directory.Restore(copy.Child, r, false)
			}
		}
	} else if !errors.Is(err, session.ErrClosed) {
		s.recoveryErr = err
	}
	s.readChildOutboxes()
	for _, run := range s.directory.Children() {
		s.projectOutstandingWork(s.childRowLocked(run))
	}
	return s
}

func (s *SessionSupervisor) Directory() *supervision.Supervisor[*ManagedRun] { return &s.directory }
func (s *SessionSupervisor) Root() Root                                      { return s.root }
func (s *SessionSupervisor) RecoveryErr() error                              { return s.recoveryErr }
func (s *SessionSupervisor) MemoryChildren() map[protocol.RunID]MemoryRunRecords {
	return s.memoryChildren
}

// NewMinimal constructs an empty SessionSupervisor for unit/boundary tests.
func NewMinimal(root Root, hooks RuntimeHooks) *SessionSupervisor {
	return &SessionSupervisor{root: root, hooks: hooks}
}
func (s *SessionSupervisor) SetInteractive(enabled bool) { s.directory.SetInteractive(enabled) }
func (s *SessionSupervisor) Outstanding() int64          { return s.directory.Outstanding() }

func (s *SessionSupervisor) ReserveWorkspace() (func(), error) {
	return s.directory.ReserveWorkspace()
}

func (s *SessionSupervisor) ReserveRun(r, previous *ManagedRun) error {
	s.publicationMu.Lock()
	defer s.publicationMu.Unlock()
	if err := s.directory.Reserve(r.Fact.Child, r, previous); err != nil {
		return err
	}
	if previous != nil {
		previous.Mu.Lock()
		previous.Handoff = make(chan struct{})
		previous.Mu.Unlock()
	}
	return nil
}

func (s *SessionSupervisor) FinishRunAdmission(r *ManagedRun, err error) {
	s.publicationMu.Lock()
	defer s.publicationMu.Unlock()
	previous := s.directory.Current(r.Fact.Child.SessionID)
	s.directory.FinishAdmission(r.Fact.Child.SessionID, r, err)
	if previous != nil {
		previous.Mu.Lock()
		if previous.Handoff != nil {
			close(previous.Handoff)
			previous.Handoff = nil
		}
		previous.Mu.Unlock()
	}
	if err == nil {
		r.Mu.Lock()
		row := s.childRowLocked(r)
		r.Mu.Unlock()
		s.PublishChild(row, nil, r.Parent)
	}
}

func (s *SessionSupervisor) Close() {
	for _, r := range s.directory.CloseAdmission() {
		r.Mu.Lock()
		if r.Cancel != nil {
			r.Cancel()
		}
		r.Mu.Unlock()
	}
	_ = s.directory.Wait(context.Background(), true)
}

// RevokeCapabilities cancels every descendant run owned by this supervisor
// and joins its child runtimes before a parent capability revocation commits.
func (s *SessionSupervisor) RevokeCapabilities(ctx context.Context) error {
	if s == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	runs, _ := s.directory.StopAdmission(false)
	for _, run := range runs {
		run.Mu.Lock()
		if run.Cancel != nil {
			run.Cancel()
		}
		run.Mu.Unlock()
	}
	var revokeErr error
	if err := s.directory.Wait(ctx, false); err != nil {
		revokeErr = errors.Join(revokeErr, fmt.Errorf("wait for child runs: %w", err))
	}
	if revokeErr != nil {
		return revokeErr
	}
	s.directory.ReopenAdmission()
	return nil
}

func (s *SessionSupervisor) StopTree(ctx context.Context, id protocol.CommandID) error {
	runs, err := s.directory.StopAdmission(true)
	if err != nil {
		return err
	}
	for _, r := range runs {
		r.Mu.Lock()
		if r.Cancel != nil {
			r.Cancel()
		}
		r.Mu.Unlock()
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

func (s *SessionSupervisor) WaitChildren(ctx context.Context) error {
	for {
		runs := s.directory.Children()
		active := false
		for _, r := range runs {
			select {
			case <-r.Done:
			default:
				active = true
				select {
				case <-r.Done:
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

func (s *SessionSupervisor) Prepare(parent Parent, purpose, system string) (PreparedChild, error) {
	prep, err := parent.PrepareChild(purpose, system)
	if err != nil {
		return prep, err
	}
	prep.NonInteractive = !s.directory.Interactive() || purpose == PurposeGuardian
	return prep, nil
}

func (s *SessionSupervisor) Launch(parent Parent, ctx context.Context, task ChildTask, purpose string, callID string) (*ManagedRun, error) {
	return s.LaunchWithReview(parent, ctx, task, purpose, callID, nil)
}

func (s *SessionSupervisor) LaunchWithReview(parent Parent, ctx context.Context, task ChildTask, purpose string, callID string, review *protocol.Command) (*ManagedRun, error) {
	if ctx == nil {
		ctx = parent.RootContext()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if purpose == PurposeGuardian {
		task.Role, task.WorkspaceMode, task.ContextMode = "explorer", "shared", "fresh"
	}
	var taskErr error
	task, taskErr = ResolveChildTask(task)
	if taskErr != nil {
		return nil, taskErr
	}
	if strings.TrimSpace(task.Description) == "" {
		return nil, errors.New("child: description is required")
	}
	prep, err := s.Prepare(parent, purpose, task.SystemPrompt)
	if err != nil {
		return nil, err
	}
	policy := task.WaitPolicy
	if policy == "" {
		policy = "join"
	}
	if policy != "join" && policy != "notify" && policy != "observe" {
		prep.Lease.Close()
		return nil, errors.New("child: wait_policy must be join or notify")
	}
	sid := protocol.SessionID(s.hooks.NewSessionID())
	prep.Config.SessionID = string(sid)
	var childWorkspace, baselineID string
	var workspaceLease *atomicfile.Lock
	queued := false
	if IsTaskChild(purpose) {
		childWorkspace, baselineID, err = PrepareWorkspace(ctx, parent, task, &prep)
		if err != nil {
			prep.Lease.Close()
			return nil, err
		}
		if baselineID != "" {
			workspaceLease, err = fsops.LeaseWorkspace(childWorkspace)
			if err != nil {
				prep.Lease.Close()
				return nil, err
			}
			defer func() {
				if !queued {
					_ = parent.RemoveChildWorkspace(context.Background(), childWorkspace)
					workspaceLease.Close()
				}
			}()
		}
	}
	turnID := fmt.Sprintf("%d", parent.TurnSeq())
	row := protocol.ChildSession{
		SessionID: sid, RootSessionID: protocol.SessionID(s.root.SessionID()), ParentSessionID: protocol.SessionID(parent.SessionID()),
		Role: task.Role, WorkspaceMode: task.WorkspaceMode, Name: task.Name, Workspace: childWorkspace, BaselineID: baselineID,
		DelegationID: protocol.DelegationID(s.hooks.NextRuntimeID("delegation")), ParentTurnID: protocol.TurnID(turnID), ParentCallID: protocol.CallID(callID),
		Title: task.Description, Purpose: purpose, CreatedAt: time.Now().UTC(),
		Run: protocol.RunView{ID: protocol.RunID(s.hooks.NextRuntimeID("run")), Status: "queued", WaitPolicy: policy},
	}
	if policy == "notify" {
		ctx = s.root.RootContext()
	}
	runCtx, cancel := context.WithCancel(ctx)
	r := &ManagedRun{
		WorkspaceLease: workspaceLease, ReviewCommand: review,
		Fact:     session.ChildRunRecorded{Version: 1, Child: row, SystemPrompt: prep.Config.SystemPrompt},
		Parent:   parent, Prepared: prep, Cancel: cancel, Done: make(chan struct{}),
	}
	bindChildGoal(&r.Fact, prep)
	if err := s.ReserveRun(r, nil); err != nil {
		cancel()
		prep.Lease.Close()
		return nil, err
	}
	r.Mu.Lock()
	reply := EnqueueRunRecordLocked(r, "queued")
	r.Mu.Unlock()
	err = r.Parent.WaitChildRecord(reply)
	s.FinishRunAdmission(r, err)
	if err != nil {
		cancel()
		prep.Lease.Close()
		return nil, err
	}
	queued = true
	if task.ContextMode == "fork" {
		r.ForkHistory = parent.ForkHistory()
	}
	go s.execute(r, runCtx, task.Description, nil)
	return r, nil
}

func bindChildGoal(fact *session.ChildRunRecorded, prep PreparedChild) {
	fact.GoalSessionID, fact.GoalID = "", ""
	if prep.GoalOwner != nil && prep.GoalOwnerID != "" {
		fact.GoalSessionID, fact.GoalID = prep.GoalSessionID, prep.GoalOwnerID
	}
}

// CancelDelegated stops active notify-mode child runs belonging to parentSessionID.
func (s *SessionSupervisor) CancelDelegated(parentSessionID string) {
	for _, run := range s.directory.Children() {
		if run.Parent == nil || run.Parent.SessionID() != parentSessionID {
			continue
		}
		run.Mu.Lock()
		if run.Fact.Child.Run.WaitPolicy == "notify" && run.Fact.Child.Run.Active() && run.Cancel != nil {
			run.Cancel()
		}
		run.Mu.Unlock()
	}
}

// SendChildMessage persists a parent-to-child collaboration message in the
// child's durable mailbox and flushes it immediately if the child is running.
func (s *SessionSupervisor) SendChildMessage(ctx context.Context, parentSessionID string, id protocol.CommandID, target, body string) error {
retryMailbox:
	s.publicationMu.Lock()
	r := s.directory.Current(protocol.SessionID(target))
	if r == nil {
		s.publicationMu.Unlock()
		return errors.New("unknown child session")
	}
	r.Mu.Lock()
	if pending := r.Handoff; pending != nil {
		r.Mu.Unlock()
		s.publicationMu.Unlock()
		select {
		case <-pending:
			goto retryMailbox
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if r.Parent == nil || r.Parent.SessionID() != parentSessionID || !IsTaskChild(r.Fact.Child.Purpose) {
		r.Mu.Unlock()
		s.publicationMu.Unlock()
		return errors.New("message target is not your task child")
	}
	s.publicationMu.Unlock()
	reply, err := EnqueueDormantMessageLocked(r, id, body, protocol.InputMessage)
	r.Mu.Unlock()
	if err != nil {
		return err
	}
	if reply != nil {
		if err := PersistQueuedChildInput(r, id, reply); err != nil {
			return err
		}
		s.PublishChildOutcome(r)
	}
	r.Mu.Lock()
	child := r.Agent
	running := r.Fact.Child.Run.Status == "running"
	r.Mu.Unlock()
	if child != nil && running {
		_ = s.FlushChildMessages(ctx, r, child)
	}
	return nil
}

// Caller holds r.Mu so enqueue freezes the fact before another transition.
// The caller must unlock before waiting for the owner's acknowledgement.
func EnqueueRunRecordLocked(r *ManagedRun, transition string) <-chan error {
	return r.Parent.EnqueueChildRecord(supervision.RunRecord{TransactionID: "child-" + string(r.Fact.Child.Run.ID) + "-" + transition, Fact: r.Fact})
}

func SetRunOutcome(r *ManagedRun, output string, err error, ctx context.Context) {
	failure, saveFailure := "", ""
	if err != nil {
		failure = err.Error()
	}
	var saveErr *agentreview.SaveError
	if errors.As(err, &saveErr) {
		saveFailure = saveErr.Error()
	}
	supervision.SetOutcome(&r.Fact, output, failure, saveFailure, r.ReviewOutcome, errors.Is(err, context.Canceled) || ctx.Err() != nil, time.Now().UTC())
	r.Err = err
}

func EnqueueRunOutcomeLocked(r *ManagedRun) <-chan error {
	return r.Parent.EnqueueChildRecord(supervision.RunRecord{TransactionID: "child-outcome-" + string(r.Fact.Child.Run.ID), Fact: r.Fact, Terminal: true})
}

func EnqueueDormantMessageLocked(r *ManagedRun, id protocol.CommandID, text string, strategy protocol.InputStrategy) (<-chan error, error) {
	for _, input := range r.Fact.PendingMessages {
		if input.ID == protocol.InputID(id) {
			if input.Text != text || input.Strategy != strategy {
				return nil, errors.New("message id reused")
			}
			return nil, nil
		}
	}
	if len(r.Fact.PendingMessages) >= 64 {
		return nil, errors.New("child mailbox full; continue the child before sending more")
	}
	r.Fact.PendingMessages = append(r.Fact.PendingMessages, protocol.InputView{ID: protocol.InputID(id), Text: text, Strategy: strategy, State: "queued", CreatedAt: time.Now().UTC()})
	return EnqueueRunRecordLocked(r, "mail-"+string(id)), nil
}

func PersistQueuedChildInput(r *ManagedRun, id protocol.CommandID, reply <-chan error) error {
	if reply == nil {
		return nil
	}
	if err := r.Parent.WaitChildRecord(reply); err != nil {
		r.Mu.Lock()
		defer r.Mu.Unlock()
		for i, input := range r.Fact.PendingMessages {
			if input.ID == protocol.InputID(id) {
				r.Fact.PendingMessages = append(r.Fact.PendingMessages[:i:i], r.Fact.PendingMessages[i+1:]...)
				break
			}
		}
		return err
	}
	return nil
}

func (s *SessionSupervisor) FlushChildMessages(ctx context.Context, r *ManagedRun, child supervision.ChildRuntime) error {
	for {
		r.Mu.Lock()
		if len(r.Fact.PendingMessages) == 0 {
			r.Mu.Unlock()
			return nil
		}
		input := r.Fact.PendingMessages[0]
		if input.Strategy == protocol.InputSteer && !r.InputStarted {
			r.Mu.Unlock()
			return nil
		}
		r.Mu.Unlock()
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
		r.Mu.Lock()
		if len(r.Fact.PendingMessages) == 0 || r.Fact.PendingMessages[0].ID != input.ID {
			r.Mu.Unlock()
			continue
		}
		pending := r.Fact.PendingMessages
		r.Fact.PendingMessages = pending[1:]
		reply := EnqueueRunRecordLocked(r, "mail-delivered-"+string(input.ID))
		r.Mu.Unlock()
		if err := r.Parent.WaitChildRecord(reply); err != nil {
			r.Mu.Lock()
			r.Fact.PendingMessages = append([]protocol.InputView{input}, r.Fact.PendingMessages...)
			r.Mu.Unlock()
			return err
		}
		s.PublishChildOutcome(r)
	}
}

func hasTurnStartingInput(inputs []protocol.InputView) bool {
	for _, input := range inputs {
		if input.Strategy != protocol.InputMessage {
			return true
		}
	}
	return false
}
