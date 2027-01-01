package tui

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"ccdp/internal/permissions"
	"ccdp/internal/protocol"
	tea "github.com/charmbracelet/bubbletea"
)

// Live events use numeric turn IDs; the durable journal prefixes them.
func canonicalUITurn(id protocol.TurnID) string {
	s := id.String()
	if _, err := strconv.ParseUint(s, 10, 64); err == nil {
		return "turn-" + s
	}
	return s
}

func (m *Model) hasTurnError(turnID protocol.TurnID, text string) bool {
	if turnID == "" {
		return false
	}
	for _, item := range m.items {
		if item.kind == "error" && (text == "" || item.text == text) && canonicalUITurn(item.turnID) == canonicalUITurn(turnID) {
			return true
		}
	}
	return false
}

// hasRecentCommandError reports whether a non-turn EventError duplicates a
// command rejection report that applyReceipt just appended for the same failure.
func (m *Model) hasRecentCommandError(turnID protocol.TurnID, text string) bool {
	if turnID != "" || strings.TrimSpace(text) == "" || len(m.reports) == 0 {
		return false
	}
	reason := strings.TrimSpace(text)
	if _, after, ok := strings.Cut(reason, ": "); ok && strings.TrimSpace(after) != "" {
		reason = strings.TrimSpace(after)
	}
	for i := len(m.reports) - 1; i >= 0 && i >= len(m.reports)-3; i-- {
		r := m.reports[i]
		if r.kind != "error" {
			continue
		}
		if r.text == text || strings.HasSuffix(r.text, ": "+reason) {
			return true
		}
	}
	return false
}

// Replace the live error report with its durable row without printing it a
// second time. Matching both turn and source preserves equal errors in other
// turns and distinct diagnostics from the same turn.
func (m *Model) reconcileErrorReport(item historyCell) {
	if item.kind != "error" || item.turnID == "" {
		return
	}
	kept := m.reports[:0]
	for _, report := range m.reports {
		if report.kind != "error" || report.text != item.text || canonicalUITurn(report.turnID) != canonicalUITurn(item.turnID) {
			kept = append(kept, report)
			continue
		}
		m.inline.ensure()
		oldID, newID := itemIdentity(report, 0), itemIdentity(item, 0)
		if _, printed := m.inline.printed[oldID]; printed {
			m.inline.printed[newID] = struct{}{}
		}
		if offset, exists := m.inline.offsets[inlineLogicalKey(report, 0)]; exists {
			m.inline.offsets[inlineLogicalKey(item, 0)] = offset
		}
	}
	m.reports = kept
}

func (m *Model) addReport(item historyCell) {
	if item.reportID == "" {
		item.reportID = nextUICommandID().String()
	} else {
		// Runtime watch resync can replay an operation completion.  Reports are
		// durable presentation units, so a known identity is emitted exactly
		// once even when the event is observed twice.
		for _, existing := range m.reports {
			if existing.reportID == item.reportID {
				return
			}
		}
	}
	item.reportIndex = len(m.confirmedItems)
	if len(m.confirmedItems) > 0 {
		item.reportAnchor = m.confirmedItems[len(m.confirmedItems)-1].messageID
	}
	m.reports = append(m.reports, item)
	if m.routing != nil && len(m.reports) > 128 {
		m.reports = append([]historyCell(nil), m.reports[len(m.reports)-128:]...)
	}
	m.composeItems()
}

// querySessionClient is intentionally optional: the public SessionClient
// contract stays small for remote/recording adapters, while Agent exposes a
// direct bounded Query implementation.  When this extension is absent,
// runQuery submits the same typed CommandQuery through the normal protocol.
type querySessionClient interface {
	Query(context.Context, protocol.QueryKind) (protocol.QueryReport, error)
}

func (m *Model) runQuery(kind protocol.QueryKind, purpose string) tea.Cmd {
	return m.runQueryWithID(nextUICommandID(), kind, purpose)
}

func (m *Model) runQueryWithID(commandID protocol.CommandID, kind protocol.QueryKind, purpose string) tea.Cmd {
	if m.client == nil {
		m.pushStatus("session client unavailable")
		return nil
	}
	client := m.client
	ctx := m.watchCtx
	if ctx == nil {
		ctx = context.Background()
	}
	sid := protocol.SessionID(m.sessionID)
	if commandID == "" {
		commandID = nextUICommandID()
	}
	cmd := protocol.Command{ID: commandID, SessionID: sid, Type: protocol.CommandQuery,
		Query: &protocol.QueryCommand{Kind: kind}}
	if queryClient, ok := client.(querySessionClient); ok {
		m.registerOperation(cmd, purpose)
		m.beginActivity(commandID, "", ActivitySubmitting, "正在提交", purpose)
		m.addNotice(Notice{CommandID: commandID, Severity: NoticeInfo, Text: "submitting…", Sticky: false})
		return func() tea.Msg {
			report, err := queryClient.Query(ctx, kind)
			return queryReportMsg{commandID: commandID, report: report, sessionID: sid, err: err}
		}
	}
	return m.submitCommand(cmd, purpose)
}

func (m *Model) applyQueryReport(msg queryReportMsg) {
	if msg.sessionID != "" && msg.sessionID.String() != m.sessionID {
		return
	}
	if op, ok := m.operation(msg.commandID); ok {
		if msg.err != nil {
			m.updateOperation(msg.commandID, OperationFailed, protocol.Receipt{CommandID: msg.commandID, SessionID: msg.sessionID, Error: &protocol.CommandError{Message: msg.err.Error()}})
			m.finishActivity(msg.commandID, ActivityFailed, msg.err.Error())
		} else {
			m.updateOperation(msg.commandID, OperationApplied, protocol.Receipt{CommandID: msg.commandID, SessionID: msg.sessionID})
			m.finishActivity(msg.commandID, ActivityCompleted, op.Purpose)
		}
		m.clearNotice(msg.commandID)
	}
	if msg.err != nil {
		m.consumeForkQuery(msg.commandID)
		m.addReport(historyCell{kind: "error", text: "query failed: " + msg.err.Error(), reportID: msg.commandID.String()})
		m.addNotice(Notice{CommandID: msg.commandID, Severity: NoticeError, Text: "query failed: " + msg.err.Error(), Sticky: false})
	} else if msg.report.Kind == protocol.QueryHooks {
		var report protocol.HooksReport
		if err := json.Unmarshal([]byte(msg.report.Text), &report); err == nil {
			m.openHooksBrowser(report)
			return
		}
		m.addReport(historyCell{kind: "system", text: strings.TrimSpace(msg.report.Text), reportID: msg.commandID.String()})
	} else if msg.report.Kind == protocol.QueryRewind {
		var report protocol.RewindReport
		if err := json.Unmarshal([]byte(msg.report.Text), &report); err == nil {
			if m.consumeForkQuery(msg.commandID) {
				m.openForkPicker(report)
			} else {
				m.openRewindPicker(report)
			}
			return
		}
		m.consumeForkQuery(msg.commandID)
		m.addReport(historyCell{kind: "system", text: strings.TrimSpace(msg.report.Text), reportID: msg.commandID.String()})
	} else if msg.report.Kind == protocol.QueryMemory {
		var report protocol.MemoryReport
		if err := json.Unmarshal([]byte(msg.report.Text), &report); err == nil {
			m.openMemoryBrowser(report)
			return
		}
		m.addReport(historyCell{kind: "system", text: strings.TrimSpace(msg.report.Text), reportID: msg.commandID.String()})
	} else if msg.report.Kind == protocol.QueryPermissions {
		var report protocol.PermissionsReport
		if err := json.Unmarshal([]byte(msg.report.Text), &report); err == nil {
			m.openPermissionsBrowser(report)
			return
		}
		m.addReport(historyCell{kind: "system", text: strings.TrimSpace(msg.report.Text), reportID: msg.commandID.String()})
	} else if msg.report.Kind == protocol.QuerySkills {
		var report protocol.SkillsReport
		if err := json.Unmarshal([]byte(msg.report.Text), &report); err == nil {
			m.openSkillsBrowser(report)
			return
		}
		m.addReport(historyCell{kind: "system", text: strings.TrimSpace(msg.report.Text), reportID: msg.commandID.String()})
	} else if msg.report.Kind == protocol.QueryMCP {
		var report protocol.MCPReport
		if err := json.Unmarshal([]byte(msg.report.Text), &report); err == nil {
			m.openMCPBrowser(report)
			return
		}
		m.addReport(historyCell{kind: "system", text: strings.TrimSpace(msg.report.Text), reportID: msg.commandID.String()})
	} else {
		text := strings.TrimSpace(msg.report.Text)
		if text == "" {
			text = "(empty query result)"
		}
		// A query is read-only, so a late result is still useful, but make its
		// revision boundary explicit instead of allowing an async report to look
		// like current mutable state.
		if m.hasSnapshot && msg.report.Revision.LogSeq != 0 && msg.report.Revision.LogSeq < m.snapshot.Revision.LogSeq {
			text = fmt.Sprintf("[report from revision %d; current revision %d]\n%s", msg.report.Revision.LogSeq, m.snapshot.Revision.LogSeq, text)
		}
		m.addReport(historyCell{kind: "system", text: text, reportID: msg.commandID.String()})
	}
	m.renderVisibleTranscript()
	m.followOutput = true
	m.viewport.GotoBottom()
}

type operationRecovery struct {
	commandID protocol.CommandID
	operation protocol.OperationResult
	input     *protocol.InputResult
	err       error
}

type operationsRecoveredMsg struct {
	sessionID protocol.SessionID
	results   []operationRecovery
}

// The new Watch is already attached before this read starts, so a completion
// either appears in these durable results or arrives on the live subscription.
func (m Model) recoverOperationsCmd() tea.Cmd {
	reader, ok := m.client.(protocol.OperationReader)
	if !ok {
		return nil
	}
	var operations []Operation
	for _, op := range m.Operations() {
		_, needsReport := m.operationReports[op.CommandID]
		if op.Active() || needsReport {
			operations = append(operations, op)
		}
	}
	if len(operations) == 0 {
		return nil
	}
	sid := protocol.SessionID(m.sessionID)
	return func() tea.Msg {
		msg := operationsRecoveredMsg{sessionID: sid}
		for _, op := range operations {
			result := operationRecovery{commandID: op.CommandID}
			if op.Type == protocol.CommandSubmitInput {
				id := op.InputID
				if id == "" {
					id = protocol.InputID(op.CommandID)
				}
				input, err := reader.ReadInput(context.Background(), id)
				result.input, result.err = &input, err
			} else {
				result.operation, result.err = reader.ReadOperation(context.Background(), op.CommandID)
			}
			msg.results = append(msg.results, result)
		}
		return msg
	}
}

func (m *Model) applyRecoveredOperations(msg operationsRecoveredMsg) {
	addedReport := false
	for _, result := range msg.results {
		op, known := m.operation(result.commandID)
		_, report := m.operationReports[op.CommandID]
		if !known || !op.Active() && !report {
			// Command IDs are unique across attachments. A handle replacement
			// clears them; a live receipt or turn event may already settle them.
			continue
		}
		if result.err != nil {
			m.pushStatus("operation recovery: " + result.err.Error())
			continue
		}
		if input := result.input; input != nil {
			if input.Delivered {
				op.TurnID = input.TurnID
				m.operations[op.CommandID] = op
				m.consumeSubmission(op.CommandID)
			}
			switch input.Status {
			case protocol.TurnSucceeded, protocol.TurnFailed, protocol.TurnCancelled, protocol.TurnLimited, protocol.TurnBlocked:
				m.finishInputOperation(op, input.Status, input.Error)
			}
			continue
		}
		done := result.operation
		if !done.Complete {
			continue
		}
		receipt := protocol.Receipt{CommandID: op.CommandID, SessionID: msg.sessionID,
			OperationID: op.OperationID, Status: protocol.ReceiptApplied}
		if done.Status != "success" && done.Status != "applied" {
			code := done.Code
			if code == "" {
				code = protocol.ErrorInternal
			}
			receipt.Status = protocol.ReceiptRejected
			receipt.Error = &protocol.CommandError{Code: code, Message: done.Error}
		}
		m.applyReceipt(receipt, op.Purpose)
		if m.handleRewindPrepareResult(op.CommandID, receipt.Rejected(), done.Output) {
			continue
		}
		if m.handleMemoryDeleteResult(op.CommandID, receipt.Rejected(), done.Output) {
			continue
		}
		m.applyRewindDraftIfMatching(op.CommandID, !receipt.Rejected())
		if report && strings.TrimSpace(done.Output) != "" {
			kind := "system"
			if receipt.Rejected() {
				kind = "error"
			}
			m.addReport(historyCell{kind: kind, text: codingReport(done.Output), reportID: op.CommandID.String()})
			addedReport = true
		}
		delete(m.operationReports, op.CommandID)
	}
	if addedReport {
		m.renderVisibleTranscript()
	}
}

// commandForPolicy returns a copy of the confirmed sandbox/permission policy
// so a pending mutation cannot modify a snapshot retained by the Model.
func (m Model) sandboxPolicy() protocol.SandboxPolicy {
	if m.hasSnapshot {
		p := m.snapshot.Settings.Sandbox
		p.AdditionalDirectories = append([]string(nil), p.AdditionalDirectories...)
		p.AdditionalReadOnlyDirectories = append([]string(nil), p.AdditionalReadOnlyDirectories...)
		p.DisallowedDirectories = append([]string(nil), p.DisallowedDirectories...)
		return p
	}
	return protocol.SandboxPolicy{}
}

func (m Model) permissionPolicy() protocol.PermissionPolicy {
	if m.hasSnapshot {
		p := m.snapshot.Settings.Permission
		p.AlwaysAllow = append([]string(nil), p.AlwaysAllow...)
		p.AlwaysDeny = append([]string(nil), p.AlwaysDeny...)
		return p
	}
	return protocol.PermissionPolicy{Mode: string(m.mode)}
}

// cyclePermissionMode toggles auto/manual on shift+tab. The local mode updates
// immediately and the next snapshot confirms the change.
func (m *Model) cyclePermissionMode() tea.Cmd {
	// m.mode is refreshed from every authoritative snapshot, so cycling off it
	// keeps rapid shift+tab presses chained correctly even before the round-trip
	// for the previous change lands. Only fall back to the snapshot when no mode
	// has been resolved locally yet.
	current := m.mode
	if current == "" && m.hasSnapshot {
		current = permissions.Mode(m.snapshot.Settings.Permission.Mode)
	}
	ring := permissions.ValidModes
	next := ring[0]
	for i, mode := range ring {
		if mode == current {
			next = ring[(i+1)%len(ring)]
			break
		}
	}
	policy := m.permissionPolicy()
	policy.Mode = string(next)
	m.mode = next
	return m.submitCommand(protocol.Command{Type: protocol.CommandSetPermissionPolicy,
		PermissionPolicy: &protocol.SetPermissionPolicy{Policy: policy}}, "permission mode → "+string(next))
}

func (m Model) availableModels() []string {
	if m.hasSnapshot {
		seen := make(map[string]bool)
		var models []string
		for _, provider := range m.snapshot.Catalog.Providers {
			for _, model := range provider.Models {
				if model != "" && !seen[model] {
					seen[model] = true
					models = append(models, model)
				}
			}
		}
		if len(models) > 0 {
			sort.Strings(models)
			return models
		}
	}
	if m.modelName != "" {
		return []string{m.modelName}
	}
	return nil
}

func (m *Model) executeSelectorAction(action selectorAction, optionID string) tea.Cmd {
	switch action.Kind {
	case selectorEffort, selectorVerbosity:
		value := optionID
		if value == "default" {
			value = ""
		}
		generation := &protocol.SetGeneration{}
		if action.Kind == selectorEffort {
			generation.ReasoningEffort = &value
		} else {
			generation.Verbosity = &value
		}
		return m.submitCommand(protocol.Command{Type: protocol.CommandSetGeneration, Generation: generation}, string(action.Kind)+" → "+optionID)
	case selectorAgent:
		return m.openAgentView(optionID)
	case selectorModel:
		return m.submitCommand(protocol.Command{Type: protocol.CommandSetModel,
			Model: &protocol.SetModel{Model: optionID}}, "model → "+optionID)
	case selectorMode:
		policy := m.permissionPolicy()
		policy.Mode = optionID
		return m.submitCommand(protocol.Command{Type: protocol.CommandSetPermissionPolicy,
			PermissionPolicy: &protocol.SetPermissionPolicy{Policy: policy}}, "permission mode → "+optionID)
	case selectorResume:
		return m.openResumeSession(optionID)
	case selectorHooks:
		return m.openHooksEventDetail(optionID)
	case selectorHooksDetail:
		if optionID == "back" {
			m.openHooksBrowser(protocol.HooksReport{Events: m.hooksEvents})
		}
		return nil
	case selectorRewind:
		return m.openRewindActionPicker(optionID)
	case selectorRewindAction:
		return m.executeRewindAction(optionID)
	case selectorRewindApply:
		return m.executeRewindApply(optionID)
	case selectorFork:
		return m.executeForkSelection(optionID)
	case selectorMemory:
		return m.executeMemorySelection(optionID)
	case selectorMemoryDetail:
		return m.executeMemoryDetail(optionID)
	case selectorMemoryDelete:
		return m.executeMemoryDelete(optionID)
	case selectorMemoryMode:
		return m.executeMemoryMode(optionID)
	case selectorPermissions:
		return m.executePermissionsSelection(optionID)
	case selectorPermissionsDetail:
		return m.executePermissionsDetail(optionID)
	case selectorPermissionsDelete:
		return m.executePermissionsDelete(optionID)
	case selectorPermissionsMode:
		return m.executePermissionsMode(optionID)
	case selectorSandbox:
		return m.executeSandboxSelection(optionID)
	case selectorSandboxDetail:
		return m.executeSandboxDetail(optionID)
	case selectorSandboxDelete:
		return m.executeSandboxDelete(optionID)
	case selectorSkills:
		return m.executeSkillsSelection(optionID)
	case selectorMCP:
		return m.executeMCPServerSelection(optionID)
	case selectorMCPTools:
		return m.executeMCPToolSelection(optionID)
	}
	return nil
}

func (m *Model) pendingChildInteraction() *protocol.ChildSession {
	if m == nil || m.routing == nil {
		return nil
	}
	for i := range m.routing.rows {
		if childNeedsAttention(m.routing.rows[i]) {
			return &m.routing.rows[i]
		}
	}
	return nil
}

// Keep structured artifacts machine-readable on disk while presenting review
// locations and explicit next actions in the terminal transcript.
func codingReport(text string) string {
	trimmed := strings.TrimSpace(text)
	if strings.HasPrefix(trimmed, "[") {
		var points []struct {
			ID        string    `json:"id"`
			Before    string    `json:"before"`
			Summary   string    `json:"summary"`
			CreatedAt time.Time `json:"created_at"`
		}
		if json.Unmarshal([]byte(trimmed), &points) == nil {
			if len(points) == 0 {
				return "暂无检查点。输入 /rewind 可打开交互式回退，或 /rewind create [说明] 创建检查点。"
			}
			if points[0].ID != "" {
				var b strings.Builder
				fmt.Fprintf(&b, "检查点列表（共 %d 个）：\n", len(points))
				for _, p := range points {
					kind := "文件级"
					if p.Before != "" {
						kind = "全量快照"
					}
					fmt.Fprintf(&b, "  • %s  [%s]  %s\n", p.ID, kind, strings.Join(strings.Fields(p.Summary), " "))
				}
				return strings.TrimRight(b.String(), "\n")
			}
		}
	}
	var v struct {
		ReviewSessionID string `json:"review_session_id"`
		DurationMs      int64  `json:"duration_ms"`
		ID              string `json:"id"`
		Status          string `json:"status"`
		Summary         string `json:"summary"`
		Message         string `json:"message"`
		PlanID          string `json:"plan_id"`
		Apply           string `json:"apply"`
		Snapshot        string `json:"snapshot_id"`
		Findings        []struct {
			Severity    string `json:"severity"`
			Title       string `json:"title"`
			Path        string `json:"path"`
			Line        int    `json:"line"`
			Explanation string `json:"explanation"`
			Evidence    string `json:"evidence"`
		} `json:"findings"`
		Reviewed []string `json:"reviewed"`
		Skipped  []string `json:"skipped"`
		Edits    []struct {
			Path     string `json:"path"`
			Conflict string `json:"conflict"`
		} `json:"edits"`
	}
	if json.Unmarshal([]byte(text), &v) != nil {
		return text
	}
	var b strings.Builder
	if v.ReviewSessionID != "" {
		return v.Message
	}
	if v.Snapshot != "" || v.ID != "" && v.Findings != nil {
		status := map[string]string{"complete": "审查完成", "partial": "部分完成", "failed": "审查失败", "cancelled": "审查已停止"}[v.Status]
		if status == "" {
			status = v.Status
		}
		fmt.Fprintf(&b, "Review · %s", status)
		if v.DurationMs > 0 {
			fmt.Fprintf(&b, " · 用时 %s", formatElapsed(time.Duration(v.DurationMs)*time.Millisecond))
		}
		fmt.Fprintf(&b, "\n%s\nReport: %s\n", v.Summary, v.ID)
		if len(v.Findings) == 0 && v.Status == "complete" {
			b.WriteString("\n未发现明确缺陷。\n")
		}
		for _, f := range v.Findings {
			fmt.Fprintf(&b, "\n[%s] %s:%d — %s\n%s\nEvidence: %s\n", f.Severity, f.Path, f.Line, f.Title, f.Explanation, f.Evidence)
		}
		if v.Snapshot == "" {
			b.WriteString("\n快照未完成，本次审查尚未执行。")
		} else {
			fmt.Fprintf(&b, "\nReviewed %d files; skipped %d. Snapshot: %s", len(v.Reviewed), len(v.Skipped), v.Snapshot)
		}
		for _, p := range v.Skipped {
			fmt.Fprintf(&b, "\nSkipped: %s", p)
		}
		return b.String()
	}
	if v.PlanID != "" && len(v.Edits) > 0 {
		fmt.Fprintf(&b, "Plan: %s\n", v.PlanID)
		for _, edit := range v.Edits {
			if edit.Conflict != "" {
				fmt.Fprintf(&b, "  conflict: %s — %s\n", edit.Path, edit.Conflict)
			} else {
				fmt.Fprintf(&b, "  %s\n", edit.Path)
			}
		}
		fmt.Fprintf(&b, "\n%s", v.Apply)
		return b.String()
	}
	return text
}
