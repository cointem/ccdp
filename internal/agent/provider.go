package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"ccdp/internal/config"
	"ccdp/internal/llm"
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
