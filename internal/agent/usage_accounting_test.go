package agent

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"ccdp/internal/config"
	"ccdp/internal/llm"
	"ccdp/internal/messages"
	"ccdp/internal/protocol"
	"ccdp/internal/session"
	"ccdp/internal/session/archive"
)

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
		r, err := root.services.supervisor.launch(root, context.Background(), childTask{Description: "inspect", Role: "explorer"}, childPurposeTask, "budget")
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
		<-r.done
		if r.err != nil {
			t.Fatal(r.err)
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

func call(id, name string) messages.ToolCall {
	return messages.ToolCall{ID: id, Name: name, Arguments: map[string]any{"x": "1"}}
}

func pairSanitize(t *testing.T, name string, hist, want []messages.Message) {
	t.Helper()
	got := sanitizeToolPairs(hist)
	if len(got) != len(want) {
		t.Fatalf("%s: got %d messages, want %d\n got: %+v\nwant: %+v", name, len(got), len(want), got, want)
	}
	for i := range got {
		if got[i].Role != want[i].Role || got[i].Content != want[i].Content {
			t.Errorf("%s: message %d = (%s, %q), want (%s, %q)", name, i, got[i].Role, got[i].Content, want[i].Role, want[i].Content)
		}
		if len(got[i].ToolCalls) != len(want[i].ToolCalls) {
			t.Errorf("%s: message %d tool calls = %d, want %d", name, i, len(got[i].ToolCalls), len(want[i].ToolCalls))
		}
	}
}

func TestSanitizeToolPairsDropsOrphanResults(t *testing.T) {
	hist := []messages.Message{
		{Role: messages.RoleUser, Content: "hi"},
		{Role: messages.RoleAssistant, Content: "calling", ToolCalls: []messages.ToolCall{call("1", "Bash")}},
		// result for call 1 removed by a rewrite:
		{Role: messages.RoleTool, ToolCallID: "1", Content: "out"},
		{Role: messages.RoleAssistant, Content: "done"},
	}
	// drop the tool result:
	hist = append(hist[:2], hist[3])
	// The assistant keeps its call record and gets a synthetic error result
	// (mirrors the scheduler's interrupt semantics), rather than silently
	// losing the fact that a call was attempted.
	got := sanitizeToolPairs(hist)
	if len(got) != 4 {
		t.Fatalf("got %d messages, want 4 (assistant + synthetic result)", len(got))
	}
	if got[1].Role != messages.RoleAssistant || len(got[1].ToolCalls) != 1 {
		t.Errorf("message 1 = (%s, %d calls), want assistant keeping its call", got[1].Role, len(got[1].ToolCalls))
	}
	if got[2].ToolCallID != "1" || !strings.Contains(got[2].Content, "execution state is unknown") {
		t.Errorf("message 2 = (%s, %q), want synthetic result for call 1", got[2].Role, got[2].Content)
	}
	if got[3].Role != messages.RoleAssistant || got[3].Content != "done" {
		t.Errorf("message 3 = (%s, %q), want trailing assistant preserved", got[3].Role, got[3].Content)
	}
}

func TestSanitizeToolPairsFillsMissingResults(t *testing.T) {
	hist := []messages.Message{
		{Role: messages.RoleUser, Content: "hi"},
		{Role: messages.RoleAssistant, Content: "two calls", ToolCalls: []messages.ToolCall{call("1", "Bash"), call("2", "Read")}},
		{Role: messages.RoleTool, ToolCallID: "2", Content: "file body"},
	}
	got := sanitizeToolPairs(hist)
	if len(got) != 4 {
		t.Fatalf("got %d messages, want 4 (assistant + result2 + synthetic result1)", len(got))
	}
	if got[2].ToolCallID != "2" || got[2].Content != "file body" {
		t.Errorf("message 2 = (%s, %q), want the real result for call 2", got[2].Role, got[2].Content)
	}
	if got[3].ToolCallID != "1" {
		t.Errorf("message 3 tool_call_id = %q, want synthetic result for call 1", got[3].ToolCallID)
	}
	if !strings.Contains(got[3].Content, "execution state is unknown") {
		t.Errorf("synthetic result content = %q, want unknown-state guidance", got[3].Content)
	}
}

func TestSanitizeToolPairsKeepsCompletePairs(t *testing.T) {
	hist := []messages.Message{
		{Role: messages.RoleUser, Content: "hi"},
		{Role: messages.RoleAssistant, Content: "calling", ToolCalls: []messages.ToolCall{call("1", "Bash")}},
		{Role: messages.RoleTool, ToolCallID: "1", Content: "out"},
		{Role: messages.RoleAssistant, Content: "done"},
	}
	pairSanitize(t, "complete", hist, hist)
}

func TestSanitizeToolPairsTrailingAssistantWithCalls(t *testing.T) {
	// /remove that chopped the results off the tail:
	hist := []messages.Message{
		{Role: messages.RoleUser, Content: "hi"},
		{Role: messages.RoleAssistant, Content: "calling", ToolCalls: []messages.ToolCall{call("1", "Bash")}},
	}
	got := sanitizeToolPairs(hist)
	if len(got) != 3 {
		t.Fatalf("got %d messages, want 3 (assistant + synthetic result)", len(got))
	}
	if got[2].ToolCallID != "1" {
		t.Errorf("message 2 tool_call_id = %q, want 1", got[2].ToolCallID)
	}
}
