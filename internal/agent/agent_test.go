package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ccdp/internal/config"
	"ccdp/internal/hooks"
	"ccdp/internal/llm"
	"ccdp/internal/messages"
	"ccdp/internal/permissions"
	"ccdp/internal/prompt"
	"ccdp/internal/protocol"
	"ccdp/internal/session"
	"ccdp/internal/session/archive"
	"ccdp/internal/session/replay"
	"ccdp/internal/tools"
)

// fakeLLM is a scripted OpenAI-compatible streaming server. Each turn it emits
// either a text-only response or a tool call, based on the script.
type fakeLLM struct {
	mu       sync.Mutex
	calls    int
	script   []string // per-request behavior: "text:..." or "tool:Bash|cmd:..."
	requests []map[string]any
}

func (f *fakeLLM) handler(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	idx := f.calls
	f.calls++
	f.mu.Unlock()

	var req map[string]any
	body := make([]byte, 0)
	buf := new(strings.Builder)
	// Read body
	tmp := make([]byte, 64*1024)
	for {
		n, err := r.Body.Read(tmp)
		buf.Write(tmp[:n])
		if err != nil {
			break
		}
	}
	body = []byte(buf.String())
	_ = json.Unmarshal(body, &req)

	f.mu.Lock()
	f.requests = append(f.requests, req)
	f.mu.Unlock()

	step := "text:ok"
	if idx < len(f.script) {
		step = f.script[idx]
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(200)

	fl, _ := w.(http.Flusher)

	if strings.HasPrefix(step, "text:") {
		text := strings.TrimPrefix(step, "text:")
		writeChunk(w, fl, `{"id":"1","object":"chat.completion.chunk","choices":[{"delta":{"role":"assistant","content":"`+jsonEscape(text)+`"},"finish_reason":null}]}`)
		writeChunk(w, fl, `{"id":"1","object":"chat.completion.chunk","choices":[{"delta":{},"finish_reason":"stop"}]}`)
		writeChunk(w, fl, "[DONE]")
		return
	}

	if strings.HasPrefix(step, "tool:") {
		// tool:Name|arg=value;arg2=value2|thought
		parts := strings.SplitN(step, "|", 3)
		toolName := strings.TrimPrefix(parts[0], "tool:")
		args := parts[1]
		thought := ""
		if len(parts) > 2 {
			thought = parts[2]
		}
		argsJSON := buildArgsJSON(args)
		writeChunk(w, fl, `{"id":"1","object":"chat.completion.chunk","choices":[{"delta":{"role":"assistant","content":"`+jsonEscape(thought)+`"},"finish_reason":null}]}`)
		writeChunk(w, fl, `{"id":"1","object":"chat.completion.chunk","choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"`+toolName+`","arguments":`+jsonString(argsJSON)+`}}]},"finish_reason":null}]}`)
		writeChunk(w, fl, `{"id":"1","object":"chat.completion.chunk","choices":[{"delta":{},"finish_reason":"tool_calls"}]}`)
		writeChunk(w, fl, "[DONE]")
		return
	}

	if strings.HasPrefix(step, "truncated:") {
		// A tool call cut off by the token limit: the call streams fine but
		// the reply ends with finish_reason "length" (pi's truncated-message
		// case — the arguments may be incomplete even when they parse).
		parts := strings.SplitN(step, "|", 2)
		toolName := strings.TrimPrefix(parts[0], "truncated:")
		args := ""
		if len(parts) > 1 {
			args = parts[1]
		}
		argsJSON := buildArgsJSON(args)
		writeChunk(w, fl, `{"id":"1","object":"chat.completion.chunk","choices":[{"delta":{"role":"assistant"},"finish_reason":null}]}`)
		writeChunk(w, fl, `{"id":"1","object":"chat.completion.chunk","choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"`+toolName+`","arguments":`+jsonString(argsJSON)+`}}]},"finish_reason":null}]}`)
		writeChunk(w, fl, `{"id":"1","object":"chat.completion.chunk","choices":[{"delta":{},"finish_reason":"length"}]}`)
		writeChunk(w, fl, "[DONE]")
		return
	}

	writeChunk(w, fl, `{"id":"1","object":"chat.completion.chunk","choices":[{"delta":{"role":"assistant","content":"ok"},"finish_reason":null}]}`)
	writeChunk(w, fl, `{"id":"1","object":"chat.completion.chunk","choices":[{"delta":{},"finish_reason":"stop"}]}`)
	writeChunk(w, fl, "[DONE]")
}

func writeChunk(w http.ResponseWriter, fl http.Flusher, data string) {
	fmt.Fprintf(w, "data: %s\n\n", data)
	if fl != nil {
		fl.Flush()
	}
}

// jsonString returns the JSON-quoted string form of s.
func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func jsonEscape(s string) string {
	b, _ := json.Marshal(s)
	return strings.Trim(string(b), `"`)
}

// buildArgsJSON converts "cmd=ls -la;path=x y" into a JSON object string.
func buildArgsJSON(s string) string {
	m := map[string]any{}
	if s != "" {
		for _, kv := range strings.Split(s, ";") {
			parts := strings.SplitN(kv, "=", 2)
			if len(parts) == 2 {
				m[parts[0]] = parts[1]
			}
		}
	}
	b, _ := json.Marshal(m)
	return string(b)
}

func newTestAgent(t *testing.T, f *fakeLLM) (*Agent, <-chan protocol.EventView) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(f.handler))
	t.Cleanup(srv.Close)

	cfg := config.Default()
	cfg.BaseURL = srv.URL
	cfg.Model = "fake-model"
	cfg.Workspace = t.TempDir()
	cfg.APIKey = "test"
	cfg.PermissionMode = string(permissions.ModeAuto)
	cfg.SessionDir = t.TempDir()
	cfg.SystemPrompt = "test system prompt"

	ag, err := testNew(t, &cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		ag.interrupt()
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			ag.mu.Lock()
			busy := ag.turn.busy
			ag.mu.Unlock()
			if !busy {
				break
			}
			time.Sleep(time.Millisecond)
		}
		ag.Close()
	})
	return ag, watchTestEvents(t, ag)
}

func submitTestCommand(t *testing.T, ag *Agent, cmd protocol.Command) protocol.Receipt {
	t.Helper()
	receipt, err := ag.Submit(context.Background(), cmd)
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	return receipt
}

func reloadSettingsForTest(t *testing.T, a *Agent) {
	t.Helper()
	cmd := protocol.Command{ID: protocol.CommandID(newSessionID()), SessionID: protocol.SessionID(a.SessionID()),
		Type: protocol.CommandReloadSettings, Reload: &protocol.ReloadCommand{}}
	receipt := submitTestCommand(t, a, cmd)
	if receipt.Status == protocol.ReceiptScheduled {
		receipt = waitFormalCommandReceipt(t, a, cmd.ID)
	}
	if receipt.Rejected() {
		t.Fatalf("settings command failed: %+v", receipt)
	}
}

func submitTestInput(t *testing.T, ag *Agent, text string) protocol.Receipt {
	t.Helper()
	return submitTestCommand(t, ag, protocol.NewSubmitInput(
		protocol.CommandID(nextRuntimeID("test-input")), protocol.SessionID(ag.SessionID()),
		protocol.InputID(nextRuntimeID("test-input-id")), text, protocol.InputSteer))
}

// drainEvents consumes events until a predicate matches or a timeout passes.
func drainUntil(t *testing.T, events <-chan protocol.EventView, timeout time.Duration, pred func(protocol.EventView) bool) []protocol.EventView {
	t.Helper()
	var seen []protocol.EventView
	deadline := time.After(timeout)
	for {
		select {
		case ev := <-events:
			seen = append(seen, ev)
			if pred(ev) {
				return seen
			}
		case <-deadline:
			t.Fatalf("timeout waiting for event; saw %d events", len(seen))
		}
	}
}

func TestTurnWithToolCall(t *testing.T) {
	f := &fakeLLM{script: []string{
		"tool:Bash|command=echo hello",
		"text:done",
	}}
	ag, events := newTestAgent(t, f)
	go ag.Run()

	submitTestInput(t, ag, "list the directory")

	// Expect a tool result carrying the bash output.
	saw := drainUntil(t, events, 10*time.Second, func(ev protocol.EventView) bool {
		return ev.Kind == protocol.EventToolResult && ev.Tool != nil && ev.Tool.Status == "success"
	})
	found := false
	for _, ev := range saw {
		if ev.Kind == protocol.EventToolResult && strings.Contains(ev.Tool.Output, "hello") {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected bash output 'hello' in tool result events, got %+v", saw)
	}

	// Turn should end; the final assistant streamed text must be "done".
	finished := drainUntil(t, events, 10*time.Second, func(ev protocol.EventView) bool {
		return ev.Kind == protocol.EventTurnDone
	})
	foundDone := false
	for _, ev := range finished {
		if ev.Kind == protocol.EventStream && strings.Contains(ev.Text, "done") {
			foundDone = true
		}
	}
	if !foundDone {
		t.Fatalf("expected final assistant text 'done', got %+v", finished)
	}
}

func TestPermissionDenied(t *testing.T) {
	f := &fakeLLM{script: []string{
		"tool:Bash|command=rm -rf /",
	}}
	ag, events := newTestAgent(t, f)
	// Force default mode so the dangerous command is denied.
	submitTestCommand(t, ag, protocol.Command{ID: protocol.CommandID(nextRuntimeID("set-mode")), SessionID: protocol.SessionID(ag.SessionID()),
		Type:             protocol.CommandSetPermissionPolicy,
		PermissionPolicy: &protocol.SetPermissionPolicy{Policy: protocol.PermissionPolicy{Mode: string(permissions.ModeManual)}}})
	go ag.Run()

	submitTestInput(t, ag, "delete root")

	saw := drainUntil(t, events, 10*time.Second, func(ev protocol.EventView) bool {
		return ev.Kind == protocol.EventToolResult && ev.Tool != nil && ev.Tool.Status == "denied"
	})
	if len(saw) == 0 {
		t.Fatalf("expected denied tool event for dangerous command")
	}

	// The history should contain a permission-denied tool result.
	ag.mu.Lock()
	last := ag.conversation.durable.History[len(ag.conversation.durable.History)-1]
	ag.mu.Unlock()
	if last.Role != "tool" || !strings.Contains(last.Content, "permission denied") {
		t.Fatalf("expected permission denied tool result, got %+v", last)
	}
}

func TestApprovalGate(t *testing.T) {
	f := &fakeLLM{script: []string{
		"tool:Bash|command=npm install",
		"text:installed",
	}}
	ag, events := newTestAgent(t, f)
	submitTestCommand(t, ag, protocol.Command{ID: protocol.CommandID(nextRuntimeID("set-mode")), SessionID: protocol.SessionID(ag.SessionID()),
		Type:             protocol.CommandSetPermissionPolicy,
		PermissionPolicy: &protocol.SetPermissionPolicy{Policy: protocol.PermissionPolicy{Mode: string(permissions.ModeManual)}}})
	go ag.Run()

	submitTestInput(t, ag, "install sessionServices")

	// Approval should be requested (npm install is not in the safe allowlist).
	req := drainUntil(t, events, 10*time.Second, func(ev protocol.EventView) bool {
		return ev.Kind == protocol.EventApprovalRequest
	})
	ap := req[len(req)-1].Approval
	if ap == nil {
		t.Fatalf("expected approval request")
	}

	// Approve it (not remembered).
	submitTestCommand(t, ag, protocol.Command{ID: protocol.CommandID(nextRuntimeID("approve")), SessionID: protocol.SessionID(ag.SessionID()),
		Type:     protocol.CommandApproveTool,
		Approval: &protocol.ApproveTool{ApprovalID: ap.ID, Approve: true, Remember: false}})

	// Tool should then run successfully.
	saw := drainUntil(t, events, 10*time.Second, func(ev protocol.EventView) bool {
		return ev.Kind == protocol.EventToolResult && ev.Tool != nil && ev.Tool.Status == "success"
	})
	if len(saw) == 0 {
		t.Fatalf("expected tool to run after approval")
	}
}

func TestApprovalDeniedRemembered(t *testing.T) {
	f := &fakeLLM{script: []string{
		"tool:Bash|command=npm install",
		"text:done",
	}}
	ag, events := newTestAgent(t, f)
	submitTestCommand(t, ag, protocol.Command{ID: protocol.CommandID(nextRuntimeID("set-mode")), SessionID: protocol.SessionID(ag.SessionID()),
		Type:             protocol.CommandSetPermissionPolicy,
		PermissionPolicy: &protocol.SetPermissionPolicy{Policy: protocol.PermissionPolicy{Mode: string(permissions.ModeManual)}}})
	go ag.Run()

	submitTestInput(t, ag, "install sessionServices")

	req := drainUntil(t, events, 10*time.Second, func(ev protocol.EventView) bool {
		return ev.Kind == protocol.EventApprovalRequest
	})
	ap := req[len(req)-1].Approval

	// Deny and remember ("never allow this command").
	submitTestCommand(t, ag, protocol.Command{ID: protocol.CommandID(nextRuntimeID("deny")), SessionID: protocol.SessionID(ag.SessionID()),
		Type:     protocol.CommandApproveTool,
		Approval: &protocol.ApproveTool{ApprovalID: ap.ID, Approve: false, Remember: true}})

	saw := drainUntil(t, events, 10*time.Second, func(ev protocol.EventView) bool {
		return ev.Kind == protocol.EventToolResult && ev.Tool != nil && ev.Tool.Status == "denied"
	})
	if len(saw) == 0 {
		t.Fatalf("expected denied tool event")
	}

	// Let the first turn finish completely (it consumes script index 1).
	drainUntil(t, events, 10*time.Second, func(ev protocol.EventView) bool {
		return ev.Kind == protocol.EventTurnDone
	})

	// Second identical request must be auto-denied without asking.
	f.mu.Lock()
	f.calls = 0
	f.script = []string{"tool:Bash|command=npm install", "text:done"}
	f.mu.Unlock()

	submitTestInput(t, ag, "install sessionServices again")
	// No approval event should arrive; the tool is denied immediately.
	deadline := time.After(3 * time.Second)
	gotApproval := false
	gotDenied := false
	for !gotDenied {
		select {
		case ev := <-events:
			if ev.Kind == protocol.EventApprovalRequest {
				gotApproval = true
			}
			if ev.Kind == protocol.EventToolResult && ev.Tool != nil && ev.Tool.Status == "denied" {
				gotDenied = true
			}
		case <-deadline:
			t.Fatalf("timeout; approval=%v denied=%v", gotApproval, gotDenied)
		}
	}
	if gotApproval {
		t.Fatalf("expected auto-denial without approval prompt, but approval was requested")
	}
}

// newAgentForTest builds an agent with a temp session dir for unit tests that
// do not need the LLM.
func newAgentForTest(t *testing.T) *Agent {
	t.Helper()
	dir := t.TempDir()
	cfg := config.Default()
	cfg.Workspace = dir
	cfg.SessionDir = filepath.Join(dir, "sessions")

	ag, err := testNew(t, &cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return ag
}

func TestImageContentParts(t *testing.T) {
	ag := newAgentForTest(t)
	defer ag.Close()

	// Write a tiny PNG (1x1 transparent) into the workspace.
	png := []byte{
		0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x00, 0x00, 0x0d,
		0x49, 0x48, 0x44, 0x52, 0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
		0x08, 0x06, 0x00, 0x00, 0x00, 0x1f, 0x15, 0xc4, 0x89, 0x00, 0x00, 0x00,
		0x0a, 0x49, 0x44, 0x41, 0x54, 0x78, 0x9c, 0x63, 0x00, 0x01, 0x00, 0x00,
		0x05, 0x00, 0x01, 0x0d, 0x0a, 0x2d, 0xb4, 0x00, 0x00, 0x00, 0x00, 0x49,
		0x45, 0x4e, 0x44, 0xae, 0x42, 0x60, 0x82,
	}
	if err := os.WriteFile(filepath.Join(ag.services.cfg.Workspace, "pic.png"), png, 0o644); err != nil {
		t.Fatal(err)
	}

	text := "Look at ![diagram](pic.png) and explain."
	attachments, err := ag.freezeImageAttachments(text)
	if err != nil || len(attachments) != 1 {
		t.Fatalf("freeze image: attachments=%d err=%v", len(attachments), err)
	}
	parts, _, hasImage, err := prompt.ImageLoader(ag.frozenImageBytes).Parts(messages.Message{
		Role:             messages.RoleUser,
		Content:          text,
		ImagesFrozen:     true,
		ImageAttachments: attachments,
	}, prompt.MaxAttachmentBytes)
	if err != nil || !hasImage {
		t.Fatalf("expand image: hasImage=%v err=%v", hasImage, err)
	}
	if len(parts) != 3 {
		t.Fatalf("expected 3 parts (text + image + text), got %d: %+v", len(parts), parts)
	}
	if parts[0].Type != "text" || parts[0].Text != "Look at " {
		t.Errorf("bad first text part: %+v", parts[0])
	}
	if parts[1].Type != "image_url" || parts[1].ImageURL == nil {
		t.Fatalf("expected image part: %+v", parts[1])
	}
	if len(parts[1].ImageURL.URL) < 30 || parts[1].ImageURL.URL[:22] != "data:image/png;base64," {
		t.Errorf("bad data URL: %.30s…", parts[1].ImageURL.URL)
	}
	if parts[2].Type != "text" || parts[2].Text != " and explain." {
		t.Errorf("bad trailing text part: %+v", parts[2])
	}

	// Missing file fails during freeze.
	if _, err := ag.freezeImageAttachments("![x](missing.png) text"); err == nil {
		t.Errorf("expected missing image error")
	}
	// Plain text has no image attachments.
	if attachments, err := ag.freezeImageAttachments("plain text"); len(attachments) != 0 || err != nil {
		t.Errorf("expected no attachments for plain text, got attachments=%+v err=%v", attachments, err)
	}
}

func TestTraceWritten(t *testing.T) {
	ag := newAgentForTest(t)
	ag.emit(protocol.EventView{Kind: protocol.EventUserMessage, Text: "hello trace"})
	ag.Close()

	data, err := os.ReadFile(ag.TracePath())
	if err != nil {
		t.Fatalf("trace file missing: %v", err)
	}
	if !strings.Contains(string(data), "hello trace") {
		t.Errorf("trace does not contain event: %s", data)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var event protocol.EventView
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			t.Fatal(err)
		}
		if event.Text == "hello trace" && (event.Kind != protocol.EventUserMessage || event.SessionID != protocol.SessionID(ag.SessionID())) {
			t.Fatalf("diagnostics lost the Watch event identity: %+v", event)
		}
	}
}

func TestExternalCommandReadOnlyChecksCompleteArgv(t *testing.T) {
	cases := []struct {
		argv []string
		want bool
	}{
		{[]string{"git", "status", "--short"}, true},
		{[]string{"git", "branch", "--show-current"}, true},
		{[]string{"git", "branch", "-D", "main"}, false},
		{[]string{"git", "branch", "--move", "old", "new"}, false},
		{[]string{"git", "diff", "--output=/tmp/result"}, false},
		{[]string{"git", "remote", "get-url", "origin"}, true},
		{[]string{"gh", "pr", "view", "--web"}, false},
		{[]string{"gh", "pr", "view", "--json", "url"}, false},
		{[]string{"gh", "pr", "merge", "123"}, false},
	}
	for _, tc := range cases {
		if got := externalCommandReadOnly(tc.argv); got != tc.want {
			t.Errorf("externalCommandReadOnly(%q) = %v, want %v", tc.argv, got, tc.want)
		}
	}
}

func TestTypedGitAuthorizationPreservesDenials(t *testing.T) {
	a := &Agent{services: sessionServices{perms: permissions.NewManager(permissions.ModeManual, permissions.Policy{})}}
	argv := []string{"git", "status", "--short"}
	if err := a.authorizeGitQuery(context.Background(), "query", argv); err != nil {
		t.Fatal(err)
	}
	a.services.perms.SetPolicy(permissions.Policy{AlwaysDeny: []string{"Bash:git status*"}})
	if err := a.authorizeGitQuery(context.Background(), "query", argv); err == nil {
		t.Fatal("typed query bypassed deny")
	}
	a.services.perms.SetPolicy(permissions.Policy{})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := a.authorizeGitQuery(ctx, "query", argv); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled query: %v", err)
	}
}

func TestTypedMutatingGitCannotQuoteAwayHardDenials(t *testing.T) {
	a := &Agent{services: sessionServices{perms: permissions.NewManager(permissions.ModeAuto, permissions.Policy{})}}
	force := formatExternalCommand([]string{"git", "push", "-f", "origin"})
	if err := a.precheckCommand("Bash", map[string]any{"command": force}, permissions.KindShell); err == nil {
		t.Fatal("quoted force push bypassed hard deny")
	}
	a.services.perms.SetPolicy(permissions.Policy{AlwaysDeny: []string{"Bash:git push*"}})
	push := formatExternalCommand([]string{"git", "push", "origin"})
	if err := a.authorizeCommand(context.Background(), "push", "Bash", map[string]any{"command": push}, permissions.KindShell); err == nil {
		t.Fatal("quoted push bypassed configured deny")
	}
}

func clarificationQuestions() []protocol.Question {
	return []protocol.Question{{Question: "Which database?", Header: "Database", Options: []protocol.QuestionOption{{Label: "SQLite", Description: "Local"}, {Label: "Postgres", Description: "Server"}}}}
}

func TestQuestionRoundTripAndReasoningWire(t *testing.T) {
	var calls atomic.Int32
	requests := make(chan llm.CompletionRequest, 4)
	args, _ := json.Marshal(map[string]any{"questions": clarificationQuestions()})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req llm.CompletionRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		requests <- req
		w.Header().Set("Content-Type", "text/event-stream")
		if calls.Add(1) == 1 {
			chunk, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"reasoning_content": "Need database clarification", "tool_calls": []any{map[string]any{"index": 0, "id": "ask-1", "type": "function", "function": map[string]any{"name": "AskUserQuestion", "arguments": string(args)}}}}, "finish_reason": "tool_calls"}}})
			writeSSE(w, string(chunk))
		} else {
			writeSSE(w, `{"choices":[{"delta":{"content":"done"},"finish_reason":"stop"}]}`)
		}
		writeSSE(w, "[DONE]")
	}))
	defer server.Close()
	cfg := config.Default()
	cfg.Workspace, cfg.SessionDir = t.TempDir(), t.TempDir()
	cfg.BaseURL, cfg.Model = server.URL, "deepseek-test"
	cfg.ReasoningEffort, cfg.Verbosity = "high", "low"
	ag, err := testNew(t, &cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer ag.Close()
	events := watchTestEvents(t, ag)
	go ag.Run()
	submitTestInput(t, ag, "Build a database app")
	seen := drainUntil(t, events, 5*time.Second, func(ev protocol.EventView) bool { return ev.Kind == protocol.EventQuestionRequest })
	request := seen[len(seen)-1].Question
	if request == nil {
		t.Fatal("missing question")
	}
	view, _ := ag.Snapshot(context.Background())
	if view.Question == nil || view.Approval != nil {
		t.Fatal("question must have its own snapshot slot")
	}
	view.Question.Questions[0].Options[0].Label = "corrupted"
	submitAnswer := func(id string, answer protocol.AnswerQuestion) protocol.Receipt {
		return submitTestCommand(t, ag, protocol.Command{ID: protocol.CommandID(id), SessionID: protocol.SessionID(ag.SessionID()), Type: protocol.CommandAnswerQuestion, Answer: &answer})
	}
	if !submitAnswer("stale", protocol.AnswerQuestion{RequestID: "stale", Cancelled: true}).Rejected() {
		t.Fatal("stale answer accepted")
	}
	invalid := protocol.AnswerQuestion{RequestID: request.ID, Answers: []protocol.QuestionAnswer{{Selected: []string{"invalid"}}}}
	if !submitAnswer("invalid", invalid).Rejected() {
		t.Fatal("invalid answer accepted")
	}
	// Change both settings while AskUserQuestion is still executing.
	if receipt := submitTestCommand(t, ag, protocol.NewSetModel("switch-model", view.SessionID, "deepseek-followup")); !receipt.Applied() {
		t.Fatal(receipt.Error)
	}
	effort := "medium"
	if receipt := submitTestCommand(t, ag, protocol.Command{ID: "switch-effort", SessionID: view.SessionID, Type: protocol.CommandSetGeneration, Generation: &protocol.SetGeneration{ReasoningEffort: &effort}}); !receipt.Applied() {
		t.Fatal(receipt.Error)
	}
	answer := protocol.AnswerQuestion{RequestID: request.ID, Answers: []protocol.QuestionAnswer{{Selected: []string{"SQLite"}, Text: "离线使用"}}}
	if receipt := submitAnswer("answer", answer); receipt.Rejected() {
		t.Fatal(receipt.Error)
	}
	if !submitAnswer("duplicate", answer).Rejected() {
		t.Fatal("duplicate answer accepted")
	}
	drainUntil(t, events, 5*time.Second, func(ev protocol.EventView) bool { return ev.Kind == protocol.EventTurnDone })
	first, second := <-requests, <-requests
	if first.Model != "deepseek-test" || first.ReasoningEffort != "high" || first.Verbosity != "low" || first.Thinking == nil || first.Thinking.Type != "enabled" {
		t.Fatalf("missing generation controls: %+v", first)
	}
	if second.Model != "deepseek-followup" || second.ReasoningEffort != effort {
		t.Fatalf("request after tool completion used model %q and effort %q", second.Model, second.ReasoningEffort)
	}
	var foundReasoning, foundAnswer bool
	for _, msg := range second.Messages {
		if msg.Role == "assistant" && msg.ReasoningContent == "Need database clarification" {
			foundReasoning = true
		}
		if msg.Role == "tool" {
			text, _ := msg.Content.(string)
			foundAnswer = strings.Contains(text, "SQLite") && strings.Contains(text, "离线使用")
		}
	}
	if !foundReasoning || !foundAnswer {
		t.Fatalf("second request lost reasoning/answer: %+v", second.Messages)
	}
	// The durable message round trip also preserves provider reasoning.
	for _, msg := range ag.conversation.durable.History {
		if msg.ReasoningContent == "" {
			continue
		}
		typed, err := messageToSession(msg)
		if err != nil {
			t.Fatal(err)
		}
		restored, err := session.DecodeMessage(typed)
		if err != nil || restored.ReasoningContent != msg.ReasoningContent {
			t.Fatalf("reasoning replay: %+v %v", restored, err)
		}
	}
}

func TestQuestionCapabilityAndCancellation(t *testing.T) {
	ag := newAgentForTest(t)
	defer ag.Close()
	tool := &askUserQuestionTool{ag: ag}
	if toolKind(tool) != permissions.KindState || readOnlyImplementation(tool) {
		t.Fatal("question must be a serial control operation")
	}
	if decision, _ := ag.services.perms.Check(tool.Name(), nil, toolKind(tool)); decision != permissions.DecisionAllow {
		t.Fatal("permission policy denied clarification")
	}
	raw, _ := json.Marshal(map[string]any{"questions": clarificationQuestions()})
	var args map[string]any
	_ = json.Unmarshal(raw, &args)
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() { _, err := executeToolText(tool, &tools.Context{Context: ctx, Args: args}); result <- err }()
	deadline := time.After(time.Second)
	for {
		snapshot, _ := ag.Snapshot(context.Background())
		if snapshot.Question != nil {
			break
		}
		select {
		case <-deadline:
			t.Fatal("question was not published")
		default:
			time.Sleep(time.Millisecond)
		}
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancel result: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("cancelled question blocked")
	}
	snapshot, _ := ag.Snapshot(context.Background())
	if snapshot.Question != nil {
		t.Fatal("cancelled question still pending")
	}
}

func TestGenerationSettingsPersistResetAndFreeze(t *testing.T) {
	ag := newAgentForTest(t)
	defer ag.Close()
	go ag.Run()
	effort, verbosity := "max", "low"
	update := func() protocol.Receipt {
		return submitTestCommand(t, ag, protocol.Command{ID: protocol.CommandID(nextRuntimeID("generation")), SessionID: protocol.SessionID(ag.SessionID()), Type: protocol.CommandSetGeneration, Generation: &protocol.SetGeneration{ReasoningEffort: &effort, Verbosity: &verbosity}})
	}
	if receipt := update(); receipt.Rejected() {
		t.Fatal(receipt.Error)
	}
	snapshot, _ := ag.Snapshot(context.Background())
	if snapshot.Settings.ReasoningEffort != "max" || snapshot.Settings.Verbosity != "low" {
		t.Fatal("settings not published")
	}
	frozen := cloneConfig(ag.services.cfg)
	req, buildErr := prompt.Build(frozen, "openai-test", "test", nil, nil, ag.frozenImageBytes)
	if buildErr != nil {
		t.Fatal(buildErr)
	}
	if req.ReasoningEffort != "max" || req.Verbosity != "low" {
		t.Fatal("request lost settings")
	}
	effort, verbosity = "", ""
	if receipt := update(); receipt.Rejected() {
		t.Fatal(receipt.Error)
	}
	ag.mu.Lock()
	settings := ag.sessionSettingsLocked()
	ag.mu.Unlock()
	restored := frozen
	applySessionSettingsToConfig(&restored, settings)
	if restored.ReasoningEffort != "" || restored.Verbosity != "" {
		t.Fatal("explicit default not restored")
	}
	if req.ReasoningEffort != "max" {
		t.Fatal("prepared request mutated")
	}
	req, buildErr = prompt.Build(restored, "openai-test", "test", nil, nil, ag.frozenImageBytes)
	if buildErr != nil {
		t.Fatal(buildErr)
	}
	body, _ := json.Marshal(req)
	if req.ReasoningEffort != config.DefaultReasoningEffort {
		t.Fatalf("reset effort = %q, want built-in default %q", req.ReasoningEffort, config.DefaultReasoningEffort)
	}
	if strings.Contains(string(body), "verbosity") {
		t.Fatalf("verbosity must stay omitted when unset: %s", body)
	}
	restored.ReasoningEffort = "none"
	req, buildErr = prompt.Build(restored, "deepseek-test", "test", []messages.Message{{Role: messages.RoleAssistant, Content: "ok", ReasoningContent: "reason"}}, nil, ag.frozenImageBytes)
	if buildErr != nil {
		t.Fatal(buildErr)
	}
	if req.Thinking == nil || req.Thinking.Type != "disabled" || req.ReasoningEffort != "" {
		t.Fatal("DeepSeek none must disable thinking")
	}
}

// newRuntimeAgent builds an agent for runtime-loop tests with its event
// channel drained in the background.
func newRuntimeAgent(t *testing.T) *Agent {
	t.Helper()
	dir := t.TempDir()
	cfg := config.Default()
	cfg.Workspace = dir
	cfg.SessionDir = dir + "/sessions"
	ag, err := testNew(t, &cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	// Cleanups run LIFO: Close() first, then close the event channel so no
	// late emit can panic on a closed channel.
	t.Cleanup(ag.Close)
	watchTestEvents(t, ag)
	return ag
}

func TestEstimateTokensUsesRealBaseline(t *testing.T) {
	ag := newRuntimeAgent(t)

	// No provider usage yet: pure estimation.
	full := ag.estimateTokens()

	// Simulate a provider-reported prompt of 10000 tokens anchored at the
	// current history length; a later huge message must push the estimate
	// beyond the anchor.
	ag.mu.Lock()
	ag.conversation.durable.History = append(ag.conversation.durable.History, messages.Message{Role: messages.RoleUser, Content: "q"})
	anchored := len(ag.conversation.durable.History)
	ag.turn.tokenBaseline.promptTokens = 10000
	ag.turn.tokenBaseline.historyLen = anchored
	ag.mu.Unlock()

	if got := ag.estimateTokens(); got < 10000 {
		t.Fatalf("baseline anchor lost: got %d", got)
	}
	ag.mu.Lock()
	ag.conversation.durable.History = append(ag.conversation.durable.History, messages.Message{Role: messages.RoleUser, Content: strings.Repeat("x", 8000)})
	ag.mu.Unlock()
	if got, want := ag.estimateTokens(), 10000+llm.EstimateTokens(strings.Repeat("x", 8000))+4; got < want-50 || got > want+50 {
		t.Errorf("estimate = %d, want ≈ %d (anchor + incremental)", got, want)
	}

	// A history rewrite (compaction) invalidates the anchor.
	ag.mu.Lock()
	ag.turn.tokenBaseline.promptTokens = 0
	ag.turn.tokenBaseline.historyLen = 0
	ag.mu.Unlock()
	if got := ag.estimateTokens(); got >= 10000 {
		t.Errorf("invalidated baseline should fall back to estimation, got %d", got)
	}
	_ = full
}

func TestInterruptNoteInjectedOnce(t *testing.T) {
	ag := newRuntimeAgent(t)
	ag.mu.Lock()
	ag.turn.interruptNote = true
	ag.mu.Unlock()
	first := ag.beginStep()
	ag.releaseStepContext(first)
	count := func(history []messages.Message) int {
		n := 0
		for _, m := range history {
			if m.InternalSource == "runtime_interrupt" {
				n++
			}
		}
		return n
	}
	if count(first.history) != 1 {
		t.Fatal("interrupted-turn guidance missing")
	}
	second := ag.beginStep()
	ag.releaseStepContext(second)
	if count(second.history) != 1 {
		t.Fatal("interrupted-turn guidance appended twice")
	}
}

func TestDispatchToolsInterruptedFillsEveryResult(t *testing.T) {
	ag := newRuntimeAgent(t)

	calls := []messages.ToolCall{
		{ID: "c1", Name: "Read", Arguments: map[string]any{}},
		{ID: "c2", Name: "Read", Arguments: map[string]any{}},
		{ID: "c3", Name: "Read", Arguments: map[string]any{}},
	}
	// Simulate an interrupt before dispatch.
	ag.mu.Lock()
	ag.turn.interruptFlag = true
	ag.mu.Unlock()

	step := testToolStep(t, ag)
	results, err := ag.dispatchToolsForContext(calls, toolJournalContextForStep(step))
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != len(calls) {
		t.Fatalf("expected %d results, got %d", len(calls), len(results))
	}
	// Every result must be filled: an empty output would leave the assistant
	// message with tool_calls that have no matching tool result, which
	// providers reject with 400 on the next request.
	for i, r := range results {
		if r.Output == "" {
			t.Errorf("call %d (%s): empty result would break the protocol", i, calls[i].ID)
		}
		if !r.IsError {
			t.Errorf("call %d: interrupted dispatch should be an error result", i)
		}
	}
}

func TestRequestApprovalConcurrentSerialized(t *testing.T) {
	ag := newRuntimeAgent(t)

	// A live turn context so requestApproval's select works.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ag.mu.Lock()
	ag.turn.turnCtx = ctx
	ag.turn.turnCancel = cancel
	ag.mu.Unlock()

	sub, err := ag.Watch(ctx, protocol.Cursor{})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	answer := func(approval *protocol.ApprovalView) {
		submitTestCommand(t, ag, protocol.Command{ID: protocol.CommandID(nextRuntimeID("approve")), SessionID: protocol.SessionID(ag.SessionID()),
			Type:     protocol.CommandApproveTool,
			Approval: &protocol.ApproveTool{ApprovalID: approval.ID, Approve: true}})
	}

	type verdict struct {
		approved bool
	}
	worker := func(tc messages.ToolCall, ch chan verdict) {
		ok, _ := ag.requestApproval(tc, "test")
		ch <- verdict{approved: ok}
	}

	// Two DIFFERENT invocations: each gets its own modal, one after another
	// (the owner decision slot must never overlap modals).
	ch1 := make(chan verdict, 1)
	ch2 := make(chan verdict, 1)
	go worker(messages.ToolCall{ID: "t1", Name: "Bash", Arguments: map[string]any{"command": "make build"}}, ch1)
	go worker(messages.ToolCall{ID: "t2", Name: "Bash", Arguments: map[string]any{"command": "make test"}}, ch2)

	seen := map[string]bool{}
	deadline := time.After(5 * time.Second)
	for len(seen) < 2 {
		select {
		case update, ok := <-sub.Updates():
			if !ok {
				t.Fatal("subscription closed before both approvals surfaced")
			}
			// The desktop composer renders the pending approval from session state.
			if update.State != nil && update.State.Approval != nil {
				approval := update.State.Approval
				if !seen[approval.ID] {
					seen[approval.ID] = true
					answer(approval)
				}
			}
		case <-deadline:
			t.Fatalf("timed out waiting for both approval modals; seen=%v", seen)
		}
	}
	if !seen["t1"] || !seen["t2"] {
		t.Errorf("both approval requests must surface, got %v", seen)
	}
	select {
	case v := <-ch1:
		if !v.approved {
			t.Error("worker 1 denied, expected approval")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("worker 1 never finished")
	}
	select {
	case v := <-ch2:
		if !v.approved {
			t.Error("worker 2 denied, expected approval")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("worker 2 never finished")
	}
}

func TestRequestApprovalCacheReplaysDecision(t *testing.T) {
	ag := newRuntimeAgent(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ag.mu.Lock()
	ag.turn.turnCtx = ctx
	ag.turn.turnCancel = cancel
	ag.mu.Unlock()

	// Two identical parallel invocations: only ONE modal may appear; the
	// second worker replays the cached decision (Codex's approval cache).
	type verdict struct {
		approved bool
	}
	tc := messages.ToolCall{ID: "t1", Name: "Bash", Arguments: map[string]any{"command": "make build"}}
	ch1 := make(chan verdict, 1)
	ch2 := make(chan verdict, 1)
	go func() { ok, _ := ag.requestApproval(tc, "test"); ch1 <- verdict{ok} }()
	go func() { ok, _ := ag.requestApproval(tc, "test"); ch2 <- verdict{ok} }()

	modals := 0
	deadline := time.After(5 * time.Second)
	for modals < 1 {
		select {
		case ev, ok := <-watchTestEvents(t, ag):
			if !ok {
				t.Fatal("event channel closed before the approval surfaced")
			}
			if ev.Kind == protocol.EventApprovalRequest && ev.Approval != nil {
				modals++
				submitTestCommand(t, ag, protocol.Command{ID: protocol.CommandID(nextRuntimeID("approve")), SessionID: protocol.SessionID(ag.SessionID()),
					Type:     protocol.CommandApproveTool,
					Approval: &protocol.ApproveTool{ApprovalID: ev.Approval.ID, Approve: true}})
			}
		case <-deadline:
			t.Fatal("timed out waiting for the approval modal")
		}
	}
	// Drain remaining events briefly; no second modal may arrive.
drained:
	for {
		select {
		case ev, ok := <-watchTestEvents(t, ag):
			if !ok {
				break drained
			}
			if ev.Kind == protocol.EventApprovalRequest && ev.Approval != nil {
				t.Fatalf("second approval modal surfaced for an identical call: %s", ev.Approval.ID)
			}
		case <-time.After(300 * time.Millisecond):
			break drained
		}
	}
	for _, ch := range []chan verdict{ch1, ch2} {
		select {
		case v := <-ch:
			if !v.approved {
				t.Error("worker denied, expected the cached approval")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("worker never finished")
		}
	}
}

// TestTruncatedToolCallsVoided pins pi's failToolCallsFromTruncatedMessage
// behavior: tool calls carried by a length-truncated reply are never executed;
// they get error results so the model can re-issue them.
func TestTruncatedToolCallsVoided(t *testing.T) {
	f := &fakeLLM{script: []string{
		"truncated:Bash|command=echo should-not-run",
		"text:done",
	}}
	ag, events := newTestAgent(t, f)
	go ag.Run()

	submitTestInput(t, ag, "run it")

	saw := drainUntil(t, events, 10*time.Second, func(ev protocol.EventView) bool {
		return ev.Kind == protocol.EventToolResult && ev.Tool != nil && ev.Tool.Status == "denied"
	})
	found := false
	for _, ev := range saw {
		if ev.Tool != nil && ev.Tool.Name == "Bash" && strings.Contains(ev.Tool.Output, "truncated") {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected a voided (truncated) tool event, got %+v", saw)
	}

	// The tool result in history must be an error telling the model to
	// re-issue, and the command must not have executed.
	ag.mu.Lock()
	var toolMsg string
	for i := len(ag.conversation.durable.History) - 1; i >= 0; i-- {
		if ag.conversation.durable.History[i].Role == messages.RoleTool {
			toolMsg = ag.conversation.durable.History[i].Content
			break
		}
	}
	ag.mu.Unlock()
	if !strings.Contains(toolMsg, "not executed") || !strings.Contains(toolMsg, "Re-issue") {
		t.Fatalf("expected re-issue error tool result, got %q", toolMsg)
	}
	if strings.Contains(toolMsg, "should-not-run") {
		t.Fatal("truncated tool call was executed; it must be voided")
	}
}

// TestSteerQueuedMessageInjected pins the steering semantics: a message sent
// while the agent is busy is injected into the RUNNING turn at the next
// tool-result boundary, not deferred to a follow-up turn. A running foreground
// Bash call promotes to background so the steer is answered immediately, and
// the turn settles after the promoted command finishes.
func TestSteerQueuedMessageInjected(t *testing.T) {
	f := &fakeLLM{script: []string{
		"tool:Bash|command=sleep 0.4",
		"text:acknowledged",
		"text:done",
	}}
	ag, events := newTestAgent(t, f)
	go ag.Run()

	submitTestInput(t, ag, "first message")
	time.Sleep(100 * time.Millisecond) // the turn is now inside the Bash call
	submitTestInput(t, ag, "steered message")

	drainUntil(t, events, 10*time.Second, func(ev protocol.EventView) bool {
		return ev.Kind == protocol.EventTurnDone
	})

	ag.mu.Lock()
	defer ag.mu.Unlock()
	// User steering must retain order across append-only runtime context.
	var history []messages.Message
	for _, m := range ag.conversation.durable.History {
		if m.InternalSource == "" {
			history = append(history, m)
		}
	}
	n := len(history)
	if n != 6 {
		t.Fatalf("steered conversation should have 6 messages, got %d", n)
	}
	if history[3].Role != messages.RoleUser || history[3].Content != "steered message" {
		t.Fatalf("steered message must precede the immediate reply, got %q (%s)", history[3].Content, history[3].Role)
	}
	if history[4].Role != messages.RoleAssistant || !strings.Contains(history[4].Content, "acknowledged") {
		t.Fatalf("expected immediate steer reply 'acknowledged', got %q (%s)", history[4].Content, history[4].Role)
	}
	if history[5].Role != messages.RoleAssistant || !strings.Contains(history[5].Content, "done") {
		t.Fatalf("expected final assistant 'done' after background completion, got %q (%s)", history[5].Content, history[5].Role)
	}
}

// TestForkBranchesSession pins the session-branch behavior: Fork creates and
// persists a child carrying history[:keep] plus a branch note, while leaving
// the live source Agent and its session-scoped resources untouched.
func TestForkBranchesSession(t *testing.T) {
	f := &fakeLLM{script: []string{
		"tool:Bash|command=echo one",
		"text:final answer for the first turn",
		"text:a branch summary of the abandoned direction",
	}}
	ag, events := newTestAgent(t, f)
	go ag.Run()

	submitTestInput(t, ag, "try direction A")
	drainUntil(t, events, 10*time.Second, func(ev protocol.EventView) bool {
		return ev.Kind == protocol.EventTurnDone
	})

	oldID := ag.SessionID()
	// turnFinished (which persists the session) runs after the TurnDone event
	// is emitted; poll briefly for the source snapshot to land on disk.
	var oldSnap *archive.Snapshot
	var err error
	for i := 0; i < 40; i++ {
		if oldSnap, err = archive.Load(ag.SessionDir(), oldID); err == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("source session not saved: %v", err)
	}
	oldCount := len(oldSnap.History)

	oldPersistence := ag.persistenceHandle()
	oldResources := ag.services.resources
	oldHistory := ag.History()
	newID, err := ag.Fork(1) // keep [user1], drop the tool round
	if err != nil {
		t.Fatalf("fork: %v", err)
	}
	if newID == oldID {
		t.Fatal("fork reused the source session id")
	}
	if ag.SessionID() != oldID {
		t.Fatalf("fork changed source session id to %q", ag.SessionID())
	}
	if parent, point := ag.Lineage(); parent != "" || point != 0 {
		t.Fatalf("source lineage changed to (%q, %d)", parent, point)
	}
	if ag.persistenceHandle() != oldPersistence || ag.services.resources != oldResources {
		t.Fatal("fork replaced source persistence or resources")
	}
	if got := ag.History(); len(got) != len(oldHistory) {
		t.Fatalf("source history changed from %d to %d messages", len(oldHistory), len(got))
	}

	snap, err := archive.Load(ag.SessionDir(), newID)
	if err != nil {
		t.Fatalf("branched session not saved: %v", err)
	}
	if snap.ParentID != oldID || snap.BranchPoint != 1 {
		t.Fatalf("snapshot lineage = (%q, %d)", snap.ParentID, snap.BranchPoint)
	}
	if len(snap.History) != 2 { // branch-note + user1
		t.Fatalf("branched history should be note+user (2), got %d: %v", len(snap.History), snap.History)
	}
	if snap.History[0].Role != messages.RoleSystem || !strings.Contains(snap.History[0].Content, "branched from session "+oldID) {
		t.Fatalf("expected branch note first, got %q", snap.History[0].Content)
	}
	if !strings.Contains(snap.History[0].Content, "branch summary") {
		t.Fatalf("expected the abandoned-direction summary in the note, got %q", snap.History[0].Content)
	}
	// The child writer is closed before Fork returns and can be opened by the
	// later explicit OpenSession/Resume path.
	childWriter, err := session.OpenJSONLStore(ag.SessionDir(), newID)
	if err != nil {
		t.Fatalf("child writer remains locked: %v", err)
	}
	if err := childWriter.Close(); err != nil {
		t.Fatal(err)
	}
	// The source session file keeps its full history.
	after, err := archive.Load(ag.SessionDir(), oldID)
	if err != nil {
		t.Fatalf("source session missing after fork: %v", err)
	}
	if len(after.History) != oldCount {
		t.Fatalf("source session mutated by fork: %d → %d", oldCount, len(after.History))
	}
}

// TestPendingInboxPersisted pins the persistent inbox: queued user messages
// ride in the session snapshot and are restored on resume.
func TestPendingInboxPersisted(t *testing.T) {
	ag := newRuntimeAgent(t)

	// Admit messages through the typed command path while a turn is running.
	// InputQueued facts are the durable source of truth for resume.
	ag.mu.Lock()
	ag.turn.busy = true
	ag.mu.Unlock()
	// Seed usage through the durable projection, as production accounting does.
	if err := ag.persistenceHandle().persistUsage(protocol.UsageSnapshot{InputTokens: 12, OutputTokens: 3, TurnCount: 2}); err != nil {
		t.Fatalf("persist usage fixture: %v", err)
	}
	for i, text := range []string{"queued one", "queued two", "queued three"} {
		cmd := protocol.NewSubmitInput(protocol.CommandID(fmt.Sprintf("pending-command-%d", i)), protocol.SessionID(ag.SessionID()), protocol.InputID(fmt.Sprintf("pending-input-%d", i)), text, protocol.InputFollowup)
		if receipt := ag.applyCommand(cmd); receipt.Rejected() {
			t.Fatalf("submit pending input %q: %+v", text, receipt)
		}
	}

	snap, err := archive.Load(ag.SessionDir(), ag.SessionID())
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(snap.PendingInputs) != 3 || snap.PendingInputs[0].Text != "queued one" {
		t.Fatalf("snapshot pending = %v", snap.PendingInputs)
	}

	// Release the original writer before opening the resumed handle.
	ag.Close()
	resumed, err := Resume(ag.services.cfg, snap)
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	defer resumed.Close()
	resumed.mu.Lock()
	got := append([]protocol.InputView(nil), resumed.conversation.durable.PendingInputViews()...)
	resumed.mu.Unlock()
	if len(got) != 3 || got[2].Text != "queued three" {
		t.Fatalf("resumed pending inbox = %v", got)
	}
	if gotUsage := resumed.Usage(); gotUsage.TurnCount != 2 {
		t.Fatalf("resumed usage = %+v", gotUsage)
	}
}

func TestResumeRestoresWorkspaceAndModel(t *testing.T) {
	current := t.TempDir()
	restored := t.TempDir()
	cfg := config.Default()
	cfg.Workspace = current
	cfg.NoSessionPersistence = true
	cfg.SessionDir = filepath.Join(current, "sessions")
	snap := &archive.Snapshot{
		ID:        "restore-context",
		CreatedAt: time.Now(),
		Workspace: restored,
		Model:     "restored-model",
		Usage:     session.Usage{TurnCount: 4},
	}
	ag, err := Resume(&cfg, snap)
	if err != nil {
		t.Fatal(err)
	}
	defer ag.Close()
	if ag.services.cfg.Workspace != restored || ag.services.cfg.Model != "restored-model" {
		t.Fatalf("restored context = %q/%q", ag.services.cfg.Workspace, ag.services.cfg.Model)
	}
	if ag.services.cfg.PermissionMode != "auto" || !ag.services.sandbox.NetworkAllowed() || !ag.services.sandbox.LocalDevelopmentNetwork {
		t.Fatal("snapshot without settings changed the current development boundary")
	}
	if ag.Usage().TurnCount != 4 {
		t.Fatalf("restored usage = %+v", ag.Usage())
	}
}

func TestReloadSettingsRevokesRemovedProjectRulesAndHooks(t *testing.T) {
	ag := newRuntimeAgent(t)
	ag.services.perms.SetMode(permissions.ModeManual)
	ag.services.cfg.PermissionMode = string(permissions.ModeManual)
	ag.services.baseCfg.PermissionMode = string(permissions.ModeManual)
	settingsDir := filepath.Join(ag.services.cfg.Workspace, ".ccdp")
	if err := os.MkdirAll(settingsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	settingsPath := filepath.Join(settingsDir, "settings.json")
	first := `{"permission_mode":"auto","always_allow":["Bash:make build"],"hooks":{"PreToolUse":["echo ok"]},"enable_web_tools":false}`
	if err := os.WriteFile(settingsPath, []byte(first), 0o600); err != nil {
		t.Fatal(err)
	}
	// Executable project settings require an explicit, external trust record;
	// use a temp store so this test never touches the user's real trust state.
	trust := config.NewTrustStore(filepath.Join(t.TempDir(), "project-trust.json"))
	project, err := config.LoadProjectSettings(ag.services.cfg.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := trust.AuthorizeProject(ag.services.cfg.Workspace, project); err != nil {
		t.Fatal(err)
	}
	ag.mu.Lock()
	ag.services.cfg.TrustStore = trust
	ag.mu.Unlock()
	reloadSettingsForTest(t, ag)
	if decision, _ := ag.services.perms.Check("Bash", map[string]any{"command": "make build"}, permissions.KindShell); decision != permissions.DecisionAllow {
		t.Fatalf("project allow rule was not loaded: %s", decision)
	}
	if len(ag.services.hooks.List()[hooks.EventPreToolUse]) != 1 {
		t.Fatal("project hook was not loaded")
	}
	if ag.services.perms.CurrentMode() != permissions.ModeManual {
		t.Fatalf("project attempted to loosen permission policy: %s", ag.services.perms.CurrentMode())
	}
	if _, ok := ag.services.registry.Get("WebFetch"); ok {
		t.Fatal("web tools remained registered after disabling them")
	}
	if err := os.WriteFile(settingsPath, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	reloadSettingsForTest(t, ag)
	if decision, _ := ag.services.perms.Check("Bash", map[string]any{"command": "make build"}, permissions.KindShell); decision != permissions.DecisionAsk {
		t.Fatalf("removed project allow rule remained active: %s", decision)
	}
	if len(ag.services.hooks.List()[hooks.EventPreToolUse]) != 0 {
		t.Fatal("removed project hook remained active")
	}
	if ag.services.perms.CurrentMode() != permissions.ModeManual {
		t.Fatalf("removed project permission settings remained active: %s", ag.services.perms.CurrentMode())
	}
	if _, ok := ag.services.registry.Get("WebFetch"); !ok {
		t.Fatal("web tools were not restored after removing the override")
	}
	if _, ok := ag.services.registry.Get("WebSearch"); ok {
		t.Fatal("settings reload registered the removed WebSearch tool")
	}
}

func TestProjectSettingsLoadedAtStartup(t *testing.T) {
	dir := t.TempDir()
	settingsDir := filepath.Join(dir, ".ccdp")
	if err := os.MkdirAll(settingsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(settingsDir, "settings.json"),
		[]byte(`{"permission_mode":"manual","always_deny":["Bash:git push*"],"enable_web_tools":false}`), 0o600); err != nil {
		t.Fatal(err)
	}
	trust := config.NewTrustStore(filepath.Join(t.TempDir(), "project-trust.json"))
	project, err := config.LoadProjectSettings(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := trust.AuthorizeProject(dir, project); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.PermissionMode = string(permissions.ModeManual)
	cfg.Workspace = dir
	cfg.SessionDir = filepath.Join(dir, "sessions")
	cfg.TrustStore = trust
	ag, err := testNew(t, &cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer ag.Close()
	if ag.services.perms.CurrentMode() != permissions.ModeManual {
		t.Fatalf("untrusted project loosened startup permission mode = %s", ag.services.perms.CurrentMode())
	}
	if decision, _ := ag.services.perms.Check("Bash", map[string]any{"command": "git push origin main"}, permissions.KindShell); decision != permissions.DecisionDeny {
		t.Fatalf("startup deny rule decision = %s", decision)
	}
	if _, ok := ag.services.registry.Get("WebFetch"); ok {
		t.Fatal("startup web setting was ignored")
	}
}

func TestApprovalResponsesMustMatchPendingID(t *testing.T) {
	a := newRuntimeAgent(t)
	answer := make(chan approvalAnswer, 1)
	a.mu.Lock()
	a.decisions.pendingApproval = &protocol.ApprovalView{ID: "approval-new"}
	a.decisions.approvalResp = answer
	a.mu.Unlock()
	submitTestCommand(t, a, protocol.Command{ID: "stale-approval", SessionID: protocol.SessionID(a.SessionID()), Type: protocol.CommandApproveTool, Approval: &protocol.ApproveTool{ApprovalID: "approval-old", Approve: true}})
	select {
	case <-answer:
		t.Fatal("stale approval was accepted")
	default:
	}
	submitTestCommand(t, a, protocol.Command{ID: "matching-approval", SessionID: protocol.SessionID(a.SessionID()), Type: protocol.CommandApproveTool, Approval: &protocol.ApproveTool{ApprovalID: "approval-new", Approve: true}})
	if result := <-answer; !result.approve {
		t.Fatal("matching approval was not accepted")
	}
}

// TestModeChangeWhileBusyThroughRunLoop drives a genuinely running turn through
// the real Submit()/Run() command channel (not a direct applyCommand call) and
// submits a permission-mode change mid-turn. It guards the reported bug where
// /mode was rejected during a run: the change must be ACCEPTED (not rejected, not
// deadlocked) and, because permission is a discrete-decision setting, applied to
// live state immediately rather than deferred to the next step boundary. The
// Submit call runs under a hard timeout so a deadlock on the command loop
// surfaces as a failure rather than hanging CI.
func TestModeChangeWhileBusyThroughRunLoop(t *testing.T) {
	started := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		select {
		case <-started:
		default:
			close(started)
		}
		<-r.Context().Done()
	}))
	defer server.Close()

	dir := t.TempDir()
	cfg := config.Default()
	cfg.Workspace = dir
	cfg.SessionDir = dir + "/sessions"
	cfg.BaseURL = server.URL
	cfg.APIKey = "k"
	cfg.PermissionMode = string(permissions.ModeManual)
	ag, err := testNew(t, &cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer ag.Close()
	go ag.Run()

	sid := protocol.SessionID(ag.SessionID())
	if rcpt, err := ag.Submit(context.Background(),
		protocol.NewSubmitInput("repro-input", sid, "repro-input", "write something", protocol.InputSteer)); err != nil || rcpt.Rejected() {
		t.Fatalf("input submit: %+v err=%v", rcpt, err)
	}
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("provider never started the turn")
	}

	done := make(chan protocol.Receipt, 1)
	go func() {
		rcpt, err := ag.Submit(context.Background(), protocol.Command{
			ID: "repro-mode", SessionID: sid, Type: protocol.CommandSetPermissionPolicy,
			PermissionPolicy: &protocol.SetPermissionPolicy{Policy: protocol.PermissionPolicy{Mode: string(permissions.ModeAuto)}},
		})
		if err != nil {
			t.Errorf("mode submit error: %v", err)
		}
		done <- rcpt
	}()

	select {
	case rcpt := <-done:
		if rcpt.Rejected() {
			t.Fatalf("mode change was rejected while busy: %+v", rcpt)
		}
		if rcpt.Status != protocol.ReceiptApplied {
			t.Fatalf("mode change while busy = %s, want applied (discrete settings apply immediately)", rcpt.Status)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("mode submit never returned a receipt while a turn was running")
	}

	// Permission is a discrete-decision setting: it lands on live state at once,
	// even though a provider request is streaming, because the running step froze
	// its own config and the change governs the next gate evaluation.
	ag.mu.Lock()
	defer ag.mu.Unlock()
	if ag.services.cfg.PermissionMode != string(permissions.ModeAuto) {
		t.Fatalf("permission mode did not apply immediately: %s", ag.services.cfg.PermissionMode)
	}
}

func TestM1StepFreezesModelClientAndConfigAcrossStream(t *testing.T) {
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	firstBody := make(chan map[string]any, 1)
	firstAuth := make(chan string, 1)
	secondBody := make(chan map[string]any, 1)
	secondAuth := make(chan string, 1)
	firstServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request: %v", err)
			return
		}
		select {
		case firstBody <- body:
		default:
		}
		select {
		case firstAuth <- r.Header.Get("Authorization"):
		default:
		}
		close(firstStarted)
		select {
		case <-releaseFirst:
		case <-r.Context().Done():
			return
		}
		writeSSE(w, `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"read-1","function":{"name":"Read","arguments":"{\"file_path\":\"missing.txt\"}"}}]}}]}`)
		writeSSE(w, `{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`)
		writeSSE(w, `[DONE]`)
	}))
	defer firstServer.Close()
	secondServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode second request: %v", err)
			return
		}
		select {
		case secondBody <- body:
		default:
		}
		select {
		case secondAuth <- r.Header.Get("Authorization"):
		default:
		}
		writeSSE(w, `{"choices":[{"delta":{"content":"done"},"finish_reason":"stop"}]}`)
		writeSSE(w, `[DONE]`)
	}))
	defer secondServer.Close()

	dir := t.TempDir()
	cfg := config.Default()
	cfg.Workspace = dir
	cfg.SessionDir = dir + "/sessions"
	cfg.BaseURL = firstServer.URL
	cfg.APIKey = "key-a"
	cfg.Model = "model-a"
	cfg.PermissionMode = string(permissions.ModeAuto)
	cfg.MaxTurns = 3
	cfg.Providers = map[string]config.ProviderConfig{
		"provider-a": {BaseURL: firstServer.URL, APIKey: "key-a", Models: []string{"model-a"}},
		"provider-b": {BaseURL: secondServer.URL, APIKey: "key-b", Models: []string{"model-b"}},
	}
	ag, err := testNew(t, &cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer ag.Close()

	input := protocol.NewSubmitInput("input-1", protocol.SessionID(ag.SessionID()), "input-1", "inspect", protocol.InputSteer)
	if receipt, err := ag.Submit(context.Background(), input); err != nil || receipt.Rejected() {
		t.Fatalf("submit: receipt=%+v err=%v", receipt, err)
	}
	select {
	case <-firstStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("first provider step did not start")
	}
	select {
	case body := <-firstBody:
		if got, _ := body["model"].(string); got != "model-a" {
			t.Fatalf("first step model = %q, want model-a", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("first request body was not captured")
	}
	if got := <-firstAuth; got != "Bearer key-a" {
		t.Fatalf("first provider authorization = %q, want key-a", got)
	}

	model := protocol.NewSetModel("model-command", protocol.SessionID(ag.SessionID()), "model-b")
	receipt, err := ag.Submit(context.Background(), model)
	if err != nil {
		t.Fatal(err)
	}
	if receipt.Status != protocol.ReceiptApplied {
		t.Fatalf("model change while streaming = %s, want applied", receipt.Status)
	}
	// Immediate application moves the live binding now, but the in-flight first
	// step already captured its own model-a client/config at the step boundary,
	// so the first request it is streaming is undisturbed (verified above) and
	// the change applied immediately.
	ag.mu.Lock()
	if ag.modelsState.activeBinding.model != "model-b" {
		ag.mu.Unlock()
		t.Fatalf("model did not apply immediately: active=%q", ag.modelsState.activeBinding.model)
	}
	ag.mu.Unlock()
	close(releaseFirst)

	select {
	case body := <-secondBody:
		if got, _ := body["model"].(string); got != "model-b" {
			t.Fatalf("next step model = %q, want model-b", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("second provider step did not start")
	}
	if got := <-secondAuth; got != "Bearer key-b" {
		t.Fatalf("second provider authorization = %q, want key-b", got)
	}

	// The second request must be built from the same frozen binding: the client
	// used to send it is the B client, and no A model may be paired with it.
	ag.mu.Lock()
	if ag.modelsState.activeBinding.model != "model-b" || ag.modelsState.activeBinding.client == nil || ag.modelsState.activeBinding.client.Name() != "model-b" {
		ag.mu.Unlock()
		t.Fatalf("active binding after barrier = %+v", ag.modelsState.activeBinding)
	}
	ag.mu.Unlock()
}

func TestM1CapturedStepRemainsFrozenAfterBindingSwitch(t *testing.T) {
	dir := t.TempDir()
	first := httptest.NewServer(http.NotFoundHandler())
	defer first.Close()
	second := httptest.NewServer(http.NotFoundHandler())
	defer second.Close()
	cfg := config.Default()
	cfg.Workspace = dir
	cfg.SessionDir = dir + "/sessions"
	cfg.BaseURL = first.URL
	cfg.APIKey = "key-a"
	cfg.Model = "model-a"
	cfg.Providers = map[string]config.ProviderConfig{
		"a": {BaseURL: first.URL, APIKey: "key-a", Models: []string{"model-a"}},
		"b": {BaseURL: second.URL, APIKey: "key-b", Models: []string{"model-b"}},
	}
	ag, err := testNew(t, &cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer ag.Close()
	ag.mu.Lock()
	ag.services.cfg.SystemPrompt = "before-switch"
	ag.mu.Unlock()
	old := ag.beginStep()

	switchCommand := protocol.NewSetModel("switch", protocol.SessionID(ag.SessionID()), "model-b")
	if receipt := ag.applyCommand(switchCommand); receipt.Rejected() {
		t.Fatalf("model switch rejected: %+v", receipt)
	}
	ag.mu.Lock()
	ag.services.cfg.SystemPrompt = "after-switch"
	ag.mu.Unlock()
	oldReq := ag.buildRequestForStep(old)
	system, _ := oldReq.Messages[0].Content.(string)
	if oldReq.Model != "model-a" || old.binding.model != "model-a" || old.binding.endpoint != first.URL || old.binding.client.Name() != "model-a" {
		t.Fatalf("old step binding changed: model=%q binding=%+v", oldReq.Model, old.binding)
	}
	if !strings.Contains(system, "before-switch") || strings.Contains(system, "after-switch") {
		t.Fatalf("old step used mutable config: %q", system)
	}
	newStep := ag.beginStep()
	if newStep.binding.model != "model-b" || newStep.binding.endpoint != second.URL || newStep.binding.client.Name() != "model-b" {
		t.Fatalf("new step did not adopt B binding: %+v", newStep.binding)
	}
}

func TestM1SnapshotProjectsContextUsage(t *testing.T) {
	ag := newRuntimeAgent(t)
	ag.mu.Lock()
	ag.services.cfg.ContextWindow = 8192
	ag.conversation.durable.History = []messages.Message{{Role: messages.RoleUser, Content: strings.Repeat("context", 32)}}
	ag.sequences.settingsRev = 7
	ag.refreshSnapshotLocked()
	ag.mu.Unlock()

	view, err := ag.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if view.ContextUsedTokens <= 0 {
		t.Fatalf("context usage was not projected: %+v", view)
	}
	if view.Settings.ContextWindow != 8192 {
		t.Fatalf("context window = %d, want 8192", view.Settings.ContextWindow)
	}
}

func TestPermissionAndSandboxPolicyCommandsPreserveOtherSettings(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.Workspace = dir
	cfg.SessionDir = dir + "/sessions"
	cfg.BaseURL = "http://127.0.0.1:1"
	cfg.PermissionMode = string(permissions.ModeManual)
	cfg.AlwaysAllow = []string{"Read:*"}
	cfg.AlwaysDeny = []string{"Bash:rm *"}
	cfg.AdditionalDirectories = []string{dir + "/extra"}
	cfg.DisallowedDirectories = []string{dir + "/blocked"}
	ag, err := testNew(t, &cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer ag.Close()

	modeCmd := protocol.Command{ID: "mode-only-legacy", SessionID: protocol.SessionID(ag.SessionID()), Type: protocol.CommandSetPermissionPolicy,
		PermissionPolicy: &protocol.SetPermissionPolicy{Policy: protocol.PermissionPolicy{Mode: string(permissions.ModeManual)}}}
	if receipt := ag.applyCommand(modeCmd); receipt.Rejected() {
		t.Fatalf("mode-only command rejected: %+v", receipt)
	}
	ag.mu.Lock()
	if strings.Join(ag.services.cfg.AlwaysDeny, "\n") != "Bash:rm *" || strings.Join(ag.services.cfg.AlwaysAllow, "\n") != "Read:*" {
		ag.mu.Unlock()
		t.Fatalf("mode-only changed rules: allow=%v deny=%v", ag.services.cfg.AlwaysAllow, ag.services.cfg.AlwaysDeny)
	}
	ag.mu.Unlock()

	sandboxCmd := protocol.Command{ID: "sandbox-only-legacy", SessionID: protocol.SessionID(ag.SessionID()), Type: protocol.CommandSetSandboxPolicy,
		SandboxPolicy: &protocol.SetSandboxPolicy{Policy: protocol.SandboxPolicy{
			AdditionalDirectories: []string{dir + "/extra"}, DisallowedDirectories: []string{dir + "/blocked"}}}}
	if receipt := ag.applyCommand(sandboxCmd); receipt.Rejected() {
		t.Fatalf("sandbox-only command rejected: %+v", receipt)
	}
	ag.mu.Lock()
	if len(ag.services.cfg.AdditionalDirectories) != 1 || len(ag.services.cfg.DisallowedDirectories) != 1 {
		t.Fatalf("sandbox policy changed unexpectedly: additional=%v disallowed=%v", ag.services.cfg.AdditionalDirectories, ag.services.cfg.DisallowedDirectories)
	}
	ag.mu.Unlock()

	// Canonical mode-only policy commands use nil rule slices and must retain
	// the existing rule set as well.
	canonical := protocol.Command{ID: "mode-only", SessionID: protocol.SessionID(ag.SessionID()), Type: protocol.CommandSetPermissionPolicy,
		PermissionPolicy: &protocol.SetPermissionPolicy{Policy: protocol.PermissionPolicy{Mode: string(permissions.ModeManual)}}}
	if receipt := ag.applyCommand(canonical); receipt.Rejected() {
		t.Fatalf("canonical mode-only command rejected: %+v", receipt)
	}
	ag.mu.Lock()
	if len(ag.services.cfg.AlwaysDeny) != 1 || len(ag.services.cfg.AlwaysAllow) != 1 {
		ag.mu.Unlock()
		t.Fatalf("canonical mode-only changed rules: allow=%v deny=%v", ag.services.cfg.AlwaysAllow, ag.services.cfg.AlwaysDeny)
	}
	ag.mu.Unlock()
	canonicalSandbox := protocol.Command{ID: "sandbox-only", SessionID: protocol.SessionID(ag.SessionID()), Type: protocol.CommandSetSandboxPolicy,
		SandboxPolicy: &protocol.SetSandboxPolicy{Policy: protocol.SandboxPolicy{
			AdditionalDirectories: []string{dir + "/extra"}, DisallowedDirectories: []string{dir + "/blocked"}}}}
	if receipt := ag.applyCommand(canonicalSandbox); receipt.Rejected() {
		t.Fatalf("canonical sandbox-only command rejected: %+v", receipt)
	}
	ag.mu.Lock()
	if len(ag.services.cfg.AdditionalDirectories) != 1 || len(ag.services.cfg.DisallowedDirectories) != 1 {
		ag.mu.Unlock()
		t.Fatalf("canonical sandbox policy changed unexpectedly: additional=%v disallowed=%v", ag.services.cfg.AdditionalDirectories, ag.services.cfg.DisallowedDirectories)
	}
	ag.mu.Unlock()
}

// TestM1SafetyChangesApplyImmediatelyWhileBusy covers the discrete-decision lane:
// permission policy and sandbox policy land on live state
// at once even while a turn runs, because each provider request froze its own
// config and each gate reads the mode atomically. Nothing is staged.
func TestM1SafetyChangesApplyImmediatelyWhileBusy(t *testing.T) {
	ag := newRuntimeAgent(t)
	ag.mu.Lock()
	ag.turn.busy = true
	ag.mu.Unlock()
	session := protocol.SessionID(ag.SessionID())
	extraDir := t.TempDir()
	commands := []protocol.Command{
		{ID: "busy-permission", SessionID: session, Type: protocol.CommandSetPermissionPolicy, PermissionPolicy: &protocol.SetPermissionPolicy{Policy: protocol.PermissionPolicy{Mode: string(permissions.ModeAuto)}}},
		{ID: "busy-sandbox", SessionID: session, Type: protocol.CommandSetSandboxPolicy, SandboxPolicy: &protocol.SetSandboxPolicy{Policy: protocol.SandboxPolicy{AdditionalDirectories: []string{extraDir}}}},
	}
	for _, command := range commands {
		receipt := ag.applyCommand(command)
		if receipt.Rejected() || receipt.Status != protocol.ReceiptApplied {
			t.Fatalf("busy safety command %s = %+v, want applied", command.ID, receipt)
		}
	}
	// The discrete lane mutates live state immediately.
	ag.mu.Lock()
	defer ag.mu.Unlock()
	if ag.services.cfg.PermissionMode != string(permissions.ModeAuto) {
		t.Fatalf("permission mode did not apply immediately: %s", ag.services.cfg.PermissionMode)
	}
	if len(ag.services.cfg.AdditionalDirectories) != 1 || ag.services.cfg.AdditionalDirectories[0] != extraDir {
		t.Fatalf("sandbox additional directory did not apply immediately: %v", ag.services.cfg.AdditionalDirectories)
	}
}

func TestM1CompactInterruptDoesNotDrainQueuedInput(t *testing.T) {
	started := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		close(started)
		<-r.Context().Done()
	}))
	defer server.Close()

	dir := t.TempDir()
	cfg := config.Default()
	cfg.Workspace = dir
	cfg.SessionDir = dir + "/sessions"
	cfg.BaseURL = server.URL
	cfg.APIKey = "test"
	cfg.PermissionMode = string(permissions.ModeAuto)
	cfg.KeepAfterCompact = 4
	ag, err := testNew(t, &cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer ag.Close()
	for i := 0; i < 12; i++ {
		ag.appendHistory(messages.Message{Role: messages.RoleUser, Content: "history"})
	}
	compact := protocol.Command{ID: "compact", SessionID: protocol.SessionID(ag.SessionID()), Type: protocol.CommandCompact}
	if receipt, err := ag.Submit(context.Background(), compact); err != nil || receipt.Status != protocol.ReceiptScheduled {
		t.Fatalf("compact admission: receipt=%+v err=%v", receipt, err)
	}
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("compaction provider call did not start")
	}
	queued := protocol.NewSubmitInput("queued-command", protocol.SessionID(ag.SessionID()), "queued-input", "must wait", protocol.InputFollowup)
	if receipt, err := ag.Submit(context.Background(), queued); err != nil || receipt.Status != protocol.ReceiptScheduled {
		t.Fatalf("queued input admission: receipt=%+v err=%v", receipt, err)
	}
	interrupt := protocol.Command{ID: "interrupt", SessionID: protocol.SessionID(ag.SessionID()), Type: protocol.CommandInterrupt}
	if receipt, err := ag.Submit(context.Background(), interrupt); err != nil || receipt.Rejected() {
		t.Fatalf("interrupt admission: receipt=%+v err=%v", receipt, err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		ag.mu.Lock()
		busy, pending, phase := ag.turn.busy, len(ag.conversation.durable.PendingInputViews()), ag.lifecycle.phase
		ag.mu.Unlock()
		if !busy && pending == 1 && phase == protocol.PhaseIdle {
			return
		}
		time.Sleep(time.Millisecond)
	}
	ag.mu.Lock()
	defer ag.mu.Unlock()
	t.Fatalf("interrupted compaction drained/ran queue: busy=%v pending=%d phase=%s", ag.turn.busy, len(ag.conversation.durable.PendingInputViews()), ag.lifecycle.phase)
}

func TestM1SubmitPersistsInputBeforeQueueAdmission(t *testing.T) {
	ag := newRuntimeAgent(t)
	ag.mu.Lock()
	ag.turn.busy = true
	ag.mu.Unlock()

	cmd := protocol.NewSubmitInput("durable-command", protocol.SessionID(ag.SessionID()), "durable-input", "must survive restart", protocol.InputFollowup)
	receipt := ag.applyCommand(cmd)
	if receipt.Rejected() {
		t.Fatalf("durable submit rejected: %+v", receipt)
	}
	snapshot, err := archive.Load(ag.SessionDir(), ag.SessionID())
	if err != nil {
		t.Fatalf("load durable queue: %v", err)
	}
	if len(snapshot.PendingInputs) != 1 || snapshot.PendingInputs[0].Text != "must survive restart" {
		t.Fatalf("durable pending inbox = %v", snapshot.PendingInputs)
	}
	if receipt.Revision.LogSeq == 0 {
		t.Fatalf("receipt did not expose durable cursor: %+v", receipt)
	}
}

func TestM1DurableInputResumeDoesNotReexecuteDeliveredID(t *testing.T) {
	started := make(chan struct{})
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		select {
		case <-started:
		default:
			close(started)
		}
		<-r.Context().Done()
	}))
	defer server.Close()

	dir := t.TempDir()
	cfg := config.Default()
	cfg.Workspace = dir
	cfg.SessionDir = dir + "/sessions"
	cfg.BaseURL = server.URL
	cfg.APIKey = "resume-key"
	cfg.PermissionMode = string(permissions.ModeAuto)
	first, err := testNew(t, &cfg)
	if err != nil {
		t.Fatal(err)
	}

	sessionID := protocol.SessionID(first.SessionID())
	initial := protocol.NewSubmitInput("resume-command-a", sessionID, "resume-input-a", "same text", protocol.InputSteer)
	if receipt, err := first.Submit(context.Background(), initial); err != nil || receipt.Rejected() {
		t.Fatalf("initial submit: receipt=%+v err=%v", receipt, err)
	}
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		first.Close()
		t.Fatal("blocking provider did not start")
	}

	steer := protocol.NewSubmitInput("resume-command-b", sessionID, "resume-input-b", "same text", protocol.InputSteer)
	followup := protocol.NewSubmitInput("resume-command-c", sessionID, "resume-input-c", "same text", protocol.InputFollowup)
	for _, cmd := range []protocol.Command{steer, followup} {
		if receipt, err := first.Submit(context.Background(), cmd); err != nil || receipt.Rejected() {
			t.Fatalf("queued submit: receipt=%+v err=%v", receipt, err)
		}
	}

	interrupt := protocol.Command{ID: "resume-interrupt", SessionID: sessionID, Type: protocol.CommandInterrupt}
	if receipt, err := first.Submit(context.Background(), interrupt); err != nil || receipt.Rejected() {
		t.Fatalf("interrupt: receipt=%+v err=%v", receipt, err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		view, snapshotErr := first.Snapshot(context.Background())
		if snapshotErr != nil {
			t.Fatal(snapshotErr)
		}
		if !view.Busy && len(view.PendingInputs) == 2 && view.LastTurn != nil && view.LastTurn.Status == protocol.TurnCancelled {
			break
		}
		time.Sleep(time.Millisecond)
	}
	view, err := first.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if view.Busy || len(view.PendingInputs) != 2 {
		t.Fatalf("interrupt drained queue: busy=%v pending=%+v", view.Busy, view.PendingInputs)
	}

	first.Close()
	snap, err := archive.Load(cfg.SessionDir, string(sessionID))
	if err != nil {
		t.Fatalf("load after close: %v", err)
	}
	if len(snap.PendingInputs) != 2 || snap.PendingInputs[0].Strategy != protocol.InputSteer || snap.PendingInputs[1].Strategy != protocol.InputFollowup {
		t.Fatalf("durable typed pending inputs = %+v", snap.PendingInputs)
	}
	if snap.PendingInputs[0].CreatedAt.IsZero() || snap.PendingInputs[1].CreatedAt.IsZero() {
		t.Fatalf("durable input timestamps missing: %+v", snap.PendingInputs)
	}

	resumed, err := Resume(&cfg, snap)
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	defer resumed.Close()
	retry := protocol.NewSubmitInput("resume-command-retry", protocol.SessionID(resumed.SessionID()), "resume-input-a", "same text", protocol.InputSteer)
	receipt, err := resumed.Submit(context.Background(), retry)
	if err != nil {
		t.Fatal(err)
	}
	if receipt.Rejected() || receipt.Status != protocol.ReceiptApplied {
		t.Fatalf("retry of delivered input = %+v", receipt)
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("retry re-executed provider: request count=%d", got)
	}
}

func TestM1SubmitStoreFailureDoesNotStartProvider(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.Error(w, "unexpected provider request", http.StatusInternalServerError)
	}))
	defer server.Close()

	dir := t.TempDir()
	cfg := config.Default()
	cfg.Workspace = dir
	cfg.SessionDir = dir + "/sessions"
	cfg.BaseURL = server.URL
	cfg.APIKey = "failure-key"
	cfg.PermissionMode = string(permissions.ModeAuto)
	ag, err := testNew(t, &cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer ag.Close()
	p := ag.persistenceHandle()
	if p == nil {
		t.Fatal("persistence missing")
	}
	backend := journalBackend(t, p)
	backend.mu.Lock()
	underlying := backend.store
	backend.store = failingCommitStore{Store: underlying}
	backend.mu.Unlock()
	before, err := ag.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	cmd := protocol.NewSubmitInput("failed-store-command", protocol.SessionID(ag.SessionID()), "failed-store-input", "must not run", protocol.InputSteer)
	receipt, err := ag.Submit(context.Background(), cmd)
	if err != nil {
		t.Fatal(err)
	}
	if !receipt.Rejected() || receipt.Error == nil {
		t.Fatalf("failing-store receipt = %+v", receipt)
	}
	after, err := ag.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(after.History) != len(before.History) || len(after.PendingInputs) != len(before.PendingInputs) || after.Busy != before.Busy {
		t.Fatalf("failed Submit changed snapshot: before=%+v after=%+v", before, after)
	}
	if got := requests.Load(); got != 0 {
		t.Fatalf("provider ran after failed durable admission: %d requests", got)
	}
}

func TestM1HistoryCommandsCommitBeforeSwap(t *testing.T) {
	ag := newRuntimeAgent(t)
	sessionID := protocol.SessionID(ag.SessionID())
	submit := func(cmd protocol.Command) protocol.Receipt {
		t.Helper()
		receipt, err := ag.Submit(context.Background(), cmd)
		if err != nil {
			t.Fatal(err)
		}
		return receipt
	}

	// An empty clear is a valid candidate projection and must not panic or
	// fabricate a history entry.
	clearEmpty := protocol.Command{ID: "clear-empty", SessionID: sessionID, Type: protocol.CommandClearConversation}
	if receipt := submit(clearEmpty); receipt.Rejected() {
		t.Fatalf("empty clear rejected: %+v", receipt)
	}
	view, err := ag.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(view.History) != 0 {
		t.Fatalf("empty clear history = %+v", view.History)
	}

	ag.appendHistory(
		messages.Message{Role: messages.RoleUser, Content: "A"},
		messages.Message{Role: messages.RoleAssistant, Content: "answer A"},
	)

	clearA := protocol.Command{ID: "clear-a", SessionID: sessionID, Type: protocol.CommandClearConversation}
	if receipt := submit(clearA); receipt.Rejected() {
		t.Fatalf("clear A rejected: %+v", receipt)
	}
	if snapshot, err := archive.Load(ag.SessionDir(), ag.SessionID()); err != nil {
		t.Fatalf("load after clear A: %v", err)
	} else if len(snapshot.History) != 0 {
		t.Fatalf("durable clear history = %+v", snapshot.History)
	}

	ag.appendHistory(
		messages.Message{Role: messages.RoleUser, Content: "A"},
		messages.Message{Role: messages.RoleAssistant, Content: "answer A"},
	)
	ag.appendHistory(
		messages.Message{Role: messages.RoleUser, Content: "B"},
		messages.Message{Role: messages.RoleAssistant, Content: "answer B"},
	)

	// The projection moves A → B → A. The final rewind must commit first and
	// only then replace the in-memory history.
	rewindA := protocol.Command{ID: "rewind-a", SessionID: sessionID, Type: protocol.CommandRewindConversation,
		Rewind: &protocol.RewindConversation{Count: 2}}
	if receipt := submit(rewindA); receipt.Rejected() {
		t.Fatalf("rewind A rejected: %+v", receipt)
	}
	view, err = ag.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(view.History) != 2 || view.History[0].Content != "A" || view.History[1].Content != "answer A" {
		t.Fatalf("final A history = %+v", view.History)
	}
	snapshot, err := archive.Load(ag.SessionDir(), ag.SessionID())
	if err != nil {
		t.Fatalf("load final A: %v", err)
	}
	if len(snapshot.History) != 2 || snapshot.History[0].Content != "A" || snapshot.History[1].Content != "answer A" {
		t.Fatalf("durable final A history = %+v", snapshot.History)
	}

	// Once the writer is unavailable, the command is rejected and the live
	// projection remains the previously confirmed A history.
	ag.mu.Lock()
	ag.turn.tokenBaseline.promptTokens = 123
	ag.turn.tokenBaseline.historyLen = len(ag.conversation.durable.History)
	ag.mu.Unlock()
	ag.closePersistence()
	rewind := protocol.Command{ID: "rewind-failed", SessionID: sessionID, Type: protocol.CommandRewindConversation,
		Rewind: &protocol.RewindConversation{Count: 1}}
	receipt := submit(rewind)
	if !receipt.Rejected() || receipt.Error == nil || receipt.Error.Code != protocol.ErrorInternal {
		t.Fatalf("failed durable rewind receipt = %+v", receipt)
	}
	view, err = ag.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(view.History) != 2 || view.History[0].Content != "A" || view.History[1].Content != "answer A" {
		t.Fatalf("failed rewind mutated history = %+v", view.History)
	}
	ag.mu.Lock()
	if ag.turn.tokenBaseline.promptTokens != 123 || ag.turn.tokenBaseline.historyLen != 2 {
		ag.mu.Unlock()
		t.Fatalf("failed rewind mutated token baseline: %+v", ag.turn.tokenBaseline)
	}
	ag.mu.Unlock()
}

func writeSSE(w http.ResponseWriter, payload string) {
	w.Header().Set("Content-Type", "text/event-stream")
	_, _ = w.Write([]byte("data: " + payload + "\n\n"))
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

// TestResumeRestoresRuntimeSequences exercises the durable boundary that was
// previously missing from Resume: the first post-resume turn must receive a
// fresh turn/step identity and remain writable.
func TestResumeRestoresRuntimeSequences(t *testing.T) {
	provider := &formalCompletionProvider{}
	a := newJournalRuntimeAgent(t, provider)
	formalCompletionTurn(t, a, "bug-resume-first", "before resume")
	cfg := a.configSnapshot()
	sessionID := a.SessionID()
	if err := a.CloseContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	snapshot, err := archive.Load(cfg.SessionDir, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	cfg.SessionID = sessionID
	models := llm.NewModelRegistry()
	models.Register(provider)
	models.Route(cfg.Model, provider.Name())
	b, err := newAgentWithOptions(&cfg, snapshot, Options{
		EffectiveConfigFrozen: true,
		ProviderRegistry:      models,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer b.CloseContext(context.Background())
	formalCompletionTurn(t, b, "bug-resume-second", "after resume")
	if provider.requestsCount() != 2 {
		t.Fatalf("post-resume provider calls=%d, want 2", provider.requestsCount())
	}
	if err := b.persistenceFailure(); err != nil {
		t.Fatalf("post-resume turn poisoned persistence: %v", err)
	}
}

// TestConsecutiveModelChangesLeaveNoStaleCandidate verifies that back-to-back
// model changes apply immediately (even while busy) and the last one wins, with
// no stale staged candidate surviving into replay.
func TestConsecutiveModelChangesLeaveNoStaleCandidate(t *testing.T) {
	provider := &formalCompletionProvider{}
	a := newJournalRuntimeAgent(t, provider)
	a.services.models.Route("bug-first-model", provider.Name())
	a.services.models.Route("bug-second-model", provider.Name())
	a.mu.Lock()
	a.turn.busy = true
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		a.turn.busy = false
		a.mu.Unlock()
	}()

	first := a.applyCommand(protocol.NewSetModel("bug-first-command", protocol.SessionID(a.SessionID()), "bug-first-model"))
	if first.Rejected() || first.Status != protocol.ReceiptApplied {
		t.Fatalf("first model receipt=%+v, want applied", first)
	}
	second := a.applyCommand(protocol.NewSetModel("bug-second-command", protocol.SessionID(a.SessionID()), "bug-second-model"))
	if second.Rejected() || second.Status != protocol.ReceiptApplied {
		t.Fatalf("second model receipt=%+v, want applied", second)
	}
	a.mu.Lock()
	activeModel := a.modelsState.activeBinding.model
	a.mu.Unlock()
	if activeModel != "bug-second-model" {
		t.Fatalf("last model did not win cleanly: active=%q", activeModel)
	}
	replayed, err := archive.FromStore(a.persistenceHandle(), a.SessionID())
	if err != nil {
		t.Fatal(err)
	}
	if replayed.Model != "bug-second-model" {
		t.Fatalf("replayed settings retained stale candidate: model=%q", replayed.Model)
	}
}

func TestToolProjectionUsesOccurrenceIdentityAndStablePrefix(t *testing.T) {
	records := []session.Record{
		{Seq: 1, Event: &session.ToolResultsProjected{TurnID: "turn-1", StepID: "step-1", Results: []session.ProjectedToolResult{{CallID: "reused", Text: "same", Status: "success"}}}},
		{Seq: 2, Event: &session.ToolResultsProjected{TurnID: "turn-1", StepID: "step-2", Results: []session.ProjectedToolResult{{CallID: "reused", Text: "same", Status: "success"}}}},
	}
	projection, err := replay.RecordsRaw(records)
	if err != nil {
		t.Fatal(err)
	}
	if len(projection.History) != 2 {
		t.Fatalf("projected history=%+v, want two occurrences", projection.History)
	}
	if projection.History[0].ID == projection.History[1].ID {
		t.Fatalf("same call ID across steps reused message ID %q", projection.History[0].ID)
	}

	provider := &formalToolFactProvider{}
	a := newJournalRuntimeAgent(t, provider)
	a.services.registry.Register(&formalAuditEffect{t: t, a: a})
	submitJournalRuntimeInput(t, a)
	waitJournalRuntimeIdle(t, a)
	actual, err := a.persistenceHandle().Read(session.Beginning)
	if err != nil {
		t.Fatal(err)
	}
	for _, record := range actual {
		if record.Event.Type() == session.EventTypeConversationReset {
			t.Fatalf("normal tool turn rewrote conversation at seq %d", record.Seq)
		}
	}
}

// TestOversizedInputIsRetryableBeforePersistence confirms the protocol raw
// text bound rejects a user-correctable payload before it can enter the log,
// without latching the session.
func TestOversizedInputIsRetryableBeforePersistence(t *testing.T) {
	provider := &formalCompletionProvider{}
	a := newJournalRuntimeAgent(t, provider)
	text := strings.Repeat("\x00", 1_500_000)
	large := protocol.NewSubmitInput("bug-large-input", protocol.SessionID(a.SessionID()), "bug-large-input-id", text, protocol.InputSteer)
	receipt, err := a.Submit(context.Background(), large)
	if err != nil {
		t.Fatal(err)
	}
	if !receipt.Rejected() || receipt.Error == nil || receipt.Error.Code != protocol.ErrorInvalidCommand {
		t.Fatalf("oversized input receipt=%+v, want recoverable invalid command", receipt)
	}
	if err := a.persistenceFailure(); err != nil {
		t.Fatalf("oversized input poisoned persistence: %v", err)
	}
	formalCompletionTurn(t, a, "bug-large-input-retry", "small retry")
	if provider.requestsCount() != 1 {
		t.Fatalf("retry provider calls=%d, want 1", provider.requestsCount())
	}
}

type inputTooLargeCommitStore struct {
	session.Store
	once sync.Once
}

func (s *inputTooLargeCommitStore) Commit(cursor session.Cursor, batch session.Batch) (session.CommitResult, error) {
	for _, event := range batch.Events {
		if event.Type() == session.EventTypeInputQueued {
			injected := false
			s.once.Do(func() { injected = true })
			if injected {
				return session.CommitResult{}, fmt.Errorf("%w: injected InputQueued transaction limit", session.ErrTooLarge)
			}
			break
		}
	}
	return s.Store.Commit(cursor, batch)
}

// TestInputQueuedTooLargeIsRecoverable exercises the store-side ErrTooLarge
// branch separately from Normalize's raw protocol limit. A valid later
// Submit must still reach the provider, proving the cache/admission error did
// not poison the durable writer.
func TestInputQueuedTooLargeIsRecoverable(t *testing.T) {
	provider := &formalCompletionProvider{}
	a := newJournalRuntimeAgent(t, provider)
	p := a.persistenceHandle()
	backend := journalBackend(t, p)
	backend.mu.Lock()
	backend.store = &inputTooLargeCommitStore{Store: backend.store}
	backend.mu.Unlock()
	command := protocol.NewSubmitInput("bug-store-input-too-large", protocol.SessionID(a.SessionID()), "bug-store-input-too-large-id", "valid text", protocol.InputSteer)
	receipt, err := a.Submit(context.Background(), command)
	if err != nil {
		t.Fatal(err)
	}
	if !receipt.Rejected() || receipt.Error == nil || receipt.Error.Code != protocol.ErrorInvalidCommand {
		t.Fatalf("store ErrTooLarge receipt=%+v, want recoverable invalid command", receipt)
	}
	if err := a.persistenceFailure(); err != nil {
		t.Fatalf("store ErrTooLarge poisoned persistence: %v", err)
	}
	formalCompletionTurn(t, a, "bug-store-input-too-large-retry", "valid retry after store admission limit")
	if provider.requestsCount() != 1 {
		t.Fatalf("provider calls after store ErrTooLarge=%d, want 1", provider.requestsCount())
	}
}

// Maximum-size escaped input must remain recoverable directly from the log.
func TestMaximumEscapedInputRemainsRecoverable(t *testing.T) {
	provider := &formalCompletionProvider{}
	a := newLargeContextJournalRuntimeAgent(t, provider)
	text := strings.Repeat("\x01", protocol.MaxSubmitInputTextBytes)
	command := protocol.NewSubmitInput("bug-max-escaped-input", protocol.SessionID(a.SessionID()), "bug-max-escaped-input-id", text, protocol.InputSteer)
	receipt, err := a.Submit(context.Background(), command)
	if err != nil {
		t.Fatal(err)
	}
	if receipt.Rejected() {
		t.Fatalf("maximum escaped input rejected: %+v", receipt)
	}
	view := waitJournalRuntimeIdle(t, a)
	if view.LastTurn == nil || view.LastTurn.Status != protocol.TurnSucceeded {
		t.Fatalf("maximum escaped input turn=%+v", view.LastTurn)
	}
	if err := a.persistenceFailure(); err != nil {
		t.Fatalf("large input poisoned typed log: %v", err)
	}
	formalCompletionTurn(t, a, "bug-max-escaped-retry", "valid retry after large input")
	if provider.requestsCount() != 2 {
		t.Fatalf("post-overflow provider calls=%d, want 2", provider.requestsCount())
	}

	cfg := a.configSnapshot()
	sessionID := a.SessionID()
	if err := a.CloseContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	snapshot, err := archive.Load(cfg.SessionDir, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, message := range snapshot.History {
		if message.Content == text {
			found = true
			break
		}
	}
	if len(snapshot.History) < 4 || !found {
		t.Fatalf("replayed log lost maximum input: history=%d found=%v", len(snapshot.History), found)
	}
}

func TestIdempotencyIndexesRetainDigestsNotPayloads(t *testing.T) {
	a := newJournalRuntimeAgent(t, &formalCompletionProvider{})
	command := protocol.Command{ID: "bug-digest-command", SessionID: protocol.SessionID(a.SessionID()), Type: protocol.CommandInterrupt}
	normalized, err := command.Normalize()
	if err != nil {
		t.Fatal(err)
	}
	receipt := a.applyCommand(normalized)
	if receipt.Rejected() {
		t.Fatalf("interrupt command rejected: %+v", receipt)
	}
	commandDigest, err := commandInputDigest(normalized)
	if err != nil {
		t.Fatal(err)
	}
	if got := a.inbox.commands[normalized.ID].digest; got != commandDigest || len(got) != 64 {
		t.Fatalf("seen command index=%q, want canonical digest %q", got, commandDigest)
	}

	input := protocol.SubmitInput{ID: "bug-digest-input", Text: "payload that must not remain in the index", Strategy: protocol.InputFollowup}
	a.mu.Lock()
	a.turn.busy = true
	a.mu.Unlock()
	inputCommand := protocol.Command{ID: "bug-digest-input-command", SessionID: protocol.SessionID(a.SessionID()), Type: protocol.CommandSubmitInput, Input: &input}
	inputReceipt := a.applySubmitInput(inputCommand)
	if inputReceipt.Rejected() {
		t.Fatalf("input admission rejected: %+v", inputReceipt)
	}
	inputDigest, err := submitInputDigest(input)
	if err != nil {
		t.Fatal(err)
	}
	if got := a.inbox.inputs[input.ID].digest; got != inputDigest || len(got) != 64 || strings.Contains(got, input.Text) {
		t.Fatalf("seen input index=%q, want canonical digest %q", got, inputDigest)
	}
	a.mu.Lock()
	a.turn.busy = false
	a.mu.Unlock()
}

func newLargeContextJournalRuntimeAgent(t *testing.T, provider llm.Provider) *Agent {
	t.Helper()
	root := t.TempDir()
	cfg := config.Default()
	cfg.Workspace = root
	cfg.SessionDir = filepath.Join(root, "sessions")
	cfg.Model = "request-journal-gate-model"
	cfg.BaseURL = "http://127.0.0.1:1/unreachable"
	cfg.PermissionMode = string(permissions.ModeAuto)
	cfg.MaxTurns = 2
	cfg.ContextWindow = 1_000_000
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

func TestAutomaticCompactionFailureIsSuppressedButManualRetries(t *testing.T) {
	provider := &formalCompletionProvider{fail: true}
	a := newJournalRuntimeAgent(t, provider)
	a.services.cfg.KeepAfterCompact = 4
	for i := 0; i < 7; i++ {
		if err := a.appendHistory(messages.Message{Role: messages.RoleUser, Content: fmt.Sprintf("compact entry %d", i)}); err != nil {
			t.Fatal(err)
		}
	}
	before := a.History()
	a.compact()
	if got := provider.requestsCount(); got != 1 {
		t.Fatalf("automatic compaction attempts=%d, want 1", got)
	}
	a.compact()
	if got := provider.requestsCount(); got != 1 {
		t.Fatalf("same-state automatic retry attempts=%d, want suppressed at 1", got)
	}
	a.mu.Lock()
	failureRecorded := a.lifecycle.compactFailure != nil
	a.mu.Unlock()
	if !failureRecorded {
		t.Fatal("automatic compaction failure was not recorded")
	}
	// The explicit/manual path bypasses the automatic suppression and still
	// leaves the original history untouched when the provider keeps failing.
	a.compactContext(context.Background())
	if got := provider.requestsCount(); got != 2 {
		t.Fatalf("manual compaction attempts=%d, want retry at 2", got)
	}
	if got := a.History(); !reflect.DeepEqual(got, before) {
		t.Fatalf("failed compaction changed history:\n got=%+v\nwant=%+v", got, before)
	}
}

type approvalResolutionBarrierStore struct {
	session.Store
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (s *approvalResolutionBarrierStore) Commit(cursor session.Cursor, batch session.Batch) (session.CommitResult, error) {
	result, err := s.Store.Commit(cursor, batch)
	for _, event := range batch.Events {
		if event.Type() == session.EventTypeApprovalResolved {
			s.once.Do(func() {
				close(s.entered)
				<-s.release
			})
			break
		}
	}
	return result, err
}

// TestApprovalTimeoutAndAllowCommitExactlyOneFact forces the timeout/user
// race at the durable-resolution boundary. Whichever path claims the
// resolution first must be the only path that commits ApprovalResolved.
func TestApprovalTimeoutAndAllowCommitExactlyOneFact(t *testing.T) {
	a := newRuntimeAgent(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p := a.persistenceHandle()
	a.mu.Lock()
	a.turn.turnCtx = ctx
	a.turn.turnCancel = cancel
	a.mu.Unlock()
	if p == nil {
		t.Fatal("session persistence missing")
	}
	backend := journalBackend(t, p)
	backend.mu.Lock()
	barrier := &approvalResolutionBarrierStore{Store: backend.store, entered: make(chan struct{}), release: make(chan struct{})}
	backend.store = barrier
	backend.mu.Unlock()

	tc := messages.ToolCall{ID: "approval-race-call", Name: "Bash", Arguments: map[string]any{"command": "echo safe"}}
	resultCh := make(chan struct {
		approved bool
		remember bool
	}, 1)
	go func() {
		approved, remember := a.requestApproval(tc, "race test")
		resultCh <- struct {
			approved bool
			remember bool
		}{approved: approved, remember: remember}
	}()

	var approval *protocol.ApprovalView
	deadline := time.After(3 * time.Second)
	for approval == nil {
		select {
		case event := <-watchTestEvents(t, a):
			if event.Kind == protocol.EventApprovalRequest && event.Approval != nil {
				approval = event.Approval
			}
		case <-deadline:
			t.Fatal("approval request was not published")
		}
	}
	commandResult := make(chan protocol.Receipt, 1)
	go func() {
		receipt, err := a.Submit(context.Background(), protocol.Command{
			ID:        "approval-race-command",
			SessionID: protocol.SessionID(a.SessionID()),
			Type:      protocol.CommandApproveTool,
			Approval:  &protocol.ApproveTool{ApprovalID: approval.ID, Approve: true},
		})
		if err != nil {
			t.Error(err)
		}
		commandResult <- receipt
	}()
	select {
	case <-barrier.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("approval resolution did not reach commit barrier")
	}
	// The command has claimed the resolution and is blocked in Commit. The
	// timeout path must wait for its answer instead of writing a cancel fact.
	cancel()
	close(barrier.release)
	select {
	case receipt := <-commandResult:
		if receipt.Rejected() {
			t.Fatalf("allow command rejected: %+v", receipt)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("allow command did not finish")
	}
	select {
	case outcome := <-resultCh:
		if !outcome.approved {
			t.Fatalf("approval result=%+v", outcome)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("approval waiter did not finish")
	}
	records, err := p.Read(session.Beginning)
	if err != nil {
		t.Fatal(err)
	}
	resolved := 0
	for _, record := range records {
		if record.Event.Type() == session.EventTypeApprovalResolved {
			resolved++
		}
	}
	if resolved != 1 {
		t.Fatalf("ApprovalResolved facts=%d, want exactly one", resolved)
	}
}

func TestProjectMemoryIgnoresSessionCache(t *testing.T) {
	a := newMemoryAgent(t)
	defer a.Close()
	if err := os.MkdirAll(filepath.Join(a.services.cfg.SessionDir, a.SessionID()+"-memory.md"), 0700); err != nil {
		t.Fatal(err)
	}
	store, err := projectMemoryStore(a.configSnapshot(), false)
	if err != nil {
		t.Fatal(err)
	}
	if entries, err := store.List(); err != nil || len(entries) != 0 {
		t.Fatalf("%v %v", entries, err)
	}
	if err := a.persistenceFailure(); err != nil {
		t.Fatal(err)
	}
}
