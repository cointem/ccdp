package agent

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"sync"
	"time"

	"ccdp/internal/config"
	"ccdp/internal/hooks"
	"ccdp/internal/jsonvalue"
	"ccdp/internal/llm"
	"ccdp/internal/mcp"
	"ccdp/internal/messages"
	"ccdp/internal/permissions"
	"ccdp/internal/protocol"
	"ccdp/internal/sandbox"
	"ccdp/internal/session"
	"ccdp/internal/session/replay"
	"ccdp/internal/sessionview"
	"ccdp/internal/skills"
	"ccdp/internal/tools"
)

// approvalState groups per-turn approval bookkeeping. Guarded by mu.
type approvalState struct {
	denialTurn        uint64
	denialKey         string
	denialRounds      int
	approvalCache     map[string]bool
	resourceDecisions map[string]approvalAnswer
	// Pending approval (guarded by mu).
	pendingQuestion   *protocol.QuestionRequest
	questionResp      chan protocol.AnswerQuestion
	pendingApproval   *protocol.ApprovalView
	approvalJournalID string // occurrence-scoped durable identity
	approvalResp      chan approvalAnswer
	approvalResolving bool
}

// modelState groups the primary + fallback model binding bookkeeping. Guarded
// by mu and frozen together at each step boundary.
type modelState struct {
	// primaryBinding and fallbackBinding each hold a complete provider identity
	// — client, endpoint, wire format and the config provider record that
	// produced them. Keeping them as whole bindings, rather than parallel
	// endpoint/kind fields, is what stops a model switch or fallback promotion
	// from pairing one provider's endpoint with another's wire format.
	primaryBinding  modelBinding
	fallbackBinding modelBinding
	usedFallback    bool
	// The active binding keeps model, endpoint/provider identity, and client as
	// one immutable unit, swapped atomically when a model change applies.
	activeBinding modelBinding
	// configuredModel is the launch/saved default model, independent of the
	// active selection, so switching models does not hide it from the picker.
	configuredModel string
}

func (s *modelState) setPrimary(binding modelBinding) {
	s.primaryBinding = binding
	s.activeBinding = binding
	s.usedFallback = false
}

// selected returns the user-selected primary binding, never a turn-scoped
// fallback override. Version stays monotonic across fallback transitions.
func (s *modelState) selected() modelBinding {
	b := s.activeBinding
	if s.primaryBinding.model != "" || s.primaryBinding.client != nil {
		b = s.primaryBinding
	}
	if s.activeBinding.version > b.version {
		b.version = s.activeBinding.version
	}
	return b
}

// activateFallback promotes the configured fallback binding for the rest of the
// current turn. It never falls back twice in one turn or to the same model.
func (s *modelState) activateFallback() (modelBinding, bool) {
	fallback := s.fallbackBinding
	if s.usedFallback || fallback.client == nil || fallback.model == s.activeBinding.model {
		return modelBinding{}, false
	}
	s.usedFallback = true
	fallback.version = s.activeBinding.version + 1
	s.activeBinding = fallback
	return fallback, true
}

// restorePrimary clears any turn-scoped fallback override without bumping
// binding version when the primary binding is already active.
func (s *modelState) restorePrimary() {
	wasFallback := s.usedFallback
	s.usedFallback = false
	primary := s.primaryBinding
	if primary.client == nil {
		return
	}
	if !wasFallback && s.activeBinding.model == primary.model && s.activeBinding.client == primary.client {
		return
	}
	primary.version = s.activeBinding.version + 1
	s.activeBinding = primary
}

// seqState groups the monotonic revision/sequence counters (guarded by mu).
type seqState struct {
	settingsRev    uint64
	contextRev     uint64
	catalogVersion uint64
	turnSeq        uint64
	stepSeq        uint64
	logSeq         uint64
}

type seenCommand struct {
	digest     string
	receipt    protocol.Receipt
	hasReceipt bool
}

type seenInput struct {
	digest  string
	receipt protocol.Receipt
}

// dedupState groups the protocol command/input dedup indexes and wake signal (guarded by mu).
type dedupState struct {
	agentActivity    chan struct{}
	commands         map[protocol.CommandID]seenCommand
	inputs           map[protocol.InputID]seenInput
	inputAttachments map[protocol.InputID]frozenInputAttachments
}

// viewState holds snapshot/projection caches, transcript, hub, and stream coalescing state.
// Guarded by mu; hub and publication consumption belong exclusively to the session owner.
type viewState struct {
	hub                 *sessionview.Hub // owner access only
	transcript          *sessionview.Transcript
	projection          snapshotProjection
	toolsTokensEstimate int
	historyTokenCache   struct {
		first  *messages.Message
		prefix []int
	}
	deferToolEvents       bool
	deferredToolEvents    []protocol.EventView
	statePending          bool
	pendingViews          []protocol.Update
	streamTimerGeneration uint64
	publicationsLost      bool
	streamTimer           *time.Timer
	streamQueue           sessionview.StreamQueue
}

// sessionServices holds the long-lived dependencies owned by the runtime.
type sessionServices struct {
	supervisor      *SessionSupervisor
	supervisorOwner bool
	cfg             *config.Config
	baseCfg         config.Config // user/CLI config before workspace overrides
	registry        *tools.Registry
	perms           *permissions.Manager
	hooks           *hooks.Manager
	sandbox         *sandbox.Sandbox
	models          *llm.ModelRegistry
	mcp             *mcp.Manager
	skills          *skills.Store
	coding          *codingState
	resources       *tools.Resources
	// persistence is the sole business-fact writer for this session.
	persistence    *sessionPersistence
	persistenceErr error
}

func (a *Agent) trustStoreLocked() *config.TrustStore {
	if a.services.cfg != nil && a.services.cfg.TrustStore != nil {
		return a.services.cfg.TrustStore
	}
	return config.DefaultTrustStore()
}

// childRuntimeBindings holds the child-runtime hard-policy boundary and supervision state.
type childRuntimeBindings struct {
	childState    *childRuntimeState
	childSlots    *childSlots
	guardianSlots *childSlots
	childStep     *childStepSnapshot
	finalization  *childFinalization // admission shares the close boundary under mu
	attention     map[protocol.SessionID]string
}

// conversationState groups session identity, durable history, and counters (guarded by mu where documented).
type conversationState struct {
	durable         replay.State
	recoveryBase    int
	recoveryLength  int
	recoveryView    []messages.Message
	recoveryHistory []messages.Message // synthetic recovery view, discarded at the next history commit
	sessionID       string
	// createdAt fixes the session creation timestamp (also used for the
	// environment "Date" so the system prompt prefix stays cache-stable).
	createdAt time.Time
	toolUses  int
	// modelSwitchMsg is injected into the next request's system prompt after a
	// model switch (Codex's ModelSwitchInstructions), then cleared.
	modelSwitchMsg string
}

// goalState groups active goal ownership and per-turn goal accounting (guarded by mu).
type goalState struct {
	owner             goalAccountTarget
	ownerID           string
	turnID            string
	stepID            string
	turnCalls         int
	emptyTurns        int
	turnSucceededTool bool
	turnFailedExec    bool
	execFailureTurns  int
}

// memoryState groups in-memory session retention and background history extraction state.
type memoryState struct {
	sessions         *memorySessionCatalog
	historyDone      chan struct{}
	historyCancel    context.CancelFunc
	historyAutomatic bool
	historyRunning   bool
	historyAttempt   time.Time
}

// diagnosticTrace owns the append-only diagnostics stream file.
type diagnosticTrace struct {
	mu   sync.Mutex
	file *os.File
}

// toolDiscoveryData groups per-custom-tool and deferred-tool admission state.
type toolDiscoveryData struct {
	// customPerms holds per-custom-tool permission overrides from config
	// ("allow" / "deny" / "ask").
	customPerms map[string]string
	// deferTools lists individual tools to load through ToolSearch. MCP tools
	// are deferred by namespace, including tools added after startup.
	deferTools map[string]bool
	discovered map[string]bool
}

func (d *toolDiscoveryData) clearDiscoveredMCP() {
	for name := range d.discovered {
		if protocol.IsMCPToolName(name) {
			delete(d.discovered, name)
		}
	}
}

// turnState groups per-turn execution, interrupt, budget, and context-baseline state (guarded by mu).
type turnState struct {
	busy          bool
	workStartedAt time.Time
	workLabel     string
	interruptFlag bool
	interruptNote bool
	turnCancel    context.CancelFunc
	turnCtx       context.Context
	outputBudget  int
	guardianUses  int
	tokenBaseline struct {
		promptTokens int
		historyLen   int
	}
}

// sessionLifecycle groups the process/lifecycle machinery for a session.
type sessionLifecycle struct {
	rootCtx    context.Context
	rootCancel context.CancelFunc

	constructionComplete bool // immutable once the constructor returns

	turnWG      sync.WaitGroup
	operationWG sync.WaitGroup
	// sandboxOperationWG tracks scheduled work that must finish before a
	// tightened policy is published. Settings-mutating owner operations are
	// excluded because their context may be the operation performing the
	// publication; admission freezes all later additions once revocation starts.
	sandboxOperationWG sync.WaitGroup
	compactFailure     *compactFailureState
	closeOnce          sync.Once
	closeDone          chan struct{}
	closeErr           error

	closing  bool
	closed   bool
	settling bool // terminal event published before a queued turn starts
	phase    protocol.RuntimePhase

	lastTurn *protocol.TurnOutcome
}

type capabilityState struct {
	// Session grants exist only in memory. Recovery initializes this map empty,
	// so prior approval events cannot restore a capability.
	capabilityGrants   map[string]protocol.CapabilityRequest
	capabilityRevision uint64
	// Unlike grant additions, revocations invalidate pending resource decisions.
	revocationRevision uint64
	capabilityRevoking bool
	settingsPreparing  bool
}

type modelBinding struct {
	model      string
	provider   string // resolved provider/adapter name
	routeKind  string // "http" | "plugin" | "explicit"
	endpoint   string // base URL for this binding
	wire       string // normalized wire format ("chat" | "responses"), bound once with the endpoint
	providerID string // config provider id that served this model ("" for plugin routes)
	client     llm.Provider
	version    uint64
}

// httpBinding is the generated-route fingerprint for this binding. The
// credential is deliberately not a binding field — callers read it from the
// same config record that produced the endpoint and wire format.
func (b modelBinding) httpBinding(apiKey string) llm.HTTPBinding {
	return llm.HTTPBinding{Endpoint: b.endpoint, APIKey: apiKey, Wire: b.wire}
}

type runtimeCommand struct {
	cancellationTurn *uint64
	command          protocol.Command
	result           chan protocol.Receipt
}

type approvalAnswer struct {
	approve         bool
	remember        bool
	capabilityScope protocol.CapabilityScope
	// persisted is set by applyApproveTool, which commits the resolution before
	// waking the waiting tool. Direct package tests/legacy callers leave it
	// false, so requestApproval persists their answer itself.
	persisted bool
}

type frozenInputAttachments struct {
	Attachments []messages.ImageAttachment
	Frozen      bool
}

// cloneConfig deep-copies mutable maps/slices and intentionally keeps no
// secret-bearing runtime pointers. It is used for step and model binding
// snapshots so /reload cannot mutate a request in flight.
func cloneConfig(src *config.Config) config.Config {
	if src == nil {
		return config.Config{}
	}
	return src.Clone()
}

func (a *Agent) configSnapshot() config.Config {
	a.mu.Lock()
	defer a.mu.Unlock()
	return cloneConfig(a.services.cfg)
}

func cloneMap(src map[string]any) map[string]any {
	return jsonvalue.Clone(src)
}

var _ protocol.SessionClient = (*Agent)(nil)

func usageFromSession(u session.Usage) (protocol.UsageSnapshot, error) {
	for _, v := range []int64{u.InputTokens, u.OutputTokens, u.CachedTokens, u.TurnCount} {
		if v < 0 || int64(int(v)) != v {
			return protocol.UsageSnapshot{}, fmt.Errorf("agent: usage counter %d is outside runtime range", v)
		}
	}
	return protocol.UsageSnapshot{InputTokens: int(u.InputTokens), OutputTokens: int(u.OutputTokens), CachedTokens: int(u.CachedTokens), TurnCount: int(u.TurnCount), Cache: u.Cache}, nil
}

// addRuntimeUsage uses the same checked reducer as replay. Build a candidate
// before committing so overflow never lands in the journal or live projection.
func addRuntimeUsage(total protocol.UsageSnapshot, delta session.Usage, includeCache bool) (protocol.UsageSnapshot, error) {
	if !includeCache {
		delta.Cache = protocol.CacheStats{}
	}
	next, err := session.AddUsage(session.Usage{
		InputTokens: int64(total.InputTokens), OutputTokens: int64(total.OutputTokens),
		CachedTokens: int64(total.CachedTokens), TurnCount: int64(total.TurnCount),
		TotalTokens: int64(total.InputTokens) + int64(total.OutputTokens), Cache: total.Cache,
	}, delta)
	if err != nil {
		return total, err
	}
	if next.InputTokens > math.MaxInt64-next.OutputTokens {
		return total, fmt.Errorf("agent: total usage counter overflow")
	}
	return usageFromSession(next)
}

type usageAccountTarget interface{ settleSharedAttempt(session.Attempt) error }

func (a *Agent) usageOwner() usageAccountTarget {
	if a.services.supervisor != nil && a.services.supervisor.root != nil {
		return a.services.supervisor.root
	}
	return a
}

// Reconcile finished and abandoned prepared requests throughout the tree
// when opening the session. Unknown outcomes retain their entire
// frozen reservation as estimated usage.
func (a *Agent) reconcileDescendantUsage() error {
	ctx := a.rootContext()
	if err := ctx.Err(); err != nil {
		return err
	}
	p := a.persistenceHandle()
	if p == nil {
		return nil
	}
	records, err := p.Read(session.Beginning)
	if err != nil {
		return err
	}
	entries, err := a.requestAccountingAttempts(a.conversation.sessionID, records, nil)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.recovered {
			if err := a.accountRecoveredOwnAttempt(entry); err != nil {
				return err
			}
		}
	}
	seen := map[string]bool{a.conversation.sessionID: true}
	var visit func([]session.Record) error
	visit = func(records []session.Record) error {
		for _, record := range records {
			if err := ctx.Err(); err != nil {
				return err
			}
			child, ok := record.Event.(*session.ChildRunRecorded)
			if !ok {
				continue
			}
			id := string(child.Child.SessionID)
			if seen[id] {
				continue
			}
			seen[id] = true
			rows, _, _, err := a.services.supervisor.readRecordedSessionRecords(ctx, protocol.SessionID(id))
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return err
			}
			entries, err := a.requestAccountingAttempts(id, rows, nil)
			if err != nil {
				return err
			}
			for _, entry := range entries {
				if err := ctx.Err(); err != nil {
					return err
				}
				if err := a.accountSharedAttempt(entry.attempt); err != nil {
					return err
				}
			}
			if err := visit(rows); err != nil {
				return err
			}
		}
		return nil
	}
	return visit(records)
}

// Descendant attempts are copied to the root immediately. Existing attempt
// identities and UsageChanged projection provide durable idempotence.
func (a *Agent) accountDescendantAttempt(attempt session.Attempt) error {
	root := a.usageOwner()
	if root == a {
		return nil
	}
	return root.settleSharedAttempt(attempt)
}

func (a *Agent) accountSharedAttempt(attempt session.Attempt) error {
	p := a.persistenceHandle()
	if p == nil {
		return fmt.Errorf("root usage writer unavailable")
	}
	if p.SharedUsageAccounted(attempt.SessionID, attempt.AttemptID) {
		return nil
	}
	a.mu.Lock()
	u := a.runtimeUsageLocked()
	a.mu.Unlock()
	u, err := addRuntimeUsage(u, attempt.Usage, false)
	if err != nil {
		return a.poisonRequestJournal(err)
	}
	// CacheStats describes this session's own prompt reuse. Aggregate token
	// counters above include descendants; their cache ratios stay in their views.
	_, err = p.CommitEvents("shared-attempt-"+attempt.AttemptID, session.UsageChanged{SourceSessionID: attempt.SessionID, SourceAttemptID: attempt.AttemptID, Usage: session.Usage{
		InputTokens: int64(u.InputTokens), OutputTokens: int64(u.OutputTokens), CachedTokens: int64(u.CachedTokens), Cache: u.Cache,
		TotalTokens: int64(u.InputTokens + u.OutputTokens), TurnCount: int64(u.TurnCount),
	}})
	if err != nil {
		return a.poisonRequestJournal(err)
	}
	a.mu.Lock()
	a.mu.Unlock()
	a.emit(protocol.EventView{Kind: protocol.EventUsage, Usage: &u})
	if attempt.UsageEstimated && attempt.Outcome == "unknown" {
		a.emitStatus("recovered request %s in child %s; token usage estimated conservatively for %d input and %d output tokens", attempt.RequestID, attempt.SessionID, attempt.Usage.InputTokens, attempt.Usage.OutputTokens)
	}
	return nil
}
