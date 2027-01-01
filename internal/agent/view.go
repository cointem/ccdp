package agent

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"time"

	"ccdp/internal/execution"
	"ccdp/internal/messages"
	"ccdp/internal/protocol"
	"ccdp/internal/sessionview"
)

// Snapshot returns a deep, credential-free view of runtime state.
func (a *Agent) Snapshot(ctx context.Context) (protocol.SessionView, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case <-ctx.Done():
		return protocol.SessionView{}, ctx.Err()
	default:
	}
	if view := a.publishedSnapshot.Load(); view != nil {
		return protocol.CloneSessionView(*view), nil
	}
	// An unstarted session still belongs to construction. Its first owner
	// publication switches readers permanently to immutable snapshots.
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.snapshotLocked(), nil
}

func (a *Agent) snapshotLocked() protocol.SessionView {
	view := protocol.SessionView{Catalog: a.catalogSnapshotLocked()}
	view.ApplyState(a.stateLocked())
	view.History = make([]protocol.MessageView, 0, len(a.historyLocked()))
	for _, m := range a.historyLocked() {
		mv := protocol.MessageView{InternalSource: m.InternalSource, ID: m.ID, Role: string(m.Role), Content: m.Content, ReasoningContent: m.ReasoningContent}
		for _, tc := range m.ToolCalls {
			mv.ToolCallIDs = append(mv.ToolCallIDs, protocol.CallID(tc.ID))
			mv.ToolCalls = append(mv.ToolCalls, protocol.MessageViewToolCall{ID: tc.ID, Name: tc.Name})
		}
		view.History = append(view.History, mv)
	}
	return view
}

func (a *Agent) stateLocked() protocol.SessionState {
	settings := a.settingsSnapshotLocked()
	view := protocol.SessionState{SessionID: protocol.SessionID(a.conversation.sessionID), Revision: a.revisionLocked(),
		Phase: a.lifecycle.phase, Busy: a.turn.busy, Closing: a.lifecycle.closing,
		Settings: settings, Usage: a.runtimeUsageLocked()}
	view.HistoryLength = len(a.historyLocked())
	if a.services.supervisor != nil && a.services.supervisor.Root() != nil && a.services.supervisor.Root().SessionID() == a.conversation.sessionID {
		view.OutstandingWork = int(a.services.supervisor.Outstanding())
	}
	if a.turn.busy {
		view.WorkStartedAt = a.turn.workStartedAt
		view.WorkLabel = a.turn.workLabel
	}
	view.Goal = protocol.CloneGoal(a.conversation.durable.Goal)
	view.SandboxRuntime.NetworkProxy = a.services.cfg.NetworkProxy
	view.SandboxRuntime.RevocationPending = a.capabilities.capabilityRevoking
	view.SandboxRuntime.EnvironmentID = messages.StableID("environment", struct{ Executor, Owner, Workspace string }{a.services.cfg.ExecutorID, a.conversation.sessionID, a.services.cfg.Workspace})
	if a.services.resources != nil {
		view.SandboxRuntime.ScratchDir = a.services.resources.ScratchDir()
	}
	view.SandboxRuntime.State, view.SandboxRuntime.Detail = execution.EnvironmentStatus(a.services.sandbox)
	if a.capabilities.capabilityRevoking {
		view.SandboxRuntime.State = "quarantined"
		view.SandboxRuntime.Detail = "execution cleanup is unconfirmed"
		if a.services.sandbox != nil && a.services.sandbox.QuarantineStore != "" {
			view.SandboxRuntime.Detail += "; quarantine store: " + a.services.sandbox.QuarantineStore
		}
	}
	if a.services.sandbox != nil {
		view.SandboxRuntime.ExternalExecutionPossible = a.services.sandbox.ExternalExecutionPossible()
	}
	for _, capability := range a.capabilities.capabilityGrants {
		view.SandboxRuntime.SessionGrants = append(view.SandboxRuntime.SessionGrants, capability)
	}
	sort.Slice(view.SandboxRuntime.SessionGrants, func(i, j int) bool {
		return capabilityKey(view.SandboxRuntime.SessionGrants[i]) < capabilityKey(view.SandboxRuntime.SessionGrants[j])
	})
	view.PendingInputs = append([]protocol.InputView(nil), a.conversation.durable.PendingInputViews()...)
	view.BackgroundProcesses = a.conversation.durable.ActiveBackgroundProcesses()
	decisions := protocol.CloneSessionView(protocol.SessionView{Approval: a.decisions.pendingApproval, Question: a.decisions.pendingQuestion})
	view.Approval, view.Question = decisions.Approval, decisions.Question
	if a.lifecycle.lastTurn != nil {
		outcome := *a.lifecycle.lastTurn
		view.LastTurn = &outcome
	}
	view.Tasks = a.tasksViewLocked()
	used, messages, tools := a.contextTokenBreakdownLocked()
	view.ContextUsedTokens = used
	view.MessagesTokens = messages
	view.ToolsTokens = tools
	view.SystemTokens = max(0, used-messages-tools)
	view.Transcript, view.TranscriptMore, view.TranscriptPrompt = a.views.transcript.SnapshotWithPrompt()
	return view
}

// tasksViewLocked projects the same committed task list used by replay and prompts.
func (a *Agent) tasksViewLocked() []protocol.TaskView {
	states := a.conversation.durable.Tasks
	if len(states) == 0 {
		return nil
	}
	tasks := make([]protocol.TaskView, 0, len(states))
	for _, st := range states {
		tasks = append(tasks, protocol.TaskView{ID: st.TaskID, Title: st.Title, Status: st.Status})
	}
	return tasks
}

// contextUsedTokensLocked mirrors estimateTokens while retaining the snapshot
// lock. Calling estimateTokens here would try to acquire a.mu recursively and
// would make Snapshot deadlock.
// historyTokenPrefixLocked caches token estimates for committed history. Each
// entry is immutable: append/rewrite/compaction replace slices or append entries.
// State-only changes reuse the totals without walking old messages.
func (a *Agent) historyTokenPrefixLocked() []int {
	var first *messages.Message
	if len(a.historyLocked()) > 0 {
		first = &a.historyLocked()[0]
	}
	cache := &a.views.historyTokenCache
	if cache.first != first || len(cache.prefix) > len(a.historyLocked())+1 {
		cache.first, cache.prefix = first, []int{0}
	}
	if len(cache.prefix) == 0 {
		cache.prefix = []int{0}
	}
	for i := len(cache.prefix) - 1; i < len(a.historyLocked()); i++ {
		cache.prefix = append(cache.prefix, cache.prefix[len(cache.prefix)-1]+estimateMessageTokens(a.historyLocked()[i]))
	}
	return cache.prefix
}

func (a *Agent) contextUsedTokensLocked() int {
	prefix := a.historyTokenPrefixLocked()
	total := prefix[len(prefix)-1]
	base, baseLen := a.turn.tokenBaseline.promptTokens, a.turn.tokenBaseline.historyLen
	if base > 0 && baseLen >= 0 && baseLen <= len(a.historyLocked()) {
		return base + total - prefix[baseLen]
	}
	return total
}

func (a *Agent) contextTokenBreakdownLocked() (used, messageTokens, toolTokens int) {
	prefix := a.historyTokenPrefixLocked()
	used = a.contextUsedTokensLocked()
	messageTokens = min(prefix[len(prefix)-1], used)
	toolTokens = min(a.views.toolsTokensEstimate, max(0, used-messageTokens))
	return used, messageTokens, toolTokens
}

func (a *Agent) settingsSnapshotLocked() protocol.SettingsSnapshot {
	b := a.modelsState.selected()
	effort := a.services.cfg.ReasoningEffortFor(b.model)
	levels := a.services.cfg.ReasoningEffortsFor(b.model)
	return protocol.SettingsSnapshot{Revision: a.sequences.settingsRev, Workspace: a.services.cfg.Workspace,
		Model: protocol.ModelBinding{Model: b.model, Provider: b.provider, Endpoint: b.endpoint, BindingVersion: b.version},

		Permission: protocol.PermissionPolicy{Mode: string(a.services.perms.CurrentMode()), AlwaysAllow: append([]string(nil), a.services.cfg.AlwaysAllow...), AlwaysDeny: append([]string(nil), a.services.cfg.AlwaysDeny...), Revision: a.sequences.settingsRev},
		Sandbox: protocol.SandboxPolicy{
			AdditionalDirectories:         append([]string(nil), a.services.cfg.AdditionalDirectories...),
			AdditionalReadOnlyDirectories: append([]string(nil), a.services.cfg.AdditionalReadOnlyDirectories...),
			DisallowedDirectories:         append([]string(nil), a.services.cfg.DisallowedDirectories...), Revision: a.sequences.settingsRev},
		ReasoningEffort: effort, ReasoningEfforts: levels, ReasoningEffortSupported: slices.Contains(levels, effort), Verbosity: a.services.cfg.Verbosity,
		ContextWindow: a.contextWindowLocked(), CompactThreshold: a.services.cfg.CompactThreshold, MaxOutputTokens: a.services.cfg.MaxOutputTokensFor(b.model), MaxTurns: a.services.cfg.MaxTurns}
}

// defaultProviderID names the unscoped top-level base_url/api_key pair in the
// catalog, the fallback for models no configured [providers] record serves.
const defaultProviderID = "default"

func (a *Agent) catalogSnapshotLocked() protocol.CatalogSnapshot {
	out := protocol.CatalogSnapshot{Version: a.sequences.catalogVersion}
	// The catalog is what /model offers. A configured provider record declares
	// the models it serves and owns their endpoint and credential, so the two
	// can never disagree in the picker. The unscoped top-level base_url has no
	// declared list, so the model currently bound to it is published under
	// defaultProviderID to keep the active selection visible.
	entries := make(map[string]*protocol.ProviderSnapshot, len(a.services.cfg.Providers)+1)
	publish := func(id string, models ...string) {
		if id == "" {
			id = defaultProviderID
		}
		entry, ok := entries[id]
		if !ok {
			entry = &protocol.ProviderSnapshot{ID: id, Version: a.sequences.catalogVersion}
			entries[id] = entry
		}
		for _, model := range models {
			if model != "" && !containsModel(entry.Models, model) {
				entry.Models = append(entry.Models, model)
			}
		}
	}
	for id, provider := range a.services.cfg.Providers {
		if provider.ModelConfigs != nil {
			for model := range provider.ModelConfigs {
				publish(id, id+"/"+model)
			}
		} else {
			publish(id, provider.Models...)
		}
	}
	// Switching the active model must not remove the configured top-level model
	// from the picker, even when the destination is listed by another provider.
	if a.modelsState.configuredModel != "" {
		resolved := a.services.cfg.ResolveProvider(a.modelsState.configuredModel)
		publish(resolved.ID, a.modelsState.configuredModel)
	}
	if selected := a.modelsState.selected(); selected.model != "" {
		switch {
		case selected.providerID != "":
			publish(selected.providerID, selected.model)
		case selected.routeKind != "" && selected.routeKind != "http":
			publish(selected.provider, selected.model)
		default:
			publish(defaultProviderID, selected.model)
		}
	}
	for _, entry := range entries {
		sort.Strings(entry.Models)
		out.Providers = append(out.Providers, *entry)
	}
	lease := a.services.registry.Acquire()
	for _, name := range lease.Names() {
		schema, ok := lease.SchemaJSON(name)
		if !ok {
			continue
		}
		out.Tools = append(out.Tools, protocol.ToolSnapshot{ID: name, Schema: schema})
	}
	sort.Slice(out.Providers, func(i, j int) bool { return out.Providers[i].ID < out.Providers[j].ID })
	sort.Slice(out.Tools, func(i, j int) bool { return out.Tools[i].ID < out.Tools[j].ID })
	return out
}

func containsModel(models []string, want string) bool {
	for _, model := range models {
		if model == want {
			return true
		}
	}
	return false
}

// Called with mu held. Catalog replacement is independent of the
// frequent state payload and only travels when settings or registered tools change.
func (a *Agent) catalogUpdateLocked() *protocol.CatalogSnapshot {
	toolsVersion := a.services.registry.Version()
	cache := &a.views.projection
	if cache.publishedCatalog == a.sequences.catalogVersion && cache.publishedSettings == a.sequences.settingsRev && cache.publishedTools == toolsVersion {
		return nil
	}
	a.refreshCatalogLocked()
	copy := cache.catalog
	cache.publishedCatalog, cache.publishedSettings, cache.publishedTools = a.sequences.catalogVersion, a.sequences.settingsRev, toolsVersion
	return &copy
}

// snapshotProjection retains immutable history/catalog segments. Ordinary
// stream and state publication only rebuilds the bounded live state window.
// Access is serialized by mu; returned views are never modified in place.
type snapshotProjection struct {
	first                                                         *messages.Message
	history                                                       []protocol.MessageView
	catalog                                                       protocol.CatalogSnapshot
	catalogVersion, settingsVersion, toolsVersion, bindingVersion uint64
	publishedCatalog, publishedSettings, publishedTools           uint64 // owner access only
	catalogReady                                                  bool
}

func messageView(m messages.Message) protocol.MessageView {
	v := protocol.MessageView{InternalSource: m.InternalSource, ID: m.ID, Role: string(m.Role), Content: m.Content, ReasoningContent: m.ReasoningContent}
	for _, call := range m.ToolCalls {
		v.ToolCallIDs = append(v.ToolCallIDs, protocol.CallID(call.ID))
		v.ToolCalls = append(v.ToolCalls, protocol.MessageViewToolCall{ID: call.ID, Name: call.Name})
	}
	return v
}

func (a *Agent) refreshSnapshotLocked() {
	cache := &a.views.projection
	var first *messages.Message
	if len(a.historyLocked()) > 0 {
		first = &a.historyLocked()[0]
	}
	if first != cache.first || len(a.historyLocked()) < len(cache.history) {
		cache.first = first
		cache.history = nil
	}
	for i := len(cache.history); i < len(a.historyLocked()); i++ {
		cache.history = append(cache.history, messageView(a.historyLocked()[i]))
	}
	a.refreshCatalogLocked()
	view := protocol.SessionView{History: cache.history, Catalog: cache.catalog}
	view.ApplyState(a.stateLocked())
	a.publishedSnapshot.Store(&view)
}

func (a *Agent) refreshSnapshotOwned() {
	a.installPersistenceFailureOwned()
	a.mu.Lock()
	a.refreshSnapshotLocked()
	a.mu.Unlock()
}

// Publication precedes acknowledgment: a caller reading Snapshot immediately
// after a successful command/completion sees that transition or a newer one.
func replyOwned[T any](a *Agent, reply chan T, value T) {
	a.refreshSnapshotOwned()
	reply <- value
}

// Live previews may advance between owner publications. They replace only the
// transcript of the last confirmed view, never read partially installed
// business state or attach a newer journal cursor to older usage/settings.
func (a *Agent) publishTranscriptPreviewLocked() {
	transcript, more, prompt := a.views.transcript.SnapshotWithPrompt()
	for {
		prior := a.publishedSnapshot.Load()
		if prior == nil {
			return
		}
		next := *prior
		next.Transcript, next.TranscriptMore, next.TranscriptPrompt = transcript, more, prompt
		if a.publishedSnapshot.CompareAndSwap(prior, &next) {
			return
		}
	}
}

func (a *Agent) refreshCatalogLocked() {
	cache := &a.views.projection
	version := a.services.registry.Version()
	if !cache.catalogReady || cache.catalogVersion != a.sequences.catalogVersion || cache.settingsVersion != a.sequences.settingsRev || cache.toolsVersion != version || cache.bindingVersion != a.modelsState.activeBinding.version {
		cache.catalog = a.catalogSnapshotLocked()
		cache.catalogVersion, cache.settingsVersion, cache.toolsVersion, cache.bindingVersion = a.sequences.catalogVersion, a.sequences.settingsRev, version, a.modelsState.activeBinding.version
		cache.catalogReady = true
	}
}

type viewsReady struct{}

func (viewsReady) ownerControlMessage() {}

type streamsReady struct{ generation uint64 }

func (streamsReady) ownerControlMessage() {}

type watchResult struct {
	subscription *sessionview.Subscription
	err          error
}
type watchRequested struct {
	ctx    context.Context
	result chan watchResult
}

func (watchRequested) ownerControlMessage() {}

type watchRemoved struct {
	id   uint64
	done chan struct{}
}

func (watchRemoved) ownerControlMessage() {}

type viewsClosed struct{ done chan struct{} }

func (viewsClosed) ownerControlMessage() {}

// Hub state and channels belong exclusively to the session owner. Producers
// freeze updates under mu; the same boundary captures initial watch snapshots.
func (a *Agent) viewHubOwned() *sessionview.Hub {
	if a.views.hub == nil {
		a.views.hub = sessionview.NewHub(nextRuntimeID("stream"), a.removeSubscription)
	}
	return a.views.hub
}

func (a *Agent) enqueueViewsLocked(updates ...protocol.Update) {
	// constructor-only test fixtures have no observers
	for _, update := range updates {
		if len(a.views.pendingViews) >= 256 || a.views.publicationsLost {
			a.views.pendingViews = []protocol.Update{{Type: protocol.UpdateResyncRequired, Cursor: update.Cursor, Revision: update.Revision}}
			a.views.publicationsLost = true
		} else {
			a.views.pendingViews = append(a.views.pendingViews, update)
		}
	}
	select {
	case a.owner.control <- viewsReady{}:
	default:
	}
}

func (a *Agent) takeViewsLocked() []protocol.Update {
	a.queueStateOwnedLocked()
	pending := a.views.pendingViews
	a.views.pendingViews = nil
	a.views.publicationsLost = false
	return pending
}
func (a *Agent) publishOwnedViews(updates []protocol.Update) {
	hub := a.viewHubOwned()
	for _, update := range updates {
		hub.Stamp(&update)
		if update.Type == protocol.UpdateResyncRequired {
			hub.Resync(update)
		} else {
			hub.Publish(update)
		}
	}
}
func (a *Agent) drainViews() {
	a.mu.Lock()
	pending := a.takeViewsLocked()
	if len(pending) > 0 {
		a.refreshSnapshotLocked()
	}
	a.mu.Unlock()
	a.publishOwnedViews(pending)
}
func (a *Agent) removeSubscription(id uint64) {
	done := make(chan struct{})
	select {
	case a.owner.control <- watchRemoved{id: id, done: done}:
	case <-a.owner.done:
		return
	}
	select {
	case <-done:
	case <-a.owner.done:
	}
}
func (a *Agent) closeWatchers() {
	done := make(chan struct{})
	select {
	case a.owner.control <- viewsClosed{done: done}:
	case <-a.owner.done:
		return
	}
	select {
	case <-done:
	case <-a.owner.done:
	}
}
func (a *Agent) registerWatch(request watchRequested) {
	a.mu.Lock()
	a.flushStreamsLocked()
	pending := a.takeViewsLocked()
	err := request.ctx.Err()
	if err == nil && (a.lifecycle.closed || a.lifecycle.closing) {
		err = errors.New("agent: session is closed")
	}
	var view protocol.SessionView
	if err == nil {
		a.refreshSnapshotLocked()
		view = protocol.CloneSessionView(*a.publishedSnapshot.Load())
	}
	a.mu.Unlock()
	// Every update captured before the initial snapshot is published first.
	a.publishOwnedViews(pending)
	if err != nil {
		request.result <- watchResult{err: err}
		return
	}
	hub := a.viewHubOwned()
	sub := hub.Subscribe(protocol.Update{Type: protocol.UpdateSnapshot, Cursor: hub.Cursor(view.Revision), Revision: view.Revision, Snapshot: &view})
	request.result <- watchResult{subscription: sub}
	go func() {
		select {
		case <-request.ctx.Done():
			_ = sub.Close()
		case <-a.lifecycle.rootCtx.Done():
			_ = sub.Close()
		case <-sub.Done():
		}
	}()
}
func (a *Agent) Watch(ctx context.Context, cursor protocol.Cursor) (protocol.Subscription, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	a.ensureRun()
	request := watchRequested{ctx: ctx, result: make(chan watchResult, 1)}
	select {
	case a.owner.control <- request:
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-a.owner.done:
		return nil, errors.New("agent: session is closed")
	}
	select {
	case result := <-request.result:
		if result.err != nil {
			return nil, result.err
		}
		return result.subscription, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-a.owner.done:
		return nil, errors.New("agent: session is closed")
	}
}

func (a *Agent) publishState() {
	a.mu.Lock()
	defer a.mu.Unlock()
	// Workers request publication; only the owner builds the business-state
	// view after completing its current durable transition.
	a.views.statePending = true
	a.enqueueViewsLocked()
}

func (a *Agent) queueStateOwnedLocked() {
	if !a.views.statePending {
		return
	}
	a.views.statePending = false
	a.flushStreamsLocked()
	view := a.stateLocked()
	rev := view.Revision
	catalog := a.catalogUpdateLocked()
	update := protocol.Update{Type: protocol.UpdateState, Cursor: protocol.Cursor{LogSeq: rev.LogSeq, ViewGeneration: rev.ViewGeneration}, Revision: rev, State: &view, Catalog: catalog}
	a.enqueueViewsLocked(update)
}

// publishTerminal publishes the final idle snapshot and its TurnDone event as
// one owner-ordered batch, captured under the state lock. No other publication
// can interleave between the terminal snapshot and its event. If a queued input was
// already admitted, a busy reservation for its next turn is published after
// TurnDone and the caller must drain it. The event and snapshot share this exact state boundary.
func (a *Agent) publishTerminal(turnID protocol.TurnID) bool {
	a.mu.Lock()
	a.flushStreamsLocked()
	// turnFinished established the terminal outcome before entering this
	// helper. Reassert the externally visible idle boundary while the lock is
	// held, then freeze the exact snapshot sent ahead of TurnDone.
	a.turn.busy = false
	if a.lifecycle.closing || a.lifecycle.closed {
		a.lifecycle.phase = protocol.PhaseStopping
	} else {
		a.lifecycle.phase = protocol.PhaseIdle
	}
	a.lifecycle.settling = false
	canDrain := !a.capabilities.settingsPreparing && !a.lifecycle.closing && !a.lifecycle.closed && !a.turn.interruptFlag && a.services.persistenceErr == nil && (a.hasTurnStartingInputLocked() || a.goalRunnableLocked())
	a.refreshSnapshotLocked()
	view := a.stateLocked()
	rev := view.Revision
	done := protocol.EventView{
		Kind:      protocol.EventTurnDone,
		SessionID: protocol.SessionID(a.conversation.sessionID),
		TurnID:    turnID,
		StepID:    protocol.StepID(fmt.Sprintf("%d", a.sequences.stepSeq)),
		Phase:     a.lifecycle.phase,

		PermissionMode: string(a.services.perms.CurrentMode()),
	}
	state := protocol.Update{Type: protocol.UpdateState, Cursor: protocol.Cursor{LogSeq: rev.LogSeq, ViewGeneration: rev.ViewGeneration}, Revision: rev, State: &view}
	terminal := protocol.Update{Type: protocol.UpdateStream, Cursor: protocol.Cursor{LogSeq: rev.LogSeq, ViewGeneration: rev.ViewGeneration}, Revision: rev, Event: &done, Text: done.Text}
	a.enqueueViewsLocked(state, terminal)
	if canDrain {
		// Reserve the next turn before releasing the owner lock. A Submit that
		// arrives after TurnDone therefore queues behind this handoff instead of
		// racing the old turn's claim and starting a second turn.
		a.turn.busy = true
		a.turn.workStartedAt = time.Now()
		a.turn.workLabel = ""
		a.lifecycle.phase = protocol.PhasePreparing
		next := a.stateLocked()
		nextRev := next.Revision
		nextState := protocol.Update{Type: protocol.UpdateState, Cursor: protocol.Cursor{LogSeq: nextRev.LogSeq, ViewGeneration: nextRev.ViewGeneration}, Revision: nextRev, State: &next}
		a.enqueueViewsLocked(nextState)
	}
	a.mu.Unlock()
	return canDrain
}

func (a *Agent) publishEvent(view protocol.EventView) {
	a.mu.Lock()
	view.SessionID = protocol.SessionID(a.conversation.sessionID)
	if view.TurnID == "" {
		view.TurnID = protocol.TurnID(fmt.Sprintf("%d", a.sequences.turnSeq))
	}
	if view.StepID == "" {
		view.StepID = protocol.StepID(fmt.Sprintf("%d", a.sequences.stepSeq))
	}
	view.Phase = a.lifecycle.phase
	view.PermissionMode = string(a.services.perms.CurrentMode())
	if view.Tool != nil {
		view.CallID = view.Tool.ID
	} else if view.Approval != nil {
		view.CallID = protocol.CallID(view.Approval.ID)
	}
	if view.Kind == protocol.EventError && view.Error == "" {
		view.Error = view.Text
	}
	defer func() {
		a.mu.Unlock()
		a.writeTrace(view)
	}()
	streaming := (view.Kind == protocol.EventStream && view.Text != "") || view.Kind == protocol.EventReasoning || view.Kind == protocol.EventToolProgress
	if !streaming {
		a.flushStreamsLocked()
	}
	a.views.transcript.Event(view)
	if !streaming {
		a.publishViewLocked(view)
		return
	}
	delay := a.views.streamQueue.Add(view, time.Now())
	if delay <= 0 {
		a.flushStreamsLocked()
		return
	}
	if a.views.streamTimer == nil {
		a.views.streamTimerGeneration++
		generation := a.views.streamTimerGeneration
		a.views.streamTimer = time.AfterFunc(delay, func() {
			select {
			case a.owner.control <- streamsReady{generation: generation}:
			case <-a.owner.done:
			}
		})
	}
}

// Caller holds mu. All progress sources use the same ordered publisher.
func (a *Agent) publishViewLocked(view protocol.EventView) {
	rev := a.revisionLocked()
	if view.Transcript == nil {
		view.Transcript = a.views.transcript.EventItem(view)
	}
	if view.Transcript == nil && (view.Kind == protocol.EventReasoning || view.Kind == protocol.EventStream && view.Text != "" || view.Kind == protocol.EventToolProgress) {
		// A durable commit already replaced this live item. The final snapshot
		// is authoritative; do not replay an orphan delta after its replacement.
		return
	}
	update := protocol.Update{Type: protocol.UpdateStream, Cursor: protocol.Cursor{LogSeq: rev.LogSeq, ViewGeneration: rev.ViewGeneration}, Revision: rev, Event: &view, Text: view.Text}
	a.enqueueViewsLocked(update)
}

func (a *Agent) flushStreamsLocked() {
	if a.views.streamTimer != nil {
		a.views.streamTimer.Stop()
		a.views.streamTimer = nil
	}
	pending, lost := a.views.streamQueue.Drain(time.Now())
	if len(pending) > 0 {
		a.publishTranscriptPreviewLocked()
	}
	if lost {
		// A bounded preview is still useful in the next snapshot, but its
		// cropped text is no longer a complete delta for existing observers.
		rev := a.revisionLocked()
		a.enqueueViewsLocked(protocol.Update{Type: protocol.UpdateResyncRequired,
			Cursor: protocol.Cursor{LogSeq: rev.LogSeq, ViewGeneration: rev.ViewGeneration}, Revision: rev})
		return
	}
	for _, view := range pending {
		a.publishViewLocked(view)
	}
}
