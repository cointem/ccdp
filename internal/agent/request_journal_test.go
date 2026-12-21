package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"ccdp/internal/config"
	"ccdp/internal/events"
	"ccdp/internal/llm"
	"ccdp/internal/messages"
	"ccdp/internal/permissions"
	"ccdp/internal/plugin"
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
	a.turnMemory.tokenBaseline.promptTokens = 99
	a.turnMemory.tokenBaseline.historyLen = 77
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
			baseline := a.turnMemory.tokenBaseline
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
	baseline := a.turnMemory.tokenBaseline
	a.mu.Unlock()
	if baseline.promptTokens != 2 || baseline.historyLen != 19 {
		t.Fatalf("finish used live history baseline: %+v", baseline)
	}
}

func TestRequestJournalUsageSubscriberCanPersist(t *testing.T) {
	a, _, _ := newJournalAgent(t, false)
	called := false
	var saveErr error
	a.services.evbus.Subscribe(events.TopicUsageUpdated, func(events.Topic, events.Payload) {
		called = true
		a.mu.Lock()
		settings, revision := a.sessionSettingsLocked(), a.sequences.settingsRev
		a.mu.Unlock()
		saveErr = a.persistSettingsFact(settings, revision)
	})
	attempt, err := a.recordPreparedRequest(context.Background(), "main", "provider-a", "https://example.test/v1", journalRequest(), testRequestMetadata(a))
	if err != nil {
		t.Fatal(err)
	}
	if err := a.finishRequestAttempt(attempt, llm.StreamResult{PromptTokens: 1, CompletionTok: 1}, nil); err != nil {
		t.Fatal(err)
	}
	if !called {
		t.Fatal("usage subscriber was not called")
	}
	if saveErr != nil {
		t.Fatalf("usage subscriber could not re-enter persistence: %v", saveErr)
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
	registry := plugin.NewModelRegistry()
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
	run := &managedRun{parent: a, fact: session.ChildRunRecorded{Version: 1, Child: protocol.ChildSession{
		SessionID: "child", RootSessionID: protocol.SessionID(a.conversation.sessionID), ParentSessionID: protocol.SessionID(a.conversation.sessionID),
		DelegationID: "cache-test", Purpose: childPurposeTask,
		Run: protocol.RunView{ID: "cache-run", Status: "succeeded", WaitPolicy: "join", Usage: protocol.UsageSnapshot{InputTokens: 500, CachedTokens: 50, TurnCount: 1}},
	}}}
	run.mu.Lock()
	reply := enqueueRunOutcomeLocked(run)
	run.mu.Unlock()
	if err := run.parent.waitChildRecord(reply); err != nil {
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
