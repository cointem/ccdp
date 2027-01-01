package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	"ccdp/internal/codemode"
	"ccdp/internal/config"
	"ccdp/internal/execution"
	"ccdp/internal/hooks"
	"ccdp/internal/llm"
	"ccdp/internal/mcp"
	"ccdp/internal/permissions"
	"ccdp/internal/protocol"
	"ccdp/internal/sandbox"
	"ccdp/internal/session"
	"ccdp/internal/tools"
)

type settingsCandidate struct {
	cfg config.Config
	// sourceSandboxRevision binds preparation to the live policy generation it
	// observed. A candidate must not overwrite a policy published while its
	// project/provider inputs were being resolved outside settingsCommitMu.
	sourceSandboxRevision uint64
	// sourceSettingsRevision is the monotonic publication epoch. Sandbox.Revision
	// is also used by standalone snapshots and can legitimately be reset to a
	// lower settings revision after initialization, so it cannot prevent ABA on
	// its own.
	sourceSettingsRevision uint64
	// binding is resolved against the candidate config and a cloned provider
	// registry. Keeping it with cfg prevents a reload that changes context or
	// output limits from leaving the active binding's capability wrapper on the
	// previous generation.
	binding     modelBinding
	mode        permissions.Mode
	sandbox     *sandbox.Sandbox
	hooks       hooks.Config
	webTools    bool
	tools       []config.ToolSpec
	customPerms map[string]string
	mcpServers  map[string]mcp.ServerConfig
}

func (a *Agent) prepareSettingsCandidate(workspace string) (*settingsCandidate, error) {
	a.mu.Lock()
	base := a.services.baseCfg.Clone()
	store := a.trustStoreLocked()
	active := a.modelsState.selected()
	var models *llm.ModelRegistry
	if a.services.models != nil {
		models = a.services.models.Freeze()
	}
	oldSandbox := a.services.sandbox
	sourceSettingsRevision := a.sequences.settingsRev
	sourceSandboxRevision := uint64(0)
	if oldSandbox != nil {
		sourceSandboxRevision = oldSandbox.Snapshot().Revision
	}
	a.mu.Unlock()
	base.TrustStore = store
	base.Workspace = workspace
	project, err := config.LoadProjectSettingsTrusted(workspace, store)
	if err != nil {
		return nil, err
	}
	effective := base
	config.ApplyProjectSettings(&effective, &project)
	effective.Workspace = workspace
	// Reload is a config mutation, not a model-selection command.
	// Keep the active model identity, but resolve its provider again against a
	// cloned catalog so an endpoint/key change cannot reuse a stale generated
	// HTTP adapter. This also rebuilds the operator capability wrapper when the
	// effective context/output limits change.
	if active.model != "" {
		effective.Model = active.model
	}
	if err := effective.Validate(); err != nil {
		return nil, err
	}
	mode, err := permissions.ParseMode(effective.PermissionMode)
	if err != nil {
		return nil, err
	}
	if _, err := filepath.Abs(workspace); err != nil {
		return nil, err
	}
	sb := rebuildSandbox(&effective, workspace, oldSandbox)
	customPerms := make(map[string]string)
	for _, spec := range effective.Tools {
		name := strings.TrimSpace(spec.Name)
		if name == "" || strings.TrimSpace(spec.Command) == "" {
			continue
		}
		customPerms[name] = strings.ToLower(spec.Permission)
	}
	binding, err := providerBinding(effective, models.Clone(), active.model, active.version+1)
	if err != nil {
		return nil, err
	}
	return &settingsCandidate{cfg: effective, binding: binding, mode: mode, sandbox: sb,
		sourceSandboxRevision: sourceSandboxRevision, sourceSettingsRevision: sourceSettingsRevision,
		hooks: cloneHookConfig(effective.Hooks), webTools: effective.WebToolsEnabled(),
		tools: cloneToolSpecs(effective.Tools), customPerms: customPerms,
		mcpServers: effective.RuntimeMCPServers()}, nil
}

func (a *Agent) commitSettingsCandidate(candidate *settingsCandidate) error {
	return a.commitSettingsCandidateContext(a.lifecycle.rootCtx, candidate)
}

func (a *Agent) commitSettingsCandidateContext(ctx context.Context, candidate *settingsCandidate) error {
	if candidate == nil {
		return fmt.Errorf("nil settings candidate")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}
	// Hold the publication lock for the whole candidate transaction. Queries
	// still run while an operation is busy, but they must see either the old
	// config/catalog or the new one, never the interval between those swaps.
	a.settingsCommitMu.Lock()
	defer a.settingsCommitMu.Unlock()
	a.mu.Lock()
	if a.capabilities.capabilityRevoking {
		a.mu.Unlock()
		return fmt.Errorf("sandbox capability revocation is in progress")
	}
	oldCfg := a.services.cfg.Clone()
	oldSandbox := a.services.sandbox
	sandboxPolicyChanged := oldCfg.Workspace != candidate.cfg.Workspace || oldCfg.NetworkProxy != candidate.cfg.NetworkProxy ||
		!equalStringSlice(oldCfg.AdditionalDirectories, candidate.cfg.AdditionalDirectories) ||
		!equalStringSlice(oldCfg.AdditionalReadOnlyDirectories, candidate.cfg.AdditionalReadOnlyDirectories) ||
		!equalStringSlice(oldCfg.DisallowedDirectories, candidate.cfg.DisallowedDirectories)
	currentSandboxRevision := uint64(0)
	if oldSandbox != nil {
		currentSandboxRevision = oldSandbox.Snapshot().Revision
	}
	if currentSandboxRevision != candidate.sourceSandboxRevision || a.sequences.settingsRev != candidate.sourceSettingsRevision {
		a.mu.Unlock()
		return fmt.Errorf("settings changed while candidate was being prepared")
	}
	oldMCP := oldCfg.RuntimeMCPServers()
	binding := candidate.binding
	settings := a.settingsForCandidateLocked(candidate)
	nextRevision := a.sequences.settingsRev + 1
	if nextRevision == 0 {
		nextRevision = 1
	}
	a.mu.Unlock()

	policyTightened := oldSandbox != nil && sandbox.PolicyTightened(oldSandbox, candidate.sandbox)
	quiesced := false
	var quiescenceRevision uint64
	durable := false
	policyPublished := false
	if policyTightened {
		// Tightening always invalidates and joins old work. The sticky witness
		// controls whether success can be confirmed, not whether this protocol
		// runs at all.
		a.settingsCommitMu.Unlock()
		scope, err := a.requestQuiescence(ctx, false)
		if err == nil {
			err = scope.drain()
		}
		a.settingsCommitMu.Lock()
		if err != nil {
			return fmt.Errorf("sandbox settings change cannot be confirmed because old-policy descendants may remain: %w", err)
		}
		quiesced = true
		quiescenceRevision = scope.revision
	}
	defer func() {
		if !quiesced || durable || policyPublished {
			return
		}
		a.settingsCommitMu.Unlock()
		a.abortQuiescence(quiescenceRevision)
		a.settingsCommitMu.Lock()
	}()

	// Start and handshake candidate MCP resources without publishing them. The
	// durable settings fact below is the admission point; Abort closes every
	// started candidate if that write fails and leaves the old generation live.
	a.mu.Lock()
	capabilityRevision, manager := a.capabilities.capabilityRevision, a.services.mcp
	a.mu.Unlock()
	var mcpCandidate *mcp.RefreshCandidate
	if !reflect.DeepEqual(oldMCP, candidate.mcpServers) || sandboxPolicyChanged || !a.services.mcp.Matches(candidate.mcpServers) {
		var err error
		a.settingsCommitMu.Unlock()
		mcpCandidate, err = manager.PrepareRefresh(ctx, candidate.mcpServers, candidate.sandbox, true)
		a.settingsCommitMu.Lock()
		if err != nil {
			return err
		}
	}
	abortCandidate := true
	defer func() {
		if abortCandidate && mcpCandidate != nil {
			_ = mcpCandidate.Abort()
		}
	}()

	// Hand the complete candidate to the owner after preparation. The worker
	// owns Abort until the owner acknowledges durable installation.
	install := settingsCandidateInstall{ctx: ctx, candidate: candidate, binding: binding,
		settings: settings, nextRevision: nextRevision,
		policyTightened: policyTightened, sandboxPolicyChanged: sandboxPolicyChanged,
		mcpCandidate: mcpCandidate, manager: manager, capabilityRevision: capabilityRevision,
		result: make(chan error, 1)}
	a.settingsCommitMu.Unlock()
	a.ensureRun()
	select {
	case a.owner.control <- install:
	case <-ctx.Done():
		a.settingsCommitMu.Lock()
		return ctx.Err()
	case <-a.owner.done:
		a.settingsCommitMu.Lock()
		return fmt.Errorf("session owner is closed")
	}
	var err error
	select {
	case err = <-install.result:
	case <-a.owner.done:
		err = fmt.Errorf("session closed before candidate installation settled")
	}
	if mcpCandidate != nil {
		mcpCandidate.FinishRetirement()
	}
	a.settingsCommitMu.Lock()
	if err != nil {
		return err
	}
	durable, policyPublished, abortCandidate = true, true, false
	return nil
}

// settingsForCandidateLocked converts a resolved candidate into the
// credential-free session settings projection. It intentionally uses the
// currently active provider binding for model identity: reload does not
// silently switch a live model just because a project file changed.
func (a *Agent) settingsForCandidateLocked(candidate *settingsCandidate) session.Settings {
	settings := a.sessionSettingsLocked()
	if candidate == nil {
		return settings
	}
	settings.Workspace = candidate.cfg.Workspace
	settings.ProjectMemoryEnabled = candidate.cfg.EnableProjectMemory
	settings.MemoryReadOnly, settings.MemoryHistory = candidate.cfg.MemoryReadOnly, candidate.cfg.MemoryHistory
	binding := candidate.binding
	if binding.model == "" {
		binding = a.modelsState.selected()
	}
	if binding.model != "" {
		settings.Model = binding.model
		settings.Provider = binding.provider
		settings.Endpoint, _ = sanitizeRequestEndpoint(binding.endpoint)
	}
	settings.PermissionPolicy = string(candidate.mode)
	settings.AlwaysAllow = append([]string(nil), candidate.cfg.AlwaysAllow...)
	settings.AlwaysDeny = append([]string(nil), candidate.cfg.AlwaysDeny...)
	settings.AdditionalDirectories = append([]string(nil), candidate.cfg.AdditionalDirectories...)
	settings.AdditionalReadOnlyDirectories = append([]string(nil), candidate.cfg.AdditionalReadOnlyDirectories...)
	settings.DisallowedDirectories = append([]string(nil), candidate.cfg.DisallowedDirectories...)
	settings.ContextWindow = candidate.cfg.ContextWindow
	settings.EffectiveContextWindow = candidate.cfg.ContextWindowFor(binding.model)
	settings.CompactThreshold = candidate.cfg.CompactThreshold
	settings.MaxResultSizeBytes = candidate.cfg.MaxResultSizeBytes
	settings.MaxTurns = candidate.cfg.MaxTurns

	maxOutputTokens := candidate.cfg.MaxOutputTokensFor(binding.model)
	settings.MaxOutputTokens = &maxOutputTokens
	settings.ReasoningEffort = candidate.cfg.ReasoningEffort
	settings.Verbosity = candidate.cfg.Verbosity
	settings.GenerationOptionsSet = true
	settings.MaxToolOutputBytesPerTurn = candidate.cfg.MaxToolOutputBytesPerTurn
	return settings
}

func cloneToolSpecs(src []config.ToolSpec) []config.ToolSpec {
	out := append([]config.ToolSpec(nil), src...)
	for i := range out {
		if out[i].InputSchema != nil {
			out[i].InputSchema = cloneMap(out[i].InputSchema)
		}
	}
	return out
}

func cloneHookConfig(src hooks.Config) hooks.Config {
	dst := hooks.Config{}
	for event, specs := range src {
		dst[event] = append([]hooks.HookSpec(nil), specs...)
	}
	return dst
}

// settingsPreparation contains only the captured generation and resources to
// retire. Preparation never reads or changes the live session projection.
type settingsPreparation struct {
	target         session.Settings
	config         config.Config
	models         *llm.ModelRegistry
	active         modelBinding
	sourceRevision uint64
	quiescence     *sandboxQuiescence
}

type settingsPrepared struct {
	target         session.Settings
	binding        *modelBinding
	sourceRevision uint64
	quiesced       bool
	err            error
}

func prepareSettings(input settingsPreparation) settingsPrepared {
	result := settingsPrepared{target: input.target, sourceRevision: input.sourceRevision}
	if input.quiescence != nil {
		if err := input.quiescence.drain(); err != nil {
			result.err = fmt.Errorf("sandbox policy change is waiting for old executions to stop; dispatch remains blocked: %w", err)
			return result
		}
		result.quiesced = true
	}
	if input.target.Model != input.active.model || input.target.Provider != input.active.provider || input.target.Endpoint != input.active.endpoint {
		binding, err := providerBinding(input.config, input.models, input.target.Model, input.active.version+1)
		if err != nil {
			result.err = err
			return result
		}
		result.binding = &binding
		result.target.Model, result.target.Provider = binding.model, binding.provider
		result.target.Endpoint, _ = sanitizeRequestEndpoint(binding.endpoint)
	}
	return result
}

// awaitSettings keeps lifecycle completions and user controls responsive while
// external work drains. Settings and ordinary commands retain their FIFO order
// and original ExpectedRevision. A close barrier cannot pass a pending install.
func (a *Agent) awaitSettings(done <-chan settingsPrepared) settingsPrepared {
	for {
		a.drainRejectedCommands()
		a.drainChildRecords()
		a.drainOperationCompletions()
		a.drainViews()
		commands := a.owner.commands
		if len(a.owner.deferred) >= cap(a.owner.commands) {
			commands = nil
		}
		select {
		case result := <-done:
			return result
		case message := <-a.owner.control:
			a.handleOwnerControl(message, true)
		case req := <-commands:
			switch req.command.Type {
			case protocol.CommandInterrupt, protocol.CommandStop, protocol.CommandApproveTool, protocol.CommandAnswerQuestion:
				a.dispatchOwned(req)
			default:
				a.owner.deferred = append(a.owner.deferred, req)
			}
		}
	}
}

// sandboxQuiescence owns a frozen set of cancellation and join handles. These
// are resource operations, never callbacks that can mutate session state.
type sandboxQuiescence struct {
	revision         uint64
	turnCancel       context.CancelFunc
	resources        *tools.Resources
	mcp              *mcp.Manager
	supervisor       *SessionSupervisor
	policy           *sandbox.Sandbox
	managedStopped   bool
	turn, operations interface{ Wait() }
}

func (a *Agent) beginSandboxQuiescence(ownerCtx context.Context, closeMCP bool) (*sandboxQuiescence, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.capabilities.capabilityRevoking {
		return nil, errors.New("sandbox capability revocation is already pending")
	}
	a.capabilities.capabilityRevoking = true
	a.capabilities.capabilityRevision++
	a.capabilities.revocationRevision++
	scope := &sandboxQuiescence{revision: a.capabilities.capabilityRevision, turnCancel: a.turn.turnCancel, resources: a.services.resources, supervisor: a.services.supervisor, policy: a.services.sandbox, turn: &a.lifecycle.turnWG, operations: &a.lifecycle.sandboxOperationWG}
	if scope.policy != nil {
		scope.policy = scope.policy.Snapshot()
		for _, grant := range a.capabilities.capabilityGrants {
			if err := applyCapability(scope.policy, grant); err != nil {
				return nil, err
			}
		}
	}
	if ownerCtx != nil && a.turn.turnCtx == ownerCtx {
		scope.turnCancel = nil
	}
	if closeMCP {
		scope.mcp = a.services.mcp
	}
	return scope, nil
}

// Acknowledgement from the executor precedes reopening runtime admission.
// Failed cleanup/IPC keeps project execution closed without disabling chat.
func (a *Agent) resumeSandboxAdmission() error {
	policy := a.currentSandbox()
	if err := execution.ResumeAdmission(policy); err != nil {
		a.mu.Lock()
		a.capabilities.capabilityRevoking = true
		a.mu.Unlock()
		a.emitStatus("execution remains paused: %v", err)
		return err
	}
	a.mu.Lock()
	a.capabilities.capabilityRevoking = false
	resources := a.services.resources
	a.mu.Unlock()
	if resources != nil && resources.Processes != nil {
		resources.Processes.ResumeAfterRevocation()
	}
	return nil
}

func (scope *sandboxQuiescence) drain() error {
	var stopErr error
	gateCtx, gateCancel := context.WithTimeout(context.Background(), 8*time.Second)
	stopErr = execution.Quarantine(gateCtx, scope.policy)
	gateCancel()
	if scope.turnCancel != nil {
		scope.turnCancel()
	}
	if scope.resources != nil && scope.resources.Processes != nil {
		if err := scope.resources.Processes.StopAll(); err != nil {
			stopErr = errors.Join(stopErr, fmt.Errorf("stop background processes: %w", err))
		}
	}
	if scope.mcp != nil {
		if err := scope.mcp.Close(); err != nil {
			stopErr = errors.Join(stopErr, fmt.Errorf("close MCP connections: %w", err))
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if scope.supervisor != nil {
		if err := scope.supervisor.RevokeCapabilities(ctx); err != nil {
			stopErr = errors.Join(stopErr, fmt.Errorf("stop descendant sessions: %w", err))
		}
	}
	if err := waitGroupContext(ctx, scope.turn); err != nil {
		stopErr = errors.Join(stopErr, fmt.Errorf("wait for active turn: %w", err))
	}
	if err := waitGroupContext(ctx, scope.operations); err != nil {
		stopErr = errors.Join(stopErr, fmt.Errorf("wait for active runtime operations: %w", err))
	}
	if scope.policy != nil && scope.policy.ExternalExecutionPossible() {
		reason := "a local process may have descendants retaining the previous Seatbelt policy"
		stopErr = errors.Join(stopErr, scope.policy.RecordQuarantine(reason))
		scope.managedStopped = stopErr == nil
		stopErr = errors.Join(stopErr, errors.New(reason))
	} else {
		scope.managedStopped = stopErr == nil
	}
	return stopErr
}

func (a *Agent) finishSettingsPreparation() {
	a.mu.Lock()
	a.capabilities.settingsPreparing = false
	resume := !a.turn.busy && !a.lifecycle.settling && !a.lifecycle.closing && !a.lifecycle.closed && !a.turn.interruptFlag && a.services.persistenceErr == nil && (a.hasTurnStartingInputLocked() || a.goalRunnableLocked())
	sequence := a.sequences.turnSeq
	if resume {
		a.turn.busy = true
	}
	a.mu.Unlock()
	if resume {
		a.launchQueuedTurn(sequence)
	}
}

func (a *Agent) settingsPreparationPending() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.capabilities.settingsPreparing
}
func settingsMutationCommand(kind protocol.CommandType) bool {
	switch kind {
	case protocol.CommandSetModel, protocol.CommandSetGeneration, protocol.CommandSetPermissionPolicy, protocol.CommandSetSandboxPolicy, protocol.CommandRevokeCapabilities, protocol.CommandReloadSettings, protocol.CommandTrustProject, protocol.CommandProjectMemory:
		return true
	default:
		return false
	}
}

// settingsCandidateInstall owns the complete prepared catalog generation. The
// originating worker retains candidate cleanup until this result is delivered.
type settingsCandidateInstall struct {
	ctx                                   context.Context
	candidate                             *settingsCandidate
	binding                               modelBinding
	settings                              session.Settings
	nextRevision                          uint64
	policyTightened, sandboxPolicyChanged bool
	mcpCandidate                          *mcp.RefreshCandidate
	manager                               *mcp.Manager
	capabilityRevision                    uint64
	result                                chan error
}

func (settingsCandidateInstall) ownerControlMessage() {}

func (a *Agent) installSettingsCandidate(input settingsCandidateInstall) error {
	if err := input.ctx.Err(); err != nil {
		return err
	}
	a.settingsCommitMu.Lock()
	defer a.settingsCommitMu.Unlock()
	a.mu.Lock()
	stale := a.sequences.settingsRev != input.candidate.sourceSettingsRevision || a.services.mcp != input.manager || a.capabilities.capabilityRevision != input.capabilityRevision
	if a.services.sandbox != nil && a.services.sandbox.Snapshot().Revision != input.candidate.sourceSandboxRevision {
		stale = true
	}
	closing := a.lifecycle.closing || a.lifecycle.closed
	a.mu.Unlock()
	if closing {
		return fmt.Errorf("session closed before settings installation")
	}
	if stale {
		return fmt.Errorf("settings changed while candidate was being prepared")
	}
	candidate, binding, settings := input.candidate, input.binding, input.settings
	nextRevision, mcpCandidate := input.nextRevision, input.mcpCandidate
	policyTightened, sandboxPolicyChanged := input.policyTightened, input.sandboxPolicyChanged
	// Settings are committed before any executable
	// extension is made visible. A journal failure therefore cannot leave a
	// live candidate whose durable state says the old settings were active.
	if err := a.persistSettingsFact(settings, nextRevision); err != nil {
		return err
	}

	if mcpCandidate != nil {
		if err := mcpCandidate.Publish(); err != nil {
			// refreshMu makes this impossible while the Agent owns the candidate,
			// but surface it as a hard failure rather than claiming a publication.
			return fmt.Errorf("commit MCP candidate: %w", err)
		}

	}
	a.services.mcp.SetSandbox(candidate.sandbox)
	// A generated HTTP binding may have a new endpoint/key or a newly wrapped
	// capability ceiling. Publish it into the mutable registry only after the
	// durable settings admission; explicit plugin routes remain owned by their
	// plugin and are represented by the binding itself.
	if binding.client != nil && binding.routeKind == "http" && a.services.models != nil {
		binding.register(a.services.models, candidate.cfg)
	}

	// Registry registration is infallible after validation. Publish each
	// project-owned scope as one complete batch; built-ins/plugin scopes and any
	// frozen step leases remain untouched until their turn ends.
	customTools := make([]tools.Tool, 0, len(candidate.tools))
	customPerms := make(map[string]string, len(candidate.customPerms))
	for _, spec := range candidate.tools {
		name := strings.TrimSpace(spec.Name)
		if name == "" || strings.TrimSpace(spec.Command) == "" {
			continue
		}
		customTools = append(customTools, tools.NewCommandTool(name, spec.Description, spec.Command, spec.InputSchema))
		customPerms[name] = candidate.customPerms[name]
	}
	var webTools []tools.Tool
	if candidate.webTools {
		webTools = []tools.Tool{tools.NewWebFetchTool()}
	}
	var codeTools []tools.Tool
	if candidate.cfg.CodeModeEnabled && codemode.Available {
		codeTools = []tools.Tool{&tools.RunCodeTool{}}
	}
	a.services.registry.ReplaceScopes(map[string][]tools.Tool{"custom": customTools, "web": webTools, "code": codeTools})
	a.mu.Lock()
	a.discovery.customPerms = customPerms
	*a.services.cfg = candidate.cfg
	a.cancelDisabledMemoryHistoryLocked()
	a.children.childSlots.setLimit(candidate.cfg.MaxConcurrentAgents)
	if binding.client != nil {
		a.modelsState.setPrimary(binding)
	}
	a.services.sandbox = candidate.sandbox
	a.services.cfg.PermissionMode = string(candidate.mode)
	a.sequences.settingsRev = nextRevision
	if policyTightened {
		clear(a.capabilities.capabilityGrants)
		a.capabilities.capabilityRevision++
		a.capabilities.revocationRevision++
	} else if sandboxPolicyChanged {
		a.capabilities.capabilityRevision++
		a.capabilities.revocationRevision++
	}
	a.mu.Unlock()
	if policyTightened {
		if err := a.resumeSandboxAdmission(); err != nil {
			return err
		}
	}
	a.services.hooks.Update(cloneHookConfig(candidate.hooks))
	policy := candidate.cfg.PermissionPolicy()
	a.syncSettingsPolicy(candidate.mode, &policy)

	return nil
}

// Refresh the editor's model and permission settings at a request boundary.
// Like SetModel, this never restarts tools or changes a request already in flight.
func (a *Agent) reloadUserPreferences(cmd protocol.Command) protocol.Receipt {
	a.settingsCommitMu.Lock()
	defer a.settingsCommitMu.Unlock()
	a.mu.Lock()
	base, cfg := a.services.baseCfg.Clone(), a.services.cfg.Clone()
	active := a.modelsState.selected()
	models := a.services.models.Freeze()
	child := a.children.childState != nil
	nextRevision := a.sequences.settingsRev + 1
	a.mu.Unlock()
	if child || base.SourcePath() == "" {
		return a.rejectedReceipt(cmd, protocol.ErrorInvalidCommand, "该会话没有可重新加载的用户配置")
	}
	saved, err := config.LoadFrom(base.SourcePath())
	if err != nil {
		return a.rejectedReceipt(cmd, protocol.ErrorInvalidCommand, err.Error())
	}
	updateMode := cmd.Reload.PermissionModeChanged
	base.ApplyUserPreferences(saved, updateMode)
	// Match startup precedence without reloading unrelated hooks, tools or MCP.
	projectPrefs := base.Clone()
	projectPrefs.Workspace = cfg.Workspace
	if updateMode {
		project, err := config.LoadProjectSettingsTrusted(cfg.Workspace, cfg.TrustStore)
		if err != nil {
			return a.rejectedReceipt(cmd, protocol.ErrorInvalidCommand, err.Error())
		}
		config.ApplyProjectSettings(&projectPrefs, &project)
		if err := projectPrefs.ApplyProjectPermission(); err != nil {
			return a.rejectedReceipt(cmd, protocol.ErrorInvalidCommand, err.Error())
		}
	}
	cfg.ApplyUserPreferences(projectPrefs, updateMode)
	model := active.model
	if cfg.ValidateModelSelection(model) != nil || active.providerID != "" && !cfg.ResolveProvider(model).Served {
		model = saved.Model
	}
	cfg.Model = model
	effort := cfg.ReasoningEffortFor(model)
	if compatible := cfg.CompatibleReasoningEffort(model, effort); compatible != "" && compatible != effort {
		cfg.ReasoningEffort = compatible
	}
	binding, err := providerBinding(cfg, models, model, active.version+1)
	if err != nil {
		return a.rejectedReceipt(cmd, protocol.ErrorInvalidCommand, err.Error())
	}
	var fallback modelBinding
	if cfg.FallbackModel != "" {
		fallback, err = providerBinding(cfg, models, cfg.FallbackModel, binding.version)
		if err != nil {
			return a.rejectedReceipt(cmd, protocol.ErrorInvalidCommand, err.Error())
		}
	}
	mode := permissions.Mode(cfg.PermissionMode)
	a.mu.Lock()
	settings := a.settingsForCandidateLocked(&settingsCandidate{cfg: cfg, binding: binding, mode: mode})
	a.mu.Unlock()
	if err := a.persistSettingsFact(settings, nextRevision); err != nil {
		return a.rejectedReceipt(cmd, protocol.ErrorInternal, err.Error())
	}
	a.mu.Lock()
	a.services.baseCfg.ApplyUserPreferences(base, updateMode)
	a.services.cfg.ApplyUserPreferences(projectPrefs, updateMode)
	a.services.cfg.ReasoningEffort, a.services.baseCfg.ReasoningEffort = cfg.ReasoningEffort, cfg.ReasoningEffort
	a.applyBindingLocked(binding)
	a.modelsState.configuredModel, a.modelsState.fallbackBinding = saved.Model, fallback
	a.sequences.settingsRev = nextRevision
	a.mu.Unlock()
	binding.register(a.services.models, cfg)
	if updateMode {
		a.syncSettingsPolicy(mode, nil)
	} else {
		a.syncHookContext()
	}
	a.publishState()
	return a.receipt(cmd, protocol.ReceiptApplied, "", nil)
}

func (a *Agent) reloadSettingsContext(ctx context.Context, workspace string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}
	candidate, err := a.prepareSettingsCandidate(workspace)
	if err != nil {
		return err
	}
	if err := a.commitSettingsCandidateContext(ctx, candidate); err != nil {
		return err
	}
	a.emit(protocol.EventView{Kind: protocol.EventStateChanged, PermissionMode: string(candidate.mode)})
	a.emit(protocol.EventView{Kind: protocol.EventStateChanged})
	return nil
}

// TrustProject records an explicit user authorization for the current
// workspace's executable project settings in the external trust store. The
// operation does not run hooks or start MCP; callers should reload after a
// successful authorization to prepare and publish the candidate.
func (a *Agent) TrustProject() error {
	a.mu.Lock()
	workspace := a.services.cfg.Workspace
	store := a.trustStoreLocked()
	a.mu.Unlock()
	project, err := config.LoadProjectSettings(workspace)
	if err != nil {
		return err
	}
	if _, err := store.AuthorizeProject(workspace, project); err != nil {
		return err
	}
	return nil
}

// trustProjectContext applies or revokes project trust and publishes the
// corresponding settings candidate as one idle operation. If candidate
// preparation fails, restore the previous trust record so an authorization
// command cannot leave an unexplained half-applied state.
func (a *Agent) trustProjectContext(ctx context.Context, revoke bool) error {
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}
	a.mu.Lock()
	workspace := a.services.cfg.Workspace
	store := a.trustStoreLocked()
	a.mu.Unlock()
	project, err := config.LoadProjectSettings(workspace)
	if err != nil {
		return err
	}
	trusted, _, err := store.Check(workspace, project)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if revoke {
		if err := store.RevokeProject(workspace); err != nil {
			return err
		}
		if err := a.reloadSettingsContext(ctx, workspace); err != nil {
			if trusted {
				_, _ = store.AuthorizeProject(workspace, project)
			}
			return err
		}
		return nil
	}
	if _, err := store.AuthorizeProject(workspace, project); err != nil {
		return err
	}
	if err := a.reloadSettingsContext(ctx, workspace); err != nil {
		if trusted {
			_, _ = store.AuthorizeProject(workspace, project)
		} else {
			_ = store.RevokeProject(workspace)
		}
		return err
	}
	return nil
}

func (a *Agent) applyPermissionPolicy(cmd protocol.Command, owned ...bool) protocol.Receipt {
	p := cmd.PermissionPolicy.Policy
	return a.applySettingsCommand(cmd, func(target *session.Settings) error {
		mode := permissions.Mode(target.PermissionPolicy)
		if p.Mode != "" {
			parsed, err := permissions.ParseMode(p.Mode)
			if err != nil {
				return err
			}
			mode = parsed
		}
		allow := target.AlwaysAllow
		if p.AlwaysAllow != nil {
			allow = p.AlwaysAllow
		}
		deny := target.AlwaysDeny
		if p.AlwaysDeny != nil {
			deny = p.AlwaysDeny
		}
		target.PermissionPolicy = string(mode)
		target.AlwaysAllow = cloneStringSlice(allow)
		target.AlwaysDeny = cloneStringSlice(deny)
		return nil
	}, owned...)
}

func (a *Agent) applySandboxPolicy(cmd protocol.Command, owned ...bool) protocol.Receipt {
	p := cmd.SandboxPolicy.Policy
	return a.applySettingsCommand(cmd, func(target *session.Settings) error {
		target.AdditionalDirectories = cloneStringSlice(p.AdditionalDirectories)
		target.AdditionalReadOnlyDirectories = cloneStringSlice(p.AdditionalReadOnlyDirectories)
		target.DisallowedDirectories = cloneStringSlice(p.DisallowedDirectories)
		return nil
	}, owned...)
}

// buildSandbox uses the same policy assembly for a candidate workspace and a
// fresh session, including all application control paths.
func buildSandbox(cfg *config.Config, dir string) *sandbox.Sandbox {
	candidate := cfg.Clone()
	candidate.Workspace = dir
	return candidate.Sandbox()
}

// The session owns scratch lifetime, independently of configuration generations.
// Losing these roots makes execution fall back to per-command scratch, which
// disappears before Read (or the next Bash invocation) can use its files.
func rebuildSandbox(cfg *config.Config, dir string, previous *sandbox.Sandbox) *sandbox.Sandbox {
	next := buildSandbox(cfg, dir)
	next.ShareExecutionGuard(previous)
	if previous != nil {
		for _, root := range previous.Snapshot().ArtifactRoots {
			next.AddArtifactRoot(root)
		}
		for _, root := range previous.Snapshot().ScratchDirs {
			next.AddScratchDir(root)
		}
	}
	return next
}

// settingsMutator applies one command's delta to a settings target. It returns an
// error to reject the command before anything is persisted.
type settingsMutator func(target *session.Settings) error

// applySettingsCommand is the single admission path for every mutable setting.
// Every change applies immediately to live runtime state, idle or mid-turn: each
// provider request freezes its own config and binding at the step boundary
// (captureStepRuntime) and each authorization gate reads the mode atomically, so
// writing live state can never disturb the in-flight request or a decision already
// made — it only governs the next one. The caller must not hold a.mu or
// settingsCommitMu.
func (a *Agent) applySettingsCommand(cmd protocol.Command, mutate settingsMutator, owned ...bool) protocol.Receipt {
	// Serialize capture/commit/publish so a step boundary cannot interleave with a
	// concurrent settings command. This may cover durable I/O; ordinary readers use
	// the read side of the same lock.
	a.settingsCommitMu.Lock()
	defer a.settingsCommitMu.Unlock()

	a.mu.Lock()
	if a.capabilities.capabilityRevoking && (cmd.Type == protocol.CommandSetSandboxPolicy || cmd.Type == protocol.CommandTrustProject) {
		a.mu.Unlock()
		return a.rejectedReceipt(cmd, protocol.ErrorBusy, "sandbox capability revocation is in progress")
	}
	target := a.sessionSettingsLocked()
	active := a.modelsState.selected()
	sourceRevision := a.sequences.settingsRev
	oldSandbox := a.services.sandbox
	oldConfig := cloneConfig(a.services.cfg)
	var frozenModels *llm.ModelRegistry
	if a.services.models != nil {
		frozenModels = a.services.models.Freeze()
	}
	a.mu.Unlock()

	if err := mutate(&target); err != nil {
		return a.rejectedReceipt(cmd, protocol.ErrorInvalidCommand, err.Error())
	}

	// A sandbox snapshot is inherited by every process and remote connection.
	// Before a tightening change, close admission and join old execution paths;
	// widening changes can safely govern future calls without invalidating older,
	// more restrictive children.
	a.mu.Lock()
	sandboxChanged := !equalStringSlice(target.AdditionalDirectories, a.services.cfg.AdditionalDirectories) ||
		!equalStringSlice(target.AdditionalReadOnlyDirectories, a.services.cfg.AdditionalReadOnlyDirectories) ||
		!equalStringSlice(target.DisallowedDirectories, a.services.cfg.DisallowedDirectories)
	a.mu.Unlock()
	sandboxTightened := false
	if sandboxChanged && oldSandbox != nil {
		nextConfig := cloneConfig(&oldConfig)
		nextConfig.AdditionalDirectories = cloneStringSlice(target.AdditionalDirectories)
		nextConfig.AdditionalReadOnlyDirectories = cloneStringSlice(target.AdditionalReadOnlyDirectories)
		nextConfig.DisallowedDirectories = cloneStringSlice(target.DisallowedDirectories)
		nextSandbox := rebuildSandbox(&nextConfig, nextConfig.Workspace, oldSandbox)
		sandboxTightened = sandbox.PolicyTightened(oldSandbox, nextSandbox)
	}
	var scope *sandboxQuiescence
	if sandboxTightened {
		var err error
		scope, err = a.beginSandboxQuiescence(nil, true)
		if err != nil {
			return a.rejectedReceipt(cmd, protocol.ErrorInternal, err.Error())
		}
	}
	a.mu.Lock()
	a.capabilities.settingsPreparing = true
	a.mu.Unlock()
	// Registered before unlock: no newly admitted turn can race the drain.
	defer a.finishSettingsPreparation()
	input := settingsPreparation{target: target, config: oldConfig, models: frozenModels, active: active, sourceRevision: sourceRevision, quiescence: scope}
	a.settingsCommitMu.Unlock()
	var prepared settingsPrepared
	if len(owned) > 0 && owned[0] {
		done := make(chan settingsPrepared, 1)
		go func() { done <- prepareSettings(input) }()
		prepared = a.awaitSettings(done)
	} else {
		prepared = prepareSettings(input)
	}
	a.settingsCommitMu.Lock()
	committed := false
	defer func() {
		if prepared.quiesced && !committed {
			a.finishSandboxSettingsChange(false)
		}
	}()
	if prepared.err != nil {
		code := protocol.ErrorInvalidCommand
		if scope != nil {
			code = protocol.ErrorInternal
		}
		return a.rejectedReceipt(cmd, code, prepared.err.Error())
	}
	a.mu.Lock()
	stale := a.sequences.settingsRev != prepared.sourceRevision
	closing := a.lifecycle.closing || a.lifecycle.closed
	a.mu.Unlock()
	if closing {
		return a.rejectedReceipt(cmd, protocol.ErrorClosed, "session closed during settings preparation")
	}
	if stale {
		return a.rejectedReceipt(cmd, protocol.ErrorStaleRevision, "settings changed during preparation")
	}
	target, binding := prepared.target, prepared.binding

	nextRevision := sourceRevision + 1
	if nextRevision == 0 {
		nextRevision = 1
	}

	if err := a.persistSettingsFact(target, nextRevision); err != nil {
		return a.rejectedReceipt(cmd, protocol.ErrorInternal, err.Error())
	}
	a.applySettingsSnapshot(target, binding, nextRevision)
	if sandboxTightened {
		committed = true
		if err := a.finishSandboxSettingsChange(true); err != nil {
			return a.rejectedReceipt(cmd, protocol.ErrorInternal, "settings saved; execution remains paused: "+err.Error())
		}
	} else if sandboxChanged {
		a.mu.Lock()
		manager, policy := a.services.mcp, a.services.sandbox
		a.mu.Unlock()
		if manager != nil && policy != nil {
			manager.SetSandbox(policy.Snapshot())
		}
	}
	if cmd.Type == protocol.CommandSetPermissionPolicy && a.children.childState == nil {
		a.mu.Lock()
		cfg := cloneConfig(a.services.cfg)
		a.mu.Unlock()
		if err := cfg.SaveProjectPermission(target.PermissionPolicy); err != nil {
			return a.rejectedReceipt(cmd, protocol.ErrorInternal, "session mode changed, but saving project permission failed: "+err.Error())
		}
	}
	return a.receipt(cmd, protocol.ReceiptApplied, "", nil)
}

func sandboxQuiescenceOwner(name string) bool {
	switch name {
	case "reload", "cd", "trust":
		return true
	default:
		return false
	}
}

// finishSandboxSettingsChange makes the next execution use a fresh manager
// bound to the installed snapshot. On a persistence failure, it restores the
// previous snapshot and grants; on success, grants are cleared because the
// user-visible authorization boundary changed.
func (a *Agent) finishSandboxSettingsChange(clearGrants bool) error {
	a.mu.Lock()
	if a.services.sandbox == nil {
		a.capabilities.capabilityRevoking = true
		a.mu.Unlock()
		return errors.New("sandbox policy is unavailable")
	}
	replacement := mcp.NewManager()
	replacement.SetSandbox(a.services.sandbox.Snapshot())
	replacement.RegisterTools(a.services.registry)
	a.services.mcp = replacement
	a.discovery.clearDiscoveredMCP()
	if clearGrants {
		clear(a.capabilities.capabilityGrants)
		a.capabilities.capabilityRevision++
		a.capabilities.revocationRevision++
	}
	a.mu.Unlock()
	return a.resumeSandboxAdmission()
}

// applySettingsSnapshot mutates live runtime state to match a target snapshot. It
// is the single application point for every settings command, so a setting
// behaves identically however it was admitted. Side effects that must run outside
// a.mu (client routing, permission manager, hook context, events) follow the
// critical section.
func (a *Agent) applySettingsSnapshot(target session.Settings, binding *modelBinding, revision uint64) {
	a.mu.Lock()
	modelChanged := binding != nil
	permModeChanged := target.PermissionPolicy != a.services.cfg.PermissionMode
	allowChanged := !equalStringSlice(target.AlwaysAllow, a.services.cfg.AlwaysAllow)
	denyChanged := !equalStringSlice(target.AlwaysDeny, a.services.cfg.AlwaysDeny)
	sandboxChanged := !equalStringSlice(target.AdditionalDirectories, a.services.cfg.AdditionalDirectories) ||
		!equalStringSlice(target.AdditionalReadOnlyDirectories, a.services.cfg.AdditionalReadOnlyDirectories) ||
		!equalStringSlice(target.DisallowedDirectories, a.services.cfg.DisallowedDirectories)
	permChanged := permModeChanged || allowChanged || denyChanged

	mode, modeErr := permissions.ParseMode(target.PermissionPolicy)
	if modeErr != nil {
		// Invalid persisted policies cannot grant automatic execution.
		mode = permissions.ModeManual
	}

	// generation
	a.services.cfg.EnableProjectMemory, a.services.baseCfg.EnableProjectMemory = target.ProjectMemoryEnabled, target.ProjectMemoryEnabled
	a.services.cfg.MemoryReadOnly, a.services.baseCfg.MemoryReadOnly = target.MemoryReadOnly, target.MemoryReadOnly
	a.services.cfg.MemoryHistory, a.services.baseCfg.MemoryHistory = target.MemoryHistory, target.MemoryHistory
	a.cancelDisabledMemoryHistoryLocked()
	a.services.cfg.ReasoningEffort, a.services.baseCfg.ReasoningEffort = target.ReasoningEffort, target.ReasoningEffort
	a.services.cfg.Verbosity, a.services.baseCfg.Verbosity = target.Verbosity, target.Verbosity

	// permission
	a.services.cfg.PermissionMode = string(mode)
	a.services.baseCfg.PermissionMode = string(mode)
	a.services.cfg.AlwaysAllow = cloneStringSlice(target.AlwaysAllow)
	a.services.cfg.AlwaysDeny = cloneStringSlice(target.AlwaysDeny)
	a.services.baseCfg.AlwaysAllow = cloneStringSlice(target.AlwaysAllow)
	a.services.baseCfg.AlwaysDeny = cloneStringSlice(target.AlwaysDeny)

	// sandbox
	a.services.cfg.AdditionalDirectories = cloneStringSlice(target.AdditionalDirectories)
	a.services.cfg.AdditionalReadOnlyDirectories = cloneStringSlice(target.AdditionalReadOnlyDirectories)
	a.services.cfg.DisallowedDirectories = cloneStringSlice(target.DisallowedDirectories)
	a.services.baseCfg.AdditionalDirectories = cloneStringSlice(target.AdditionalDirectories)
	a.services.baseCfg.AdditionalReadOnlyDirectories = cloneStringSlice(target.AdditionalReadOnlyDirectories)
	a.services.baseCfg.DisallowedDirectories = cloneStringSlice(target.DisallowedDirectories)
	if sandboxChanged {
		cfgCopy := cloneConfig(a.services.cfg)
		newSandbox := rebuildSandbox(&cfgCopy, a.services.cfg.Workspace, a.services.sandbox)
		a.services.sandbox = newSandbox
		a.services.sandbox.Revision = revision
		// This is the monotonic sandbox-approval epoch. Do not rely only on the
		// backend snapshot Revision, which may start above settingsRev and later
		// be replaced by it.
		a.capabilities.capabilityRevision++
		a.capabilities.revocationRevision++
	}

	// model
	if binding != nil {
		a.applyBindingLocked(*binding)
	}

	a.sequences.settingsRev = revision
	routeCfg := cloneConfig(a.services.cfg)
	a.mu.Unlock()

	if binding != nil {
		binding.register(a.services.models, routeCfg)
	}
	var policy *permissions.Policy
	if permChanged {
		policy = &permissions.Policy{
			AlwaysAllow: cloneStringSlice(target.AlwaysAllow),
			AlwaysDeny:  cloneStringSlice(target.AlwaysDeny),
		}
	}
	if permChanged || sandboxChanged {
		a.syncSettingsPolicy(mode, policy)
	} else if modelChanged {
		a.syncHookContext()
	}
	if modelChanged {
		a.emit(protocol.EventView{Kind: protocol.EventStateChanged, Text: "model:" + binding.model})
		a.emitStatus("model switched to %s", binding.model)
	}
	if permChanged {
		a.emit(protocol.EventView{Kind: protocol.EventStateChanged, PermissionMode: string(mode)})
		a.emitStatus("permission policy updated")
	}
	if sandboxChanged {
		a.emit(protocol.EventView{Kind: protocol.EventStateChanged})
		a.emitStatus("sandbox policy updated (read/write roots: %d, read-only roots: %d)",
			len(target.AdditionalDirectories), len(target.AdditionalReadOnlyDirectories))
	}
	a.publishState()
}

// syncSettingsPolicy publishes authorization state after the settings mutation.
// Callers hold settingsCommitMu, but not a.mu. A nil policy preserves rules
// when only the execution mode or sandbox changed.
func (a *Agent) syncSettingsPolicy(mode permissions.Mode, policy *permissions.Policy) {
	a.services.perms.SetMode(mode)
	if policy != nil {
		a.services.perms.SetPolicy(*policy)
	}
	a.syncHookContext()
}

func cloneStringSlice(src []string) []string {
	if src == nil {
		return nil
	}
	return append([]string(nil), src...)
}

func equalStringSlice(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
