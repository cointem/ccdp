package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"ccdp/internal/compaction"
	"ccdp/internal/config"
	"ccdp/internal/hooks"
	"ccdp/internal/llm"
	"ccdp/internal/messages"
	"ccdp/internal/prompt"
	"ccdp/internal/protocol"
)

type requestJournalMetadata struct {
	Config           config.Config
	SettingsRevision uint64
	ContextRevision  uint64
	CatalogVersion   uint64
	Turn             uint64
	Step             uint64
	HistoryLen       int
}

const (
	// Runtime retries are deliberately owned by this journal boundary. The
	// HTTP adapter is configured OneAttempt, so every retry below receives its
	// own RequestPrepared/AttemptFinished facts and usage cannot disappear
	// inside one opaque provider call.
	runtimeProviderMaxRetries = 3
	runtimeProviderRetryDelay = 500 * time.Millisecond
)

// httpProviderFor constructs the client from the same resolution used to
// check whether an existing adapter can be reused.
func httpProviderFor(m config.ResolvedModel, debug bool) (llm.Provider, error) {
	return llm.NewClient(llm.Config{
		BaseURL: m.BaseURL, APIKey: m.APIKey, Model: m.Model, APIModel: m.APIModel,
		ContextWindow: m.ContextWindow, MaxOutputTokens: m.MaxOutputTokens, Images: config.BoolPtr(m.Images),
		Timeout: 10 * time.Minute, Wire: m.Wire, Debug: debug,
		// The runtime journals each attempt and owns retries.
		OneAttempt: true,
	})
}

// providerBinding resolves one immutable provider identity. Explicit routes
// own their endpoint. HTTP adapters must match both connection and limits.
func providerBinding(cfg config.Config, models *llm.ModelRegistry, model string, version uint64) (modelBinding, error) {
	m, err := cfg.ResolveModel(model)
	if err != nil {
		return modelBinding{}, fmt.Errorf("resolve provider for %s: %w", model, err)
	}
	if p, kind, endpoint, ok := models.ResolveRouteInfo(m.Model); ok && kind != "http" {
		if e, ok := p.(llm.EndpointProvider); ok {
			endpoint = e.Endpoint()
		}
		return modelBinding{
			model: m.Model, version: version, client: providerWithOperatorCaps(m, p),
			provider: p.Name(), endpoint: endpoint, routeKind: "plugin",
		}, nil
	}
	identity := llm.HTTPBinding{Endpoint: m.BaseURL, APIKey: m.APIKey, Wire: m.Wire}
	p, ok := models.ResolveDefault(m.Model, identity)
	if !ok || !httpCapsMatch(m, p) {
		p, err = httpProviderFor(m, cfg.Debug)
		if err != nil {
			return modelBinding{}, fmt.Errorf("resolve provider for %s: %w", model, err)
		}
		if models != nil {
			models.Register(p)
			models.RouteDefault(m.Model, p.Name(), identity)
		}
	}
	return modelBinding{
		model: m.Model, version: version, client: p, provider: p.Name(),
		endpoint: m.BaseURL, routeKind: "http", wire: m.Wire, providerID: m.ID,
	}, nil
}

func httpCapsMatch(m config.ResolvedModel, p llm.Provider) bool {
	caps, ok := llm.ProviderCapabilitiesOf(p)
	return ok && caps.ContextWindow == m.ContextWindow && caps.MaxOutputTokens == m.MaxOutputTokens && caps.Images == m.Images
}

// register publishes the resolved client and its route on the
// model registry so the binding stays consistent for later requests.
func (binding modelBinding) register(models *llm.ModelRegistry, cfg config.Config) {
	models.Register(binding.client)
	if binding.routeKind == "http" {
		models.RouteDefault(binding.model, binding.provider,
			binding.httpBinding(cfg.ResolveProvider(binding.model).APIKey))
	} else {
		models.Route(binding.model, binding.provider)
	}
}

// operatorCapsProvider is the small adapter used for explicit plugin routes.
// It exists only at the frozen model-binding edge: the registry continues to
// hold the plugin's original provider, while each binding carries the
// operator's immutable context/output ceilings into llm.NewPreparedCall.
// Embedding is avoided so the optional reasoning surface can be delegated
// without exposing a second request path.
type operatorCapsProvider struct {
	provider llm.Provider
	caps     llm.Capabilities
}

func (p *operatorCapsProvider) Name() string { return p.provider.Name() }

func (p *operatorCapsProvider) Capabilities() llm.Capabilities { return p.caps }

func (p *operatorCapsProvider) Stream(ctx context.Context, req llm.CompletionRequest, onDelta func(string)) (llm.StreamResult, error) {
	return p.provider.Stream(ctx, req, onDelta)
}

func (p *operatorCapsProvider) StreamWithReasoning(ctx context.Context, req llm.CompletionRequest, onDelta func(string), onReasoning func(string)) (llm.StreamResult, error) {
	if reasoning, ok := p.provider.(llm.ReasoningProvider); ok {
		return reasoning.StreamWithReasoning(ctx, req, onDelta, onReasoning)
	}
	return p.provider.Stream(ctx, req, onDelta)
}

func providerWithOperatorCaps(m config.ResolvedModel, provider llm.Provider) llm.Provider {
	if provider == nil || (m.ContextWindow <= 0 && m.MaxOutputTokens <= 0) {
		return provider
	}
	caps, described := llm.ProviderCapabilitiesOf(provider)
	original := caps
	if !described {
		// An old provider has no feature declaration. Keep its pre-admission
		// compatibility while adding only the operator's explicit ceilings.
		caps = llm.Capabilities{ToolCalling: true, Images: true, Reasoning: true, SystemRole: true, Usage: true}
	}
	if m.ContextWindow > 0 && (caps.ContextWindow <= 0 || m.ContextWindow < caps.ContextWindow) {
		caps.ContextWindow = m.ContextWindow
	}
	if m.MaxOutputTokens > 0 && (caps.MaxOutputTokens <= 0 || m.MaxOutputTokens < caps.MaxOutputTokens) {
		caps.MaxOutputTokens = m.MaxOutputTokens
	}
	// Avoid wrapping an HTTP client (or another provider already carrying the
	// same ceilings) so registry identity and its optional methods remain
	// unchanged where no additional operator restriction is needed.
	if described && original.ContextWindow == caps.ContextWindow && original.MaxOutputTokens == caps.MaxOutputTokens {
		return provider
	}
	return &operatorCapsProvider{provider: provider, caps: caps}
}

// prepareProviderCall is the only request-to-provider boundary. The request
// has already been built from a step snapshot; NewPreparedCall then freezes
// both the complete wire input and the provider pointer before any network or
// plugin code runs.
func (a *Agent) prepareProviderCall(binding modelBinding, req llm.CompletionRequest) (llm.PreparedCall, error) {
	if binding.client == nil {
		return nil, errors.New("agent: provider binding is unavailable")
	}
	req.Stream = true
	return llm.NewPreparedCall(binding.client, binding.provider, binding.endpoint, req)
}

// requestJournalFailure marks admission/finish persistence failures so the
// main loop can stop instead of treating them as provider failures eligible
// for fallback. A journal failure must never be hidden by a second provider
// call.
type requestJournalFailure struct{ err error }

func (e *requestJournalFailure) Error() string {
	if e == nil || e.err == nil {
		return "request journal failed"
	}
	return "request journal failed: " + e.err.Error()
}

func (e *requestJournalFailure) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.err
}

func isRequestJournalFailure(err error) bool {
	var target *requestJournalFailure
	return errors.As(err, &target)
}

// streamPrepared records a prepared request before invoking its provider and
// closes each attempt only after the provider returns. Usage and provider
// failures are passed to the journal once per actual provider attempt;
// transient failures are retried here, outside the HTTP adapter, so every
// retry remains auditable. Callers must not invoke recordUsage for a result
// returned by this function.
func (a *Agent) streamPrepared(ctx context.Context, purpose string, call llm.PreparedCall, metadata requestJournalMetadata, onDelta func(string), onReasoning func(string)) (llm.StreamResult, error) {
	if call == nil {
		return llm.StreamResult{}, &requestJournalFailure{err: errors.New("prepared call is nil")}
	}
	defer call.Close()
	if ctx == nil {
		ctx = context.Background()
	}
	goalOwner, goalID := a.goalAccount()

	for retry := 0; ; retry++ {
		if !goalBeforeAttempt(goalOwner, goalID) {
			if goalOwner != nil {
				if err := goalOwner.persistenceFailure(); err != nil {
					return llm.StreamResult{}, &requestJournalFailure{err: err}
				}
			}
			if err := a.persistenceFailure(); err != nil {
				return llm.StreamResult{}, &requestJournalFailure{err: err}
			}
			return llm.StreamResult{}, errGoalStopped
		}
		manifest := call.Manifest()
		req, err := llm.PreparedRequest(call)
		if err != nil {
			return llm.StreamResult{}, &requestJournalFailure{err: err}
		}
		attempt, err := a.recordPreparedRequest(ctx, purpose, manifest.Provider, manifest.Endpoint, req, metadata)
		if err != nil {
			return llm.StreamResult{}, &requestJournalFailure{err: err}
		}

		var result llm.StreamResult
		var callErr error
		var callbackEmitted atomic.Bool
		attemptDelta := func(delta string) {
			if delta != "" {
				callbackEmitted.Store(true)
			}
			if onDelta != nil {
				onDelta(delta)
			}
		}
		attemptReasoning := func(delta string) {
			if delta != "" {
				callbackEmitted.Store(true)
			}
			if onReasoning != nil {
				onReasoning(delta)
			}
		}
		if reasoningCall, ok := call.(llm.ReasoningPreparedCall); ok && onReasoning != nil {
			result, callErr = reasoningCall.StreamWithReasoning(ctx, attemptDelta, attemptReasoning)
		} else {
			result, callErr = call.Stream(ctx, attemptDelta)
		}
		result = llm.CloneStreamResult(result)
		if finishErr := a.finishRequestAttempt(attempt, result, callErr); finishErr != nil {
			return result, &requestJournalFailure{err: finishErr}
		}
		if callErr == nil {
			return result, nil
		}
		if retry >= runtimeProviderMaxRetries || ctx.Err() != nil || callbackEmitted.Load() || providerCallEmitted(result) {
			return result, callErr
		}
		retryAfter, retryable := llm.RetryAfter(callErr)
		if !retryable {
			return result, callErr
		}
		delay := runtimeProviderRetryDelay
		if retryAfter > 0 {
			delay = retryAfter
		}
		if delay > time.Minute {
			delay = time.Minute
		}
		if retryAfter <= 0 {
			// retry is the number of the failed attempt, so the first retry uses
			// the base delay and later retries back off exponentially.
			delay *= time.Duration(1 << min(retry, 6))
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return result, ctx.Err()
		case <-timer.C:
		}
	}
}

func providerCallEmitted(result llm.StreamResult) bool {
	return result.Text != "" || result.Reasoning != "" || len(result.ToolCalls) > 0
}

// openTrace creates the per-session diagnostics stream, separate from replay.
func (a *Agent) openTrace() {
	if a.services.cfg.SessionDir == "" || a.services.cfg.NoSessionPersistence {
		return
	}
	path := a.TracePath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return
	}
	f, err := os.OpenFile(path,
		os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	a.trace.file = f
}

// writeTrace records the same event delivered to Watch, with a diagnostic timestamp.
// The typed session journal remains the only replay authority.
func (a *Agent) writeTrace(ev protocol.EventView) {
	a.trace.mu.Lock()
	defer a.trace.mu.Unlock()
	if a.trace.file == nil {
		return
	}
	rec := struct {
		TS string `json:"ts"`
		protocol.EventView
	}{time.Now().Format(time.RFC3339Nano), ev}
	b, err := json.Marshal(rec)
	if err != nil {
		return
	}
	_, _ = a.trace.file.Write(append(b, '\n'))
}

// closeTrace flushes and closes the trace file. The nil check and the close
// both happen under trace.mu so it cannot race with a running turn's
// writeTrace (Close may be called while a turn is still streaming).
func (a *Agent) closeTrace() {
	a.trace.mu.Lock()
	if a.trace.file != nil {
		_ = a.trace.file.Close()
		a.trace.file = nil
	}
	a.trace.mu.Unlock()
}

// TracePath returns the diagnostics path; restore never reads this file.
func (a *Agent) TracePath() string {
	if a.services.cfg.SessionDir == "" || a.conversation.sessionID == "" {
		return ""
	}
	return filepath.Join(a.services.cfg.SessionDir, a.conversation.sessionID, "diagnostics.jsonl")
}

type compactFailureState struct {
	key    string
	reason string
}

// compact reduces the conversation. Strategy, mirroring Claude Code's
// compaction: summarize the older portion of the history with the model and
// replace it with a structured summary. A failed automatic attempt is paused
// for the same state so the turn cannot spin on an unavailable provider;
// explicit /compact calls remain a manual retry path.
func (a *Agent) compact() {
	a.mu.Lock()
	base := a.turn.turnCtx
	if base == nil {
		base = a.lifecycle.rootCtx
	}
	a.mu.Unlock()
	_ = a.compactContextMode(base, false)
}

// compactContext is also used by the asynchronous command worker. Keeping the
// cancellation context explicit ensures an interrupt can abort the provider
// summarization instead of being stuck behind the command loop.
func (a *Agent) compactContext(hctx context.Context) error {
	return a.compactContextMode(hctx, true)
}

// compactFailureKeyLocked identifies the immutable state an automatic
// compaction attempt summarized. Include the history itself so appends,
// rewrites, and tool-result changes naturally permit a fresh attempt, plus the
// active model/settings/budget so a model or context change is an explicit
// recovery path. The caller must hold a.mu.
func (a *Agent) compactFailureKeyLocked() string {
	model := a.modelsState.activeBinding.model
	var contextWindow int
	var compactThreshold float64
	var keepAfterCompact int
	if a.services.cfg != nil {
		contextWindow = a.contextWindowLocked()
		compactThreshold = a.services.cfg.CompactThreshold
		keepAfterCompact = a.services.cfg.KeepAfterCompact
	}
	return messages.StableID("compact-state", struct {
		History          []messages.Message
		Model            string
		SettingsRevision uint64
		ContextRevision  uint64
		CatalogVersion   uint64
		ContextWindow    int
		CompactThreshold float64
		KeepAfterCompact int
		PromptTokens     int
		BaselineLen      int
	}{
		History:          a.historyLocked(),
		Model:            model,
		SettingsRevision: a.sequences.settingsRev,
		ContextRevision:  a.sequences.contextRev,
		CatalogVersion:   a.sequences.catalogVersion,
		ContextWindow:    contextWindow,
		CompactThreshold: compactThreshold,
		KeepAfterCompact: keepAfterCompact,
		PromptTokens:     a.turn.tokenBaseline.promptTokens,
		BaselineLen:      a.turn.tokenBaseline.historyLen,
	})
}

func (a *Agent) compactContextMode(ctx context.Context, manual bool) error {
	step, req, err := a.snapshotContextRequest()
	if err != nil {
		return err
	}
	// Attachments can be the reason for compaction. Validate the retained
	// candidate before commit; the oversized source cannot pass that guard.
	_, err = a.reduceContext(ctx, manual, &req, false, step)
	return err
}

// reduceContext prepares a replacement off to the side and commits once.
// Neither a failed summary nor a stale source can discard the current history.
func (a *Agent) reduceContext(ctx context.Context, manual bool, req *llm.CompletionRequest, force bool, frozen ...stepRuntime) (changed bool, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	a.mu.Lock()
	key := a.compactFailureKeyLocked()
	paused := !manual && a.lifecycle.compactFailure != nil && a.lifecycle.compactFailure.key == key
	history := messages.Clone(a.historyLocked())
	source := historySource(history)
	keep := max(4, a.services.cfg.KeepAfterCompact)
	window, provider := a.contextWindowLocked(), a.modelsState.activeBinding.client
	budget := window / 3
	outputCap := 0
	step := stepRuntime{cfg: cloneConfig(a.services.cfg), binding: a.modelsState.activeBinding, history: history,
		policy: a.services.sandbox.Snapshot()}
	if len(frozen) > 0 {
		step = frozen[0]
		window, provider = contextWindowForStep(step), step.binding.client
		budget = window / 3
		keep = max(4, step.cfg.KeepAfterCompact)
	}
	a.mu.Unlock()
	if len(frozen) > 0 && historySource(step.history) != source {
		return false, fmt.Errorf("conversation changed before context preparation")
	}
	if paused && !force {
		return false, nil
	}
	defer func() {
		if err != nil {
			if !manual && ctx.Err() == nil {
				a.rememberCompactFailure(key, err)
			}
			a.emitStatus("compaction kept existing history: %v", err)
		}
	}()
	if req != nil {
		requestBudget := frozenRequestBudget(provider, *req, window)
		fixed := requestBudget.SystemTokens + requestBudget.SchemaTokens + requestBudget.ReservedOutputTokens
		if window > 0 && fixed >= window {
			return false, &llm.AdmissionError{Cause: llm.ErrContextWindowExceeded, Budget: requestBudget, Limit: window,
				Detail: "system instructions, tool schemas and reserved output fill the context window; shortening history cannot make this request fit"}
		}
		// Leave room for the same instructions, schemas and generation limit
		// when choosing both the recent tail and the summary's output cap.
		available := max(1, window-fixed)
		outputCap = min(4096, max(1, available/2))
		budget = min(budget, max(1, available-outputCap-256))
	}
	if ho := a.runHookWithJournal(ctx, hooks.EventPreCompact, func(hctx context.Context) hooks.Output {
		return a.services.hooks.PreCompact(hctx)
	}); ho.Decision == hooks.DecisionBlock || ho.Decision == hooks.DecisionDeny || ho.Continue != nil && !*ho.Continue {
		return false, fmt.Errorf("compaction blocked by hook: %s", ho.Reason)
	}
	candidate, pruned := a.pruneToolOutputs(ctx, history, keep)
	if err := ctx.Err(); err != nil {
		return false, err
	}
	// Cleaning is sufficient when the complete frozen request now fits its
	// target. Manual /compact still asks for a summary of earlier work.
	check := func(history []messages.Message) error {
		if req == nil {
			return nil
		}
		return a.checkContextCandidate(history, *req, step, window)
	}
	if !manual && req != nil && pruned && a.cleanedRequestFits(*req, history, candidate, force, step) {
		if err := check(candidate); err != nil {
			return false, err
		}
		if err := a.replaceHistoryFromWorker(historyReplacementPrepared{ctx: ctx, history: candidate, source: source, compact: true}); err != nil {
			return false, err
		}
		a.emit(protocol.EventView{Kind: protocol.EventStateChanged})
		a.emitStatus("older tool outputs shortened; original output remains available with ReadOutput")
		a.runHookWithJournal(ctx, hooks.EventPostCompact, func(hctx context.Context) hooks.Output { return a.services.hooks.PostCompact(hctx) })
		return true, nil
	}
	head, span, tail, lastTs, ok := compactHistorySpans(candidate, keep, budget)
	if !ok {
		return false, nil
	}
	summary, err := a.summarizeWithLimit(ctx, span, outputCap)
	if err == nil {
		err = a.commitCompactionWithOutputs(ctx, head, summary, tail, lastTs, keep, source, collectOutputReferences(span), check)
	}
	return err == nil, err
}

func compactHistorySpans(history []messages.Message, keep, budget int) (head, toSummarize, keptTail []messages.Message, lastTs time.Time, ok bool) {
	return compaction.SplitHistory(history, keep, budget, prompt.MaxAttachmentBytes)
}

// commitCompactionWithOutputs rebuilds history as the leading facts plus a summary user
// message plus the kept tail, persists it (so an older full projection cannot
// overwrite it), resets the token baseline, and publishes the compacted events
// and post-compact hook.
func (a *Agent) commitCompactionWithOutputs(hctx context.Context, head []messages.Message, summary string, keptTail []messages.Message, lastTs time.Time, keep int, source string, outputs []messages.OutputReference, check func([]messages.Message) error) error {
	a.mu.Lock()
	originalTokens := estimateHistoryTokens(a.historyLocked())
	originalAttachments := historyAttachmentBytes(a.historyLocked())
	a.mu.Unlock()
	// Restore context that the model may otherwise lose (Claude Code's compact
	// restore: discovered tools, active todos, recently touched files).
	if restore := a.restoreContextSnippet(keptTail); restore != "" {
		summary += "\n\n" + restore
	}

	// Commit the replacement under the lock. The summary is injected as a user
	// message with a marker, mirroring Codex's CompactionSummary and Claude
	// Code's isCompactSummary (never a mid-conversation system message).
	// compactCut admits only complete tool groups.
	newHistory := make([]messages.Message, 0, len(head)+1+len(keptTail))
	newHistory = append(newHistory, head...)
	newHistory = append(newHistory, messages.Message{
		Role: messages.RoleUser,
		Content: summaryPrefix + "\n<ccdp-context-summary>\nThis is a summary of earlier conversation. Verify uncertain details against original outputs when necessary.\n\n" +
			summary + "\n</ccdp-context-summary>" + a.traceEscapeHatch(),
		CreatedAt: lastTs, SourceOutputs: outputs,
	})
	newHistory = append(newHistory, keptTail...)
	if err := hctx.Err(); err != nil {
		return err
	}
	if estimateHistoryTokens(newHistory) >= originalTokens && historyAttachmentBytes(newHistory) >= originalAttachments {
		return fmt.Errorf("compaction did not reduce context; existing history kept")
	}
	if check != nil {
		if err := check(newHistory); err != nil {
			return err
		}
	}
	// A compaction summary is confirmed by the store before it becomes visible
	// in memory or through the event stream. This also serializes the rewrite
	// with Save so an older full projection cannot overwrite it.
	if err := a.replaceHistoryFromWorker(historyReplacementPrepared{ctx: hctx, history: newHistory, source: source, compact: true}); err != nil {
		return err
	}

	a.emit(protocol.EventView{Kind: protocol.EventStateChanged})
	a.emitStatus("context compacted (kept last %d messages)", keep)
	a.runHookWithJournal(hctx, hooks.EventPostCompact, func(hookCtx context.Context) hooks.Output {
		return a.services.hooks.PostCompact(hookCtx)
	})
	return nil
}

const (
	summaryPrefix = compaction.SummaryPrefix
	compactSystem = compaction.SystemPrompt
)

func compactCut(history []messages.Message, keep, budget int) int {
	return compaction.Cut(history, keep, budget)
}

func estimateHistoryTokens(history []messages.Message) int {
	return compaction.EstimateHistoryTokens(history)
}

func collectOutputReferences(history []messages.Message) []messages.OutputReference {
	return compaction.CollectOutputReferences(history)
}

func renderSpanView(span []messages.Message, inputLimit int) string {
	return compaction.RenderSpanView(span, inputLimit)
}

func (a *Agent) pruneToolOutputs(ctx context.Context, history []messages.Message, keep int) ([]messages.Message, bool) {
	return compaction.PruneToolOutputs(ctx, history, keep, a.historyArtifacts)
}

func (a *Agent) restoreContextSnippet(keptTail []messages.Message) string {
	var disc []string
	a.mu.Lock()
	for n := range a.discovery.discovered {
		if a.discovery.deferTools[n] || protocol.IsMCPToolName(n) {
			disc = append(disc, n)
		}
	}
	a.mu.Unlock()
	return compaction.BuildRestoreSnippet(disc, a.todoSection(), keptTail)
}

// traceEscapeHatch appends the full-session trace file path to a compaction
// summary so deep historical details remain recoverable via the Read tool.
func (a *Agent) traceEscapeHatch() string {
	path := a.TracePath()
	if path == "" {
		return ""
	}
	return "\n\n(Verbatim record of the full pre-compaction conversation: " + path +
		" — JSONL events; use the Read tool on it if you need exact historical details.)"
}

// summarize asks the model to compress a span of messages into a structured
// summary. It runs synchronously on the given context and uses the active
// client/model so a fallback switch is respected.
func (a *Agent) summarize(ctx context.Context, span []messages.Message) (string, error) {
	return a.summarizeWithLimit(ctx, span, 0)
}

func (a *Agent) summarizeWithLimit(ctx context.Context, span []messages.Message, maxOutput int) (string, error) {
	inputLimit := 6000 // per-message excerpt limit, also bounded in total below
	a.mu.Lock()
	binding := a.modelsState.activeBinding
	metadata := requestJournalMetadata{
		Config:           cloneConfig(a.services.cfg),
		SettingsRevision: a.sequences.settingsRev,
		ContextRevision:  a.sequences.contextRev,
		CatalogVersion:   a.sequences.catalogVersion,
		Turn:             a.sequences.turnSeq,
		Step:             a.sequences.stepSeq,
		HistoryLen:       len(a.historyLocked()),
	}
	window := a.contextWindowLocked()
	a.mu.Unlock()
	if binding.client == nil {
		return "", fmt.Errorf("summary provider is unavailable")
	}
	outputLimit := min(4096, max(1, window/4))
	if maxOutput > 0 {
		outputLimit = min(outputLimit, maxOutput)
	}
	if n := metadata.Config.MaxOutputTokensFor(binding.model); n > 0 {
		outputLimit = min(outputLimit, n)
	}
	if caps, ok := llm.ProviderCapabilitiesOf(binding.client); ok && caps.MaxOutputTokens > 0 {
		outputLimit = min(outputLimit, caps.MaxOutputTokens)
	}
	prefix := "Summarize the following conversation with the required section structure.\n\n--- conversation ---\n"
	inputBudget := window - outputLimit - llm.EstimateTokens(compactSystem+prefix) - 256
	if inputBudget <= 0 {
		return "", fmt.Errorf("summary context budget is too small")
	}
	view := compaction.RenderSpanView(span, inputLimit)
	view = compaction.TruncateToTokens(view, inputBudget)
	req := llm.CompletionRequest{
		ReasoningEffort: metadata.Config.ReasoningEffort,
		Verbosity:       metadata.Config.Verbosity,
		Model:           binding.model,
		Messages: []llm.ChatMessage{
			{Role: "system", Content: compactSystem},
			{Role: "user", Content: prefix + view},
		},
		Stream:    true,
		MaxTokens: intPtr(outputLimit),
	}
	prompt.ApplyGeneration(metadata.Config, &req)
	call, err := a.prepareProviderCall(binding, req)
	if err != nil {
		return "", err
	}
	res, err := a.streamPrepared(ctx, "compact", call, metadata, nil, nil)
	if err != nil {
		return "", err
	}
	if res.FinishReason != "stop" || len(res.ToolCalls) != 0 {
		return "", fmt.Errorf("summary did not complete normally (finish reason %q, tool calls %d)", res.FinishReason, len(res.ToolCalls))
	}
	out := strings.TrimSpace(res.Text)
	if out == "" {
		return "", fmt.Errorf("empty summary")
	}
	return out, nil
}

func intPtr(n int) *int { return &n }
