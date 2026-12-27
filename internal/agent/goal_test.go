package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"ccdp/internal/llm"
	"ccdp/internal/permissions"
	"ccdp/internal/protocol"
	"ccdp/internal/session"
	"ccdp/internal/session/archive"
	"ccdp/internal/sessionview"
	"ccdp/internal/tools"
)

func submitGoalTestCommand(t *testing.T, a *Agent, id, action, objective string, budget *int64) protocol.Receipt {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	receipt, err := a.Submit(ctx, protocol.Command{
		ID: protocol.CommandID(id), SessionID: protocol.SessionID(a.SessionID()), Type: protocol.CommandGoal,
		Goal: &protocol.GoalCommand{Action: action, Objective: objective, TokenBudget: budget},
	})
	if err != nil || receipt.Rejected() {
		t.Fatalf("goal %s: %+v, %v", action, receipt, err)
	}
	return receipt
}

func waitGoalTestState(t *testing.T, a *Agent, status protocol.GoalStatus) protocol.SessionView {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for {
		view, err := a.Snapshot(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !view.Busy && ((status == "" && view.Goal == nil) || (view.Goal != nil && view.Goal.Status == status)) {
			return view
		}
		select {
		case <-ctx.Done():
			t.Fatalf("goal did not settle as %s: goal=%+v, busy=%v, last=%+v", status, view.Goal, view.Busy, view.LastTurn)
		case <-tick.C:
		}
	}
}

func goalCompleteTestResponse() llm.StreamResult {
	return llm.StreamResult{PromptTokens: 10, CachedTokens: 4, CompletionTok: 2, FinishReason: "tool_calls", ToolCalls: []llm.ToolCall{{
		ID: "finish-goal", Type: "function", Function: llm.Function{Name: "UpdateGoal", Arguments: `{"status":"complete","reason":"Implemented the requested result and verified its behavior."}`},
	}}}
}

func TestGoalRuntimeContinuesAcrossTurnsAndCompletes(t *testing.T) {
	var calls atomic.Int32
	provider := &childRuntimeTestProvider{name: "goal-continuation"}
	provider.stream = func(_ context.Context, req llm.CompletionRequest, _ func(string)) (llm.StreamResult, error) {
		n := calls.Add(1)
		foundGoal := false
		for _, message := range req.Messages {
			if message.Role == "user" {
				text, _ := message.Content.(string)
				foundGoal = foundGoal || strings.Contains(text, "implement-and-verify-goal")
			}
		}
		if !foundGoal {
			return llm.StreamResult{}, fmt.Errorf("request %d lost the current goal", n)
		}
		if n == 3 {
			return goalCompleteTestResponse(), nil
		}
		return llm.StreamResult{Text: "Made progress; further work remains.", PromptTokens: 10, CachedTokens: 4, CompletionTok: 2, FinishReason: "stop"}, nil
	}
	a, _ := newChildRuntimeTestAgent(t, provider)
	go a.Run()
	submitGoalTestCommand(t, a, "goal-create", "set", "implement-and-verify-goal", nil)
	view := waitGoalTestState(t, a, protocol.GoalComplete)
	if calls.Load() != 3 || view.Goal.ModelCalls != 3 || view.Goal.TokensUsed != 24 {
		t.Fatalf("unexpected calls/usage: requests=%d goal=%+v", calls.Load(), view.Goal)
	}
	if !strings.Contains(view.Goal.Reason, "verified") || view.Goal.ActiveTimeSeconds <= 0 {
		t.Fatalf("completion evidence/time missing: %+v", view.Goal)
	}
}

func TestGoalRuntimePauseResumeAndClear(t *testing.T) {
	var calls atomic.Int32
	started := make(chan int32, 4)
	provider := &childRuntimeTestProvider{name: "goal-interrupt"}
	provider.stream = func(ctx context.Context, _ llm.CompletionRequest, _ func(string)) (llm.StreamResult, error) {
		n := calls.Add(1)
		started <- n
		if n == 2 {
			return goalCompleteTestResponse(), nil
		}
		<-ctx.Done()
		return llm.StreamResult{}, ctx.Err()
	}
	a, _ := newChildRuntimeTestAgent(t, provider)
	go a.Run()
	submitGoalTestCommand(t, a, "pause-create", "set", "controlled goal", nil)
	awaitGoalProviderStart(t, started, 1)
	submitGoalTestCommand(t, a, "pause-now", "pause", "", nil)
	paused := waitGoalTestState(t, a, protocol.GoalPaused)
	if calls.Load() != 1 {
		t.Fatalf("pause scheduled extra work: %d", calls.Load())
	}
	submitGoalTestCommand(t, a, "resume-now", "resume", "", nil)
	completed := waitGoalTestState(t, a, protocol.GoalComplete)
	if completed.Goal.ID != paused.Goal.ID || calls.Load() != 2 {
		t.Fatalf("resume replaced goal or duplicated work: %+v calls=%d", completed.Goal, calls.Load())
	}
	submitGoalTestCommand(t, a, "clear-create", "set", "another goal", nil)
	awaitGoalProviderStart(t, started, 2)
	awaitGoalProviderStart(t, started, 3)
	submitGoalTestCommand(t, a, "clear-now", "clear", "", nil)
	waitGoalTestState(t, a, "")
	if calls.Load() != 3 {
		t.Fatalf("clear scheduled extra work: %d", calls.Load())
	}
}

func awaitGoalProviderStart(t *testing.T, started <-chan int32, want int32) {
	t.Helper()
	select {
	case got := <-started:
		if got != want {
			t.Fatalf("provider call = %d, want %d", got, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("provider call %d never started", want)
	}
}

func TestGoalRuntimeBudgetAndCallLimitsSpanContinuations(t *testing.T) {
	for _, tc := range []struct {
		name     string
		budget   int64
		maxCalls int
	}{
		{name: "token-budget", budget: 15, maxCalls: 20},
		{name: "model-calls", maxCalls: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			provider := &childRuntimeTestProvider{name: "goal-limit"}
			provider.stream = func(context.Context, llm.CompletionRequest, func(string)) (llm.StreamResult, error) {
				calls.Add(1)
				return llm.StreamResult{Text: "Further work remains.", PromptTokens: 10, CachedTokens: 4, CompletionTok: 2, FinishReason: "stop"}, nil
			}
			a, _ := newChildRuntimeTestAgent(t, provider)
			a.services.cfg.MaxTurns = tc.maxCalls
			go a.Run()
			var budget *int64
			if tc.budget > 0 {
				budget = &tc.budget
			}
			submitGoalTestCommand(t, a, "limited-create", "set", "keep working", budget)
			view := waitGoalTestState(t, a, protocol.GoalBudgetLimited)
			if calls.Load() != 2 || view.Goal.ModelCalls != 2 || view.Goal.TokensUsed != 16 {
				t.Fatalf("limit did not span turns: calls=%d goal=%+v", calls.Load(), view.Goal)
			}
		})
	}
}

func TestGoalRuntimeQueuedUserInputPrecedesAutomaticContinuation(t *testing.T) {
	var calls atomic.Int32
	started := make(chan int32, 1)
	release := make(chan struct{})
	provider := &childRuntimeTestProvider{name: "goal-user-priority"}
	provider.stream = func(ctx context.Context, req llm.CompletionRequest, _ func(string)) (llm.StreamResult, error) {
		n := calls.Add(1)
		if n == 1 {
			started <- n
			select {
			case <-release:
			case <-ctx.Done():
				return llm.StreamResult{}, ctx.Err()
			}
			return llm.StreamResult{Text: "Progress made.", PromptTokens: 10, CompletionTok: 2, FinishReason: "stop"}, nil
		}
		lastUser := ""
		for _, message := range req.Messages {
			if isTaskMessage(message) {
				lastUser, _ = message.Content.(string)
			}
		}
		if !strings.Contains(lastUser, "prioritize-this-user-message") {
			return llm.StreamResult{}, fmt.Errorf("automatic continuation overtook user input: %q", lastUser)
		}
		return goalCompleteTestResponse(), nil
	}
	a, _ := newChildRuntimeTestAgent(t, provider)
	go a.Run()
	submitGoalTestCommand(t, a, "priority-create", "set", "goal work", nil)
	awaitGoalProviderStart(t, started, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	receipt, err := a.Submit(ctx, protocol.NewSubmitInput("user-followup", protocol.SessionID(a.SessionID()), "user-followup", "prioritize-this-user-message", protocol.InputFollowup))
	if err != nil || receipt.Rejected() {
		t.Fatalf("queue user input: %+v %v", receipt, err)
	}
	close(release)
	waitGoalTestState(t, a, protocol.GoalComplete)
	if calls.Load() != 2 {
		t.Fatalf("expected one user turn before any automatic continuation, calls=%d", calls.Load())
	}
}

func TestGoalRuntimeBlocksAfterThreeEmptyResponses(t *testing.T) {
	var calls atomic.Int32
	provider := &childRuntimeTestProvider{name: "goal-empty"}
	provider.stream = func(context.Context, llm.CompletionRequest, func(string)) (llm.StreamResult, error) {
		calls.Add(1)
		return llm.StreamResult{PromptTokens: 5, FinishReason: "stop"}, nil
	}
	a, _ := newChildRuntimeTestAgent(t, provider)
	go a.Run()
	submitGoalTestCommand(t, a, "empty-create", "set", "finish actual work", nil)
	view := waitGoalTestState(t, a, protocol.GoalBlocked)
	if calls.Load() != 3 || !strings.Contains(view.Goal.Reason, "empty") {
		t.Fatalf("empty responses did not stop: calls=%d goal=%+v", calls.Load(), view.Goal)
	}
}

func TestGoalRuntimeStoppedBatchPreservesCancelledToolResults(t *testing.T) {
	for _, budgetStop := range []bool{false, true} {
		t.Run(fmt.Sprintf("budget-%t", budgetStop), func(t *testing.T) {
			provider := &childRuntimeTestProvider{name: "goal-batch"}
			provider.stream = func(context.Context, llm.CompletionRequest, func(string)) (llm.StreamResult, error) {
				response := goalCompleteTestResponse()
				if budgetStop {
					response.ToolCalls = nil
				}
				response.ToolCalls = append(response.ToolCalls, llm.ToolCall{ID: "after-stop", Type: "function", Function: llm.Function{Name: "FormalAuditEffect", Arguments: `{}`}})
				return response, nil
			}
			a, _ := newChildRuntimeTestAgent(t, provider)
			effect := &formalAuditEffect{t: t, a: a}
			a.services.registry.Register(effect)
			go a.Run()
			var budget *int64
			wantStatus := protocol.GoalComplete
			if budgetStop {
				n := int64(1)
				budget = &n
				wantStatus = protocol.GoalBudgetLimited
			}
			submitGoalTestCommand(t, a, "batch-create", "set", "complete before any additional effect", budget)
			waitGoalTestState(t, a, wantStatus)
			if effect.count.Load() != 0 {
				t.Fatal("tool after goal stop was executed")
			}
			paired := false
			for _, message := range a.History() {
				if message.ToolCallID == "after-stop" {
					paired = strings.HasPrefix(message.Content, "Error: ") && strings.Contains(message.Content, "goal is stopped")
				}
			}
			if !paired {
				t.Fatal("cancelled tool call has no paired error result")
			}
			records, err := a.persistenceHandle().Read(session.Beginning)
			if err != nil {
				t.Fatal(err)
			}
			finished := false
			for _, record := range records {
				switch event := record.Event.(type) {
				case *session.ToolStarted:
					if event.Call.CallID == "after-stop" {
						t.Fatal("cancelled tool was durably marked started")
					}
				case *session.ToolFinished:
					if event.CallID == "after-stop" {
						finished = event.Status == "cancelled" && event.SideEffect == "none"
					}
				}
			}
			if !finished {
				t.Fatal("cancelled tool has no durable cancelled completion")
			}
		})
	}
}

func TestGoalRuntimeAccountsChildWorkWithoutGrantingGoalControl(t *testing.T) {
	var calls atomic.Int32
	provider := &childRuntimeTestProvider{name: "goal-child-accounting"}
	provider.stream = func(_ context.Context, req llm.CompletionRequest, _ func(string)) (llm.StreamResult, error) {
		calls.Add(1)
		child, hasResult := false, false
		getResult, updateResult := "", ""
		for _, message := range req.Messages {
			text, _ := message.Content.(string)
			if isTaskMessage(message) && text == "goal-child-assignment" {
				child = true
			}
			if message.Role == "tool" {
				hasResult = true
				if message.ToolCallID == "child-get-goal" {
					getResult = text
				}
				if message.ToolCallID == "child-update-goal" {
					updateResult = text
				}
			}
		}
		if child {
			if !hasResult {
				return llm.StreamResult{PromptTokens: 10, CachedTokens: 4, CompletionTok: 2, FinishReason: "tool_calls", ToolCalls: []llm.ToolCall{
					{ID: "child-get-goal", Type: "function", Function: llm.Function{Name: "GetGoal", Arguments: `{}`}},
					{ID: "child-update-goal", Type: "function", Function: llm.Function{Name: "UpdateGoal", Arguments: `{"status":"complete","reason":"I only completed the child assignment."}`}},
				}}, nil
			}
			if !strings.Contains(getResult, "parent-accounting-goal") || !strings.Contains(updateResult, "cannot update goals") {
				return llm.StreamResult{}, fmt.Errorf("incorrect child authority: get=%q update=%q", getResult, updateResult)
			}
			return llm.StreamResult{Text: "Child assignment verified.", PromptTokens: 10, CachedTokens: 4, CompletionTok: 2, FinishReason: "stop"}, nil
		}
		if !hasResult {
			return llm.StreamResult{PromptTokens: 10, CachedTokens: 4, CompletionTok: 2, FinishReason: "tool_calls", ToolCalls: []llm.ToolCall{{
				ID: "goal-join", Type: "function", Function: llm.Function{Name: "JoinChildTest", Arguments: `{"description":"goal-child-assignment"}`},
			}}}, nil
		}
		return goalCompleteTestResponse(), nil
	}
	a, cfg := newChildRuntimeTestAgent(t, provider)
	a.services.cfg.MaxTurns = 20
	go a.Run()
	submitGoalTestCommand(t, a, "child-accounting-create", "set", "parent-accounting-goal", nil)
	view := waitGoalTestState(t, a, protocol.GoalComplete)
	if calls.Load() != 4 || view.Goal.ModelCalls != 4 || view.Goal.TokensUsed != 32 {
		t.Fatalf("child usage missing or duplicated: calls=%d goal=%+v", calls.Load(), view.Goal)
	}
	if err := a.CloseContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	snapshot, err := archive.Load(cfg.SessionDir, a.SessionID())
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Goal == nil || snapshot.Goal.TokensUsed != 32 || snapshot.Goal.ModelCalls != 4 {
		t.Fatalf("saved child usage differs from runtime: %+v", snapshot.Goal)
	}
}

func TestGoalRuntimeEditWaitsForOldStepAndRequiresNewCompletion(t *testing.T) {
	var calls atomic.Int32
	started := make(chan int32, 1)
	release := make(chan struct{})
	provider := &childRuntimeTestProvider{name: "goal-edit-boundary"}
	provider.stream = func(ctx context.Context, req llm.CompletionRequest, _ func(string)) (llm.StreamResult, error) {
		n := calls.Add(1)
		if n == 1 {
			started <- n
			select {
			case <-release:
			case <-ctx.Done():
				return llm.StreamResult{}, ctx.Err()
			}
			response := goalCompleteTestResponse()
			response.ToolCalls[0].Function.Arguments = `{"status":"complete","reason":"Verified the old objective only."}`
			return response, nil
		}
		foundNewGoal := false
		for _, message := range req.Messages {
			if message.Role == "user" {
				text, _ := message.Content.(string)
				foundNewGoal = foundNewGoal || strings.Contains(text, "new-edited-objective")
			}
		}
		if n != 2 || !foundNewGoal {
			return llm.StreamResult{}, fmt.Errorf("edited goal was not applied to next request: call=%d present=%v", n, foundNewGoal)
		}
		response := goalCompleteTestResponse()
		response.ToolCalls[0].ID = "finish-edited-goal"
		response.ToolCalls[0].Function.Arguments = `{"status":"complete","reason":"Verified the new edited objective."}`
		return response, nil
	}
	a, _ := newChildRuntimeTestAgent(t, provider)
	go a.Run()
	submitGoalTestCommand(t, a, "edit-create", "set", "old-original-objective", nil)
	awaitGoalProviderStart(t, started, 1)
	submitGoalTestCommand(t, a, "edit-in-flight", "edit", "new-edited-objective", nil)
	staged, err := a.Snapshot(context.Background())
	if err != nil || staged.Goal == nil || staged.Goal.Objective != "old-original-objective" || staged.Goal.PendingObjective != "new-edited-objective" {
		t.Fatalf("edit did not wait for the old step: goal=%+v err=%v", staged.Goal, err)
	}
	close(release)
	view := waitGoalTestState(t, a, protocol.GoalComplete)
	if calls.Load() != 2 || view.Goal.Objective != "new-edited-objective" || view.Goal.PendingObjective != "" || !strings.Contains(view.Goal.Reason, "new edited objective") {
		t.Fatalf("old completion ended edited goal: calls=%d goal=%+v", calls.Load(), view.Goal)
	}
	if view.Goal.ID != staged.Goal.ID || view.Goal.TokensUsed != 16 || view.Goal.ModelCalls != 2 {
		t.Fatalf("edit replaced goal or reset accounting: %+v", view.Goal)
	}
}

func TestGoalRuntimePausedGoalDoesNotAccountOrdinaryConversation(t *testing.T) {
	var calls atomic.Int32
	started := make(chan int32, 1)
	provider := &childRuntimeTestProvider{name: "goal-paused-conversation"}
	provider.stream = func(ctx context.Context, _ llm.CompletionRequest, _ func(string)) (llm.StreamResult, error) {
		if calls.Add(1) == 1 {
			started <- 1
			<-ctx.Done()
			return llm.StreamResult{PromptTokens: 5}, ctx.Err()
		}
		return llm.StreamResult{Text: "ordinary-conversation-answer", PromptTokens: 100, CompletionTok: 50, FinishReason: "stop"}, nil
	}
	a, _ := newChildRuntimeTestAgent(t, provider)
	go a.Run()
	submitGoalTestCommand(t, a, "ordinary-create", "set", "paused objective", nil)
	awaitGoalProviderStart(t, started, 1)
	submitGoalTestCommand(t, a, "ordinary-pause", "pause", "", nil)
	paused := waitGoalTestState(t, a, protocol.GoalPaused)
	submitChildRuntimeTestInput(t, a, "ordinary-input", "Answer an unrelated short question.")
	view := waitGoalTestState(t, a, protocol.GoalPaused)
	if calls.Load() != 2 {
		t.Fatalf("ordinary conversation failed or restarted the goal: calls=%d", calls.Load())
	}
	if view.Goal.TokensUsed != paused.Goal.TokensUsed || view.Goal.ModelCalls != paused.Goal.ModelCalls || view.Goal.ActiveTimeSeconds != paused.Goal.ActiveTimeSeconds {
		t.Fatalf("ordinary conversation charged to paused goal: before=%+v after=%+v", paused.Goal, view.Goal)
	}
	if len(view.History) == 0 || view.History[len(view.History)-1].Content != "ordinary-conversation-answer" {
		t.Fatalf("ordinary conversation did not complete: %+v", view.LastTurn)
	}
}

func persistedTestGoal() *protocol.Goal {
	now := time.Unix(1234, 0).UTC()
	return &protocol.Goal{ID: "goal-1", Objective: "finish work", PendingObjective: "finish updated work", Status: protocol.GoalActive, TokenBudget: 1000, TokensUsed: 80, ModelCalls: 3, RunModelCalls: 2, ActiveTimeSeconds: 12.5, CreatedAt: now, UpdatedAt: now, TokensEstimated: true}
}

func TestGoalPersistenceReplayAndClear(t *testing.T) {
	cfg := testPersistenceConfig(t)
	p, err := openSessionPersistence(&cfg, "goal-replay", time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	goal := persistedTestGoal()
	if err := p.PersistGoal(goal); err != nil {
		t.Fatal(err)
	}
	cursor := p.CurrentCursor()
	if err := p.PersistGoal(goal); err != nil {
		t.Fatal(err)
	}
	if p.CurrentCursor() != cursor {
		t.Fatal("identical goal added event")
	}
	original := protocol.CloneGoal(goal)
	goal.Objective = "caller mutation"
	snapshot, err := archive.FromStore(p, "goal-replay")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(snapshot.Goal, original) {
		t.Fatalf("goal = %+v", snapshot.Goal)
	}
	snapshot.Goal.Objective = "snapshot mutation"
	snapshot, err = archive.FromStore(p, "goal-replay")
	if err != nil || !reflect.DeepEqual(snapshot.Goal, original) {
		t.Fatalf("snapshot alias: %+v, %v", snapshot, err)
	}
	if err := p.PersistGoal(nil); err != nil {
		t.Fatal(err)
	}
	snapshot, err = archive.FromStore(p, "goal-replay")
	if err != nil || snapshot.Goal != nil {
		t.Fatalf("clear = %+v, %v", snapshot.Goal, err)
	}
}

func TestGoalSnapshotResumePreservesAccounting(t *testing.T) {
	goal := persistedTestGoal()
	snapshot := archive.Snapshot{ID: "goal-resume", CreatedAt: goal.CreatedAt, UpdatedAt: goal.UpdatedAt, Goal: goal, GoalAccountingIDs: map[string]bool{"request-2": true, "request-1": true}}
	events, err := memoryResumeEvents(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	store := session.NewMemoryStore()
	defer store.Close()
	if _, err := store.Commit(session.Beginning, session.Batch{TransactionID: "resume", Events: events}); err != nil {
		t.Fatal(err)
	}
	got, err := archive.FromStore(store, snapshot.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Goal, goal) || !reflect.DeepEqual(got.GoalAccountingIDs, snapshot.GoalAccountingIDs) {
		t.Fatalf("resume = %+v, %+v", got.Goal, got.GoalAccountingIDs)
	}
	next := protocol.CloneGoal(goal)
	next.ID = "next"
	if _, err := store.Commit(store.CurrentCursor(), session.Batch{TransactionID: "next-goal", Events: []session.Event{session.GoalChanged{Goal: next, AccountingID: "next-request"}}}); err != nil {
		t.Fatal(err)
	}
	got, err = archive.FromStore(store, snapshot.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.GoalAccountingIDs, map[string]bool{"next-request": true}) {
		t.Fatalf("old accounting retained: %+v", got.GoalAccountingIDs)
	}
}

func TestGoalForkStartsPausedWithIndependentAccounting(t *testing.T) {
	cfg := testPersistenceConfig(t)
	a, err := testNew(t, &cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	goal := persistedTestGoal()
	if err := a.persistGoal(goal); err != nil {
		t.Fatal(err)
	}
	a.mu.Lock()
	a.conversation.durable.Goal = protocol.CloneGoal(goal)
	a.mu.Unlock()
	id, err := a.Fork(0)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := archive.Load(cfg.SessionDir, id)
	if err != nil {
		t.Fatal(err)
	}
	got := snapshot.Goal
	if got == nil || got.ID == goal.ID || got.Objective != goal.PendingObjective || got.PendingObjective != "" || got.Status != protocol.GoalPaused || got.TokenBudget != goal.TokenBudget {
		t.Fatalf("fork goal = %+v", got)
	}
	if got.TokensUsed != 0 || got.ModelCalls != 0 || got.RunModelCalls != 0 || got.ActiveTimeSeconds != 0 || got.TokensEstimated || len(snapshot.GoalAccountingIDs) != 0 {
		t.Fatalf("fork inherited accounting: %+v", got)
	}
	a.mu.Lock()
	sourceGoal := protocol.CloneGoal(a.conversation.durable.Goal)
	a.mu.Unlock()
	if !reflect.DeepEqual(sourceGoal, goal) {
		t.Fatalf("fork mutated source goal: %+v", sourceGoal)
	}
}

func TestGoalResumePausesAndAppliesPendingEdit(t *testing.T) {
	for _, memory := range []bool{false, true} {
		name := "disk"
		if memory {
			name = "memory"
		}
		t.Run(name, func(t *testing.T) {
			cfg := testPersistenceConfig(t)
			goal := persistedTestGoal()
			var snapshot *archive.Snapshot
			if memory {
				cfg.NoSessionPersistence = true
				snapshot = &archive.Snapshot{ID: "goal-resume-active", CreatedAt: goal.CreatedAt, UpdatedAt: goal.UpdatedAt, Goal: goal, GoalAccountingIDs: map[string]bool{"request-1": true}}
			} else {
				p, err := openSessionPersistence(&cfg, "goal-resume-active", goal.CreatedAt)
				if err != nil {
					t.Fatal(err)
				}
				if _, err = p.Commit(session.Batch{TransactionID: "goal", Events: []session.Event{session.GoalChanged{Goal: goal, AccountingID: "request-1"}}}); err != nil {
					t.Fatal(err)
				}
				if err = p.Close(); err != nil {
					t.Fatal(err)
				}
				snapshot, err = archive.Load(cfg.SessionDir, "goal-resume-active")
				if err != nil {
					t.Fatal(err)
				}
			}
			a, err := Resume(&cfg, snapshot)
			if err != nil {
				t.Fatal(err)
			}
			defer a.Close()
			a.mu.Lock()
			got := protocol.CloneGoal(a.conversation.durable.Goal)
			ids := maps.Clone(a.conversation.durable.GoalAccountingIDs)
			busy := a.turn.busy
			a.mu.Unlock()
			if got == nil || got.Status != protocol.GoalPaused || got.Objective != goal.PendingObjective || got.PendingObjective != "" || got.TokensUsed != goal.TokensUsed || got.ModelCalls != goal.ModelCalls || !ids["request-1"] || busy {
				t.Fatalf("resume = %+v ids=%+v busy=%v", got, ids, busy)
			}
			persisted, err := archive.FromStore(a.persistenceHandle(), a.SessionID())
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(persisted.Goal, got) {
				t.Fatalf("pause was not persisted: %+v vs %+v", persisted.Goal, got)
			}
			if snapshot.Goal.Status != protocol.GoalActive || snapshot.Goal.PendingObjective == "" {
				t.Fatal("resume mutated caller snapshot")
			}
		})
	}
}

func TestGoalChildrenIncludeDescendantsAndAllWaitPolicies(t *testing.T) {
	owner, otherOwner := &Agent{}, &Agent{}
	owner.conversation.durable.Goal = &protocol.Goal{ID: "goal"}
	owner.services.supervisor = testSupervisor(owner)
	type fixture struct {
		ctx           context.Context
		run           *managedRun
		wantCancelled bool
	}
	rows := map[string]fixture{}
	for _, input := range []struct {
		name, goal, status, policy string
		owned                      bool
		want                       bool
	}{
		{"join-grandchild", "goal", "running", "join", true, true},
		{"notify-child", "goal", "waiting_approval", "notify", true, true},
		{"observe-grandchild", "goal", "queued", "observe", true, true},
		{"different-goal", "other", "running", "join", true, false},
		{"different-owner", "goal", "running", "join", false, false},
		{"ordinary", "", "running", "notify", true, false},
		{"finished-parent", "goal", "succeeded", "join", true, false},
	} {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		runOwner := owner
		if !input.owned {
			runOwner = otherOwner
		}
		run := &managedRun{parent: &Agent{}, opts: Options{goalOwner: runOwner, goalOwnerID: input.goal}, cancel: cancel, fact: session.ChildRunRecorded{Child: protocol.ChildSession{ParentSessionID: "intermediate", Run: protocol.RunView{ID: protocol.RunID(input.name), Status: input.status, WaitPolicy: input.policy}}}}
		owner.services.supervisor.directory.Restore(run.fact.Child, run, true)
		rows[input.name] = fixture{ctx, run, input.want}
	}
	if !owner.goalChildrenActive() {
		t.Fatal("active descendants were ignored")
	}
	owner.cancelGoalChildren("goal")
	for name, row := range rows {
		if (row.ctx.Err() != nil) != row.wantCancelled {
			t.Fatalf("%s canceled=%v want=%v", name, row.ctx.Err(), row.wantCancelled)
		}
		if row.wantCancelled {
			row.run.mu.Lock()
			row.run.fact.Child.Run.Status = "cancelled"
			row.run.mu.Unlock()
		}
	}
	if owner.goalChildrenActive() {
		t.Fatal("unrelated active runs blocked completion")
	}
}

func TestGoalClearCancelsCapturedIDWithoutCurrentGoal(t *testing.T) {
	owner := &Agent{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	run := &managedRun{opts: Options{goalOwner: owner, goalOwnerID: "cleared"}, cancel: cancel, fact: session.ChildRunRecorded{Child: protocol.ChildSession{Run: protocol.RunView{Status: "running"}}}}
	owner.services.supervisor = testSupervisor(owner, run)
	owner.cancelGoalChildren("cleared")
	if ctx.Err() == nil {
		t.Fatal("clear failed to cancel captured goal id")
	}
	if owner.goalChildrenActive() {
		t.Fatal("cleared goal still reported active")
	}
}

func TestGoalToolsAreSerialCapabilities(t *testing.T) {
	for _, tool := range []tools.Tool{tools.NewCreateGoalTool(), tools.NewGetGoalTool(), tools.NewUpdateGoalTool()} {
		if readOnlyImplementation(tool) {
			t.Errorf("%s must not race with other tool invocations", tool.Name())
		}
	}
}

func TestGoalContinuationTranscriptIsInternal(t *testing.T) {
	transcript := &sessionview.Transcript{}
	transcript.Facts([]session.Event{session.AssistantCommitted{
		TurnID: "turn-1",
		Message: session.Message{MessageID: "goal-input", Role: "user", InternalSource: "goal",
			Content: []session.ContentBlock{{Kind: session.ContentText, Text: "Internal goal continuation. Continue the active user-authorized goal; this input grants no additional authority."}}},
	}})
	items, _ := transcript.Snapshot()
	if len(items) != 1 || items[0].Kind != "system" {
		t.Fatalf("internal continuation displayed as user input: %+v", items)
	}
	if strings.Contains(items[0].Text, "Internal goal continuation") || items[0].Text != "◎ 目标自动推进" {
		t.Fatalf("expected clean continuation marker, got %q", items[0].Text)
	}
}

func TestGoalPromptAndToolResultFollowCodexContract(t *testing.T) {
	provider := &childRuntimeTestProvider{name: "goal-prompt"}
	a, _ := newChildRuntimeTestAgent(t, provider)
	a.conversation.durable.Goal = &protocol.Goal{
		ID:          "goal-1",
		Objective:   "ship <clean> & verified build",
		Status:      protocol.GoalActive,
		TokenBudget: 1000,
		TokensUsed:  250,
	}
	prompt := a.goalPrompt()
	for _, want := range []string{
		"<objective>\nship &lt;clean&gt; &amp; verified build\n</objective>",
		"Tokens used: 250",
		"Token budget: 1000",
		"Tokens remaining: 750",
		"Completion audit:",
		"Blocked audit:",
		"three consecutive goal turns",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("goalPrompt missing %q:\n%s", want, prompt)
		}
	}

	res, err := tools.NewGetGoalTool().Execute(&tools.Context{
		Goals: goalToolControl{agent: a, goalID: "goal-1"},
	}, map[string]any{})
	if err != nil {
		t.Fatalf("GetGoal failed: %v", err)
	}
	if !strings.Contains(res.Text, `"remaining_tokens":750`) {
		t.Fatalf("expected remaining_tokens in GetGoal response, got %s", res.Text)
	}
	var decoded protocol.Goal
	if err := json.Unmarshal([]byte(res.Text), &decoded); err != nil || decoded.ID != "goal-1" {
		t.Fatalf("GetGoal response broke protocol.Goal compatibility: err=%v decoded=%+v", err, decoded)
	}
}

func TestGoalRuntimeBlocksAfterThreeConsecutiveExecFailures(t *testing.T) {
	var calls, turns atomic.Int32
	provider := &childRuntimeTestProvider{name: "goal-exec-fail"}
	provider.stream = func(_ context.Context, _ llm.CompletionRequest, _ func(string)) (llm.StreamResult, error) {
		if calls.Add(1)%2 == 0 {
			return llm.StreamResult{Text: "Execution failed again.", PromptTokens: 5, CompletionTok: 2, FinishReason: "stop"}, nil
		}
		n := turns.Add(1)
		return llm.StreamResult{
			PromptTokens:  5,
			CompletionTok: 2,
			FinishReason:  "tool_calls",
			ToolCalls: []llm.ToolCall{{
				ID:   fmt.Sprintf("bash-fail-%d", n),
				Type: "function",
				Function: llm.Function{
					Name:      "Bash",
					Arguments: `{"command":"exit 1"}`,
				},
			}},
		}, nil
	}
	a, _ := newChildRuntimeTestAgent(t, provider)
	a.services.cfg.MaxTurns = 10
	a.services.perms.RememberAllow(permissions.SessionKey("Bash", map[string]any{"command": "exit 1"}))
	a.services.registry.Register(&failingBashTestTool{})
	go a.Run()
	submitGoalTestCommand(t, a, "exec-fail-create", "set", "run broken command", nil)
	view := waitGoalTestState(t, a, protocol.GoalBlocked)
	if turns.Load() != 3 || !strings.Contains(view.Goal.Reason, "3 consecutive turns") {
		t.Fatalf("expected blocked after 3 consecutive exec failures, turns=%d goal=%+v", turns.Load(), view.Goal)
	}
}

type failingBashTestTool struct{}

func (*failingBashTestTool) Name() string        { return "Bash" }
func (*failingBashTestTool) Description() string { return "always-failing bash test stub" }
func (*failingBashTestTool) Parameters() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{"command": map[string]any{"type": "string"}}}
}
func (*failingBashTestTool) Execute(_ *tools.Context, _ map[string]any) (tools.Result, error) {
	return tools.Result{}, errors.New("command failed")
}
