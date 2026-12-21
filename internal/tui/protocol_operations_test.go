package tui

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ccdp/internal/agent"
	"ccdp/internal/config"
	"ccdp/internal/protocol"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
)

func TestWorkspaceCommandsUseTypedRuntimePayloads(t *testing.T) {
	tests := []struct {
		line  string
		check func(t *testing.T, command protocol.Command)
	}{
		{line: "/init", check: func(t *testing.T, command protocol.Command) {
			if command.Type != protocol.CommandInit || command.Init == nil {
				t.Fatalf("init command = %#v", command)
			}
		}},
		{line: "/checkpoint create before release", check: func(t *testing.T, command protocol.Command) {
			if command.Type != protocol.CommandCheckpoint || command.Checkpoint == nil || command.Checkpoint.Action != protocol.CheckpointCreate || command.Checkpoint.Summary != "before release" {
				t.Fatalf("checkpoint command = %#v", command)
			}
		}},
		{line: "/checkpoint restore ck-1", check: func(t *testing.T, command protocol.Command) {
			if command.Type != protocol.CommandCheckpoint || command.Checkpoint == nil || command.Checkpoint.Action != protocol.CheckpointRestore || command.Checkpoint.ID != "ck-1" {
				t.Fatalf("checkpoint command = %#v", command)
			}
		}},
		{line: "/export report.md", check: func(t *testing.T, command protocol.Command) {
			if command.Type != protocol.CommandExport || command.Export == nil || command.Export.Path != "report.md" {
				t.Fatalf("export command = %#v", command)
			}
		}},
		{line: `/apply "plan file.md"`, check: func(t *testing.T, command protocol.Command) {
			if command.Type != protocol.CommandApply || command.Apply == nil || command.Apply.Path != "plan file.md" {
				t.Fatalf("apply command = %#v", command)
			}
		}},
		{line: "/git status --short", check: func(t *testing.T, command protocol.Command) {
			if command.Type != protocol.CommandExternal || command.External == nil || command.External.Program != "git" || len(command.External.Args) != 2 || command.External.Args[0] != "status" || command.External.Args[1] != "--short" {
				t.Fatalf("git command = %#v", command)
			}
		}},
		{line: "/pr-comments", check: func(t *testing.T, command protocol.Command) {
			if command.Type != protocol.CommandExternal || command.External == nil || command.External.Program != "gh" {
				t.Fatalf("pr-comments command = %#v", command)
			}
		}},
		{line: "/mcp", check: func(t *testing.T, command protocol.Command) {
			if command.Type != protocol.CommandQuery || command.Query == nil || command.Query.Kind != protocol.QueryMCP {
				t.Fatalf("mcp command = %#v", command)
			}
		}},
		{line: "/skills", check: func(t *testing.T, command protocol.Command) {
			if command.Type != protocol.CommandQuery || command.Query == nil || command.Query.Kind != protocol.QuerySkills {
				t.Fatalf("skills command = %#v", command)
			}
		}},
		{line: "/doctor", check: func(t *testing.T, command protocol.Command) {
			if command.Type != protocol.CommandQuery || command.Query == nil || command.Query.Kind != protocol.QueryDoctor {
				t.Fatalf("doctor command = %#v", command)
			}
		}},
		{line: "/sandbox", check: func(t *testing.T, command protocol.Command) {
			if command.Type != protocol.CommandQuery || command.Query == nil || command.Query.Kind != protocol.QueryDoctor {
				t.Fatalf("sandbox diagnostic command = %#v", command)
			}
		}},
		{line: "/add-dir /tmp/shared", check: func(t *testing.T, command protocol.Command) {
			if command.Type != protocol.CommandSetSandboxPolicy || command.SandboxPolicy == nil || len(command.SandboxPolicy.Policy.AdditionalDirectories) != 1 || command.SandboxPolicy.Policy.AdditionalDirectories[0] != "/tmp/shared" {
				t.Fatalf("writable root command = %#v", command)
			}
		}},
		{line: "/add-dir --read-only /tmp/reference", check: func(t *testing.T, command protocol.Command) {
			if command.Type != protocol.CommandSetSandboxPolicy || command.SandboxPolicy == nil || len(command.SandboxPolicy.Policy.AdditionalReadOnlyDirectories) != 1 || command.SandboxPolicy.Policy.AdditionalReadOnlyDirectories[0] != "/tmp/reference" {
				t.Fatalf("read-only root command = %#v", command)
			}
		}},
		{line: "/disallowed-dir /tmp/private", check: func(t *testing.T, command protocol.Command) {
			if command.Type != protocol.CommandSetSandboxPolicy || command.SandboxPolicy == nil || len(command.SandboxPolicy.Policy.DisallowedDirectories) != 1 || command.SandboxPolicy.Policy.DisallowedDirectories[0] != "/tmp/private" {
				t.Fatalf("denied root command = %#v", command)
			}
		}},
		{line: "/config set network-access allow", check: func(t *testing.T, command protocol.Command) {
			if command.Type != protocol.CommandSetSandboxPolicy || command.SandboxPolicy == nil || !command.SandboxPolicy.Policy.NetworkAccess {
				t.Fatalf("network authorization command = %#v", command)
			}
		}},
		{line: "/memory", check: func(t *testing.T, command protocol.Command) {
			if command.Type != protocol.CommandQuery || command.Query == nil || command.Query.Kind != protocol.QueryMemory {
				t.Fatalf("memory command = %#v", command)
			}
		}},
		{line: "/memory off", check: func(t *testing.T, command protocol.Command) {
			if command.Type != protocol.CommandProjectMemory || command.ProjectMemory == nil || command.ProjectMemory.Action != "disable" {
				t.Fatalf("memory disable command = %#v", command)
			}
		}},
		{line: "/memory OFF", check: func(t *testing.T, command protocol.Command) {
			if command.Type != protocol.CommandProjectMemory || command.ProjectMemory == nil || command.ProjectMemory.Action != "disable" {
				t.Fatalf("memory disable command = %#v", command)
			}
		}},
		{line: "/memory read build", check: func(t *testing.T, command protocol.Command) {
			if command.Type != protocol.CommandProjectMemory || command.ProjectMemory == nil || command.ProjectMemory.Action != "read" || command.ProjectMemory.ID != "build" {
				t.Fatalf("memory read command = %#v", command)
			}
		}},
		{line: "/memory save go test ./...", check: func(t *testing.T, command protocol.Command) {
			p := command.ProjectMemory
			if command.Type != protocol.CommandProjectMemory || p == nil || p.Action != "save" || p.Body != "go test ./..." {
				t.Fatalf("memory save command = %#v", command)
			}
		}},
		{line: "/memory save --user 默认中文回答", check: func(t *testing.T, command protocol.Command) {
			p := command.ProjectMemory
			if p == nil || p.Action != "save" || p.Scope != "user" || p.Body != "默认中文回答" {
				t.Fatalf("user memory: %#v", p)
			}
		}},
		{line: "/memory edit user:language 中文 | 英文", check: func(t *testing.T, command protocol.Command) {
			p := command.ProjectMemory
			if p == nil || p.Action != "edit" || p.Scope != "user" || p.ID != "language" || p.OldText != "中文" || p.NewText != "英文" {
				t.Fatalf("edit memory: %#v", p)
			}
		}},
		{line: "/memory readonly", check: func(t *testing.T, command protocol.Command) {
			if p := command.ProjectMemory; p == nil || p.Action != "readonly" {
				t.Fatalf("readonly: %#v", p)
			}
		}},
		{line: "/memory history on", check: func(t *testing.T, command protocol.Command) {
			if p := command.ProjectMemory; p == nil || p.Action != "history-on" {
				t.Fatalf("history: %#v", p)
			}
		}},
		{line: "/memory extract source-session", check: func(t *testing.T, command protocol.Command) {
			if p := command.ProjectMemory; p == nil || p.Action != "extract" || p.ID != "source-session" {
				t.Fatalf("extract: %#v", p)
			}
		}},
		{line: "/cd /tmp", check: func(t *testing.T, command protocol.Command) {
			if command.Type != protocol.CommandSetWorkspace || command.Workspace == nil || command.Workspace.Path != "/tmp" {
				t.Fatalf("cd command = %#v", command)
			}
		}},
		{line: "/reload", check: func(t *testing.T, command protocol.Command) {
			if command.Type != protocol.CommandReloadSettings || command.Reload == nil {
				t.Fatalf("reload command = %#v", command)
			}
		}},
		{line: "/trust", check: func(t *testing.T, command protocol.Command) {
			if command.Type != protocol.CommandTrustProject || command.TrustProject == nil || command.TrustProject.Revoke {
				t.Fatalf("trust command = %#v", command)
			}
		}},
		{line: "/trust revoke", check: func(t *testing.T, command protocol.Command) {
			if command.Type != protocol.CommandTrustProject || command.TrustProject == nil || !command.TrustProject.Revoke {
				t.Fatalf("trust revoke command = %#v", command)
			}
		}},
		{line: "/github", check: func(t *testing.T, command protocol.Command) {
			if command.Type != protocol.CommandQuery || command.Query == nil || command.Query.Kind != protocol.QueryGitHub {
				t.Fatalf("github command = %#v", command)
			}
		}},
		{line: "/diff", check: func(t *testing.T, command protocol.Command) {
			if command.Type != protocol.CommandExternal || command.External == nil || command.External.Program != "git" || len(command.External.Args) != 1 || command.External.Args[0] != "diff" {
				t.Fatalf("diff command = %#v", command)
			}
		}},
		{line: "/review", check: func(t *testing.T, command protocol.Command) {
			if command.Type != protocol.CommandRunWorkflow || command.Workflow == nil || command.Workflow.Kind != protocol.WorkflowReview || command.Workflow.Message != "" {
				t.Fatalf("review command = %#v", command)
			}
		}},
		{line: "/commit-push-pr fix bug", check: func(t *testing.T, command protocol.Command) {
			if command.Type != protocol.CommandRunWorkflow || command.Workflow == nil || command.Workflow.Kind != protocol.WorkflowCommitPushPR || command.Workflow.Message != "fix bug" {
				t.Fatalf("commit/push/pr command = %#v", command)
			}
		}},
	}
	for _, test := range tests {
		t.Run(test.line, func(t *testing.T) {
			m := sugModel()
			_, cmd := m.runCommand(test.line)
			if cmd == nil {
				t.Fatal("command returned no protocol command")
			}
			msg := cmd()
			receipt, ok := msg.(commandReceiptMsg)
			if !ok {
				t.Fatalf("command result = %T (%#v)", msg, msg)
			}
			if receipt.receipt.Rejected() {
				t.Fatalf("command rejected: %v", receipt.receipt.Error)
			}
			client := m.client.(*recordingClient)
			if len(client.submits) != 1 {
				t.Fatalf("submitted commands = %#v", client.submits)
			}
			test.check(t, client.submits[0])
		})
	}
}

func TestOperationHistoryIsBoundedWithoutDroppingActiveOwner(t *testing.T) {
	m := Model{sessionID: "session", operationStore: operationStore{operations: make(map[protocol.CommandID]Operation)}}
	for i := 0; i < maxOperationHistory+32; i++ {
		id := protocol.CommandID(fmt.Sprintf("terminal-%03d", i))
		m.registerOperation(protocol.Command{ID: id, SessionID: "session", Type: protocol.CommandSetGeneration}, "setting")
		m.updateOperation(id, OperationApplied, protocol.Receipt{CommandID: id, SessionID: "session", Status: protocol.ReceiptApplied})
	}
	active := protocol.CommandID("active-owner")
	m.registerOperation(protocol.Command{ID: active, SessionID: "session", Type: protocol.CommandSubmitInput}, "message")
	if _, ok := m.operations[active]; !ok {
		t.Fatal("active operation was pruned")
	}
	if len(m.operations) > maxOperationHistory+1 {
		t.Fatalf("operation history grew beyond bounded terminal records: %d", len(m.operations))
	}
	if got, ok := m.operations[m.latestOperation]; !ok || got.CommandID != active || !got.Active() {
		t.Fatalf("latest active owner missing: latest=%q op=%+v present=%v", m.latestOperation, got, ok)
	}
}

type recoveryDirectory struct {
	protocol.SessionDirectory
	clients map[protocol.SessionID]protocol.SessionClient
}

func (d recoveryDirectory) OpenReader(_ context.Context, id protocol.SessionID) (protocol.SessionClient, error) {
	return d.clients[id], nil
}

func recoverTestOperations(t *testing.T, m Model) Model {
	t.Helper()
	recover := m.recoverOperationsCmd()
	if recover == nil {
		t.Fatal("no completion recovery")
	}
	next, _ := m.Update(recover())
	return modelValue(t, next)
}

func TestScheduledOperationRecoveredAfterNavigation(t *testing.T) {
	a := newLifecycleTestAgent(t)
	defer a.Close()
	m := NewWithResume(a, false)
	snapshot, err := a.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	m.applySnapshot(snapshot)
	child := &recordingClient{snapshot: protocolSnapshot("child")}
	m.installSessionRouting(recoveryDirectory{clients: map[protocol.SessionID]protocol.SessionClient{
		snapshot.SessionID: a, "child": child,
	}})
	m.width, m.height = 100, 30
	m.layout()
	_, submit := m.runCommand("/cd " + t.TempDir())
	if submit == nil {
		t.Fatal("workspace command unavailable")
	}
	msg := submit().(commandReceiptMsg)
	if msg.receipt.Status != protocol.ReceiptScheduled {
		t.Fatalf("receipt=%+v", msg.receipt)
	}
	next, _ := m.Update(msg)
	m = modelValue(t, next)
	m = switchRoutingTest(t, m, "child")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	for {
		result, err := a.ReadOperation(ctx, msg.receipt.CommandID)
		if err != nil {
			t.Fatal(err)
		}
		if result.Complete {
			if result.Status != "success" {
				t.Fatalf("result=%+v", result)
			}
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(time.Millisecond):
		}
	}
	m = switchRoutingTest(t, m, "root")
	m = recoverTestOperations(t, m)
	defer m.Close()
	op, _ := m.operation(msg.receipt.CommandID)
	if op.Active() || m.activity.Active() || m.busy {
		t.Fatalf("completed operation still active: operation=%+v activity=%+v", op, m.activity)
	}
}

type recoveryClient struct {
	*recordingClient
	inputs map[protocol.InputID]protocol.InputResult
	result protocol.OperationResult
}

func (c *recoveryClient) ReadInput(_ context.Context, id protocol.InputID) (protocol.InputResult, error) {
	return c.inputs[id], nil
}
func (c *recoveryClient) ReadOperation(context.Context, protocol.CommandID) (protocol.OperationResult, error) {
	return c.result, nil
}

func TestInputRecoveryRetainsEachTurnOutcomeAfterNavigation(t *testing.T) {
	m, directory := routingTestModel()
	source := &recoveryClient{recordingClient: directory.clients["root"], inputs: map[protocol.InputID]protocol.InputResult{
		"first":     {ID: "first", Delivered: true, TurnID: "turn-1", Status: protocol.TurnFailed, Error: "first turn failed"},
		"second":    {ID: "second", Delivered: true, TurnID: "turn-2", Status: protocol.TurnSucceeded},
		"third":     {ID: "third", Delivered: true, TurnID: "turn-3"},
		"queued":    {ID: "queued"},
		"cancelled": {ID: "cancelled", Status: protocol.TurnCancelled, Error: "cancelled while queued"},
	}}
	m.client = source
	for _, id := range []string{"first", "second", "third", "queued", "cancelled"} {
		cmd := protocol.NewSubmitInput(protocol.CommandID(id), "root", protocol.InputID(id), id, protocol.InputFollowup)
		m.submitCommand(cmd, "message submitted")
		m.applyReceipt(protocol.Receipt{CommandID: cmd.ID, SessionID: "root", Status: protocol.ReceiptScheduled}, "")
	}
	// The read may return after another navigation; settle the originating view.
	recover := m.recoverOperationsCmd()
	m = switchRoutingTest(t, m, "child")
	next, _ := m.Update(recover())
	m = modelValue(t, next)
	if len(m.operations) != 0 {
		t.Fatal("root operation recovery entered the child")
	}
	m = switchRoutingTest(t, m, "root")
	defer m.Close()
	if m.operations["first"].State != OperationFailed || m.operations["first"].Error == "" ||
		m.operations["second"].State != OperationApplied {
		t.Fatalf("turn outcomes changed: %+v", m.operations)
	}
	if !m.operations["third"].Active() || m.operations["third"].Recoverable {
		t.Fatal("delivered running input was completed or retained as an unsent draft")
	}
	if !m.operations["queued"].Recoverable || m.pendingSubmissionCount() != 1 {
		t.Fatal("queued input was consumed without delivery")
	}
	if op := m.operations["cancelled"]; op.State != OperationCancelled || op.TurnID != "" || op.Recoverable {
		t.Fatalf("queued cancellation was treated as a delivered turn: %+v", op)
	}
}

func TestRecoveryRestoresReportAfterReceiptAndDoesNotResurrectOperation(t *testing.T) {
	m, directory := routingTestModel()
	source := &recoveryClient{recordingClient: directory.clients["root"],
		result: protocol.OperationResult{ID: "export", Complete: true, Status: "success", Output: "saved export"}}
	m.client = source
	m.submitCommand(protocol.Command{ID: "export", Type: protocol.CommandExport, Export: &protocol.ExportCommand{}}, "export")
	m.applyReceipt(protocol.Receipt{CommandID: "export", SessionID: "root", Status: protocol.ReceiptApplied}, "")
	recover := m.recoverOperationsCmd()
	if recover == nil {
		t.Fatal("missed report was not queried after its terminal receipt")
	}
	msg := recover()
	next, _ := m.Update(msg)
	m = modelValue(t, next)
	next, _ = m.Update(msg)
	m = modelValue(t, next)
	defer m.Close()
	recoveredReports := 0
	for _, report := range m.reports {
		if report.reportID == "export" {
			recoveredReports++
			if report.text != "saved export" {
				t.Fatalf("recovered report=%+v", report)
			}
		}
	}
	if m.operations["export"].State != OperationApplied || recoveredReports != 1 {
		t.Fatalf("report/operation recovery=%+v %+v", m.reports, m.operations)
	}
}

func TestOperationRecoverySurvivesWorkspaceState(t *testing.T) {
	m, directory := routingTestModel()
	defer m.Close()
	m.client = &recoveryClient{recordingClient: directory.clients["root"],
		result: protocol.OperationResult{ID: "export", Complete: true, Status: "success", Output: "saved export"},
		inputs: map[protocol.InputID]protocol.InputResult{
			"input": {ID: "input", Delivered: true, TurnID: "turn-1", Status: protocol.TurnFailed, Error: "turn failed"},
		}}
	m.submitCommand(protocol.Command{ID: "export", Type: protocol.CommandExport, Export: &protocol.ExportCommand{}}, "export")
	m.submitCommand(protocol.NewSubmitInput("input", "root", "input", "message", protocol.InputFollowup), "message")
	recovery := m.recoverOperationsCmd()
	if recovery == nil {
		t.Fatal("completion recovery unavailable")
	}
	recovered := recovery()
	// A queued /cd publishes its authoritative State while the reconnect
	// query result is waiting to return to the UI.
	m = applyTestWorkspaceState(t, m)
	next, _ := m.Update(recovered)
	m = modelValue(t, next)
	if m.operations["export"].State != OperationApplied || m.operations["input"].State != OperationFailed {
		t.Fatalf("workspace update invalidated completion recovery: %+v", m.operations)
	}
}

func applyTestWorkspaceState(t *testing.T, m Model) Model {
	t.Helper()
	previousGeneration := m.reportGeneration
	state := m.snapshot.State()
	state.Settings.Workspace = t.TempDir()
	next, _ := m.Update(watchUpdateMsg{sessionID: protocol.SessionID(m.sessionID),
		generation: m.watchGeneration, sub: m.subscription,
		update: protocol.Update{Type: protocol.UpdateState, State: &state}})
	m = modelValue(t, next)
	if m.reportGeneration == previousGeneration {
		t.Fatal("test did not publish a workspace change")
	}
	return m
}

func TestModePickerKeepsRevisionAfterCommandCompletion(t *testing.T) {
	for _, persistent := range []bool{false, true} {
		name := "memory"
		if persistent {
			name = "persisted"
		}
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("HOME", root)
			cfg := config.Default()
			cfg.Workspace = root
			cfg.SessionDir = filepath.Join(root, "sessions")
			cfg.NoSessionPersistence = !persistent
			cfg.APIKey = "test-key"
			cfg.BaseURL = "http://127.0.0.1:1"
			ag, err := agent.New(&cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer ag.Close()
			m := NewWithClient(ag, root, false)
			defer m.Close()
			sub, err := ag.Watch(context.Background(), protocol.Cursor{})
			if err != nil {
				t.Fatal(err)
			}
			m.subscription = sub
			applyUpdate := func(update protocol.Update) {
				next, _ := m.handleWatchUpdate(watchUpdateMsg{sub: sub, update: update,
					sessionID: protocol.SessionID(m.sessionID), generation: m.watchGeneration})
				m = modelValue(t, next)
			}
			drain := func() {
				for {
					select {
					case update, ok := <-sub.Updates():
						if !ok {
							t.Fatal("watch closed unexpectedly")
						}
						applyUpdate(update)
					default:
						return
					}
				}
			}
			drain()
			for _, line := range []string{"/mode", "/mode", "/mode auto", "/mode manual", "/sandbox", "/clear", "/mode"} {
				next, cmd := m.runCommand(line)
				m = modelValue(t, next)
				if line == "/mode" {
					if m.picker == nil {
						t.Fatal("/mode did not open a picker")
					}
					next, cmd = m.handlePickerKey(tea.KeyMsg{Type: tea.KeyEnter})
					m = modelValue(t, next)
				}
				if cmd == nil {
					t.Fatalf("%s returned no command", line)
				}
				if line == "/sandbox" {
					msg, ok := cmd().(queryReportMsg)
					if !ok || msg.err != nil {
						t.Fatalf("/sandbox query result = %#v; want successful read-only report", msg)
					}
					if !strings.Contains(msg.report.Text, "Seatbelt backend") {
						t.Fatalf("/sandbox report omitted Seatbelt status: %q", msg.report.Text)
					}
					m.applyQueryReport(msg)
					drain()
					current, err := ag.Snapshot(context.Background())
					if err != nil {
						t.Fatal(err)
					}
					if m.snapshot.Revision != current.Revision {
						t.Fatalf("after read-only /sandbox, UI revision = %+v; runtime = %+v", m.snapshot.Revision, current.Revision)
					}
					continue
				}
				msg, ok := cmd().(commandReceiptMsg)
				if !ok || msg.receipt.Rejected() {
					t.Fatalf("%s receipt = %+v", line, msg.receipt)
				}
				m.applyReceipt(msg.receipt, msg.purpose)
				if msg.receipt.Status == protocol.ReceiptScheduled {
					timeout := time.After(3 * time.Second)
					completed := false
					for !completed {
						select {
						case update, ok := <-sub.Updates():
							if !ok {
								t.Fatal("watch closed before command completed")
							}
							applyUpdate(update)
							if r := update.Receipt; r != nil && r.CommandID == msg.receipt.CommandID && r.Status != protocol.ReceiptScheduled {
								if r.Rejected() {
									t.Fatalf("%s completion = %+v", line, r)
								}
								completed = true
							}
						case <-timeout:
							t.Fatalf("%s did not complete", line)
						}
					}
				}
				drain()
				current, err := ag.Snapshot(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				if m.snapshot.Revision != current.Revision {
					t.Fatalf("after %s, UI revision = %+v; runtime = %+v", line, m.snapshot.Revision, current.Revision)
				}
			}
		})
	}
}

func TestReviewSavedThoughtsReplaceLiveRowsWithoutReprinting(t *testing.T) {
	m := astraModel(t, 100, 30)
	for i := 0; i < 20; i++ {
		item := protocol.TranscriptItem{ID: fmt.Sprintf("review:live:%d", i), Kind: "thinking", Text: "partial thought", Status: "completed"}
		m.handleProtocolEvent(protocol.EventView{Kind: protocol.EventOperationProgress, Transcript: &item})
		m.inline.mark(projectTranscriptCell(item), i)
		tool := protocol.TranscriptItem{ID: fmt.Sprintf("review:tool:%d", i), Kind: "tool", Tool: "Read", Status: "success"}
		m.handleProtocolEvent(protocol.EventView{Kind: protocol.EventOperationProgress, Transcript: &tool})
	}
	for repeat := 0; repeat < 2; repeat++ {
		for i := 0; i < 20; i++ {
			item := protocol.TranscriptItem{ID: fmt.Sprintf("review:saved:%d", i), PreviousID: fmt.Sprintf("review:live:%d", i), Kind: "thinking", Text: "complete thought", Status: "completed"}
			m.handleProtocolEvent(protocol.EventView{Kind: protocol.EventOperationProgress, Transcript: &item})
			if !m.inline.seen(projectTranscriptCell(item), i) {
				t.Fatal("saved thought would print its header again")
			}
		}
	}
	if len(m.confirmedItems) != 40 {
		t.Fatalf("duplicate thoughts: %d", len(m.confirmedItems))
	}
	for i := 0; i < 20; i++ {
		if m.confirmedItems[2*i].messageID != fmt.Sprintf("review:saved:%d", i) || m.confirmedItems[2*i+1].kind != "tool" {
			t.Fatal("thought order changed")
		}
	}
}

func TestWorkflowClockUsesRuntimeStartAcrossPhasesAndReconnect(t *testing.T) {
	clock := time.Now()
	oldNow := now
	now = func() time.Time { return clock }
	t.Cleanup(func() { now = oldNow })
	m := astraModel(t, 120, 30)
	m.turnStarted = clock.Add(-5 * time.Minute)
	start := clock.Add(-3 * time.Second)
	view := protocol.SessionView{SessionID: protocol.SessionID(m.sessionID), Busy: true,
		Phase: protocol.PhaseExecutingTools, WorkStartedAt: start, WorkLabel: "正在审查代码"}
	m.applySnapshot(view)
	if got := ansi.Strip(m.renderStatus()); !strings.Contains(got, "正在审查代码 · 3s") {
		t.Fatalf("review inherited previous turn clock: %s", got)
	}
	clock = clock.Add(4 * time.Second)
	view.Phase = protocol.PhasePreparing
	m.applySnapshot(view)
	// The user event arrives after checkpoint preparation. It must not reset
	// the clock or disagree with the runtime's final duration.
	m.handleProtocolEvent(protocol.EventView{Kind: protocol.EventUserMessage, TurnID: "next"})
	if !m.turnStarted.Equal(start) || !strings.Contains(ansi.Strip(m.renderStatus()), "7s") {
		t.Fatalf("phase/event reset clock: %s", m.renderStatus())
	}
	reconnected := astraModel(t, 120, 30)
	view.SessionID = protocol.SessionID(reconnected.sessionID)
	reconnected.applySnapshot(view)
	if !reconnected.turnStarted.Equal(start) {
		t.Fatal("reconnect lost runtime start")
	}
}

func TestReviewReportSurvivesReceiptAndIdleSnapshots(t *testing.T) {
	for _, status := range []string{"complete", "failed", "cancelled"} {
		t.Run(status, func(t *testing.T) {
			m := astraModel(t, 120, 30)
			id := protocol.CommandID("review-feedback")
			m.registerOperation(protocol.Command{ID: id, Type: protocol.CommandRunWorkflow}, "review")
			m.operationReports = map[protocol.CommandID]struct{}{id: {}}
			receipt := protocol.Receipt{CommandID: id, OperationID: protocol.OperationID(id), Status: protocol.ReceiptApplied}
			toolStatus := "success"
			if status != "complete" {
				receipt.Status = protocol.ReceiptRejected
				receipt.Error = &protocol.CommandError{Message: "stopped"}
				toolStatus = "error"
			}
			m.applyReceipt(receipt, "")
			ev := protocol.EventView{Kind: protocol.EventToolResult, Tool: &protocol.ToolView{
				ID: protocol.CallID(id), Name: "review", Status: toolStatus,
				Output: `{"id":"review-feedback","snapshot_id":"snapshot","status":"` + status + `","summary":"review result","findings":[],"duration_ms":7000}`}}
			m.handleProtocolEvent(ev)
			m.handleProtocolEvent(ev) // reconnect replay must not duplicate it
			m.applySnapshot(protocol.SessionView{SessionID: protocol.SessionID(m.sessionID), Phase: protocol.PhaseIdle})
			count := 0
			for _, item := range m.items {
				if item.reportID == string(id) {
					count++
					if !strings.Contains(item.text, "Review ·") || !strings.Contains(item.text, "用时 7s") {
						t.Fatalf("missing review report: %s", item.text)
					}
					if status == "complete" && !strings.Contains(item.text, "未发现明确缺陷") {
						t.Fatal("successful empty review must state its outcome")
					}
				}
			}
			if count != 1 {
				t.Fatalf("visible reports = %d", count)
			}
		})
	}
}

func TestReviewFailureBeforeSnapshotIsNotEmpty(t *testing.T) {
	out := codingReport(`{"id":"review-cancel","snapshot_id":"","status":"cancelled","findings":[],"duration_ms":1200,"summary":"context canceled"}`)
	if !strings.Contains(out, "审查已停止") || !strings.Contains(out, "本次审查尚未执行") {
		t.Fatalf("unreadable early cancellation: %s", out)
	}
}

func TestReviewProcessUsesTranscriptWithoutStartingConversation(t *testing.T) {
	m := astraModel(t, 100, 30)
	m.busy = true
	m.activity = Activity{Phase: ActivityRunningTool, Label: "正在审查"}
	items := []protocol.TranscriptItem{
		{ID: "review:one:stage", Kind: "system", Text: "正在审查 1 个变更文件", Status: "completed"},
		{ID: "review:one:reasoning", Kind: "thinking", Text: "Checking callers", Status: "streaming"},
		{ID: "review:one:tool", Kind: "tool", Tool: "Read", CallID: "review:one:call", Status: "running"},
	}
	for _, item := range items {
		m.handleProtocolEvent(protocol.EventView{Kind: protocol.EventOperationProgress, Transcript: &item})
	}
	items[1].Status = "completed"
	items[2].Status, items[2].Text = "success", "package p"
	for _, item := range items {
		m.handleProtocolEvent(protocol.EventView{Kind: protocol.EventOperationProgress, Transcript: &item})
	}
	if m.streaming || !m.busy || m.activity.Label != "正在审查" {
		t.Fatal("review progress took ownership of conversation lifecycle")
	}
	if len(m.confirmedItems) != 3 || m.confirmedItems[2].text != "package p" || m.confirmedItems[2].status != "success" {
		t.Fatalf("review progress did not update ordinary transcript rows: %+v", m.confirmedItems)
	}
}
