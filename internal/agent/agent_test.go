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

func changeSettingsForTest(t *testing.T, a *Agent, workspace string) {
	t.Helper()
	cmd := protocol.Command{ID: protocol.CommandID(newSessionID()), SessionID: protocol.SessionID(a.SessionID()),
		Type: protocol.CommandReloadSettings, Reload: &protocol.ReloadCommand{}}
	if workspace != "" {
		cmd.Type, cmd.Reload = protocol.CommandSetWorkspace, nil
		cmd.Workspace = &protocol.WorkspaceCommand{Path: workspace}
	}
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
	parts, _, hasImage, err := ag.imageContentPartsForMessage(messages.Message{
		Role:             messages.RoleUser,
		Content:          text,
		ImagesFrozen:     true,
		ImageAttachments: attachments,
	}, maxAttachmentBytes)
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
		{[]string{"gh", "pr", "view", "--json", "url"}, true},
		{[]string{"gh", "pr", "merge", "123"}, false},
	}
	for _, tc := range cases {
		if got := externalCommandReadOnly(tc.argv); got != tc.want {
			t.Errorf("externalCommandReadOnly(%q) = %v, want %v", tc.argv, got, tc.want)
		}
	}
}

func TestExternalCommandFailureExplainsGitStatus(t *testing.T) {
	if got := externalCommandFailure("git", 129,
		"warning: Not a git repository. Use --no-index to compare two paths outside a working tree\nusage: git diff --no-index").Error(); got != "git failed: workspace is not a git repository" {
		t.Fatalf("not-a-repository message = %q", got)
	}
	if got := externalCommandFailure("git", 128, "fatal: bad revision").Error(); got != "git exited with status 128: fatal: bad revision" {
		t.Fatalf("reason passthrough = %q", got)
	}
	if got := externalCommandFailure("gh", 1, "").Error(); got != "gh exited with status 1" {
		t.Fatalf("empty-output message = %q", got)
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
	req := ag.buildRequestFromConfig(frozen, ag.currentSandbox().Snapshot(), "openai-test", "test", nil, nil)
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
	req = ag.buildRequestFromConfig(restored, ag.currentSandbox().Snapshot(), "openai-test", "test", nil, nil)
	body, _ := json.Marshal(req)
	if req.ReasoningEffort != config.DefaultReasoningEffort {
		t.Fatalf("reset effort = %q, want built-in default %q", req.ReasoningEffort, config.DefaultReasoningEffort)
	}
	if strings.Contains(string(body), "verbosity") {
		t.Fatalf("verbosity must stay omitted when unset: %s", body)
	}
	restored.ReasoningEffort = "none"
	req = ag.buildRequestFromConfig(restored, ag.currentSandbox().Snapshot(), "deepseek-test", "test", []messages.Message{{Role: messages.RoleAssistant, Content: "ok", ReasoningContent: "reason"}}, nil)
	if req.Thinking == nil || req.Thinking.Type != "disabled" || req.ReasoningEffort != "" {
		t.Fatal("DeepSeek none must disable thinking")
	}
}
