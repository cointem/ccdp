package tui

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"time"

	"ccdp/internal/permissions"
	"ccdp/internal/protocol"
	tea "github.com/charmbracelet/bubbletea"
)

// handleProtocolEvent updates transient presentation only. Confirmed model,
// mode and sandbox state continue to come from snapshots.
func (m *Model) handleProtocolEvent(ev protocol.EventView) {
	if ev.SessionID != "" && ev.SessionID.String() != m.sessionID {
		return
	}
	if ev.Kind == protocol.EventOperationProgress {
		// Review progress uses ordinary transcript cells but does not own a
		// conversation turn or its streaming/completion lifecycle.
		if ev.Transcript != nil && ev.Transcript.ID != "" {
			m.upsertTranscript(*ev.Transcript)
		}
		return
	}
	// Project the event into the activity lane before handling transcript data.
	// The transcript path can return early for a typed stream/tool update, but
	// its phase still needs to be visible to the renderer.
	m.updateActivityFromEvent(ev)
	m.associateInputOperationFromEvent(ev)
	if ev.Transcript != nil && ev.Transcript.ID != "" {
		switch ev.Kind {
		case protocol.EventStream:
			m.upsertTranscript(*ev.Transcript)
			if ev.Text == "" {
				// Reasoning-close signal: it finalizes the thinking cell, it is
				// not answer text, so it must not (re)mark the turn as streaming.
				m.streaming = false
				return
			}
			m.streaming, m.turnDone = true, false
			return
		case protocol.EventReasoning, protocol.EventToolStarted, protocol.EventToolProgress, protocol.EventToolResult:
			m.upsertTranscript(*ev.Transcript)
			m.streaming = false
			return
		}
	}
	switch ev.Kind {
	case protocol.EventGoalChanged:
		m.snapshot.Goal = ev.Goal
	case protocol.EventUserMessage:
		if ev.Transcript != nil && ev.Transcript.Kind == "collaboration" {
			m.upsertTranscript(*ev.Transcript)
			return
		}
		if !m.inline.primed {
			m.inline.prime(m.items)
		}
		if ev.MessageID != "" {
			m.upsertTranscript(protocol.TranscriptItem{ID: ev.MessageID, Kind: "user", TurnID: ev.TurnID, Text: ev.Text, Status: "completed"})
		}
		if !m.busy || m.turnStarted.IsZero() {
			m.turnStarted = now()
		}
		m.busy, m.streaming, m.turnDone = true, false, false
		m.turnFailed, m.interruptRequested = false, false
	case protocol.EventStream, protocol.EventReasoning, protocol.EventToolStarted, protocol.EventToolProgress:
		// Transcript events must carry an identified cumulative projection.
		// Missing projections never create a second, id-less transcript.
		return
	case protocol.EventToolResult:
		if ev.Tool != nil {
			cmdID := protocol.CommandID(ev.Tool.ID.String())
			isErr := ev.Tool.Status == "error" || ev.Tool.Status == "denied"
			if ev.Tool.Name == "query:rewind" {
				if isErr {
					m.consumeForkQuery(cmdID)
				} else {
					var report protocol.RewindReport
					if json.Unmarshal([]byte(strings.TrimSpace(ev.Tool.Output)), &report) == nil {
						delete(m.operationReports, cmdID)
						if m.consumeForkQuery(cmdID) {
							m.openForkPicker(report)
						} else {
							m.openRewindPicker(report)
						}
						return
					}
					m.consumeForkQuery(cmdID)
				}
			}
			if ev.Tool.Name == "query:memory" && !isErr {
				var report protocol.MemoryReport
				if json.Unmarshal([]byte(strings.TrimSpace(ev.Tool.Output)), &report) == nil {
					delete(m.operationReports, cmdID)
					m.openMemoryBrowser(report)
					return
				}
			}
			if ev.Tool.Name == "query:permissions" && !isErr {
				var report protocol.PermissionsReport
				if json.Unmarshal([]byte(strings.TrimSpace(ev.Tool.Output)), &report) == nil {
					delete(m.operationReports, cmdID)
					m.openPermissionsBrowser(report)
					return
				}
			}
			if ev.Tool.Name == "query:skills" && !isErr {
				var report protocol.SkillsReport
				if json.Unmarshal([]byte(strings.TrimSpace(ev.Tool.Output)), &report) == nil {
					delete(m.operationReports, cmdID)
					m.openSkillsBrowser(report)
					return
				}
			}
			if ev.Tool.Name == "query:mcp" && !isErr {
				var report protocol.MCPReport
				if json.Unmarshal([]byte(strings.TrimSpace(ev.Tool.Output)), &report) == nil {
					delete(m.operationReports, cmdID)
					m.openMCPBrowser(report)
					return
				}
			}
			if m.handleRewindPrepareResult(cmdID, isErr, ev.Tool.Output) {
				return
			}
			if m.handleMemoryDeleteResult(cmdID, isErr, ev.Tool.Output) {
				return
			}
			if ev.Tool.Name == "restore" {
				m.applyRewindDraftIfMatching(cmdID, !isErr)
			}
		}
		operationReport := false
		if ev.Tool != nil {
			_, operationReport = m.operationReports[protocol.CommandID(ev.Tool.ID.String())]
		}
		if ev.Tool != nil && (strings.HasPrefix(ev.Tool.Name, "query:") || operationReport || ev.Tool.Name == "review" || ev.Tool.Name == "restore" || ev.Tool.Name == "delivery" || ev.Tool.Name == "merge child") {
			// Typed operation/query commands use the generic operation event bridge.
			// Promote their bounded output to a permanent report rather than a
			// transient tool row that a later snapshot would erase.
			kind := "system"
			if ev.Tool.Status == "error" || ev.Tool.Status == "denied" {
				kind = "error"
			}
			text := codingReport(strings.TrimSpace(ev.Tool.Output))
			if text == "" {
				if kind == "error" {
					delete(m.operationReports, protocol.CommandID(ev.Tool.ID.String()))
					return
				}
				text = "(empty query result)"
			}
			m.addReport(historyCell{kind: kind, text: text, reportID: ev.Tool.ID.String()})
			delete(m.operationReports, protocol.CommandID(ev.Tool.ID.String()))
		}
	case protocol.EventStatus:
		if strings.TrimSpace(ev.Text) != "" {
			m.addNotice(Notice{Severity: NoticeInfo, Text: ev.Text, Sticky: false})
		}
	case protocol.EventError:
		text := ev.Error
		if text == "" {
			text = ev.Text
		}
		// The transcript owns the error explanation. A sticky notice with the
		// same body would repeat it indefinitely above the composer.
		if !m.hasTurnError(ev.TurnID, text) && !m.hasRecentCommandError(ev.TurnID, text) {
			id := ""
			if ev.TurnID != "" {
				id = fmt.Sprintf("error-event:%q:%q", canonicalUITurn(ev.TurnID), text)
			}
			m.addReport(historyCell{kind: "error", text: text, turnID: ev.TurnID, reportID: id})
		}
		if ev.TurnID != "" || m.busy {
			m.turnFailed = true
		}
	case protocol.EventApprovalRequest:
		if ev.Approval != nil {
			m.clearDecisionNotices()
			m.approval = approvalRequestFromView(ev.Approval)
			m.approvalState.Offset = 0
			m.addNotice(Notice{Severity: NoticeDecision, Text: "awaiting approval…", Sticky: true})
			m.notifyUser("ccdp needs your decision", ev.Approval.Tool)
		}
	case protocol.EventQuestionRequest:
		m.setQuestion(ev.Question)
		if ev.Question != nil {
			m.notifyUser("ccdp has a question", "waiting for your answer")
		}
	case protocol.EventUsage:
		if ev.Usage != nil {
			m.usage = protocol.UsageSnapshot{InputTokens: ev.Usage.InputTokens, OutputTokens: ev.Usage.OutputTokens, CachedTokens: ev.Usage.CachedTokens, Cache: ev.Usage.Cache, TurnCount: ev.Usage.TurnCount}
		}
	case protocol.EventTurnDone:
		outcome := protocol.TurnSucceeded
		if m.turnFailed {
			outcome = protocol.TurnFailed
		} else if m.interruptRequested {
			outcome = protocol.TurnCancelled
		}
		if terminal := m.snapshot.LastTurn; terminal != nil && canonicalUITurn(terminal.TurnID) == canonicalUITurn(ev.TurnID) {
			outcome, ev.Error = terminal.Status, terminal.Error
		}
		m.finishInputOperations(ev.TurnID, outcome, ev.Error)
		m.busy, m.streaming, m.turnDone = false, false, true
		m.clearTransientNotices()
		phase := ActivityCompleted
		if outcome == protocol.TurnCancelled {
			phase = ActivityCancelled
		} else if outcome != protocol.TurnSucceeded {
			phase = ActivityFailed
		}
		m.finishActivity("", phase, ev.Error)
		m.turnFailed = outcome != protocol.TurnSucceeded
		if goal := m.snapshot.Goal; goal != nil {
			if goal.Status != protocol.GoalActive {
				m.notifyUser("ccdp goal "+string(goal.Status), goal.Reason)
			}
		} else if !m.turnStarted.IsZero() && now().Sub(m.turnStarted) > 15_000_000_000 {
			m.notifyUser("ccdp finished", "a turn completed")
		}
	case protocol.EventStateChanged:
		// The accompanying state snapshot is the authority. Do not mutate
		// confirmed settings from an event that may be stale.
	}
}

func approvalRequestFromView(view *protocol.ApprovalView) *approvalPrompt {
	if view == nil {
		return nil
	}
	command := ""
	if len(view.Args) > 0 {
		var object map[string]any
		if json.Unmarshal(view.Args, &object) == nil {
			if raw, ok := object["command"].(string); ok {
				command = raw
			}
			if command == "" {
				command = string(view.Args)
			}
		} else {
			command = string(view.Args)
		}
	}
	return &approvalPrompt{ID: view.ID, Tool: view.Tool, Command: command, Reason: view.Reason,
		Capabilities: append([]protocol.CapabilityRequest(nil), view.Capabilities...)}
}

// Small indirections keep protocol projection testable without binding the
// event path to wall-clock or process-global stdout in tests.
var now = func() time.Time { return time.Now() }

func protocolToolArgs(t *protocol.ToolView) map[string]any {
	if t == nil || len(t.Args) == 0 {
		return nil
	}
	var args map[string]any
	_ = json.Unmarshal(t.Args, &args)
	return args
}

// applySnapshot is the only path that confirms runtime-owned settings in the
// TUI. Events are previews; a state snapshot is authoritative and is copied
// before it is retained by the Model.
func (m *Model) applySnapshot(snapshot protocol.SessionView) {
	if m.hasSnapshot && snapshot.SessionID.String() == m.sessionID && snapshot.RunID == m.snapshot.RunID &&
		snapshotRevisionOlder(snapshot.Revision, m.snapshot.Revision) {
		// A delayed resync must not roll settings, activity, or pending inputs
		// back over a newer snapshot. Equal revisions are still accepted because
		// runtime phase and decision state may change without a log append.
		return
	}
	// Queue/settings refreshes are not evidence of model output. Preserve
	// the last progress time when the runtime phase and transcript are unchanged.
	sameProgress := m.hasSnapshot && snapshot.SessionID == m.snapshot.SessionID &&
		snapshot.RunID == m.snapshot.RunID && snapshot.Busy == m.snapshot.Busy &&
		snapshot.Phase == m.snapshot.Phase && reflect.DeepEqual(snapshot.Transcript, m.snapshot.Transcript)
	previousActivity := m.activity
	previousSession := m.sessionID
	sessionChanged := previousSession != "" && previousSession != snapshot.SessionID.String()
	m.snapshot = snapshot
	m.hasSnapshot = true
	m.sessionID = snapshot.SessionID.String()
	if workspace := snapshot.Settings.Workspace; workspace != "" && workspace != m.workspace {
		m.workspace = workspace
		m.reportGeneration++ // discard custom-command reads from the previous directory
		m.customCmds = loadCustomCommands(workspace)
		m.refreshFileMention()
		if m.reader != nil {
			m.reader.workspace, m.reader.cacheWidth = workspace, 0
		}
	}
	if sessionChanged {
		m.reportGeneration++
		// A session swap starts a new terminal transcript identity space. The
		// first snapshot of the new session remains visible in the managed
		// frame and is then used as the new inline baseline.
		m.inline.forgetAll()
		m.operationReports = nil
		m.receiptKeys = nil
		m.receiptOrder = nil
		m.rewind = nil
		m.fork = nil
		m.permissions = nil
		m.sandbox = nil
	}
	if snapshot.Busy {
		if !snapshot.WorkStartedAt.IsZero() {
			m.turnStarted = snapshot.WorkStartedAt
		} else if !m.busy || sessionChanged || m.turnStarted.IsZero() {
			m.turnStarted = now()
		}
	} else if sessionChanged {
		m.turnStarted = time.Time{}
	}
	m.busy = snapshot.Busy
	m.pendingInputs = clonePendingInputs(snapshot.PendingInputs)
	m.modelName = snapshot.Settings.Model.Model
	if snapshot.Settings.Permission.Mode != "" {
		m.mode = permissions.Mode(snapshot.Settings.Permission.Mode)
	}
	incomingActivity := m.activityForSnapshot(snapshot)
	if sameProgress && incomingActivity.Phase == previousActivity.Phase && !previousActivity.UpdatedAt.IsZero() {
		incomingActivity.UpdatedAt = previousActivity.UpdatedAt
		incomingActivity.StartedAt = previousActivity.StartedAt
	}
	if current, ok := m.operation(m.latestOperation); ok && current.Active() &&
		(incomingActivity.Phase == ActivityIdle || incomingActivity.Phase == "") {
		// An idle snapshot can race the command receipt. Keep the submission
		// activity until the owning receipt closes it; this prevents a stale
		// state update from claiming the operation completed.
		m.activity.Detail = current.Purpose
	} else {
		m.setActivity(incomingActivity)
	}
	m.usage = protocol.UsageSnapshot{
		InputTokens: snapshot.Usage.InputTokens, OutputTokens: snapshot.Usage.OutputTokens,
		CachedTokens: snapshot.Usage.CachedTokens, Cache: snapshot.Usage.Cache,
		TurnCount: snapshot.Usage.TurnCount,
	}
	// A conversation reset (/clear, a rewind, a replaced history projection)
	// reaches the UI as a same-session snapshot with no transcript while rows of
	// the discarded conversation are still on screen. Only the runtime decides
	// that; the UI merely re-baselines, since native scrollback rows cannot be
	// un-printed by a managed-frame repaint. A session swap is excluded because
	// it owns the presentation transition itself.
	if !sessionChanged && len(m.confirmedItems) > 0 && len(snapshot.Transcript) == 0 {
		m.resetNativeHistory()
	}
	m.applyTranscript(snapshot.Transcript)
	// Transcript previews can survive a reconnect; the runtime phase owns
	// whether those rows still represent an active stream.
	m.streaming = m.streaming && snapshot.Busy && snapshot.Phase == protocol.PhaseStreaming
	m.associateInputOperationsFromSnapshot(snapshot)
	if snapshot.LastTurn != nil && snapshot.Phase == protocol.PhaseIdle && !snapshot.Busy {
		m.finishInputOperations(snapshot.LastTurn.TurnID, snapshot.LastTurn.Status, snapshot.LastTurn.Error)
	}
	if sessionChanged {
		m.inline.prime(m.items)
	}
	m.turnDone = !snapshot.Busy
	if m.turnDone && m.interruptRequested {
		m.turnFailed = true
	}
	m.setQuestion(snapshot.Question)
	if snapshot.Approval != nil {
		m.approval = approvalRequestFromView(snapshot.Approval)
	} else {
		m.approval = nil
		m.clearDecisionNotices()
	}
	if snapshot.Revision.LogSeq > m.watchCursor.LogSeq {
		m.watchCursor.LogSeq = snapshot.Revision.LogSeq
	}
	m.watchCursor.ViewGeneration = snapshot.Revision.ViewGeneration
}

func (m *Model) composeItems() {
	m.CellStore.compose()
	m.attachAgentMarkers()
}

func (m *Model) appendTranscript(item historyCell) {
	if item.messageID == "" && item.reportID == "" {
		item.reportID = nextUICommandID().String()
	}
	m.confirmedItems = append(m.confirmedItems, item)
	m.composeItems()
}

// openWatchCmd establishes a new terminal subscription. Watch itself emits
// an atomic initial snapshot, so resync recovery never has a snapshot/watch
// race. Connection recovery retries observation only, never submissions.
func (m Model) openWatchCmd() tea.Cmd {
	client := m.client
	if client == nil {
		return nil
	}
	ctx := m.watchCtx
	if ctx == nil {
		ctx = context.Background()
	}
	sid := protocol.SessionID(m.sessionID)
	generation := m.watchGeneration
	cursor := m.watchCursor
	return func() tea.Msg {
		sub, err := client.Watch(ctx, cursor)
		return watchOpenedMsg{sub: sub, sessionID: sid, generation: generation, err: err}
	}
}

func readWatchCmd(sub protocol.Subscription, sid protocol.SessionID, generation uint64) tea.Cmd {
	if sub == nil {
		return nil
	}
	return func() tea.Msg {
		update, ok := <-sub.Updates()
		if !ok {
			return watchClosedMsg{sub: sub, sessionID: sid, generation: generation}
		}
		return watchUpdateMsg{sub: sub, update: update, sessionID: sid, generation: generation}
	}
}

func (m *Model) handleWatchOpened(msg watchOpenedMsg) (tea.Model, tea.Cmd) {
	if msg.generation != m.watchGeneration || msg.sessionID.String() != m.sessionID {
		if msg.sub != nil {
			_ = msg.sub.Close()
		}
		return m, nil
	}
	if msg.err != nil {
		m.pushStatus("watch unavailable: " + msg.err.Error())
		return m, m.scheduleReconnect()
	}
	m.subscription = msg.sub
	return m, readWatchCmd(msg.sub, msg.sessionID, msg.generation)
}

func (m *Model) handleWatchClosed(msg watchClosedMsg) (tea.Model, tea.Cmd) {
	if msg.generation != m.watchGeneration || msg.sessionID.String() != m.sessionID {
		return m, nil
	}
	if m.subscription != msg.sub {
		return m, nil
	}
	m.subscription = nil
	return m, m.scheduleReconnect()
}

func (m *Model) handleWatchUpdate(msg watchUpdateMsg) (tea.Model, tea.Cmd) {
	var recovery tea.Cmd
	if msg.generation != m.watchGeneration || msg.sessionID.String() != m.sessionID {
		return m, nil
	}
	if msg.sub != m.subscription {
		return m, nil
	}
	u := msg.update
	m.watchCursor = u.Cursor
	if u.Revision.LogSeq > m.watchCursor.LogSeq {
		m.watchCursor.LogSeq = u.Revision.LogSeq
	}
	if u.Type == protocol.UpdateResyncRequired {
		_ = msg.sub.Close()
		m.subscription = nil
		m.watchGeneration++
		return m, m.openWatchCmd()
	}
	if u.Child != nil {
		// The root stream multiplexes each child's current session row. Fold it
		// into the directory so the parent's Task marker tracks the child live;
		// the child's own transcript never enters the parent conversation.
		m.applyChildUpdate(u.Child.Session)
	}
	if u.State != nil && u.Type == protocol.UpdateState {
		view := m.snapshot
		view.ApplyState(*u.State)
		m.applySnapshot(view)
	}
	if u.Catalog != nil {
		m.snapshot.Catalog = *u.Catalog
	}
	if u.Snapshot != nil && u.Type == protocol.UpdateSnapshot {
		m.watchDisconnected = false
		m.watchRetry = 0
		m.applySnapshot(*u.Snapshot)
		recovery = m.recoverOperationsCmd()
	}
	if u.Receipt != nil && u.Type == protocol.UpdateReceipt {
		m.applyReceipt(*u.Receipt, "")
	}
	if u.Event != nil {
		m.handleProtocolEvent(*u.Event)
	}
	resetNativeHistory := m.nativeHistoryResetPending
	m.nativeHistoryResetPending = false
	m.renderVisibleTranscript()
	cmds := []tea.Cmd{readWatchCmd(msg.sub, msg.sessionID, msg.generation), m.flushInline(), recovery}
	if resetNativeHistory {
		// The erase sequence is written before the renderer repaints, so the
		// discarded conversation cannot reappear in a later frame.
		cmds = append(cmds, m.eraseNativeHistory())
	}
	return m, tea.Batch(cmds...)
}
