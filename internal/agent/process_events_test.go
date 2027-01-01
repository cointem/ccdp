package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ccdp/internal/llm"
	"ccdp/internal/messages"
	"ccdp/internal/permissions"
	"ccdp/internal/prompt"
	"ccdp/internal/protocol"
	"ccdp/internal/session"
	"ccdp/internal/session/archive"
	"ccdp/internal/session/journal"
	"ccdp/internal/tooling"
	"ccdp/internal/tools"
)

func TestProcessResumeMarksUnattachedCommandUnknownOnce(t *testing.T) {
	a := newJournalRuntimeAgent(t, &childRuntimeTestProvider{name: "process-resume", stream: func(context.Context, llm.CompletionRequest, func(string)) (llm.StreamResult, error) {
		t.Error("recovery started a model request")
		return llm.StreamResult{}, nil
	}})
	state := protocol.ProcessState{ProcessOutput: protocol.ProcessOutput{ID: "p.previous.owner.command", Status: "registered"}, ProcessInfo: protocol.ProcessInfo{Origin: "tool:turn-1:step-1:bash", Command: "cat"}, Revision: 1}
	if r := a.commitProcessFact(processFactRequested{fact: protocol.ProcessEvent{Kind: "registered", State: state}}); r.err != nil {
		t.Fatal(r.err)
	}
	cfg, id := a.configSnapshot(), a.SessionID()
	a.Close()
	saved, err := archive.Load(cfg.SessionDir, id)
	if err != nil {
		t.Fatal(err)
	}
	resumed, err := Resume(&cfg, saved)
	if err != nil {
		t.Fatal(err)
	}
	defer resumed.Close()
	resumed.mu.Lock()
	proc := resumed.conversation.durable.Processes[state.ID]
	resumed.mu.Unlock()
	if proc.State.Status != "unknown" || !proc.State.Released || proc.Result == nil || proc.Projected {
		t.Fatalf("incorrect recovery: %+v", proc)
	}
	before := resumed.persistenceHandle().CurrentCursor()
	if err := resumed.recoverProcesses(); err != nil {
		t.Fatal(err)
	}
	if resumed.persistenceHandle().CurrentCursor() != before {
		t.Fatal("recovery duplicated facts")
	}
}

func TestBashProgressDoesNotAddModelRequests(t *testing.T) {
	f := &fakeLLM{script: []string{"tool:Bash|command=printf first && sleep 0.8 && printf last", "text:done"}}
	a, events := newTestAgent(t, f)
	go a.Run()
	submitTestInput(t, a, "run the test")
	saw := drainUntil(t, events, 15*time.Second, func(ev protocol.EventView) bool { return ev.Kind == protocol.EventTurnDone })
	progress, starts := false, 0
	for _, event := range saw {
		if event.Kind == protocol.EventToolStarted {
			starts++
		}
		if event.Kind == protocol.EventToolProgress && event.Tool != nil && strings.Contains(event.Tool.Output, "first") {
			progress = true
		}
	}
	f.mu.Lock()
	calls := f.calls
	f.mu.Unlock()
	if !progress || starts != 1 || calls != 2 {
		t.Fatalf("progress=%v tools=%d model_requests=%d", progress, starts, calls)
	}
	for _, message := range a.History() {
		if message.Role == messages.RoleTool {
			if message.Content != "Exit code: 0\nfirstlast" {
				t.Fatalf("model received an unfinished result: %s", message.Content)
			}
		}
	}
}

func TestProcessCompletionIsDurableAndDoesNotStartTurn(t *testing.T) {
	f := &fakeLLM{}
	a, _ := newTestAgent(t, f)
	ctx := &tools.Context{WorkingDir: a.configSnapshot().Workspace}
	a.bindProcessEvents(ctx, messages.ToolCall{ID: "bash", Name: "Bash"}, toolJournalContext{turnID: "turn-1", stepID: "step-1"})
	state := protocol.ProcessState{ProcessOutput: protocol.ProcessOutput{ID: "p.test.owner.command", Status: "registered"}, ProcessInfo: protocol.ProcessInfo{Origin: ctx.ProcessOrigin, Command: "build"}, Revision: 1}
	if _, err := ctx.ProcessEvent(protocol.ProcessEvent{Kind: "registered", State: state}); err != nil {
		t.Fatal(err)
	}
	state.Status = "exited"
	state.Output = "done"
	state.ResultID = "result." + state.ID
	state.Revision++
	for i := 0; i < 2; i++ {
		if _, err := ctx.ProcessEvent(protocol.ProcessEvent{Kind: "finished", State: state}); err != nil {
			t.Fatal(err)
		}
	}
	records, err := a.persistenceHandle().Read(session.Beginning)
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, r := range records {
		switch session.EventPointer(r.Event).(type) {
		case *session.ProcessFinished:
			count++
		case *session.InputQueued:
			t.Fatal("completion created an input")
		}
	}
	f.mu.Lock()
	calls := f.calls
	f.mu.Unlock()
	if count != 1 || calls != 0 {
		t.Fatalf("finished=%d requests=%d", count, calls)
	}
	a.mu.Lock()
	proc := a.conversation.durable.Processes[state.ID]
	a.mu.Unlock()
	if proc.Projected || proc.Result == nil {
		t.Fatal("completion was lost or consumed before projection")
	}
}

func TestProcessCompletionAndWaitAppearOnceInProviderRequest(t *testing.T) {
	var a *Agent
	requests := 0
	counts := make(chan int, 1)
	const sentinel = "UNIQUE_BACKGROUND_COMPLETION_PAYLOAD"
	provider := &childRuntimeTestProvider{name: "review-duplicate", stream: func(ctx context.Context, req llm.CompletionRequest, _ func(string)) (llm.StreamResult, error) {
		requests++
		call := func(name, args string) llm.StreamResult {
			return llm.StreamResult{ToolCalls: []llm.ToolCall{{ID: fmt.Sprintf("probe-%d", requests), Type: "function", Function: llm.Function{Name: name, Arguments: llm.ArgumentsJSON(args)}}}, FinishReason: "tool_calls"}
		}
		if requests == 1 {
			return call("Bash", `{"command":"cat","stdin":"pipe"}`), nil
		}
		if requests == 2 {
			var process protocol.ProcessOutput
			for _, message := range a.History() {
				if message.Role == messages.RoleTool {
					if _, value, ok := strings.Cut(message.Content, "process_id="); ok {
						process.ID = strings.Fields(value)[0]
					}
				}
			}
			if process.ID == "" {
				return llm.StreamResult{}, fmt.Errorf("missing process handle")
			}
			toolCtx := a.services.resources.Context(ctx, a.configSnapshot().Workspace, a.currentSandbox())
			toolCtx.Args = map[string]any{"id": process.ID, "action": "write", "input": sentinel, "eof": true}
			if _, err := executeToolText(tools.NewProcessTool(), toolCtx); err != nil {
				return llm.StreamResult{}, err
			}
			deadline := time.Now().Add(5 * time.Second)
			for time.Now().Before(deadline) {
				a.mu.Lock()
				pending := a.conversation.durable.Processes[process.ID]
				a.mu.Unlock()
				if pending.Result != nil {
					return call("Process", fmt.Sprintf(`{"id":%q,"action":"wait"}`, process.ID)), nil
				}
				time.Sleep(time.Millisecond)
			}
			return llm.StreamResult{}, fmt.Errorf("completion was not queued")
		}
		encoded, _ := json.Marshal(req.Messages)
		counts <- strings.Count(string(encoded), sentinel)
		return llm.StreamResult{Text: "done", FinishReason: "stop"}, nil
	}}
	a = newJournalRuntimeAgent(t, provider)
	a.services.cfg.MaxTurns = 4
	events := watchTestEvents(t, a)
	submitJournalRuntimeInput(t, a)
	drainUntil(t, events, 15*time.Second, func(e protocol.EventView) bool { return e.Kind == protocol.EventTurnDone })
	select {
	case count := <-counts:
		if count != 1 {
			t.Fatalf("same completion payload appeared %d times in the next model request", count)
		}
	default:
		t.Fatal("model did not reach verification request")
	}
}

func TestProcessProjectionFailureIsAtomic(t *testing.T) {
	for _, failure := range []session.EventType{session.EventTypeProcessRegistered, session.EventTypeProcessStarted, session.EventTypeProcessFinished, session.EventTypeProcessResultsProjected} {
		t.Run(string(failure), func(t *testing.T) {
			var calls atomic.Int32
			provider := &childRuntimeTestProvider{name: "process-fault", stream: func(context.Context, llm.CompletionRequest, func(string)) (llm.StreamResult, error) {
				if calls.Add(1) > 1 {
					return llm.StreamResult{Text: "done", FinishReason: "stop"}, nil
				}
				return llm.StreamResult{ToolCalls: []llm.ToolCall{{ID: "command", Type: "function", Function: llm.Function{Name: "Bash", Arguments: llm.ArgumentsJSON(`{"command":"printf committed > marker; printf payload"}`)}}}, FinishReason: "tool_calls"}, nil
			}}
			a := newJournalRuntimeAgent(t, provider)
			backend := journalBackend(t, a.persistenceHandle())
			backend.mu.Lock()
			backend.store = requestJournalFailEventStore{Store: backend.store, event: failure}
			backend.mu.Unlock()
			submitJournalRuntimeInput(t, a)
			view := waitJournalRuntimeIdle(t, a)
			if view.LastTurn.Status != protocol.TurnFailed || calls.Load() != 1 {
				t.Fatalf("failed commit continued: %+v requests=%d", view.LastTurn, calls.Load())
			}
			if failure == session.EventTypeProcessRegistered {
				if _, err := os.Stat(filepath.Join(a.configSnapshot().Workspace, "marker")); !os.IsNotExist(err) {
					t.Fatal("dispatch preceded durable registration", err)
				}
			}
			a.mu.Lock()
			state := a.conversation.durable.Clone()
			a.mu.Unlock()
			for _, p := range state.Processes {
				if p.Projected {
					t.Fatal("failed batch consumed result")
				}
				if failure == session.EventTypeProcessResultsProjected && p.Result == nil {
					t.Fatal("raw completion lost")
				}
			}
			rows, err := a.persistenceHandle().Read(session.Beginning)
			if err != nil {
				t.Fatal(err)
			}
			for _, r := range rows {
				if r.Event.Type() == session.EventTypeToolResultsProjected {
					t.Fatal("partial projection committed before delivery failure")
				}
			}
		})
	}
}

func TestProcessPendingBudgetCancellationAndRepeatedWait(t *testing.T) {
	a := newJournalRuntimeAgent(t, &childRuntimeTestProvider{name: "process-budget", stream: func(context.Context, llm.CompletionRequest, func(string)) (llm.StreamResult, error) {
		t.Error("unexpected model request")
		return llm.StreamResult{}, nil
	}})
	state := protocol.ProcessState{ProcessOutput: protocol.ProcessOutput{ID: "p.budget.owner.command", Status: "registered"}, ProcessInfo: protocol.ProcessInfo{Origin: "tool:turn-1:step-1:command"}, Revision: 1}
	if r := a.commitProcessFact(processFactRequested{fact: protocol.ProcessEvent{Kind: "registered", State: state}}); r.err != nil {
		t.Fatal(r.err)
	}
	state.Status = "exited"
	state.ResultID = "result." + state.ID
	state.Output = "ONE_AUTOMATIC_PAYLOAD"
	state.Revision++
	if r := a.commitProcessFact(processFactRequested{fact: protocol.ProcessEvent{Kind: "finished", State: state}}); r.err != nil {
		t.Fatal(r.err)
	}
	a.mu.Lock()
	a.services.cfg.MaxToolOutputBytesPerTurn = 4
	a.mu.Unlock()
	if err := a.projectPendingProcesses(); err != nil {
		t.Fatal(err)
	}
	a.mu.Lock()
	p := a.conversation.durable.Processes[state.ID]
	a.mu.Unlock()
	if p.Projected {
		t.Fatal("unrepresentable result was consumed")
	}
	a.mu.Lock()
	a.services.cfg.MaxToolOutputBytesPerTurn = 64000
	a.turn.interruptFlag = true
	a.mu.Unlock()
	if err := a.projectPendingProcesses(); err != nil {
		t.Fatal(err)
	}
	a.mu.Lock()
	p = a.conversation.durable.Processes[state.ID]
	a.turn.interruptFlag = false
	a.mu.Unlock()
	if p.Projected {
		t.Fatal("cancelled boundary consumed result")
	}
	if err := a.projectPendingProcesses(); err != nil {
		t.Fatal(err)
	}
	if err := a.projectPendingProcesses(); err != nil {
		t.Fatal(err)
	}
	a.mu.Lock()
	p = a.conversation.durable.Processes[state.ID]
	a.mu.Unlock()
	if !p.Projected {
		t.Fatal("pending result never delivered")
	}
	calls := []messages.ToolCall{{ID: "wait", Name: "Process"}}
	result := tooling.Result{Process: &p.State.ProcessOutput, CompletionIDs: []string{state.ID}, Status: "success"}
	projected := a.projectToolsFromWorker(toolJournalContext{turnID: "turn-2", stepID: "step-2", maxOutputBytes: 64000}, calls, []tooling.Result{result})
	if projected.err != nil {
		t.Fatal(projected.err)
	}
	if strings.Contains(projected.results[0].Output, state.Output) || !strings.Contains(projected.results[0].Output, p.State.OutputID) {
		t.Fatal("repeat wait lost reference or duplicated payload", projected.results)
	}
	count := 0
	for _, m := range a.History() {
		count += strings.Count(m.Content, state.Output)
	}
	if count != 1 {
		t.Fatalf("automatic delivery count=%d", count)
	}
	page, err := a.readOutput(context.Background(), p.State.OutputID, 0, 8192)
	if err != nil || !strings.Contains(page.Text, state.Output) {
		t.Fatalf("durable result unreadable: %+v %v", page, err)
	}
}

func TestCodeModeProcessCompletionRetainsHostReferencesWithoutEmit(t *testing.T) {
	for _, code := range []string{`await tools.Bash({command:"printf code-data"});`, `const r=await tools.Bash({command:"printf code-data"}); text(r.data.output); text({process_id:"forged",result_id:"forged"}); throw Error("after execution");`} {
		t.Run(fmt.Sprintf("emit-%t", strings.Contains(code, "text(")), func(t *testing.T) {
			a, _, _ := codeAgent(t, `text("unused")`, nil)
			result := a.executeToolResultWithJournal(messages.ToolCall{ID: "run", Name: "RunCode", Arguments: map[string]any{"code": code}}, toolJournalContextForStep(testToolStep(t, a)))
			if result.Code == nil || len(result.Code.Completed) != 1 || result.Code.Completed[0].ID == "forged" || result.Code.Completed[0].OutputID == "" {
				t.Fatalf("missing host-owned completion: %+v", result)
			}
			if strings.Contains(code, "text(") && (len(result.Code.Outputs) < 1 || string(result.Code.Outputs[0]) != `"code-data"`) {
				t.Fatal("script lost real child data", result.Code)
			}
			a.mu.Lock()
			p := a.conversation.durable.Processes[result.Code.Completed[0].ID]
			a.mu.Unlock()
			if p.Projected {
				t.Fatal("script execution consumed completion before outer projection")
			}
		})
	}
}

type pagingStore struct {
	session.Store
	reads atomic.Int64
}

func (s *pagingStore) Read(cursor session.Cursor) ([]session.Record, error) {
	s.reads.Add(1)
	return s.Store.Read(cursor)
}

type pagingArtifacts struct {
	journal.ArtifactAccess
	fullReads atomic.Int64
	pageBytes atomic.Int64
}

func (s *pagingArtifacts) Read(ref session.BlobRef, limit int64) ([]byte, error) {
	s.fullReads.Add(1)
	return s.ArtifactAccess.Read(ref, limit)
}

func (s *pagingArtifacts) ReadRange(ref session.BlobRef, offset int64, limit int) ([]byte, error) {
	data, err := s.ArtifactAccess.ReadRange(ref, offset, limit)
	s.pageBytes.Add(int64(len(data)))
	return data, err
}

func TestReadOutputPagesWithoutCopyingHistoryOrFullBlob(t *testing.T) {
	for _, memory := range []bool{false, true} {
		t.Run(fmt.Sprint(memory), func(t *testing.T) {
			a, _ := sessionRepairAgent(t, memory)
			ref := saveTestOutput(t, a, strings.Repeat("x", 8<<20))
			history := sessionRepairHistory(100)
			history[0].SourceOutputs = []messages.OutputReference{ref}
			sessionRepairSeed(t, a, history)
			backend := journalBackend(t, a.persistenceHandle())
			backend.mu.Lock()
			store := &pagingStore{Store: backend.store}
			blobs := &pagingArtifacts{ArtifactAccess: backend.blobs}
			backend.store, backend.blobs = store, blobs
			backend.mu.Unlock()
			for i := range 3 {
				page, err := a.readOutput(context.Background(), ref.Hash, int64(i*16384), 16384)
				if err != nil || len(page.Text) != 16384 || page.Next != int64((i+1)*16384) {
					t.Fatalf("page %d: %+v, %v", i, page, err)
				}
			}
			if store.reads.Load() != 0 || blobs.fullReads.Load() != 0 || blobs.pageBytes.Load() > 3*(16384+4) {
				t.Fatalf("paging did whole-state work: log reads=%d full reads=%d page bytes=%d", store.reads.Load(), blobs.fullReads.Load(), blobs.pageBytes.Load())
			}
		})
	}
}

func TestCompletedCommandOutputSurvivesLogRelease(t *testing.T) {
	a, _ := sessionRepairAgent(t, false)
	a.services.perms.SetMode(permissions.ModeAuto)
	command := "i=0; while [ \"$i\" -lt 1000 ]; do printf 'retained line\\n'; i=$((i+1)); done"
	call := messages.ToolCall{ID: "saved-log", Name: "Bash", Arguments: map[string]any{"command": command}}
	result := a.executeToolResultWithJournal(call, toolJournalContextForStep(testToolStep(t, a)))
	if result.IsError || result.Process == nil || !result.Process.Terminal() || result.OutputID != result.Process.OutputID {
		t.Fatalf("missing durable command log: %+v", result)
	}
	stop := messages.ToolCall{ID: "release-log", Name: "Process", Arguments: map[string]any{"id": result.Process.ID, "action": "stop"}}
	stopped := a.executeToolResultWithJournal(stop, toolJournalContextForStep(testToolStep(t, a)))
	if stopped.IsError {
		t.Fatal(stopped.Output)
	}
	if _, err := os.Stat(result.Process.Log); !os.IsNotExist(err) {
		t.Fatalf("temporary log was not released: %v", err)
	}
	page, err := a.readOutput(context.Background(), result.OutputID, 0, 65536)
	if err != nil || page.More || page.Text != strings.Repeat("retained line\n", 1000) {
		t.Fatalf("completed output was lost after release: bytes=%d, %v", len(page.Text), err)
	}
}

func saveTestOutput(t *testing.T, a *Agent, text string) messages.OutputReference {
	t.Helper()
	blobs, err := a.persistenceHandle().RequestArtifacts()
	if err != nil {
		t.Fatal(err)
	}
	ref, err := blobs.PutContext(context.Background(), []byte(text))
	if err != nil {
		t.Fatal(err)
	}
	return messages.OutputReference{Hash: ref.Hash, Size: ref.Size, MediaType: "text/plain"}
}

func TestReadOutputSurvivesForkAndSourceClose(t *testing.T) {
	for _, memory := range []bool{false, true} {
		t.Run(fmt.Sprintf("memory=%t", memory), func(t *testing.T) {
			a, cfg := sessionRepairAgent(t, memory)
			text := "中文原文\n" + strings.Repeat("full output\n", 1000)
			ref := saveTestOutput(t, a, text)
			// A compacted summary must carry references even though the original
			// tool messages are no longer in the forked history.
			if err := a.appendHistory(messages.Message{Role: messages.RoleUser, Content: "earlier result: " + ref.Hash,
				SourceOutputs: []messages.OutputReference{ref}}); err != nil {
				t.Fatal(err)
			}
			unreferenced := saveTestOutput(t, a, "request secret, not tool output")
			if _, err := a.readOutput(context.Background(), unreferenced.Hash, 0, 10); err == nil {
				t.Fatal("unreferenced artifact exposed")
			}
			forkID, err := a.Fork(-1)
			if err != nil {
				t.Fatal(err)
			}
			fork, err := a.OpenSession(forkID)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(fork.Close)
			if err := a.CloseContext(context.Background()); err != nil {
				t.Fatal(err)
			}
			var restored strings.Builder
			var offset int64
			for {
				page, err := fork.readOutput(context.Background(), ref.Hash, offset, 7)
				if err != nil {
					t.Fatal(err)
				}
				restored.WriteString(page.Text)
				if page.Total != int64(len(text)) || page.Next <= offset && page.More {
					t.Fatalf("bad cursor: %+v", page)
				}
				offset = page.Next
				if !page.More {
					break
				}
			}
			if restored.String() != text {
				t.Fatal("fork lost original output")
			}
			if _, err := fork.readOutput(context.Background(), ref.Hash, 1, 10); err == nil {
				t.Fatal("accepted a cursor inside a UTF-8 character")
			}
			if memory {
				if _, err := os.Stat(cfg.SessionDir); !os.IsNotExist(err) {
					t.Fatalf("NoSession wrote a directory: %v", err)
				}
			}
		})
	}
}

func TestPruneToolOutputsPreservesUnsafeAndRecentGroups(t *testing.T) {
	a, _ := sessionRepairAgent(t, true)
	text := strings.Repeat("original data ", 1000)
	ref := saveTestOutput(t, a, text)
	var history []messages.Message
	for i := 0; i < 7; i++ {
		call := messages.ToolCall{ID: fmt.Sprint(i), Name: "Read", Arguments: map[string]any{}}
		assistant := messages.AssistantWithTools("next", []messages.ToolCall{call})
		assistant.ProviderContent = []json.RawMessage{json.RawMessage(`{"type":"thinking","thinking":"reason","signature":"signed"}`)}
		result := messages.NewToolResult(call, text, i == 1)
		copy := ref
		result.OutputRef = &copy
		if i == 2 {
			result.OutputRef.Hash = strings.Repeat("0", 64) // valid identity, missing data
		}
		if i == 3 {
			result.ProviderContent = []json.RawMessage{json.RawMessage(`{"opaque":"untouched"}`)}
		}
		history = append(history, assistant, result)
	}
	history = append(history, messages.Message{Role: messages.RoleUser, Content: "latest exact request"},
		messages.AssistantWithTools("pending", []messages.ToolCall{{ID: "pending", Name: "Read"}}))
	before := messages.Clone(history)
	cleaned, changed := a.pruneToolOutputs(context.Background(), history, 4)
	if !changed || !strings.Contains(cleaned[1].Content, ref.Hash) || !cleaned[1].DisplayTruncated {
		t.Fatal("old successful output was not replaced with a usable reference")
	}
	for _, index := range []int{0, 3, 5, 7, len(history) - 3, len(history) - 2, len(history) - 1} {
		if !reflect.DeepEqual(cleaned[index], history[index]) {
			t.Fatalf("changed protected message %d", index)
		}
	}
	if !reflect.DeepEqual(before, history) {
		t.Fatal("candidate mutated original history")
	}
}

func TestFailedSummaryDoesNotCommitPrunedCandidate(t *testing.T) {
	provider := &childRuntimeTestProvider{name: "incomplete-summary", stream: func(context.Context, llm.CompletionRequest, func(string)) (llm.StreamResult, error) {
		return llm.StreamResult{Text: "incomplete", FinishReason: "length"}, nil
	}}
	a := newJournalRuntimeAgent(t, provider)
	output := strings.Repeat("old successful output ", 1000)
	ref := saveTestOutput(t, a, output)
	for i := 0; i < 6; i++ {
		call := messages.ToolCall{ID: fmt.Sprint(i), Name: "Read", Arguments: map[string]any{}}
		result := messages.NewToolResult(call, output, false)
		result.OutputRef = &ref
		if err := a.appendHistory(messages.AssistantWithTools("", []messages.ToolCall{call}), result); err != nil {
			t.Fatal(err)
		}
	}
	before := a.History()
	if err := a.compactContext(context.Background()); err == nil {
		t.Fatal("incomplete summary accepted")
	}
	if !reflect.DeepEqual(before, a.History()) {
		t.Fatal("failed summary committed a partially prepared replacement")
	}
}

func TestForkBranchSummaryKeepsAbandonedOutputReferences(t *testing.T) {
	provider := &childRuntimeTestProvider{name: "branch-output-summary", stream: func(context.Context, llm.CompletionRequest, func(string)) (llm.StreamResult, error) {
		return llm.StreamResult{Text: "A result from the abandoned direction remains useful.", FinishReason: "stop"}, nil
	}}
	a := newJournalRuntimeAgent(t, provider)
	ref := saveTestOutput(t, a, "original abandoned result")
	call := messages.ToolCall{ID: "abandoned", Name: "Read", Arguments: map[string]any{}}
	result := messages.NewToolResult(call, "preview", false)
	result.OutputRef = &ref
	if err := a.appendHistory(messages.Message{Role: messages.RoleUser, Content: "fork here"},
		messages.AssistantWithTools("", []messages.ToolCall{call}), result); err != nil {
		t.Fatal(err)
	}
	id, err := a.Fork(1)
	if err != nil {
		t.Fatal(err)
	}
	fork, err := a.OpenSession(id)
	if err != nil {
		t.Fatal(err)
	}
	defer fork.Close()
	if err := a.CloseContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	page, err := fork.readOutput(context.Background(), ref.Hash, 0, 1024)
	if err != nil || page.Text != "original abandoned result" {
		t.Fatalf("branch summary dropped source output: %+v %v", page, err)
	}
}

func TestContextPreparationCountsWholeRequestAndCanSkipSummary(t *testing.T) {
	var summaries int
	provider := &childRuntimeTestProvider{name: "no-summary-needed", stream: func(context.Context, llm.CompletionRequest, func(string)) (llm.StreamResult, error) {
		summaries++
		return llm.StreamResult{}, errors.New("summary should not be needed")
	}}
	a := newJournalRuntimeAgent(t, provider)
	a.services.cfg.ContextWindow = 8000
	a.services.cfg.CompactThreshold = .8
	a.services.cfg.KeepAfterCompact = 4
	oldOutput := strings.Repeat("data evidence ", 2000)
	ref := saveTestOutput(t, a, oldOutput)
	for i := 0; i < 4; i++ {
		call := messages.ToolCall{ID: fmt.Sprint(i), Name: "Read", Arguments: map[string]any{}}
		result := messages.NewToolResult(call, oldOutput, false)
		result.OutputRef = &ref
		if err := a.appendHistory(messages.AssistantWithTools("inspect", []messages.ToolCall{call}), result); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 4; i++ {
		if err := a.appendHistory(messages.Message{Role: messages.RoleUser, Content: "keep this recent constraint"}); err != nil {
			t.Fatal(err)
		}
	}
	cfg := a.configSnapshot()
	req, buildErr := prompt.Build(cfg, cfg.Model, "instructions", a.History(), nil, a.frozenImageBytes)
	if buildErr != nil {
		t.Fatal(buildErr)
	}
	req.MaxTokens = intPtr(512)
	if !a.needsContextPreparation(req) {
		t.Fatal("large frozen request not recognized")
	}
	changed, err := a.prepareContextForRequest(context.Background(), req, false)
	if err != nil || !changed || summaries != 0 {
		t.Fatalf("cleanup failed or unnecessarily summarized: changed=%t summaries=%d err=%v", changed, summaries, err)
	}
	before := a.History()
	tooLarge := llm.CompletionRequest{Messages: []llm.ChatMessage{{Role: "system", Content: strings.Repeat("fixed instructions ", 10000)}}}
	if !a.needsContextPreparation(tooLarge) {
		t.Fatal("system instructions omitted from threshold")
	}
	if changed, err := a.prepareContextForRequest(context.Background(), tooLarge, true); changed || !errors.Is(err, llm.ErrContextWindowExceeded) {
		t.Fatalf("irreducible request should fail directly: changed=%t err=%v", changed, err)
	}
	if summaries != 0 || !reflect.DeepEqual(before, a.History()) {
		t.Fatal("irreducible fixed context changed history or requested a summary")
	}
}

func TestToolOutputBudgetPreservesSessionArtifacts(t *testing.T) {
	for _, memory := range []bool{false, true} {
		t.Run(map[bool]string{false: "disk", true: "memory"}[memory], func(t *testing.T) {
			cfg := isolatedTestConfig(t, "output-budget-model")
			cfg.NoSessionPersistence = memory
			cfg.AlwaysAllow = []string{"OutputFixture"}
			cfg.MaxResultSizeBytes = 1024
			cfg.MaxToolOutputBytesPerTurn = 1500
			var requests atomic.Int32
			provider := &childRuntimeTestProvider{name: cfg.Model, stream: func(context.Context, llm.CompletionRequest, func(string)) (llm.StreamResult, error) {
				if requests.Add(1) > 1 {
					return llm.StreamResult{Text: "done", FinishReason: "stop"}, nil
				}
				calls := make([]llm.ToolCall, 0, 2)
				for _, id := range []string{"../../escaped", "same-call-id"} {
					calls = append(calls, llm.ToolCall{ID: id, Type: "function", Function: llm.Function{Name: "OutputFixture", Arguments: llm.ArgumentsJSON(`{}`)}})
				}
				return llm.StreamResult{FinishReason: "tool_calls", ToolCalls: calls}, nil
			}}
			models := llm.NewModelRegistry()
			models.Register(provider)
			models.Route(cfg.Model, provider.Name())
			a, err := testNewWithOptions(t, &cfg, Options{EffectiveConfigFrozen: true, ProviderRegistry: models})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(a.Close)
			full := strings.Repeat("output ", 1024)
			a.services.registry.Register(&codeFixtureTool{name: "OutputFixture", text: full})
			submitJournalRuntimeInput(t, a)
			view := waitJournalRuntimeIdle(t, a)
			if view.LastTurn.Status != protocol.TurnSucceeded || requests.Load() != 2 {
				t.Fatalf("tool turn failed: %+v; requests=%d", view.LastTurn, requests.Load())
			}

			count, total := 0, 0
			for _, message := range a.History() {
				if message.Role != messages.RoleTool {
					continue
				}
				count++
				total += len(message.Content)
				if len(message.Content) > cfg.MaxResultSizeBytes {
					t.Fatalf("single result exceeds budget: %d", len(message.Content))
				}
			}
			if count != 2 || total == 0 || total > cfg.MaxToolOutputBytesPerTurn {
				t.Fatalf("projected results=%d bytes=%d", count, total)
			}

			p := a.persistenceHandle()
			records, err := p.Read(session.Beginning)
			if err != nil {
				t.Fatal(err)
			}
			artifacts, err := p.RequestArtifacts()
			if err != nil {
				t.Fatal(err)
			}
			finished := 0
			for _, record := range records {
				fact, ok := record.Event.(*session.ToolFinished)
				if !ok {
					continue
				}
				finished++
				if fact.Status != "success" || fact.RawOutput == nil {
					t.Fatalf("projection changed execution outcome: %+v", fact)
				}
				raw, err := artifacts.Read(*fact.RawOutput, int64(len(full)))
				if err != nil || string(raw) != full {
					t.Fatalf("complete output was not retained: bytes=%d err=%v", len(raw), err)
				}
			}
			if finished != 2 {
				t.Fatalf("finished calls=%d", finished)
			}
			for _, name := range []string{"escaped.txt", "outputs"} {
				if _, err := os.Stat(filepath.Join(cfg.SessionDir, name)); !os.IsNotExist(err) {
					t.Fatalf("call ID created a legacy output path %q: %v", name, err)
				}
			}
			sessionPath := filepath.Join(cfg.SessionDir, a.SessionID())
			if memory {
				if _, err := os.Stat(cfg.SessionDir); !os.IsNotExist(err) {
					t.Fatalf("memory output created session files: %v", err)
				}
			} else if _, err := os.Stat(sessionPath); err != nil {
				t.Fatalf("missing session-owned storage: %v", err)
			}
		})
	}
}

func TestLoadSessionRejectsTraversalID(t *testing.T) {
	if _, err := archive.Load(t.TempDir(), "../outside"); err == nil {
		t.Fatal("expected traversal session id to be rejected")
	}
}

func TestForegroundBashPromotesToBackgroundOnSteerAndHoldsTurn(t *testing.T) {
	var a *Agent
	var mu sync.Mutex
	var gateFile string
	step := 0
	sawSteer1 := make(chan struct{})
	sawSteer2 := make(chan struct{})
	sawCompletion := false
	var step4Messages []string

	provider := &childRuntimeTestProvider{
		name: "steer-promote-bg",
		stream: func(_ context.Context, req llm.CompletionRequest, _ func(string)) (llm.StreamResult, error) {
			mu.Lock()
			step++
			cur := step
			gf := gateFile
			mu.Unlock()
			switch cur {
			case 1:
				cmdText := fmt.Sprintf("printf boot && while [ ! -f %q ]; do sleep 0.05; done && printf finished", gf)
				args, _ := json.Marshal(map[string]any{"command": cmdText, "description": "long build"})
				return llm.StreamResult{ToolCalls: []llm.ToolCall{{ID: "bash-1", Type: "function", Function: llm.Function{Name: "Bash", Arguments: llm.ArgumentsJSON(args)}}}, FinishReason: "tool_calls"}, nil
			case 2:
				foundSteer, foundMoved := false, false
				for _, m := range req.Messages {
					content := fmt.Sprint(m.Content)
					if m.Role == "user" && strings.Contains(content, "steer one") {
						foundSteer = true
					}
					if m.Role == "tool" && strings.Contains(content, "Moved to background") {
						foundMoved = true
					}
				}
				if !foundSteer || !foundMoved {
					return llm.StreamResult{}, fmt.Errorf("step 2 missing steer (%v) or background promotion (%v)", foundSteer, foundMoved)
				}
				close(sawSteer1)
				return llm.StreamResult{Text: "got steer one while build runs", FinishReason: "stop"}, nil
			case 3:
				foundSteer2 := false
				for _, m := range req.Messages {
					if m.Role == "user" && strings.Contains(fmt.Sprint(m.Content), "steer two") {
						foundSteer2 = true
					}
				}
				if !foundSteer2 {
					return llm.StreamResult{}, fmt.Errorf("step 3 missing steer two")
				}
				close(sawSteer2)
				return llm.StreamResult{Text: "got steer two while waiting", FinishReason: "stop"}, nil
			case 4:
				for _, m := range req.Messages {
					content := fmt.Sprint(m.Content)
					mu.Lock()
					step4Messages = append(step4Messages, m.Role+":"+content)
					if m.Role == "user" && strings.Contains(content, protocol.ProcessCompletionLabel) && strings.Contains(content, "finished") {
						sawCompletion = true
					}
					mu.Unlock()
				}
				return llm.StreamResult{Text: "build finished", FinishReason: "stop"}, nil
			default:
				return llm.StreamResult{Text: "unexpected extra call", FinishReason: "stop"}, nil
			}
		},
	}
	a = newJournalRuntimeAgent(t, provider)
	a.mu.Lock()
	a.services.cfg.MaxTurns = 6
	a.mu.Unlock()
	mu.Lock()
	gateFile = filepath.Join(a.configSnapshot().Workspace, "release-build")
	mu.Unlock()
	sub, err := a.Watch(context.Background(), protocol.Cursor{})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()

	submitChildRuntimeTestInput(t, a, "initial-run", "start the long build")
	// Wait until the Bash tool starts running.
	deadline := time.After(5 * time.Second)
	for {
		select {
		case u := <-sub.Updates():
			if u.Type == protocol.UpdateStream && u.Event != nil && u.Event.Kind == protocol.EventToolStarted {
				goto sendSteer1
			}
		case <-deadline:
			t.Fatal("timed out waiting for Bash to start")
		}
	}
sendSteer1:
	time.Sleep(120 * time.Millisecond)
	submitChildRuntimeTestInput(t, a, "steer-1", "steer one")
	select {
	case <-sawSteer1:
	case <-time.After(5 * time.Second):
		t.Fatal("steer one was not delivered promptly while foreground Bash was running")
	}

	// Turn should now wait in PhaseWaitingProcesses with the promoted command visible in BackgroundProcesses.
	waitUntil := time.After(5 * time.Second)
	for {
		snap, err := a.Snapshot(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if snap.Busy && snap.Phase == protocol.PhaseWaitingProcesses && len(snap.BackgroundProcesses) == 1 && snap.BackgroundProcesses[0].Description == "long build" {
			break
		}
		select {
		case <-waitUntil:
			t.Fatalf("expected PhaseWaitingProcesses with active background process, got busy=%v phase=%s bg=%+v", snap.Busy, snap.Phase, snap.BackgroundProcesses)
		case <-time.After(30 * time.Millisecond):
		}
	}

	// Second steer while waiting should still be answered immediately without ending the turn.
	submitChildRuntimeTestInput(t, a, "steer-2", "steer two")
	select {
	case <-sawSteer2:
	case <-time.After(5 * time.Second):
		t.Fatal("steer two was not delivered during PhaseWaitingProcesses")
	}

	// Let the backgrounded command exit; the turn should receive its completion and finish cleanly.
	if err := os.WriteFile(gateFile, []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}
	finishDeadline := time.After(10 * time.Second)
	for {
		snap, err := a.Snapshot(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if !snap.Busy && snap.Phase == protocol.PhaseIdle && len(snap.BackgroundProcesses) == 0 {
			break
		}
		select {
		case <-finishDeadline:
			t.Fatalf("turn did not finish after promoted process exited: busy=%v phase=%s bg=%+v", snap.Busy, snap.Phase, snap.BackgroundProcesses)
		case <-time.After(40 * time.Millisecond):
		}
	}
	mu.Lock()
	gotCompletion := sawCompletion
	steps := step
	msgs := append([]string(nil), step4Messages...)
	mu.Unlock()
	if !gotCompletion {
		t.Fatalf("model did not receive background process completion before turn ended (steps=%d, step4=%v)", steps, msgs)
	}
}

func TestExplicitBackgroundBashDoesNotHoldTurnOpen(t *testing.T) {
	var step atomic.Int32
	provider := &childRuntimeTestProvider{
		name: "explicit-bg-no-hold",
		stream: func(_ context.Context, _ llm.CompletionRequest, _ func(string)) (llm.StreamResult, error) {
			if step.Add(1) == 1 {
				args, _ := json.Marshal(map[string]any{"command": "sleep 30", "background": true, "description": "dev server"})
				return llm.StreamResult{ToolCalls: []llm.ToolCall{{ID: "bg-1", Type: "function", Function: llm.Function{Name: "Bash", Arguments: llm.ArgumentsJSON(args)}}}, FinishReason: "tool_calls"}, nil
			}
			return llm.StreamResult{Text: "server started", FinishReason: "stop"}, nil
		},
	}
	a := newJournalRuntimeAgent(t, provider)
	submitChildRuntimeTestInput(t, a, "start-server", "start dev server")

	deadline := time.After(5 * time.Second)
	for {
		snap, err := a.Snapshot(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if !snap.Busy && snap.Phase == protocol.PhaseIdle && snap.LastTurn != nil && snap.LastTurn.Status == protocol.TurnSucceeded {
			if len(snap.BackgroundProcesses) != 1 || snap.BackgroundProcesses[0].Description != "dev server" || snap.BackgroundProcesses[0].WaitOnTurn {
				t.Fatalf("unexpected background processes on idle snapshot: %+v", snap.BackgroundProcesses)
			}
			return
		}
		select {
		case <-deadline:
			t.Fatalf("turn held open by explicit background=true process: busy=%v phase=%s bg=%+v", snap.Busy, snap.Phase, snap.BackgroundProcesses)
		case <-time.After(30 * time.Millisecond):
		}
	}
}

func TestFollowupHeadBlocksSteerPromotion(t *testing.T) {
	var step atomic.Int32
	sawToolResult := make(chan string, 1)
	provider := &childRuntimeTestProvider{
		name: "followup-blocks-steer",
		stream: func(_ context.Context, req llm.CompletionRequest, _ func(string)) (llm.StreamResult, error) {
			switch step.Add(1) {
			case 1:
				args, _ := json.Marshal(map[string]any{"command": "sleep 0.35 && printf completed"})
				return llm.StreamResult{ToolCalls: []llm.ToolCall{{ID: "bash-1", Type: "function", Function: llm.Function{Name: "Bash", Arguments: llm.ArgumentsJSON(args)}}}, FinishReason: "tool_calls"}, nil
			case 2:
				for _, m := range req.Messages {
					if m.Role == "tool" {
						sawToolResult <- fmt.Sprint(m.Content)
					}
				}
				return llm.StreamResult{Text: "first done", FinishReason: "stop"}, nil
			default:
				return llm.StreamResult{Text: "followup done", FinishReason: "stop"}, nil
			}
		},
	}
	a := newJournalRuntimeAgent(t, provider)
	sub, err := a.Watch(context.Background(), protocol.Cursor{})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()

	submitChildRuntimeTestInput(t, a, "init", "run command")
	deadline := time.After(5 * time.Second)
	for {
		select {
		case u := <-sub.Updates():
			if u.Type == protocol.UpdateStream && u.Event != nil && u.Event.Kind == protocol.EventToolStarted {
				goto queueInputs
			}
		case <-deadline:
			t.Fatal("timed out waiting for Bash to start")
		}
	}
queueInputs:
	for _, tc := range []struct {
		id       protocol.InputID
		text     string
		strategy protocol.InputStrategy
	}{
		{id: "fu-1", text: "wait until done", strategy: protocol.InputFollowup},
		{id: "st-1", text: "later steer", strategy: protocol.InputSteer},
	} {
		cmd := protocol.NewSubmitInput(protocol.CommandID("cmd-"+tc.id), protocol.SessionID(a.SessionID()), tc.id, tc.text, tc.strategy)
		if r, err := a.Submit(context.Background(), cmd); err != nil || r.Rejected() {
			t.Fatalf("submit %s: %+v %v", tc.id, r, err)
		}
	}
	select {
	case content := <-sawToolResult:
		if strings.Contains(content, "Moved to background") || !strings.Contains(content, "completed") {
			t.Fatalf("steer overtook followup and promoted Bash prematurely: %q", content)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Bash result")
	}
}
