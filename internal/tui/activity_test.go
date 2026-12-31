package tui

import (
	"context"
	"strings"
	"testing"
	"time"

	"ccdp/internal/protocol"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

func TestRunningAnimationChangesOnlyMarkers(t *testing.T) {
	for _, phase := range []ActivityPhase{ActivityPreparing, ActivityWaitingResponse, ActivityStreaming, ActivityRunningTool, ActivityIdle} {
		t.Run(string(phase), func(t *testing.T) {
			m := astraModel(t, 80, 24)
			m.busy = true
			m.activity = Activity{Phase: phase}
			m.items = []historyCell{{kind: "thinking", status: "streaming", text: "live content"}, {kind: "tool", toolID: "run", toolName: "Bash", status: "running", text: "working"}}
			m.layout()
			before := stripANSI(m.View())
			h, offset := m.viewport.Height, m.viewport.YOffset
			next, _ := m.Update(m.spinner.Tick())
			m = modelValue(t, next)
			after := stripANSI(m.View())
			if before == after {
				t.Fatal("running frame did not animate")
			}
			if lipgloss.Height(before) != lipgloss.Height(after) || lipgloss.Width(before) != lipgloss.Width(after) || m.viewport.Height != h || m.viewport.YOffset != offset {
				t.Fatal("animation changed geometry")
			}
			for _, text := range []string{"Thinking…", "live content", "Running", "working"} {
				if !strings.Contains(after, text) {
					t.Fatalf("animation changed content %q", text)
				}
			}
		})
	}
}

func TestSettledAndDecisionStatesDoNotAnimate(t *testing.T) {
	for _, phase := range []ActivityPhase{ActivityCompleted, ActivityFailed, ActivityCancelled, ActivityWaitingApproval, ActivityWaitingQuestion} {
		m := astraModel(t, 80, 24)
		m.activity = Activity{Phase: phase}
		if m.animateWork() {
			t.Fatalf("%s should be static", phase)
		}
		before := m.renderStatus()
		m.spinner, _ = m.spinner.Update(m.spinner.Tick())
		if before != m.renderStatus() {
			t.Fatalf("%s animated", phase)
		}
	}
}

// runSlash executes the tea.Cmd returned by runCommand so the underlying
// client.Submit closure runs synchronously against the recording client.
func runSlash(t *testing.T, m *Model, text string) {
	t.Helper()
	_, cmd := m.runCommand(text)
	if cmd == nil {
		return
	}
	if msg := cmd(); msg != nil {
		if _, isErr := msg.(commandErrorMsg); isErr {
			t.Fatalf("%s produced an error msg: %+v", text, msg)
		}
	}
}

// TestBusyModeCommandSubmitsWithoutRevision is the regression probe for
// "switching /mode while the agent is busy does nothing". It drives the real
// runCommand path with m.busy=true and a nonzero (stale-prone) snapshot revision,
// and asserts the permission command actually reaches the client with NO
// optimistic-revision stamp, which previously produced a stale_revision rejection
// during an active turn.
func TestBusyModeCommandSubmitsWithoutRevision(t *testing.T) {
	m := NewWithClient(nil, "/workspace", false)
	t.Cleanup(m.watchCancel)
	m.hasSnapshot = true
	m.snapshot = protocol.SessionView{
		SessionID: protocol.SessionID(m.sessionID),
		Revision:  protocol.Revision{LogSeq: 60},
		Settings: protocol.SettingsSnapshot{
			Model:      protocol.ModelBinding{Model: "deepseek-chat"},
			Permission: protocol.PermissionPolicy{Mode: "manual"},
		},
	}
	rec := &recordingClient{snapshot: m.snapshot}
	m.client = rec
	m.busy = true

	runSlash(t, &m, "/mode auto")

	var found *protocol.Command
	for i := range rec.submits {
		if rec.submits[i].Type == protocol.CommandSetPermissionPolicy {
			found = &rec.submits[i]
		}
	}
	if found == nil {
		t.Fatalf("no CommandSetPermissionPolicy submitted while busy; submits=%+v", rec.submits)
	}
	if found.ExpectedRevision != 0 {
		t.Fatalf("busy settings command carries ExpectedRevision=%d; want 0", found.ExpectedRevision)
	}
}

// TestBusyModeSelectorActionSubmits drives the selector confirm path (the flow a
// mouse/keyboard user hits after opening /mode with no args) while busy.
func TestBusyModeSelectorActionSubmits(t *testing.T) {
	m := NewWithClient(nil, "/workspace", false)
	t.Cleanup(m.watchCancel)
	m.hasSnapshot = true
	m.snapshot = protocol.SessionView{
		SessionID: protocol.SessionID(m.sessionID),
		Revision:  protocol.Revision{LogSeq: 60},
		Settings:  protocol.SettingsSnapshot{Permission: protocol.PermissionPolicy{Mode: "manual"}},
	}
	rec := &recordingClient{snapshot: m.snapshot}
	m.client = rec
	m.busy = true

	if cmd := m.executeSelectorAction(selectorAction{Kind: selectorMode}, "auto"); cmd != nil {
		_ = cmd()
	}
	var found *protocol.Command
	for i := range rec.submits {
		if rec.submits[i].Type == protocol.CommandSetPermissionPolicy {
			found = &rec.submits[i]
		}
	}
	if found == nil || found.ExpectedRevision != 0 {
		t.Fatalf("selector mode while busy: found=%+v submits=%+v", found, rec.submits)
	}
}

func TestQuietExecutionIsNotUnresponsive(t *testing.T) {
	for _, phase := range []ActivityPhase{ActivityWaitingAgents, ActivityRunningTool, ActivityWaitingApproval, ActivityWaitingQuestion, ActivityCompacting, ActivityStopping} {
		m := astraModel(t, 100, 24)
		m.busy = true
		m.activity = Activity{Phase: phase, UpdatedAt: now().Add(-time.Minute)}
		if m.turnStalled() || strings.Contains(m.renderStatus(), "无响应") {
			t.Fatalf("normal quiet phase mislabeled: %s", phase)
		}
	}
	m := astraModel(t, 100, 24)
	m.busy = true
	m.activity = Activity{Phase: ActivityStreaming, UpdatedAt: now().Add(-time.Minute)}
	m.items = []historyCell{{kind: "tool", toolName: "SpawnAgent", status: "running"}}
	if m.turnStalled() {
		t.Fatal("active tool mislabeled")
	}
	m.items = nil
	m.routing = &sessionRouting{rootID: m.sessionID, rows: []protocol.ChildSession{{ParentSessionID: protocol.SessionID(m.sessionID), Run: protocol.RunView{Status: "running"}}}}
	if m.turnStalled() {
		t.Fatal("active child mislabeled")
	}
	m.routing = nil
	if got := m.renderStatus(); !strings.Contains(got, "等待模型响应") || strings.Contains(got, "无响应") {
		t.Fatalf("wrong model silence hint: %s", got)
	}
	m.activity.UpdatedAt = now().Add(-7 * time.Second)
	if m.turnStalled() {
		t.Fatal("normal first-token delay mislabeled")
	}
}

func TestUnchangedSnapshotDoesNotResetModelSilence(t *testing.T) {
	m := astraModel(t, 100, 24)
	s := m.snapshot
	s.Busy = true
	s.Phase = protocol.PhaseStreaming
	s.Transcript = []protocol.TranscriptItem{{ID: "thought", Kind: "thinking", Status: "streaming", Text: "partial"}}
	m.applySnapshot(s)
	past := now().Add(-time.Minute)
	m.activity.UpdatedAt = past
	m.applySnapshot(s)
	if !m.activity.UpdatedAt.Equal(past) || !m.turnStalled() {
		t.Fatal("unchanged snapshot hid model silence")
	}
	s.Transcript = append([]protocol.TranscriptItem(nil), s.Transcript...)
	s.Transcript[0].Text += " new output"
	m.applySnapshot(s)
	if m.turnStalled() {
		t.Fatal("new output did not reset silence")
	}
}

func TestWaitingAgentsStatusSurvivesSnapshotAndResumes(t *testing.T) {
	m := astraModel(t, 120, 24)
	view := protocol.SessionView{SessionID: protocol.SessionID(m.sessionID), Busy: true,
		Phase: protocol.PhaseWaitingAgents, WorkStartedAt: now().Add(-23 * time.Second)}
	m.applySnapshot(view)
	m.activity.UpdatedAt = now().Add(-time.Minute)
	m.applySnapshot(view)
	status := sanitizeANSI(m.renderStatus())
	if !strings.Contains(status, "等待子任务 · 本轮 23s") || strings.Contains(status, "准备请求") || strings.Contains(status, "等待模型响应") {
		t.Fatalf("incorrect waiting status after resync: %s", status)
	}
	if m.turnStalled() {
		t.Fatal("child wait reported as stalled model")
	}
	for _, phase := range []protocol.RuntimePhase{protocol.PhasePreparing, protocol.PhaseStreaming, protocol.PhaseStopping, protocol.PhaseIdle} {
		view.Phase = phase
		view.Busy = phase != protocol.PhaseIdle
		m.applySnapshot(view)
		if strings.Contains(m.renderStatus(), "等待子任务") {
			t.Fatalf("waiting status survived %s", phase)
		}
	}
}

func TestTurnDurationRendersBelowFinalAnswer(t *testing.T) {
	m := astraModel(t, 80, 24)
	m.applyTranscript([]protocol.TranscriptItem{
		{ID: "answer-1", Kind: "assistant", TurnID: "turn-1", Text: "The work is done.", Status: "completed"},
		{ID: "turn-summary:turn-1", Kind: "turn_summary", TurnID: "turn-1", Status: "success", DurationMs: 155_000},
	})
	m.turnDone = true
	m.layout()
	frame := ansi.Strip(m.View())
	answer := strings.Index(frame, "The work is done.")
	duration := strings.Index(frame, "· 运行结束 · 用时 2m 35s")
	if answer < 0 || duration <= answer {
		t.Fatalf("turn duration was not shown below the final answer:\n%s", frame)
	}
	if transcriptGap("assistant", "turn_summary") {
		t.Fatal("turn duration should sit directly below the final answer")
	}
}

func TestTurnDurationShowsFailureAndCancellation(t *testing.T) {
	for _, tc := range []struct{ outcome, label string }{
		{"error", "失败"},
		{"cancelled", "已停止"},
	} {
		cell := projectTranscriptCell(protocol.TranscriptItem{Kind: "turn_summary", Status: tc.outcome, DurationMs: 4_000})
		if !strings.Contains(ansi.Strip(renderItemWidth(&cell, 80)), tc.label+" · 用时 4s") {
			t.Fatalf("%s duration cell = %q", tc.outcome, cell.text)
		}
	}
}

func TestCompletedStreamTransitionsToFinalizingThenIdle(t *testing.T) {
	m := astraModel(t, 100, 24)
	view := protocol.SessionView{SessionID: protocol.SessionID(m.sessionID), Busy: true, Phase: protocol.PhaseStreaming}
	view.Transcript = []protocol.TranscriptItem{{ID: "answer", Kind: "assistant", Text: "hello", Status: "streaming"}}
	m.applySnapshot(view)
	if !m.streaming {
		t.Fatal("streaming snapshot did not set output state")
	}
	view.Phase = protocol.PhaseFinalizing
	view.Transcript = []protocol.TranscriptItem{{ID: "answer", Kind: "assistant", Text: "done", Status: "completed"}}
	m.applySnapshot(view)
	status := ansi.Strip(m.renderStatus())
	if m.streaming || strings.Contains(status, "正在输出") || !strings.Contains(status, "正在保存本轮结果") {
		t.Fatalf("completed response still looks like streaming: %s", status)
	}
	// Resync may deliver only the idle snapshot, without a TurnDone event.
	view.Busy, view.Phase = false, protocol.PhaseIdle
	view.LastTurn = &protocol.TurnOutcome{TurnID: "1", Status: protocol.TurnSucceeded}
	m.applySnapshot(view)
	if m.streaming || m.busy || m.activity.Active() || strings.Contains(ansi.Strip(m.renderStatus()), "正在") {
		t.Fatalf("idle snapshot left a running status: %s", m.renderStatus())
	}
}

func TestTurnLimitsAndDenialsRemainUnsuccessfulAfterDone(t *testing.T) {
	for _, status := range []protocol.TurnOutcomeStatus{protocol.TurnLimited, protocol.TurnBlocked} {
		t.Run(string(status), func(t *testing.T) {
			m := astraModel(t, 80, 24)
			cmd := protocol.NewSubmitInput("input", protocol.SessionID(m.sessionID), "input", "work", protocol.InputSteer)
			m.registerOperation(cmd, "message")
			op := m.operations[cmd.ID]
			op.TurnID = "1"
			m.operations[cmd.ID] = op
			m.snapshot.LastTurn = &protocol.TurnOutcome{TurnID: "1", Status: status, Error: "task incomplete"}
			m.snapshot.Phase = protocol.PhaseIdle
			if activity := m.activityForSnapshot(m.snapshot); activity.Phase != ActivityFailed {
				t.Fatal(activity)
			}
			m.handleProtocolEvent(protocol.EventView{Kind: protocol.EventTurnDone, TurnID: "1"})
			if m.operations[cmd.ID].State != OperationFailed || !m.turnFailed {
				t.Fatal("terminal event overwrote the recorded stop outcome")
			}
		})
	}
}

func TestTurnErrorHasOneTranscriptRowAndNoRepeatedNotice(t *testing.T) {
	for _, snapshotFirst := range []bool{false, true} {
		name := "event first"
		if snapshotFirst {
			name = "snapshot first"
		}
		t.Run(name, func(t *testing.T) {
			m := astraModel(t, 80, 24)
			m.routing = &sessionRouting{rootID: m.sessionID}
			m.turnStarted = now()
			text := "LLM error: llm: 401 Unauthorized: missing API key"
			row := protocol.TranscriptItem{ID: "error:turn-1", Kind: "error", TurnID: "turn-1", Text: text, Status: "failed"}
			event := protocol.EventView{Kind: protocol.EventError, SessionID: protocol.SessionID(m.sessionID), TurnID: "1", Error: text}
			if snapshotFirst {
				m.applyTranscript([]protocol.TranscriptItem{row})
			}
			m.handleProtocolEvent(event)
			if !snapshotFirst {
				if len(m.reports) != 1 {
					t.Fatalf("live reports = %d", len(m.reports))
				}
				old := m.reports[0]
				m.inline.mark(old, 0)
				m.applyTranscript([]protocol.TranscriptItem{row})
				if _, ok := m.inline.printed[itemIdentity(m.confirmedItems[0], 0)]; !ok {
					t.Fatal("durable error lost native print acknowledgement")
				}
			}
			m.handleProtocolEvent(event) // replay must not create a second report
			m.handleProtocolEvent(protocol.EventView{Kind: protocol.EventTurnDone, TurnID: "1"})
			count := 0
			for _, item := range m.items {
				if item.kind == "error" && item.text == text {
					count++
				}
			}
			if count != 1 {
				t.Fatalf("error rows=%d, want 1", count)
			}
			if status := sanitizeANSI(m.renderStatus()); status != "" {
				t.Fatalf("failed turn retained redundant status lane: %q", status)
			}
			if len(m.visibleNotices()) != 0 {
				t.Fatalf("unexpected redundant notices: %#v", m.visibleNotices())
			}
			// Equal provider failures in later turns and different diagnostics in the
			// same turn remain separate; this is identity reconciliation, not text-only dedup.
			event.TurnID = "2"
			m.handleProtocolEvent(event)
			event.Error = "another failure"
			m.handleProtocolEvent(event)
			if len(m.items) != 3 {
				t.Fatalf("distinct failures lost: %#v", m.items)
			}
		})
	}
}

func TestFailedInputDoesNotRepeatConfirmedTurnError(t *testing.T) {
	m := astraModel(t, 80, 24)
	text := "LLM error: unauthorized"
	cmd := protocol.NewSubmitInput("input-op", protocol.SessionID(m.sessionID), "input", "hello", protocol.InputSteer)
	m.registerOperation(cmd, "message")
	op := m.operations[cmd.ID]
	op.TurnID = "1"
	m.operations[cmd.ID] = op
	m.handleProtocolEvent(protocol.EventView{Kind: protocol.EventError, TurnID: "1", Error: text})
	m.finishInputOperations("1", protocol.TurnFailed, "")
	if len(m.visibleNotices()) != 0 {
		t.Fatal("terminal receipt repeated transcript error")
	}
}

func statePointer(v protocol.SessionView) *protocol.SessionState { s := v.State(); return &s }

func TestLightStatePreservesCatalogAndUpdatesRuntimeFacts(t *testing.T) {
	client := &recordingClient{snapshot: protocolSnapshot("session", protocol.MessageView{ID: "m1", Role: "assistant", Content: "old"})}
	client.snapshot.Catalog.Version = 99
	m := NewWithClient(client, "", false)
	t.Cleanup(m.watchCancel)
	m.applySnapshot(client.snapshot)
	sub, err := client.Watch(context.Background(), protocol.Cursor{})
	if err != nil {
		t.Fatal(err)
	}
	m.subscription = sub
	state := protocol.SessionState{SessionID: "session", Revision: client.snapshot.Revision, Phase: protocol.PhaseExecutingTools, Busy: true, HistoryLength: 30, OutstandingWork: 1, Transcript: client.snapshot.Transcript, Goal: &protocol.Goal{Status: protocol.GoalActive, Objective: "finish"}}
	next, _ := m.handleWatchUpdate(watchUpdateMsg{sub: sub, update: protocol.Update{Type: protocol.UpdateState, State: &state}, sessionID: "session", generation: m.watchGeneration})
	m = modelValue(t, next)
	if m.snapshot.Catalog.Version != 99 || len(m.snapshot.History) != 1 {
		t.Fatal("light state lost static snapshot fields")
	}
	if !m.busy || m.snapshot.HistoryLength != 30 || m.snapshot.OutstandingWork != 1 || m.snapshot.Goal == nil {
		t.Fatalf("runtime state was not applied: %+v", m.snapshot)
	}
}

func TestWaitingProcessesStatusAndBackgroundIndicator(t *testing.T) {
	m := astraModel(t, 120, 24)
	view := protocol.SessionView{
		SessionID:     protocol.SessionID(m.sessionID),
		Busy:          true,
		Phase:         protocol.PhaseWaitingProcesses,
		WorkStartedAt: now().Add(-15 * time.Second),
		BackgroundProcesses: []protocol.ProcessState{
			{
				ProcessOutput: protocol.ProcessOutput{ID: "p.1", Status: "running"},
				ProcessInfo:   protocol.ProcessInfo{Command: "go test ./...", Description: "run unit tests", Background: true, WaitOnTurn: true},
			},
			{
				ProcessOutput: protocol.ProcessOutput{ID: "p.2", Status: "running"},
				ProcessInfo:   protocol.ProcessInfo{Command: "npm run dev", Background: true},
			},
		},
	}
	m.applySnapshot(view)
	status := sanitizeANSI(m.renderStatus())
	if !strings.Contains(status, "等待后台任务 · 本轮 15s") {
		t.Fatalf("unexpected waiting processes status: %q", status)
	}
	bg := sanitizeANSI(m.renderBackgroundProcesses())
	if !strings.Contains(bg, "后台运行中 · run unit tests") || !strings.Contains(bg, "后台运行中 · npm run dev") {
		t.Fatalf("background process indicator missing task details: %q", bg)
	}
	frame := ansi.Strip(m.View())
	if !strings.Contains(frame, "后台运行中 · run unit tests") {
		t.Fatalf("background indicator missing from composed frame:\n%s", frame)
	}
}
