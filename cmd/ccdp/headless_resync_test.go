package main

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"ccdp/internal/agent"
	"ccdp/internal/config"
	"ccdp/internal/llm"
	"ccdp/internal/plugin"
	"ccdp/internal/protocol"
)

type streamLossProvider struct {
	text  string
	chunk int
}

func (*streamLossProvider) Name() string { return "audit-large" }
func (p *streamLossProvider) Stream(ctx context.Context, r llm.CompletionRequest, delta func(string)) (llm.StreamResult, error) {
	for start := 0; start < len(p.text); start += p.chunk {
		end := min(len(p.text), start+p.chunk)
		delta(p.text[start:end])
	}
	return llm.StreamResult{Text: p.text, FinishReason: "stop", PromptTokens: 1, CompletionTok: 1}, nil
}
func TestHeadlessStreamQueueLossRecovery(t *testing.T) {
	for _, format := range []outputFormat{outText, outJSON, outStreamJSON} {
		for _, chunk := range []int{1024, 400000} {
			t.Run(fmt.Sprintf("%s/chunk-%d", format, chunk), func(t *testing.T) {
				size := 300000
				cfg := config.Default()
				cfg.Workspace = t.TempDir()
				cfg.NoSessionPersistence = true
				cfg.EnableProjectMemory = false
				cfg.Model = "audit-model"
				p := &streamLossProvider{chunk: chunk, text: "MISSING-PREFIX-" + strings.Repeat("x", size)}
				r := plugin.NewModelRegistry()
				r.Register(p)
				r.Route(cfg.Model, p.Name())
				a, err := agent.NewWithOptions(&cfg, agent.Options{EffectiveConfigFrozen: true, ProviderRegistry: r})
				if err != nil {
					t.Fatal(err)
				}
				defer a.Close()
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				w := &headlessWatch{client: a}
				if err := w.open(ctx); err != nil {
					t.Fatal(err)
				}
				defer w.close()
				if _, err := w.next(ctx); err != nil {
					t.Fatal(err)
				}
				cmd := protocol.NewSubmitInput("audit-cmd", w.snapshot.SessionID, "audit-input", "respond", protocol.InputSteer)
				receipt, err := a.Submit(ctx, cmd)
				if err != nil || receipt.Rejected() {
					t.Fatalf("submit=%+v err=%v", receipt, err)
				}
				s := turnSink{historyAnchor: protocol.InputMessageID("audit-input")}
				err = consumeHeadlessTurn(ctx, ctx, w, w.snapshot.SessionID, format, &s, 0, a)
				if format == outStreamJSON {
					// A slow/race-instrumented run may flush between the
					// small callbacks. Success is valid only if none was lost.
					if chunk == 1024 && err == nil && s.text.String() == p.text {
						return
					}
					if err == nil || !strings.Contains(err.Error(), "resynchronized") {
						t.Fatalf("lost stream reported success: %v", err)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				final, err := a.Snapshot(ctx)
				if err != nil {
					t.Fatal(err)
				}
				durable := latestAssistant(final.History, 0)
				if durable != p.text {
					t.Fatalf("fixture did not commit full response: %d", len(durable))
				}
				if s.text.String() != p.text {
					t.Fatalf("success lost text: got=%d want=%d prefix=%t resync=%v", s.text.Len(), len(p.text), strings.HasPrefix(s.text.String(), "MISSING-PREFIX-"), s.resynchronized)
				}
			})
		}
	}
}

type completedResyncClient struct {
	*headlessTestClient
	recovered protocol.SessionView
	final     protocol.SessionView
	snapshots int
}

func (c *completedResyncClient) Snapshot(context.Context) (protocol.SessionView, error) {
	c.snapshots++
	return c.final, nil
}
func (c *completedResyncClient) Watch(context.Context, protocol.Cursor) (protocol.Subscription, error) {
	sub := &headlessTestSubscription{ch: make(chan protocol.Update, 8)}
	sub.send(protocol.Update{Type: protocol.UpdateSnapshot, Snapshot: &c.recovered})
	return sub, nil
}
func TestHeadlessCompletedResyncDoesNotReadSecondSnapshot(t *testing.T) {
	recovered := protocol.SessionView{SessionID: "session", Phase: protocol.PhaseIdle, History: []protocol.MessageView{
		{ID: "old", Role: "assistant", Content: "old"},
		{ID: "input", Role: "user", Content: "question"},
		{ID: "answer", Role: "assistant", Content: "complete answer"},
	}}
	final := recovered
	final.History = []protocol.MessageView{{ID: "compacted", Role: "user", Content: "summary"}, {ID: "answer", Role: "assistant", Content: "complete answer"}}
	client := &completedResyncClient{headlessTestClient: &headlessTestClient{}, recovered: recovered, final: final}
	sub := &headlessTestSubscription{ch: make(chan protocol.Update, 8)}
	sub.send(protocol.Update{Type: protocol.UpdateResyncRequired})
	watch := &headlessWatch{client: client, sub: sub}
	defer watch.close()
	sink := turnSink{historyAnchor: "input"}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	err := consumeHeadlessTurn(ctx, ctx, watch, "session", outText, &sink, 1, client)
	if err != nil || sink.text.String() != "complete answer" || client.snapshots != 0 {
		t.Fatalf("unexpected result: text=%q err=%v snapshots=%d", sink.text.String(), err, client.snapshots)
	}

}

type resyncOutputClient struct {
	*headlessTestClient
	final protocol.SessionView
}

func (c *resyncOutputClient) Snapshot(context.Context) (protocol.SessionView, error) {
	return c.final, nil
}

func (c *resyncOutputClient) Watch(context.Context, protocol.Cursor) (protocol.Subscription, error) {
	sub := &headlessTestSubscription{ch: make(chan protocol.Update, 8)}
	// A busy reconnect exposes only a bounded transcript tail. The full
	// committed answer becomes available in Snapshot at the end of the turn.
	initial := protocol.SessionView{SessionID: "session", Busy: true, Phase: protocol.PhaseStreaming,
		Transcript: []protocol.TranscriptItem{{ID: "live", Kind: "assistant", Text: "bounded preview tail", Truncated: true}}}
	sub.send(protocol.Update{Type: protocol.UpdateSnapshot, Snapshot: &initial})
	sub.send(protocol.Update{Type: protocol.UpdateStream, Event: &protocol.EventView{
		SessionID: "session", Kind: protocol.EventStream, Text: "-tail",
	}})
	state := c.final.State()
	sub.send(protocol.Update{Type: protocol.UpdateState, State: &state})
	sub.send(protocol.Update{Type: protocol.UpdateStream, Event: &protocol.EventView{
		SessionID: "session", Kind: protocol.EventTurnDone, TurnID: "turn-1",
	}})
	return sub, nil
}

func TestHeadlessResyncRestoresFullCommittedOutput(t *testing.T) {
	for _, format := range []outputFormat{outText, outJSON, outStreamJSON} {
		t.Run(string(format), func(t *testing.T) {
			for _, missingAnchor := range []bool{false, true} {
				answer := "prefix-" + strings.Repeat("missed text ", 8000) + "-tail"
				final := protocol.SessionView{SessionID: "session", Phase: protocol.PhaseIdle,
					LastTurn: &protocol.TurnOutcome{TurnID: "turn-1", Status: protocol.TurnSucceeded},
					History: []protocol.MessageView{
						{ID: "old-answer", Role: "assistant", Content: "old answer must not reappear"},
						{ID: "input", Role: "user", Content: "new request"},
						{ID: "intermediate", Role: "assistant", Content: "before tool\n"},
						{ID: "answer", Role: "assistant", Content: answer},
					}}
				if missingAnchor {
					final.History[1].ID = "compacted"
				}
				client := &resyncOutputClient{headlessTestClient: &headlessTestClient{}, final: final}
				sub := &headlessTestSubscription{ch: make(chan protocol.Update, 8)}
				sub.send(protocol.Update{Type: protocol.UpdateStream, Event: &protocol.EventView{
					SessionID: "session", Kind: protocol.EventStream, Text: "prefix",
				}})
				sub.send(protocol.Update{Type: protocol.UpdateResyncRequired})
				watch := &headlessWatch{client: client, sub: sub}
				sink := turnSink{historyAnchor: "input"}
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				err := consumeHeadlessTurn(ctx, ctx, watch, "session", format, &sink, 1, client)
				cancel()
				watch.close()
				if format == outStreamJSON {
					if err == nil || !strings.Contains(err.Error(), "stream resynchronized") {
						t.Fatalf("stream-json lost its explicit resync error: %v", err)
					}
					continue
				}
				if missingAnchor {
					if err == nil || !strings.Contains(err.Error(), "history boundary") {
						t.Fatalf("missing input boundary returned incomplete success: %v", err)
					}
					continue
				}
				if err != nil || sink.text.String() != "before tool\n"+answer {
					t.Fatalf("resync result err=%v bytes=%d want=%d", err, sink.text.Len(), len("before tool\n"+answer))
				}
			}
		})
	}
}
