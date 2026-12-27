package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"ccdp/internal/codemode"
	"ccdp/internal/config"
	"ccdp/internal/events"
	"ccdp/internal/hooks"
	"ccdp/internal/mcp"
	"ccdp/internal/permissions"
	"ccdp/internal/plugin"
	"ccdp/internal/protocol"
	"ccdp/internal/sandbox"
	"ccdp/internal/session"
	"ccdp/internal/session/archive"
	"ccdp/internal/skills"
	"ccdp/internal/tools"
)

// applySessionSettingsToConfig restores credential-free settings under the
// current process configuration's authorization ceiling. Prior session
// settings may tighten today's baseline, but cannot restore network or
// directory access that the current configuration no longer authorizes.
func applySessionSettingsToConfig(cfg *config.Config, settings session.Settings) {
	if cfg == nil {
		return
	}
	launchOverride := func(field string) bool {
		source := cfg.SourceOf(field)
		return source == config.SourceCLI || source == config.SourceEnvironment
	}
	if settings.Workspace != "" {
		cfg.Workspace = settings.Workspace
	}
	if !launchOverride("enable_project_memory") {
		cfg.EnableProjectMemory = settings.ProjectMemoryEnabled
	}
	if !launchOverride("memory_read_only") {
		cfg.MemoryReadOnly = settings.MemoryReadOnly
	}
	if !launchOverride("memory_history") {
		cfg.MemoryHistory = settings.MemoryHistory
	}
	if settings.Model != "" && !launchOverride("model") && cfg.ValidateModelSelection(settings.Model) == nil {
		cfg.Model = settings.Model
	}
	// settings.Endpoint is a record of which endpoint served the previous
	// request — possibly a provider-scoped or plugin endpoint — not a runtime
	// setting. Applying it to cfg.BaseURL would authenticate the top-level
	// credential against another provider's server, so the resumed binding is
	// always re-derived from the model plus the current config.
	if settings.PermissionPolicy == string(permissions.ModeManual) && !launchOverride("permission_mode") {
		cfg.PermissionMode = string(permissions.ModeManual)
	}
	if settings.AlwaysAllow != nil && !launchOverride("always_allow") {
		var allowed []string
		for _, rule := range cfg.AlwaysAllow {
			if slices.Contains(settings.AlwaysAllow, rule) {
				allowed = append(allowed, rule)
			}
		}
		cfg.AlwaysAllow = allowed
	}
	if settings.AlwaysDeny != nil {
		for _, rule := range settings.AlwaysDeny {
			if !slices.Contains(cfg.AlwaysDeny, rule) {
				cfg.AlwaysDeny = append(cfg.AlwaysDeny, rule)
			}
		}
	}
	if settings.AdditionalDirectories != nil {
		cfg.AdditionalDirectories = intersectSandboxDirectories(cfg.AdditionalDirectories, settings.AdditionalDirectories)
	}
	if settings.AdditionalReadOnlyDirectories != nil {
		cfg.AdditionalReadOnlyDirectories = intersectSandboxDirectories(cfg.AdditionalReadOnlyDirectories, settings.AdditionalReadOnlyDirectories)
	}
	if settings.DisallowedDirectories != nil {
		cfg.DisallowedDirectories = appendUniqueSandboxDirectories(cfg.DisallowedDirectories, settings.DisallowedDirectories)
	}
	if settings.ContextWindow > 0 && !launchOverride("context_window") {
		cfg.ContextWindow = settings.ContextWindow
	}
	if settings.CompactThreshold > 0 && !launchOverride("compact_threshold") {
		cfg.CompactThreshold = settings.CompactThreshold
	}
	if settings.MaxResultSizeBytes > 0 && !launchOverride("max_result_size_bytes") {
		cfg.MaxResultSizeBytes = settings.MaxResultSizeBytes
	}
	if settings.MaxTurns > 0 && !launchOverride("max_turns") {
		cfg.MaxTurns = settings.MaxTurns
	}
	if settings.GenerationOptionsSet {
		if !launchOverride("reasoning_effort") {
			cfg.ReasoningEffort = settings.ReasoningEffort
		}
		if !launchOverride("verbosity") {
			cfg.Verbosity = settings.Verbosity
		}
	}
	if settings.MaxToolOutputBytesPerTurn > 0 && !launchOverride("max_tool_output_bytes_per_turn") {
		cfg.MaxToolOutputBytesPerTurn = settings.MaxToolOutputBytesPerTurn
	}
}

func intersectSandboxDirectories(current, saved []string) []string {
	allowed := make(map[string]string, len(current))
	for _, path := range current {
		if canonical := canonicalSandboxDirectory(path); canonical != "" {
			allowed[canonical] = path
		}
	}
	seen := make(map[string]bool, len(saved))
	result := make([]string, 0, len(saved))
	for _, path := range saved {
		canonical := canonicalSandboxDirectory(path)
		if currentPath, ok := allowed[canonical]; ok && !seen[canonical] {
			result = append(result, currentPath)
			seen[canonical] = true
		}
	}
	return result
}

func appendUniqueSandboxDirectories(left, right []string) []string {
	result := append([]string(nil), left...)
	seen := make(map[string]bool, len(left)+len(right))
	for _, path := range left {
		if canonical := canonicalSandboxDirectory(path); canonical != "" {
			seen[canonical] = true
		}
	}
	for _, path := range right {
		canonical := canonicalSandboxDirectory(path)
		if canonical != "" && !seen[canonical] {
			result = append(result, path)
			seen[canonical] = true
		}
	}
	return result
}

func canonicalSandboxDirectory(path string) string {
	if strings.TrimSpace(path) == "" {
		return ""
	}
	abs, err := filepath.Abs(filepath.Clean(path))
	if err != nil {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		abs = resolved
	}
	return filepath.Clean(abs)
}

// buildEffectiveConfig merges the base config with project settings and, for a
// resume, the durable session settings snapshot, then applies the isolation
// overrides for child/guardian sessions. It returns the validated config the
// runtime is built from.
func buildEffectiveConfig(base config.Config, initial *archive.Snapshot, isolated bool, opts Options) (config.Config, error) {
	trustStore := base.TrustStore
	if trustStore == nil {
		trustStore = config.DefaultTrustStore()
	}
	if !opts.EffectiveConfigFrozen {
		projectCfg, err := config.LoadProjectSettingsTrusted(base.Workspace, trustStore)
		if err != nil {
			return config.Config{}, err
		}
		config.ApplyProjectSettings(&base, &projectCfg)
	}
	base.TrustStore = trustStore
	if initial != nil && initial.Settings != nil {
		applySessionSettingsToConfig(&base, *initial.Settings)
	}
	if !isolated && !opts.EffectiveConfigFrozen {
		if err := base.ApplyProjectPermission(); err != nil {
			return config.Config{}, err
		}
	}
	if isolated {
		// Child and guardian sessions never inherit lifecycle side effects from
		// the parent. Their tool admission is enforced separately by
		// ChildToolGate, but startup hooks/MCP/memory must also be disabled so a
		// child cannot run arbitrary commands merely by being constructed.
		if isTaskChild(opts.Purpose) {
			// Preserve only the parent's prompt/tool decision hooks. The child
			// never receives SessionStart/End or SubagentStart/Stop hooks; those
			// lifecycle events belong to the owning runtime and are not replayed.
			base.Hooks = childDecisionHooks(base.Hooks)
		} else {
			base.Hooks = hooks.Config{}
		}
		base.MCPServers = map[string]mcp.ServerConfig{}
		base.EnableGuardian = config.BoolPtr(false)
		base.EnableProjectMemory = false
		if opts.Purpose == childPurposeGuardian {
			// Guardian's read-only gate is name based. Do not let a configured
			// custom command replace a built-in name such as Read and turn that
			// allowlisted name into arbitrary shell execution.
			base.Tools = nil
		}
	}
	if err := base.Validate(); err != nil {
		return config.Config{}, err
	}
	return base, nil
}

// validateResumeSession checks the restored session identity and, for a fresh
// session, guards against clobbering an existing durable log.
func validateResumeSession(cfg *config.Config, initial *archive.Snapshot) error {
	if cfg.SessionID != "" {
		if err := archive.ValidateID(cfg.SessionID); err != nil {
			return err
		}
	}
	if initial != nil {
		if _, err := usageFromSession(initial.Usage); err != nil {
			return err
		}
		if err := archive.ValidateID(initial.ID); err != nil {
			return err
		}
		if cfg.SessionID != initial.ID {
			return fmt.Errorf("agent: resume config session id %q does not match snapshot %q", cfg.SessionID, initial.ID)
		}
	}
	if initial == nil && !cfg.NoSessionPersistence && cfg.SessionID != "" {
		existingEvents := filepath.Join(cfg.SessionDir, cfg.SessionID, "events.v1.jsonl")
		if _, err := os.Stat(existingEvents); err == nil {
			return fmt.Errorf("agent: session %q already exists; use Resume", cfg.SessionID)
		} else if err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("agent: inspect session %q: %w", cfg.SessionID, err)
		}
	}
	return nil
}

// extensionRegistries aggregates the domain registries and the
// primary/fallback provider bindings produced before the Agent literal exists.
type extensionRegistries struct {
	bus      *events.Bus
	registry *tools.Registry
	models   *plugin.ModelRegistry
	// primaryBinding is always resolved; fallbackBinding is the zero binding when
	// no fallback model is configured or when it could not be resolved.
	primaryBinding  modelBinding
	fallbackBinding modelBinding
}

// buildExtensionRegistries registers built-ins and resolves provider bindings.
func buildExtensionRegistries(cfg *config.Config, opts Options, rootCancel context.CancelFunc) (*extensionRegistries, error) {
	bus := events.NewBus()
	registry := tools.NewRegistry()
	models := plugin.NewModelRegistry()
	if opts.ProviderRegistry != nil {
		models = opts.ProviderRegistry.Clone()
	}
	primaryBinding, resolveErr := providerBinding(*cfg, models, cfg.Model, 1)
	if resolveErr != nil {
		rootCancel()
		return nil, resolveErr
	}
	client := primaryBinding.client
	registry.SetChangeListener(func() {
		bus.Emit(events.TopicToolChange, events.ToolEvent{ToolName: ""})
	})
	tools.RegisterBuiltins(registry, cfg.WebToolsEnabled())
	if len(cfg.LanguageServers) == 0 {
		registry.Unregister("builtin", "CodeNavigate")
	}
	// Preserve explicit routes supplied by the parent or caller.
	if _, suppliedRoute := opts.ProviderRegistry.ResolveRoute(cfg.Model); !suppliedRoute {
		models.Register(client)
		models.RouteDefault(cfg.Model, client.Name(), primaryBinding.httpBinding(cfg.ResolveProvider(cfg.Model).APIKey))
	}

	// Fallback model (Claude's --fallback-model): built lazily, used only if
	// the primary model's stream fails.
	var fallbackBinding modelBinding
	if cfg.FallbackModel != "" {
		// An unresolvable fallback stays unavailable rather than failing
		// construction, matching the primary provider remaining usable.
		fallbackBinding, _ = providerBinding(*cfg, models, cfg.FallbackModel, 1)
	}
	return &extensionRegistries{
		bus:             bus,
		registry:        registry,
		models:          models,
		primaryBinding:  primaryBinding,
		fallbackBinding: fallbackBinding,
	}, nil
}

// startSessionServices launches the event worker and the sandbox/hooks/MCP
// stack. MCP startup and SessionStart run only after every configured server
// has completed its handshake, so a failed candidate never produces a visible
// hook side effect.
func (a *Agent) startSessionServices(rootCancel context.CancelFunc, isolated bool, inheritedCapabilities []protocol.CapabilityRequest, inheritedExecutionGuard *sandbox.ExecutionGuard) error {
	if a.services.cfg.CodeModeEnabled && codemode.Available {
		a.services.registry.RegisterIn("code", &tools.RunCodeTool{})
	}
	a.services.cfg.ExecutorID = a.services.resources.ExecutorID()
	a.services.baseCfg.ExecutorID = a.services.cfg.ExecutorID
	a.services.sandbox = a.services.cfg.Sandbox()
	a.services.sandbox.SetExecutionGuard(inheritedExecutionGuard)
	if a.services.resources != nil {
		if err := a.services.resources.CheckOpen(); err != nil {
			a.abortConstruction(rootCancel, true)
			return err
		}
		a.services.resources.BindSandbox(a.services.sandbox)
	}

	for _, capability := range inheritedCapabilities {
		if err := applyCapability(a.services.sandbox, capability); err != nil {
			return fmt.Errorf("inherit parent sandbox capability: %w", err)
		}
	}
	activeModel := a.modelsState.selected().model
	if activeModel == "" {
		activeModel = a.services.cfg.Model
	}
	supportsImages := a.services.cfg.SupportsImagesFor(activeModel)
	a.services.hooks = hooks.NewManager(a.services.cfg.Hooks, hooks.Options{
		SessionID:           a.conversation.sessionID,
		Workspace:           a.services.cfg.Workspace,
		Mode:                a.services.cfg.PermissionMode,
		Model:               activeModel,
		ModelSupportsImages: config.BoolPtr(supportsImages),
	})
	a.services.mcp.SetSandbox(a.services.sandbox)
	a.services.hooks.SetTranscript(a.services.cfg.SessionDir)
	if err := a.services.sandbox.CheckExecution(); err != nil {
		a.capabilities.capabilityRevoking = true
		a.emitStatus("%v", err)
	}
	if !isolated && !a.capabilities.capabilityRevoking {
		if err := a.services.mcp.StartChecked(a.lifecycle.rootCtx, a.services.cfg.RuntimeMCPServers()); err != nil {
			a.abortConstruction(rootCancel, true)
			return err
		}
		if err := a.services.mcp.RegisterTools(a.services.registry); err != nil {
			a.abortConstruction(rootCancel, true)
			return err
		}
		hookOut := a.runHookWithJournal(a.lifecycle.rootCtx, hooks.EventSessionStart, func(hctx context.Context) hooks.Output {
			return a.services.hooks.SessionStart(hctx)
		})
		if hookOut.SystemMessage != "" {
			a.emitStatus("%s", hookOut.SystemMessage)
		}
		if hookOut.Decision == hooks.DecisionDeny || hookOut.Decision == hooks.DecisionBlock || (hookOut.Continue != nil && !*hookOut.Continue) {
			a.abortConstruction(rootCancel, true)
			if err := a.persistenceFailure(); err != nil {
				return err
			}
			reason := hookOut.Reason
			if reason == "" {
				reason = "blocked by SessionStart hook"
			}
			return fmt.Errorf("session start hook: %s", reason)
		}
		if strings.TrimSpace(hookOut.AdditionalContext) != "" {
			if err := a.appendHistoryLockedForStep("", hookContextMessage(hookOut.AdditionalContext)); err != nil {
				a.abortConstruction(rootCancel, true)
				return err
			}
		}
	}
	return nil
}

// finalizeToolsAndSkills registers the built-in control tools, records the
// deferred (MCP + config custom) tools for on-demand discovery, and loads user
// and project skills.
func (a *Agent) finalizeToolsAndSkills(isolated bool) {
	a.services.registry.RegisterIn("builtin", tools.NewReadOutputTool())
	a.services.registry.RegisterIn("builtin", &readProjectMemoryTool{})
	a.services.registry.RegisterIn("builtin", &updateProjectMemoryTool{})
	a.services.registry.RegisterIn("builtin", &toolSearchTool{ag: a})
	a.services.registry.RegisterIn("builtin", &askUserQuestionTool{ag: a})
	// Final answers arrive automatically. The transcript reader is only
	// advertised when explicitly discovered for inspection.
	a.discovery.deferTools["ReadAgent"] = true
	for _, spec := range a.services.cfg.Tools {
		if name := strings.TrimSpace(spec.Name); name != "" {
			a.discovery.deferTools[name] = true
		}
	}
	a.services.skills = skills.NewStore()
	if !isolated {
		home, _ := os.UserHomeDir()
		// Step input loading reports any error before a provider request. Do
		// the initial scan with the same policy, leaving the store empty on
		// failure rather than caching unauthorized descriptions or bodies.
		_ = a.services.skills.LoadChecked(a.services.sandbox.ResolveRead, filepath.Join(home, ".ccdp", "skills"),
			filepath.Join(a.services.cfg.Workspace, ".ccdp", "skills"))
	}
}

// openTraceAndSupervisor opens the JSONL trace and attaches the session
// supervisor, then publishes the session-created lifecycle event.
func (a *Agent) openTraceAndSupervisor(opts Options) error {
	a.openTrace()
	a.services.hooks.SetTranscript(a.TracePath())
	a.streamEpoch = nextRuntimeID("stream")
	if opts.Supervisor != nil {
		a.services.supervisor = opts.Supervisor
	} else {
		a.services.supervisor = newSessionSupervisor(a, opts.memoryChildren)
		a.services.supervisorOwner = true
		if err := a.rootContext().Err(); err != nil {
			return err
		}
		if err := a.reconcileDescendantUsage(); err != nil {
			if a.rootContext().Err() != nil {
				return a.rootContext().Err()
			}
			a.emitStatus("token usage recovery incomplete: %v", err)
		}
	}
	a.emitSessionLifecycle(false)
	return a.rootContext().Err()
}

// emitSessionLifecycle publishes session events to observers.
func (a *Agent) emitSessionLifecycle(resumed bool) {
	if resumed {
		a.services.evbus.Emit(events.TopicSessionResumed, events.SessionEvent{ID: a.conversation.sessionID})
		return
	}
	a.services.evbus.Emit(events.TopicSessionCreated, events.SessionEvent{ID: a.conversation.sessionID, Workspace: a.services.cfg.Workspace})
}

// Catalog notifications carry no state: observers reread the versioned catalog.
// Coalescing them in one session-owned worker keeps plugin callbacks outside
// the owner and MCP/registry publication locks. Cancellation joins this worker
// before disposing the plugin host.
func (a *Agent) startCatalogNotifications() {
	changes := make(chan struct{}, 1)
	done := make(chan struct{})
	a.catalogNotificationsDone = done
	a.services.registry.SetChangeListener(func() {
		select {
		case changes <- struct{}{}:
		default:
		}
	})
	ctx, bus := a.lifecycle.rootCtx, a.services.evbus
	go func() {
		defer close(done)
		for {
			select {
			case <-ctx.Done():
				return
			case <-changes:
				if ctx.Err() != nil {
					return
				}
				bus.Emit(events.TopicToolChange, events.ToolEvent{})
			}
		}
	}()
}
