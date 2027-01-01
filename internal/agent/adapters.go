package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	agentcoding "ccdp/internal/agent/coding"
	agentmemory "ccdp/internal/agent/memory"
	agentquery "ccdp/internal/agent/query"
	agentreview "ccdp/internal/agent/review"
	agentsup "ccdp/internal/agent/supervisor"
	"ccdp/internal/changes"
	"ccdp/internal/config"
	"ccdp/internal/execution"
	"ccdp/internal/hooks"
	"ccdp/internal/llm"
	"ccdp/internal/mcp"
	"ccdp/internal/messages"
	"ccdp/internal/permissions"
	"ccdp/internal/projectmemory"
	"ccdp/internal/prompt"
	"ccdp/internal/protocol"
	corereview "ccdp/internal/review"
	"ccdp/internal/sandbox"
	"ccdp/internal/session"
	"ccdp/internal/session/archive"
	"ccdp/internal/session/journal"
	"ccdp/internal/skills"
	"ccdp/internal/supervision"
	"ccdp/internal/tools"
)

type codingHostAdapter struct{ a *Agent }

func (h codingHostAdapter) SessionID() string { return h.a.SessionID() }

func (h codingHostAdapter) Workspace() string {
	h.a.mu.Lock()
	defer h.a.mu.Unlock()
	return h.a.services.cfg.Workspace
}

func (h codingHostAdapter) SessionDir() string {
	h.a.mu.Lock()
	defer h.a.mu.Unlock()
	return h.a.services.cfg.SessionDir
}

func (h codingHostAdapter) NoSessionPersistence() bool {
	h.a.mu.Lock()
	defer h.a.mu.Unlock()
	return h.a.services.cfg.NoSessionPersistence
}

func (h codingHostAdapter) AutomaticCheckpoints() bool {
	h.a.mu.Lock()
	defer h.a.mu.Unlock()
	return h.a.services.cfg.AutomaticCheckpoints != nil && *h.a.services.cfg.AutomaticCheckpoints
}

func (h codingHostAdapter) IsChild() bool { return h.a.children.childState != nil }

func (h codingHostAdapter) HasPersistence() bool { return h.a.persistenceHandle() != nil }

func (h codingHostAdapter) SandboxSnapshot() *sandbox.Sandbox {
	h.a.mu.Lock()
	defer h.a.mu.Unlock()
	return h.a.services.sandbox.Snapshot()
}

func (h codingHostAdapter) TurnSeq() uint64 {
	h.a.mu.Lock()
	defer h.a.mu.Unlock()
	return h.a.sequences.turnSeq
}

func (h codingHostAdapter) HistoryClone() []messages.Message {
	h.a.mu.Lock()
	defer h.a.mu.Unlock()
	return messages.Clone(h.a.historyLocked())
}

func (h codingHostAdapter) ReadRecords() ([]session.Record, error) {
	return h.a.persistenceHandle().Read(session.Beginning)
}

func (h codingHostAdapter) CommitAuxiliary(transactionID string, fact session.Event) (session.CommitResult, error) {
	return h.a.commitAuxiliary(transactionID, fact)
}

func (h codingHostAdapter) EmitStatus(format string, args ...any) {
	h.a.emitStatus(format, args...)
}

func (h codingHostAdapter) NextRuntimeID(prefix string) string { return nextRuntimeID(prefix) }

func (h codingHostAdapter) ReserveWorkspaceMutation() (func(), error) {
	return h.a.reserveWorkspaceMutation()
}

func (h codingHostAdapter) HasActiveProcesses() bool {
	return h.a.services.resources != nil && h.a.services.resources.Processes.Count() > 0
}

func (h codingHostAdapter) HasActiveChildren(ctx context.Context) (bool, error) {
	if h.a.services.supervisor == nil {
		return false, nil
	}
	rows, err := h.a.Sessions().ListChildren(ctx)
	if err != nil {
		return false, err
	}
	for _, row := range rows {
		if row.Run.Active() {
			return true, nil
		}
	}
	return false, nil
}

func (h codingHostAdapter) ValidateHistoryReplacement(history []messages.Message, turnID string) error {
	return h.a.persistenceHandle().ValidateHistoryReplacement(history, turnID)
}

func (h codingHostAdapter) CancelRunInputs(runID string) error {
	return h.a.cancelRunInputsFromWorker(runID)
}

func (h codingHostAdapter) AuthorizeWrite(ctx context.Context, cmdID protocol.CommandID, path, restorePlan string) error {
	return h.a.authorizeCommand(ctx, cmdID, "Write", map[string]any{"file_path": path, "restore_plan": restorePlan}, permissions.KindWrite)
}

func (h codingHostAdapter) ReplaceHistory(history []messages.Message, turnID string) error {
	return h.a.replaceHistoryFromWorker(historyReplacementPrepared{history: history, turnID: turnID})
}

func (h codingHostAdapter) ClearTrackedFiles() {
	if h.a.services.resources != nil {
		h.a.services.resources.Files.Clear()
	}
}

func (h codingHostAdapter) PublishRestored(mode, pointID string) {
	h.a.emit(protocol.EventView{Kind: protocol.EventStateChanged, Text: "restored " + mode + " to " + pointID})
	h.a.publishState()
}

func (a *Agent) codingService() *agentcoding.Service {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.services.coding == nil {
		a.services.coding = agentcoding.New(codingHostAdapter{a: a}, nil, "")
	}
	return a.services.coding
}

func (a *Agent) codingStore() *changes.Store {
	return a.codingService().Store()
}

func (a *Agent) captureCoding(ctx context.Context) (changes.Snapshot, error) {
	return a.codingService().Capture(ctx)
}

func (a *Agent) captureRecoveryPoint(ctx context.Context, turnID, summary string, excludeMessageID ...string) (session.RecoveryPointRecorded, error) {
	return a.codingService().CaptureRecoveryPoint(ctx, turnID, summary, excludeMessageID...)
}

func (a *Agent) sealRecoveryPoint(ctx context.Context, p session.RecoveryPointRecorded) error {
	return a.codingService().SealRecoveryPoint(ctx, p)
}

func (a *Agent) recoveryPoints() ([]session.RecoveryPointRecorded, error) {
	return a.codingService().RecoveryPoints()
}

func (a *Agent) beginAutomaticCheckpoint(ctx context.Context, turnID, text, inputID string) (func(), error) {
	return a.codingService().BeginAutomaticCheckpoint(ctx, turnID, text, inputID)
}

func (a *Agent) beforeCodingWrite(path string, knownBefore []byte) (func() error, error) {
	return a.codingService().BeforeWrite(path, knownBefore)
}

func (a *Agent) recordCodingWrite(path string) (func() error, error) {
	return a.codingService().RecordWrite(path)
}

func (a *Agent) inverseMutationPlan(point session.RecoveryPointRecorded, current changes.Snapshot, selection []string) (changes.Plan, error) {
	return a.codingService().InverseMutationPlan(point, current, selection)
}

func (a *Agent) runRestore(ctx context.Context, cmd protocol.Command) (string, error) {
	return a.codingService().RunRestore(ctx, cmd)
}

type reviewExecutor func(context.Context, config.Config, Options, string) (string, error)
type reviewSaveError = agentreview.SaveError
type reviewLaunch = agentreview.LaunchInfo
type pendingReview = agentreview.PendingReport

const reviewInstructions = agentreview.Instructions

func bindReviewInstructions(cfg *config.Config) { agentreview.BindInstructions(cfg) }

type reviewHostAdapter struct{ a *Agent }

func (h reviewHostAdapter) SessionID() string            { return h.a.SessionID() }
func (h reviewHostAdapter) ConfigSnapshot() config.Config { return h.a.configSnapshot() }

func (h reviewHostAdapter) WorkspaceAndSandbox() (string, *sandbox.Sandbox) {
	h.a.mu.Lock()
	defer h.a.mu.Unlock()
	return h.a.services.cfg.Workspace, h.a.services.sandbox.Snapshot()
}

func (h reviewHostAdapter) ReviewLimits() config.ReviewConfig {
	h.a.mu.Lock()
	defer h.a.mu.Unlock()
	return h.a.services.cfg.Review.Limits()
}

func (h reviewHostAdapter) CodingStore() *changes.Store { return h.a.codingStore() }

func (h reviewHostAdapter) ReadRecords() ([]session.Record, error) {
	return h.a.persistenceHandle().Read(session.Beginning)
}

func (h reviewHostAdapter) CommitAuxiliary(transactionID string, fact session.Event) (session.CommitResult, error) {
	return h.a.commitAuxiliary(transactionID, fact)
}

func (h reviewHostAdapter) PrecheckCommand(toolName string, args map[string]any, kind permissions.ToolKind) error {
	return h.a.precheckCommand(toolName, args, kind)
}

func (h reviewHostAdapter) AuthorizeCommand(ctx context.Context, id protocol.CommandID, toolName string, args map[string]any, kind permissions.ToolKind) error {
	return h.a.authorizeCommand(ctx, id, toolName, args, kind)
}

func (h reviewHostAdapter) NextRuntimeID(prefix string) string { return nextRuntimeID(prefix) }

func (h reviewHostAdapter) PublishTranscriptItem(item protocol.TranscriptItem) {
	h.a.mu.Lock()
	defer h.a.mu.Unlock()
	h.a.flushStreamsLocked()
	h.a.views.transcript.Put(item)
	h.a.publishViewLocked(protocol.EventView{Kind: protocol.EventOperationProgress, SessionID: protocol.SessionID(h.a.SessionID()), Transcript: &item})
}

func (h reviewHostAdapter) OnReportSaved(id string, row session.ReviewRecorded) error {
	if h.a.services.supervisor == nil {
		return nil
	}
	var runs []*managedRun
	for _, r := range h.a.services.supervisor.Directory().Children() {
		runs = append(runs, r)
	}
	for _, r := range runs {
		r.Mu.Lock()
		if r.Parent != nil && r.Parent.SessionID() == h.a.SessionID() && r.ReviewCommand != nil && string(r.ReviewCommand.ID) == id && !r.Fact.Child.Run.Active() && r.Fact.Child.Run.SaveError != "" {
			r.Fact.Child.Run.Error = ""
			r.Fact.Child.Run.SaveError = ""
			switch row.Status {
			case "success":
				r.Fact.Child.Run.Status = "succeeded"
			case "partial":
				r.Fact.Child.Run.Status = "partial"
			case "cancelled":
				r.Fact.Child.Run.Status = "cancelled"
			default:
				r.Fact.Child.Run.Status = "failed"
				r.Fact.Child.Run.Error = "审查失败；报告已保存，详见正文。"
			}
			r.Err = nil
			reply := agentsup.EnqueueRunRecordLocked(r, "report-saved")
			r.Mu.Unlock()
			if err := r.Parent.WaitChildRecord(reply); err != nil {
				return err
			}
			h.a.services.supervisor.PublishChildOutcome(r)
			continue
		}
		r.Mu.Unlock()
	}
	return nil
}

func (a *Agent) reviewService() *agentreview.Service {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.services.reviews == nil {
		a.services.reviews = agentreview.New(reviewHostAdapter{a: a})
	}
	return a.services.reviews
}

func (a *Agent) codingGit(ctx context.Context, id protocol.CommandID, args ...string) ([]byte, error) {
	return a.reviewService().CodingGit(ctx, id, args...)
}

func (a *Agent) resolveReviewRef(ctx context.Context, id protocol.CommandID, ref string) (string, error) {
	return a.reviewService().ResolveRef(ctx, id, ref)
}

func (a *Agent) reviewSnapshots(ctx context.Context, cmd protocol.Command) (changes.Snapshot, changes.Snapshot, error) {
	return a.reviewService().Snapshots(ctx, cmd)
}

func (a *Agent) readReviews(w *protocol.WorkflowCommand) (string, error) {
	return a.reviewService().ReadReviews(w)
}

func (a *Agent) reviewProgress(ctx context.Context, id protocol.CommandID, label string) {
	a.reviewService().Progress(ctx, id, label)
}

func (a *Agent) publishReviewItem(id protocol.CommandID, item protocol.TranscriptItem) {
	a.reviewService().PublishItem(id, item)
}

func (a *Agent) saveReview(id string) error {
	return a.reviewService().Save(id)
}

func (a *Agent) reviewGitExec(ctx context.Context, id protocol.CommandID, dir string, sb *sandbox.Sandbox, argv []string, env []string) (execution.Result, error) {
	return a.reviewService().GitExec(ctx, id, dir, sb, argv, env)
}

func (a *Agent) prepareReviewCopy(ctx context.Context, cmd protocol.Command) (*corereview.Copy, error) {
	return a.reviewService().PrepareCopy(ctx, cmd)
}

func (a *Agent) runReviewWith(ctx context.Context, cmd protocol.Command, execute reviewExecutor) (string, protocol.ExecutionOutcome, error) {
	return a.reviewService().RunWith(ctx, cmd, func(runCtx context.Context, prompt string) (string, error) {
		cfg, opts, err := childOptionsFromParent(a, childPurposeReview)
		if err != nil {
			return "", err
		}
		bindReviewInstructions(&cfg)
		opts.RootContext = runCtx
		return execute(runCtx, cfg, opts, prompt)
	})
}

func (a *Agent) launchReview(cmd protocol.Command) (string, error) {
	w := *cmd.Workflow
	w.Paths = append([]string(nil), w.Paths...)
	cmd.Workflow = &w
	r, err := a.services.supervisor.LaunchWithReview(supervisorParentAdapter{a: a}, a.lifecycle.rootCtx, childTask{
		Description: "代码审查 · " + w.Scope, Role: "worker", WorkspaceMode: "shared", ContextMode: "fresh", WaitPolicy: "observe",
		SystemPrompt: SubagentDefaultSystem + "\n" + reviewInstructions,
	}, childPurposeReview, "", &cmd)
	if err != nil {
		return "", err
	}
	r.Mu.Lock()
	sid, rid := r.Fact.Child.SessionID, r.Fact.Child.Run.ID
	r.Mu.Unlock()
	b, err := json.Marshal(reviewLaunch{SessionID: sid, RunID: rid, Message: fmt.Sprintf("审查子 agent 已启动：%s。按 Ctrl+A 打开子 agent 列表查看过程和结果；主会话可继续工作。", sid)})
	return string(b), err
}

// Headless clients wait for their review child; terminal clients only consume
// the launch receipt and use the ordinary child directory/reader thereafter.
func (a *Agent) ReadReviewOperation(ctx context.Context, id protocol.CommandID) (OperationResult, error) {
	result, err := a.ReadOperation(ctx, id)
	if err != nil || !result.Complete || result.Status != "success" {
		return result, err
	}
	var launch reviewLaunch
	if json.Unmarshal([]byte(result.Output), &launch) != nil || launch.SessionID == "" {
		return result, nil
	}
	r, err := a.services.supervisor.Lookup(launch.SessionID)
	if err != nil {
		return result, err
	}
	r.Mu.Lock()
	run := r.Fact.Child.Run
	r.Mu.Unlock()
	result.Complete = !run.Active()
	if !result.Complete {
		result.Output = ""
		return result, nil
	}
	result.Output, result.Error = run.Output, run.Error
	result.Status = string(run.Outcome())
	if run.SaveError != "" {
		result.Status = "error"
		result.Error = run.SaveError
	}
	if full, e := a.readReviews(&protocol.WorkflowCommand{Action: "report", ID: string(id)}); e == nil {
		result.Output = full
	}
	return result, nil
}

// SessionSupervisor is exported for callers that share one supervision tree.
type SessionSupervisor = agentsup.SessionSupervisor
type managedRun = agentsup.ManagedRun
type managedClient = agentsup.ManagedClient
type preparedChild = agentsup.PreparedChild
type childHandle = agentsup.ChildHandle
type childTask = agentsup.ChildTask
type memoryRunRecords = agentsup.MemoryRunRecords
type agentReadCursor = agentsup.AgentReadCursor
type childRunBoundary = agentsup.ChildRunBoundary

func enqueueRunOutcomeLocked(r *managedRun) <-chan error {
	return agentsup.EnqueueRunOutcomeLocked(r)
}

func bindChildWorkspace(cfg *config.Config, opts *Options, mode, root, parent string) {
	prep := agentsup.PreparedChild{
		Config:                *cfg,
		ReadOnlyWorkspace:     opts.ReadOnlyWorkspace,
		AllowedTools:          opts.AllowedTools,
		InheritedCapabilities: opts.InheritedCapabilities,
	}
	agentsup.BindWorkspace(cfg, &prep, mode, root, parent)
	opts.ReadOnlyWorkspace = prep.ReadOnlyWorkspace
	opts.AllowedTools = prep.AllowedTools
	opts.InheritedCapabilities = prep.InheritedCapabilities
}

func encodeAgentTextPage(page protocol.AgentReadPage, c agentReadCursor, text string, more bool, budget int) (string, error) {
	return agentsup.EncodeAgentTextPage(page, c, text, more, budget)
}

func resolveChildTask(task childTask) (childTask, error) {
	return agentsup.ResolveChildTask(task)
}

type supervisorChildHandle struct{ *Agent }

func (h supervisorChildHandle) AppendReviewReport(cmdID, output string) error {
	message := messages.Message{ID: "review-report-" + cmdID, Role: messages.RoleAssistant, Content: output}
	return h.Agent.appendHistory(message)
}

func (h supervisorChildHandle) PublishState() { h.Agent.publishState() }

func (h supervisorChildHandle) CanFinalizeReview(ctx context.Context) bool {
	if ctx.Err() != nil {
		return false
	}
	h.Agent.mu.Lock()
	cfg := *h.Agent.services.cfg
	h.Agent.mu.Unlock()
	calls := 0
	for _, m := range h.Agent.History() {
		if m.Role == messages.RoleAssistant {
			calls++
		}
	}
	return cfg.MaxTurns <= 0 || calls < cfg.MaxTurns
}

type supervisorRootAdapter struct{ *Agent }

func (h supervisorRootAdapter) RootContext() context.Context { return h.Agent.rootContext() }
func (h supervisorRootAdapter) ReadInitialRecords() ([]session.Record, error) {
	p := h.Agent.persistenceHandle()
	if p == nil {
		return nil, session.ErrClosed
	}
	return p.Read(session.Beginning)
}
func (h supervisorRootAdapter) SignalChildActivity() { h.Agent.signalChildActivity() }
func (h supervisorRootAdapter) PublishChildUpdate(u protocol.Update) {
	h.Agent.publishChildUpdate(u)
}
func (h supervisorRootAdapter) RemoveChildWorkspace(ctx context.Context, dir string) error {
	return h.Agent.removeChildWorkspace(ctx, dir)
}
func (h supervisorRootAdapter) RemoveMergedWorkspace(ctx context.Context, row protocol.ChildSession) error {
	return h.Agent.removeMergedWorkspace(ctx, row)
}
func (h supervisorRootAdapter) EmitStatus(format string, args ...any) {
	h.Agent.emitStatus(format, args...)
}

type supervisorParentAdapter struct{ a *Agent }

func (h supervisorParentAdapter) HistoryArtifacts() (journal.ArtifactReader, error) {
	return h.a.historyArtifacts()
}
func (h supervisorParentAdapter) ConfigSnapshot() config.Config { return h.a.configSnapshot() }
func (h supervisorParentAdapter) SandboxSnapshot() *sandbox.Sandbox {
	h.a.mu.Lock()
	defer h.a.mu.Unlock()
	return h.a.services.sandbox.Snapshot()
}
func (h supervisorParentAdapter) CodingStore() *changes.Store { return h.a.codingStore() }
func (h supervisorParentAdapter) CaptureCoding(ctx context.Context) (changes.Snapshot, error) {
	return h.a.captureCoding(ctx)
}
func (h supervisorParentAdapter) ResolveGitRef(ctx context.Context, ref string) (string, error) {
	return h.a.resolveReviewRef(ctx, "", ref)
}
func (h supervisorParentAdapter) PrecheckShell(args map[string]any) error {
	return h.a.precheckCommand("Bash", args, permissions.KindShell)
}
func (h supervisorParentAdapter) AuthorizeShell(ctx context.Context, id protocol.CommandID, args map[string]any) error {
	return h.a.authorizeCommand(ctx, id, "Bash", args, permissions.KindShell)
}
func (h supervisorParentAdapter) NextRuntimeID(prefix string) string { return nextRuntimeID(prefix) }
func (h supervisorParentAdapter) EmitStatus(format string, args ...any) {
	h.a.emitStatus(format, args...)
}
func (h supervisorParentAdapter) SessionID() string            { return h.a.SessionID() }
func (h supervisorParentAdapter) RootContext() context.Context { return h.a.rootContext() }
func (h supervisorParentAdapter) TurnSeq() uint64              { return h.a.currentTurnSeq() }
func (h supervisorParentAdapter) ForkHistory() []messages.Message {
	h.a.mu.Lock()
	defer h.a.mu.Unlock()
	return cloneForkHistory(h.a.conversation.durable.History)
}
func (h supervisorParentAdapter) AdmitMessage(cmd protocol.Command) (protocol.Receipt, error) {
	return h.a.AdmitMessage(cmd)
}
func (h supervisorParentAdapter) IsClosed() bool                 { return h.a.childParentClosed() }
func (h supervisorParentAdapter) ChildPolicy() *sandbox.Sandbox  { return h.a.childPolicy() }
func (h supervisorParentAdapter) ChildResultCapture() supervision.ResultCapture {
	return h.a.childResultCapture()
}
func (h supervisorParentAdapter) ChildResultBudget() int { return h.a.childResultBudget() }
func (h supervisorParentAdapter) AcquireSlot(ctx context.Context, purpose string) (func(), error) {
	slots := h.a.childSlotsForRun(purpose)
	if err := slots.acquire(ctx); err != nil {
		return nil, err
	}
	return slots.release, nil
}
func (h supervisorParentAdapter) PrepareChild(purpose, system string) (agentsup.PreparedChild, error) {
	cfg, opts, lease, catalog, err := h.a.prepareChild(purpose, system)
	if err != nil {
		return agentsup.PreparedChild{}, err
	}
	goalSessionID := ""
	if opts.goalOwner != nil {
		goalSessionID = opts.goalOwner.SessionID()
	}
	return agentsup.PreparedChild{
		Config:                cfg,
		Permissions:           opts.Permissions,
		NonInteractive:        opts.NonInteractive,
		ReadOnlyWorkspace:     opts.ReadOnlyWorkspace,
		AllowedTools:          opts.AllowedTools,
		InheritedCapabilities: opts.InheritedCapabilities,
		GoalOwner:             opts.goalOwner,
		GoalOwnerID:           opts.goalOwnerID,
		GoalSessionID:         goalSessionID,
		Lease:                 lease,
		ToolLease:             catalog,
		Opaque:                opts,
	}, nil
}
func (h supervisorParentAdapter) OpenChild(ctx context.Context, req agentsup.OpenRequest) (agentsup.ChildHandle, error) {
	opts, _ := req.Prepared.Opaque.(Options)
	opts.Supervisor = req.Supervisor
	opts.RootContext = ctx
	opts.NonInteractive = req.Prepared.NonInteractive
	opts.ReadOnlyWorkspace = req.Prepared.ReadOnlyWorkspace
	opts.AllowedTools = req.Prepared.AllowedTools
	opts.InheritedCapabilities = req.Prepared.InheritedCapabilities
	opts.memoryResume = req.MemoryResume
	opts.memoryBlobs = req.MemoryBlobs
	var source historyArtifactSource
	if req.HistorySource != nil {
		source = supervisorHistorySourceAdapter{req.HistorySource}
	}
	factory := childFactory{
		config:        req.Prepared.Config,
		options:       opts,
		initial:       req.Initial,
		history:       req.History,
		historySource: source,
		tools:         req.Prepared.ToolLease,
		recoveryID:    req.RecoveryID,
	}
	child, err := factory.openAgent(ctx)
	if err != nil {
		return nil, err
	}
	return supervisorChildHandle{Agent: child}, nil
}
func (h supervisorParentAdapter) RunChildHook(ctx context.Context, start bool, text string) {
	h.a.runChildHook(ctx, start, text)
}
func (h supervisorParentAdapter) RunReviewWith(ctx context.Context, cmd protocol.Command, execute func(context.Context, string) (string, error)) (string, protocol.ExecutionOutcome, error) {
	return h.a.reviewService().RunWith(ctx, cmd, execute)
}
func (h supervisorParentAdapter) EnqueueChildRecord(record supervision.RunRecord) <-chan error {
	return h.a.enqueueChildRecord(record)
}
func (h supervisorParentAdapter) WaitChildRecord(reply <-chan error) error {
	return h.a.waitChildRecord(reply)
}
func (h supervisorParentAdapter) MarkPersistenceFailure(err error) { h.a.markPersistenceFailure(err) }
func (h supervisorParentAdapter) SignalChildActivity()             { h.a.signalChildActivity() }
func (h supervisorParentAdapter) PublishState()                    { h.a.publishState() }
func (h supervisorParentAdapter) RemoveChildWorkspace(ctx context.Context, dir string) error {
	return h.a.removeChildWorkspace(ctx, dir)
}

type supervisorHistorySourceAdapter struct{ s agentsup.HistoryArtifactSource }

func (a supervisorHistorySourceAdapter) historyArtifacts() (journal.ArtifactReader, error) {
	return a.s.HistoryArtifacts()
}

func supervisorHooks() agentsup.RuntimeHooks {
	return agentsup.RuntimeHooks{
		NewSessionID:        newSessionID,
		NextRuntimeID:       nextRuntimeID,
		UsageFromSession:    usageFromSession,
		ReadOperationResult: readOperationResult,
		ReadInputResult:     readInputResult,
		PriorInputReceipt:   priorInputReceipt,
	}
}

func priorInputReceipt(records []session.Record, cmd protocol.Command, stopped bool) (protocol.Receipt, bool, error) {
	body := *cmd.Input
	if body.ID == "" {
		body.ID = protocol.InputID(cmd.ID)
	}
	input := durableInputs(records)[body.ID]
	if input == nil {
		return protocol.Receipt{}, false, nil
	}
	digest, err := submitInputDigest(body)
	if err != nil {
		return protocol.Receipt{}, false, err
	}
	priorDigest, err := input.inputDigest()
	if err != nil {
		return protocol.Receipt{}, false, err
	}
	receipt := input.receipt(cmd.ID, cmd.SessionID)
	if len(records) > 0 {
		receipt.Revision.LogSeq = records[len(records)-1].Seq
	}
	if digest != priorDigest {
		receipt.Status = protocol.ReceiptRejected
		receipt.Error = &protocol.CommandError{Code: protocol.ErrorInvalidCommand, Message: "input id was already used for different text, strategy or images"}
	} else if stopped && receipt.Status == protocol.ReceiptScheduled && body.Strategy != protocol.InputMessage {
		receipt.Status = protocol.ReceiptRejected
		receipt.Error = &protocol.CommandError{Code: protocol.ErrorInvalidState, Message: "input was already accepted but not delivered before the run stopped; use a new input id to continue"}
	}
	return receipt, true, nil
}

func newSessionSupervisor(root *Agent, memoryChildren map[protocol.RunID]memoryRunRecords) *SessionSupervisor {
	return agentsup.New(
		supervisorRootAdapter{Agent: root},
		supervisorParentAdapter{a: root},
		root.services.cfg.SessionDir,
		root.services.cfg.NoSessionPersistence,
		memoryChildren,
		supervisorHooks(),
	)
}

func (a *Agent) Sessions() protocol.SessionDirectory { return a.services.supervisor }

// SetChildInteraction is an application-owned human input capability. Merely
// opening an observer must never enable approvals.
func (a *Agent) SetChildInteraction(enabled bool) {
	if a.services.supervisor == nil {
		return
	}
	a.services.supervisor.SetInteractive(enabled)
}

// WaitChildren lets headless clients keep the application alive until explicit
// background work settles. Observing a terminal page does not call this.
func (a *Agent) WaitChildren(ctx context.Context) error {
	if a.services.supervisor == nil {
		return nil
	}
	return a.services.supervisor.WaitChildren(ctx)
}

func (a *Agent) prepareChild(purpose, system string) (config.Config, Options, *mcp.StepLease, *tools.Lease, error) {
	a.settingsCommitMu.Lock()
	defer a.settingsCommitMu.Unlock()
	cfg, opts, err := childOptionsFromParent(a, purpose)
	if err != nil {
		return cfg, opts, nil, nil, err
	}
	a.mu.Lock()
	var lease *mcp.StepLease
	var catalog *tools.Lease
	expired := false
	if step := a.children.childStep; step != nil && a.turn.busy && step.turn == a.sequences.turnSeq {
		lease = step.mcpLease.Retain()
		expired = step.mcpLease != nil && lease == nil
		catalog = step.toolLease
	} else if a.services.mcp != nil {
		lease = a.services.mcp.AcquireStep(a.services.registry)
		catalog = lease.Tools
	} else {
		catalog = a.services.registry.Acquire()
	}
	a.mu.Unlock()
	if expired {
		return cfg, opts, nil, nil, fmt.Errorf("parent step lease ended while preparing child; retry at the next safe boundary")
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
	opts.goalOwner, opts.goalOwnerID = a.goalAccount()
	return cfg, opts, lease, catalog, nil
}

func (a *Agent) prepareChildWorkspace(ctx context.Context, task childTask, cfg *config.Config, opts *Options) (string, string, error) {
	prep := agentsup.PreparedChild{
		Config:                *cfg,
		ReadOnlyWorkspace:     opts.ReadOnlyWorkspace,
		AllowedTools:          opts.AllowedTools,
		InheritedCapabilities: opts.InheritedCapabilities,
	}
	dir, baseID, err := agentsup.PrepareWorkspace(ctx, supervisorParentAdapter{a: a}, task, &prep)
	*cfg = prep.Config
	opts.ReadOnlyWorkspace = prep.ReadOnlyWorkspace
	opts.AllowedTools = prep.AllowedTools
	opts.InheritedCapabilities = prep.InheritedCapabilities
	return dir, baseID, err
}

func applyChildRole(cfg *config.Config, opts *Options, role, workspace string) {
	prep := agentsup.PreparedChild{
		Config:                *cfg,
		ReadOnlyWorkspace:     opts.ReadOnlyWorkspace,
		AllowedTools:          opts.AllowedTools,
		InheritedCapabilities: opts.InheritedCapabilities,
	}
	agentsup.ApplyRole(cfg, &prep, role, workspace)
	opts.ReadOnlyWorkspace = prep.ReadOnlyWorkspace
	opts.AllowedTools = prep.AllowedTools
	opts.InheritedCapabilities = prep.InheritedCapabilities
}

func (a *Agent) removeChildWorkspace(ctx context.Context, dir string) error {
	return agentsup.RemoveWorkspace(ctx, supervisorParentAdapter{a: a}, dir)
}

func (a *Agent) removeMergedWorkspace(ctx context.Context, row protocol.ChildSession) error {
	return agentsup.RemoveMergedWorkspace(ctx, supervisorParentAdapter{a: a}, row)
}

type queryHostAdapter struct{ a *Agent }

func (h queryHostAdapter) SessionID() string { return h.a.SessionID() }

func (h queryHostAdapter) CaptureSnapshot(ctx context.Context) *agentquery.RuntimeSnapshot {
	return h.a.captureQuerySnapshot(ctx)
}

func (h queryHostAdapter) BuildMemoryReport(cfg config.Config) (protocol.MemoryReport, error) {
	return h.a.buildMemoryReport(cfg)
}

func (h queryHostAdapter) ReadRecords() ([]session.Record, bool, error) {
	p := h.a.persistenceHandle()
	if p == nil {
		return nil, false, nil
	}
	records, err := p.Read(session.Beginning)
	return records, true, err
}

func (h queryHostAdapter) ExportSnapshot() *archive.Snapshot {
	h.a.mu.Lock()
	defer h.a.mu.Unlock()
	return &archive.Snapshot{
		ID:        h.a.conversation.sessionID,
		Model:     h.a.services.cfg.Model,
		Workspace: h.a.services.cfg.Workspace,
		History:   messages.Clone(h.a.historyLocked()),
	}
}

func (h queryHostAdapter) SandboxAndWorkspace() (*sandbox.Sandbox, string) {
	h.a.mu.Lock()
	defer h.a.mu.Unlock()
	return h.a.services.sandbox, h.a.services.cfg.Workspace
}

func (h queryHostAdapter) AuthorizeGitQuery(ctx context.Context, id protocol.CommandID, argv []string) error {
	return h.a.authorizeGitQuery(ctx, id, argv)
}

func (h queryHostAdapter) AuthorizeCommand(ctx context.Context, id protocol.CommandID, toolName string, args map[string]any, kind permissions.ToolKind) error {
	return h.a.authorizeCommand(ctx, id, toolName, args, kind)
}

func (a *Agent) queryService() *agentquery.Service {
	return agentquery.New(queryHostAdapter{a: a})
}

// Query returns one of the bounded, credential-free reports exposed by the
// typed command protocol.
func (a *Agent) Query(ctx context.Context, kind protocol.QueryKind) (protocol.QueryReport, error) {
	return a.queryService().Query(ctx, kind)
}

// History returns a copy of the conversation history.
func (a *Agent) History() []messages.Message {
	a.mu.Lock()
	defer a.mu.Unlock()
	return messages.Clone(a.historyLocked())
}

// ExportMarkdown uses the same durable execution-log projection as CLI replay.
func (a *Agent) ExportMarkdown() string {
	return a.queryService().ExportMarkdown()
}

func (a *Agent) captureQuerySnapshot(ctx context.Context) *agentquery.RuntimeSnapshot {
	if a == nil {
		return nil
	}
	select {
	case <-ctx.Done():
		return nil
	default:
	}
	// The settings publication lock spans cfg, policy, hooks, MCP and registry
	// swaps. Taking its read side before Agent.mu gives typed queries one
	// coherent generation even while a worker prepares a replacement.
	a.settingsCommitMu.RLock()
	defer a.settingsCommitMu.RUnlock()
	a.mu.Lock()
	defer a.mu.Unlock()
	select {
	case <-ctx.Done():
		return nil
	default:
	}
	view := a.snapshotLocked()
	history := messages.Clone(a.historyLocked())
	cfg := cloneConfig(a.services.cfg)
	var sandboxReady bool
	var sandboxDetail string
	var sandboxRevision uint64
	var limits bool
	if a.services.sandbox != nil {
		sandboxRevision = a.services.sandbox.Revision
		limits = a.services.sandbox.Limits != nil
		if err := a.services.sandbox.BackendError(); err != nil {
			sandboxDetail = err.Error()
		} else {
			sandboxReady = true
			sandboxDetail = "macOS Seatbelt is available"
		}
	} else {
		sandboxDetail = "sandbox policy is unavailable"
	}
	var mcpNames []string
	mcpTools := map[string][]string{}
	var mcpServers []mcp.ServerSnapshot
	if a.services.mcp != nil {
		mcpNames = a.services.mcp.Names()
		for name, names := range a.services.mcp.ToolNames() {
			mcpTools[name] = append([]string(nil), names...)
		}
		mcpServers = a.services.mcp.ServerSnapshots()
	}
	var loadedHooks hooks.Config
	if a.services.hooks != nil {
		loadedHooks = a.services.hooks.Snapshot()
	}
	var loadedSkills []skills.Skill
	if a.services.skills != nil {
		loadedSkills = a.services.skills.All()
	}
	var permissionSnapshot permissions.Snapshot
	if a.services.perms != nil {
		permissionSnapshot = a.services.perms.Snapshot()
	}
	return &agentquery.RuntimeSnapshot{
		View: view, History: history, Cfg: cfg, SandboxReady: sandboxReady,
		SandboxDetail: sandboxDetail, SandboxRev: sandboxRevision,
		SandboxLimits: limits, Providers: a.services.models.Names(), MCPNames: append([]string(nil), mcpNames...),
		MCPTools: mcpTools, MCPServers: mcpServers, Hooks: loadedHooks, Skills: loadedSkills, Permissions: permissionSnapshot,
	}
}

func boundedCommandOutput(value string) string { return agentquery.BoundedOutput(value) }
func truncateRunes(s string, maxLen int) string { return agentquery.TruncateRunes(s, maxLen) }
func formatExternalCommand(argv []string) string { return agentquery.FormatExternalCommand(argv) }
func externalCommandReadOnly(argv []string) bool { return agentquery.ExternalCommandReadOnly(argv) }

type readMemoryTool = agentmemory.ReadTool
type updateMemoryTool = agentmemory.UpdateTool

type memoryHostAdapter struct{ a *Agent }

func (h memoryHostAdapter) SessionID() string            { return h.a.SessionID() }
func (h memoryHostAdapter) IsChild() bool                { return h.a.children.childState != nil }
func (h memoryHostAdapter) RootContext() context.Context { return h.a.lifecycle.rootCtx }
func (h memoryHostAdapter) ConfigSnapshot() config.Config { return h.a.configSnapshot() }

func (h memoryHostAdapter) ReadOwnRecords() ([]session.Record, error) {
	return h.a.persistenceHandle().Read(session.Beginning)
}

func (h memoryHostAdapter) StreamMaintenance(ctx context.Context, cfg config.Config, systemPrompt, userInput string, responseFormat *llm.ResponseFormat) (llm.StreamResult, error) {
	h.a.mu.Lock()
	binding := h.a.modelsState.activeBinding
	metadata := requestJournalMetadata{
		Config:           cfg.Clone(),
		SettingsRevision: h.a.sequences.settingsRev,
		ContextRevision:  h.a.sequences.contextRev,
		CatalogVersion:   h.a.sequences.catalogVersion,
		Turn:             h.a.sequences.turnSeq,
		Step:             h.a.sequences.stepSeq,
		HistoryLen:       len(h.a.historyLocked()),
	}
	h.a.mu.Unlock()
	req := llm.CompletionRequest{
		Model:          binding.model,
		Stream:         true,
		MaxTokens:      intPtr(4096),
		ResponseFormat: responseFormat,
		Messages:       []llm.ChatMessage{{Role: "system", Content: systemPrompt}, {Role: "user", Content: userInput}},
	}
	prompt.ApplyGeneration(cfg, &req)
	call, err := h.a.prepareProviderCall(binding, req)
	if err != nil {
		return llm.StreamResult{}, err
	}
	return h.a.streamPrepared(ctx, "memory", call, metadata, nil, nil)
}

func (h memoryHostAdapter) WithSettingsReadLock(fn func(current config.Config) error) error {
	h.a.settingsCommitMu.RLock()
	defer h.a.settingsCommitMu.RUnlock()
	return fn(h.a.configSnapshot())
}

func (h memoryHostAdapter) CanRunAutoMaintenance(lastAttempt time.Time) (config.Config, bool) {
	h.a.mu.Lock()
	defer h.a.mu.Unlock()
	cfg := cloneConfig(h.a.services.cfg)
	ready := cfg.EnableProjectMemory && cfg.MemoryHistory && !cfg.MemoryReadOnly &&
		!h.a.turn.busy && !h.a.lifecycle.settling && !h.a.lifecycle.closing &&
		time.Since(h.a.turn.workStartedAt) >= time.Minute &&
		time.Since(lastAttempt) >= 5*time.Minute
	return cfg, ready
}

func (h memoryHostAdapter) SubmitAutoCommand(ctx context.Context, action string) {
	_, _ = h.a.Submit(ctx, protocol.Command{
		Type:          protocol.CommandProjectMemory,
		ProjectMemory: &protocol.ProjectMemoryCommand{Action: action},
	})
}

func (a *Agent) memoryService() *agentmemory.Service {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.services.memory == nil {
		a.services.memory = agentmemory.New(memoryHostAdapter{a: a})
	}
	return a.services.memory
}

func (a *Agent) bindProjectMemoryInvocation(ctx *tools.Context, cfg config.Config, turnID string) {
	if turnID == "" {
		turnID = fmt.Sprintf("turn-%d", a.currentTurnSeq())
	}
	agentmemory.BindInvocation(ctx, cfg, a.SessionID(), turnID, a.children.childState != nil)
}

func projectMemoryStore(cfg config.Config, readOnly bool) (*projectmemory.Store, error) {
	return agentmemory.Store(cfg, readOnly)
}

func scopedMemoryStore(cfg config.Config, scope string, readOnly bool) (*projectmemory.Store, error) {
	return agentmemory.ScopedStore(cfg, scope, readOnly)
}

func projectMemorySection(cfg config.Config) (string, error) {
	return agentmemory.Section(cfg)
}

func (a *Agent) buildMemoryReport(cfg config.Config) (protocol.MemoryReport, error) {
	return agentmemory.BuildReport(cfg, a.children.childState != nil)
}

func (a *Agent) MemoryText() string {
	text, err := agentmemory.FormatReport(a.configSnapshot(), a.children.childState != nil)
	if err != nil {
		return "Memory unavailable: " + err.Error()
	}
	return text
}

func (a *Agent) applyProjectMemoryCommand(cmd protocol.Command, owned bool) protocol.Receipt {
	p := *cmd.ProjectMemory
	if a.children.childState != nil {
		return a.rejectedReceipt(cmd, protocol.ErrorInvalidCommand, "child agents use the parent's memory brief; shared memory is maintained by the parent")
	}
	if p.Action == "enable" || p.Action == "disable" || p.Action == "readonly" || p.Action == "history-on" || p.Action == "history-off" {
		receipt := a.applySettingsCommand(cmd, func(target *session.Settings) error {
			switch p.Action {
			case "enable":
				target.ProjectMemoryEnabled, target.MemoryReadOnly = true, false
			case "readonly":
				target.ProjectMemoryEnabled, target.MemoryReadOnly = true, true
			case "disable":
				target.ProjectMemoryEnabled = false
			case "history-on":
				target.MemoryHistory = true
			case "history-off":
				target.MemoryHistory = false
			}
			return nil
		}, owned)
		if receipt.Applied() {
			cfg := a.configSnapshot()
			if !cfg.NoSessionPersistence {
				if err := cfg.SaveMemorySettings(); err != nil {
					a.emitStatus("memory setting applied for this session, failed to save config: %v", err)
				}
			}
		}
		return receipt
	}
	mode := operationExclusive
	if p.Action == "extract-auto" || p.Action == "consolidate-auto" {
		a.mu.Lock()
		idle := !a.turn.busy && !a.lifecycle.settling
		a.mu.Unlock()
		if !idle {
			return a.rejectedReceipt(cmd, protocol.ErrorBusy, "automatic memory maintenance waits for an idle session")
		}
		mode = operationConcurrent
	}
	return a.scheduleOperation(cmd, "memory", func(ctx context.Context) (string, error) {
		return a.memoryService().ExecuteOperation(ctx, cmd)
	}, mode)
}

func (a *Agent) extractMemoryHistory(ctx context.Context, cfg config.Config, sourceID string) (string, error) {
	return a.memoryService().ExtractHistory(ctx, cfg, sourceID)
}

func (a *Agent) extractMemoryHistoryMode(ctx context.Context, cfg config.Config, sourceID string, auto bool) (string, error) {
	return a.memoryService().ExtractHistoryMode(ctx, cfg, sourceID, auto)
}

func (a *Agent) consolidateMemory(ctx context.Context, cfg config.Config, dryRun bool) (string, error) {
	return a.memoryService().Consolidate(ctx, cfg, dryRun)
}

func (a *Agent) startMemoryHistoryWorker() {
	a.memoryService().StartWorker()
}

// Called with a.mu held whenever settings are installed.
func (a *Agent) cancelDisabledMemoryHistoryLocked() {
	if a.services.memory == nil {
		return
	}
	a.services.memory.CancelIfDisabled(*a.services.cfg)
}


