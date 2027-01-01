package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	"ccdp/internal/fsops"
	"ccdp/internal/goal"
	"ccdp/internal/llm"
	"ccdp/internal/messages"
	"ccdp/internal/prompt"
	"ccdp/internal/protocol"
	"ccdp/internal/session"
	"ccdp/internal/session/archive"
	"ccdp/internal/session/journal"
	"ccdp/internal/tools"
)

// truncateResult caps a tool result at maxChars, appending a marker when
// content was cut so the model knows the result was truncated.
func truncateResult(s string, maxChars int) string {
	if maxChars <= 0 {
		return ""
	}
	if len(s) <= maxChars {
		return s
	}
	marker := fmt.Sprintf("\n…[output truncated at %d chars, %d more available]", maxChars, len(s)-maxChars)
	if len(marker) >= maxChars {
		return messages.TruncateUTF8(s, maxChars)
	}
	cut := messages.TruncateUTF8(s, maxChars-len(marker))
	return cut + marker
}

func (a *Agent) todoSection() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	states := make([]tools.TodoState, 0, len(a.conversation.durable.Tasks))
	for _, task := range a.conversation.durable.Tasks {
		states = append(states, tools.TodoState{ID: task.TaskID, Content: task.Title, Status: task.Status, Priority: task.Priority})
	}
	return tools.TodoSection(states)
}

const maxImageBytes = 20 * 1024 * 1024

// freezeImageAttachments captures each authorized local image exactly once at
// input admission. Later requests use these bytes, not a changed source file.
func (a *Agent) freezeImageAttachments(text string) ([]messages.ImageAttachment, error) {
	a.mu.Lock()
	workspaceDir := a.services.cfg.Workspace
	policy := a.services.sandbox.Snapshot()
	a.mu.Unlock()
	paths := prompt.ImagePaths(text)
	attachments := make([]messages.ImageAttachment, 0, len(paths))
	var used int64
	for _, path := range paths {
		data, mediaType, err := imageBytesAtBudget(workspaceDir, path, prompt.MaxAttachmentBytes-used, policy.ResolveRead)
		if err != nil {
			return nil, fmt.Errorf("capture image %q: %w", path, err)
		}
		attachments = append(attachments, messages.ImageAttachment{Path: path, MediaType: mediaType, Data: data})
		used += int64(len(data))
	}
	return attachments, nil
}

func imageBytesAtBudget(workspaceDir, path string, budget int64, authorize func(string) (string, error)) ([]byte, string, error) {
	ext := strings.ToLower(filepath.Ext(path))
	mime := prompt.ImageMediaType(path)
	if mime == "" {
		return nil, "", fmt.Errorf("unsupported image extension %q", ext)
	}
	abs := path
	if !filepath.IsAbs(abs) {
		abs = filepath.Join(workspaceDir, abs)
	}
	root, err := filepath.Abs(workspaceDir)
	if err != nil {
		return nil, "", err
	}
	abs, err = filepath.Abs(abs)
	if err != nil {
		return nil, "", err
	}
	rel, err := filepath.Rel(root, abs)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil, "", fmt.Errorf("image path escapes workspace")
	}
	file, err := fsops.OpenAuthorizedRegular(root, abs, authorize)
	if err != nil {
		return nil, "", err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, "", err
	}
	if info.Size() > maxImageBytes {
		return nil, "", fmt.Errorf("image %q exceeds per-file limit", path)
	}
	if budget <= 0 || info.Size() > budget {
		return nil, "", fmt.Errorf("image %q exceeds total attachment limit", path)
	}
	readLimit := int64(maxImageBytes)
	if budget < readLimit {
		readLimit = budget
	}
	// Include one sentinel byte so a file that grows after Stat is rejected,
	// while never allocating beyond the remaining total attachment budget.
	data, err := io.ReadAll(io.LimitReader(file, readLimit+1))
	if err != nil {
		return nil, "", err
	}
	if len(data) > maxImageBytes {
		return nil, "", fmt.Errorf("image %q exceeds per-file limit", path)
	}
	if int64(len(data)) > budget {
		return nil, "", fmt.Errorf("image %q exceeds total attachment limit", path)
	}
	return data, mime, nil
}

func (a *Agent) frozenImageBytes(attachment messages.ImageAttachment) ([]byte, error) {
	if attachment.BlobHash == "" {
		return append([]byte(nil), attachment.Data...), nil
	}
	p := a.persistenceHandle()
	if p == nil {
		return nil, errors.New("agent: image artifact store is unavailable")
	}
	artifacts, err := p.RequestArtifacts()
	if err != nil {
		return nil, err
	}
	return artifacts.Read(session.BlobRef{Hash: attachment.BlobHash, Size: attachment.BlobSize, MediaType: attachment.MediaType}, maxImageBytes)
}

const (
	requestWireFormat           = journal.RequestWireFormat
	requestAdapterVersion       = "ccdp-llm-completion-v1"
	requestWireMaxBytes   int64 = session.DefaultMaxBlobBytes
)

var (
	ErrPreparedRequestNotFound       = archive.ErrPreparedRequestNotFound
	ErrPreparedRequestNotRebuildable = archive.ErrPreparedRequestNotRebuildable
	ErrPreparedRequestBlobMissing    = journal.ErrBlobMissing
	ErrPreparedRequestBlobCorrupt    = journal.ErrBlobCorrupt
)

// requestAttempt is the opaque hand-off between the provider call site and
// finishRequestAttempt. Completion uses the persistence-owned index of
// committed request metadata; caller mutations cannot rewrite that identity.
// Full wire reconstruction is reserved for explicit diagnostic reads.
type requestAttempt struct {
	goalOwner      goalAccountTarget
	goalID         string
	estimatedInput int
	AttemptID      string
	RequestID      string
	Manifest       session.RequestManifest

	// These values are captured while RequestPrepared is admitted. They are
	// deliberately not looked up again in finishRequestAttempt: credentials
	// used only for diagnostic redaction and the prompt baseline must describe the same frozen step even if config/history changes while
	// the provider is streaming.
	apiKey     string
	historyLen int
}

func (p *sessionPersistence) poisonRequestJournal(err error) {
	var writer *journal.Writer
	if p != nil {
		writer = p.Writer
	}
	writer.PoisonRequestJournal(err)
}

func (a *Agent) poisonRequestJournal(err error) error {
	if err == nil {
		return nil
	}
	if a != nil {
		if p := a.persistenceHandle(); p != nil {
			p.poisonRequestJournal(err)
		}
		a.markPersistenceFailure(err)
	}
	return err
}

var requestIDCounter uint64

func newRequestJournalID(prefix string) string {
	seq := atomic.AddUint64(&requestIDCounter, 1)
	return messages.StableID(prefix, struct {
		Now int64
		Seq uint64
	}{time.Now().UTC().UnixNano(), seq})
}

// recordPreparedRequest durably records the exact request body before the
// provider call begins. req is already frozen by the provider adapter and
// must carry Stream=true; metadata belongs to the same frozen request.
// This method never edits the prompt or reads live request settings.
func (a *Agent) recordPreparedRequest(ctx context.Context, purpose, providerName, endpoint string, req llm.CompletionRequest, metadata requestJournalMetadata) (requestAttempt, error) {
	var zero requestAttempt
	if a == nil {
		return zero, errors.New("agent: nil agent")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	goalOwner, goalID := a.goalAccount()
	goalSessionID := ""
	if goalOwner != nil {
		goalSessionID = goalOwner.SessionID()
	}
	p := a.persistenceHandle()
	fail := func(err error) (requestAttempt, error) {
		if isRequestContextAbort(err) {
			// A caller cancelling a preparation before the provider starts is a
			// normal control-flow outcome. No durable fact was accepted, so it
			// must not permanently poison an otherwise healthy session.
			return zero, err
		}
		return zero, a.poisonRequestJournal(err)
	}
	if p == nil {
		return fail(errors.New("agent: session persistence is unavailable"))
	}
	if err := a.persistenceFailure(); err != nil {
		return zero, err
	}
	if err := ctx.Err(); err != nil {
		return fail(err)
	}
	if !req.Stream {
		return fail(errors.New("agent: prepared request must have stream=true"))
	}
	if strings.TrimSpace(req.Model) == "" {
		return fail(errors.New("agent: prepared request model is required"))
	}
	providerName = strings.TrimSpace(providerName)
	if providerName == "" {
		return fail(errors.New("agent: prepared request provider is required"))
	}
	purpose = strings.TrimSpace(purpose)
	if purpose == "" {
		return fail(errors.New("agent: prepared request purpose is required"))
	}
	safeEndpoint, err := sanitizeRequestEndpoint(endpoint)
	if err != nil {
		return fail(err)
	}
	wire, err := json.Marshal(req)
	if err != nil {
		return fail(fmt.Errorf("agent: marshal prepared request: %w", err))
	}
	if len(wire) == 0 || int64(len(wire)) > requestWireMaxBytes {
		return fail(fmt.Errorf("%w: request wire exceeds %d bytes", session.ErrTooLarge, requestWireMaxBytes))
	}
	sum := sha256.Sum256(wire)
	digest := hex.EncodeToString(sum[:])

	// The owner admits the frozen source metadata, even when a settings
	// change or history append completes before artifact I/O begins.
	sessionID := p.Identity()
	sourceRevision := metadata.SettingsRevision
	if sourceRevision == 0 {
		sourceRevision = metadata.ContextRevision
	}
	if metadata.HistoryLen < 0 {
		return fail(errors.New("agent: request history length must not be negative"))
	}
	if sourceRevision == 0 {
		sourceRevision = 1
	}
	reservedOutput := metadata.Config.MaxOutputTokensFor(req.Model)
	_, apiKey := metadata.Config.EndpointFor(req.Model)
	turnID := fmt.Sprintf("turn-%d", metadata.Turn)
	stepID := fmt.Sprintf("step-%d", metadata.Step)
	requestID := newRequestJournalID("request")
	if req.MaxTokens != nil && *req.MaxTokens > 0 {
		reservedOutput = *req.MaxTokens
	}
	reservedInput := len(wire)
	reservedUsage := session.Usage{InputTokens: int64(reservedInput), OutputTokens: int64(reservedOutput), TotalTokens: int64(reservedInput) + int64(reservedOutput), TurnCount: 1}
	manifest := session.RequestManifest{
		ReservedUsage: &reservedUsage,
		GoalSessionID: goalSessionID, GoalID: goalID,
		RequestID: requestID, SessionID: sessionID, TurnID: turnID, StepID: stepID,
		OperationID: fmt.Sprintf("%s/%s", turnID, stepID), Purpose: purpose,
		Model: req.Model, Provider: providerName, Endpoint: safeEndpoint,
		AdapterVersion: requestAdapterVersion,
		WireFormat:     requestWireFormat, Digest: digest,
		SourceRevision: sourceRevision,
	}
	artifacts, err := p.RequestArtifacts()
	if err != nil {
		return fail(err)
	}
	ref, err := artifacts.PutContext(ctx, wire)
	if err != nil {
		return fail(fmt.Errorf("agent: persist prepared request blob: %w", err))
	}
	if !strings.EqualFold(ref.Hash, digest) || ref.Size != int64(len(wire)) {
		return fail(fmt.Errorf("%w: prepared request blob identity mismatch", ErrPreparedRequestBlobCorrupt))
	}
	manifest.WireBody = &ref
	storedWire, err := artifacts.Read(ref, requestWireMaxBytes)
	if err != nil {
		return fail(fmt.Errorf("agent: verify prepared request blob: %w", archive.ClassifyRequestBlobError(err)))
	}
	if !bytes.Equal(storedWire, wire) {
		return fail(fmt.Errorf("%w: prepared request blob bytes changed", ErrPreparedRequestBlobCorrupt))
	}
	if err := ctx.Err(); err != nil {
		return fail(err)
	}
	if err := a.admitPreparedRequest(ctx, manifest); err != nil {
		return fail(err)
	}
	return requestAttempt{
		goalOwner: goalOwner, goalID: goalID, estimatedInput: llm.EstimateRequestBudget(req, 0).InputTokens,
		AttemptID: newRequestJournalID("attempt"), RequestID: requestID, Manifest: manifest,
		apiKey: apiKey, historyLen: metadata.HistoryLen,
	}, nil
}

func isRequestContextAbort(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func (p *sessionPersistence) loadPreparedRequest(requestID string) (archive.PreparedRequest, error) {
	if p == nil {
		return archive.PreparedRequest{}, errors.New("agent: nil session persistence")
	}
	records, blobs, _, err := p.ReadSnapshot()
	if err != nil {
		return archive.PreparedRequest{}, err
	}
	prepared, err := archive.PreparedFromRecords(records, blobs, requestID)

	if err == nil && prepared.Manifest.SessionID != "" && p.Identity() != "" && prepared.Manifest.SessionID != p.Identity() {
		return archive.PreparedRequest{}, fmt.Errorf("%w: prepared request session mismatch", ErrPreparedRequestBlobCorrupt)
	}
	return prepared, err
}

// LoadPreparedRequest loads and verifies a frozen request from a JSONL
// session directory. Legacy sessions without RequestPrepared/wire facts are
// reported unavailable rather than being given a fabricated request.
func LoadPreparedRequest(sessionRoot, sessionID, requestID string) (llm.CompletionRequest, error) {
	store, err := session.OpenJSONLReadOnly(sessionRoot, sessionID)
	if err != nil {
		return llm.CompletionRequest{}, err
	}
	defer store.Close()
	blobs := session.OpenArtifactStoreReadOnly(store.Dir())
	prepared, err := archive.ReadPreparedRequest(store, blobs, requestID)
	if err != nil {
		return llm.CompletionRequest{}, err
	}
	if prepared.Manifest.SessionID != "" && prepared.Manifest.SessionID != sessionID {
		return llm.CompletionRequest{}, fmt.Errorf("%w: prepared request session mismatch", ErrPreparedRequestBlobCorrupt)
	}
	return prepared.Request, nil
}

func (a *Agent) LoadPreparedRequest(requestID string) (llm.CompletionRequest, error) {
	if a == nil {
		return llm.CompletionRequest{}, errors.New("agent: nil agent")
	}
	p := a.persistenceHandle()
	if p == nil {
		return llm.CompletionRequest{}, errors.New("agent: session persistence is unavailable")
	}
	prepared, err := p.loadPreparedRequest(requestID)
	if err != nil {
		return llm.CompletionRequest{}, err
	}
	return prepared.Request, nil
}

var (
	requestAuthErrorRE = regexp.MustCompile(`(?i)(authorization\s*[:=]\s*(?:bearer\s+)?|api[_-]?key\s*[:=]\s*|token\s*[:=]\s*)([^\s,;"'}]+)`)
	requestURLRE       = regexp.MustCompile(`(?i)https?://[^\s"'<>]+`)
)

func safeAttemptError(err error, secret, endpoint string) string {
	if err == nil {
		return ""
	}
	s := err.Error()
	if secret != "" {
		s = strings.ReplaceAll(s, secret, "[redacted]")
	}
	// Do not persist URL userinfo or query strings from url.Error. Endpoint
	// itself has already been stripped in the manifest; this handles provider
	// diagnostics that repeat the original unsanitized URL.
	s = requestURLRE.ReplaceAllStringFunc(s, func(rawURL string) string {
		parsed, parseErr := url.Parse(rawURL)
		if parseErr != nil {
			return "[redacted-url]"
		}
		parsed.User = nil
		parsed.RawQuery = ""
		parsed.ForceQuery = false
		parsed.Fragment = ""
		return parsed.String()
	})
	if endpoint != "" {
		if parsed, parseErr := url.Parse(endpoint); parseErr == nil {
			parsed.User = nil
			parsed.RawQuery = ""
			parsed.ForceQuery = false
			parsed.Fragment = ""
			s = strings.ReplaceAll(s, endpoint, parsed.String())
		}
	}
	s = requestAuthErrorRE.ReplaceAllString(s, `${1}[redacted]`)
	if len(s) > 4096 {
		s = s[:4096] + "…"
	}
	return s
}

func sanitizeRequestEndpoint(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("agent: invalid provider endpoint: %w", err)
	}
	u.User = nil
	u.RawQuery = ""
	u.ForceQuery = false
	u.Fragment = ""
	result := strings.TrimSpace(u.String())
	if strings.ContainsAny(result, "\r\n") {
		return "", errors.New("agent: provider endpoint contains a newline")
	}
	return result, nil
}

// requestCompleted contains only the immutable accounting input. Provider
// content and tool calls stay with the worker; their estimate is frozen here.
// This reliable message outlives the request's execution context.
type requestCompleted struct {
	attempt       requestAttempt
	usage         llm.StreamResult
	callErr       error
	goalTokens    int64
	goalEstimated bool
	result        chan requestSettlementResult
}

func (requestCompleted) ownerControlMessage() {}

type requestSettlement struct {
	attempt     session.Attempt
	manifest    session.RequestManifest
	usage       protocol.UsageSnapshot
	applied     bool
	goalChanged bool
}
type requestSettlementResult struct {
	settlement requestSettlement
	err        error
}

func (a *Agent) finishRequestAttempt(attempt requestAttempt, result llm.StreamResult, callErr error) error {
	if a == nil {
		return errors.New("agent: nil agent")
	}
	tokens, estimated := goal.AttemptTokens(attempt.estimatedInput, result)
	if llm.RejectedBeforeExecution(callErr) {
		tokens, estimated = 0, false
	}
	completed := requestCompleted{
		attempt: requestAttempt{AttemptID: attempt.AttemptID, RequestID: attempt.RequestID, apiKey: attempt.apiKey, historyLen: attempt.historyLen},
		usage:   llm.StreamResult{PromptTokens: result.PromptTokens, CompletionTok: result.CompletionTok, CachedTokens: result.CachedTokens, CacheReported: result.CacheReported},
		callErr: callErr, goalTokens: tokens, goalEstimated: estimated,
		result: make(chan requestSettlementResult, 1),
	}
	var settled requestSettlement
	var err error

	a.ensureRun()
	select {
	case a.owner.control <- completed:
	case <-a.owner.done:
		return session.ErrClosed
	}
	select {
	case outcome := <-completed.result:
		settled, err = outcome.settlement, outcome.err
	case <-a.owner.done:
		return session.ErrClosed
	}

	if err != nil {
		return err
	}
	// Cross-session accounting and arbitrary plugin callbacks run outside the
	// owner. A subscriber may synchronously Submit back into this session.
	if err := a.accountDescendantAttempt(settled.attempt); err != nil {
		return err
	}
	if settled.goalChanged {
		a.publishGoal()
	}
	if attempt.goalOwner != nil && attempt.goalOwner != a {
		if err := attempt.goalOwner.accountGoalFinished(settled.manifest, settled.attempt, true); err != nil {
			return err
		}
	}
	return nil
}

func (a *Agent) settleRequestCompleted(completed requestCompleted) (requestSettlement, error) {
	attempt, result, callErr := completed.attempt, completed.usage, completed.callErr
	if a == nil {
		return requestSettlement{}, errors.New("agent: nil agent")
	}
	if strings.TrimSpace(attempt.AttemptID) == "" || strings.TrimSpace(attempt.RequestID) == "" {
		return requestSettlement{}, a.poisonRequestJournal(errors.New("agent: request attempt identity is required"))
	}
	if result.PromptTokens < 0 || result.CompletionTok < 0 || result.CachedTokens < 0 {
		return requestSettlement{}, a.poisonRequestJournal(errors.New("agent: provider usage must not be negative"))
	}
	if err := a.persistenceFailure(); err != nil {
		return requestSettlement{}, err
	}
	p := a.persistenceHandle()
	if p == nil {
		err := a.poisonRequestJournal(errors.New("agent: session persistence is unavailable"))
		return requestSettlement{}, err
	}
	manifest, err := p.CommittedRequestManifest(attempt.RequestID)
	if err != nil {
		err = a.poisonRequestJournal(err)
		return requestSettlement{}, err
	}
	if manifest.SessionID != "" && p.Identity() != "" && manifest.SessionID != p.Identity() {
		err := a.poisonRequestJournal(errors.New("agent: prepared request session mismatch"))
		return requestSettlement{}, err
	}
	inputTokens, outputTokens, cachedTokens := result.PromptTokens, result.CompletionTok, result.CachedTokens
	outcome := "success"
	if callErr != nil {
		if isRequestContextAbort(callErr) {
			outcome = "cancelled"
		} else {
			outcome = "error"
		}
	}
	cache := protocol.CacheStats{Tracking: true, InputTokens: inputTokens}
	if result.CacheReported && cachedTokens >= 0 && cachedTokens <= inputTokens {
		cache.CachedTokens = cachedTokens
		cache.ReportedInputTokens = inputTokens
	}
	usage := session.Usage{
		Cache:       cache,
		InputTokens: int64(inputTokens), OutputTokens: int64(outputTokens),
		CachedTokens: int64(cachedTokens), TotalTokens: int64(inputTokens) + int64(outputTokens),
		TurnCount: 1,
	}
	a.mu.Lock()
	currentUsage := a.runtimeUsageLocked()
	a.mu.Unlock()
	goalTokens, goalEstimated := completed.goalTokens, completed.goalEstimated
	finishedAt := time.Now().UTC()
	attemptEvent := session.AttemptFinished{Attempt: session.Attempt{
		GoalTokens: goalTokens, GoalTokensEstimated: goalEstimated,
		AttemptID: attempt.AttemptID, RequestID: attempt.RequestID,
		SessionID: manifest.SessionID, TurnID: manifest.TurnID,
		StepID: manifest.StepID, Purpose: manifest.Purpose,
		Provider: manifest.Provider, Model: manifest.Model,
		Endpoint: manifest.Endpoint, Outcome: outcome,
		Error: safeAttemptError(callErr, attempt.apiKey, manifest.Endpoint),
		Usage: usage, FinishedAt: finishedAt,
	}}
	if prior, ok := p.Writer.CompletedAttempt(attempt.RequestID); ok {
		retry := attemptEvent.Attempt
		retry.FinishedAt = prior.FinishedAt
		if retry != prior {
			return requestSettlement{}, a.poisonRequestJournal(errors.New("agent: request already settled with different data"))
		}
		return requestSettlement{attempt: prior, manifest: manifest, usage: currentUsage}, nil
	}
	candidate, err := addRuntimeUsage(currentUsage, usage, true)
	if err != nil {
		return requestSettlement{}, a.poisonRequestJournal(err)
	}
	absolute := session.Usage{
		InputTokens: int64(candidate.InputTokens), OutputTokens: int64(candidate.OutputTokens),
		CachedTokens: int64(candidate.CachedTokens), Cache: candidate.Cache, TotalTokens: int64(candidate.InputTokens + candidate.OutputTokens),
		TurnCount: int64(candidate.TurnCount),
	}
	revision := uint64(p.CurrentCursor() + 1)
	facts := []session.Event{attemptEvent, session.UsageChanged{Revision: revision, Usage: absolute}}
	var goalFact *session.GoalChanged
	if manifest.GoalSessionID == a.conversation.sessionID && manifest.GoalID != "" {
		goalFact, err = a.prepareGoalAccountingLocked(manifest, attemptEvent.Attempt)
		if err != nil {
			return requestSettlement{}, a.poisonRequestJournal(err)
		}
		if goalFact != nil {
			facts = append(facts, *goalFact)
		}
	}
	if _, err := p.Commit(session.Batch{
		TransactionID: "attempt-finished-" + attempt.AttemptID,
		Events:        facts,
	}); err != nil {
		err = a.poisonRequestJournal(fmt.Errorf("agent: persist AttemptFinished: %w", err))
		return requestSettlement{}, err
	}
	if goalFact != nil {
		a.applyGoalAccounting(*goalFact)
	}
	a.mu.Lock()
	// Main requests establish the same prompt-token baseline the old usage
	// path established. Guardian/sub-agent callers can retain their separate
	// history baseline by using their own purpose.
	if callErr == nil && (manifest.Purpose == "main" || manifest.Purpose == "chat" || manifest.Purpose == "completion" || manifest.Purpose == "task" || manifest.Purpose == "guardian") {
		a.turn.tokenBaseline.promptTokens = inputTokens
		a.turn.tokenBaseline.historyLen = attempt.historyLen
	}
	a.mu.Unlock()
	// Publish the committed projection before returning to the worker, which
	// performs cross-session transfers and invokes arbitrary plugin callbacks.
	a.emit(protocol.EventView{Kind: protocol.EventUsage, Usage: &candidate})
	return requestSettlement{applied: true, attempt: attemptEvent.Attempt, manifest: manifest, usage: candidate, goalChanged: goalFact != nil}, nil
}

type accountingAttempt struct {
	manifest  session.RequestManifest
	attempt   session.Attempt
	recovered bool
}

// RequestPrepared and AttemptFinished are the accounting lifecycle for both
// token accounting and goal budgets. Recovery must include requests whose provider outcome
// was never committed, using the upper bound captured before execution.
func (a *Agent) requestAccountingAttempts(id string, records []session.Record, include func(session.RequestManifest) bool) ([]accountingAttempt, error) {
	manifests := map[string]session.RequestManifest{}
	finished := map[string]bool{}
	var order []string
	for _, record := range records {
		switch fact := session.EventPointer(record.Event).(type) {
		case *session.RequestPrepared:
			if fact.Manifest.SessionID == id {
				if _, exists := manifests[fact.Manifest.RequestID]; !exists {
					order = append(order, fact.Manifest.RequestID)
				}
				manifests[fact.Manifest.RequestID] = fact.Manifest
			}
		case *session.AttemptFinished:
			finished[fact.Attempt.RequestID] = true
		}
	}
	var attempts []accountingAttempt
	for _, record := range records {
		if fact, ok := session.EventPointer(record.Event).(*session.AttemptFinished); ok {
			manifest := manifests[fact.Attempt.RequestID]
			if include == nil || include(manifest) {
				attempts = append(attempts, accountingAttempt{manifest: manifest, attempt: fact.Attempt})
			}
		}
	}
	for _, requestID := range order {
		manifest := manifests[requestID]
		if finished[requestID] || include != nil && !include(manifest) || a.requestAdmittedInProcess(id, requestID) {
			continue
		}
		if manifest.ReservedUsage == nil {
			return nil, fmt.Errorf("request %s in session %s has unknown usage and no durable settlement bound", requestID, id)
		}
		usage := *manifest.ReservedUsage
		usage.Cache = protocol.CacheStats{Tracking: true, InputTokens: int(usage.InputTokens)}
		usage.TurnCount = 1
		attempts = append(attempts, accountingAttempt{manifest: manifest, recovered: true, attempt: session.Attempt{
			AttemptID: messages.StableID("recovered", []string{id, requestID}), RequestID: requestID,
			SessionID: id, TurnID: manifest.TurnID, StepID: manifest.StepID, Purpose: manifest.Purpose,
			Provider: manifest.Provider, Model: manifest.Model, Endpoint: manifest.Endpoint,
			Outcome: "unknown", Error: "process ended before provider usage was committed; settled at the reserved upper bound",
			Usage: usage, UsageEstimated: true, GoalTokens: usage.TotalTokens, GoalTokensEstimated: true,
		}})
	}
	return attempts, nil
}

// Only the current writer knows which requests belong to this process. A
// child's log can be read during a live goal resume, so consult its writer too.
func (a *Agent) requestAdmittedInProcess(sessionID, requestID string) bool {
	var owner interface{ RequestAdmitted(string) bool } = a
	if sessionID != a.conversation.sessionID {
		if a.services.supervisor == nil {
			return false
		}
		run := a.services.supervisor.Directory().Current(protocol.SessionID(sessionID))
		if run == nil {
			return false
		}
		run.Mu.Lock()
		owner = run.Agent
		run.Mu.Unlock()
		if owner == nil {
			return false
		}
	}
	return owner.RequestAdmitted(requestID)
}

// Root-local unknown attempts commit their completion, usage and goal charge
// together. Descendants transfer the same stable recovery ID through existing
// shared usage/goal accounting and can commit it locally if later reopened.
func (a *Agent) accountRecoveredOwnAttempt(entry accountingAttempt) error {
	p := a.persistenceHandle()
	if p == nil {
		return errors.New("request recovery persistence unavailable")
	}
	if p.RequestFinished(entry.attempt.RequestID) || p.RequestAdmitted(entry.attempt.RequestID) {
		return nil
	}
	a.mu.Lock()
	u := a.runtimeUsageLocked()
	a.mu.Unlock()
	charge := entry.attempt.Usage
	charge.TurnCount = 1
	u, err := addRuntimeUsage(u, charge, true)
	if err != nil {
		return a.poisonRequestJournal(err)
	}
	entry.attempt.FinishedAt = time.Now().UTC()
	goalFact, err := a.prepareGoalAccountingLocked(entry.manifest, entry.attempt)
	if err != nil {
		return a.poisonRequestJournal(err)
	}
	facts := []session.Event{session.AttemptFinished{Attempt: entry.attempt}, session.UsageChanged{Usage: session.Usage{
		InputTokens: int64(u.InputTokens), OutputTokens: int64(u.OutputTokens), CachedTokens: int64(u.CachedTokens),
		TotalTokens: int64(u.InputTokens) + int64(u.OutputTokens), Cache: u.Cache, TurnCount: int64(u.TurnCount),
	}}}
	if goalFact != nil {
		facts = append(facts, *goalFact)
	}
	if _, err := p.CommitEvents("recover-request-"+entry.attempt.RequestID, facts...); err != nil {
		return a.poisonRequestJournal(err)
	}
	if goalFact != nil {
		a.applyGoalAccounting(*goalFact)
	}
	a.mu.Lock()
	a.mu.Unlock()
	a.emit(protocol.EventView{Kind: protocol.EventUsage, Usage: &u})
	a.emitStatus("recovered request %s; token usage estimated conservatively for %d input and %d output tokens", entry.attempt.RequestID, charge.InputTokens, charge.OutputTokens)
	return nil
}
