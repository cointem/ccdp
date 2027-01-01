package tui

import (
	"context"
	cryptorand "crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"ccdp/internal/protocol"
	tea "github.com/charmbracelet/bubbletea"
)

var uiCommandSeq uint64

var uiProcessNonce = func() string {
	var b [8]byte
	if _, err := cryptorand.Read(b[:]); err != nil {
		return fmt.Sprintf("fallback-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}()

const maxReceiptKeys = 4096

func nextUICommandID() protocol.CommandID {
	return protocol.CommandID(fmt.Sprintf("tui-%s-%d", uiProcessNonce, atomic.AddUint64(&uiCommandSeq, 1)))
}

// submitCommand is the only mutation entry used by the TUI. A missing client
// is an explicit unavailable state; it never falls back to a second control
// channel or optimistically edits confirmed runtime state.
func (m *Model) submitCommand(cmd protocol.Command, purpose string) tea.Cmd {
	if m.watchDisconnected {
		m.pushStatus("connection unavailable; command not submitted")
		return nil
	}
	if cmd.ID == "" {
		cmd.ID = nextUICommandID()
	}
	if cmd.SessionID == "" {
		cmd.SessionID = protocol.SessionID(m.sessionID)
	}
	if cmd.ExpectedRevision == 0 && m.hasSnapshot && commandNeedsRevision(cmd.Type) {
		cmd.ExpectedRevision = m.snapshot.Revision.LogSeq
	}
	if cmd.ExpectedRunID == "" {
		cmd.ExpectedRunID = m.snapshot.RunID
	}
	if m.client == nil {
		m.pushStatus("session client unavailable")
		return nil
	}
	return m.submitPreparedCommand(cmd, purpose)
}

// Prepared commands carry their original envelope. Replays must not acquire
// the current run/revision or be rebuilt from a draft.
func (m *Model) submitPreparedCommand(cmd protocol.Command, purpose string) tea.Cmd {
	if m.watchDisconnected || m.client == nil {
		m.pushStatus("session connection unavailable; draft preserved")
		return nil
	}
	cmd = cloneInputCommand(cmd)
	m.registerOperation(cmd, purpose)
	m.beginActivity(cmd.ID, "", ActivitySubmitting, "正在提交", purpose)
	if commandProducesReport(cmd) {
		if m.operationReports == nil {
			m.operationReports = make(map[protocol.CommandID]struct{})
		}
		m.operationReports[cmd.ID] = struct{}{}
	}
	// Receipts are asynchronous, so expose the submission boundary immediately
	// instead of leaving the previous notice in place while the runtime works.
	// The receipt/error path replaces this operation-scoped notice with its
	// terminal outcome.
	m.addNotice(Notice{CommandID: cmd.ID, Severity: NoticeInfo, Text: "submitting…", Sticky: false})
	client := m.client
	// A navigation cancellation owns observation only, never an accepted command.
	ctx := context.Background()
	sid := cmd.SessionID
	return func() tea.Msg {
		receipt, err := client.Submit(ctx, cmd)
		if err != nil {
			return commandErrorMsg{commandID: cmd.ID, sessionID: sid, err: err}
		}
		return commandReceiptMsg{receipt: receipt, sessionID: sid, purpose: purpose}
	}
}

func commandProducesReport(cmd protocol.Command) bool {
	switch cmd.Type {
	case protocol.CommandExternal,
		protocol.CommandExport, protocol.CommandInit, protocol.CommandQuery,
		protocol.CommandRunWorkflow, protocol.CommandFork,
		protocol.CommandCompact, protocol.CommandReloadSettings,
		protocol.CommandTrustProject:
		return true
	case protocol.CommandProjectMemory:
		if cmd.ProjectMemory == nil {
			return false
		}
		switch cmd.ProjectMemory.Action {
		case "enable", "disable", "readonly", "history-on", "history-off":
			return false
		default:
			return true
		}
	default:
		return false
	}
}

func commandNeedsRevision(kind protocol.CommandType) bool {
	// Settings and environmental commands (reload, trust, memory, save,
	// workflows) are excluded: they merge against live authoritative state,
	// so pinning them to UI snapshot's LogSeq would cause spurious stale_revision
	// rejections during an active turn or after an asynchronous tool log increment.
	// Only explicit history-destructive CAS commands require revision locking.
	switch kind {
	case protocol.CommandClearConversation,
		protocol.CommandRewindConversation,
		protocol.CommandFork:
		return true
	default:
		return false
	}
}

func (m *Model) applyReceipt(receipt protocol.Receipt, purpose string) {
	if receipt.SessionID != "" && receipt.SessionID.String() != m.sessionID {
		return
	}
	if receipt.CommandID != "" {
		key := receiptKey(receipt)
		if m.receiptKeys == nil {
			m.receiptKeys = make(map[protocol.CommandID]string)
		}
		if m.receiptKeys[receipt.CommandID] == key {
			return
		}
		if _, known := m.receiptKeys[receipt.CommandID]; !known {
			m.receiptOrder = append(m.receiptOrder, receipt.CommandID)
		}
		m.receiptKeys[receipt.CommandID] = key
		for len(m.receiptOrder) > maxReceiptKeys {
			oldest := m.receiptOrder[0]
			m.receiptOrder = m.receiptOrder[1:]
			delete(m.receiptKeys, oldest)
		}
	}
	op, knownOperation := m.operation(receipt.CommandID)
	if purpose == "" && knownOperation {
		purpose = op.Purpose
	}
	// Operation order is the ownership boundary for presentation. Once a newer
	// command has been accepted, a late receipt for an older command may still
	// close its own pending draft, but it cannot replace the current activity or
	// notice. This remains true after the newer command reaches a terminal state.
	currentOperation := knownOperation && m.operationOwnsPresentation(receipt.CommandID)
	// A command has one monotonic lifecycle. In particular, a delayed scheduled
	// receipt must not move an already-applied/rejected operation back to queued.
	if knownOperation && !op.Active() {
		return
	}
	if m.question != nil && m.question.pending == receipt.CommandID {
		if receipt.Rejected() {
			m.question.pending = ""
		} else {
			m.question = nil
		}
	}
	if receipt.Rejected() {
		if knownOperation {
			m.updateOperation(receipt.CommandID, OperationRejected, receipt)
		}
		// Scheduled operations publish their diagnostic output after this
		// terminal receipt. Admission failures have no report to wait for.
		if receipt.OperationID == "" {
			delete(m.operationReports, receipt.CommandID)
		}
		m.clearRewindPending(receipt.CommandID)
		m.consumeForkQuery(receipt.CommandID)
		if receipt.Error != nil {
			m.clearMemoryDeletePending(receipt.CommandID, receipt.Error.Message)
		} else {
			m.clearMemoryDeletePending(receipt.CommandID, "删除记忆被拒绝")
		}
		m.handlePermissionsMutationReceipt(receipt)
		m.handleSandboxMutationReceipt(receipt)
		// A rejected receipt is terminal for this submission attempt. Keep the
		// draft in the explicit retry slot, but do not leave it in the
		// in-flight map: resume and session switching must be available after a
		// rejection, including when the user has started a new draft.
		m.restoreInputSubmission(receipt.CommandID, false)
		if m.approvalPending && receipt.CommandID == m.pendingApprovalCommand {
			m.approvalPending = false
			m.pendingApprovalCommand = ""
		}
		message := "command rejected"
		if receipt.Error != nil {
			if strings.Contains(receipt.Error.Message, "superseded") {
				// Cleanly superseded by a subsequent user action; do not pollute UI logs.
				return
			}
			message += ": " + receipt.Error.Error()
		}
		m.pushLog("error", message)
		if knownOperation && currentOperation {
			m.finishActivity(receipt.CommandID, OperationActivityPhase(receipt), message)
			m.clearNotice(receipt.CommandID)
			m.addNotice(Notice{CommandID: receipt.CommandID, Severity: NoticeError, Text: message, Sticky: false})
		}
		return
	}
	if receipt.Status == protocol.ReceiptScheduled {
		if knownOperation {
			m.updateOperation(receipt.CommandID, OperationQueued, receipt)
		}
		if knownOperation && currentOperation {
			if m.busy && op.Type != protocol.CommandSubmitInput {
				m.activity.Phase = ActivityRunningTool
				m.activity.Label = "正在执行"
				if m.snapshot.WorkLabel != "" {
					m.activity.Label = m.snapshot.WorkLabel
				}
			} else {
				m.activity.Phase = ActivityQueued
				m.activity.Label = "已排队"
			}
			m.activity.OperationID = receipt.OperationID
			m.activity.UpdatedAt = now()
			m.clearNotice(receipt.CommandID)
			m.addNotice(Notice{CommandID: receipt.CommandID, Severity: NoticeInfo, Text: "queued", Sticky: false})
		}
		return
	}
	if knownOperation {
		m.updateOperation(receipt.CommandID, OperationApplied, receipt)
	}
	m.applyRewindDraftIfMatching(receipt.CommandID, true)
	m.consumeSubmission(receipt.CommandID)
	if m.inputRetry != nil && receipt.CommandID == m.inputRetry.command.ID {
		m.inputRetry = nil
	}
	if m.approvalPending && receipt.CommandID == m.pendingApprovalCommand {
		if m.pendingApprovalKey == m.approvalKey() {
			m.approval = nil
			m.clearDecisionNotices()
		}
		m.approvalPending = false
		m.pendingApprovalCommand = ""
		m.pendingApprovalKey = ""
	}
	if knownOperation && currentOperation {
		m.clearNotice(receipt.CommandID)
		if op.Type == protocol.CommandGoal && (op.GoalAction == "set" || op.GoalAction == "resume") {
			// Starting or resuming a goal immediately kicks off an autonomous
			// turn on the runtime. Do not overwrite live work with a completed
			// submission state; keep the spinner active until runtime events arrive.
			if !m.busy && (!m.activity.Active() || m.activity.CommandID == receipt.CommandID) {
				m.setActivity(Activity{
					ID:        "goal:" + receipt.CommandID.String(),
					SessionID: protocol.SessionID(m.sessionID),
					Phase:     ActivityPreparing,
					Label:     "准备推进目标",
				})
			}
			return
		}
		m.finishActivity(receipt.CommandID, ActivityCompleted, purpose)
		if purpose != "" {
			m.addNotice(Notice{CommandID: receipt.CommandID, Severity: NoticeSuccess, Text: purpose, Sticky: false})
		}
	}
	m.handlePermissionsMutationReceipt(receipt)
	m.handleSandboxMutationReceipt(receipt)
}

func (m Model) operationOwnsPresentation(commandID protocol.CommandID) bool {
	target, ok := m.operations[commandID]
	if !ok {
		return false
	}
	for id, op := range m.operations {
		if id == commandID {
			continue
		}
		if op.Order > target.Order {
			return false
		}
	}
	return true
}

func OperationActivityPhase(receipt protocol.Receipt) ActivityPhase {
	if receipt.Error != nil && receipt.Error.Code == protocol.ErrorClosed {
		return ActivityCancelled
	}
	return ActivityFailed
}

func receiptKey(receipt protocol.Receipt) string {
	errorText := ""
	if receipt.Error != nil {
		errorText = receipt.Error.Error()
	}
	return fmt.Sprintf("%s|%d|%d|%s", receipt.Status, receipt.Revision.LogSeq, receipt.Revision.ViewGeneration, errorText)
}

func (m *Model) applyCommandError(msg commandErrorMsg) {
	if _, ok := m.operation(msg.commandID); ok {
		m.updateOperation(msg.commandID, OperationFailed, protocol.Receipt{CommandID: msg.commandID, SessionID: msg.sessionID,
			Error: &protocol.CommandError{Code: protocol.ErrorInternal, Message: errorText(msg.err)}})
		if m.operationOwnsPresentation(msg.commandID) {
			m.finishActivity(msg.commandID, ActivityFailed, errorText(msg.err))
			m.clearNotice(msg.commandID)
			m.addNotice(Notice{CommandID: msg.commandID, Severity: NoticeError, Text: "submit failed: " + errorText(msg.err), Sticky: false})
		}
	}
	delete(m.operationReports, msg.commandID)
	m.clearRewindPending(msg.commandID)
	m.consumeForkQuery(msg.commandID)
	m.clearPermissionsPending(msg.commandID, errorText(msg.err))
	m.clearSandboxPending(msg.commandID, errorText(msg.err))
	if m.question != nil && m.question.pending == msg.commandID {
		m.question.pending = ""
	}
	// Submit errors have no receipt that can clear the in-flight marker.
	// Preserve the original command for an explicit idempotent retry.
	m.restoreFailedSubmission(msg.commandID)
	if m.approvalPending && msg.commandID == m.pendingApprovalCommand {
		m.approvalPending = false
		m.pendingApprovalCommand = ""
	}
	if msg.err != nil {
		if _, ok := m.operation(msg.commandID); !ok {
			m.pushStatus("submit failed: " + msg.err.Error())
		}
	}
}

// A transport failure does not establish whether the input was accepted. Keep
// its original command for an explicit, idempotent retry. Confirmed refusals
// use restoreInputSubmission with replay=false instead.
func (m *Model) restoreFailedSubmission(commandID protocol.CommandID) {
	m.restoreInputSubmission(commandID, true)
}

func cloneInputCommand(cmd protocol.Command) protocol.Command {
	if cmd.Input != nil {
		input := *cmd.Input
		input.Images = cloneInputImages(input.Images)
		cmd.Input = &input
	}
	return cmd
}

func (m *Model) restoreInputSubmission(commandID protocol.CommandID, replay bool) {
	op, ok := m.operations[commandID]
	if !ok || !op.Recoverable || op.InputCommand == nil {
		return
	}
	command := cloneInputCommand(*op.InputCommand)
	m.consumeSubmission(commandID)
	m.inputRetry = &inputRetry{command: command, replay: replay}
	text, images := command.Input.Text, command.Input.Images
	if strings.TrimSpace(m.textarea.Value()) == "" && len(m.inputImages) == 0 && m.pasteRequest == "" {
		m.missingHistoryImages = false
		m.inputImages = cloneInputImages(images)
		m.selectedImage = max(0, len(images)-1)
		m.textarea.SetValue(text)
		m.textarea.CursorEnd()
		m.syncInputHeight()
		m.refreshCmdSuggest()
		m.layout()
		return
	}
	m.pushStatus("message submission failed; draft is available for retry")
}

func (m *Model) forgetReceipt(id protocol.CommandID) {
	delete(m.receiptKeys, id)
	for i, known := range m.receiptOrder {
		if known == id {
			m.receiptOrder = append(m.receiptOrder[:i], m.receiptOrder[i+1:]...)
			break
		}
	}
}

// associateInputOperation links a scheduled submit_input command to the turn
// announced by the runtime. Input commands intentionally receive an admission
// receipt (scheduled) rather than a second terminal receipt; this turn identity
// is the lifecycle boundary used to retire their UI operation.
func (m *Model) associateInputOperationFromEvent(ev protocol.EventView) {
	if ev.Kind != protocol.EventUserMessage || ev.SessionID != "" && ev.SessionID.String() != m.sessionID {
		return
	}
	for _, candidate := range m.activeInputOperations() {
		if candidate.TurnID != "" {
			continue
		}
		if candidate.InputID == "" || protocol.InputMessageID(candidate.InputID) != ev.MessageID {
			continue
		}
		candidate.TurnID = ev.TurnID
		candidate.UpdatedAt = now()
		m.operations[candidate.CommandID] = candidate
		if m.activity.CommandID == candidate.CommandID {
			m.activity.TurnID = ev.TurnID
			m.activity.UpdatedAt = candidate.UpdatedAt
		}
		return
	}
}

func (m *Model) associateInputOperationsFromSnapshot(snapshot protocol.SessionView) {
	if len(snapshot.Transcript) == 0 || len(m.operations) == 0 {
		return
	}
	for _, item := range snapshot.Transcript {
		if item.Kind != "user" || item.TurnID == "" {
			continue
		}
		for _, candidate := range m.activeInputOperations() {
			if candidate.TurnID != "" || candidate.InputID == "" || protocol.InputMessageID(candidate.InputID) != item.ID {
				continue
			}
			candidate.TurnID = item.TurnID
			candidate.UpdatedAt = now()
			m.operations[candidate.CommandID] = candidate
			if m.activity.CommandID == candidate.CommandID {
				m.activity.TurnID = item.TurnID
				m.activity.UpdatedAt = candidate.UpdatedAt
			}
			break
		}
	}
}

func (m Model) activeInputOperations() []Operation {
	active := m.activeOperations()
	out := active[:0]
	for _, op := range active {
		if op.Type == protocol.CommandSubmitInput {
			out = append(out, op)
		}
	}
	return out
}

// finishInputOperations retires submit_input operations at the runtime's
// terminal turn boundary. A late/older operation can close its own draft, but
// only the newest operation may replace the visible activity or notice.
func (m *Model) finishInputOperations(turnID protocol.TurnID, outcome protocol.TurnOutcomeStatus, detail string) {
	if len(m.operations) == 0 {
		return
	}
	for _, op := range m.activeInputOperations() {
		if turnID != "" && canonicalUITurn(op.TurnID) != canonicalUITurn(turnID) {
			continue
		}
		if turnID == "" && op.TurnID != "" {
			continue
		}
		m.finishInputOperation(op, outcome, detail)
	}
}

func (m *Model) finishInputOperation(op Operation, outcome protocol.TurnOutcomeStatus, detail string) {
	state, phase := OperationApplied, ActivityCompleted
	switch outcome {
	case protocol.TurnFailed, protocol.TurnLimited, protocol.TurnBlocked:
		state, phase = OperationFailed, ActivityFailed
	case protocol.TurnCancelled:
		state, phase = OperationCancelled, ActivityCancelled
	}
	var receipt protocol.Receipt
	receipt.CommandID, receipt.SessionID = op.CommandID, op.SessionID
	receipt.Status = protocol.ReceiptApplied
	if state == OperationFailed || state == OperationCancelled {
		receipt.Status = protocol.ReceiptRejected
		code := protocol.ErrorInternal
		if state == OperationCancelled {
			code = protocol.ErrorClosed
		}
		receipt.Error = &protocol.CommandError{Code: code, Message: detail}
	}
	m.updateOperation(op.CommandID, state, receipt)
	// A turn outcome proves the runtime already consumed this input.
	// Provider failure or cancellation must not put a sent message back in
	// the composer (or reuse its command ID as an unaccepted retry). Only
	// submission rejection/transport failure restores an unsent draft.
	m.consumeSubmission(op.CommandID)
	if m.inputRetry != nil && op.CommandID == m.inputRetry.command.ID {
		m.inputRetry = nil
	}
	if m.operationOwnsPresentation(op.CommandID) {
		if state == OperationApplied {
			m.finishActivity(op.CommandID, phase, "")
			m.clearNotice(op.CommandID)
		} else {
			message := "message turn failed"
			if state == OperationCancelled {
				message = "message turn cancelled"
			}
			if detail != "" {
				message += ": " + detail
			}
			m.finishActivity(op.CommandID, phase, detail)
			m.clearNotice(op.CommandID)
			if state == OperationCancelled || !m.hasTurnError(op.TurnID, detail) {
				m.addNotice(Notice{CommandID: op.CommandID, Severity: NoticeError, Text: message, Sticky: false})
			}
		}
	}
}
