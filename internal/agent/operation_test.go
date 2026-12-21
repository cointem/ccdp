package agent

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"ccdp/internal/llm"
	"ccdp/internal/messages"
	"ccdp/internal/protocol"
	"ccdp/internal/session"
	"ccdp/internal/session/archive"
)

func TestReviewSessionTitleRuneBoundary(t *testing.T) {
	got := archive.Title([]messages.Message{{Role: messages.RoleUser, Content: strings.Repeat("a", 59) + "中"}})
	if !utf8.ValidString(got) {
		t.Fatalf("session title has invalid UTF-8: %q", got)
	}
}

func TestReviewScheduledCommandsReachTerminalReceipt(t *testing.T) {
	for _, kind := range []protocol.CommandType{protocol.CommandCompact, protocol.CommandFork} {
		t.Run(string(kind), func(t *testing.T) {
			a := newJournalRuntimeAgent(t, &formalCompletionProvider{})
			cmd := protocol.Command{ID: protocol.CommandID("review-" + string(kind)), SessionID: protocol.SessionID(a.SessionID()), Type: kind}
			if kind == protocol.CommandFork {
				cmd.Fork = &protocol.Fork{Count: -1}
			}
			r, err := a.Submit(context.Background(), cmd)
			if err != nil || r.Status != protocol.ReceiptScheduled {
				t.Fatalf("admission = %+v, %v", r, err)
			}
			done := make(chan struct{})
			go func() { a.lifecycle.operationWG.Wait(); close(done) }()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("worker did not settle")
			}
			// Worker exit means its result was handed off. Query the public
			// owner boundary to observe the durable terminal receipt.
			final, err := a.Submit(context.Background(), cmd)
			if err != nil {
				t.Fatal(err)
			}
			if final.Status == protocol.ReceiptScheduled {
				t.Errorf("worker settled but receipt remained scheduled: %+v", final)
			}
			records, err := a.persistenceHandle().Read(session.Beginning)
			if err != nil {
				t.Fatal(err)
			}
			var completed bool
			for _, record := range records {
				if fact, ok := record.Event.(*session.CommandCompleted); ok && fact.CommandID == string(cmd.ID) {
					completed = true
				}
			}
			if !completed {
				t.Fatal("worker settled without durable CommandCompleted")
			}
		})
	}
}

func TestCompletedCommandRetainsBodyIdentityAfterReopen(t *testing.T) {
	a, p, cfg := newJournalAgent(t, false)
	cmd := protocol.Command{ID: "durable-body", SessionID: protocol.SessionID(a.SessionID()), Type: protocol.CommandFork, Fork: &protocol.Fork{Count: 1}}
	var err error
	cmd, err = cmd.Normalize()
	if err != nil {
		t.Fatal(err)
	}
	if err := a.persistCommandScheduled(cmd, "fork", 0); err != nil {
		t.Fatal(err)
	}
	if err := p.PersistCommandCompleted(session.CommandCompleted{CommandID: string(cmd.ID), Outcome: "applied"}); err != nil {
		t.Fatal(err)
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := openSessionPersistence(cfg, a.SessionID(), a.conversation.createdAt)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	a.services.persistence = reopened
	state, err := a.durableCommandState(cmd)
	if err != nil || state.completed == nil || state.scheduled != nil || state.digestMismatch {
		t.Fatalf("same body: %+v %v", state, err)
	}
	changed := cmd
	changed.Fork = &protocol.Fork{Count: 2}
	state, err = a.durableCommandState(changed)
	if err != nil || !state.digestMismatch {
		t.Fatalf("changed body accepted after completion/reopen: %+v %v", state, err)
	}
}

func TestReadInputResultsUseDeliveredTurnOutcome(t *testing.T) {
	records := []session.Record{
		{Event: &session.InputDelivered{InputID: "first", TurnID: "turn-1"}},
		{Event: &session.TurnFinished{TurnID: "turn-1", Outcome: "error", Error: "first failed"}},
		{Event: &session.InputDelivered{InputID: "second", TurnID: "turn-2"}},
		{Event: &session.TurnFinished{TurnID: "turn-2", Outcome: "success"}},
		{Event: &session.InputDelivered{InputID: "running", TurnID: "turn-3"}},
		{Event: &session.InputCancelled{InputID: "cancelled", Reason: "queue cleared"}},
	}
	for _, test := range []struct {
		id        protocol.InputID
		delivered bool
		turn      protocol.TurnID
		status    protocol.TurnOutcomeStatus
		err       string
	}{
		{"first", true, "turn-1", protocol.TurnFailed, "first failed"},
		{"second", true, "turn-2", protocol.TurnSucceeded, ""},
		{"running", true, "turn-3", "", ""},
		{"cancelled", false, "", protocol.TurnCancelled, "queue cleared"},
		{"queued", false, "", "", ""},
	} {
		result, err := readInputResult(context.Background(), records, test.id)
		if err != nil || result.Delivered != test.delivered || result.TurnID != test.turn ||
			result.Status != test.status || result.Error != test.err {
			t.Fatalf("%s: %+v, %v", test.id, result, err)
		}
	}
}

func TestReadOperationResultPreservesRejectedCode(t *testing.T) {
	result, err := readOperationResult(context.Background(), []session.Record{{
		Event: &session.CommandCompleted{CommandID: "rejected", Outcome: "rejected",
			Code: string(protocol.ErrorClosed), Report: "cancelled"},
	}}, nil, "rejected")
	if err != nil || !result.Complete || result.Code != protocol.ErrorClosed || result.Error != "cancelled" {
		t.Fatalf("rejected result=%+v err=%v", result, err)
	}
}

var _ protocol.OperationReader = (*Agent)(nil)
var _ protocol.OperationReader = (*managedClient)(nil)

func historyCommandCases() []protocol.Command {
	return []protocol.Command{
		{ID: "clear", Type: protocol.CommandClearConversation},
		{ID: "remove", Type: protocol.CommandRemoveMessages, Remove: &protocol.RemoveMessages{Count: 1}},
		{ID: "rewind", Type: protocol.CommandRewindConversation, Rewind: &protocol.RewindConversation{Count: 1}},
		{ID: "remove-zero", Type: protocol.CommandRemoveMessages, Remove: &protocol.RemoveMessages{}},
		{ID: "rewind-unchanged", Type: protocol.CommandRewindConversation, Rewind: &protocol.RewindConversation{Count: 3}},
	}
}

func TestHistoryCommandFailureDoesNotPublishEdit(t *testing.T) {
	for _, cmd := range historyCommandCases() {
		t.Run(string(cmd.ID), func(t *testing.T) {
			a, _ := sessionRepairAgent(t, false)
			sessionRepairSeed(t, a, sessionRepairHistory(3))
			cmd.SessionID = protocol.SessionID(a.SessionID())
			before := a.History()
			a.mu.Lock()
			a.turnMemory.tokenBaseline.promptTokens = 123
			a.turnMemory.tokenBaseline.historyLen = 3
			a.mu.Unlock()
			backend := journalBackend(t, a.persistenceHandle())
			backend.mu.Lock()
			backend.store = requestJournalFailEventStore{Store: backend.store, event: session.EventTypeCommandCompleted}
			backend.mu.Unlock()

			receipt, err := a.Submit(context.Background(), cmd)
			if err != nil || !receipt.Rejected() {
				t.Fatalf("failed transaction receipt=%+v err=%v", receipt, err)
			}
			if !reflect.DeepEqual(a.History(), before) {
				t.Fatal("completion failure committed the history edit")
			}
			a.mu.Lock()
			unchanged := a.turnMemory.tokenBaseline.promptTokens == 123 && a.turnMemory.tokenBaseline.historyLen == 3
			a.mu.Unlock()
			if !unchanged {
				t.Fatal("failed edit cleared the token baseline")
			}
			rows, err := a.persistenceHandle().Read(session.Beginning)
			if err != nil {
				t.Fatal(err)
			}
			for _, row := range rows {
				switch event := row.Event.(type) {
				case *session.CommandScheduled:
					if event.CommandID == string(cmd.ID) {
						t.Fatal("failed atomic command left an admission")
					}
				case *session.CommandCompleted:
					if event.CommandID == string(cmd.ID) {
						t.Fatal("failed atomic command left a completion")
					}
				}
			}
		})
	}
}

func TestHistoryCommandLostReceiptDoesNotRepeatAfterResume(t *testing.T) {
	for _, cmd := range historyCommandCases() {
		t.Run(string(cmd.ID), func(t *testing.T) {
			a, cfg := sessionRepairAgent(t, false)
			sessionRepairSeed(t, a, sessionRepairHistory(3))
			cmd.SessionID = protocol.SessionID(a.SessionID())
			cmd.ExpectedRevision = a.revision().LogSeq
			// Stop after the mutation commit, before dispatch publishes a receipt.
			var err error
			switch cmd.Type {
			case protocol.CommandClearConversation:
				err = a.clearHistoryCommand(cmd)
			case protocol.CommandRemoveMessages:
				err = a.removeMessagesCommand(cmd)
			case protocol.CommandRewindConversation:
				err = a.rewindMessagesCommand(cmd)
			}
			if err != nil {
				t.Fatal(err)
			}
			rows, err := a.persistenceHandle().Read(session.Beginning)
			if err != nil {
				t.Fatal(err)
			}
			var admissionTx, resetTx, completionTx string
			completions := 0
			for _, row := range rows {
				switch event := row.Event.(type) {
				case *session.CommandScheduled:
					if event.CommandID == string(cmd.ID) {
						admissionTx = row.TransactionID
					}
				case *session.ConversationReset:
					if event.TurnID == string(cmd.ID) {
						resetTx = row.TransactionID
					}
				case *session.CommandCompleted:
					if event.CommandID == string(cmd.ID) {
						completionTx = row.TransactionID
						completions++
					}
				}
			}
			if admissionTx == "" || admissionTx != resetTx || resetTx != completionTx || completions != 1 {
				t.Fatalf("history command was not one transaction: %q %q %q count=%d", admissionTx, resetTx, completionTx, completions)
			}
			if err := a.CloseContext(context.Background()); err != nil {
				t.Fatal(err)
			}
			snapshot, err := archive.Load(cfg.SessionDir, a.SessionID())
			if err != nil {
				t.Fatal(err)
			}
			reopened, err := Resume(&cfg, snapshot)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			if err := reopened.appendHistory(messages.Message{Role: messages.RoleAssistant, Content: "new answer after reopening"}); err != nil {
				t.Fatal(err)
			}
			before := reopened.History()
			receipt, err := reopened.Submit(context.Background(), cmd)
			if err != nil || receipt.Status != protocol.ReceiptApplied || !reflect.DeepEqual(reopened.History(), before) {
				t.Fatalf("retry repeated the edit: receipt=%+v err=%v history=%+v", receipt, err, reopened.History())
			}
			stale := cmd
			stale.ID = "new-stale-command"
			receipt, err = reopened.Submit(context.Background(), stale)
			if err != nil || receipt.Error == nil || receipt.Error.Code != protocol.ErrorStaleRevision {
				t.Fatalf("new command bypassed revision guard: %+v %v", receipt, err)
			}
			conflict := protocol.Command{ID: cmd.ID, SessionID: cmd.SessionID, Type: protocol.CommandRemoveMessages, Remove: &protocol.RemoveMessages{Count: 999}}
			receipt, err = reopened.Submit(context.Background(), conflict)
			if err != nil || receipt.Error == nil || receipt.Error.Code != protocol.ErrorInvalidCommand {
				t.Fatalf("changed command was not rejected: %+v %v", receipt, err)
			}
		})
	}
}

func TestHistoryCommandPublishesOnlyOneCompletion(t *testing.T) {
	a, _ := sessionRepairAgent(t, true)
	cmd := protocol.Command{ID: "empty-clear", SessionID: protocol.SessionID(a.SessionID()), Type: protocol.CommandClearConversation}
	receipt, err := a.Submit(context.Background(), cmd)
	if err != nil || receipt.Status != protocol.ReceiptApplied {
		t.Fatalf("empty clear: %+v %v", receipt, err)
	}
	rows, err := a.persistenceHandle().Read(session.Beginning)
	if err != nil {
		t.Fatal(err)
	}
	completions := 0
	for _, row := range rows {
		if event, ok := row.Event.(*session.CommandCompleted); ok && event.CommandID == string(cmd.ID) {
			completions++
		}
	}
	if completions != 1 {
		t.Fatalf("dispatch submitted completion %d times", completions)
	}
}

func TestCompactionRequiresCompleteSummary(t *testing.T) {
	for _, finish := range []string{"length", "content_filter", "error", "tool_calls", "", "stop"} {
		t.Run(finish, func(t *testing.T) {
			p := &childRuntimeTestProvider{name: "summary-completion", stream: func(context.Context, llm.CompletionRequest, func(string)) (llm.StreamResult, error) {
				return llm.StreamResult{Text: "checkpoint", FinishReason: finish}, nil
			}}
			a := newJournalRuntimeAgent(t, p)
			a.services.cfg.KeepAfterCompact = 4
			for i := 0; i < 7; i++ {
				if err := a.appendHistory(messages.Message{Role: messages.RoleUser, Content: strings.Repeat("critical instructions ", 100)}); err != nil {
					t.Fatal(err)
				}
			}
			before := a.History()
			err := a.compactContext(context.Background())
			if finish == "stop" {
				if err != nil {
					t.Fatal(err)
				}
				if reflect.DeepEqual(before, a.History()) {
					t.Fatal("complete summary not applied")
				}
				return
			}
			if err == nil {
				t.Fatal("incomplete summary accepted")
			}
			if !reflect.DeepEqual(before, a.History()) {
				t.Fatal("incomplete summary replaced history")
			}
		})
	}
}
