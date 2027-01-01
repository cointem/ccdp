package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"ccdp/internal/codemode"
	"ccdp/internal/config"
	"ccdp/internal/execution"
	processExecution "ccdp/internal/execution"
	"ccdp/internal/fsops"
	"ccdp/internal/hooks"
	"ccdp/internal/jsonvalue"
	"ccdp/internal/llm"
	"ccdp/internal/mcp"
	"ccdp/internal/messages"
	"ccdp/internal/permissions"
	"ccdp/internal/protocol"
	"ccdp/internal/sandbox"
	"ccdp/internal/session"
	"ccdp/internal/skills"
	"ccdp/internal/tooling"
	"ccdp/internal/tools"
	"ccdp/internal/workspace"
)

// hardAdmitTool resolves the frozen tool implementation and applies the
// non-overridable admission gates: child/guardian hard policy, explicit hard denies, strict-sandbox network blocks, and
// config-level custom-tool permissions. These must run before any hook,
// permission override, or Tool.Run; a name a custom/plugin scope can shadow is
// never used to classify capability. configuredAllow reports the custom "allow" setting; it does not bypass hooks.
func (a *Agent) hardAdmitTool(tc messages.ToolCall, journal toolJournalContext) (tool tools.Tool, output string, configuredAllow, denied bool) {
	tool, ok := journal.toolLease.Get(tc.Name)
	if denied, reason := ChildToolGate(a, tc, tool); denied {
		a.emit(toolEvent(tc, "denied", reason))
		return nil, fmt.Sprintf("permission denied: %s", reason), false, true
	}
	if !ok {
		a.emit(toolEvent(tc, "error", "unknown tool "+tc.Name))
		return nil, fmt.Sprintf("Error: unknown tool %q", tc.Name), false, true
	}
	if purpose, _, _, child := ChildRuntime(a); child && (purpose == childPurposeGuardian || a.children.childState.readOnlyWorkspace) && (!readOnlyImplementation(tool) || (purpose == childPurposeGuardian && toolKind(tool) != permissions.KindRead)) && !(isTaskChild(purpose) && childMessageTool(tool)) {
		reason := fmt.Sprintf("guardian hard deny: tool %q is not the built-in read-only implementation", tc.Name)
		a.emit(toolEvent(tc, "denied", reason))
		return nil, fmt.Sprintf("permission denied: %s", reason), false, true
	}
	// Explicit hard denials are checked before any custom permission, Go-hook,
	// or shell-hook allow path. Hooks can add an approval requirement, but they
	// must never turn an always-deny/dangerous invocation into an execution.
	if denied, reason := a.services.perms.HardDeny(tc.Name, tc.Arguments); denied {
		a.emit(toolEvent(tc, "denied", reason))
		return nil, fmt.Sprintf("permission denied: %s", reason), false, true
	}

	// Custom tools may carry a config-level permission override that bypasses
	// the normal approval gate ("allow" runs it, "deny" refuses it).
	a.mu.Lock()
	perm, isCustom := a.discovery.customPerms[tc.Name]
	a.mu.Unlock()
	if isCustom {
		switch perm {
		case "allow":
			return tool, "", true, false
		case "deny":
			a.emit(toolEvent(tc, "denied", "denied by tool config"))
			return nil, fmt.Sprintf("permission denied: %s is configured with permission \"deny\"", tc.Name), false, true
		}
	}
	return tool, "", false, false
}

func (a *Agent) runToolWithJournalPolicy(tc messages.ToolCall, tool tools.Tool, journal toolJournalContext, execution *toolJournalExecution, invocationPolicy *sandbox.Sandbox) tooling.Result {
	a.mu.Lock()
	cfg := cloneConfig(a.services.cfg)
	turnCtx := a.turn.turnCtx
	sb := invocationPolicy
	if sb == nil {
		sb = a.services.sandbox
	}
	if sb != nil {
		sb = sb.Snapshot()
	}
	resources := a.services.resources
	skills := a.services.skills
	a.mu.Unlock()
	if journal.config != nil {
		cfg = cloneConfig(journal.config)
	}
	if journal.context != nil {
		turnCtx = journal.context
	}
	if turnCtx == nil {
		turnCtx = a.lifecycle.rootCtx
	}
	if err := a.toolExecutionError(); err != nil {
		return tooling.Result{Output: err.Error(), IsError: true}
	}
	if err := a.admitToolStart(tc, tool, execution); err != nil {
		return tooling.Result{Output: err.Error(), IsError: true}
	}
	var codeResult *protocol.CodeResult
	var observeRead func(string)
	finishToolOutput := func(raw string, failed bool) tooling.Result {
		if codeResult != nil {
			encoded, err := json.Marshal(codeResult)
			if err != nil {
				return tooling.Result{Output: "encode code result: " + err.Error(), IsError: true}
			}
			raw = string(encoded)
		}
		preview := raw
		if !journal.program && codeResult == nil && execution.result.Process == nil {
			preview = a.toolOutputPreview(raw, cfg.MaxResultSizeBytes)
			execution.displayTruncated = preview != raw
		}
		execution.displayTruncated = execution.displayTruncated || execution.result.FullText != ""
		if err := execution.finish(a, tc, raw, failed); err != nil {
			return tooling.Result{Output: "session persistence failed: " + err.Error(), IsError: true}
		}
		if execution.displayTruncated {
			if execution.result.FullText != "" {
				// Preserve the tool's preview cap while using the shared output ID.
				raw += fmt.Sprintf("\n[incomplete; continue with ReadOutput output_id=%q offset=%d]", execution.outputID, len(raw))
			}
			preview = a.toolOutputPreview(raw, cfg.MaxResultSizeBytes, execution.outputID)
		}
		result := tooling.Result{ObserveOutput: observeRead, Process: execution.result.Process, CompletionIDs: execution.result.CompletionIDs, Output: preview, IsError: failed, Code: codeResult,
			Data: execution.result.Data, DataTruncated: execution.result.DataTruncated,
			DisplayTruncated: execution.displayTruncated, DataError: execution.result.DataError, OutputID: execution.outputID}
		if journal.program {
			if result.DataError != "" {
				// The original bytes remain in the journal, but invalid data is
				// not exposed as a usable JavaScript value.
				result.Data = nil
			}
			wire := codemode.Result{Failure: execution.failure, CallID: tc.ID, Status: execution.status, Text: raw,
				Data: result.Data, Truncated: result.DataTruncated, DataError: result.DataError, OutputID: result.OutputID}
			encoded, encodeErr := json.Marshal(wire)
			if encodeErr != nil || len(encoded) > codemode.MaxResult {
				result.Output = "Tool execution completed; result exceeds the 512 KiB program limit. Read the saved output in smaller pages; do not repeat the operation."
				result.Data = nil
				result.DataTruncated = true
				result.DisplayTruncated = true
				result.DataError = "program result exceeds 512 KiB"
			}
		}
		if result.DataError != "" && !journal.program {
			result.Output = "Tool execution completed, but its structured data is invalid: " + result.DataError + "\n" + result.Output
		}
		if journal.program && !failed && result.ObserveOutput != nil {
			result.ObserveOutput(result.Output)
			result.ObserveOutput = nil
		}
		return result
	}
	started := toolEvent(tc, "running", "")
	started.Kind = protocol.EventToolStarted
	a.emit(started)
	a.emit(toolEvent(tc, "running", ""))
	a.emitStatus("%s running…", tc.Name)
	start := time.Now()
	tctx := a.buildToolContext(tc, turnCtx, cfg, sb, resources, skills)
	if mcp.IsExaSearch(tool) {
		tctx.Context = mcp.BindExaCredential(tctx.Context, tool, cfg.ExaCredential())
	}
	tctx.ObserveRead = func(path string, version fsops.Version) {
		observeRead = func(delivered string) {
			// At least the first content rune (or the empty-file marker) must
			// survive projection. A footer or a line number alone is not a read.
			text := execution.result.Text
			required := text
			if tab := strings.IndexByte(text, '\t'); tab >= 0 {
				_, size := utf8.DecodeRuneInString(text[tab+1:])
				required = text[:tab+1+size]
			}
			if resources != nil && required != "" && strings.HasPrefix(delivered, required) {
				resources.Files.MarkVersion(path, version)
			}
		}
	}
	a.bindProcessEvents(tctx, tc, journal)
	a.bindProjectMemoryInvocation(tctx, cfg, journal.turnID)
	if journal.program {
		tctx.OutputLimit = codemode.MaxResult
	}
	tctx.RunCode = func(code string, timeout time.Duration) (protocol.CodeResult, error) {
		return a.runCode(turnCtx, tc, journal, code, timeout)
	}
	if err := a.toolExecutionError(); err != nil {
		execution.setStatus("cancelled")
		return finishToolOutput(err.Error(), true)
	}
	var out string
	var err error
	if turnCtx != nil {
		err = turnCtx.Err()
	}
	if err == nil {
		if journal.program {
			var unknown bool
			execution.result, err, unknown = executeProgramTool(tool, tctx)
			if unknown {
				execution.setStatus("unknown")
				return finishToolOutput(err.Error(), true)
			}
		} else if cached, ok := a.reuseRead(journal, tctx); ok {
			execution.result = cached
		} else {
			execution.result, err = tool.Execute(tctx, tctx.Args)
		}
		out = execution.result.Text
		execution.failure = execution.result.Failure
		codeResult = execution.result.Code
		if codeResult != nil {
			for _, p := range codeResult.Completed {
				execution.result.CompletionIDs = append(execution.result.CompletionIDs, p.ID)
			}
		}
		if err == nil {
			if dataErr := journal.toolLease.ValidateOutput(tc.Name, execution.result.Data); dataErr != nil && execution.result.DataError == "" {
				execution.result.DataError = dataErr.Error()
			}
			if journal.program && execution.result.DataError == "" {
				if dataErr := codemode.ValidateData(execution.result.Data); dataErr != nil {
					execution.result.DataError = dataErr.Error()
				}
			}
		}
	}
	elapsed := time.Since(start).Round(time.Millisecond)
	status := "ok"
	if err != nil {
		var unknown *processExecution.OutcomeUnknownError
		if errors.As(err, &unknown) || execution.failure != nil && execution.failure.SideEffect == "unknown" {
			execution.setStatus("unknown")
		} else if errors.Is(err, processExecution.ErrEnvironmentUnavailable) {
			execution.failure = &protocol.ToolFailure{Code: "environment_unavailable", DecisionSource: "environment", ExecutionStarted: "no", RetryClass: "after_environment_change"}
		} else if turnCtx != nil && turnCtx.Err() != nil {
			execution.setStatus("cancelled")
		}
		status = err.Error()
	}
	a.logv("tool %s %s in %s", tc.Name, status, elapsed)

	if err != nil {
		raw := fmt.Sprintf("%s failed after %s: %v", tc.Name, elapsed, err)
		if strings.TrimSpace(out) != "" {
			raw += "\n" + out
		}
		result := finishToolOutput(raw, true)
		a.emit(toolEvent(tc, "error", result.Output))
		// PostToolUseFailure hooks observe the failure (non-blocking).
		a.runHookWithJournal(turnCtx, hooks.EventPostToolUseFailure, func(hctx context.Context) hooks.Output {
			return a.services.hooks.PostToolUseFailure(hctx, tc.Name, tc.Arguments, err.Error())
		})
		return result
	}

	// PostToolUse shell hooks can append context to the result.
	if ho := a.runHookWithJournal(turnCtx, hooks.EventPostToolUse, func(hctx context.Context) hooks.Output {
		return a.services.hooks.PostToolUse(hctx, tc.Name, tc.Arguments, out)
	}); ho.AdditionalContext != "" || ho.SystemMessage != "" {
		if ho.SystemMessage != "" {
			a.emitStatus("%s", ho.SystemMessage)
		}
		if ho.AdditionalContext != "" {
			if codeResult != nil {
				codeResult.Note = strings.TrimSpace(codeResult.Note + "\n" + ho.AdditionalContext)
			} else {
				out += "\n" + ho.AdditionalContext
			}
		}
	}
	result := finishToolOutput(out, false)
	if result.IsError {
		a.emit(toolEvent(tc, "error", result.Output))
		return result
	}

	a.emit(toolEvent(tc, "success", result.Output))
	return result
}

// buildToolContext assembles the *tools.Context handed to an approved tool,
// wiring Bash timeout, sub-agent/skills callbacks, session identity, and the
// streaming output sink. The registry/MCP leases are already frozen at the step
// boundary, so this context cannot observe a mid-stream plugin update.
func (a *Agent) buildToolContext(tc messages.ToolCall, turnCtx context.Context, cfg config.Config, sb *sandbox.Sandbox, resources *tools.Resources, skills *skills.Store) *tools.Context {
	sb = sb.Snapshot()
	var tctx *tools.Context
	if resources != nil {
		tctx = resources.Context(turnCtx, cfg.Workspace, sb)
	} else {
		// This branch is only for old hand-built Agent values in package tests.
		// New sessions always own a Resources container.
		tctx = &tools.Context{Context: turnCtx, WorkingDir: cfg.Workspace, SessionDir: cfg.SessionDir, Sandbox: sb}
	}
	tctx.Args = make(map[string]any, len(tc.Arguments))
	for name, value := range tc.Arguments {
		if name == "requested_capabilities" {
			continue
		}
		tctx.Args[name] = value
	}
	tctx.Timeout = cfg.BashTimeout()
	tctx.SteerWake = a.steerWake
	tctx.ReplaceTodos = a.replaceTodos
	tctx.ReadOutput = a.readOutput
	if cfg.MaxResultSizeBytes > 0 {
		tctx.OutputLimit = cfg.MaxResultSizeBytes
	}
	if a.children.childState == nil {
		tctx.Sessions = a.Sessions()
	}
	// Provider call IDs are response-local and may repeat on a later step.
	a.mu.Lock()
	turn, step := a.sequences.turnSeq, a.sequences.stepSeq
	goalID := a.goal.stepID
	a.mu.Unlock()
	tctx.Goals = goalToolControl{agent: a, goalID: goalID}
	tctx.AgentCommandID = protocol.CommandID(messages.StableID("agent-tool", struct {
		Session, Call string
		Turn, Step    uint64
	}{a.conversation.sessionID, tc.ID, turn, step}))
	tctx.SendAgentMessage = func(target, text string) error { return a.sendAgentMessage(turnCtx, tctx.AgentCommandID, target, text) }
	tctx.WaitAgentEvent = a.waitAgentEvent
	if a.services.supervisor != nil {
		tctx.ReadAgent = a.services.supervisor.ReadAgent
	}
	tctx.SpawnAgent = func(task tools.SpawnAgentRequest) (protocol.AgentReceipt, error) {
		return a.spawnAgent(task, tc.ID)
	}
	tctx.NavigateSemantic = func(op, path string, line, character int) (string, error) {
		return a.semanticNavigate(turnCtx, cfg, sb, op, path, line, character)
	}
	tctx.Skills = skills
	if a.persistenceHandle() != nil {
		tctx.BeforeWrite = a.beforeCodingWrite
	}
	if resources != nil {
		tctx.Owner = resources.Owner()
	}
	return tctx
}

// All execution paths share this gate, including direct calls and approvals.
func (a *Agent) toolExecutionError() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.services.persistenceErr != nil {
		return fmt.Errorf("session persistence failed: %w", a.services.persistenceErr)
	}
	if a.lifecycle.closing || a.lifecycle.closed || a.turn.interruptFlag {
		return context.Canceled
	}
	ctx := a.turn.turnCtx
	if ctx == nil {
		ctx = a.lifecycle.rootCtx
	}
	if ctx != nil {
		return ctx.Err()
	}
	return nil
}

// Approval and guardian work may have waited while settings changed. Recheck
// the current non-overridable gates against the already selected implementation
// at the common start boundary, including callers that bypass the UI pipeline.
func (a *Agent) admitToolStartOwned(tc messages.ToolCall, tool tools.Tool, execution *toolJournalExecution) error {
	a.settingsCommitMu.RLock()
	defer a.settingsCommitMu.RUnlock()
	if err := a.toolExecutionError(); err != nil {
		return err
	}
	a.mu.Lock()
	revoking := a.capabilities.capabilityRevoking
	a.mu.Unlock()
	if revoking && !controlTool(tool, tc.Arguments) {
		return fmt.Errorf("execution environment is quarantined; invocation was not started")
	}
	if denied, reason := a.services.perms.HardDeny(tc.Name, tc.Arguments); denied {
		return fmt.Errorf("permission denied: %s", reason)
	}
	if a.discovery.customPerms[tc.Name] == "deny" {
		return fmt.Errorf("permission denied: %s is denied by tool config", tc.Name)
	}
	if ctx := execution.ctx.context; ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return execution.start(a, tc)
}

// executeToolResultWithJournal runs one call through admission, hooks and
// execution, recording its outcome before returning the structured result.
func (a *Agent) executeToolResultWithJournal(tc messages.ToolCall, journal toolJournalContext) (result tooling.Result) {
	a.emitToolPhase(tc, protocol.ExecutionQueued)
	execution := &toolJournalExecution{ctx: journal}
	defer func() {
		result.Failure = execution.failure
		ev := toolEvent(tc, result.Status, "")
		ev.Kind, ev.Tool.Phase, ev.Tool.Failure = protocol.EventToolPhase, protocol.ExecutionCompleted, execution.failure
		a.emit(ev)
	}()
	defer func() {
		if recovered := recover(); recovered != nil {
			result = tooling.Result{Output: fmt.Sprintf("tool execution panicked; outcome unknown: %v", recovered), IsError: true}
			if !execution.finished {
				execution.setStatus("unknown")
			}
		}
		if execution.finished {
			result.Status = execution.status
			result.OutputID = execution.outputID
			return
		}
		// A rejected call never crossed the durable start boundary. Its
		// status follows the control path rather than the output text.
		if execution.status == "" && !execution.started {
			if a.interrupted() {
				execution.setStatus("cancelled")
			} else {
				execution.setStatus("denied")
			}
		}
		if err := execution.finish(a, tc, result.Output, result.IsError); err != nil {
			execution.setStatus("error")
			result = tooling.Result{Output: "session persistence failed: " + err.Error(), IsError: true}
		}
		result.Status = execution.status
		result.OutputID = execution.outputID
		if !journal.program && result.Code == nil {
			preview := a.toolOutputPreview(result.Output, 0, execution.outputID)
			result.DisplayTruncated = result.DisplayTruncated || preview != result.Output
			result.Output = preview
		}
	}()
	return (tooling.Executor{}).Run(&toolAuthority{agent: a, call: tc, journal: journal, execution: execution})
}

// dispatchToolsForContext settles a batch and projects its model output in
// call order, independently of the order in which concurrent reads finish.
func (a *Agent) dispatchToolsForContext(calls []messages.ToolCall, jc toolJournalContext) ([]tooling.Result, error) {
	n := jc.maxParallel
	if n == 0 {
		a.mu.Lock()
		n = a.services.cfg.MaxParallelTools
		a.mu.Unlock()
	}
	if n < 1 {
		n = 1
	}
	calls = messages.Clone([]messages.Message{{ToolCalls: calls}})[0].ToolCalls
	invocations := make([]tooling.Invocation, len(calls))
	for i, call := range calls {
		invocations[i] = toolInvocation{agent: a, call: call, journal: withToolCallIndex(jc, i)}
	}
	results := (tooling.Executor{MaxParallel: n}).Execute(invocations)

	_, err := a.projectToolResults(jc, calls, results)
	return results, err
}

func withToolCallIndex(jc toolJournalContext, index int) toolJournalContext {
	jc.callIndex = index
	return jc
}

// toolInvocation bridges runtime admission and journal settlement into the
// scheduler. It retains the frozen call index even when reads finish out of order.
type toolInvocation struct {
	agent   *Agent
	call    messages.ToolCall
	journal toolJournalContext
}

func (c toolInvocation) ReadOnly() bool { return c.agent.toolCallIsReadOnly(c.journal, c.call) }

func (c toolInvocation) Execute() tooling.Result {
	if i := c.journal.callIndex; i < len(c.journal.reads) {
		defer func(done <-chan struct{}) { <-done }(c.journal.reads[i].done)
	}
	a := c.agent
	if a.interrupted() {
		output := "interrupted before execution"
		if err := a.finishUnexecutedToolWithStatus(c.journal, c.call, output, true, "cancelled"); err != nil {
			output = "session persistence failed: " + err.Error()
		}
		return tooling.Result{Output: output, IsError: true, Status: "cancelled"}
	}
	return a.executeToolResultWithJournal(c.call, c.journal)
}

// Each tool worker owns this adapter's invocation-local policy and approval
// version. It accesses session state through the existing admission methods.
type toolAuthority struct {
	agent          *Agent
	call           messages.ToolCall
	journal        toolJournalContext
	execution      *toolJournalExecution
	tool           tools.Tool
	policy         *sandbox.Sandbox
	version        capabilityPolicyVersion
	capabilities   []protocol.CapabilityRequest
	hookAsk        bool
	decisionSource string
}

func (c *toolAuthority) Admit() (tooling.Admission, *tooling.Result) {
	a, tc := c.agent, c.call
	a.emitToolPhase(tc, protocol.ExecutionPreparing)
	if c.journal.context != nil && c.journal.context.Err() != nil {
		c.execution.setStatus("cancelled")
		return tooling.Admission{}, &tooling.Result{Output: c.journal.context.Err().Error(), IsError: true, Status: "cancelled"}
	}
	args, err := c.journal.toolLease.PrepareArguments(tc.Name, tc.Arguments)
	if err != nil {
		c.execution.setStatus("error")
		return tooling.Admission{}, &tooling.Result{Output: "invalid tool arguments/schema: " + err.Error(), IsError: true, Status: "error"}
	}
	tc.Arguments = args
	c.call = tc
	tool, out, allow, denied := a.hardAdmitTool(tc, c.journal)
	fail := func(out string) (tooling.Admission, *tooling.Result) {
		return tooling.Admission{}, &tooling.Result{Output: out, IsError: true}
	}
	if denied {
		return fail(out)
	}
	c.tool = tool
	if _, observing := tool.(*tools.GetGoalTool); !observing && !a.goalWorkAllowed() {
		c.execution.setStatus("cancelled")
		a.emit(toolEvent(tc, "cancelled", "goal is stopped"))
		return fail("goal is stopped; no new tool work was executed")
	}
	c.policy, c.capabilities, c.version, err = a.toolCapabilityPolicy(tc, tool)
	if err != nil {
		a.emit(toolEvent(tc, "denied", err.Error()))
		if execution.CheckEnvironment(a.currentSandbox()) != nil {
			c.execution.failure = &protocol.ToolFailure{Code: "environment_unavailable", DecisionSource: "environment", ExecutionStarted: "no", RetryClass: "after_environment_change"}
		}
		return fail("permission denied: " + err.Error())
	}
	return tooling.Admission{ConfiguredAllow: allow, NeedsCapabilities: len(c.capabilities) > 0}, nil
}
func (c *toolAuthority) ShellPreHook() hooks.Output {
	ctx := c.journal.context
	if ctx == nil {
		ctx = c.agent.turn.turnCtx
	}
	out := c.agent.runHookWithJournal(ctx, hooks.EventPreToolUse, func(ctx context.Context) hooks.Output {
		return c.agent.services.hooks.PreToolUse(ctx, c.call.Name, c.call.Arguments)
	})
	if out.SystemMessage != "" {
		c.agent.emitStatus("%s", out.SystemMessage)
	}
	c.hookAsk = c.hookAsk || out.Decision == hooks.DecisionAsk
	if out.Decision == hooks.DecisionDeny || out.Decision == hooks.DecisionBlock {
		c.decisionSource = "hook"
	}
	return out
}
func (c *toolAuthority) CheckPermission() (permissions.Decision, string) {
	return c.agent.services.perms.Check(c.call.Name, c.call.Arguments, invocationKind(c.tool, c.call.Arguments))
}
func (c *toolAuthority) Approve(reason string, resourcesOnly bool) bool {
	c.agent.emitToolPhase(c.call, protocol.ExecutionWaitingAccess)
	key := c.agent.resourceDecisionKey(c.call, c.capabilities, resourcesOnly)
	c.agent.mu.Lock()
	previous, cached := c.agent.decisions.resourceDecisions[key]
	c.agent.mu.Unlock()
	if cached && !previous.approve {
		c.accessDenied(key, "cached_decision")
		return false
	}
	cfg := c.agent.configSnapshot()
	if cfg.PermissionMode == string(permissions.ModeAuto) && cfg.GuardianEnabled() && !c.hookAsk && !cached {
		review := c.call
		review.Arguments = jsonvalue.Clone(c.call.Arguments)
		if review.Arguments == nil {
			review.Arguments = map[string]any{}
		}
		review.Arguments["missing_access"] = c.capabilities
		err := c.agent.guardianCheck(c.journal.context, review)
		if err == nil {
			// The reviewer can grant only this already-validated invocation.
			// Session authority always requires an explicit user decision.
			if !c.agent.capabilityApprovalCurrent(c.version) {
				return false
			}
			policy := c.policy.Snapshot()
			for _, request := range c.capabilities {
				if applyCapability(policy, request) != nil {
					return false
				}
			}
			policy.SingleUse = true
			fact := toolApprovalRequest(c.agent, c.call, "exception reviewer approved this invocation", c.capabilities)
			if c.agent.persistApprovalRequested(fact) != nil {
				return false
			}
			if c.agent.persistApprovalResolved(session.ApprovalResolution{ApprovalID: fact.ApprovalID, Decision: "allow", ResolvedBy: "reviewer", Reason: "exception review", Capabilities: c.capabilities, CapabilityScope: protocol.CapabilityScopeOnce}) != nil {
				return false
			}
			c.policy = policy
			return true
		}
		if !errors.Is(err, errGuardianUnavailable) {
			c.accessDenied(key, "reviewer")
			c.agent.emitStatus("exception review denied: %v", err)
			if key != "" && (c.journal.context == nil || c.journal.context.Err() == nil) {
				c.agent.mu.Lock()
				c.agent.cacheResourceDecisionLocked(key, approvalAnswer{})
				c.agent.mu.Unlock()
			}
			return false
		}
		reason += "; " + err.Error()
	}
	var approved, remember bool
	c.policy, c.version, approved, remember = c.agent.approveToolWithCapabilities(c.call, reason, resourcesOnly, c.policy, c.version, c.capabilities, c.journal.context)
	if !approved {
		c.accessDenied(key, "access_coordinator")
	}
	if remember {
		key := permissions.SessionKey(c.call.Name, c.call.Arguments)
		if approved {
			c.agent.services.perms.RememberAllow(key)
		} else {
			c.agent.services.perms.RememberDeny(key)
		}
	}
	return approved
}
func (c *toolAuthority) CheckReady() error {
	if c.journal.context != nil && c.journal.context.Err() != nil {
		return c.journal.context.Err()
	}
	a := c.agent
	if err := a.toolExecutionError(); err != nil {
		return err
	}
	if controlTool(c.tool, c.call.Arguments) {
		return nil
	}
	if a.capabilityApprovalCurrent(c.version) {
		return nil
	}
	a.mu.Lock()
	revoking := a.capabilities.capabilityRevoking
	a.mu.Unlock()
	if revoking {
		return errors.New("permission denied: sandbox capability revocation is pending; inspect /sandbox; this call was not run")
	}
	// No side effect has started. Refresh the original invocation internally,
	// including any newly required access, instead of spending a model turn.
	policy, missing, version, err := a.toolCapabilityPolicy(c.call, c.tool)
	if err != nil {
		return err
	}
	c.policy, c.capabilities, c.version = policy, missing, version
	decision, reason := c.CheckPermission()
	if decision == permissions.DecisionDeny {
		return errors.New(reason)
	}
	if decision == permissions.DecisionAsk || len(missing) != 0 {
		if !c.Approve(reason, decision != permissions.DecisionAsk) {
			return errors.New("access denied while refreshing the pending invocation")
		}
	}
	if !a.capabilityApprovalCurrent(c.version) {
		return errors.New("execution environment is changing; invocation was not started")
	}
	return nil
}
func (c *toolAuthority) Invoke() tooling.Result {
	c.agent.emitToolPhase(c.call, protocol.ExecutionAdmitted)
	c.agent.emitToolPhase(c.call, protocol.ExecutionDispatching)
	return c.agent.runToolWithJournalPolicy(c.call, c.tool, c.journal, c.execution, c.policy)
}
func (c *toolAuthority) Rejected(status, reason string) {
	if c.execution.failure == nil {
		source := c.decisionSource
		if source == "" {
			source = "policy"
		}
		c.execution.failure = &protocol.ToolFailure{Code: "policy_denied", DecisionSource: source, ExecutionStarted: "no", RetryClass: "after_policy_change"}
	}
	c.execution.setStatus(status)
	c.agent.emit(toolEvent(c.call, status, reason))
}

func (c *toolAuthority) accessDenied(key, source string) {
	c.execution.failure = &protocol.ToolFailure{Code: "access_denied", DecisionSource: source, ExecutionStarted: "no", RetryClass: "after_access_change", Resources: append([]protocol.CapabilityRequest(nil), c.capabilities...), DecisionKey: key}
}

var _ tooling.Authority = (*toolAuthority)(nil)

// toolKind is the sole built-in implementation classification. Names remain
// labels for user rules; a plugin shadowing Read never inherits its capability.
func toolKind(tool tools.Tool) permissions.ToolKind {
	if mcp.IsExaSearch(tool) {
		return permissions.KindNetwork
	}
	switch tool.(type) {
	case *tools.RunCodeTool:
		return permissions.KindOrchestration
	case *tools.ReadTool, *tools.GlobTool, *tools.RgTool, *tools.LSTool,
		*tools.ReadSkillTool, *tools.CodeNavigateTool, *toolSearchTool, *tools.ReadOutputTool, *readMemoryTool:
		return permissions.KindRead
	case *tools.TodoWriteTool, *tools.CreateGoalTool, *tools.GetGoalTool, *tools.UpdateGoalTool,
		*askUserQuestionTool:
		return permissions.KindState
	case *tools.WriteTool, *tools.EditTool, *updateMemoryTool:
		return permissions.KindWrite
	case *tools.BashTool:
		return permissions.KindShell
	case *tools.ProcessTool:
		return permissions.KindProcess
	case *tools.AgentTool:
		return permissions.KindDelegate
	case *tools.WebFetchTool:
		return permissions.KindNetwork
	default:
		return permissions.KindUnknown
	}
}

func readOnlyImplementation(tool tools.Tool) bool {
	kind := toolKind(tool)
	return kind == permissions.KindRead || kind == permissions.KindNetwork
}

// Process observations and cleanup do not grant authority to a new command.
// The concrete implementation and its owner-scoped handle still gate access.
func invocationKind(tool tools.Tool, args map[string]any) permissions.ToolKind {
	if _, ok := tool.(*tools.ProcessTool); ok {
		switch tools.StringArg(args, "action", "") {
		case "read", "wait":
			return permissions.KindProcessRead
		case "stop":
			return permissions.KindProcessStop
		}
	}
	return toolKind(tool)
}

// These operate on runtime-owned state or already-owned process handles.
// They remain available when project execution has been quarantined.
func controlTool(tool tools.Tool, args map[string]any) bool {
	switch tool.(type) {
	case *tools.ReadOutputTool, *toolSearchTool:
		return true
	}
	kind := invocationKind(tool, args)
	return kind == permissions.KindState || kind == permissions.KindProcessRead || kind == permissions.KindProcessStop
}

// recordStepTools runs on the owner, after the executable lease is frozen. The
// durable delta and the advertised definitions therefore describe that lease.
func (a *Agent) recordStepTools(step *stepRuntime) error {
	definitions := step.tools
	current := make([]messages.ToolDefinition, 0, len(definitions))
	for _, tool := range definitions {
		current = append(current, messages.ToolDefinition{Name: tool.Function.Name, Description: tool.Function.Description, Parameters: tool.Function.Parameters})
	}
	previous, known := messages.CurrentTools(step.history)
	if child := a.children.childState; known && child != nil && child.allowed != nil {
		known = catalogWithinScope(step.history, child.allowed)
	}
	update := messages.DiffTools(previous, current, known)
	if update == nil {
		return nil
	}
	message := messages.Message{Role: messages.RoleSystem, InternalSource: "tool_catalog", ToolUpdate: update}
	if err := a.appendHistoryLockedForStep(fmt.Sprintf("step-%d", step.step), message); err != nil {
		return err
	}
	a.mu.Lock()
	step.history = messages.Clone(a.historyLocked())
	a.mu.Unlock()
	return nil
}

// Older desktop clients could reopen a delegated session as a root and record
// its wider catalog. A removal alone would still replay those declarations on
// incremental transports. Start a new baseline when the current one crosses
// the child's tool boundary, including tools later removed from that baseline.
func catalogWithinScope(history []messages.Message, allowed map[string]bool) bool {
	for i := len(history) - 1; i >= 0; i-- {
		m := history[i]
		if m.Role != messages.RoleSystem || m.ToolUpdate == nil {
			continue
		}
		for _, def := range m.ToolUpdate.Added {
			if !allowed[def.Name] {
				return false
			}
		}
		if m.ToolUpdate.Initial {
			break
		}
	}
	return true
}

func (a *Agent) runCode(ctx context.Context, parent messages.ToolCall, jc toolJournalContext, code string, timeout time.Duration) (protocol.CodeResult, error) {
	if jc.program {
		return protocol.CodeResult{}, fmt.Errorf("RunCode cannot be called recursively")
	}
	ctx = execution.WithController(ctx, a.configSnapshot().ExecutorID)
	cellCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	bindings := map[string]codemode.Binding{}
	var denialMu sync.Mutex
	var denialKey string
	mixedResults := false
	for _, name := range jc.allowedTools {
		t, ok := jc.toolLease.Get(name)
		definition, defined := jc.toolLease.Definition(name)
		if !ok || !defined || !definition.ProgramCallable {
			continue
		}
		if denied, _ := childToolEligibility(a, name, t); denied {
			continue
		}
		processTool := false
		switch t.(type) {
		case *tools.BashTool, *tools.ProcessTool:
			processTool = true
		}
		bindings[name] = codemode.Binding{Concurrent: func(args map[string]any) bool {
			return invocationKind(t, args).Concurrent()
		}, Process: processTool, Run: func(childCtx context.Context, index int, args map[string]any) codemode.Result {
			if a.codeSteerPending() {
				cancel()
			}
			id := messages.StableID("code-child", struct {
				Session, Turn, Step, Parent string
				Index                       int
			}{a.conversation.sessionID, jc.turnID, jc.stepID, parent.ID, index})
			call := messages.ToolCall{ID: id, Name: name, Arguments: args, ParentCallID: parent.ID, ChildIndex: index}
			child := jc
			child.program = true
			child.parentCallID = parent.ID
			child.childIndex = index
			child.context = childCtx
			result := a.executeToolResultWithJournal(call, child)
			denialMu.Lock()
			if result.Failure == nil || result.Failure.DecisionKey == "" {
				mixedResults = true
			} else if denialKey != "" && denialKey != result.Failure.DecisionKey {
				mixedResults = true
			} else {
				denialKey = result.Failure.DecisionKey
			}
			denialMu.Unlock()
			if a.persistenceFailure() != nil || a.codeSteerPending() || result.Status == "resource_limit" || result.Status == "unknown" {
				cancel()
			}
			return codemode.Result{Failure: result.Failure, Process: result.Process, CompletionIDs: result.CompletionIDs, CallID: id, Status: result.Status, Text: result.Output, Data: result.Data, Truncated: result.DataTruncated, DataError: result.DataError, OutputID: result.OutputID}
		}}
	}
	result, err := codemode.Run(cellCtx, codemode.Options{Code: code, Timeout: timeout, MaxParallel: jc.maxParallel, Bindings: bindings})
	denialMu.Lock()
	if !mixedResults && result.Calls > 0 && result.Calls == result.Denied {
		result.DenialKey = denialKey
	}
	denialMu.Unlock()
	return result, err
}

func (a *Agent) codeSteerPending() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.hasPendingSteerLocked()
}

// Only the owner of this wait publishes execution facts. A tool that ignores
// cancellation may return later, but cannot publish a second result or run
// post-execution hooks after this invocation has settled as unknown.
func executeProgramTool(tool tools.Tool, ctx *tools.Context) (tools.Result, error, bool) {
	type outcome struct {
		result  tools.Result
		err     error
		unknown bool
	}
	done := make(chan outcome, 1)
	go func() {
		var out outcome
		defer func() {
			if p := recover(); p != nil {
				out.err = fmt.Errorf("tool panicked; outcome unknown: %v", p)
				out.unknown = true
			}
			done <- out
		}()
		out.result, out.err = tool.Execute(ctx, ctx.Args)
	}()
	select {
	case out := <-done:
		return out.result, out.err, out.unknown
	case <-ctx.Done():
	}
	timer := time.NewTimer(codemode.CancelGrace)
	defer timer.Stop()
	select {
	case out := <-done:
		return out.result, out.err, out.unknown
	case <-timer.C:
		return tools.Result{}, fmt.Errorf("tool did not stop after cancellation; outcome unknown; do not repeat the operation"), true
	}
}

// Only the leading local reads up to MaxParallelTools can start early. Each
// retains its slot until the ordinary scheduler joins it at the same index.
type earlyReads struct {
	cancel context.CancelFunc
	items  []*earlyRead
}

type earlyRead struct {
	call    llm.ToolCall
	done    chan struct{}
	policy  capabilityPolicyVersion
	path    string
	version fsops.Version
	result  tools.Result
	ok      bool
}

func (r *earlyReads) discard() {
	if r.cancel != nil {
		r.cancel()
		for _, item := range r.items {
			<-item.done
		}
		*r = earlyReads{}
	}
}

func (r *earlyReads) observe(parent context.Context, a *Agent, step stepRuntime) func(llm.ToolCall) {
	r.discard()
	ctx, cancel := context.WithCancel(parent)
	r.cancel = cancel
	remaining := step.cfg.MaxParallelTools
	return func(call llm.ToolCall) {
		if remaining <= 0 || ctx.Err() != nil {
			return
		}
		tool, _ := step.toolLease.Get(call.Function.Name)
		switch tool.(type) {
		case *tools.ReadTool, *tools.GlobTool, *tools.RgTool, *tools.LSTool:
		default:
			remaining = 0
			return
		}
		if !slices.ContainsFunc(step.tools, func(t llm.ToolDef) bool { return t.Function.Name == call.Function.Name }) ||
			slices.ContainsFunc(r.items, func(x *earlyRead) bool { return x.call.ID == call.ID }) {
			remaining = 0
			return
		}
		remaining--
		item := &earlyRead{call: call, done: make(chan struct{})}
		r.items = append(r.items, item)
		go item.run(ctx, a, step, tool)
	}
}

func (r *earlyReads) confirmed(res llm.StreamResult) []*earlyRead {
	for i, item := range r.items {
		if res.FinishReason == "length" || i >= len(res.ToolCalls) || item.call != res.ToolCalls[i] {
			r.discard()
			break
		}
	}
	return r.items
}

func (a *Agent) earlyReadAllowed(revision uint64, name string) bool {
	a.mu.Lock()
	_, custom := a.discovery.customPerms[name]
	current := a.sequences.settingsRev == revision
	a.mu.Unlock()
	return current && !custom && a.children.childState == nil && a.toolExecutionError() == nil &&
		!a.services.hooks.Has(hooks.EventPreToolUse)
}

func (r *earlyRead) run(ctx context.Context, a *Agent, step stepRuntime, tool tools.Tool) {
	defer close(r.done)
	// A failed optimization must fall back to the normal invocation boundary.
	defer func() {
		if recover() != nil {
			r.ok = false
		}
	}()
	tctx := r.prepare(ctx, a, step, tool)
	if tctx == nil {
		return
	}
	var err error
	// Keep read authority private until the committed output is projected.
	tctx.ObserveRead = func(path string, v fsops.Version) { r.path, r.version = path, v }
	if _, read := tool.(*tools.ReadTool); !read {
		r.path, r.version, err = readTarget(tctx)
		if err != nil {
			return
		}
	}
	r.result, err = tool.Execute(tctx, tctx.Args)
	r.ok = err == nil && ctx.Err() == nil && r.path != ""
}

// Snapshot authorization under the settings lock, then release it before I/O.
func (r *earlyRead) prepare(ctx context.Context, a *Agent, step stepRuntime, tool tools.Tool) *tools.Context {
	calls, err := tooling.DecodeCalls([]llm.ToolCall{r.call})
	if err != nil {
		return nil
	}
	tc := calls[0]
	tc.Arguments, err = step.toolLease.PrepareArguments(tc.Name, tc.Arguments)
	if err != nil || !a.goalWorkAllowed() {
		return nil
	}
	if _, requested := tc.Arguments["requested_capabilities"]; requested {
		return nil
	}
	a.settingsCommitMu.RLock()
	defer a.settingsCommitMu.RUnlock()
	if !a.earlyReadAllowed(step.settingsRev, tc.Name) || ctx.Err() != nil {
		return nil
	}
	if decision, _ := a.services.perms.Check(tc.Name, tc.Arguments, permissions.KindRead); decision != permissions.DecisionAllow {
		return nil
	}
	sb, missing, version, err := a.toolCapabilityPolicy(tc, tool)
	if err != nil || len(missing) > 0 || !a.capabilityApprovalCurrent(version) {
		return nil
	}
	r.policy = version
	tctx := a.services.resources.Context(ctx, step.cfg.Workspace, sb)
	tctx.Args = tc.Arguments
	tctx.Timeout = step.cfg.BashTimeout()
	tctx.OutputLimit = step.cfg.MaxResultSizeBytes
	return tctx
}

func readTarget(ctx *tools.Context) (string, fsops.Version, error) {
	raw := tools.StringArg(ctx.Args, "file_path", tools.StringArg(ctx.Args, "path", ""))
	if raw == "" {
		raw = ctx.WorkingDir
	}
	path, err := ctx.ResolveRead(raw)
	if err != nil {
		return "", fsops.Version{}, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", fsops.Version{}, err
	}
	return path, fsops.FromInfo(info), nil
}

func (a *Agent) reuseRead(j toolJournalContext, ctx *tools.Context) (tools.Result, bool) {
	if j.program || j.callIndex >= len(j.reads) {
		return tools.Result{}, false
	}
	r := j.reads[j.callIndex]
	if ctx != nil && ctx.Context != nil {
		select {
		case <-r.done:
		case <-ctx.Context.Done():
			return tools.Result{}, false
		}
	} else {
		<-r.done
	}
	if !r.ok || !a.earlyReadAllowed(j.policyRevision, r.call.Function.Name) || !a.capabilityApprovalCurrent(r.policy) {
		return tools.Result{}, false
	}
	path, v, err := readTarget(ctx)
	if err != nil || path != r.path || v != r.version {
		return tools.Result{}, false
	}
	if r.call.Function.Name == "Read" && ctx.ObserveRead != nil {
		ctx.ObserveRead(path, v)
	}
	return r.result, true
}

// ToolSearch discovers deferred tools by name or keywords (the tool_search /
// defer_loading idea from Codex and Claude Code). Tools with potentially large
// schemas (MCP servers, config custom tools) are not injected inline; the
// model calls ToolSearch to fetch their schemas, after which they become
// available for the rest of the session.
type toolSearchTool struct {
	ag *Agent
}

func (t *toolSearchTool) Name() string { return "ToolSearch" }

func (t *toolSearchTool) Description() string {
	return `Load a tool by exact name or an unambiguous keyword match. Its schema
appears in the next tool catalog and stays available for this session.
Ambiguous queries return up to five candidates; choose an exact name.`
}

func (t *toolSearchTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"name": map[string]any{
				"type":        "string",
				"minLength":   1,
				"description": "The exact tool name to load.",
			},
			"query": map[string]any{
				"type":        "string",
				"minLength":   1,
				"description": "Describe the task or enter a tool name. Related matches are ranked; select a candidate by name to load it.",
			},
		},
		"oneOf": []any{
			map[string]any{"required": []string{"name"}},
			map[string]any{"required": []string{"query"}},
		},
		"additionalProperties": false,
	}
}

func (t *toolSearchTool) Execute(ctx *tools.Context, args map[string]any) (tools.Result, error) {
	ctx = ctx.WithArgs(args)
	text, err := func() (string, error) {
		name := strings.TrimSpace(tools.StringArg(ctx.Args, "name", ""))
		query := strings.ToLower(strings.TrimSpace(tools.StringArg(ctx.Args, "query", "")))

		if (name == "") == (query == "") {
			return "", fmt.Errorf("ToolSearch: provide exactly one of name or query")
		}
		lease := t.ag.services.registry.Acquire()
		var allowed map[string]bool
		if child := t.ag.children.childState; child != nil {
			allowed = child.allowed
		}
		matches, load := lease.Search(name, query, allowed)
		if len(matches) == 0 {
			if name != "" {
				return fmt.Sprintf("No available tool named %q in this session.", name), nil
			}
			return fmt.Sprintf("No available tool matches %q in this session.", query), nil
		}
		var sb strings.Builder
		if name != "" {
			fmt.Fprintf(&sb, "Found tool %q:\n\n", name)
		} else {
			fmt.Fprintf(&sb, "Tools matching %q:\n\n", query)
		}
		for _, n := range matches {
			definition, _ := lease.Definition(n)
			if err := definition.ValidationError(); err != nil {
				return "", fmt.Errorf("ToolSearch: %s is unavailable because its schema is invalid: %w", n, err)
			}
			description := definition.Description
			if !load {
				fmt.Fprintf(&sb, "%s: %s\n", n, truncateRunes(description, 240))
				continue
			}
			parameters := definition.Parameters
			schema, err := json.Marshal(parameters)
			if err != nil {
				return "", fmt.Errorf("ToolSearch: encode %s schema: %w", n, err)
			}
			limit := 50 << 10
			if ctx.OutputLimit > 0 {
				limit = min(limit, ctx.OutputLimit)
			}
			if len(schema)+len(description)+sb.Len()+100 > limit {
				return "", fmt.Errorf("ToolSearch: complete schema exceeds output budget; tool not loaded")
			}
			fmt.Fprintf(&sb, "Loaded %s: %s\nIts complete schema is available in the next tool catalog.", n, description)
			// Make the discovered tool available for the rest of the session.
			if err := t.ag.persistToolDiscovery(lease.Version(), n, description, parameters); err != nil {
				return "", err
			}
		}
		if !load {
			sb.WriteString("Use name to load a candidate.")
		}
		return sb.String(), nil
	}()
	return tools.Result{Text: text}, err
}

// markDiscovered records that a deferred tool was surfaced via ToolSearch.
func (a *Agent) markDiscovered(name string) {
	a.mu.Lock()
	a.discovery.discovered[name] = true
	a.mu.Unlock()
}

// isDiscovered reports whether a deferred tool has been surfaced.
func (a *Agent) isDiscovered(name string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.discovery.discovered[name]
}

func (a *Agent) semanticNavigate(ctx context.Context, cfg config.Config, sb *sandbox.Sandbox, op, path string, line, character int) (string, error) {
	if path == "" {
		return "", fmt.Errorf("semantic navigation requires path")
	}
	keys := []string{}
	for key := range cfg.LanguageServers {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		server := cfg.LanguageServers[key]
		matches := false
		for _, ext := range server.Extensions {
			if strings.EqualFold(filepath.Ext(path), ext) {
				matches = true
			}
		}
		if !matches {
			continue
		}
		args := map[string]any{"command": formatExternalCommand(server.Argv), "language_server": key}
		if e := a.precheckCommand("Bash", args, permissions.KindShell); e != nil {
			return "", e
		}
		if e := a.authorizeCommand(ctx, protocol.CommandID(nextRuntimeID("lsp")), "Bash", args, permissions.KindShell); e != nil {
			return "", e
		}
		locations, e := workspace.LanguageQuery(ctx, cfg.Workspace, path, op, line, character, server, sb)
		if e != nil {
			return "", e
		}
		b, e := json.Marshal(map[string]any{"source": "lsp", "position_encoding": "utf-16", "locations": locations})
		return string(b), e
	}
	return "", fmt.Errorf("no trusted language server configured for %s; use Rg and Read", filepath.Ext(path))
}

// readOutput grants access only to tool output referenced by this session.
// Request bodies, images, and another session's blobs are not output IDs.
func (a *Agent) readOutput(ctx context.Context, outputID string, offset int64, limit int) (protocol.OutputPage, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if outputID == "" {
		return protocol.OutputPage{}, errors.New("output_id is required; use the ID in a tool result")
	}
	if offset < 0 {
		return protocol.OutputPage{}, errors.New("negative output offset")
	}
	if err := ctx.Err(); err != nil {
		return protocol.OutputPage{}, err
	}
	p := a.persistenceHandle()
	if p == nil {
		return protocol.OutputPage{}, session.ErrClosed
	}
	ref, blobs, err := p.OutputArtifact(outputID)
	if err != nil {
		return protocol.OutputPage{}, err
	}
	if offset > ref.Size {
		return protocol.OutputPage{}, errors.New("offset is outside output")
	}
	if err := ctx.Err(); err != nil {
		return protocol.OutputPage{}, err
	}
	if blobs == nil {
		return protocol.OutputPage{}, errors.New("output artifact unavailable")
	}
	if limit <= 0 {
		limit = 16 << 10
	}
	limit = min(limit, 64<<10)
	// One lookahead byte identifies a split final rune; a tiny requested page
	// must still hold at least one complete UTF-8 character.
	data, err := blobs.ReadRange(ref, offset, max(limit+1, utf8.UTFMax))
	if err != nil {
		return protocol.OutputPage{}, err
	}
	page, err := tooling.OutputPage(string(data), 0, limit)
	page.Next += offset
	page.Total = ref.Size
	page.More = page.Next < ref.Size
	return page, err
}
