package agent

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"

	"ccdp/internal/codemode"
	"ccdp/internal/config"
	"ccdp/internal/mcp"
	"ccdp/internal/permissions"
	"ccdp/internal/protocol"
	"ccdp/internal/sandbox"
	"ccdp/internal/session"
	"ccdp/internal/tools"
)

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
		a.services.models.Register(binding.client)
		a.services.models.RouteDefault(binding.model, binding.client.Name(),
			binding.httpBinding(candidate.cfg.ResolveProvider(binding.model).APIKey))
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
	if candidate.workspaceChange {
		a.services.baseCfg.Workspace = candidate.cfg.Workspace
	}
	if binding.client != nil {
		a.modelsState.usedFallback = false
		a.modelsState.activeBinding = binding
		a.services.client = binding.client
		a.modelsState.primaryBinding = binding
		a.modelsState.activeModel = binding.model
	}
	a.services.sandbox = candidate.sandbox
	if candidate.freshScratch != "" && a.services.resources != nil {
		a.services.resources.ReplaceScratch(candidate.freshScratch)
	}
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
	levels := cfg.ReasoningEffortsFor(model)
	if len(levels) != 0 && !cfg.SupportsReasoningEffort(model, cfg.ReasoningEffortFor(model)) {
		cfg.ReasoningEffort = config.DefaultReasoningEffort
		if !slices.Contains(levels, cfg.ReasoningEffort) {
			cfg.ReasoningEffort = levels[0]
		}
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
	a.configuredModel, a.modelsState.fallbackBinding = saved.Model, fallback
	a.sequences.settingsRev = nextRevision
	a.mu.Unlock()
	a.registerBindingRoutes(binding, cfg)
	if updateMode {
		a.syncSettingsPolicy(mode, nil)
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
	store := a.services.trustStore
	a.mu.Unlock()
	if store == nil {
		store = config.DefaultTrustStore()
	}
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
	store := a.services.trustStore
	a.mu.Unlock()
	if store == nil {
		store = config.DefaultTrustStore()
	}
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
		target.NetworkAccess = p.NetworkAccess
		target.LocalDevelopmentNetwork = p.LocalDevelopmentNetwork
		target.AdditionalDirectories = cloneStringSlice(p.AdditionalDirectories)
		target.AdditionalReadOnlyDirectories = cloneStringSlice(p.AdditionalReadOnlyDirectories)
		target.DisallowedDirectories = cloneStringSlice(p.DisallowedDirectories)
		return nil
	}, owned...)
}

func (a *Agent) setWorkspaceContext(ctx context.Context, abs string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}
	info, err := os.Stat(abs)
	if err != nil {
		return fmt.Errorf("workspace: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("workspace is not a directory: %s", abs)
	}
	candidate, err := a.prepareSettingsCandidate(abs)
	if err != nil {
		return err
	}
	candidate.workspaceChange = true
	return a.commitSettingsCandidateContext(ctx, candidate)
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
