package main

import (
	"context"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"ccdp/internal/agent"
	"ccdp/internal/config"
	"ccdp/internal/protocol"
	"ccdp/internal/tui"
	tea "github.com/charmbracelet/bubbletea"
)

func TestShutdownTUIModelHandlesPointerReturnedByUpdate(t *testing.T) {
	model := tea.Model(tui.NewWithClient(nil, t.TempDir(), false))
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("/quit")})
	model, quit := model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if quit == nil {
		t.Fatal("/quit should return a quit command")
	}
	if _, ok := model.(*tui.Model); !ok {
		t.Fatalf("quit Update returned %T, want *tui.Model", model)
	}
	if agent, err := shutdownTUIModel(model); err != nil || agent != nil {
		t.Fatalf("pointer TUI shutdown returned agent=%v err=%v", agent, err)
	}
}

func TestReadBoundedFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "prompt.txt")
	if err := os.WriteFile(path, []byte("0123456789"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := readBoundedFile(path, 10); err != nil || string(got) != "0123456789" {
		t.Fatalf("readBoundedFile exact limit = %q, %v", got, err)
	}
	if _, err := readBoundedFile(path, 9); err == nil {
		t.Fatal("readBoundedFile accepted content above limit")
	}
	fifo := filepath.Join(t.TempDir(), "prompt.fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skipf("FIFO unavailable: %v", err)
	}
	started := time.Now()
	if _, err := readBoundedFile(fifo, 10); err == nil || !strings.Contains(err.Error(), "regular") {
		t.Fatalf("readBoundedFile FIFO error = %v, want regular-file rejection", err)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("FIFO check blocked for %s", elapsed)
	}
}

func TestApplyCLIOverridesUsesFlagPresenceForZeroFalseAndEmpty(t *testing.T) {
	fs := flag.NewFlagSet("ccdp-test", flag.ContinueOnError)
	maxTurns := fs.Int("max-turns", 0, "")
	debug := fs.Bool("debug", false, "")
	noPersist := fs.Bool("no-session-persistence", false, "")
	allowed := fs.String("allowedTools", "", "")
	prompt := fs.String("system-prompt", "", "")
	if err := fs.Parse([]string{"--max-turns=0", "--debug=false", "--no-session-persistence=false", "--allowedTools=", "--system-prompt="}); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.MaxTurns = 7

	cfg.Debug = true
	cfg.NoSessionPersistence = true
	cfg.AlwaysAllow = []string{"Bash:git status"}
	cfg.SystemPrompt = "from file"
	visited, err := applyCLIOverrides(&cfg, fs, map[string]any{
		"max-turns":              *maxTurns,
		"debug":                  *debug,
		"no-session-persistence": *noPersist,
		"allowedTools":           *allowed,
		"system-prompt":          *prompt,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"max-turns", "debug", "no-session-persistence", "allowedTools", "system-prompt"} {
		if !visited[name] {
			t.Fatalf("flag %q was not recorded as visited", name)
		}
	}
	if cfg.MaxTurns != 0 || cfg.Debug || cfg.NoSessionPersistence || len(cfg.AlwaysAllow) != 0 || cfg.SystemPrompt != "" {
		t.Fatalf("explicit zero/false/empty values were not applied: %+v", cfg)
	}
	for _, field := range []string{"max_turns", "debug", "no_session_persistence", "always_allow", "system_prompt"} {
		if cfg.SourceOf(field) != config.SourceCLI || !cfg.IsExplicit(field) {
			t.Fatalf("field %q provenance = %+v", field, cfg.SourceReport().Fields[field])
		}
	}

	// A fresh FlagSet with no visited flags must not overwrite file/env values
	// merely because its defaults happen to be zero or false.
	untouched := config.Default()
	untouched.MaxTurns = 7
	untouched.Debug = true
	if _, err := applyCLIOverrides(&untouched, flag.NewFlagSet("empty", flag.ContinueOnError), map[string]any{}); err != nil {
		t.Fatal(err)
	}
	if untouched.MaxTurns != 7 || !untouched.Debug || untouched.SourceOf("max_turns") == config.SourceCLI {
		t.Fatalf("unvisited flags changed config: %+v", untouched)
	}
}

func newMainLifecycleAgent(t *testing.T, root string) *agent.Agent {
	t.Helper()
	cfg := config.Default()
	cfg.Workspace = root
	cfg.SessionDir = filepath.Join(root, "sessions")
	cfg.APIKey = "test-key"
	cfg.BaseURL = "http://127.0.0.1:1"
	ag, err := agent.New(&cfg)
	if err != nil {
		t.Fatal(err)
	}
	return ag
}

func waitMainAgentClosed(t *testing.T, ag *agent.Agent) {
	t.Helper()
	select {
	case <-ag.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("agent was not closed during TUI shutdown")
	}
}

func TestResumeThenQuitShutsDownCurrentAgent(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", filepath.Join(root, "home"))
	if err := os.MkdirAll(filepath.Join(root, "home"), 0o700); err != nil {
		t.Fatal(err)
	}
	source := newMainLifecycleAgent(t, root)
	defer source.Close()
	target := newMainLifecycleAgent(t, root)
	targetID := target.SessionID()
	if err := target.CloseContext(context.Background()); err != nil {
		t.Fatal(err)
	}

	var model tea.Model = tui.NewWithResume(source, false)
	model, _ = model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("/resume " + targetID)})
	model, open := model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if open == nil {
		t.Fatal("/resume did not schedule independent session open")
	}
	opened, _ := model.Update(open())
	var current *agent.Agent
	switch value := opened.(type) {
	case tui.Model:
		current = value.CurrentAgent()
	case *tui.Model:
		if value != nil {
			current = value.CurrentAgent()
		}
	}
	if current == nil || current.SessionID() != targetID {
		t.Fatalf("resume selected current agent=%v, want %q", current, targetID)
	}
	returned, err := shutdownTUIModel(opened)
	if err != nil || returned != current {
		t.Fatalf("shutdown returned agent=%v err=%v, want resumed agent %p", returned, err, current)
	}
	if err := returned.CloseContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitMainAgentClosed(t, returned)
	waitMainAgentClosed(t, source)
}

func TestGenerationCLIOverrides(t *testing.T) {
	fs := flag.NewFlagSet("generation", flag.ContinueOnError)
	effort := fs.String("effort", "", "")
	verbosity := fs.String("verbosity", "", "")
	if err := fs.Parse([]string{"--effort=high", "--verbosity="}); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.Verbosity = "low"
	if _, err := applyCLIOverrides(&cfg, fs, map[string]any{"effort": *effort, "verbosity": *verbosity}); err != nil {
		t.Fatal(err)
	}
	if cfg.ReasoningEffort != "high" || cfg.Verbosity != "" {
		t.Fatal("generation CLI presence not honored")
	}
}

func TestHeadlessQuestionSnapshotAndEventCancelOnce(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	client := &headlessTestClient{snapshot: headlessTestSnapshot()}
	watch := &headlessWatch{client: client}
	if err := watch.open(ctx); err != nil {
		t.Fatal(err)
	}
	defer watch.close()
	question := &protocol.QuestionRequest{ID: "q"}
	snapshot := client.snapshot
	snapshot.Question = question
	client.publish(protocol.Update{Type: protocol.UpdateState, State: statePointer(snapshot)})
	client.publish(protocol.Update{Type: protocol.UpdateStream, Event: &protocol.EventView{Kind: protocol.EventQuestionRequest, Question: question}})
	client.publish(protocol.Update{Type: protocol.UpdateStream, Event: &protocol.EventView{Kind: protocol.EventTurnDone}})
	if err := consumeHeadlessTurn(ctx, ctx, watch, snapshot.SessionID, outText, &turnSink{}, 0, client); err != nil {
		t.Fatal(err)
	}
	client.mu.Lock()
	defer client.mu.Unlock()
	if len(client.commands) != 1 || client.commands[0].Type != protocol.CommandAnswerQuestion || !client.commands[0].Answer.Cancelled {
		t.Fatalf("headless answer commands: %+v", client.commands)
	}
}

func statePointer(v protocol.SessionView) *protocol.SessionState { s := v.State(); return &s }

type delayedWatchClient struct {
	headlessTestClient
	release chan struct{}
	late    *headlessTestSubscription
}

func (c *delayedWatchClient) Watch(context.Context, protocol.Cursor) (protocol.Subscription, error) {
	<-c.release
	return c.late, nil
}

func TestHeadlessWatchDeadlineDoesNotJoinUnresponsiveConstructor(t *testing.T) {
	client := &delayedWatchClient{release: make(chan struct{}), late: &headlessTestSubscription{ch: make(chan protocol.Update, 1)}}
	watch := &headlessWatch{client: client}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	returned := make(chan error, 1)
	go func() { returned <- watch.openWithDeadline(context.Background(), ctx) }()
	select {
	case err := <-returned:
		if err == nil {
			t.Fatal("expected startup timeout")
		}
	case <-time.After(300 * time.Millisecond):
		close(client.release)
		t.Fatal("timeout blocked joining Watch")
	}
	close(client.release)
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		client.late.mu.Lock()
		closed := client.late.closed
		client.late.mu.Unlock()
		if closed {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("late subscription was not closed")
}
