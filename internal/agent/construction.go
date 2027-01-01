package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	agentcoding "ccdp/internal/agent/coding"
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
	"ccdp/internal/skills"
	"ccdp/internal/tools"
)

// New creates an agent with the given config and channels. The extension host
// is set up here: a domain event bus, scoped tools, model routing and hooks.
// Built-in tools and the default provider are registered directly.
func New(cfg *config.Config) (*Agent, error) {
	return newAgent(cfg, nil)
}

// NewWithOptions constructs the shared runtime used by child and guardian
// sessions. The effective configuration and provider/permission snapshots are
// copied at this boundary; no child may observe later parent mutations.
func NewWithOptions(cfg *config.Config, opts Options) (*Agent, error) {
	if cfg == nil {
		return nil, fmt.Errorf("agent: config is required")
	}
	if err := validateAgentOptions(opts); err != nil {
		return nil, err
	}
	if !opts.EffectiveConfigFrozen {
		return nil, fmt.Errorf("agent: child effective config must be frozen")
	}
	return newAgentWithOptions(cfg, nil, opts)
}

// newAgent is the one construction path for both fresh sessions and an
// explicit resume. A normal New call must never attach an empty in-memory
// projection to an existing log; callers must use Resume (which supplies the
// restored projection) so execution always starts from durable history.
func newAgent(cfg *config.Config, initial *archive.Snapshot) (*Agent, error) {
	return newAgentWithOptions(cfg, initial, Options{})
}

func validateAgentOptions(opts Options) error {
	switch opts.Purpose {
	case "", childPurposeTask, childPurposeGuardian, childPurposeReview:
		// Valid purposes are intentionally closed: silently treating an unknown
		// purpose as an ordinary task would weaken its execution policy.
	default:
		return fmt.Errorf("agent: unknown child purpose %q", opts.Purpose)
	}
	if agentOptionsRequireIsolation(opts) && !opts.EffectiveConfigFrozen {
		return fmt.Errorf("agent: isolated options require a frozen effective config")
	}
	return nil
}

func agentOptionsRequireIsolation(opts Options) bool {
	return opts.Purpose != "" || opts.AllowedTools != nil || opts.NonInteractive || opts.ParentSessionID != ""
}

// newAgentWithOptions is the shared construction path for the main session,
// compact/fork helpers, and child/guardian sessions. It is the only place
// that creates an Agent, so provider, permissions, lifecycle hooks, and child
// hard-policy state cannot diverge across those runtimes.
func newAgentWithOptions(cfg *config.Config, initial *archive.Snapshot, opts Options) (*Agent, error) {
	if cfg == nil {
		return nil, fmt.Errorf("agent: config is required")
	}
	if err := validateAgentOptions(opts); err != nil {
		return nil, err
	}
	baseCfg := cloneConfig(cfg)
	if opts.Purpose == "" {
		baseCfg.ExecutorID = ""
	}
	isolated := agentOptionsRequireIsolation(opts)
	effectiveCfg, err := buildEffectiveConfig(baseCfg, initial, isolated, opts)
	if err != nil {
		return nil, err
	}
	// A restored session's memory switch must survive later reload
	// candidates, which are rebuilt from the launch baseline.
	baseCfg.EnableProjectMemory = effectiveCfg.EnableProjectMemory
	baseCfg.MemoryReadOnly, baseCfg.MemoryHistory = effectiveCfg.MemoryReadOnly, effectiveCfg.MemoryHistory
	cfg = &effectiveCfg
	if err := validateResumeSession(cfg, initial); err != nil {
		return nil, err
	}

	rootParent := opts.RootContext
	if rootParent == nil {
		rootParent = context.Background()
	}
	if err := rootParent.Err(); err != nil {
		return nil, err
	}
	rootCtx, rootCancel := context.WithCancel(rootParent)

	// Domain registries and provider bindings.
	host, err := buildExtensionRegistries(cfg, opts, rootCancel)
	if err != nil {
		return nil, err
	}

	// Custom external tools (config "tools"): register under a "custom" scope
	// and remember their permission overrides.
	customPerms := map[string]string{}
	for _, spec := range cfg.Tools {
		name := strings.TrimSpace(spec.Name)
		if name == "" || strings.TrimSpace(spec.Command) == "" {
			continue
		}
		host.registry.RegisterIn("custom", tools.NewCommandTool(name, spec.Description, spec.Command, spec.InputSchema))
		customPerms[name] = strings.ToLower(spec.Permission)
	}

	sid := newSessionID()
	if cfg.SessionID != "" {
		sid = cfg.SessionID
	}
	createdAt := time.Now().UTC()
	if initial != nil && !initial.CreatedAt.IsZero() {
		createdAt = initial.CreatedAt
	}

	a := &Agent{
		services: sessionServices{
			baseCfg:  baseCfg,
			registry: host.registry,
			mcp:      mcp.NewManager(),
			perms:    cfg.PermManager(),
			models:   host.models,
			cfg:      cfg,
		},
		conversation: conversationState{
			sessionID: sid,
			createdAt: createdAt,
		},
		discovery: toolDiscoveryData{
			customPerms: customPerms,
			deferTools:  map[string]bool{},
			discovered:  map[string]bool{},
		},
		decisions:    approvalState{approvalCache: map[string]bool{}},
		capabilities: capabilityState{capabilityGrants: map[string]protocol.CapabilityRequest{}},
		modelsState: modelState{
			primaryBinding:  host.primaryBinding,
			fallbackBinding: host.fallbackBinding,
			configuredModel: baseCfg.Model,
		},
		inbox: dedupState{
			commands:         make(map[protocol.CommandID]seenCommand),
			inputs:           make(map[protocol.InputID]seenInput),
			inputAttachments: make(map[protocol.InputID]frozenInputAttachments),
		},
		sequences: seqState{
			settingsRev:    1,
			contextRev:     1,
			catalogVersion: 1,
		},
		owner: newSessionOwner(),
		lifecycle: sessionLifecycle{
			rootCtx:    rootCtx,
			rootCancel: rootCancel,
			closeDone:  make(chan struct{}),
			phase:      protocol.PhaseIdle,
		},
	}
	if cfg.NoSessionPersistence && opts.memoryCoding != nil {
		a.services.coding = agentcoding.New(codingHostAdapter{a: a}, opts.memoryCoding.Clone(), sid)
	}
	if err := a.finalizeConstruction(initial, opts, isolated, rootCancel); err != nil {
		return nil, err
	}
	a.lifecycle.constructionComplete = true
	a.startMemoryHistoryWorker()
	return a, nil
}

// abortConstruction is the single teardown path for a construction that must
// return an error. It unwinds resources in acquisition order; closeWriter is
// false only when the session writer never opened, so it must not be closed.
func (a *Agent) abortConstruction(rootCancel context.CancelFunc, closeWriter bool) {
	if closeWriter {
		_ = a.closePersistence()
	}
	rootCancel()
	if a.services.resources != nil {
		_ = a.services.resources.Close()
	}
	if a.services.mcp != nil {
		a.services.mcp.Close()
	}
}

// finalizeConstruction turns the freshly-built Agent literal into a fully
// initialized runtime: session lineage, durable snapshot replay, persistence,
// execution mode, session services, tool discovery, and the supervisor.
func (a *Agent) finalizeConstruction(initial *archive.Snapshot, opts Options, isolated bool, rootCancel context.CancelFunc) error {
	a.applySessionLineage(opts, isolated)
	a.applyInitialSnapshot(initial)
	if err := a.acquirePersistence(initial, opts, rootCancel); err != nil {
		return err
	}
	if err := a.replayOwnedStore(initial, opts, rootCancel); err != nil {
		return err
	}
	if err := a.startSessionServices(rootCancel, isolated, opts.InheritedCapabilities, opts.ExecutionGuard); err != nil {
		return err
	}
	a.finalizeToolsAndSkills(isolated)
	if err := a.openTraceAndSupervisor(opts); err != nil {
		a.abortConstruction(rootCancel, true)
		return err
	}
	if initial != nil && a.conversation.durable.Goal != nil {
		if err := a.recoverGoalAccounting(); err != nil {
			a.abortConstruction(rootCancel, true)
			return err
		}
		if err := a.restoreGoal(); err != nil {
			a.abortConstruction(rootCancel, true)
			return err
		}
	}
	return nil
}

// applySessionLineage records child/parent identity and the child hard-policy
// state derived from options.
func (a *Agent) applySessionLineage(opts Options, isolated bool) {
	a.goal.owner, a.goal.ownerID = opts.goalOwner, opts.goalOwnerID
	if opts.Permissions != nil {
		a.services.perms = opts.Permissions.Clone()
	}
	a.children.childSlots = newChildSlots(a.services.cfg.MaxConcurrentAgents)
	a.children.guardianSlots = newChildSlots(1)
	if isolated {
		a.children.childState = &childRuntimeState{
			readOnlyWorkspace: opts.ReadOnlyWorkspace,
			purpose:           opts.Purpose,
			nonInteractive:    opts.NonInteractive,
			allowed:           cloneChildAllowed(opts.AllowedTools),
			access:            opts.access,
		}
	}
}

// applyInitialSnapshot restores history, pending inbox and usage from a resume
// snapshot so the runner can continue where the prior session left off.
func (a *Agent) applyInitialSnapshot(initial *archive.Snapshot) {
	if initial == nil {
		return
	}

	for id, attachments := range initial.PendingAttachments {
		a.inbox.inputAttachments[protocol.InputID(id)] = frozenInputAttachments{Attachments: messages.CloneImageAttachments(attachments), Frozen: true}
	}
	a.sequences.turnSeq, a.sequences.stepSeq = initial.TurnSeq, initial.StepSeq
}

// acquirePersistence sets up the resources container, the active model
// binding, and the checkpoint/persistence stores, then opens the session
// writer for the fresh or resume path.
func (a *Agent) acquirePersistence(initial *archive.Snapshot, opts Options, rootCancel context.CancelFunc) error {
	resourceDir := filepath.Join(a.services.cfg.SessionDir, a.conversation.sessionID)
	if a.services.cfg.NoSessionPersistence {
		resourceDir = ""
	}
	a.services.resources = tools.NewResourcesWithContext(a.conversation.sessionID, resourceDir, a.lifecycle.rootCtx, a.services.cfg.ExecutorID, a.services.cfg.RuntimeRoot)
	a.modelsState.activeBinding = a.modelsState.primaryBinding
	parentID := opts.ParentSessionID
	if initial != nil && initial.ParentID != "" {
		parentID = initial.ParentID
	}
	openErr := error(nil)
	if initial == nil && a.services.cfg.SessionID != "" {
		openErr = a.openPersistenceMode(true, parentID, opts.journalBackend)
	} else {
		openErr = a.openPersistenceMode(false, parentID, opts.journalBackend)
	}
	if openErr != nil {
		a.abortConstruction(rootCancel, false)
		return openErr
	}
	return nil
}

// replayOwnedStore replays the now-owned durable log once more so a concurrent
// writer cannot leave a stale history/inbox projection at startup. It also
// restores input deduplication before new commands are admitted.
func (a *Agent) replayOwnedStore(initial *archive.Snapshot, opts Options, rootCancel context.CancelFunc) error {
	if initial == nil {
		return nil
	}
	if p := a.persistenceHandle(); p != nil {
		replayErr := error(nil)
		if len(opts.memoryResume) > 0 {
			replayErr = p.RestoreMemoryRun(opts.memoryResume, opts.memoryBlobs)
			a.views.transcript = p.TranscriptView()
		} else {
			replayErr = p.populateMemoryResume(initial)
		}
		if replayErr != nil {
			a.abortConstruction(rootCancel, true)
			return replayErr
		}
		owned, replayErr := archive.FromStore(p, a.conversation.sessionID)
		if replayErr != nil {
			a.abortConstruction(rootCancel, true)
			return replayErr
		}
		if owned != nil {
			if _, err := usageFromSession(owned.Usage); err != nil {
				a.abortConstruction(rootCancel, true)
				return err
			}
			modelChanged := owned.Model != "" && owned.Model != a.services.cfg.Model
			if modelChanged && owned.Model == initial.Model && a.services.cfg.ValidateModelSelection(owned.Model) != nil {
				// Resume intentionally selected the current default for a retired model.
				modelChanged = false
			}
			if modelChanged || (owned.Workspace != "" && owned.Workspace != a.services.cfg.Workspace) {
				a.abortConstruction(rootCancel, true)
				return fmt.Errorf("agent: session settings changed while opening %q; retry resume", a.conversation.sessionID)
			}
			a.mu.Lock()
			a.conversation.createdAt = owned.CreatedAt
			a.conversation.recoveryHistory = nil
			recovered := a.conversation.durable.Recovered()
			if !reflect.DeepEqual(recovered.History, a.conversation.durable.History) {
				a.conversation.recoveryHistory = recovered.History
				a.conversation.recoveryBase = len(a.conversation.durable.History)
			}
			a.inbox.inputAttachments = make(map[protocol.InputID]frozenInputAttachments)
			for id, attachments := range owned.PendingAttachments {
				a.inbox.inputAttachments[protocol.InputID(id)] = frozenInputAttachments{Attachments: messages.CloneImageAttachments(attachments), Frozen: true}
			}
			if owned.TurnSeq > a.sequences.turnSeq {
				a.sequences.turnSeq = owned.TurnSeq
			}
			if owned.StepSeq > a.sequences.stepSeq {
				a.sequences.stepSeq = owned.StepSeq
			}
			a.mu.Unlock()
		}
	}
	if err := a.recoverProcesses(); err != nil {
		a.abortConstruction(rootCancel, true)
		return err
	}
	if err := a.restoreInputDedup(); err != nil {
		a.abortConstruction(rootCancel, true)
		return err
	}
	return nil
}

// Options is the frozen input passed to the provider-owned child constructor.
// The config must already include all parent effective/project settings;
// child construction must not load settings again. ProviderRegistry and
// Permissions are snapshots/copies, never mutable parent handles. An
// AllowedTools nil map means the frozen registry may be used as-is, while a
// non-nil map (including empty) is an exact hard allowlist.
type Options struct {
	journalBackend        journal.BackendOptions
	goalOwner             goalAccountTarget
	goalOwnerID           string
	access                *childAccessCoordinator
	Supervisor            *SessionSupervisor
	RootContext           context.Context
	EffectiveConfigFrozen bool
	ProviderRegistry      *llm.ModelRegistry
	Permissions           *permissions.Manager
	NonInteractive        bool
	ReadOnlyWorkspace     bool
	AllowedTools          map[string]bool
	Purpose               string
	ParentSessionID       string
	InheritedCapabilities []protocol.CapabilityRequest
	ExecutionGuard        *sandbox.ExecutionGuard
	memoryCoding          *changes.Store
	memoryResume          []session.Record
	memoryBlobs           journal.ArtifactAccess
	memoryChildren        map[protocol.RunID]memoryRunRecords
}

// Resume restores an agent from a previously saved session snapshot.
func Resume(cfg *config.Config, snap *archive.Snapshot) (*Agent, error) {
	return resumeWithOptions(cfg, snap, Options{})
}

func resumeWithOptions(cfg *config.Config, snap *archive.Snapshot, opts Options) (*Agent, error) {
	if cfg == nil || snap == nil {
		return nil, fmt.Errorf("agent: resume config and snapshot are required")
	}
	if err := archive.ValidateID(snap.ID); err != nil {
		return nil, err
	}
	if snap.CreatedAt.IsZero() {
		copy := *snap
		copy.CreatedAt = time.Now().UTC()
		snap = &copy
	}
	if !cfg.NoSessionPersistence {
		if _, err := os.Stat(filepath.Join(cfg.SessionDir, snap.ID, "events.v1.jsonl")); err != nil {
			return nil, fmt.Errorf("agent: resume requires an existing JSONL session: %w", err)
		}
	}
	// Construct every session-scoped component with the restored id from the
	// start. This avoids creating hooks, traces and checkpoint stores under a
	// throwaway generated id before swapping to the snapshot.
	resumeCfg, err := ResolveResumeConfig(cfg, snap)
	if err != nil {
		return nil, err
	}
	// Import complete facts and blobs; a display snapshot cannot preserve
	// input identities, frozen attachments, or request accounting.
	if resumeCfg.NoSessionPersistence && len(snap.Records) > 0 {
		opts.memoryBlobs, err = copyMemoryArtifacts(snap.Records, snap.Artifacts)
		if err != nil {
			return nil, fmt.Errorf("import session %s artifacts: %w", snap.ID, err)
		}
		opts.memoryResume = snap.Records
	}
	opts.EffectiveConfigFrozen = true
	a, err := newAgentWithOptions(&resumeCfg, snap, opts)
	if err != nil {
		return nil, err
	}
	if len(snap.PendingInputs) > 0 {
		pendingCount := len(snap.PendingInputs)
		a.emitStatus("%d queued message(s) restored — they will run after the next turn", pendingCount)
	}

	// Refresh mutable hook state, then re-discover deferred tools recorded in
	// the restored trace.
	a.syncHookContext()
	a.restoreDiscoveredFromStore()
	return a, nil
}

// ResolveResumeConfig prepares the effective boundary without starting any
// executable services. Applications can obtain consent before Resume.
func ResolveResumeConfig(cfg *config.Config, snap *archive.Snapshot) (config.Config, error) {
	if cfg == nil || snap == nil {
		return config.Config{}, fmt.Errorf("agent: resume config and snapshot are required")
	}
	resolved := cfg.Clone()
	resolved.SessionID = snap.ID
	if snap.Workspace != "" {
		abs, err := filepath.Abs(snap.Workspace)
		if err != nil {
			return resolved, err
		}
		st, err := os.Stat(abs)
		if err != nil || !st.IsDir() {
			return resolved, fmt.Errorf("agent: restore workspace is not a directory: %s", abs)
		}
		resolved.Workspace = abs
	}
	if snap.Model != "" && cfg.SourceOf("model") != config.SourceCLI && cfg.SourceOf("model") != config.SourceEnvironment && cfg.ValidateModelSelection(snap.Model) == nil {
		resolved.Model = snap.Model
	}
	return buildEffectiveConfig(resolved, snap, false, Options{})
}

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
	registry *tools.Registry
	models   *llm.ModelRegistry
	// primaryBinding is always resolved; fallbackBinding is the zero binding when
	// no fallback model is configured or when it could not be resolved.
	primaryBinding  modelBinding
	fallbackBinding modelBinding
}

// buildExtensionRegistries registers built-ins and resolves provider bindings.
func buildExtensionRegistries(cfg *config.Config, opts Options, rootCancel context.CancelFunc) (*extensionRegistries, error) {
	registry := tools.NewRegistry()
	models := llm.NewModelRegistry()
	if opts.ProviderRegistry != nil {
		models = opts.ProviderRegistry.Clone()
	}
	primaryBinding, resolveErr := providerBinding(*cfg, models, cfg.Model, 1)
	if resolveErr != nil {
		rootCancel()
		return nil, resolveErr
	}
	tools.RegisterBuiltins(registry, cfg.WebToolsEnabled())
	if len(cfg.LanguageServers) == 0 {
		registry.Unregister("builtin", "CodeNavigate")
	}
	// Resolve the fallback now, but only activate it after a transient failure.
	var fallbackBinding modelBinding
	if cfg.FallbackModel != "" {
		// An unresolvable fallback stays unavailable rather than failing
		// construction, matching the primary provider remaining usable.
		fallbackBinding, _ = providerBinding(*cfg, models, cfg.FallbackModel, 1)
	}
	return &extensionRegistries{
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
	a.services.registry.RegisterIn("builtin", &readMemoryTool{})
	a.services.registry.RegisterIn("builtin", &updateMemoryTool{})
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
	return a.rootContext().Err()
}
