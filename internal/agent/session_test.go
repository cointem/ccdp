package agent

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"ccdp/internal/config"
	"ccdp/internal/llm"
	"ccdp/internal/messages"
	"ccdp/internal/permissions"
	"ccdp/internal/prompt"
	"ccdp/internal/protocol"
	"ccdp/internal/sandbox"
	"ccdp/internal/session"
	"ccdp/internal/session/archive"
	"ccdp/internal/tools"
)

func sessionRepairAgent(t *testing.T, memory bool) (*Agent, config.Config) {
	t.Helper()
	cfg := testPersistenceConfig(t)
	cfg.NoSessionPersistence = memory
	cfg.EnableGuardian, cfg.EnableProjectMemory = config.BoolPtr(false), false
	cfg.MCPServers = nil
	a, err := testNewWithOptions(t, &cfg, Options{EffectiveConfigFrozen: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	return a, cfg
}

func sessionRepairSeed(t *testing.T, a *Agent, history []messages.Message) {
	t.Helper()
	if err := a.persistenceHandle().InitializeHistory(context.Background(), history, "repair-seed"); err != nil {
		t.Fatal(err)
	}
	a.mu.Lock()
	a.conversation.durable.History = messages.Clone(history)
	a.mu.Unlock()
}

func sessionRepairHistory(n int) []messages.Message {
	history := make([]messages.Message, n)
	for i := range history {
		history[i] = messages.Message{ID: fmt.Sprintf("repair-message-%d", i), Role: messages.RoleAssistant,
			Content: fmt.Sprintf("answer %d", i), CreatedAt: time.Unix(int64(i+1), 0).UTC()}
	}
	return history
}

func TestSessionRepairLongHistoryRestoreAndRemove(t *testing.T) {
	a, root := codingFixture(t)
	want := sessionRepairHistory(300)
	sessionRepairSeed(t, a, want)
	point, err := a.captureRecoveryPoint(context.Background(), "repair-checkpoint", "long conversation")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.appendHistory(messages.Message{ID: "repair-later", Role: messages.RoleAssistant, Content: "later answer"}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "chosen.txt")
	finish, err := a.beforeCodingWrite(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("changed\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := finish(); err != nil {
		t.Fatal(err)
	}
	out, err := a.runRestore(context.Background(), protocol.Command{ID: "repair-prepare", Workflow: &protocol.WorkflowCommand{Action: "prepare", ID: point.ID, Mode: "both"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.runRestore(context.Background(), protocol.Command{ID: "repair-apply", Workflow: &protocol.WorkflowCommand{Action: "apply", ID: deliveryID(t, out)}}); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "base\n" {
		t.Fatalf("restore files: %q, %v", got, err)
	}
	assertHistory := func() {
		t.Helper()
		if got := a.History(); !reflect.DeepEqual(got, want) {
			t.Fatalf("live history differs: got %d messages, want %d", len(got), len(want))
		}
		loaded, err := archive.Load(a.services.cfg.SessionDir, a.SessionID())
		if err != nil || !reflect.DeepEqual(loaded.History, want) {
			t.Fatalf("replay history differs: %v", err)
		}
		view, err := a.Snapshot(context.Background())
		if err != nil || len(view.Transcript) == 0 || view.Transcript[len(view.Transcript)-1].ID != want[len(want)-1].ID {
			t.Fatalf("transcript did not follow replacement: %v", err)
		}
	}
	assertHistory()
	if err := a.appendHistory(messages.Message{ID: "repair-remove", Role: messages.RoleAssistant, Content: "remove this answer"}); err != nil {
		t.Fatal(err)
	}
	if err := a.rewindMessagesCommand(protocol.Command{ID: "repair-rewind-command", SessionID: protocol.SessionID(a.SessionID()), Type: protocol.CommandRewindConversation, Rewind: &protocol.RewindConversation{Count: len(want)}}); err != nil {
		t.Fatal(err)
	}
	assertHistory()
}

func TestSessionRepairOversizedRestoreLeavesFilesUntouched(t *testing.T) {
	a, root := codingFixture(t)
	history := sessionRepairHistory(2)
	for i := range history {
		history[i].Content = strings.Repeat("x", int(session.DefaultMaxTransactionBytes/2))
	}
	sessionRepairSeed(t, a, history)
	point, err := a.captureRecoveryPoint(context.Background(), "repair-oversized", "oversized checkpoint history")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.clearHistoryCommand(protocol.Command{ID: "repair-clear", SessionID: protocol.SessionID(a.SessionID()), Type: protocol.CommandClearConversation}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "chosen.txt")
	finish, err := a.beforeCodingWrite(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("keep these newer bytes\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := finish(); err != nil {
		t.Fatal(err)
	}
	out, err := a.runRestore(context.Background(), protocol.Command{ID: "repair-oversized-prepare", Workflow: &protocol.WorkflowCommand{Action: "prepare", ID: point.ID, Mode: "both"}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = a.runRestore(context.Background(), protocol.Command{ID: "repair-oversized-apply", Workflow: &protocol.WorkflowCommand{Action: "apply", ID: deliveryID(t, out)}})
	if !errors.Is(err, session.ErrTooLarge) {
		t.Fatalf("oversized replacement should fail admission: %v", err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "keep these newer bytes\n" {
		t.Fatalf("failed admission modified files: %q, %v", got, err)
	}
	if len(a.History()) != 0 {
		t.Fatal("failed admission published replacement history")
	}
}

func TestSessionRepairReplacementPreflightUsesRealTransactionSize(t *testing.T) {
	a, _ := sessionRepairAgent(t, true)
	if err := a.appendHistory(messages.Message{ID: "repair-before-limit", Role: messages.RoleAssistant, Content: "old context"}); err != nil {
		t.Fatal(err)
	}
	history := sessionRepairHistory(2)
	for i := range history {
		history[i].Content = strings.Repeat("x", int(session.DefaultMaxTransactionBytes/2))
	}
	p := a.persistenceHandle()
	const turn = "repair-limit-turn"
	err := p.ValidateHistoryReplacement(history, turn)
	if !errors.Is(err, session.ErrTooLarge) {
		t.Fatalf("expected sizing probe to exceed transaction limit: %v", err)
	}
	// Size the replacement exactly to the admission boundary. The same event
	// and transaction envelope must then fit when the real writer commits it.
	message := err.Error()
	start := strings.Index(message, "transaction is ")
	var size, limit int64
	if start < 0 {
		t.Fatal(err)
	}
	if _, err := fmt.Sscanf(message[start:], "transaction is %d bytes, limit %d", &size, &limit); err != nil {
		t.Fatal(err)
	}
	history[1].Content = history[1].Content[:len(history[1].Content)-int(size-limit)]
	if err := p.ValidateHistoryReplacement(history, turn); err != nil {
		t.Fatalf("sized replacement did not pass admission: %v", err)
	}
	if err := p.PersistHistoryMessages(history, turn); err != nil {
		t.Fatalf("admitted replacement failed its real commit: %v", err)
	}
}

func sessionRepairAssertImage(t *testing.T, a *Agent, message messages.Message, image []byte) {
	t.Helper()
	if !message.ImagesFrozen || len(message.ImageAttachments) != 1 {
		t.Fatalf("image metadata lost: frozen=%v attachments=%d", message.ImagesFrozen, len(message.ImageAttachments))
	}
	got, err := a.frozenImageBytes(message.ImageAttachments[0])
	if err != nil || !bytes.Equal(got, image) {
		t.Fatalf("frozen image bytes changed: %v", err)
	}
	parts, _, found, err := prompt.ImageLoader(a.frozenImageBytes).Parts(message, prompt.MaxAttachmentBytes)
	if err != nil || !found {
		t.Fatalf("cannot construct provider image: %v", err)
	}
	want := "data:image/png;base64," + base64.StdEncoding.EncodeToString(image)
	for _, part := range parts {
		if part.ImageURL != nil && part.ImageURL.URL == want {
			return
		}
	}
	t.Fatal("provider content omitted exact frozen image bytes")
}

func TestSessionRepairDiskToMemoryPreservesHistoryAndPendingImages(t *testing.T) {
	a, cfg := sessionRepairAgent(t, false)
	historical, pending := inputPNG(t, 12), inputPNG(t, 34)
	message := messages.Message{ID: "repair-historical-image", Role: messages.RoleUser, Content: "historical ![image](deleted.png)",
		ImagesFrozen: true, ImageAttachments: []messages.ImageAttachment{{Path: "deleted.png", MediaType: historical.MediaType, Data: historical.Data}}}
	if err := a.appendHistory(message); err != nil {
		t.Fatal(err)
	}
	cmd := protocol.NewSubmitInput("repair-pending-command", protocol.SessionID(a.SessionID()), "repair-pending-image", "pending image", protocol.InputFollowup)
	cmd.Input.Images = []protocol.InputImage{pending}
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
	id := a.SessionID()
	if err := a.CloseContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	snapshot, err := archive.Load(cfg.SessionDir, id)
	if err != nil {
		t.Fatal(err)
	}
	cfg.NoSessionPersistence = true
	resumed, err := Resume(&cfg, snapshot)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(resumed.Close)
	// The imported session owns its blob bytes; neither source log nor original
	// attachment paths remain available for subsequent provider construction.
	if err := os.RemoveAll(filepath.Join(cfg.SessionDir, id)); err != nil {
		t.Fatal(err)
	}
	history := resumed.History()
	if len(history) != 1 || history[0].ID != message.ID {
		t.Fatal("historical message identity lost")
	}
	sessionRepairAssertImage(t, resumed, history[0], historical.Data)
	input, ok, err := resumed.claimPendingInputAndAppend("turn-repair", protocol.InputFollowup)
	if err != nil || !ok || input.ID != "repair-pending-image" {
		t.Fatalf("pending input identity lost: %+v, %v", input, err)
	}
	history = resumed.History()
	sessionRepairAssertImage(t, resumed, history[len(history)-1], pending.Data)
}

func TestSessionRepairSyntheticMemoryResumePreservesImages(t *testing.T) {
	cfg := testPersistenceConfig(t)
	cfg.NoSessionPersistence = true
	historical, pending := inputPNG(t, 56), inputPNG(t, 78)
	snapshot := &archive.Snapshot{ID: "repair-synthetic", Workspace: cfg.Workspace, Model: cfg.Model,
		History: []messages.Message{{ID: "repair-synthetic-history", Role: messages.RoleUser, Content: "history ![image](history.png)", ImagesFrozen: true,
			ImageAttachments: []messages.ImageAttachment{{MediaType: historical.MediaType, Data: historical.Data}}}},
		PendingInputs:      []protocol.InputView{{ID: "repair-synthetic-pending", Text: "pending ![image](pending.png)", Strategy: protocol.InputFollowup}},
		PendingAttachments: map[string][]messages.ImageAttachment{"repair-synthetic-pending": {{MediaType: pending.MediaType, Data: pending.Data}}}}
	a, err := Resume(&cfg, snapshot)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	sessionRepairAssertImage(t, a, a.History()[0], historical.Data)
	_, ok, err := a.claimPendingInputAndAppend("turn-repair-synthetic", protocol.InputFollowup)
	if err != nil || !ok {
		t.Fatalf("cannot deliver synthetic pending image: %v", err)
	}
	history := a.History()
	sessionRepairAssertImage(t, a, history[len(history)-1], pending.Data)
}

func TestSessionRepairMemoryForkSurvivesSourceCloseAndSessionSwitch(t *testing.T) {
	a, cfg := sessionRepairAgent(t, true)
	image := inputPNG(t, 90)
	if err := a.appendHistory(messages.Message{ID: "repair-fork-image", Role: messages.RoleUser, Content: "fork ![image](fork.png)", ImagesFrozen: true,
		ImageAttachments: []messages.ImageAttachment{{MediaType: image.MediaType, Data: image.Data}}}); err != nil {
		t.Fatal(err)
	}
	sourceID := a.SessionID()
	forkID, err := a.Fork(-1)
	if err != nil {
		t.Fatal(err)
	}
	fork, err := a.OpenSession(forkID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(fork.Close)
	if err := a.CloseContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	sessionRepairAssertImage(t, fork, fork.History()[0], image.Data)
	if err := fork.appendHistory(messages.Message{ID: "repair-fork-answer", Role: messages.RoleAssistant, Content: "fork answer"}); err != nil {
		t.Fatal(err)
	}
	original, err := fork.OpenSession(sourceID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(original.Close)
	if err := fork.CloseContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	if original.SessionID() != sourceID || len(original.History()) != 1 {
		t.Fatal("opening original session merged fork history")
	}
	again, err := original.OpenSession(forkID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(again.Close)
	if got := again.History(); len(got) != 2 || got[1].ID != "repair-fork-answer" {
		t.Fatal("switching back lost fork's later history")
	}
	sessionRepairAssertImage(t, again, again.History()[0], image.Data)
	if _, err := os.Stat(cfg.SessionDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("memory session operations touched disk: %v", err)
	}
}

func TestSessionRepairReplacementOutputRemainsAddressable(t *testing.T) {
	a, _ := sessionRepairAgent(t, false)
	if err := a.appendHistory(messages.Message{ID: "repair-old", Role: messages.RoleAssistant, Content: "old context"}); err != nil {
		t.Fatal(err)
	}
	text := strings.Repeat("replacement summary\n", 16000)
	candidate := []messages.Message{{ID: "repair-replacement", Role: messages.RoleAssistant, Content: text}}
	if err := a.persistenceHandle().PersistHistoryMessages(candidate, "turn-repair-replacement"); err != nil {
		t.Fatal(err)
	}
	page, err := a.Sessions().ReadTranscript(context.Background(), protocol.SessionID(a.SessionID()), 0, 64)
	if err != nil || len(page.Items) == 0 || page.Items[len(page.Items)-1].ID != candidate[0].ID {
		t.Fatalf("replacement transcript item missing: %v", err)
	}
	item := page.Items[len(page.Items)-1]
	output, err := a.Sessions().ReadOutput(context.Background(), protocol.SessionID(a.SessionID()), item.ID, 0, 65536)
	if err != nil || output.Text != text[:65536] || !output.More {
		t.Fatalf("replacement transcript item cannot read full output: %v", err)
	}
}

func TestSessionRepairReplacementDiscardsOldToolRecovery(t *testing.T) {
	a, _ := sessionRepairAgent(t, false)
	call := messages.ToolCall{ID: "repair-uncertain-call", Name: "Read", Arguments: map[string]any{"file_path": "x"}}
	if err := a.appendHistory(messages.AssistantWithTools("old tool round", []messages.ToolCall{call})); err != nil {
		t.Fatal(err)
	}
	if _, err := a.persistenceHandle().CommitEvents("repair-uncertain-start", session.ToolStarted{TurnID: "turn-0", Call: session.ToolCall{CallID: call.ID, ToolID: call.Name, Arguments: []byte(`{"file_path":"x"}`)}, Fingerprint: "repair-fingerprint"}); err != nil {
		t.Fatal(err)
	}
	if err := a.clearHistoryCommand(protocol.Command{ID: "repair-discard-tools", SessionID: protocol.SessionID(a.SessionID()), Type: protocol.CommandClearConversation}); err != nil {
		t.Fatal(err)
	}
	snapshot, err := archive.Load(a.services.cfg.SessionDir, a.SessionID())
	if err != nil || len(snapshot.History) != 0 {
		t.Fatalf("discarded tool round reappeared after reset: history=%+v, %v", snapshot.History, err)
	}
}

func TestNewSessionIDUniqueConcurrent(t *testing.T) {
	const (
		workers   = 32
		perWorker = 512
	)
	ids := make(chan string, workers*perWorker)
	var wg sync.WaitGroup
	for worker := 0; worker < workers; worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				ids <- newSessionID()
			}
		}()
	}
	wg.Wait()
	close(ids)

	seen := make(map[string]struct{}, workers*perWorker)
	for id := range ids {
		if err := archive.ValidateID(id); err != nil {
			t.Fatalf("generated invalid session id %q: %v", id, err)
		}
		if _, exists := seen[id]; exists {
			t.Fatalf("generated duplicate session id %q", id)
		}
		seen[id] = struct{}{}
	}
	if len(seen) != workers*perWorker {
		t.Fatalf("generated %d unique ids, want %d", len(seen), workers*perWorker)
	}
}

type sessionIDTestProvider struct{}

func (sessionIDTestProvider) Name() string { return "session-id-test-provider" }

func (sessionIDTestProvider) Stream(_ context.Context, _ llm.CompletionRequest, _ func(string)) (llm.StreamResult, error) {
	return llm.StreamResult{Text: "ok"}, nil
}

func TestNewConcurrentAgentsHaveUniqueSessionIDs(t *testing.T) {
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	cfg.SessionDir = filepath.Join(cfg.Workspace, "sessions")
	cfg.Model = "session-id-test-model"
	cfg.BaseURL = "http://127.0.0.1:1/unreachable"
	cfg.NoSessionPersistence = true
	cfg.EnableGuardian = config.BoolPtr(false)
	cfg.EnableProjectMemory = false
	models := llm.NewModelRegistry()
	provider := sessionIDTestProvider{}
	models.Register(provider)
	models.Route(cfg.Model, provider.Name())

	const workers = 32
	ids := make(chan string, workers)
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a, err := testNewWithOptions(t, &cfg, Options{
				EffectiveConfigFrozen: true,
				ProviderRegistry:      models,
			})
			if err != nil {
				errs <- err
				return
			}
			ids <- a.SessionID()
			a.Close()
		}()
	}
	wg.Wait()
	close(ids)
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	seen := make(map[string]struct{}, workers)
	for id := range ids {
		if _, exists := seen[id]; exists {
			t.Fatalf("concurrent agents shared session id %q", id)
		}
		seen[id] = struct{}{}
	}
	if len(seen) != workers {
		t.Fatalf("constructed %d agents, got %d unique session ids", workers, len(seen))
	}
}

func TestSessionDataIsReadableAndWriteProtected(t *testing.T) {
	for _, nested := range []bool{false, true} {
		for _, rebuild := range []bool{false, true} {
			t.Run(fmt.Sprintf("nested=%v/rebuild=%v", nested, rebuild), func(t *testing.T) {
				workspace := t.TempDir()
				sessions := filepath.Join(t.TempDir(), "sessions")
				if nested {
					sessions = filepath.Join(workspace, ".ccdp", "sessions")
				}
				cfg := &config.Config{Workspace: workspace, SessionDir: sessions}
				makePolicy := func() *sandbox.Sandbox {
					if rebuild {
						return buildSandbox(cfg, workspace)
					}
					return cfg.Sandbox()
				}
				path := filepath.Join(sessions, "other-session", "outputs", "web.txt")
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte("saved output\n"), 0600); err != nil {
					t.Fatal(err)
				}
				sb := makePolicy()
				r := tools.NewResources("current", filepath.Join(sessions, "current"), t.TempDir()+"/runtime")
				defer r.Close()
				ctx := r.Context(nil, workspace, sb)
				ctx.Args = map[string]any{"file_path": path}
				if out, err := executeToolText(tools.NewReadTool(), ctx); err != nil || !strings.Contains(out, "saved output") {
					t.Fatalf("session data should be readable: out=%q err=%v", out, err)
				}
				ctx.Args = map[string]any{"file_path": path, "content": "changed"}
				if _, err := executeToolText(tools.NewWriteTool(), ctx); err == nil {
					t.Fatal("session state became writable")
				}
				cfg.DisallowedDirectories = []string{sessions}
				ctx = r.Context(nil, workspace, makePolicy())
				ctx.Args = map[string]any{"file_path": path}
				if _, err := executeToolText(tools.NewReadTool(), ctx); err == nil {
					t.Fatal("explicit user denial was ignored")
				}
			})
		}
	}
}

func TestWebFetchContinuationReadableAfterSessionResume(t *testing.T) {
	body := strings.Repeat("preview 中文 ", 1000) + "\nlast line\n"
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		fmt.Fprint(w, body)
	}))
	defer proxy.Close()
	a, cfg := sessionRepairAgent(t, false)
	a.services.cfg.NetworkProxy = proxy.URL
	a.services.sandbox.NetworkProxy = proxy.URL
	a.services.perms.SetMode(permissions.ModeAuto)
	a.services.registry.Register(tools.NewWebFetchTool())
	call := messages.ToolCall{ID: "web-full-output", Name: "WebFetch", Arguments: map[string]any{"url": "http://public.invalid/article", "max_chars": 256}}
	if err := a.appendHistory(messages.AssistantWithTools("fetch", []messages.ToolCall{call})); err != nil {
		t.Fatal(err)
	}
	result := a.executeToolResultWithJournal(call, toolJournalContextForStep(testToolStep(t, a)))
	if result.IsError || !result.DisplayTruncated || result.OutputID == "" || !strings.Contains(result.Output, "ReadOutput output_id=") {
		t.Fatalf("missing shared continuation: %+v", result)
	}
	if strings.Contains(result.Output, "last line") {
		t.Fatal("max_chars did not limit the preview")
	}
	a.Close()
	snapshot, err := archive.Load(cfg.SessionDir, a.SessionID())
	if err != nil {
		t.Fatal(err)
	}
	opened, err := Resume(&cfg, snapshot)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(opened.Close)
	page, err := opened.readOutput(context.Background(), result.OutputID, 0, 65536)
	if err != nil || !strings.HasSuffix(page.Text, body) || page.More {
		t.Fatalf("resume lost full output: bytes=%d, %v", len(page.Text), err)
	}
	forkID, err := opened.Fork(-1)
	if err != nil {
		t.Fatal(err)
	}
	fork, err := opened.OpenSession(forkID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(fork.Close)
	opened.Close()
	copied, err := fork.readOutput(context.Background(), result.OutputID, 0, 65536)
	if err != nil || copied.Text != page.Text {
		t.Fatalf("fork lost full output: %v", err)
	}
}

func TestSessionTitle(t *testing.T) {
	hist := []messages.Message{
		{Role: messages.RoleSystem, Content: "sys"},
		{Role: messages.RoleAssistant, Content: "answer"},
		{Role: messages.RoleUser, Content: "fix the\n  bug in   parser.go please"},
	}
	got := archive.Title(hist)
	want := "fix the bug in parser.go please"
	if got != want {
		t.Errorf("archive.Title = %q, want %q", got, want)
	}

	// Long titles are capped (60 runes + ellipsis).
	long := strings.Repeat("x", 100)
	if got := archive.Title([]messages.Message{{Role: messages.RoleUser, Content: long}}); !strings.HasSuffix(got, "…") || len([]rune(got)) != 61 {
		t.Errorf("long title not capped: %q (%d runes)", got, len([]rune(got)))
	}

	// No user message → empty title.
	if got := archive.Title([]messages.Message{{Role: messages.RoleAssistant, Content: "hi"}}); got != "" {
		t.Errorf("expected empty title, got %q", got)
	}
}

func TestSessionTitleEmptyHistory(t *testing.T) {
	// Empty history snapshots tolerate a missing title.
	snap := archive.Snapshot{ID: "x", History: nil}
	if snap.Title != "" {
		t.Errorf("expected empty title, got %q", snap.Title)
	}
}
