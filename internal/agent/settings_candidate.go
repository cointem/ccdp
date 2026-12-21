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

	"ccdp/internal/config"
	"ccdp/internal/execution"
	"ccdp/internal/hooks"
	"ccdp/internal/mcp"
	"ccdp/internal/permissions"
	"ccdp/internal/plugin"
	"ccdp/internal/protocol"
	"ccdp/internal/sandbox"
	"ccdp/internal/session"
	"ccdp/internal/tools"
)

type settingsCandidate struct {
	workspaceChange bool
	freshScratch    string
	cfg             config.Config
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
	store := a.services.trustStore
	active := a.modelsState.activeBinding
	var models *plugin.ModelRegistry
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
	if store == nil {
		store = config.DefaultTrustStore()
	}
	base.Workspace = workspace
	project, err := config.LoadProjectSettingsTrusted(workspace, store)
	if err != nil {
		return nil, err
	}
	effective := base
	config.ApplyProjectSettings(&effective, &project)
	effective.Workspace = workspace
	// Reload/cd are workspace/config mutations, not model-selection commands.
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
	independentWorkspace := candidate.workspaceChange && a.services.sandbox != nil && !samePath(a.services.sandbox.Workspace, candidate.cfg.Workspace)
	if a.capabilities.capabilityRevoking && !independentWorkspace {
		a.mu.Unlock()
		return fmt.Errorf("sandbox capability revocation is in progress")
	}
	oldCfg := a.services.cfg.Clone()
	oldSandbox := a.services.sandbox
	sandboxPolicyChanged := oldCfg.Workspace != candidate.cfg.Workspace || oldCfg.NetworkProxy != candidate.cfg.NetworkProxy || oldCfg.NetworkAccess != candidate.cfg.NetworkAccess || oldCfg.LocalDevelopmentNetwork != candidate.cfg.LocalDevelopmentNetwork ||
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
	defer func() {
		if !policyPublished && candidate.freshScratch != "" {
			_ = os.RemoveAll(filepath.Dir(candidate.freshScratch))
		}
	}()
	if policyTightened {
		// Tightening always invalidates and joins old work. The sticky witness
		// controls whether success can be confirmed, not whether this protocol
		// runs at all.
		a.settingsCommitMu.Unlock()
		scope, err := a.requestQuiescence(ctx, false, independentWorkspace)
		if err == nil {
			err = scope.drain()
		}
		a.settingsCommitMu.Lock()
		if err != nil && !(independentWorkspace && scope != nil && scope.managedStopped && execution.CheckEnvironment(candidate.sandbox) == nil) {
			return fmt.Errorf("sandbox settings change cannot be confirmed because old-policy descendants may remain: %w", err)
		}
		if independentWorkspace && oldSandbox.ExternalExecutionPossible() {
			// An independent workspace must not reuse caches writable by an
			// old detached descendant. Retain old logs for Process.read, but
			// deny direct access and prepare a fresh scratch before MCP starts.
			fresh, prepareErr := a.services.resources.NewScratch()
			if prepareErr != nil {
				return prepareErr
			}
			candidate.freshScratch = fresh
			for _, root := range candidate.sandbox.ScratchDirs {
				candidate.sandbox.DisallowedDirs = append(candidate.sandbox.DisallowedDirs, root)
			}
			candidate.sandbox.ScratchDirs = nil
			candidate.sandbox.AddScratchDir(fresh)
			candidate.sandbox.AddReadOnlyDir(filepath.Join(filepath.Dir(fresh), "logs"))
			candidate.sandbox.AddArtifactRoot(filepath.Join(filepath.Dir(fresh), "logs"))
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
// currently active provider binding for model identity: reload/cd do not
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
		binding = a.modelsState.activeBinding
	}
	if binding.model != "" {
		settings.Model = binding.model
		settings.Provider = binding.provider
		settings.Endpoint, _ = sanitizeRequestEndpoint(binding.endpoint)
	}
	settings.PermissionPolicy = string(candidate.mode)
	settings.AlwaysAllow = append([]string(nil), candidate.cfg.AlwaysAllow...)
	settings.AlwaysDeny = append([]string(nil), candidate.cfg.AlwaysDeny...)
	settings.NetworkAccess = candidate.cfg.NetworkAccess
	settings.LocalDevelopmentNetwork = candidate.cfg.LocalDevelopmentNetwork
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
	models         *plugin.ModelRegistry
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

func (a *Agent) beginSandboxQuiescence(ownerCtx context.Context, closeMCP bool, allowPending ...bool) (*sandboxQuiescence, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.capabilities.capabilityRevoking && (len(allowPending) == 0 || !allowPending[0]) {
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
		if err := scope.supervisor.revokeCapabilities(ctx); err != nil {
			stopErr = errors.Join(stopErr, fmt.Errorf("stop descendant sessions: %w", err))
		}
	}
	if err := waitGroupContext(ctx, scope.turn); err != nil {
		stopErr = errors.Join(stopErr, fmt.Errorf("wait for active turn: %w", err))
	}
	if err := waitGroupContext(ctx, scope.operations); err != nil {
		stopErr = errors.Join(stopErr, fmt.Errorf("wait for active runtime operations: %w", err))
	}
	if scope.resources != nil {
		scope.resources.RetireFileWorkers()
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
	case protocol.CommandSetModel, protocol.CommandSetGeneration, protocol.CommandSetPermissionPolicy, protocol.CommandSetSandboxPolicy, protocol.CommandRevokeCapabilities, protocol.CommandReloadSettings, protocol.CommandSetWorkspace, protocol.CommandTrustProject, protocol.CommandProjectMemory:
		return true
	default:
		return false
	}
}
