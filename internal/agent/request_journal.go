package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	"ccdp/internal/llm"
	"ccdp/internal/messages"
	"ccdp/internal/session"
	"ccdp/internal/session/archive"
	"ccdp/internal/session/journal"
)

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
