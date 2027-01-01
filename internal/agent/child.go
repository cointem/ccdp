package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"ccdp/internal/changes"
	"ccdp/internal/codemode"
	"ccdp/internal/config"
	"ccdp/internal/hooks"
	"ccdp/internal/llm"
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
	return workspaceResultCapture{store: a.codingStore()}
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
	out := supervision.RuntimeStatus{ToolUses: a.conversation.toolUses, Usage: a.runtimeUsageLocked()}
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
	if a.children.finalization != nil {
		if a.children.finalization.digest != digest {
			a.mu.Unlock()
			return supervision.FinishResult{}, errors.New("run finalization already admitted with different data")
		}
	} else {
		if a.lifecycle.closing || a.lifecycle.closed {
			a.mu.Unlock()
			return supervision.FinishResult{}, errors.New("child closed before run finalization was admitted")
		}
		a.children.finalization = &childFinalization{request: frozen, digest: digest}
	}
	a.mu.Unlock()
	err = a.CloseContext(ctx)
	select {
	case <-a.Done():
		a.mu.Lock()
		result := a.children.finalization.result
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
	pending := a.children.finalization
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
	pending := a.children.finalization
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
	a.children.finalization.result = result
	a.mu.Unlock()
	return err
}

type workspaceResultCapture struct{ store *changes.Store }

func (c workspaceResultCapture) Capture(ctx context.Context, workspace string, policy *sandbox.Sandbox) (string, error) {
	snapshot, err := c.store.CapturePaths(ctx, workspace, nil, policy)
	return snapshot.ID, err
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

const (
	childPurposeTask     = "task"
	childPurposeGuardian = "guardian"
	childPurposeReview   = "review"
	defaultChildWorkers  = 4
)

// Review is a task label, not a separate tool or permission policy.
func isTaskChild(purpose string) bool {
	return purpose == childPurposeTask || purpose == childPurposeReview
}

// guardianReadOnlyTools is an execution allowlist, not merely prompt text.
// The tool admission path invokes ChildToolGate before hooks, permission
// checks, or Tool.Run.
var guardianReadOnlyTools = map[string]bool{
	"Read":         true,
	"Glob":         true,
	"Rg":           true,
	"LS":           true,
	"ToolSearch":   true,
	"ReadSkill":    true,
	"CodeNavigate": true,
}

func childReadOnlyTools(purpose string) map[string]bool {
	allowed := cloneChildAllowed(guardianReadOnlyTools)
	if purpose != childPurposeGuardian {
		allowed["WebFetch"] = true
		allowed[mcp.ExaToolName()] = true
	}
	if isTaskChild(purpose) {
		allowed["SendMessage"] = true
	}
	return allowed
}

// Workspace remapping and read-only roles revoke file-write grants only.
// Outbound network and explicitly granted local services are independent.
func withoutDirectoryGrants(grants []protocol.CapabilityRequest) []protocol.CapabilityRequest {
	var kept []protocol.CapabilityRequest
	for _, grant := range grants {
		if grant.Kind != "directory" {
			kept = append(kept, grant)
		}
	}
	return kept
}

// childRuntimeState is stored directly on Agent by the provider-owned
// constructor. It is intentionally not a package-level registry: lifecycle
// state must be released with the Agent and must not outlive a session.
type childRuntimeState struct {
	readOnlyWorkspace bool
	purpose           string
	nonInteractive    bool
	allowed           map[string]bool
	access            *childAccessCoordinator
}

// childStepSnapshot is populated by the provider/runtime owner at the
// beginStep boundary. It lets a task/guardian launched from a tool use the
// exact effective config and model binding that produced that tool call,
// rather than a later live config/reload. The owner stores it on Agent; this
// type deliberately carries only frozen values and no parent pointer.
type childStepSnapshot struct {
	step          uint64
	mcpLease      *mcp.StepLease
	cfg           config.Config
	binding       modelBinding
	models        *llm.ModelRegistry
	registryNames []string
	// Tools are immutable. The supervisor retains this exact MCP generation
	// independently so notify children can outlive the parent step.
	toolLease *tools.Lease
	turn      uint64
	revision  uint64
}

// childSlots keeps a stable identity across settings reloads. Shrinking does
// not interrupt running children; queued work waits for active to fall below max.
type childSlots struct {
	mu      sync.Mutex
	max     int
	active  int
	changed chan struct{}
}

func newChildSlots(max int) *childSlots {
	if max < 1 || max > 16 {
		panic("child concurrency limit must be between 1 and 16")
	}
	return &childSlots{max: max, changed: make(chan struct{})}
}

func slotsForParent(a *Agent, purpose string) *childSlots {
	if a == nil {
		return newChildSlots(1)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if purpose == childPurposeGuardian {
		if a.children.guardianSlots == nil {
			a.children.guardianSlots = newChildSlots(1)
		}
		return a.children.guardianSlots
	}
	if a.children.childSlots == nil {
		limit := defaultChildWorkers
		if a.services.cfg != nil {
			limit = a.services.cfg.MaxConcurrentAgents
		}
		a.children.childSlots = newChildSlots(limit)
	}
	return a.children.childSlots
}

func (s *childSlots) setLimit(max int) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if max == s.max {
		return
	}
	s.max = max
	close(s.changed)
	s.changed = make(chan struct{})
}

func (s *childSlots) acquire(ctx context.Context) error {
	if s == nil {
		return errors.New("child slots are unavailable")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		s.mu.Lock()
		if s.active < s.max {
			s.active++
			s.mu.Unlock()
			return nil
		}
		changed := s.changed
		s.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (s *childSlots) release() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active == 0 {
		return
	}
	s.active--
	close(s.changed)
	s.changed = make(chan struct{})
}

func cloneChildAllowed(src map[string]bool) map[string]bool {
	if src == nil {
		return nil
	}
	dst := make(map[string]bool, len(src))
	for name, enabled := range src {
		dst[name] = enabled
	}
	return dst
}

// childDecisionHooks is the only portion of a parent's shell-hook config that
// a task is allowed to inherit.  Prompt/tool decisions remain useful for the
// child, while lifecycle hooks are intentionally omitted so constructing a
// child cannot replay SessionStart/SessionEnd or parent task lifecycle work.
func childDecisionHooks(src hooks.Config) hooks.Config {
	if len(src) == 0 {
		return hooks.Config{}
	}
	allowed := map[string]bool{
		hooks.EventUserPromptSubmit: true,
		hooks.EventPreToolUse:       true,
	}
	dst := hooks.Config{}
	for event, specs := range src {
		if allowed[event] {
			dst[event] = append([]hooks.HookSpec(nil), specs...)
		}
	}
	return dst
}

// pinChildProvider returns an immutable child-owned registry whose route for
// the bound model resolves to the exact provider captured by beginStep. The
// provider pointer is part of modelBinding, while the registry is only the
// constructor's lookup surface; pinning both prevents a same-name route swap
// from changing the child between parent stream and child construction.
func pinChildProvider(source *llm.ModelRegistry, cfg config.Config, binding modelBinding) *llm.ModelRegistry {
	pinned := source.Clone()
	if binding.client != nil && binding.provider != "" && binding.model != "" {
		binding.register(pinned, cfg)
	}
	return pinned.Freeze()
}

// childToolEligibility checks the frozen child role and tool allowlist without
// evaluating arguments. Catalog construction uses this static boundary; actual
// invocations must still pass ChildToolGate with their complete arguments.
func childToolEligibility(a *Agent, name string, tool tools.Tool) (bool, string) {
	if a == nil || a.children.childState == nil {
		return false, ""
	}
	s := a.children.childState
	if (s.purpose == childPurposeGuardian || s.readOnlyWorkspace) && !childReadOnlyTools(s.purpose)[name] {
		return true, fmt.Sprintf("guardian hard deny: tool %q is outside the read-only allowlist", name)
	}
	if s.allowed != nil && !s.allowed[name] {
		return true, fmt.Sprintf("child hard deny: tool %q is outside the frozen allowlist", name)
	}
	// Delegation is deliberately one level only. This remains a hard
	// gate even when a caller passed a nil allowlist.
	if isTaskChild(s.purpose) && childControlTool(name) {
		return true, "child hard deny: nested task is not available"
	}
	if s.purpose == childPurposeGuardian {
		kind := toolKind(tool)
		if kind != permissions.KindRead {
			return true, fmt.Sprintf("guardian hard deny: tool %q is not read-only", name)
		}
	}
	return false, ""
}

// ChildToolGate is the non-overridable child admission check. Provider glue
// should call it before normal tool permission admission. For non-child
// Agents it returns an allow/no-op result. Approval requests in a
// non-interactive child are denials, never implicit approvals.
func ChildToolGate(a *Agent, tc messages.ToolCall, tool tools.Tool) (bool, string) {
	if denied, reason := childToolEligibility(a, tc.Name, tool); denied {
		return true, reason
	}
	if a == nil || a.children.childState == nil {
		return false, ""
	}
	s := a.children.childState
	if s.nonInteractive && a.services.perms != nil {
		decision, reason := a.services.perms.Check(tc.Name, tc.Arguments, toolKind(tool))
		if decision == permissions.DecisionAsk {
			if reason == "" {
				reason = "permission requires approval"
			}
			return true, "child non-interactive: " + reason
		}
	}
	return false, ""
}

// ChildRuntime returns a read-only copy of child metadata for provider glue
// and diagnostics. The returned allowlist is always independent.
func ChildRuntime(a *Agent) (purpose string, nonInteractive bool, allowed map[string]bool, ok bool) {
	if a == nil || a.children.childState == nil {
		return "", false, nil, false
	}
	s := a.children.childState
	return s.purpose, s.nonInteractive, cloneChildAllowed(s.allowed), true
}

func parentTurnContext(a *Agent) context.Context {
	if a == nil {
		return context.Background()
	}
	a.mu.Lock()
	ctx := a.turn.turnCtx
	if ctx == nil {
		ctx = a.lifecycle.rootCtx
	}
	a.mu.Unlock()
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

// inheritBorrowedTools copies only implementations absent from the child's
// own registry.  Built-ins and configured child tools stay authoritative even
// when a parent extension uses a colliding name (for example a project tool
// named Read).  The returned registry scope contains no disposer or parent
// pointer; the borrowed implementations remain reachable through the parent
// step lease until the child finishes.
func (a *Agent) inheritBorrowedTools(lease *tools.Lease) {
	if a == nil || lease == nil || a.services.registry == nil || a.children.childState == nil || !isTaskChild(a.children.childState.purpose) {
		return
	}
	for _, name := range lease.Names() {
		if a.children.childState.allowed != nil && !a.children.childState.allowed[name] {
			continue
		}
		if _, exists := a.services.registry.Get(name); exists {
			continue
		}
		tool, ok := lease.Get(name)
		if !ok || tool == nil {
			continue
		}
		a.services.registry.RegisterIn("inherited", tool)
		a.discovery.deferTools[name] = true
	}
}

// childOptionsFromParent freezes the only mutable parent inputs consumed by a
// child. The provider constructor takes ownership of the copies and creates
// fresh session resources/identity around them.
func childOptionsFromParent(a *Agent, purpose string) (config.Config, Options, error) {
	if a == nil {
		return config.Config{}, Options{}, errors.New("agent: nil parent")
	}
	if purpose != childPurposeTask && purpose != childPurposeGuardian && purpose != childPurposeReview {
		return config.Config{}, Options{}, fmt.Errorf("agent: unknown child purpose %q", purpose)
	}
	cfg, binding, sourceModels, parentID, registryNames, perms, parentCtx := a.childSourceSnapshot()
	a.mu.Lock()
	inheritedCapabilities := make([]protocol.CapabilityRequest, 0, len(a.capabilities.capabilityGrants))
	var executionGuard *sandbox.ExecutionGuard
	if a.services.sandbox != nil {
		executionGuard = a.services.sandbox.ExecutionGuard()
	}
	for _, grant := range a.capabilities.capabilityGrants {
		inheritedCapabilities = append(inheritedCapabilities, grant)
	}
	revokingCapabilities := a.capabilities.capabilityRevoking
	readOnly := a.children.childState != nil && a.children.childState.readOnlyWorkspace
	var access *childAccessCoordinator
	if isTaskChild(purpose) && !readOnly && a.services.sandbox != nil {
		access = &childAccessCoordinator{parent: a, sandboxRevision: a.services.sandbox.Revision, revocationRevision: a.capabilities.revocationRevision}
	}
	a.mu.Unlock()
	if revokingCapabilities {
		return config.Config{}, Options{}, errors.New("agent: parent sandbox capabilities are being revoked")
	}
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	// Freeze the catalog after pinning the provider that was bound at the step
	// boundary. A registry route can be replaced while a request is streaming;
	// resolving the same model name from that newer route would silently send a
	// child through a different provider. Clone keeps the parent's immutable
	// snapshot intact, while Register/Route(Default) creates a child-owned
	// exact binding before the final Freeze.
	providers := pinChildProvider(sourceModels, cfg, binding)
	if perms == nil {
		perms = cfg.PermManager()
	} else {
		perms = perms.Clone()
	}
	cfg.PermissionMode = string(perms.CurrentMode())
	allowed := childAllowedTools(purpose, registryNames)
	if binding.model != "" {
		cfg.Model = binding.model
	}
	cfg.SessionID = ""
	cfg.EnableGuardian = config.BoolPtr(false)
	// The constructor filters cfg.Hooks to decision hooks. It must not replay
	// project lifecycle commands, start MCP servers, or write project memory state as
	// a startup side effect. Parent SubagentStart/Stop callbacks remain around
	// delegation itself; they are not duplicated inside the child.
	cfg.MCPServers = nil
	cfg.EnableProjectMemory = false
	return cfg, Options{
		RootContext:           parentCtx,
		EffectiveConfigFrozen: true,
		ProviderRegistry:      providers,
		Permissions:           perms,
		NonInteractive:        true,
		ReadOnlyWorkspace:     readOnly,
		AllowedTools:          allowed,
		Purpose:               purpose,
		ParentSessionID:       parentID,
		InheritedCapabilities: inheritedCapabilities,
		ExecutionGuard:        executionGuard,
		access:                access,
	}, nil
}

// childSourceSnapshot captures the immutable parent state a child inherits at a
// step boundary (or, for direct constructor callers, at the call boundary):
// config, active binding, frozen catalog, tool-name set, permissions, and the
// context the child runs under.
func (a *Agent) childSourceSnapshot() (cfg config.Config, binding modelBinding, sourceModels *llm.ModelRegistry, parentID string, registryNames []string, perms *permissions.Manager, parentCtx context.Context) {
	a.mu.Lock()
	defer a.mu.Unlock()
	cfg = cloneConfig(a.services.cfg)
	binding = a.modelsState.activeBinding
	parentID = a.conversation.sessionID
	// A child launched by a tool inherits the exact step admission boundary,
	// not whichever model/config/catalog happens to be live after a reload.
	// The parent captures this snapshot in beginStep and clears it when the turn
	// ends; the turn check prevents reuse by a later operation.
	if a.turn.busy && a.children.childStep != nil && a.children.childStep.turn == a.sequences.turnSeq {
		step := a.children.childStep
		cfg = cloneConfig(&step.cfg)
		binding = step.binding
		sourceModels = step.models
		registryNames = append([]string(nil), step.registryNames...)
	} else {
		if binding.model != "" {
			cfg.Model = binding.model
		}
		if a.services.models != nil {
			// Direct constructor callers may not have gone through a running
			// step; still freeze the catalog at this boundary.
			sourceModels = a.services.models.Freeze()
		}
		if a.services.registry != nil {
			registryNames = a.services.registry.Names()
		}
	}
	parentCtx = a.turn.turnCtx
	if parentCtx == nil {
		parentCtx = a.lifecycle.rootCtx
	}
	perms = a.services.perms
	return cfg, binding, sourceModels, parentID, registryNames, perms, parentCtx
}

// childAllowedTools computes the tool-name set a child may call for its
// purpose: task children drop the delegation tools, guardians are restricted to
// the built-in read-only set.
func childAllowedTools(purpose string, registryNames []string) map[string]bool {
	allowed := make(map[string]bool, len(registryNames))
	for _, name := range registryNames {
		allowed[name] = true
	}
	if isTaskChild(purpose) {
		for _, name := range []string{"SpawnAgent", "FollowupAgent", "StopAgent", "ListAgents", "ReadAgent", "WaitAgent"} {
			delete(allowed, name)
		}
	}
	if purpose == childPurposeGuardian {
		allowed = make(map[string]bool, len(guardianReadOnlyTools))
		for name := range guardianReadOnlyTools {
			allowed[name] = true
		}
	}
	return allowed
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
	r, err := a.services.supervisor.Launch(supervisorParentAdapter{a: a}, parentTurnContext(a), task, childPurposeTask, callID)
	if err != nil {
		return protocol.AgentReceipt{}, err
	}
	r.Mu.Lock()
	defer r.Mu.Unlock()
	return protocol.AgentReceipt{AgentID: r.Fact.Child.SessionID, Status: "accepted"}, nil
}

// Guardian is an internal synchronous inspection, driven by the same supervisor.
func (a *Agent) runGuardianChild(ctx context.Context, description string) (string, error) {
	if a.children.childState != nil {
		return "", errors.New("nested guardian is not available")
	}
	if ctx == nil {
		ctx = parentTurnContext(a)
	}
	r, err := a.services.supervisor.Launch(supervisorParentAdapter{a: a}, ctx, childTask{Description: description, SystemPrompt: GuardianSystem}, childPurposeGuardian, "")
	if err != nil {
		return "", err
	}
	<-r.Done
	if err := a.persistenceFailure(); err != nil {
		return "", &guardianBoundaryError{fmt.Errorf("guardian outcome persistence failed: %w", err)}
	}
	r.Mu.Lock()
	defer r.Mu.Unlock()
	if r.ExecutionBoundaryErr != nil {
		return "", &guardianBoundaryError{r.ExecutionBoundaryErr}
	}
	return r.Fact.Child.Run.Output, r.Err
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

// Reserve workspace-changing workflows against queued/running shared workers.
// Child admission uses the same supervisor lock. No file ownership service is
// introduced: this protects harness workflows, not arbitrary concurrent shells.
func (a *Agent) reserveWorkspaceMutation() (func(), error) {
	s := a.services.supervisor
	if s == nil {
		return func() {}, nil
	}
	return s.ReserveWorkspace()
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
		r, err := a.services.supervisor.Lookup(protocol.SessionID(a.conversation.sessionID))
		if err != nil {
			return err
		}
		recipient = r.Parent
	} else {
		return a.services.supervisor.SendChildMessage(ctx, a.conversation.sessionID, id, target, body)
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
					if a.children.attention == nil {
						a.children.attention = map[protocol.SessionID]string{}
					}
					fresh := a.children.attention[row.SessionID] != interactionID
					a.children.attention[row.SessionID] = interactionID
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
