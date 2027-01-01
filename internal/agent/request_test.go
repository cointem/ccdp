package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ccdp/internal/config"
	"ccdp/internal/llm"
	"ccdp/internal/messages"
	"ccdp/internal/permissions"
	"ccdp/internal/protocol"
	"ccdp/internal/session"
	"ccdp/internal/session/archive"
)

func newJournalAgent(t testing.TB, memory bool) (*Agent, *sessionPersistence, *config.Config) {
	t.Helper()
	root := t.TempDir()
	cfg := config.Default()
	cfg.Workspace = root
	cfg.SessionDir = filepath.Join(root, "sessions")
	cfg.Model = "journal-model"

	cfg.NoSessionPersistence = memory
	cfg.SessionID = "journal-session"
	a, err := testNew(t, &cfg)
	if err != nil {
		t.Fatal(err)
	}
	a.mu.Lock()
	a.sequences.settingsRev, a.sequences.contextRev = 7, 9
	a.sequences.turnSeq, a.sequences.stepSeq = 2, 4
	a.mu.Unlock()
	t.Cleanup(a.Close)
	return a, a.persistenceHandle(), a.services.cfg
}

func journalRequest() llm.CompletionRequest {
	return llm.CompletionRequest{
		Model: "journal-model",
		Messages: []llm.ChatMessage{{
			Role:    "user",
			Content: "Keep this ordinary prompt text: Authorization: prompt-value",
		}},
		Tools: []llm.ToolDef{{Type: "function", Function: llm.FuncDef{
			Name: "Read", Description: "read a file", Parameters: map[string]any{"type": "object"},
		}}},
		Stream: true,
	}
}

func TestGoalEstimateCountsModelInputOnce(t *testing.T) {
	a, _, _ := newJournalAgent(t, true)
	req := journalRequest()
	text := strings.Repeat("stable project instructions ", 200)
	req.Messages = append([]llm.ChatMessage{{Role: "system", Content: text}}, req.Messages...)
	req.SystemBlocks = []llm.SystemBlock{{Text: text, Cacheable: true}}
	req.Messages = append(req.Messages, llm.ChatMessage{Role: "system", ToolUpdate: &messages.ToolUpdate{Initial: true, Added: []messages.ToolDefinition{{Name: "Read", Description: "read a file", Parameters: map[string]any{"type": "object"}}}}})
	attempt, err := a.recordPreparedRequest(context.Background(), "main", "provider", "", req, testRequestMetadata(a))
	if err != nil {
		t.Fatal(err)
	}
	// These alternate wire representations repeat text in the journal JSON,
	// but providers receive one system prefix and one current tool catalog.
	plain := req
	plain.SystemBlocks = nil
	plain.Messages = plain.Messages[:len(plain.Messages)-1]
	want := llm.EstimateRequestBudget(plain, 0).InputTokens
	if attempt.estimatedInput < want || attempt.estimatedInput > want+16 {
		t.Fatalf("goal input estimate counted journal duplicates: got=%d model=%d", attempt.estimatedInput, want)
	}
}

func TestRequestJournalReconstructsExactWireMemoryAndDisk(t *testing.T) {
	for _, memory := range []bool{true, false} {
		t.Run(map[bool]string{true: "memory", false: "disk"}[memory], func(t *testing.T) {
			a, p, cfg := newJournalAgent(t, memory)
			req := journalRequest()
			metadata := requestJournalMetadata{
				Config: cfg.Clone(), SettingsRevision: 31, ContextRevision: 41,
				Turn: 12, Step: 13, HistoryLen: 17,
			}
			attempt, err := a.recordPreparedRequest(context.Background(), "main", "provider-a", "https://user:pass@example.test/v1/chat?api_key=url-secret", req, metadata)
			if err != nil {
				t.Fatal(err)
			}
			if attempt.Manifest.SessionID != "journal-session" || attempt.Manifest.TurnID != "turn-12" || attempt.Manifest.StepID != "step-13" || attempt.Manifest.SourceRevision != 31 {
				t.Fatalf("manifest metadata = %+v", attempt.Manifest)
			}
			if attempt.Manifest.Endpoint != "https://example.test/v1/chat" || strings.Contains(attempt.Manifest.Endpoint, "url-secret") {
				t.Fatalf("endpoint was not sanitized: %q", attempt.Manifest.Endpoint)
			}
			if attempt.Manifest.WireBody == nil || attempt.Manifest.WireBody.Hash != attempt.Manifest.Digest {
				t.Fatalf("wire digest = %+v / %q", attempt.Manifest.WireBody, attempt.Manifest.Digest)
			}
			loaded, err := a.LoadPreparedRequest(attempt.RequestID)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(req, loaded) {
				t.Fatalf("reconstructed request differs:\nwant=%+v\ngot=%+v", req, loaded)
			}
			wire, err := json.Marshal(req)
			if err != nil {
				t.Fatal(err)
			}
			prepared, err := p.loadPreparedRequest(attempt.RequestID)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(wire, prepared.Wire) {
				t.Fatalf("wire changed during journal round trip:\nwant=%s\ngot=%s", wire, prepared.Wire)
			}
			if !memory {
				if _, err := os.Stat(filepath.Join(cfg.SessionDir, "journal-session", "blobs", attempt.Manifest.WireBody.Hash)); err != nil {
					t.Fatalf("wire blob missing on disk: %v", err)
				}
			} else if _, err := os.Stat(cfg.SessionDir); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("memory mode touched disk: stat=%v", err)
			}
			if err := a.finishRequestAttempt(attempt, llm.StreamResult{PromptTokens: 11, CompletionTok: 5, CachedTokens: 2, CacheReported: true}, nil); err != nil {
				t.Fatal(err)
			}
			if got := a.Usage(); got.InputTokens != 11 || got.OutputTokens != 5 || got.CachedTokens != 2 || got.Cache.InputTokens != 11 || got.Cache.ReportedInputTokens != 11 || got.Cache.CachedTokens != 2 || got.TurnCount != 1 {
				t.Fatalf("live usage = %+v", got)
			}
			records, err := p.Read(session.Beginning)
			if err != nil {
				t.Fatal(err)
			}
			var finished int
			var absolute *session.UsageChanged
			for _, record := range records {
				switch event := record.Event.(type) {
				case *session.AttemptFinished:
					finished++
				case *session.UsageChanged:
					copy := *event
					absolute = &copy
				}
			}
			if finished != 1 || absolute == nil || absolute.Usage.InputTokens != 11 || absolute.Usage.TotalTokens != 16 {
				t.Fatalf("journal accounting records=%d absolute=%+v", finished, absolute)
			}
		})
	}
}

// Unit fixtures capture request metadata explicitly, like the provider paths
// do before handing the prepared request to the journal.
func testRequestMetadata(a *Agent) requestJournalMetadata {
	a.mu.Lock()
	defer a.mu.Unlock()
	return requestJournalMetadata{
		Config:           a.services.cfg.Clone(),
		SettingsRevision: a.sequences.settingsRev,
		ContextRevision:  a.sequences.contextRev,
		CatalogVersion:   a.sequences.catalogVersion,
		Turn:             a.sequences.turnSeq,
		Step:             a.sequences.stepSeq,
		HistoryLen:       len(a.historyLocked()),
	}
}

func TestRequestJournalBlobMissingAndTamperedAreExplicit(t *testing.T) {
	a, p, cfg := newJournalAgent(t, false)
	attempt, err := a.recordPreparedRequest(context.Background(), "main", "provider-a", "https://example.test/v1", journalRequest(), testRequestMetadata(a))
	if err != nil {
		t.Fatal(err)
	}
	blobPath := filepath.Join(cfg.SessionDir, "journal-session", "blobs", attempt.Manifest.WireBody.Hash)
	if err := os.WriteFile(blobPath, []byte(`{"model":"tampered","stream":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadPreparedRequest(cfg.SessionDir, "journal-session", attempt.RequestID); !errors.Is(err, ErrPreparedRequestBlobCorrupt) {
		t.Fatalf("tampered load err=%v, want blob corruption", err)
	}
	if err := os.Remove(blobPath); err != nil {
		t.Fatal(err)
	}
	if _, err := a.LoadPreparedRequest(attempt.RequestID); !errors.Is(err, ErrPreparedRequestBlobMissing) {
		t.Fatalf("missing load err=%v, want missing blob", err)
	}
	if p.Failure() != nil {
		t.Fatalf("read-only load should not poison writer: %v", p.Failure())
	}
}

func TestRequestJournalFailurePoisonsAdmissionButCancellationDoesNot(t *testing.T) {
	a, p, _ := newJournalAgent(t, true)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := a.recordPreparedRequest(ctx, "main", "provider-a", "https://example.test/v1", journalRequest(), testRequestMetadata(a)); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled prepare err=%v", err)
	}
	if got := a.persistenceFailure(); got != nil {
		t.Fatalf("cancelled prepare poisoned persistence: %v", got)
	}
	backend := journalBackend(t, p)
	backend.mu.Lock()
	underlying := backend.store
	backend.store = failingCommitStore{Store: underlying}
	backend.mu.Unlock()
	if _, err := a.recordPreparedRequest(context.Background(), "main", "provider-a", "https://example.test/v1", journalRequest(), testRequestMetadata(a)); !errors.Is(err, session.ErrPersistenceFailed) {
		t.Fatalf("failed RequestPrepared err=%v", err)
	}
	if err := a.persistenceFailure(); !errors.Is(err, session.ErrPersistenceFailed) {
		t.Fatalf("failed prepare did not poison runtime: %v", err)
	}
}

func TestRequestJournalAttemptErrorRedactsURLAndConfiguredKey(t *testing.T) {
	a, _, cfg := newJournalAgent(t, true)
	cfg.APIKey = "config-secret"
	cfg.Providers = map[string]config.ProviderConfig{
		"provider-a": {BaseURL: "https://example.test/v1", APIKey: "provider-secret", Models: []string{"journal-model"}},
	}
	metadata := requestJournalMetadata{Config: cfg.Clone(), SettingsRevision: 2, Turn: 1, Step: 1, HistoryLen: 3}
	attempt, err := a.recordPreparedRequest(context.Background(), "main", "provider-a", "https://example.test/v1", journalRequest(), metadata)
	if err != nil {
		t.Fatal(err)
	}
	a.mu.Lock()
	a.turn.tokenBaseline.promptTokens = 99
	a.turn.tokenBaseline.historyLen = 77
	a.mu.Unlock()
	networkErr := &url.Error{Op: "Post", URL: "https://user:pass@example.test/v1/chat?api_key=provider-secret&foo=query-secret", Err: errors.New("Authorization: Bearer provider-secret")}
	if err := a.finishRequestAttempt(attempt, llm.StreamResult{}, networkErr); err != nil {
		t.Fatal(err)
	}
	records, err := a.persistenceHandle().Read(session.Beginning)
	if err != nil {
		t.Fatal(err)
	}
	for _, record := range records {
		if event, ok := record.Event.(*session.AttemptFinished); ok {
			if strings.Contains(event.Attempt.Error, "provider-secret") || strings.Contains(event.Attempt.Error, "query-secret") || strings.Contains(event.Attempt.Error, "user:pass") {
				t.Fatalf("secret leaked in attempt error: %q", event.Attempt.Error)
			}
			if !strings.Contains(event.Attempt.Error, "example.test/v1/chat") {
				t.Fatalf("safe endpoint context lost: %q", event.Attempt.Error)
			}
			a.mu.Lock()
			baseline := a.turn.tokenBaseline
			a.mu.Unlock()
			if baseline.promptTokens != 99 || baseline.historyLen != 77 {
				t.Fatalf("failed attempt changed token baseline: %+v", baseline)
			}
			return
		}
	}
	t.Fatal("AttemptFinished was not recorded")
}

func TestRequestJournalUsesFrozenMetadataThroughSettlement(t *testing.T) {
	a, _, cfg := newJournalAgent(t, true)
	cfg.Providers = map[string]config.ProviderConfig{
		"provider-a": {
			BaseURL: "https://example.test/v1", APIKey: "frozen-key",
			Models:       []string{"journal-model"},
			ModelConfigs: map[string]config.ModelConfig{"journal-model": {MaxOutputTokens: 1234}},
		},
	}

	stepConfig := cloneConfig(cfg)
	metadata := requestJournalMetadata{
		Config: stepConfig, SettingsRevision: 8, Turn: 4, Step: 5, HistoryLen: 19,
	}
	// A new setting and history may be published after preparation, before
	// RequestPrepared is admitted. They do not belong to this request.
	a.mu.Lock()
	a.services.cfg.Providers["provider-a"] = config.ProviderConfig{APIKey: "live-key", Models: []string{"journal-model"}}
	a.sequences.settingsRev, a.sequences.turnSeq, a.sequences.stepSeq = 20, 21, 22
	a.conversation.durable.History = append(a.conversation.durable.History, messages.Message{Content: "future history"})
	a.mu.Unlock()
	attempt, err := a.recordPreparedRequest(context.Background(), "main", "provider-a", "https://example.test/v1", journalRequest(), metadata)
	if err != nil {
		t.Fatal(err)
	}
	if manifest := attempt.Manifest; manifest.SourceRevision != 8 || manifest.TurnID != "turn-4" || manifest.StepID != "step-5" || manifest.ReservedUsage.OutputTokens != 1234 {
		t.Fatalf("request admission used live settings: %+v", manifest)
	}
	if attempt.apiKey != "frozen-key" || attempt.historyLen != 19 {
		t.Fatalf("request admission lost frozen diagnostics or history: history=%d", attempt.historyLen)
	}
	a.mu.Lock()
	a.conversation.durable.History = append(a.conversation.durable.History, messages.Message{Content: "history during streaming"})
	a.mu.Unlock()
	if err := a.finishRequestAttempt(attempt, llm.StreamResult{PromptTokens: 2, CompletionTok: 4}, nil); err != nil {
		t.Fatal(err)
	}
	got := a.Usage()
	if got.InputTokens != 2 || got.OutputTokens != 4 {
		t.Fatalf("wrong token usage: %+v", got)
	}
	a.mu.Lock()
	baseline := a.turn.tokenBaseline
	a.mu.Unlock()
	if baseline.promptTokens != 2 || baseline.historyLen != 19 {
		t.Fatalf("finish used live history baseline: %+v", baseline)
	}
}

func TestLoadSessionReplaysCreatedParentID(t *testing.T) {
	root := t.TempDir()
	cfg := config.Default()
	cfg.Workspace = root
	cfg.SessionDir = filepath.Join(root, "sessions")
	child, err := openSessionPersistenceModeWithParent(&cfg, "child-session", time.Unix(10, 0).UTC(), "task", false, "parent-session")
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Close(); err != nil {
		t.Fatal(err)
	}
	snapshot, err := archive.Load(cfg.SessionDir, "child-session")
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.ParentID != "parent-session" {
		t.Fatalf("offline parent id = %q, want parent-session", snapshot.ParentID)
	}
	store, err := session.OpenJSONLReadOnly(cfg.SessionDir, "child-session")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	records, err := session.ReadAll(store)
	if err != nil {
		t.Fatal(err)
	}
	created, ok := records[0].Event.(*session.SessionCreated)
	if !ok {
		t.Fatalf("first event = %T, want SessionCreated", records[0].Event)
	}
	if created.Source != "task" || created.ParentID != "parent-session" {
		t.Fatalf("created lineage = source %q parent %q", created.Source, created.ParentID)
	}
}

type requestJournalGateProvider struct {
	calls atomic.Int32
}

func (p *requestJournalGateProvider) Name() string { return "request-journal-gate" }

func (p *requestJournalGateProvider) Stream(context.Context, llm.CompletionRequest, func(string)) (llm.StreamResult, error) {
	p.calls.Add(1)
	return llm.StreamResult{Text: "must-not-succeed", FinishReason: "stop", PromptTokens: 7, CompletionTok: 3}, nil
}

type requestJournalFailEventStore struct {
	session.Store
	event session.EventType
}

func (s requestJournalFailEventStore) Commit(cursor session.Cursor, batch session.Batch) (session.CommitResult, error) {
	for _, event := range batch.Events {
		if event.Type() == s.event {
			return session.CommitResult{}, fmt.Errorf("%w: injected %s", session.ErrPersistenceFailed, s.event)
		}
	}
	return s.Store.Commit(cursor, batch)
}

func newJournalRuntimeAgent(t *testing.T, provider llm.Provider) *Agent {
	t.Helper()
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	cfg.SessionDir = filepath.Join(cfg.Workspace, "sessions")
	cfg.Model = "request-journal-gate-model"
	cfg.BaseURL = "http://127.0.0.1:1/unreachable"
	cfg.PermissionMode = string(permissions.ModeAuto)
	cfg.AlwaysAllow = []string{"FormalAuditEffect"}
	cfg.MaxTurns = 2
	registry := llm.NewModelRegistry()
	registry.Register(provider)
	registry.Route(cfg.Model, provider.Name())
	a, err := testNewWithOptions(t, &cfg, Options{EffectiveConfigFrozen: true, ProviderRegistry: registry})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.CloseContext(context.Background()) })
	return a
}

func submitJournalRuntimeInput(t *testing.T, a *Agent) {
	t.Helper()
	receipt, err := a.Submit(context.Background(), protocol.NewSubmitInput(
		protocol.CommandID("journal-gate-input"), protocol.SessionID(a.SessionID()),
		protocol.InputID("journal-gate-input"), "fail journal", protocol.InputSteer,
	))
	if err != nil || receipt.Rejected() {
		t.Fatalf("journal gate submit: %+v %v", receipt, err)
	}
}

func waitJournalRuntimeIdle(t *testing.T, a *Agent) protocol.SessionView {
	t.Helper()
	deadline := time.NewTimer(8 * time.Second)
	defer deadline.Stop()
	for {
		view, err := a.Snapshot(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if !view.Busy && view.LastTurn != nil {
			return view
		}
		select {
		case <-deadline.C:
			t.Fatalf("journal gate runtime did not finish: %+v", view.LastTurn)
		case <-time.After(time.Millisecond):
		}
	}
}

func TestRequestJournalFailureStopsRealLoop(t *testing.T) {
	for _, kind := range []session.EventType{session.EventTypeRequestPrepared, session.EventTypeAttemptFinished} {
		t.Run(string(kind), func(t *testing.T) {
			provider := &requestJournalGateProvider{}
			a := newJournalRuntimeAgent(t, provider)
			a.mu.Lock()
			a.modelsState.fallbackBinding = modelBinding{model: "fallback-model", provider: provider.Name(), client: provider}
			a.services.cfg.FallbackModel = "fallback-model"
			a.mu.Unlock()
			persistence := a.persistenceHandle()
			backend := journalBackend(t, persistence)
			backend.mu.Lock()
			backend.store = requestJournalFailEventStore{Store: backend.store, event: kind}
			backend.mu.Unlock()
			submitJournalRuntimeInput(t, a)
			view := waitJournalRuntimeIdle(t, a)
			wantCalls := int32(0)
			if kind == session.EventTypeAttemptFinished {
				wantCalls = 1
			}
			if got := provider.calls.Load(); got != wantCalls {
				t.Fatalf("provider calls = %d, want %d", got, wantCalls)
			}
			if view.LastTurn.Status != protocol.TurnFailed {
				t.Fatalf("journal failure reported non-failed turn: %+v", view.LastTurn)
			}
			if !errors.Is(a.persistenceFailure(), session.ErrPersistenceFailed) {
				t.Fatalf("missing persistent failure: %v", a.persistenceFailure())
			}
			if got := a.Usage(); got.InputTokens != 0 || got.OutputTokens != 0 || got.TurnCount != 0 {
				t.Fatalf("uncommitted usage published: %+v", got)
			}
		})
	}
}

func TestSessionCacheWeightedPersistedAndExcludesChildUsage(t *testing.T) {
	a, p, _ := newJournalAgent(t, false)
	for i, u := range []llm.StreamResult{
		{PromptTokens: 100, CachedTokens: 0, CacheReported: true},
		{PromptTokens: 900, CachedTokens: 900, CacheReported: true},
	} {
		attempt, err := a.recordPreparedRequest(context.Background(), "main", "provider-a", "https://example.test/v1", journalRequest(), testRequestMetadata(a))
		if err != nil {
			t.Fatal(i, err)
		}
		if err = a.finishRequestAttempt(attempt, u, nil); err != nil {
			t.Fatal(err)
		}
	}
	want := a.Usage().Cache
	if want.InputTokens != 1000 || want.CachedTokens != 900 || want.ReportedInputTokens != 1000 || want.UnknownHistory {
		t.Fatalf("wrong weighted counters: %+v", want)
	}
	run := &managedRun{Parent: testParent(a), Fact: session.ChildRunRecorded{Version: 1, Child: protocol.ChildSession{
		SessionID: "child", RootSessionID: protocol.SessionID(a.conversation.sessionID), ParentSessionID: protocol.SessionID(a.conversation.sessionID),
		DelegationID: "cache-test", Purpose: childPurposeTask,
		Run: protocol.RunView{ID: "cache-run", Status: "succeeded", WaitPolicy: "join", Usage: protocol.UsageSnapshot{InputTokens: 500, CachedTokens: 50, TurnCount: 1}},
	}}}
	run.Mu.Lock()
	reply := enqueueRunOutcomeLocked(run)
	run.Mu.Unlock()
	if err := run.Parent.WaitChildRecord(reply); err != nil {
		t.Fatal(err)
	}
	if a.Usage().Cache != want {
		t.Fatal("child polluted main cache stats")
	}
	records, err := p.Read(session.Beginning)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := archive.FromRecords(records, "journal-session")
	if err != nil || restored.Usage.Cache != want {
		t.Fatalf("cache lost in replay: %+v %v", restored, err)
	}
	attempt, err := a.recordPreparedRequest(context.Background(), "main", "provider-a", "https://example.test/v1", journalRequest(), testRequestMetadata(a))
	if err != nil {
		t.Fatal(err)
	}
	if err = a.finishRequestAttempt(attempt, llm.StreamResult{PromptTokens: 300}, nil); err != nil {
		t.Fatal(err)
	}
	got := a.Usage().Cache
	if got.InputTokens != 1300 || got.ReportedInputTokens != 1000 {
		t.Fatalf("missing provider data misclassified: %+v", got)
	}
}

type rejectRequestReadStore struct{ session.Store }

func (s rejectRequestReadStore) Read(session.Cursor) ([]session.Record, error) {
	return nil, errors.New("settlement must not scan history")
}

func TestRequestSettlementUsesCommittedIndexWithoutReadingHistoryOrBlob(t *testing.T) {
	a, p, cfg := newJournalAgent(t, false)
	attempt, err := a.recordPreparedRequest(context.Background(), "main", "provider", "https://example.test", journalRequest(), testRequestMetadata(a))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(cfg.SessionDir, a.SessionID(), "blobs", attempt.Manifest.WireBody.Hash)); err != nil {
		t.Fatal(err)
	}
	attempt.Manifest.Model = "caller-tampered"
	attempt.Manifest.Purpose = "caller-tampered"
	backend := journalBackend(t, p)
	backend.mu.Lock()
	underlying := backend.store
	backend.store = rejectRequestReadStore{underlying}
	backend.mu.Unlock()
	if err := a.finishRequestAttempt(attempt, llm.StreamResult{PromptTokens: 8, CompletionTok: 3}, nil); err != nil {
		t.Fatal(err)
	}
	records, err := underlying.Read(session.Beginning)
	if err != nil {
		t.Fatal(err)
	}
	for _, record := range records {
		if event, ok := record.Event.(*session.AttemptFinished); ok {
			if event.Attempt.Model != "journal-model" || event.Attempt.Purpose != "main" {
				t.Fatalf("caller rewrote committed identity: %+v", event.Attempt)
			}
			return
		}
	}
	t.Fatal("attempt completion missing")
}

func TestCommittedRequestIndexRebuiltOnReopen(t *testing.T) {
	a, p, cfg := newJournalAgent(t, false)
	attempt, err := a.recordPreparedRequest(context.Background(), "main", "provider", "https://example.test", journalRequest(), testRequestMetadata(a))
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	backend := &journalTestBackend{}
	reopened, err := openSessionPersistenceModeWithParent(cfg, a.SessionID(), a.conversation.createdAt, "agent", false, "", backend.options())
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	backend.mu.Lock()
	backend.store = rejectRequestReadStore{backend.store}
	backend.mu.Unlock()
	manifest, err := reopened.CommittedRequestManifest(attempt.RequestID)
	if err != nil {
		t.Fatal(err)
	}
	if manifest.Model != attempt.Manifest.Model || manifest.SessionID != a.SessionID() {
		t.Fatalf("reopened metadata = %+v", manifest)
	}
}

// Run with -bench=BenchmarkRequestSettlement -benchtime=100x. Existing request
// history should not multiply completion-time allocations or log traversals.
func BenchmarkRequestSettlement(b *testing.B) {
	for _, history := range []int{0, 1000, 10000} {
		b.Run(fmt.Sprintf("history_%d", history), func(b *testing.B) {
			a, p, _ := newJournalAgent(b, true)
			for start := 0; start < history; start += 128 {
				var facts []session.Event
				for i := start; i < min(start+128, history); i++ {
					facts = append(facts, session.RequestPrepared{Manifest: session.RequestManifest{RequestID: fmt.Sprintf("prior-%d", i), SessionID: a.SessionID(), Model: "m", Provider: "p", AdapterVersion: "1", Digest: "d", Messages: []session.Message{{MessageID: fmt.Sprint(i), Role: "user", Content: []session.ContentBlock{{Kind: session.ContentText, Text: "old prompt"}}}}}})
				}
				if _, err := p.Commit(session.Batch{TransactionID: fmt.Sprintf("prior-batch-%d", start), Events: facts}); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				attempt, err := a.recordPreparedRequest(context.Background(), "main", "provider", "https://example.test", journalRequest(), testRequestMetadata(a))
				if err != nil {
					b.Fatal(err)
				}
				b.StartTimer()
				if err := a.finishRequestAttempt(attempt, llm.StreamResult{PromptTokens: 8, CompletionTok: 3}, nil); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestMemoryContinuationRebuildsRequestSettlementIndex(t *testing.T) {
	a, p, _ := newJournalAgent(t, true)
	attempt, err := a.recordPreparedRequest(context.Background(), "main", "provider", "https://example.test", journalRequest(), testRequestMetadata(a))
	if err != nil {
		t.Fatal(err)
	}
	records, err := p.Read(session.Beginning)
	if err != nil {
		t.Fatal(err)
	}
	blobs, err := p.RequestArtifacts()
	if err != nil {
		t.Fatal(err)
	}
	if err := p.RestoreMemoryRun(records, blobs); err != nil {
		t.Fatal(err)
	}
	manifest, err := p.CommittedRequestManifest(attempt.RequestID)
	if err != nil || manifest.Model != "journal-model" {
		t.Fatalf("restored manifest=%+v err=%v", manifest, err)
	}
	if p.RequestAdmitted(attempt.RequestID) {
		t.Fatal("restored request treated as a live admission")
	}
}

// Reopen the actual writer and projection, dropping all process-local request
// and reservation state just as a new process does after a crash.
func reopenAccountingAgent(t *testing.T, old *Agent) *Agent {
	t.Helper()
	if err := old.persistenceHandle().Close(); err != nil {
		t.Fatal(err)
	}
	old.Close()
	snapshot, err := archive.Load(old.services.cfg.SessionDir, old.conversation.sessionID)
	if err != nil {
		t.Fatal(err)
	}
	a, err := Resume(old.services.cfg, snapshot)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	return a
}

func TestPreparedRequestRecoveryKeepsReservationAndGoalChargeOnce(t *testing.T) {
	a, _, _ := newJournalAgent(t, false)
	journalGoal(t, a)

	req := journalRequest()
	attempt, err := a.recordPreparedRequest(context.Background(), "main", "provider", "", req, testRequestMetadata(a))
	if err != nil {
		t.Fatal(err)
	}
	bound := *attempt.Manifest.ReservedUsage
	if bound.InputTokens <= 0 || bound.OutputTokens <= 0 || bound.TotalTokens != bound.InputTokens+bound.OutputTokens {
		t.Fatalf("invalid durable bound: %+v", bound)
	}
	if _, err := a.changeGoal(func(goal *protocol.Goal) (*protocol.Goal, error) {
		goal.TokenBudget = bound.TotalTokens
		return goal, nil
	}); err != nil {
		t.Fatal(err)
	}
	// Caller-visible metadata cannot rewrite recovery's captured token bound.
	attempt.Manifest.ReservedUsage.InputTokens = 0

	committed, err := a.persistenceHandle().CommittedRequestManifest(attempt.RequestID)
	if err != nil || committed.ReservedUsage.InputTokens != bound.InputTokens {
		t.Fatalf("mutable committed bound: %+v error=%v", committed, err)
	}

	committed.ReservedUsage.InputTokens = 0
	a = reopenAccountingAgent(t, a)
	for i := 0; i < 2; i++ {
		if err := a.reconcileDescendantUsage(); err != nil {
			t.Fatal(err)
		}
		ready, err := a.recoverGoalAccountingState()
		if err != nil || !ready {
			t.Fatalf("recovery incomplete: ready=%t error=%v", ready, err)
		}
		if got := a.Usage(); got.InputTokens != int(bound.InputTokens) || got.OutputTokens != int(bound.OutputTokens) || got.TurnCount != 1 {
			t.Fatalf("recovery %d usage=%+v bound=%+v", i, got, bound)
		}
		if goal := a.conversation.durable.Goal; goal.TokensUsed != bound.TotalTokens || goal.ModelCalls != 1 || !goal.TokensEstimated || goal.Status != protocol.GoalBudgetLimited {
			t.Fatalf("recovered goal=%+v", goal)
		}
		a = reopenAccountingAgent(t, a)
	}
	records, err := a.persistenceHandle().Read(session.Beginning)
	if err != nil {
		t.Fatal(err)
	}
	var finished, charged int
	var finishTx string
	for _, record := range records {
		switch fact := record.Event.(type) {
		case *session.AttemptFinished:
			finished++
			finishTx = record.TransactionID
			if fact.Attempt.Outcome != "unknown" || !fact.Attempt.UsageEstimated || !fact.Attempt.GoalTokensEstimated {
				t.Fatalf("recovery advertised actual usage: %+v", fact.Attempt)
			}
		case *session.GoalChanged:
			if fact.AccountingID != "" {
				charged++
				if record.TransactionID != finishTx {
					t.Fatal("recovery completion and goal charge are not atomic")
				}
			}
		}
	}
	if finished != 1 || charged != 1 {
		t.Fatalf("duplicate recovery facts: finished=%d goal=%d", finished, charged)
	}
}

func recoveryChildEdge(rootID, goalID, parentID, childID string) session.ChildRunRecorded {
	return session.ChildRunRecorded{Version: 1, GoalSessionID: rootID, GoalID: goalID, Child: protocol.ChildSession{
		SessionID: protocol.SessionID(childID), ParentSessionID: protocol.SessionID(parentID), RootSessionID: protocol.SessionID(rootID),
		DelegationID: protocol.DelegationID("delegate-" + childID), Purpose: "task", Run: protocol.RunView{ID: protocol.RunID("run-" + childID), Status: "unknown", WaitPolicy: "join"},
	}}
}

func TestPreparedNestedChildRecoveryTransfersTokensAndGoalOnce(t *testing.T) {
	for _, goalFirst := range []bool{false, true} {
		t.Run(map[bool]string{false: "usage-first", true: "goal-first"}[goalFirst], func(t *testing.T) {
			root, _, cfg := newJournalAgent(t, false)
			goal := journalGoal(t, root)
			parent := root
			var totalTokens int64
			for _, id := range []string{"pending-child", "pending-grandchild"} {
				if _, err := parent.persistenceHandle().CommitEvents("edge-"+id, recoveryChildEdge(root.conversation.sessionID, goal.ID, parent.conversation.sessionID, id)); err != nil {
					t.Fatal(err)
				}
				childCfg := cfg.Clone()
				childCfg.SessionID = id
				child, err := testNewWithOptions(t, &childCfg, Options{EffectiveConfigFrozen: true, Purpose: childPurposeTask, ParentSessionID: parent.SessionID(), Supervisor: root.services.supervisor, goalOwner: root, goalOwnerID: goal.ID})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(child.Close)
				request, err := child.recordPreparedRequest(context.Background(), "task", "provider", "", journalRequest(), testRequestMetadata(child))
				if err != nil {
					t.Fatal(err)
				}
				totalTokens += request.Manifest.ReservedUsage.TotalTokens
				if parent != root {
					if err := parent.persistenceHandle().Close(); err != nil {
						t.Fatal(err)
					}
				}
				parent = child
			}
			if err := parent.persistenceHandle().Close(); err != nil {
				t.Fatal(err)
			}
			root = reopenAccountingAgent(t, root)
			for i := 0; i < 2; i++ {
				if goalFirst {
					if ready, err := root.recoverGoalAccountingState(); err != nil || !ready {
						t.Fatalf("ready=%t error=%v", ready, err)
					}
				}
				if err := root.reconcileDescendantUsage(); err != nil {
					t.Fatal(err)
				}
				if ready, err := root.recoverGoalAccountingState(); err != nil || !ready {
					t.Fatalf("ready=%t error=%v", ready, err)
				}
				if got := root.Usage(); int64(got.InputTokens+got.OutputTokens) != totalTokens || got.TurnCount != 2 || got.Cache.InputTokens != 0 || got.Cache.UnknownHistory {
					t.Fatalf("recovery %d shared usage=%+v want=%d tokens", i, got, totalTokens)
				}
				if got := root.conversation.durable.Goal; got.TokensUsed != totalTokens || got.ModelCalls != 2 || !got.TokensEstimated {
					t.Fatalf("recovery %d shared goal=%+v want=%d", i, got, totalTokens)
				}
				root = reopenAccountingAgent(t, root)
			}
		})
	}
}

func TestAccountingRecoverySkipsCurrentRootAndChildRequests(t *testing.T) {
	root, _, cfg := newJournalAgent(t, false)
	goal := journalGoal(t, root)
	if _, err := root.recordPreparedRequest(context.Background(), "main", "provider", "", journalRequest(), testRequestMetadata(root)); err != nil {
		t.Fatal(err)
	}
	childID := "live-child"
	if _, err := root.persistenceHandle().CommitEvents("edge", recoveryChildEdge(root.conversation.sessionID, goal.ID, root.conversation.sessionID, childID)); err != nil {
		t.Fatal(err)
	}
	childCfg := cfg.Clone()
	childCfg.SessionID = childID
	child, err := testNewWithOptions(t, &childCfg, Options{EffectiveConfigFrozen: true, Purpose: childPurposeTask, ParentSessionID: root.SessionID(), Supervisor: root.services.supervisor, goalOwner: root, goalOwnerID: goal.ID})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(child.Close)
	if _, err := child.recordPreparedRequest(context.Background(), "task", "provider", "", journalRequest(), testRequestMetadata(child)); err != nil {
		t.Fatal(err)
	}
	root.services.supervisor = testSupervisor(root, &managedRun{Agent: testChildHandle(child), Fact: session.ChildRunRecorded{Child: protocol.ChildSession{SessionID: protocol.SessionID(childID)}}})
	if err := root.reconcileDescendantUsage(); err != nil {
		t.Fatal(err)
	}
	if ready, err := root.recoverGoalAccountingState(); err != nil || !ready {
		t.Fatalf("live requests blocked recovery: ready=%t error=%v", ready, err)
	}
	if root.conversation.durable.Goal.TokensUsed != 0 || root.conversation.durable.Goal.ModelCalls != 0 {
		t.Fatalf("in-flight requests were charged: usage=%+v goal=%+v", root.Usage(), root.conversation.durable.Goal)
	}
}

func TestRecoveryIdentitiesIncludeSourceSession(t *testing.T) {
	root, _, _ := newJournalAgent(t, true)
	ids := map[string]bool{}
	for _, sessionID := range []string{"child-a", "child-b"} {
		manifest := session.RequestManifest{SessionID: sessionID, RequestID: "same-local-request", Provider: "provider", Model: "model", ReservedUsage: &session.Usage{InputTokens: 100, OutputTokens: 200, TotalTokens: 300}}
		entries, err := root.requestAccountingAttempts(sessionID, []session.Record{{Event: &session.RequestPrepared{Manifest: manifest}}}, nil)
		if err != nil || len(entries) != 1 {
			t.Fatalf("entries=%+v error=%v", entries, err)
		}
		if ids[entries[0].attempt.AttemptID] {
			t.Fatal("different source sessions received the same recovery identity")
		}
		ids[entries[0].attempt.AttemptID] = true
		if err := root.accountSharedAttempt(entries[0].attempt); err != nil {
			t.Fatal(err)
		}
	}
	if got := root.Usage(); got.TurnCount != 2 || got.InputTokens != 200 || got.OutputTokens != 400 {
		t.Fatalf("source identity collision lost a charge: %+v", got)
	}
}

func TestChildUsageBeforeFirstOwnRequestDoesNotInventUnknownCacheHistory(t *testing.T) {
	a, p, _ := newJournalAgent(t, true)
	if err := a.accountSharedAttempt(session.Attempt{AttemptID: "child", SessionID: "child", Usage: session.Usage{InputTokens: 100, OutputTokens: 20, TotalTokens: 120, TurnCount: 1}}); err != nil {
		t.Fatal(err)
	}
	attempt, err := a.recordPreparedRequest(context.Background(), "main", "provider", "", journalRequest(), testRequestMetadata(a))
	if err != nil {
		t.Fatal(err)
	}
	if err := a.finishRequestAttempt(attempt, llm.StreamResult{PromptTokens: 100, CompletionTok: 10, CachedTokens: 80, CacheReported: true}, nil); err != nil {
		t.Fatal(err)
	}
	if got := a.Usage().Cache; got.UnknownHistory || got.InputTokens != 100 || got.ReportedInputTokens != 100 || got.CachedTokens != 80 {
		t.Fatalf("first own request inherited child cache history: %+v", got)
	}
	snapshot, err := archive.FromStore(p, a.conversation.sessionID)
	if err != nil || snapshot.Usage.Cache.UnknownHistory {
		t.Fatalf("incremental replay cache=%+v error=%v", snapshot.Usage.Cache, err)
	}
	records, err := p.Read(session.Beginning)
	if err != nil {
		t.Fatal(err)
	}
	store := session.NewMemoryStore()
	defer store.Close()
	for _, record := range records {
		// Exercise AttemptFinished replay without its absolute UsageChanged,
		// which could otherwise mask the same wrong aggregate-count inference.
		if _, ok := record.Event.(*session.UsageChanged); ok && record.TransactionID == "attempt-finished-"+attempt.AttemptID {
			continue
		}
		if _, err := store.Commit(store.CurrentCursor(), session.Batch{TransactionID: fmt.Sprintf("%s-%d", record.TransactionID, record.Seq), Events: []session.Event{record.Event}}); err != nil {
			t.Fatal(err)
		}
	}
	replayed, err := archive.FromStore(store, a.conversation.sessionID)
	if err != nil || replayed.Usage.Cache.UnknownHistory {
		t.Fatalf("full replay invented unknown cache history: %+v error=%v", replayed.Usage.Cache, err)
	}
}

func TestTokenAccountingRespectsExplicitZeroUsage(t *testing.T) {
	a, p, _ := newJournalAgent(t, true)

	req := journalRequest()
	attempt, err := a.recordPreparedRequest(context.Background(), "main", "provider", "", req, testRequestMetadata(a))
	if err != nil {
		t.Fatal(err)
	}

	if err := a.finishRequestAttempt(attempt, llm.StreamResult{PromptReported: true, CompletionReported: true}, nil); err != nil {
		t.Fatal(err)
	}
	if a.Usage().InputTokens != 0 || a.Usage().OutputTokens != 0 {
		t.Fatalf("explicit zero charged reservation: %+v", a.Usage())
	}
	rows, err := p.Read(session.Beginning)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if fact, ok := row.Event.(*session.AttemptFinished); ok && fact.Attempt.UsageEstimated {
			t.Fatal("explicit zero advertised as an estimate")
		}
	}
}

func TestProviderRejectionConsumesNoGoalTokens(t *testing.T) {
	a, _, _ := newJournalAgent(t, true)
	journalGoal(t, a)

	req := journalRequest()
	attempt, err := a.recordPreparedRequest(context.Background(), "main", "provider", "", req, testRequestMetadata(a))
	if err != nil {
		t.Fatal(err)
	}

	if err := a.finishRequestAttempt(attempt, llm.StreamResult{}, &llm.HTTPRejection{StatusCode: 400, Message: "invalid request"}); err != nil {
		t.Fatal(err)
	}
	if a.conversation.durable.Goal.TokensUsed != 0 || a.conversation.durable.Goal.TokensEstimated || a.conversation.durable.Goal.ModelCalls != 1 {
		t.Fatalf("known rejection consumed goal budget: usage=%+v goal=%+v", a.Usage(), a.conversation.durable.Goal)
	}
}

func TestRequestSettlementRetryDoesNotChargeOrPublishTwice(t *testing.T) {
	for _, memory := range []bool{true, false} {
		t.Run(fmt.Sprint(memory), func(t *testing.T) {
			a, p, _ := newJournalAgent(t, memory)
			attempt, err := a.recordPreparedRequest(context.Background(), "main", "provider", "https://example.test", journalRequest(), testRequestMetadata(a))
			if err != nil {
				t.Fatal(err)
			}
			usage := llm.StreamResult{PromptTokens: 8, CompletionTok: 3}
			for range 2 {
				if err := a.finishRequestAttempt(attempt, usage, nil); err != nil {
					t.Fatal(err)
				}
			}
			if got := a.Usage(); got.InputTokens != 8 || got.OutputTokens != 3 || got.TurnCount != 1 {
				t.Fatalf("duplicate usage: %+v", got)
			}
			rows, err := p.Read(session.Beginning)
			if err != nil {
				t.Fatal(err)
			}
			count := 0
			for _, row := range rows {
				if _, ok := row.Event.(*session.AttemptFinished); ok {
					count++
				}
			}
			if count != 1 {
				t.Fatalf("completion facts = %d", count)
			}
			usage.CompletionTok++
			if err := a.finishRequestAttempt(attempt, usage, nil); err == nil {
				t.Fatal("conflicting completion accepted")
			}
			if got := a.Usage(); got.OutputTokens != 3 {
				t.Fatalf("conflicting completion changed usage: %+v", got)
			}
		})
	}
}

func TestRequestOwnerSettlesConcurrentRetriesAfterCancellation(t *testing.T) {
	a := newRuntimeAgent(t)
	attempt, err := a.recordPreparedRequest(context.Background(), "main", "provider", "https://example.test", journalRequest(), testRequestMetadata(a))
	if err != nil {
		t.Fatal(err)
	}
	a.lifecycle.rootCancel()
	var wg sync.WaitGroup
	failures := make(chan error, 8)
	for range 8 {
		wg.Go(func() {
			failures <- a.finishRequestAttempt(attempt, llm.StreamResult{PromptTokens: 8, CompletionTok: 3}, context.Canceled)
		})
	}
	wg.Wait()
	close(failures)
	for err := range failures {
		if err != nil {
			t.Fatal(err)
		}
	}
	if got := a.Usage(); got.InputTokens != 8 || got.OutputTokens != 3 || got.TurnCount != 1 {
		t.Fatalf("usage: %+v", got)
	}
}

func TestSharedAttemptImmediateIdempotentAndRecovered(t *testing.T) {
	cfg := testPersistenceConfig(t)
	cfg.EnableProjectMemory = false
	cfg.EnableGuardian = config.BoolPtr(false)
	a, err := testNewWithOptions(t, &cfg, Options{EffectiveConfigFrozen: true})
	if err != nil {
		t.Fatal(err)
	}
	id := a.SessionID()
	fact := session.Attempt{AttemptID: "descendant-attempt", RequestID: "descendant-request", SessionID: "descendant-session", Provider: "provider", Model: cfg.Model, Outcome: "success", Usage: session.Usage{InputTokens: 100, OutputTokens: 50, CachedTokens: 20, TotalTokens: 150, TurnCount: 1}}
	// CacheStats is protocol-owned; use a real attempt's cache shape below.
	fact.Usage.Cache.Tracking = true
	fact.Usage.Cache.InputTokens = 100
	fact.Usage.Cache.CachedTokens = 20
	fact.Usage.Cache.ReportedInputTokens = 100
	for i := 0; i < 2; i++ {
		if err := a.accountSharedAttempt(fact); err != nil {
			t.Fatal(err)
		}
	}
	if got := a.Usage(); got.InputTokens != 100 || got.CachedTokens != 20 || got.Cache.Tracking || got.Cache.InputTokens != 0 || got.Cache.CachedTokens != 0 {
		t.Fatalf("bad immediate usage: %+v", got)
	}
	if err := a.CloseContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	snap, err := archive.Load(cfg.SessionDir, id)
	if err != nil {
		t.Fatal(err)
	}
	b, err := Resume(&cfg, snap)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if err := b.accountSharedAttempt(fact); err != nil {
		t.Fatal(err)
	}
	if got := b.Usage(); got.InputTokens != 100 {
		t.Fatalf("replay counted twice: %+v", got)
	}
}

func TestPreparedCallPreservesFrozenRequest(t *testing.T) {
	a, _, cfg := newJournalAgent(t, true)

	p := &childRuntimeTestProvider{name: "frozen", stream: func(_ context.Context, req llm.CompletionRequest, _ func(string)) (llm.StreamResult, error) {
		if req.Messages[0].Content != "original" {
			return llm.StreamResult{}, errors.New("request changed after preparation")
		}
		if req.Tools[0].Function.Parameters["type"] != "object" {
			return llm.StreamResult{}, errors.New("tool schema changed after preparation")
		}
		return llm.StreamResult{PromptTokens: 5, CompletionTok: 1}, nil
	}}
	req := journalRequest()
	req.Messages = []llm.ChatMessage{{Role: "user", Content: "original"}}
	call, err := a.prepareProviderCall(modelBinding{client: p, provider: p.Name(), model: cfg.Model}, req)
	if err != nil {
		t.Fatal(err)
	}
	req.Messages[0].Content = "mutated"
	req.Tools[0].Function.Parameters["type"] = "mutated"
	_, err = a.streamPrepared(context.Background(), "main", call, requestJournalMetadata{Config: *cfg}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
}

func TestSharedTokenUsageTwoChildrenAndRootFinalAndResume(t *testing.T) {
	started := make(chan int, 3)
	release := make(chan struct{})
	p := &childRuntimeTestProvider{name: "shared-live", stream: func(ctx context.Context, req llm.CompletionRequest, _ func(string)) (llm.StreamResult, error) {
		if req.MaxTokens == nil || *req.MaxTokens <= 0 {
			return llm.StreamResult{}, errors.New("request lacks bounded output")
		}
		started <- *req.MaxTokens
		select {
		case <-ctx.Done():
			return llm.StreamResult{}, ctx.Err()
		case <-release:
		}
		return llm.StreamResult{Text: "done", FinishReason: "stop", PromptTokens: 1000, CompletionTok: 10}, nil
	}}
	root, cfg := newChildRuntimeTestAgent(t, p)
	runs := make([]*managedRun, 0, 2)
	for i := 0; i < 2; i++ {
		r, err := root.services.supervisor.Launch(testParent(root), context.Background(), childTask{Description: "inspect", Role: "explorer"}, childPurposeTask, "budget")
		if err != nil {
			t.Fatal(err)
		}
		runs = append(runs, r)
	}
	req := journalRequest()
	req.Model = cfg.Model
	req.MaxTokens = intPtr(cfg.MaxOutputTokensFor(cfg.Model))
	call, err := root.prepareProviderCall(modelBinding{client: p, provider: p.Name(), model: cfg.Model}, req)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := root.streamPrepared(context.Background(), "main", call, requestJournalMetadata{Config: root.configSnapshot()}, nil, nil)
		done <- err
	}()
	for i := 0; i < 3; i++ {
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("concurrent requests did not start")
		}
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	for _, r := range runs {
		<-r.Done
		if r.Err != nil {
			t.Fatal(r.Err)
		}
	}
	want := 3030
	if got := root.Usage().InputTokens + root.Usage().OutputTokens; got != want {
		t.Fatalf("immediate/final total counted twice: %d want %d", got, want)
	}
	id := root.SessionID()
	if err := root.CloseContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	snap, err := archive.Load(cfg.SessionDir, id)
	if err != nil {
		t.Fatal(err)
	}
	resumed, err := Resume(&cfg, snap)
	if err != nil {
		t.Fatal(err)
	}
	defer resumed.Close()
	if got := resumed.Usage().InputTokens + resumed.Usage().OutputTokens; got != want {
		t.Fatalf("resume total changed: %d", got)
	}
}

func TestResumeReconcilesUncopiedDescendantAttempt(t *testing.T) {
	cfg := testPersistenceConfig(t)
	cfg.EnableProjectMemory = false
	cfg.EnableGuardian = config.BoolPtr(false)
	root, err := testNewWithOptions(t, &cfg, Options{EffectiveConfigFrozen: true})
	if err != nil {
		t.Fatal(err)
	}
	childCfg := cfg.Clone()
	childCfg.SessionID = ""
	childCfg.Model = cfg.Model
	child, err := testNewWithOptions(t, &childCfg, Options{EffectiveConfigFrozen: true})
	if err != nil {
		t.Fatal(err)
	}
	req := journalRequest()
	req.Model = cfg.Model
	attempt, err := child.recordPreparedRequest(context.Background(), "task", "provider", "", req, testRequestMetadata(child))
	if err != nil {
		t.Fatal(err)
	}
	if err := child.finishRequestAttempt(attempt, llm.StreamResult{PromptTokens: 100, CompletionTok: 10}, nil); err != nil {
		t.Fatal(err)
	}
	want := child.Usage().InputTokens + child.Usage().OutputTokens
	ref := session.ChildRunRecorded{Version: 1, Child: protocol.ChildSession{SessionID: protocol.SessionID(child.SessionID()), ParentSessionID: protocol.SessionID(root.SessionID()), RootSessionID: protocol.SessionID(root.SessionID()), DelegationID: "recovery-delegate", Purpose: "task", Run: protocol.RunView{ID: "recovery-run", Status: "unknown", WaitPolicy: "join"}}}
	if _, err := root.persistenceHandle().CommitEvents("recovery-reference", ref); err != nil {
		t.Fatal(err)
	}
	id := root.SessionID()
	if root.Usage().InputTokens != 0 || root.Usage().OutputTokens != 0 {
		t.Fatal("fixture copied child usage prematurely")
	}
	if err := child.CloseContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := root.CloseContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		snap, err := archive.Load(cfg.SessionDir, id)
		if err != nil {
			t.Fatal(err)
		}
		resumed, err := Resume(&cfg, snap)
		if err != nil {
			t.Fatal(err)
		}
		if got := resumed.Usage().InputTokens + resumed.Usage().OutputTokens; got != want {
			t.Fatalf("resume %d tokens %v want %v", i, got, want)
		}
		if err := resumed.CloseContext(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
}

func TestResumeRejectsInvalidUsage(t *testing.T) {
	cfg := testPersistenceConfig(t)
	cfg.NoSessionPersistence = true
	for _, usage := range []session.Usage{
		{InputTokens: -1}, {OutputTokens: -1}, {CachedTokens: -1}, {TurnCount: -1},
	} {
		snapshot := &archive.Snapshot{ID: "invalid-usage", Workspace: cfg.Workspace, Model: cfg.Model, Usage: usage}
		if a, err := Resume(&cfg, snapshot); err == nil {
			a.Close()
			t.Fatalf("resume accepted invalid counters: %+v", usage)
		}
	}
}

func TestAttemptUsageOverflowDoesNotCommitOrChangeState(t *testing.T) {
	for _, initial := range []protocol.UsageSnapshot{
		{InputTokens: math.MaxInt},
		{OutputTokens: math.MaxInt},
		{TurnCount: math.MaxInt},
		{Cache: protocol.CacheStats{InputTokens: math.MaxInt}},
		{Cache: protocol.CacheStats{ReportedInputTokens: math.MaxInt}},
	} {
		a, p, _ := newJournalAgent(t, true)
		attempt, err := a.recordPreparedRequest(context.Background(), "main", "provider", "https://example.test", journalRequest(), testRequestMetadata(a))
		if err != nil {
			t.Fatal(err)
		}
		a.conversation.durable.Usage = sessionUsage(initial)
		cursor := p.CurrentCursor()
		if err := a.finishRequestAttempt(attempt, llm.StreamResult{PromptTokens: 2, CompletionTok: 1, CacheReported: true}, nil); err == nil {
			t.Fatalf("overflow accepted: %+v", initial)
		}
		if got := a.Usage(); got != initial || p.CurrentCursor() != cursor {
			t.Fatalf("overflow changed state or committed facts: usage=%+v cursor=%d", got, p.CurrentCursor())
		}
	}
}

func TestSharedAttemptUsageOverflowDoesNotCommit(t *testing.T) {
	a, p, _ := newJournalAgent(t, true)
	a.conversation.durable.Usage = sessionUsage(protocol.UsageSnapshot{InputTokens: math.MaxInt})
	cursor := p.CurrentCursor()
	err := a.accountSharedAttempt(session.Attempt{SessionID: "child", AttemptID: "attempt", Usage: session.Usage{InputTokens: 1, TotalTokens: 1, TurnCount: 1}})
	if err == nil || p.CurrentCursor() != cursor || a.Usage().InputTokens != math.MaxInt {
		t.Fatalf("shared accounting accepted overflow: err=%v usage=%+v", err, a.Usage())
	}
}
