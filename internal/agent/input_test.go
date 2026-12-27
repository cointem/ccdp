package agent

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"ccdp/internal/config"
	"ccdp/internal/llm"
	"ccdp/internal/messages"
	"ccdp/internal/prompt"
	"ccdp/internal/protocol"
	"ccdp/internal/session"
	"ccdp/internal/session/archive"
)

func TestInputAdmissionSubmitCancellationAfterEnqueueIsUnknown(t *testing.T) {
	for _, cancelRoot := range []bool{true, false} {
		name := "caller"
		if cancelRoot {
			name = "runtime"
		}
		t.Run(name, func(t *testing.T) {
			rootCtx, rootCancel := context.WithCancel(context.Background())
			defer rootCancel()
			callerCtx, callerCancel := context.WithCancel(context.Background())
			defer callerCancel()
			// Hold the owner loop at the queue boundary: receipt production is
			// deliberately blocked, so cancellation happens after admission.
			a := &Agent{
				conversation: conversationState{sessionID: "admission-test"},
				lifecycle:    sessionLifecycle{rootCtx: rootCtx, runStartedFlag: true},
				owner:        &sessionOwner{commands: make(chan runtimeCommand, 1)},
				inbox: dedupState{
					seenCommands: make(map[protocol.CommandID]string),
					seenReceipts: make(map[protocol.CommandID]protocol.Receipt),
				},
			}
			cmd := protocol.NewSubmitInput("admission-command", "admission-test", "admission-input", "hello", protocol.InputFollowup)
			type outcome struct {
				receipt protocol.Receipt
				err     error
			}
			result := make(chan outcome, 1)
			go func() {
				r, err := a.Submit(callerCtx, cmd)
				result <- outcome{r, err}
			}()
			select {
			case request := <-a.owner.commands:
				if !reflect.DeepEqual(request.command, cmd) {
					t.Fatalf("queued command changed: %+v", request.command)
				}
			case <-time.After(time.Second):
				t.Fatal("Submit did not enqueue")
			}
			if cancelRoot {
				rootCancel()
			} else {
				callerCancel()
			}
			select {
			case got := <-result:
				if !errors.Is(got.err, context.Canceled) || !reflect.DeepEqual(got.receipt, protocol.Receipt{}) {
					t.Fatalf("post-enqueue cancellation = %+v, %v; want empty receipt and transport cancellation", got.receipt, got.err)
				}
			case <-time.After(time.Second):
				t.Fatal("Submit did not return after cancellation")
			}
			a.mu.Lock()
			defer a.mu.Unlock()
			if len(a.inbox.seenReceipts) != 0 || len(a.inbox.seenCommands) != 0 {
				t.Fatalf("unknown admission was cached as a definite result: %+v", a.inbox.seenReceipts)
			}
		})
	}
}

// admissionBoundaryStore fails at a specific durable boundary without starting
// a provider request. Commit is invoked while sessionPersistence.mu is held.
type admissionBoundaryStore struct {
	session.Store
	failCommit     session.EventType
	afterCommit    func(session.EventType)
	failNextRead   bool
	readFailures   int
	committedQueue int
}

func (s *admissionBoundaryStore) Commit(cursor session.Cursor, batch session.Batch) (session.CommitResult, error) {
	for _, event := range batch.Events {
		if event.Type() == s.failCommit {
			return session.CommitResult{}, session.ErrPersistenceFailed
		}
	}
	result, err := s.Store.Commit(cursor, batch)
	if err == nil && result.Applied {
		for _, event := range batch.Events {
			if event.Type() == session.EventTypeInputQueued {
				s.committedQueue++
			}
			if s.afterCommit != nil {
				s.afterCommit(event.Type())
			}
		}
	}
	return result, err
}

func (s *admissionBoundaryStore) Read(after session.Cursor) ([]session.Record, error) {
	if s.failNextRead {
		s.failNextRead = false
		s.readFailures++
		return nil, session.ErrPersistenceFailed
	}
	return s.Store.Read(after)
}

func TestInputAdmissionDurableInputKeepsScheduledReceipt(t *testing.T) {
	for _, boundary := range []string{"closing", "delivery-write", "history-read"} {
		t.Run(boundary, func(t *testing.T) {
			cfg := testPersistenceConfig(t)
			a, err := testNewWithOptions(t, &cfg, Options{EffectiveConfigFrozen: true})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(a.Close)
			p := a.persistenceHandle()
			backend := journalBackend(t, p)
			backend.mu.Lock()
			store := &admissionBoundaryStore{Store: backend.store}
			switch boundary {
			case "closing":
				store.afterCommit = func(kind session.EventType) {
					if kind == session.EventTypeInputQueued {
						a.mu.Lock()
						a.lifecycle.closing = true
						a.mu.Unlock()
					}
				}
			case "delivery-write":
				store.failCommit = session.EventTypeInputDelivered
			case "history-read":
				store.afterCommit = func(kind session.EventType) {
					if kind == session.EventTypeInputDelivered {
						// Report a changed backend cursor so the next projection
						// must refresh through the injected failing reader.
						store.failNextRead = true
					}
				}
			}
			backend.store = store
			backend.mu.Unlock()
			cmd := protocol.NewSubmitInput("durable-command", protocol.SessionID(a.SessionID()), "durable-input", "accepted exactly once", protocol.InputFollowup)
			receipt := a.applyCommand(cmd)
			if receipt.Status != protocol.ReceiptScheduled || receipt.Error != nil || receipt.OperationID != protocol.OperationID(cmd.ID) {
				t.Fatalf("durably accepted input receipt = %+v; want Scheduled", receipt)
			}
			if retry := a.applyCommand(cmd); !reflect.DeepEqual(retry, receipt) {
				t.Fatalf("same-command retry = %+v; want original %+v", retry, receipt)
			}
			if store.committedQueue != 1 {
				t.Fatalf("durable input committed %d times; want one", store.committedQueue)
			}
			a.mu.Lock()
			cached, cachedBody, busy := a.inbox.seenInputs[cmd.Input.ID], a.inbox.seenInputBody[cmd.Input.ID], a.turn.busy
			a.mu.Unlock()
			if !reflect.DeepEqual(cached, receipt) || cachedBody == "" || busy {
				t.Fatalf("admission identity/receipt lost or provider started: cached=%+v digest=%q busy=%v", cached, cachedBody, busy)
			}
			if boundary == "history-read" && store.readFailures != 1 {
				t.Fatalf("history append failure was not exercised: reads=%d", store.readFailures)
			}
			if boundary != "closing" && !errors.Is(a.persistenceFailure(), session.ErrPersistenceFailed) {
				t.Fatalf("storage failure was not latched: %v", a.persistenceFailure())
			}
			// Read the authoritative log directly, bypassing the injected error:
			// recovery must retain exactly one pending or delivered user input.
			snapshot, err := archive.FromStore(store.Store, a.SessionID())
			if err != nil {
				t.Fatal(err)
			}
			if boundary == "history-read" {
				if len(snapshot.History) != 1 || snapshot.History[0].Content != cmd.Input.Text || len(snapshot.PendingInputs) != 0 {
					t.Fatalf("delivered input lost on replay: %+v", snapshot)
				}
			} else if len(snapshot.PendingInputs) != 1 || snapshot.PendingInputs[0].ID != cmd.Input.ID || len(snapshot.History) != 0 {
				t.Fatalf("accepted pending input lost on replay: %+v", snapshot)
			}
		})
	}
}

func TestInputAdmissionFailedQueueCommitRemainsRejected(t *testing.T) {
	cfg := testPersistenceConfig(t)
	a, err := testNewWithOptions(t, &cfg, Options{EffectiveConfigFrozen: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	p := a.persistenceHandle()
	backend := journalBackend(t, p)
	backend.mu.Lock()
	store := &admissionBoundaryStore{Store: backend.store, failCommit: session.EventTypeInputQueued}
	backend.store = store
	backend.mu.Unlock()
	cmd := protocol.NewSubmitInput("unaccepted-command", protocol.SessionID(a.SessionID()), "unaccepted-input", "not accepted", protocol.InputFollowup)
	receipt := a.applyCommand(cmd)
	if !receipt.Rejected() || receipt.Error == nil || receipt.Error.Code != protocol.ErrorInternal {
		t.Fatalf("failed queue commit receipt = %+v; want definite rejection", receipt)
	}
	if store.committedQueue != 0 {
		t.Fatalf("rejected input was durably accepted %d times", store.committedQueue)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.inbox.seenInputs) != 0 || len(a.conversation.durable.PendingInputViews()) != 0 {
		t.Fatalf("unaccepted input was published: %+v", a.conversation.durable.PendingInputViews())
	}
}

func (s *admissionBoundaryStore) CurrentCursor() session.Cursor {
	cursor := s.Store.CurrentCursor()
	if s.failNextRead {
		return cursor + 1
	}
	return cursor
}

func TestProjectInputAuthorizationRejectsAliasesAndAllowsRetry(t *testing.T) {
	const secret = "DENIED_INPUT_TEST_SECRET"
	for _, tc := range []struct {
		name, path, content, errorPrefix string
	}{
		{
			name: "skill", path: ".ccdp/skills/denied-input/SKILL.md",
			content:     "---\nname: denied-input\ndescription: " + secret + "\n---\n" + secret,
			errorPrefix: "load skills",
		},
		{
			name: "instructions", path: "AGENTS.md", content: secret,
			errorPrefix: "load project instructions",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := isolatedTestConfig(t, "input-authorization-model")
			cfg.NoSessionPersistence = false
			cfg.MaxTurns = 3
			private := t.TempDir()
			cfg.DisallowedDirectories = []string{private}
			source := filepath.Join(private, "secret.md")
			if err := os.WriteFile(source, []byte(tc.content), 0o600); err != nil {
				t.Fatal(err)
			}
			alias := filepath.Join(cfg.Workspace, filepath.FromSlash(tc.path))
			if err := os.MkdirAll(filepath.Dir(alias), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(source, alias); err != nil {
				t.Fatal(err)
			}

			provider := &formalCompletionProvider{}
			models := llm.NewModelRegistry()
			models.Register(provider)
			models.Route(cfg.Model, provider.Name())
			a, err := testNewWithOptions(t, &cfg, Options{EffectiveConfigFrozen: true, ProviderRegistry: models})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = a.CloseContext(context.Background()) })
			if tc.name == "skill" && len(a.services.skills.All()) != 0 {
				t.Fatal("constructor cached a skill from the denied alias")
			}
			if strings.Contains(a.services.skills.SkillsSection(), secret) {
				t.Fatal("constructor exposed the denied skill description")
			}

			formalCompletionTurn(t, a, "denied-input", "inspect this workspace")
			if provider.requestsCount() != 0 {
				t.Fatalf("provider called with unauthorized input: %d", provider.requestsCount())
			}
			view, err := a.Snapshot(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if view.LastTurn == nil || view.LastTurn.Status != protocol.TurnFailed ||
				!strings.Contains(view.LastTurn.Error, tc.errorPrefix) ||
				!strings.Contains(view.LastTurn.Error, "denied") {
				t.Fatalf("input rejection did not fail this turn: %+v", view.LastTurn)
			}
			if err := a.persistenceFailure(); err != nil {
				t.Fatalf("input authorization failure poisoned persistence: %v", err)
			}

			if err := os.Remove(alias); err != nil {
				t.Fatal(err)
			}
			formalCompletionTurn(t, a, "fixed-input", "retry after removing the denied alias")
			if provider.requestsCount() != 1 {
				t.Fatalf("provider requests after retry=%d, want 1", provider.requestsCount())
			}
			view, err = a.Snapshot(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if view.LastTurn == nil || view.LastTurn.Status != protocol.TurnSucceeded {
				t.Fatalf("fixed input did not recover the next turn: %+v", view.LastTurn)
			}
			if err := a.persistenceFailure(); err != nil {
				t.Fatalf("retry left persistence unusable: %v", err)
			}
			provider.mu.Lock()
			requests, err := json.Marshal(provider.requests)
			provider.mu.Unlock()
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(requests), secret) {
				t.Fatal("denied input leaked into the retried provider request")
			}
		})
	}
}

func inputPNG(t *testing.T, red uint8) protocol.InputImage {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 3))
	img.Set(0, 0, color.RGBA{R: red, A: 255})
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return protocol.InputImage{MediaType: "image/png", Data: b.Bytes()}
}

func TestClipboardInputReachesProviderAsImage(t *testing.T) {
	provider := &formalCompletionProvider{}
	a, _ := formalCompletionAgent(t, provider)
	img := inputPNG(t, 255)
	cmd := protocol.NewSubmitInput("clipboard-send", protocol.SessionID(a.SessionID()), "clipboard-input", "", protocol.InputSteer)
	cmd.Input.Images = []protocol.InputImage{img}
	if receipt, err := a.Submit(context.Background(), cmd); err != nil || receipt.Rejected() {
		t.Fatalf("submit: %+v %v", receipt, err)
	}
	view := waitJournalRuntimeIdle(t, a)
	if view.LastTurn.Status != protocol.TurnSucceeded {
		t.Fatal(view.LastTurn)
	}
	provider.mu.Lock()
	defer provider.mu.Unlock()
	if len(provider.requests) != 1 {
		t.Fatal("provider request missing")
	}
	found := false
	for _, msg := range provider.requests[0].Messages {
		if !isTaskMessage(msg) {
			continue
		}
		// Prepared providers receive an owned JSON-normalized request.
		encoded, _ := json.Marshal(msg.Content)
		var parts []llm.ContentPart
		if err := json.Unmarshal(encoded, &parts); err != nil {
			t.Fatalf("image sent as plain text: %s", encoded)
		}
		for _, part := range parts {
			if part.ImageURL != nil && part.ImageURL.URL == "data:image/png;base64,"+base64.StdEncoding.EncodeToString(img.Data) {
				found = true
			}
		}
	}
	if !found {
		t.Fatal("provider did not receive exact image bytes")
	}
}

func TestTextOnlyModelOmitsImagesWithPlaceholderAndPreservesHistory(t *testing.T) {
	provider := &formalCompletionProvider{}
	a, _ := formalCompletionAgent(t, provider)
	a.mu.Lock()
	textModel := "test/text-only"
	visionModel := a.services.cfg.Model
	a.services.cfg.Providers = map[string]config.ProviderConfig{
		"test": {
			BaseURL: "http://127.0.0.1:1",
			WireAPI: "chat",
			ModelConfigs: map[string]config.ModelConfig{
				"text-only": {Input: []string{"text"}},
			},
		},
	}
	a.mu.Unlock()

	img := inputPNG(t, 255)
	cmd := protocol.NewSubmitInput("text-only-img", protocol.SessionID(a.SessionID()), "clipboard-input", "explain this", protocol.InputSteer)
	cmd.Input.Images = []protocol.InputImage{img}
	if receipt, err := a.Submit(context.Background(), cmd); err != nil || receipt.Rejected() {
		t.Fatalf("submit: %+v %v", receipt, err)
	}
	view := waitJournalRuntimeIdle(t, a)
	if view.LastTurn.Status != protocol.TurnSucceeded {
		t.Fatal(view.LastTurn)
	}

	history := a.History()
	a.mu.Lock()
	cfgCopy := a.services.cfg.Clone()
	a.mu.Unlock()

	textReq, buildErr := prompt.Build(cfgCopy, textModel, "sys", history, nil, a.frozenImageBytes)
	if buildErr != nil {
		t.Fatal(buildErr)
	}
	sawPlaceholder := false
	for _, msg := range textReq.Messages {
		if msg.Role != "user" {
			continue
		}
		text, ok := msg.Content.(string)
		if !ok {
			t.Fatalf("text-only model received non-string content: %#v", msg.Content)
		}
		if strings.Contains(text, prompt.UnsupportedImagePlaceholder) && strings.Contains(text, "explain this") {
			sawPlaceholder = true
		}
	}
	if !sawPlaceholder {
		t.Fatalf("text-only request missing image placeholder: %+v", textReq.Messages)
	}

	// Original frozen image remains intact when switching back to a vision model.
	visionReq, buildErr := prompt.Build(cfgCopy, visionModel, "sys", history, nil, a.frozenImageBytes)
	if buildErr != nil {
		t.Fatal(buildErr)
	}
	sawImage := false
	for _, msg := range visionReq.Messages {
		parts, ok := msg.Content.([]llm.ContentPart)
		if !ok {
			continue
		}
		for _, part := range parts {
			if part.ImageURL != nil && part.ImageURL.URL == "data:image/png;base64,"+base64.StdEncoding.EncodeToString(img.Data) {
				sawImage = true
			}
		}
	}
	if !sawImage {
		t.Fatal("switching back to a vision model lost the original frozen image")
	}
}

func TestClipboardInputDurableQueueReplayAndIdentity(t *testing.T) {
	cfg := testPersistenceConfig(t)
	a, err := testNewWithOptions(t, &cfg, Options{EffectiveConfigFrozen: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	local, pasted := inputPNG(t, 1), inputPNG(t, 2)
	if err := os.WriteFile(filepath.Join(cfg.Workspace, "local.png"), local.Data, 0600); err != nil {
		t.Fatal(err)
	}
	cmd := protocol.NewSubmitInput("queued-images", protocol.SessionID(a.SessionID()), "image-input", "compare ![local](local.png)", protocol.InputFollowup)
	cmd.Input.Images = []protocol.InputImage{pasted}
	a.mu.Lock()
	a.turn.busy = true
	a.mu.Unlock()
	receipt := a.applySubmitInput(cmd)
	a.mu.Lock()
	a.turn.busy = false
	a.mu.Unlock()
	if receipt.Rejected() {
		t.Fatal(receipt.Error)
	}
	if err := a.CloseContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	snapshot, err := archive.Load(cfg.SessionDir, a.SessionID())
	if err != nil {
		t.Fatal(err)
	}
	resumed, err := Resume(&cfg, snapshot)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(resumed.Close)
	if receipt := resumed.applySubmitInput(cmd); receipt.Rejected() {
		t.Fatalf("same typed input rejected after restart: %+v", receipt)
	}
	changed := cmd
	copy := *cmd.Input
	changed.Input = &copy
	changed.Input.Images = []protocol.InputImage{inputPNG(t, 3)}
	if receipt := resumed.applySubmitInput(changed); !receipt.Rejected() {
		t.Fatal("different image reused input ID")
	}
	resumed.mu.Lock()
	pending := resumed.conversation.durable.PendingInputViews()[0]
	frozen := resumed.inbox.inputAttachments[pending.ID]
	resumed.mu.Unlock()
	msg := messages.Message{Role: messages.RoleUser, Content: pending.Text, ImagesFrozen: true, ImageAttachments: frozen.Attachments}
	parts, _, hasImage, err := prompt.ImageLoader(resumed.frozenImageBytes).Parts(msg, prompt.MaxAttachmentBytes)
	if err != nil || !hasImage {
		t.Fatalf("replay: %v", err)
	}
	var urls []string
	for _, part := range parts {
		if part.ImageURL != nil {
			urls = append(urls, part.ImageURL.URL)
		}
	}
	if len(urls) != 2 || urls[0] != "data:image/png;base64,"+base64.StdEncoding.EncodeToString(local.Data) || urls[1] != "data:image/png;base64,"+base64.StdEncoding.EncodeToString(pasted.Data) {
		t.Fatal("mixed local/clipboard replay lost or reordered bytes")
	}
	records, err := resumed.persistenceHandle().Read(session.Beginning)
	if err != nil {
		t.Fatal(err)
	}
	for _, record := range records {
		if queued, ok := record.Event.(*session.InputQueued); ok && queued.InputID == "image-input" {
			if len(queued.Attachments) != 2 || len(queued.InputDigest) != 64 {
				t.Fatal("missing attachment blob refs or input digest")
			}
			if strings.Contains(queued.Text, base64.StdEncoding.EncodeToString(pasted.Data)) {
				t.Fatal("raw image leaked into transcript")
			}
		}
	}
}

func TestClipboardInputCannotBypassLocalPathChecks(t *testing.T) {
	a := newAgentForTest(t)
	defer a.Close()
	for _, text := range []string{"![escape](../outside.png)", "![forged](ccdp-clipboard:1)"} {
		cmd := protocol.NewSubmitInput("invalid", protocol.SessionID(a.SessionID()), "invalid", text, protocol.InputSteer)
		cmd.Input.Images = []protocol.InputImage{inputPNG(t, 255)}
		if receipt := a.applySubmitInput(cmd); !receipt.Rejected() {
			t.Fatal("untrusted path accepted")
		}
	}
}

func TestMarkdownImagesRespectReadPolicy(t *testing.T) {
	cfg := isolatedTestConfig(t, "image-authorization-model")
	private := filepath.Join(cfg.Workspace, "private")
	if err := os.MkdirAll(private, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg.DisallowedDirectories = []string{private}
	secret := inputPNG(t, 123)
	source := filepath.Join(private, "secret.png")
	if err := os.WriteFile(source, secret.Data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(source, filepath.Join(cfg.Workspace, "alias.png")); err != nil {
		t.Fatal(err)
	}
	allowed := inputPNG(t, 45)
	if err := os.WriteFile(filepath.Join(cfg.Workspace, "allowed.png"), allowed.Data, 0o600); err != nil {
		t.Fatal(err)
	}
	provider := &formalCompletionProvider{}
	models := llm.NewModelRegistry()
	models.Register(provider)
	models.Route(cfg.Model, provider.Name())
	a, err := testNewWithOptions(t, &cfg, Options{EffectiveConfigFrozen: true, ProviderRegistry: models})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.CloseContext(context.Background()) })

	for _, path := range []string{"private/secret.png", "alias.png"} {
		if _, err := a.currentSandbox().ResolveRead(path); err == nil {
			t.Fatalf("test setup allowed denied path %q", path)
		}
		cmd := protocol.NewSubmitInput(protocol.CommandID(path), protocol.SessionID(a.SessionID()), protocol.InputID(path), "inspect ![image]("+path+")", protocol.InputSteer)
		receipt, err := a.Submit(context.Background(), cmd)
		if err != nil || !receipt.Rejected() {
			t.Fatalf("denied attachment admission: receipt=%+v err=%v", receipt, err)
		}
	}
	if provider.requestsCount() != 0 {
		t.Fatal("denied image admission reached the provider")
	}
	if err := a.persistenceFailure(); err != nil {
		t.Fatalf("rejected attachment poisoned persistence: %v", err)
	}

	// Collaboration/legacy messages are expanded at request construction.
	// They must use the frozen step policy too.
	cmd := protocol.NewSubmitInput("legacy-image", protocol.SessionID(a.SessionID()), "legacy-image", "reference ![image](alias.png)", protocol.InputMessage)
	if receipt, err := a.Submit(context.Background(), cmd); err != nil || receipt.Rejected() {
		t.Fatalf("message admission: receipt=%+v err=%v", receipt, err)
	}
	formalCompletionTurn(t, a, "allowed-image", "inspect ![image](allowed.png)")
	provider.mu.Lock()
	requests, err := json.Marshal(provider.requests)
	provider.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(requests), base64.StdEncoding.EncodeToString(secret.Data)) {
		t.Fatal("denied image bytes leaked into a provider request")
	}
	if !strings.Contains(string(requests), base64.StdEncoding.EncodeToString(allowed.Data)) {
		t.Fatal("authorized image did not reach the provider")
	}
}
