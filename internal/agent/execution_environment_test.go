package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ccdp/internal/config"
	"ccdp/internal/execution"
	"ccdp/internal/fsops"
	"ccdp/internal/llm"
	"ccdp/internal/messages"
	"ccdp/internal/permissions"
	"ccdp/internal/plugin"
	"ccdp/internal/protocol"
	"ccdp/internal/session"
	"ccdp/internal/session/archive"
	"ccdp/internal/tooling"
	"ccdp/internal/tools"
)

func TestReviewerMalformedOrExhaustedDoesNotGrantAccess(t *testing.T) {
	for _, output := range []string{"", `{}`, `{"approved":"true"}`, `{"approved":true} trailing`, `{"approved":true,"extra":"ignored"}`, "```json\n{\"approved\":true}\n```"} {
		if _, valid := parseGuardianVerdict(output); valid {
			t.Fatalf("malformed review granted authority: %q", output)
		}
	}
	if verdict, valid := parseGuardianVerdict(`{"approved":false,"reason":"no"}`); !valid || verdict.Approved {
		t.Fatal("explicit reviewer denial lost")
	}
	a := capabilityTestAgent(t)
	a.mu.Lock()
	a.turnMemory.guardianUses = 3
	a.mu.Unlock()
	if err := a.guardianCheck(t.Context(), messages.ToolCall{Name: "Write"}); !errors.Is(err, errGuardianUnavailable) {
		t.Fatalf("exhausted reviewer: %v", err)
	}
}

func answerEnvironmentApproval(t *testing.T, a *Agent, events <-chan protocol.EventView, allow bool, scope protocol.CapabilityScope) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case event := <-events:
			if event.Kind != protocol.EventApprovalRequest || event.Approval == nil {
				continue
			}
			receipt := submitTestCommand(t, a, protocol.Command{ID: protocol.CommandID(nextRuntimeID("decision")), SessionID: protocol.SessionID(a.SessionID()), Type: protocol.CommandApproveTool, Approval: &protocol.ApproveTool{ApprovalID: event.Approval.ID, Approve: allow, CapabilityScope: scope}})
			if receipt.Rejected() {
				t.Fatalf("approval rejected: %+v", receipt)
			}
			return
		case <-deadline:
			t.Fatal("access request not published")
		}
	}
}

func TestResourceRequestsShareDecisionAcrossRootAndChild(t *testing.T) {
	a := capabilityTestAgent(t)
	events := watchTestEvents(t, a)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, opts, err := childOptionsFromParent(a, childPurposeTask)
	if err != nil || opts.access == nil {
		t.Fatalf("child access channel: %v", err)
	}
	request, err := canonicalizeCapability(a.currentSandbox(), protocol.CapabilityRequest{Kind: "directory", Path: t.TempDir(), Access: "write"})
	if err != nil {
		t.Fatal(err)
	}
	answers := make(chan approvalAnswer, 2)
	go func() {
		answers <- a.requestApprovalDetailed(messages.ToolCall{ID: "root", Name: "Write", Arguments: map[string]any{"file_path": filepath.Join(request.Path, "a")}}, "new output directory", []protocol.CapabilityRequest{request}, true, ctx)
	}()
	go func() {
		answers <- opts.access.decide(ctx, messages.ToolCall{ID: "child", Name: "Write", Arguments: map[string]any{"file_path": filepath.Join(request.Path, "b")}}, "same output directory", []protocol.CapabilityRequest{request})
	}()
	answerEnvironmentApproval(t, a, events, true, protocol.CapabilityScopeSession)
	for i := 0; i < 2; i++ {
		select {
		case answer := <-answers:
			if !answer.approve || answer.capabilityScope != protocol.CapabilityScopeSession {
				t.Fatalf("answer: %+v", answer)
			}
		case <-ctx.Done():
			t.Fatal("duplicate approval did not coalesce")
		}
	}
	_, missing, _, err := a.toolCapabilityPolicy(messages.ToolCall{Name: "Write", Arguments: map[string]any{"file_path": filepath.Join(request.Path, "c")}}, tools.NewWriteTool())
	if err != nil || len(missing) != 0 {
		t.Fatalf("child session grant not available at root: %v %v", missing, err)
	}
	for {
		select {
		case event := <-events:
			if event.Kind == protocol.EventApprovalRequest {
				t.Fatal("duplicate modal for session grant")
			}
		default:
			return
		}
	}
}

func TestOnceDecisionIsNotSharedAndDeniedResourceIsCached(t *testing.T) {
	a := capabilityTestAgent(t)
	events := watchTestEvents(t, a)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	requests := []protocol.CapabilityRequest{{Kind: "directory", Path: t.TempDir(), Access: "write"}}
	answers := make(chan approvalAnswer, 2)
	for _, id := range []string{"once-a", "once-b"} {
		go func(id string) {
			answers <- a.requestApprovalDetailed(messages.ToolCall{ID: id, Name: "Write"}, "access", requests, true, ctx)
		}(id)
	}
	answerEnvironmentApproval(t, a, events, true, protocol.CapabilityScopeOnce)
	answerEnvironmentApproval(t, a, events, false, "")
	for i := 0; i < 2; i++ {
		select {
		case <-answers:
		case <-ctx.Done():
			t.Fatal("decision did not settle")
		}
	}
	a.mu.Lock()
	a.capabilities.capabilityRevision++
	a.mu.Unlock() // unrelated additive grant must not erase a denial
	answer := a.requestApprovalDetailed(messages.ToolCall{ID: "different-args", Name: "Bash", Arguments: map[string]any{"command": "different command"}}, "access", requests, true, ctx)
	if answer.approve || ctx.Err() != nil {
		t.Fatal("denial was lost or prompted again")
	}
}

func TestAutoRoutineWriteSkipsReviewerAndDeniedResourceSkipsItAgain(t *testing.T) {
	a := capabilityTestAgent(t)
	a.mu.Lock()
	a.services.cfg.EnableGuardian = config.BoolPtr(true)
	a.mu.Unlock()
	path := filepath.Join(a.configSnapshot().Workspace, "automatic.txt")
	if out, failed := executeTestTool(t, a, messages.ToolCall{ID: "ordinary", Name: "Write", Arguments: map[string]any{"file_path": path, "content": "ok"}}); failed {
		t.Fatal(out)
	}
	call := messages.ToolCall{ID: "cached", Name: "Write"}
	requests := []protocol.CapabilityRequest{{Kind: "directory", Path: t.TempDir(), Access: "write"}}
	key := a.resourceDecisionKey(call, requests, true)
	a.mu.Lock()
	a.cacheResourceDecisionLocked(key, approvalAnswer{})
	a.mu.Unlock()
	authority := toolAuthority{agent: a, call: call, capabilities: requests, execution: &toolJournalExecution{}}
	if authority.Approve("access", true) {
		t.Fatal("cached denial allowed")
	}
	a.mu.Lock()
	uses := a.turnMemory.guardianUses
	a.mu.Unlock()
	if uses != 0 {
		t.Fatalf("routine/cached call invoked reviewer %d times", uses)
	}
	result := tooling.Result{IsError: true, Failure: authority.execution.failure}
	for i := 1; i <= 3; i++ {
		if stopped := a.repeatedAccessDenial(1, []tooling.Result{result}); stopped != (i == 3) {
			t.Fatalf("denial round %d stopped=%v", i, stopped)
		}
	}
	if a.repeatedAccessDenial(2, []tooling.Result{result}) {
		t.Fatal("new user turn inherited loop counter")
	}
}

func TestQuarantinedWorkspaceAllowsChatAndIndependentWorkspace(t *testing.T) {
	a := capabilityTestAgent(t)
	old := a.currentSandbox().Snapshot()
	old.MarkExternalExecution()
	if err := old.RecordQuarantine("test unconfirmed execution"); err != nil {
		t.Fatal(err)
	}
	if err := execution.Quarantine(context.Background(), old); err != nil {
		t.Fatal(err)
	}
	a.mu.Lock()
	a.capabilities.capabilityRevoking = true
	a.mu.Unlock()
	if err := a.toolExecutionError(); err != nil {
		t.Fatalf("chat runtime poisoned: %v", err)
	}
	if _, _, _, err := a.toolCapabilityPolicy(messages.ToolCall{Name: "ReadOutput"}, &tools.ReadOutputTool{}); err != nil {
		t.Fatalf("saved outputs blocked: %v", err)
	}
	if _, _, _, err := a.toolCapabilityPolicy(messages.ToolCall{Name: "Write"}, tools.NewWriteTool()); err == nil {
		t.Fatal("quarantined write admitted")
	}
	previousScratch := a.services.resources.ScratchDir()
	independent := t.TempDir()
	changeSettingsForTest(t, a, independent)
	if a.services.resources.ScratchDir() == previousScratch {
		t.Fatal("unconfirmed cache reused by independent workspace")
	}
	if err := old.CheckExecution(); err == nil {
		t.Fatal("workspace switch cleared old quarantine")
	}
	if err := execution.CheckEnvironment(a.currentSandbox()); err != nil {
		t.Fatal(err)
	}
	if out, failed := executeTestTool(t, a, messages.ToolCall{ID: "new-workspace", Name: "Write", Arguments: map[string]any{"file_path": filepath.Join(independent, "ready.txt"), "content": "ready"}}); failed {
		t.Fatal(out)
	}
	if _, err := os.Stat(filepath.Join(independent, "ready.txt")); err != nil {
		t.Fatal(err)
	}
}

func TestReviewCancelledSecondWriteHasNoSideEffect(t *testing.T) {
	a, ev := newTestAgent(t, &fakeLLM{script: []string{"tool:Write|file_path=first.txt;content=first", "tool:Write|file_path=late.txt;content=after-stop", "text:done"}})
	n := 0
	a.services.gohooks.AddPreTool(func(name string, args map[string]any) (plugin.ToolDecision, string) {
		if name == "Write" {
			n++
			if n == 2 {
				a.interrupt()
			}
		}
		return plugin.DecisionAllow, "allowed"
	})
	go a.Run()
	submitTestInput(t, a, "write files")
	drainUntil(t, ev, 5*time.Second, func(e protocol.EventView) bool { return e.Kind == protocol.EventTurnDone })
	if _, err := os.Stat(filepath.Join(a.services.cfg.Workspace, "late.txt")); !os.IsNotExist(err) {
		t.Fatalf("file written after cancellation: %v", err)
	}
}

func TestReviewExplorerAdmitsItsAllowedWebTool(t *testing.T) {
	cfg := isolatedTestConfig(t, "explorer")
	cfg.PermissionMode = "auto"
	cfg.NetworkAccess = true
	cfg.EnableGuardian = config.BoolPtr(false)
	a, err := testNewWithOptions(t, &cfg, Options{EffectiveConfigFrozen: true, Purpose: childPurposeTask, ReadOnlyWorkspace: true, AllowedTools: childReadOnlyTools(childPurposeTask)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	tc := messages.ToolCall{ID: "web", Name: "WebFetch", Arguments: map[string]any{"url": "https://example.com"}}
	lease := a.services.registry.Acquire()
	_, reason, _, denied := a.hardAdmitTool(tc, toolJournalContext{toolLease: lease})
	if denied {
		t.Fatalf("explorer WebFetch blocked despite explicit allowed set: %s", reason)
	}
}

type reviewCancelGuardianProvider struct{ cancel func() }

func (p *reviewCancelGuardianProvider) Name() string { return "cancel-guardian" }

func (p *reviewCancelGuardianProvider) Stream(_ context.Context, _ llm.CompletionRequest, _ func(string)) (llm.StreamResult, error) {
	p.cancel()
	return llm.StreamResult{Text: `{"approved":true}`, FinishReason: "stop"}, nil
}

func TestReviewCancellationDuringGuardianHasNoWrite(t *testing.T) {
	cfg := isolatedTestConfig(t, "cancel-guardian")
	cfg.EnableGuardian = config.BoolPtr(true)
	cfg.PermissionMode = "auto"
	p := &reviewCancelGuardianProvider{}
	registry := plugin.NewModelRegistry()
	registry.Register(p)
	registry.Route(cfg.Model, p.Name())
	a, err := testNewWithOptions(t, &cfg, Options{EffectiveConfigFrozen: true, ProviderRegistry: registry})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	a.mu.Lock()
	a.turn.turnCtx, a.turn.turnCancel = context.WithCancel(a.lifecycle.rootCtx)
	a.mu.Unlock()
	p.cancel = a.interrupt
	path := filepath.Join(t.TempDir(), "after-cancel.txt")
	out, failed := executeTestTool(t, a, messages.ToolCall{ID: "write", Name: "Write", Arguments: map[string]any{"file_path": path, "content": "after cancellation"}})
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("guardian cancellation still wrote file: failed=%v output=%s stat=%v", failed, out, err)
	}
}

func TestBashCreatedFileRemainsReadableAfterSettingsChanges(t *testing.T) {
	for _, change := range []string{"reload", "workspace", "sandbox"} {
		t.Run(change, func(t *testing.T) {
			cfg := isolatedTestConfig(t, "bash-read-environment")
			a, err := testNewWithOptions(t, &cfg, Options{EffectiveConfigFrozen: true})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(a.Close)
			scratch := a.services.resources.ScratchDir()
			scratch, err = filepath.EvalSymlinks(scratch)
			if err != nil {
				t.Fatal(err)
			}
			switch change {
			case "workspace":
				changeSettingsForTest(t, a, t.TempDir())
			default:
				cmd := protocol.Command{ID: "change-for-bash-read", Type: protocol.CommandReloadSettings, Reload: &protocol.ReloadCommand{}}
				if change == "sandbox" {
					cmd.Type, cmd.Reload = protocol.CommandSetSandboxPolicy, nil
					cmd.SandboxPolicy = &protocol.SetSandboxPolicy{Policy: protocol.SandboxPolicy{NetworkAccess: cfg.NetworkAccess, AdditionalDirectories: []string{t.TempDir()}}}
				}
				receipt := submitTestCommand(t, a, cmd)
				if receipt.Status == protocol.ReceiptScheduled {
					receipt = waitFormalCommandReceipt(t, a, cmd.ID)
				}
				if receipt.Rejected() {
					t.Fatalf("settings rejected: %+v", receipt)
				}
			}
			policy := a.services.sandbox.Snapshot()
			if len(policy.ScratchDirs) != 1 || policy.ScratchDirs[0] != scratch {
				t.Fatalf("session scratch lost after %s: %v", change, policy.ScratchDirs)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			tctx := a.buildToolContext(messages.ToolCall{}, ctx, a.configSnapshot(), policy, a.services.resources, nil)
			result, err := tools.NewBashTool().Execute(tctx, map[string]any{"command": `printf 'written by bash\n' > "$TMPDIR/read-back.txt"; printf 'retained log\n'`})
			if err != nil {
				t.Fatal(err)
			}
			var process struct {
				ID       string `json:"process_id"`
				Status   string `json:"status"`
				ExitCode *int   `json:"exit_code"`
				Log      string `json:"log_path"`
				Next     int    `json:"next_offset"`
			}
			for {
				if err := json.Unmarshal(result.Data, &process); err != nil {
					t.Fatal(err)
				}
				if process.Status != "running" {
					break
				}
				result, err = tools.NewProcessTool().Execute(tctx, map[string]any{"id": process.ID, "action": "read", "offset": process.Next})
				if err != nil {
					t.Fatal(err)
				}
			}
			if process.ExitCode == nil || *process.ExitCode != 0 {
				t.Fatalf("Bash failed: %s", result.Text)
			}
			if !filepath.IsAbs(process.Log) {
				t.Fatalf("log path is not absolute: %q", process.Log)
			}
			result, err = tools.NewReadTool().Execute(tctx, map[string]any{"file_path": process.Log})
			if err != nil || !strings.Contains(result.Text, "retained log") {
				t.Fatalf("Read could not read retained Bash log: %s %v", result.Text, err)
			}
			result, err = tools.NewReadTool().Execute(tctx, map[string]any{"file_path": filepath.Join(scratch, "read-back.txt")})
			if err != nil || !strings.Contains(result.Text, "written by bash") {
				t.Fatalf("Read could not read Bash file: %s %v", result.Text, err)
			}
		})
	}
}

func TestReadAuthorityUsesDeliveredContent(t *testing.T) {
	for _, tc := range []struct {
		name, content string
		limit         int
		observed      bool
	}{
		{"omitted", "body\n", 1, false},
		{"line number only", "body\n", 2, false},
		{"partial body", "body\n", 3, true},
		{"partial multi-byte rune", "中文\n", 4, false},
		{"one multi-byte rune", "中文\n", 5, true},
		{"long line preview", strings.Repeat("x", 100000), 3, true},
		{"omitted long line preview", strings.Repeat("x", 100000), 2, false},
		{"empty file marker cut", "", 6, false},
		{"empty file", "", 128, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := capabilityTestAgent(t)
			path := filepath.Join(a.configSnapshot().Workspace, "read.txt")
			if err := os.WriteFile(path, []byte(tc.content), 0600); err != nil {
				t.Fatal(err)
			}
			call := messages.ToolCall{ID: "read", Name: "Read", Arguments: map[string]any{"file_path": path}}
			journal := toolJournalContextForStep(testToolStep(t, a))
			journal.maxOutputBytes = tc.limit
			result := a.executeToolResultWithJournal(call, journal)
			if result.IsError {
				t.Fatal(result.Output)
			}
			if _, err := a.services.resources.Files.ObservedVersion(path); err == nil {
				t.Fatal("undelivered Read granted overwrite authority")
			}
			results := []tooling.Result{result}
			if _, err := a.projectToolResults(journal, []messages.ToolCall{call}, results); err != nil {
				t.Fatal(err)
			}
			_, err := a.services.resources.Files.ObservedVersion(path)
			if (err == nil) != tc.observed {
				t.Fatalf("observed=%v text=%q, want %v", err == nil, results[0].Output, tc.observed)
			}
		})
	}
}

func TestOmittedReadDoesNotEraseEarlierObservation(t *testing.T) {
	a := capabilityTestAgent(t)
	path := filepath.Join(a.configSnapshot().Workspace, "read.txt")
	if err := os.WriteFile(path, []byte("old\n"), 0600); err != nil {
		t.Fatal(err)
	}
	old, err := fsops.Observe(path)
	if err != nil {
		t.Fatal(err)
	}
	a.services.resources.Files.MarkVersion(path, old)
	if err := os.WriteFile(path, []byte("new\n"), 0600); err != nil {
		t.Fatal(err)
	}
	call := messages.ToolCall{ID: "read", Name: "Read", Arguments: map[string]any{"file_path": path}}
	journal := toolJournalContextForStep(testToolStep(t, a))
	journal.maxOutputBytes = 2
	result := a.executeToolResultWithJournal(call, journal)
	if result.IsError {
		t.Fatal(result.Output)
	}
	if _, err := a.projectToolResults(journal, []messages.ToolCall{call}, []tooling.Result{result}); err != nil {
		t.Fatal(err)
	}
	if v, err := a.services.resources.Files.ObservedVersion(path); err != nil || v != old {
		t.Fatalf("earlier observation was erased/replaced: %v %v", v, err)
	}
}

func TestCodeModeCanReadThenRewriteExistingFile(t *testing.T) {
	a, calls, events := codeAgent(t, `try { await tools.Edit({file_path:"input.txt",edits:[{old_text:"missing",new_text:"wrong"}]}); throw Error("invalid edit succeeded"); } catch(e) { if (e.result?.failure?.side_effect !== "none" || e.result.failure.retry_class !== "after_correction") throw e; } const r=await tools.Read({file_path:"input.txt",limit:1}); await tools.Write({file_path:"input.txt",content:r.data.lines[0].text+" changed"});`, nil)
	path := filepath.Join(a.configSnapshot().Workspace, "input.txt")
	if err := os.WriteFile(path, []byte("original\n"), 0600); err != nil {
		t.Fatal(err)
	}
	finishCode(t, a, events)
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "original changed" || calls.Load() != 2 {
		t.Fatalf("dependent tools failed: %q %v requests=%d", data, err, calls.Load())
	}
}

func TestEditJournalRecordsKnownNonPublication(t *testing.T) {
	a := capabilityTestAgent(t)
	a.services.perms.SetMode(permissions.ModeAuto)
	path := filepath.Join(a.configSnapshot().Workspace, "edit.txt")
	if err := os.WriteFile(path, []byte("same\nsame\n"), 0600); err != nil {
		t.Fatal(err)
	}
	call := messages.ToolCall{ID: "edit", Name: "Edit", Arguments: map[string]any{"file_path": path, "edits": []any{map[string]any{"old_text": "same", "new_text": "changed"}}}}
	result := a.executeToolResultWithJournal(call, toolJournalContextForStep(testToolStep(t, a)))
	if !result.IsError || result.Failure == nil || result.Failure.SideEffect != "none" || !strings.Contains(result.Output, "0 edits applied") {
		t.Fatalf("%+v", result)
	}
	rows, err := a.persistenceHandle().Read(session.Beginning)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if fact, ok := row.Event.(*session.ToolFinished); ok && fact.CallID == call.ID {
			if fact.SideEffect != "none" || fact.Failure == nil || fact.Failure.ExecutionStarted != "yes" || fact.Failure.RetryClass != "after_correction" {
				t.Fatalf("%+v", fact)
			}
			return
		}
	}
	t.Fatal("missing completion")
}

func TestReopenSessionNetworkPolicy(t *testing.T) {
	cfg := testPersistenceConfig(t)
	for _, tc := range []struct {
		name            string
		outbound, local bool
	}{
		{"online", true, true}, {"offline", false, false}, {"local-only", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			initial := cfg.Clone()
			initial.NetworkAccess, initial.LocalDevelopmentNetwork = tc.outbound, tc.local
			writer, err := openSessionPersistence(&initial, tc.name, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			if err := writer.Close(); err != nil {
				t.Fatal(err)
			}
			snap, err := archive.Load(cfg.SessionDir, tc.name)
			if err != nil {
				t.Fatal(err)
			}
			base := cfg.Clone()
			base.NetworkAccess, base.LocalDevelopmentNetwork = true, true
			resumed, err := ResolveResumeConfig(&base, snap)
			if err != nil || resumed.NetworkAccess != tc.outbound || resumed.LocalDevelopmentNetwork != tc.local {
				t.Fatalf("reopened with outbound=%v local=%v err=%v", resumed.NetworkAccess, resumed.LocalDevelopmentNetwork, err)
			}
		})
	}
}

func TestWorkerInheritsNetworkBaseline(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		for _, workspace := range []string{"shared", "isolated"} {
			t.Run(map[bool]string{true: "default", false: "disabled"}[enabled]+"/"+workspace, func(t *testing.T) {
				cfg := isolatedTestConfig(t, "network-inheritance")
				if enabled && !cfg.NetworkAccess {
					t.Fatal("default configuration disabled network")
				}
				cfg.NetworkAccess = enabled
				cfg.NetworkProxy = "http://127.0.0.1:7897"
				cfg.PermissionMode = string(permissions.ModeManual)
				provider := &policyTestProvider{name: cfg.Model}
				models := plugin.NewModelRegistry()
				models.Register(provider)
				models.Route(cfg.Model, provider.Name())
				parent, err := testNewWithOptions(t, &cfg, Options{EffectiveConfigFrozen: true, ProviderRegistry: models})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = parent.CloseContext(context.Background()) })
				childCfg, opts, err := childOptionsFromParent(parent, childPurposeTask)
				if err != nil {
					t.Fatal(err)
				}
				root := cfg.Workspace
				if workspace == "isolated" {
					root = t.TempDir()
				}
				bindChildWorkspace(&childCfg, &opts, workspace, root, cfg.Workspace)
				applyChildRole(&childCfg, &opts, "worker", workspace)
				child, err := testNewWithOptions(t, &childCfg, opts)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = child.CloseContext(context.Background()) })
				if child.currentSandbox().Snapshot().NetworkProxy != cfg.NetworkProxy {
					t.Fatal("child lost trusted network proxy")
				}
				call := messages.ToolCall{Name: "WebFetch"}
				tool := capabilityTestTool(t, child, call.Name)
				if denied, reason := ChildToolGate(child, call, tool); denied {
					t.Fatalf("WebFetch unexpectedly requires tool approval: %s", reason)
				}
				policy, requested, _, err := child.toolCapabilityPolicy(call, tool)
				if enabled {
					if err != nil || len(requested) != 0 || !policy.NetworkAllowed() {
						t.Fatalf("WebFetch did not inherit network: requests=%v err=%v", requested, err)
					}
				} else if err == nil && (len(requested) == 0 || policy.NetworkAllowed()) {
					t.Fatal("WebFetch bypassed disabled network")
				}
			})
		}
	}
}

func TestChildRoleAndWorkspacePreserveSessionNetworkGrant(t *testing.T) {
	for _, role := range []string{"worker", "explorer"} {
		for _, workspace := range []string{"shared", "isolated"} {
			for _, scope := range []string{"session", "once"} {
				t.Run(role+"/"+workspace+"/"+scope, func(t *testing.T) {
					parent := capabilityTestAgent(t)
					call := messages.ToolCall{Name: "WebFetch"}
					policy, requested, version, err := parent.toolCapabilityPolicy(call, capabilityTestTool(t, parent, call.Name))
					if err != nil || len(requested) != 1 {
						t.Fatalf("network request: %v %v", requested, err)
					}
					if scope == "session" {
						_, _, err = parent.addSessionCapabilities(version, requested)
					} else {
						err = applyCapability(policy, requested[0])
					}
					if err != nil {
						t.Fatal(err)
					}
					cfg, opts, err := childOptionsFromParent(parent, childPurposeTask)
					if err != nil {
						t.Fatal(err)
					}
					root := cfg.Workspace
					if workspace == "isolated" {
						root = t.TempDir()
					}
					bindChildWorkspace(&cfg, &opts, workspace, root, cfg.Workspace)
					applyChildRole(&cfg, &opts, role, workspace)
					child, err := testNewWithOptions(t, &cfg, opts)
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(child.Close)
					if denied, why := ChildToolGate(child, call, capabilityTestTool(t, child, call.Name)); denied {
						t.Fatalf("role denied WebFetch: %s", why)
					}
					policy, requested, _, err = child.toolCapabilityPolicy(call, capabilityTestTool(t, child, call.Name))
					if scope == "session" {
						if err != nil || len(requested) != 0 || !policy.NetworkAllowed() {
							t.Fatalf("lost inherited network grant: %v %v", requested, err)
						}
					} else if err == nil && (len(requested) == 0 || policy.NetworkAllowed()) {
						t.Fatal("one-shot parent grant leaked to non-interactive child")
					}
				})
			}
		}
	}
}

func TestInteractiveChildCanRequestMissingNetworkCapability(t *testing.T) {
	parent := capabilityTestAgent(t)
	parent.SetChildInteraction(true)
	cfg, opts, lease, _, _, err := parent.services.supervisor.prepare(parent, childPurposeTask, "")
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	child, err := testNewWithOptions(t, &cfg, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(child.Close)
	_, requested, _, err := child.toolCapabilityPolicy(messages.ToolCall{Name: "WebFetch"}, tools.NewWebFetchTool())
	if err != nil || len(requested) != 1 || requested[0] != (protocol.CapabilityRequest{Kind: "network", Access: "outbound"}) {
		t.Fatalf("child blocked before reaching approval channel: %v %v", requested, err)
	}
}
