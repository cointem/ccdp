package agent

import (
	"context"
	"errors"
	"time"

	"ccdp/internal/changes"
	"ccdp/internal/codemode"
	"ccdp/internal/config"
	"ccdp/internal/hooks"
	"ccdp/internal/mcp"
	"ccdp/internal/messages"
	"ccdp/internal/plugin"
	"ccdp/internal/protocol"
	"ccdp/internal/sandbox"
	"ccdp/internal/session"
	"ccdp/internal/session/archive"
	"ccdp/internal/session/journal"
	"ccdp/internal/supervision"
	"ccdp/internal/tools"
)

// childFactory is prepared once for one run. Construction only receives its
// frozen configuration and borrowed capabilities, never the parent Agent.
// The run owns the retained catalog lease until the returned runtime closes.
type childFactory struct {
	config        config.Config
	options       Options
	initial       *archive.Snapshot
	history       []messages.Message
	historySource historyArtifactSource
	tools         *tools.Lease
	preHooks      []plugin.PreToolHook
	recoveryID    string
}

func (f childFactory) openAgent(ctx context.Context) (*Agent, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	options := f.options
	options.RootContext = ctx
	var child *Agent
	var err error
	if f.initial == nil && len(f.history) > 0 {
		child, err = newForkAgent(&f.config, options, f.historySource, f.history)
	} else {
		child, err = newAgentWithOptions(&f.config, f.initial, options)
	}
	if err != nil {
		return nil, err
	}
	if f.initial != nil {
		if err := child.cancelRunInputs(f.recoveryID); err != nil {
			return nil, errors.Join(err, child.CloseContext(context.Background()))
		}
	}
	child.inheritBorrowedTools(f.tools)
	child.inheritBorrowedPreHooks(f.preHooks)
	return child, nil
}

// Only task children receive this narrow decision channel. It neither exposes
// the parent's process handles nor changes the child's frozen tool/role gates.
// Parent policy withdrawal invalidates the channel and joins all children.
type childAccessCoordinator struct {
	parent                              *Agent
	sandboxRevision, revocationRevision uint64
}

func (c *childAccessCoordinator) decide(ctx context.Context, call messages.ToolCall, reason string, requests []protocol.CapabilityRequest) approvalAnswer {
	defer codemode.Pause(ctx)()
	a := c.parent
	a.mu.Lock()
	valid := !a.capabilities.capabilityRevoking && !a.lifecycle.closing && !a.lifecycle.closed && a.services.sandbox != nil && a.services.sandbox.Revision == c.sandboxRevision && a.capabilities.revocationRevision == c.revocationRevision
	var policy = a.services.sandbox.Snapshot()
	version := capabilityPolicyVersion{sandboxRevision: c.sandboxRevision, revocationRevision: c.revocationRevision, capabilityRevision: a.capabilities.capabilityRevision}
	for _, grant := range a.capabilities.capabilityGrants {
		if applyCapability(policy, grant) != nil {
			valid = false
		}
	}
	a.mu.Unlock()
	if !valid || ctx.Err() != nil {
		return approvalAnswer{}
	}
	if denied, _ := a.services.perms.HardDeny(call.Name, call.Arguments); denied {
		return approvalAnswer{}
	}
	allGranted := true
	canonical := make([]protocol.CapabilityRequest, len(requests))
	for i, request := range requests {
		var err error
		canonical[i], err = canonicalizeCapability(policy, request)
		if err != nil {
			return approvalAnswer{}
		}
		allGranted = allGranted && capabilityGranted(policy, canonical[i])
	}
	if allGranted {
		return approvalAnswer{approve: true, capabilityScope: protocol.CapabilityScopeSession}
	}
	// Use the parent's resource key and decision queue, so root/sibling calls
	// waiting for this same access share one session grant or denial.
	answer := a.requestApprovalDetailed(call, reason, canonical, true, ctx)
	if !answer.approve {
		return answer
	}
	if answer.capabilityScope == protocol.CapabilityScopeSession {
		if _, _, err := a.addSessionCapabilities(version, canonical); err != nil {
			return approvalAnswer{}
		}
	} else {
		a.mu.Lock()
		valid = !a.capabilities.capabilityRevoking && a.services.sandbox.Revision == c.sandboxRevision && a.capabilities.revocationRevision == c.revocationRevision
		a.mu.Unlock()
		if !valid {
			return approvalAnswer{}
		}
	}
	return answer
}

// Application capabilities needed by child preparation and result delivery.
// The independent directory only knows run handles; this adapter never exposes
// parent fields, locks or the parent's writable journal to a child runtime.
type childParent interface {
	historyArtifactSource
	SessionID() string
	AdmitMessage(protocol.Command) (protocol.Receipt, error)
	childParentClosed() bool
	childPolicy() *sandbox.Sandbox
	childResultCapture() supervision.ResultCapture
	childResultBudget() int
	childSlotsForRun(purpose string) *childSlots
	prepareChild(string, string) (config.Config, Options, *mcp.StepLease, *tools.Lease, []plugin.PreToolHook, error)
	runChildHook(context.Context, bool, string)
	runReviewWith(context.Context, protocol.Command, reviewExecutor) (string, protocol.ExecutionOutcome, error)
	enqueueChildRecord(supervision.RunRecord) <-chan error
	waitChildRecord(<-chan error) error
	markPersistenceFailure(error)
	signalChildActivity()
	publishState()
}

// The root directory observer and cleanup owner has no preparation or journal
// write capability. Descendant usage crosses its dedicated settlement message.
type supervisorRoot interface {
	protocol.SessionClient
	usageAccountTarget
	SessionID() string
	supervision.RunRecordReader
	WaitChildren(context.Context) error
	rootContext() context.Context
	signalChildActivity()
	publishChildUpdate(protocol.Update)
	removeChildWorkspace(context.Context, string) error
	removeMergedWorkspace(context.Context, protocol.ChildSession) error
	emitStatus(string, ...any)
}

func (a *Agent) childResultBudget() int { return a.configSnapshot().MaxResultSizeBytes }

func (a *Agent) rootContext() context.Context {
	if a.lifecycle.rootCtx != nil {
		return a.lifecycle.rootCtx
	}
	return context.Background()
}
func (a *Agent) childParentClosed() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.lifecycle.closing || a.lifecycle.closed
}
func (a *Agent) childPolicy() *sandbox.Sandbox {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.services.sandbox.Snapshot()
}
func (a *Agent) childResultCapture() supervision.ResultCapture {
	return workspaceResultCapture{store: a.codingState().store}
}
func (a *Agent) childSlotsForRun(purpose string) *childSlots { return slotsForParent(a, purpose) }
func (a *Agent) signalChildActivity()                        { a.mu.Lock(); a.signalAgentActivityLocked(); a.mu.Unlock() }
func (a *Agent) publishChildUpdate(update protocol.Update) {
	a.mu.Lock()
	a.enqueueViewsLocked(update)
	a.mu.Unlock()
}
func (a *Agent) runChildHook(ctx context.Context, start bool, text string) {
	if start {
		a.runHookWithJournal(ctx, hooks.EventSubagentStart, func(ctx context.Context) hooks.Output { return a.services.hooks.SubagentStart(ctx, text) })
	} else {
		a.runHookWithJournal(ctx, hooks.EventSubagentStop, func(ctx context.Context) hooks.Output { return a.services.hooks.SubagentStop(ctx, text) })
	}
}
func (a *Agent) historyArtifacts() (journal.ArtifactReader, error) {
	p := a.persistenceHandle()
	if p == nil {
		return nil, session.ErrClosed
	}
	return p.RequestArtifacts()
}

// Called after the run has joined its workers but before releasing its writer.
// Cancellation is durable so a later continuation cannot drain old inputs.
func (a *Agent) cancelRunInputs(runID string) error {
	a.mu.Lock()
	var facts []session.Event
	for _, input := range a.conversation.durable.PendingInputViews() {
		if input.Strategy == protocol.InputMessage {
			continue
		}
		facts = append(facts, session.InputCancelled{InputID: string(input.ID), Reason: "run settled"})
	}
	a.mu.Unlock()
	if len(facts) == 0 {
		return nil
	}
	if _, err := a.persistenceHandle().CommitEvents("run-cancel-inputs-"+runID, facts...); err != nil {
		return err
	}
	a.mu.Lock()
	for _, event := range facts {
		if cancelled, ok := event.(session.InputCancelled); ok {
			delete(a.inbox.inputAttachments, protocol.InputID(cancelled.InputID))
		}
	}
	a.mu.Unlock()
	return nil
}

func (a *Agent) RunOutput(previous map[string]bool) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	// A failed continuation must never return a previous run's answer.
	for i := len(a.historyLocked()) - 1; i >= 0; i-- {
		if a.historyLocked()[i].Role == messages.RoleAssistant && a.historyLocked()[i].Content != "" && !previous[a.historyLocked()[i].ID] {
			return a.historyLocked()[i].Content
		}
	}
	return ""
}

func (a *Agent) RunStatus() supervision.RuntimeStatus {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := supervision.RuntimeStatus{ToolUses: a.toolUses, Usage: a.runtimeUsageLocked()}
	if p := a.decisions.pendingApproval; p != nil {
		out.Approval = protocol.CloneSessionView(protocol.SessionView{Approval: p}).Approval
	}
	out.Question = protocol.CloneQuestionRequest(a.decisions.pendingQuestion)
	return out
}

func (a *Agent) RequestAdmitted(id string) bool {
	p := a.persistenceHandle()
	return p != nil && p.RequestAdmitted(id)
}

func (a *Agent) ReadRunRecords(ctx context.Context) ([]session.Record, journal.ArtifactReader, session.Cursor, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, 0, err
	}
	p := a.persistenceHandle()
	if p == nil {
		return nil, nil, 0, session.ErrClosed
	}
	return p.ReadSnapshot()
}

func (a *Agent) PersistenceFailure() error { return a.persistenceFailure() }

type runInputsCancelled struct {
	runID  string
	result chan error
}

func (runInputsCancelled) ownerControlMessage() {}
func (a *Agent) cancelRunInputsFromWorker(runID string) error {
	request := runInputsCancelled{runID: runID, result: make(chan error, 1)}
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

type childFinalization struct {
	request    supervision.FinishRequest
	digest     string
	result     supervision.FinishResult
	snapshotID string
	captureErr error
}

// FinishRun admits exactly one frozen finalization request before Close starts.
// The independent close lifetime commits the outbox after hooks and before the
// journal closes; callers may abandon their wait without abandoning that work.
func (a *Agent) FinishRun(ctx context.Context, request supervision.FinishRequest) (supervision.FinishResult, error) {
	frozen, digest, err := request.Freeze()
	if err != nil {
		return supervision.FinishResult{}, err
	}
	if frozen.Fact.Child.SessionID != protocol.SessionID(a.SessionID()) || frozen.Fact.Child.Run.ID == "" {
		return supervision.FinishResult{}, errors.New("child finalization identity mismatch")
	}
	a.mu.Lock()
	if a.finalization != nil {
		if a.finalization.digest != digest {
			a.mu.Unlock()
			return supervision.FinishResult{}, errors.New("run finalization already admitted with different data")
		}
	} else {
		if a.lifecycle.closing || a.lifecycle.closed {
			a.mu.Unlock()
			return supervision.FinishResult{}, errors.New("child closed before run finalization was admitted")
		}
		a.finalization = &childFinalization{request: frozen, digest: digest}
	}
	a.mu.Unlock()
	err = a.CloseContext(ctx)
	select {
	case <-a.Done():
		a.mu.Lock()
		result := a.finalization.result
		a.mu.Unlock()
		copied, copyErr := result.Clone()
		return copied, errors.Join(err, copyErr)
	default:
		return supervision.FinishResult{}, err
	}
}

// Capture after workloads have joined but before their private environment and
// executor are released. Outbox publication still waits for all cleanup errors.
func (a *Agent) captureChildResult() {
	a.mu.Lock()
	pending := a.finalization
	if pending == nil || pending.request.Capture == nil {
		a.mu.Unlock()
		return
	}
	workspace, policy := a.services.cfg.Workspace, a.services.sandbox.Snapshot()
	a.mu.Unlock()
	id, err := pending.request.Capture.Capture(context.Background(), workspace, policy)
	a.mu.Lock()
	pending.snapshotID, pending.captureErr = id, err
	a.mu.Unlock()
}

func (a *Agent) finalizeChildOutbox(cleanupErr error) error {
	a.mu.Lock()
	pending := a.finalization
	a.mu.Unlock()
	if pending == nil {
		return nil
	}
	request := pending.request
	fact := request.Fact
	failure := request.Error
	addFailure := func(err error) {
		if err == nil {
			return
		}
		if failure != "" {
			failure += "\n"
		}
		failure += err.Error()
	}
	addFailure(cleanupErr)
	output := request.Output
	addFailure(pending.captureErr)
	if pending.snapshotID != "" {
		fact.Child.ResultSnapshotID, fact.Child.MergeStatus = pending.snapshotID, "pending_merge"
	}
	supervision.SetOutcome(&fact, output, failure, request.SaveError, request.Outcome, request.Cancelled, time.Now().UTC())
	done := make(chan error, 1)
	a.owner.control <- childOutboxPrepared{fact: fact, baseline: request.Baseline, result: done}
	return <-done
}

// childOutboxPrepared transfers the frozen external result to the session owner.
// The close worker keeps the writer alive until this acknowledgement arrives.
type childOutboxPrepared struct {
	fact     session.ChildRunRecorded
	baseline protocol.UsageSnapshot
	result   chan error
}

func (childOutboxPrepared) ownerControlMessage() {}

func (a *Agent) commitChildOutbox(prepared childOutboxPrepared) error {
	fact := prepared.fact
	usage := a.Usage()
	baseline := prepared.baseline
	fact.Child.Run.Usage = protocol.UsageSnapshot{
		InputTokens: usage.InputTokens - baseline.InputTokens, OutputTokens: usage.OutputTokens - baseline.OutputTokens,
		CachedTokens: usage.CachedTokens - baseline.CachedTokens, TurnCount: usage.TurnCount - baseline.TurnCount,
	}
	fact.Child.Run.ToolUses = a.ToolUses()
	p := a.persistenceHandle()
	if p == nil {
		return errors.New("child result writer unavailable")
	}
	a.mu.Lock()
	settings, revision, memory := a.sessionSettingsLocked(), a.sequences.settingsRev, a.services.cfg.NoSessionPersistence
	a.mu.Unlock()
	committed, err := p.CommitEvents("run-outbox-"+string(fact.Child.Run.ID), session.SettingsChanged{Revision: revision, Settings: settings}, fact)
	result := supervision.FinishResult{Fact: fact}
	if err == nil {
		result.OutboxCursor = committed.Cursor
	}
	if memory {
		records, artifacts, _, readErr := p.ReadSnapshot()
		result.Records, result.Artifacts = records, artifacts
		err = errors.Join(err, readErr)
	}
	a.mu.Lock()
	a.finalization.result = result
	a.mu.Unlock()
	return err
}

type workspaceResultCapture struct{ store *changes.Store }

func (c workspaceResultCapture) Capture(ctx context.Context, workspace string, policy *sandbox.Sandbox) (string, error) {
	snapshot, err := c.store.CapturePaths(ctx, workspace, nil, policy)
	return snapshot.ID, err
}

func (s *SessionSupervisor) finishChild(r *managedRun, child supervision.ChildRuntime, initial *archive.Snapshot, output string, executionErr error, executionCtx context.Context) (supervision.FinishResult, error) {
	r.mu.Lock()
	request := supervision.FinishRequest{Fact: r.fact, Output: output, Outcome: r.reviewOutcome, Cancelled: executionCtx.Err() != nil || errors.Is(executionErr, context.Canceled)}
	r.mu.Unlock()
	if executionErr != nil {
		request.Error = executionErr.Error()
	}
	var saveErr *reviewSaveError
	if errors.As(executionErr, &saveErr) {
		request.SaveError = saveErr.Error()
	}
	if initial != nil {
		baseline, err := usageFromSession(initial.Usage)
		if err != nil {
			return supervision.FinishResult{}, err
		}
		request.Baseline = baseline
	}
	if request.Fact.Child.BaselineID != "" {
		request.Capture = r.parent.childResultCapture()
	}
	return child.FinishRun(context.Background(), request)
}

var _ supervision.ChildRuntime = (*Agent)(nil)

// cloneForkHistory copies the longest complete prefix. A tool round belongs
// to its assistant message and is complete only after every call has exactly
// one matching result. Never synthesize results for a parent's in-flight tools
// or discard earlier completed rounds when taking a child snapshot.
func cloneForkHistory(history []messages.Message) []messages.Message {
	boundary := 0
	for i := 0; i < len(history); {
		m := history[i]
		if m.Role == messages.RoleTool {
			break // An orphan result is not a safe fork boundary.
		}
		if len(m.ToolCalls) == 0 {
			i++
			boundary = i
			continue
		}
		if m.Role != messages.RoleAssistant {
			break
		}
		pending := make(map[string]bool, len(m.ToolCalls))
		valid := true
		for _, call := range m.ToolCalls {
			if call.ID == "" || pending[call.ID] {
				valid = false
				break
			}
			pending[call.ID] = true
		}
		if !valid {
			break
		}
		i++
		for i < len(history) && history[i].Role == messages.RoleTool {
			id := history[i].ToolCallID
			if !pending[id] {
				valid = false
				break
			}
			delete(pending, id)
			i++
		}
		if !valid || len(pending) != 0 {
			break
		}
		boundary = i
	}
	return messages.Clone(history[:boundary])
}
