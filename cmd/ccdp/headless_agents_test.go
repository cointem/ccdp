package main

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"ccdp/internal/agent"
	"ccdp/internal/config"
	"ccdp/internal/llm"
	"ccdp/internal/plugin"
	"ccdp/internal/protocol"
)

type backgroundTestProvider struct {
	release chan struct{}
	once    sync.Once
}

func (*backgroundTestProvider) Name() string { return "background-test" }
func (p *backgroundTestProvider) Stream(ctx context.Context, req llm.CompletionRequest, delta func(string)) (llm.StreamResult, error) {
	var latest string
	var toolResult bool
	for _, m := range req.Messages {
		if m.Role == "user" && !strings.HasPrefix(fmt.Sprint(m.Content), "<runtime_context ") {
			latest, _ = m.Content.(string)
		}
		if m.Role == "tool" {
			toolResult = true
		}
	}
	if strings.Contains(latest, `"kind":"final_result"`) {
		delta("all finished")
		return llm.StreamResult{Text: "all finished", FinishReason: "stop"}, nil
	}
	if latest == "child prompt" {
		select {
		case <-p.release:
		case <-ctx.Done():
			return llm.StreamResult{}, ctx.Err()
		}
		delta("child done")
		return llm.StreamResult{Text: "child done", FinishReason: "stop"}, nil
	}
	if !toolResult {
		return llm.StreamResult{ToolCalls: []llm.ToolCall{{ID: "delegate", Type: "function", Function: llm.Function{Name: "SpawnAgent", Arguments: `{"task":"child prompt"}`}}}, FinishReason: "tool_calls"}, nil
	}
	delta("main returned early")
	p.once.Do(func() { close(p.release) })
	return llm.StreamResult{Text: "main returned early", FinishReason: "stop"}, nil
}

func TestHeadlessWaitsForBackgroundDeliveryAndEmitsTypedChildEvents(t *testing.T) {
	for _, format := range []outputFormat{outText, outStreamJSON} {
		t.Run(string(format), func(t *testing.T) {
			p := &backgroundTestProvider{release: make(chan struct{})}
			cfg := config.Default()
			cfg.Workspace = t.TempDir()
			cfg.SessionDir = filepath.Join(cfg.Workspace, "sessions")
			cfg.Model = "background-model"
			cfg.PermissionMode = "auto"
			cfg.EnableProjectMemory = false
			registry := plugin.NewModelRegistry()
			registry.Register(p)
			registry.Route(cfg.Model, p.Name())
			a, err := agent.NewWithOptions(&cfg, agent.Options{EffectiveConfigFrozen: true, ProviderRegistry: registry})
			if err != nil {
				t.Fatal(err)
			}
			defer a.Close()
			out, code := captureHeadlessStdout(t, func() int {
				return runHeadlessClient(protocolOnlyClient{SessionClient: a}, []string{"parent prompt"}, format, 10)
			})
			if code != 0 || !strings.Contains(out, "all finished") {
				t.Fatalf("background task exited early: code=%d %s", code, out)
			}
			if format == outStreamJSON && (!strings.Contains(out, `"type":"child_update"`) || !strings.Contains(out, `"parent_call_id":"delegate"`) || !strings.Contains(out, "child done")) {
				t.Fatalf("missing typed child stream: %s", out)
			}
		})
	}
}

// Embedding only the public interface deliberately hides Agent.Sessions.
type protocolOnlyClient struct{ protocol.SessionClient }

type headlessChildDirectory struct {
	protocol.SessionDirectory
	rows   []protocol.ChildSession
	owners map[protocol.SessionID]*headlessTestClient
}

func (d *headlessChildDirectory) ListChildren(context.Context) ([]protocol.ChildSession, error) {
	return d.rows, nil
}
func (d *headlessChildDirectory) OpenReader(_ context.Context, id protocol.SessionID) (protocol.SessionClient, error) {
	return d.owners[id], nil
}

type headlessDirectoryClient struct {
	headlessTestClient
	directory *headlessChildDirectory
}

func (c *headlessDirectoryClient) Sessions() protocol.SessionDirectory { return c.directory }

func TestHeadlessChildInteractionsRouteToOwnerAndRecoverFromDirectory(t *testing.T) {
	child := protocol.ChildSession{SessionID: "child", Run: protocol.RunView{Status: "waiting_question"}}
	child.Question = &protocol.QuestionRequest{ID: "pending"}
	owner := &headlessTestClient{}
	root := &headlessDirectoryClient{directory: &headlessChildDirectory{rows: []protocol.ChildSession{child}, owners: map[protocol.SessionID]*headlessTestClient{"child": owner}}}
	w := &headlessWatch{}
	if err := w.childSnapshotDecisions(context.Background(), root, outJSON); err != nil {
		t.Fatal(err)
	}
	if err := w.childDecision(context.Background(), root, child, outJSON); err != nil {
		t.Fatal(err)
	}
	if len(root.commands) != 0 || len(owner.commands) != 1 || owner.commands[0].SessionID != "child" {
		t.Fatalf("decision ownership/dedup: root=%+v child=%+v", root.commands, owner.commands)
	}
	cmd := owner.commands[0]
	if cmd.Answer == nil || !cmd.Answer.Cancelled {
		t.Fatalf("question: %+v", cmd)
	}
}

func TestHeadlessFailedOwnerSnapshotTerminatesWithActiveChild(t *testing.T) {
	for _, resync := range []bool{false, true} {
		t.Run(map[bool]string{false: "snapshot", true: "resync"}[resync], func(t *testing.T) {
			client := &headlessTestClient{snapshot: protocol.SessionView{SessionID: "root", OutstandingWork: 1, LastTurn: &protocol.TurnOutcome{TurnID: "failed", Status: protocol.TurnFailed, Error: "original provider failure"}}}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			w := &headlessWatch{client: client}
			if resync {
				old := &headlessTestSubscription{ch: make(chan protocol.Update, 1)}
				old.send(protocol.Update{Type: protocol.UpdateResyncRequired})
				w.sub = old
			} else if err := w.open(ctx); err != nil {
				t.Fatal(err)
			}
			defer w.close()
			err := consumeHeadlessTurn(ctx, ctx, w, "root", outJSON, &turnSink{}, 0, client)
			if err == nil || !strings.Contains(err.Error(), "original provider failure") {
				t.Fatalf("owner error replaced: %v", err)
			}
			if len(client.commands) != 1 || client.commands[0].Type != protocol.CommandStop {
				t.Fatalf("cleanup commands: %+v", client.commands)
			}
		})
	}
}

type reviewFailWithChildProvider struct{}

func (*reviewFailWithChildProvider) Name() string { return "review-fail-child" }
func (*reviewFailWithChildProvider) Stream(ctx context.Context, req llm.CompletionRequest, _ func(string)) (llm.StreamResult, error) {
	var latest string
	var toolResult bool
	for _, m := range req.Messages {
		if m.Role == "user" && !strings.HasPrefix(fmt.Sprint(m.Content), "<runtime_context ") {
			latest, _ = m.Content.(string)
		}
		if m.Role == "tool" {
			toolResult = true
		}
	}
	if latest == "child waits" {
		<-ctx.Done()
		return llm.StreamResult{}, ctx.Err()
	}
	if !toolResult {
		return llm.StreamResult{ToolCalls: []llm.ToolCall{{ID: "delegate", Type: "function", Function: llm.Function{Name: "SpawnAgent", Arguments: `{"task":"child waits"}`}}}, FinishReason: "tool_calls"}, nil
	}
	return llm.StreamResult{}, errors.New("terminal provider failure")
}
func TestReviewHeadlessFailureWithChildReturnsFailure(t *testing.T) {
	cfg := config.Default()
	cfg.Workspace = t.TempDir()
	cfg.SessionDir = filepath.Join(cfg.Workspace, "sessions")
	cfg.Model = "review-headless"
	cfg.PermissionMode = "auto"
	cfg.EnableProjectMemory = false
	p := &reviewFailWithChildProvider{}
	r := plugin.NewModelRegistry()
	r.Register(p)
	r.Route(cfg.Model, p.Name())
	a, err := agent.NewWithOptions(&cfg, agent.Options{EffectiveConfigFrozen: true, ProviderRegistry: r})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	out, code := captureHeadlessStdout(t, func() int {
		return runHeadlessClient(protocolOnlyClient{SessionClient: a}, []string{"parent"}, outJSON, 10)
	})
	snapshot, _ := a.Snapshot(context.Background())
	t.Logf("settled parent=%+v pending=%d outstanding=%d", snapshot.LastTurn, len(snapshot.PendingInputs), snapshot.OutstandingWork)
	if snapshot.LastTurn == nil || snapshot.LastTurn.Status != protocol.TurnFailed {
		t.Fatalf("expected settled failed parent: %+v", snapshot.LastTurn)
	}
	if code != 1 || !strings.Contains(out, "terminal provider failure") {
		t.Fatalf("expected prompt provider failure, got code=%d output=%s", code, out)
	}
}
