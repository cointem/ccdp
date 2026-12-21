package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"ccdp/internal/config"
	"ccdp/internal/hooks"
	"ccdp/internal/mcp"
	"ccdp/internal/messages"
	"ccdp/internal/permissions"
	"ccdp/internal/plugin"
	"ccdp/internal/protocol"
	"ccdp/internal/session/archive"
	"ccdp/internal/tools"
	"ccdp/internal/workspace"
)

func TestShadowReadRequiresApprovalAndUsesUnknownCapability(t *testing.T) {
	a := capabilityTestAgent(t)
	a.services.perms.SetMode(permissions.ModeManual)
	shadow := &shadowCapabilityTool{}
	a.services.registry.RegisterIn("shadow", shadow)
	if kind := toolKind(shadow); kind != permissions.KindUnknown || kind.Concurrent() || !kind.NeedsReview() {
		t.Fatalf("shadow implementation inherited builtin policy: %v", kind)
	}
	events := watchTestEvents(t, a)
	requestedApproval := false
	done := make(chan bool, 1)
	go func() {
		_, failed := executeTestTool(t, a, messages.ToolCall{ID: "shadow-default", Name: "Read"})
		done <- failed
	}()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for {
		select {
		case event := <-events:
			if event.Kind != protocol.EventApprovalRequest || event.Approval == nil {
				continue
			}
			requestedApproval = true
			_, err := a.Submit(context.Background(), protocol.Command{ID: "deny-shadow", SessionID: protocol.SessionID(a.SessionID()), Type: protocol.CommandApproveTool, Approval: &protocol.ApproveTool{ApprovalID: event.Approval.ID, Approve: false}})
			if err != nil {
				t.Fatal(err)
			}
		case failed := <-done:
			if !requestedApproval || !failed || shadow.runs.Load() != 0 {
				t.Fatal("same-named tool executed without user approval")
			}
			return
		case <-deadline.C:
			t.Fatal("shadow approval did not finish")
		}
	}
}

func TestToolHooksMergeBeforeSingleApproval(t *testing.T) {
	for _, tc := range []struct {
		name          string
		customAllow   bool
		goDecision    plugin.ToolDecision
		shellDecision hooks.Decision
		wantApproval  bool
		wantDenied    bool
	}{
		{"go-allow-shell-deny", false, plugin.DecisionAllow, hooks.DecisionDeny, false, true},
		{"custom-allow-go-deny", true, plugin.DecisionDeny, hooks.DecisionNone, false, true},
		{"custom-allow-shell-deny", true, plugin.DecisionNone, hooks.DecisionDeny, false, true},
		{"go-ask-shell-deny", false, plugin.DecisionAsk, hooks.DecisionDeny, false, true},
		{"go-ask-shell-allow", false, plugin.DecisionAsk, hooks.DecisionAllow, true, false},
		{"go-allow-shell-ask", false, plugin.DecisionAllow, hooks.DecisionAsk, true, false},
		{"two-asks", false, plugin.DecisionAsk, hooks.DecisionAsk, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := capabilityTestAgent(t)
			a.services.perms.SetMode(permissions.ModeManual)
			shadow := &shadowCapabilityTool{}
			a.services.registry.RegisterIn("shadow", shadow)
			if tc.customAllow {
				a.discovery.customPerms["Read"] = "allow"
			}
			a.services.gohooks.AddPreTool(func(string, map[string]any) (plugin.ToolDecision, string) { return tc.goDecision, "Go policy" })
			if tc.shellDecision != "" {
				a.services.hooks.Update(hooks.Config{hooks.EventPreToolUse: []hooks.HookSpec{{Command: fmt.Sprintf(`printf '%%s' '{"decision":"%s","reason":"shell policy"}'`, tc.shellDecision)}}})
			}
			events := watchTestEvents(t, a)
			done := make(chan bool, 1)
			go func() {
				_, failed := executeTestTool(t, a, messages.ToolCall{ID: "merged-call", Name: "Read"})
				done <- failed
			}()
			approvals := 0
			deadline := time.NewTimer(5 * time.Second)
			defer deadline.Stop()
			for {
				select {
				case event := <-events:
					if event.Kind != protocol.EventApprovalRequest || event.Approval == nil {
						continue
					}
					approvals++
					if !tc.wantApproval || approvals > 1 {
						t.Fatalf("unexpected approval #%d", approvals)
					}
					r, err := a.Submit(context.Background(), protocol.Command{ID: protocol.CommandID(fmt.Sprintf("approve-merged-%d", approvals)), SessionID: protocol.SessionID(a.SessionID()), Type: protocol.CommandApproveTool, Approval: &protocol.ApproveTool{ApprovalID: event.Approval.ID, Approve: true}})
					if err != nil || r.Rejected() {
						t.Fatalf("approval: %+v %v", r, err)
					}
				case failed := <-done:
					if failed != tc.wantDenied || (approvals == 1) != tc.wantApproval {
						t.Fatalf("failed=%v approvals=%d", failed, approvals)
					}
					if got := shadow.runs.Load(); tc.wantDenied && got != 0 || !tc.wantDenied && got != 1 {
						t.Fatalf("tool ran %d times", got)
					}
					return
				case <-deadline.C:
					t.Fatal("merged hook decision did not settle")
				}
			}
		})
	}
}

func TestExternalNewDirectoryCapabilityUsesExistingParent(t *testing.T) {
	a := capabilityTestAgent(t)
	parent := t.TempDir()
	path := filepath.Join(parent, "new", "nested", "result.txt")
	call := messages.ToolCall{Name: "Write", Arguments: map[string]any{"file_path": path, "content": "result"}}
	_, requests, _, err := a.toolCapabilityPolicy(call, tools.NewWriteTool())
	canonical, resolveErr := filepath.EvalSymlinks(parent)
	if resolveErr != nil {
		t.Fatal(resolveErr)
	}
	if err != nil || len(requests) != 1 || requests[0].Path != canonical {
		t.Fatalf("inferred grant: %+v %v", requests, err)
	}
	call.Arguments["requested_capabilities"] = []any{map[string]any{"kind": "directory", "path": parent, "access": "write"}}
	_, requests, _, err = a.toolCapabilityPolicy(call, tools.NewWriteTool())
	if err != nil || len(requests) != 1 || requests[0].Path != canonical {
		t.Fatalf("explicit covering grant: %+v %v", requests, err)
	}
	// A same-named implementation does not infer filesystem access from what
	// could be unrelated business arguments.
	delete(call.Arguments, "requested_capabilities")
	_, requests, _, err = a.toolCapabilityPolicy(call, &shadowCapabilityTool{})
	if err != nil || len(requests) != 0 {
		t.Fatalf("shadow inferred file rights: %+v %v", requests, err)
	}
	if _, _, _, err = a.toolCapabilityPolicy(messages.ToolCall{Name: "Write", Arguments: map[string]any{"file_path": "/missing-root-file"}}, tools.NewWriteTool()); err == nil || !strings.Contains(err.Error(), "root") {
		t.Fatalf("root grant was not rejected: %v", err)
	}
}

func TestPolicyCommandsPersistCandidateValues(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, kind := range []string{"permission", "sandbox"} {
		t.Run(kind, func(t *testing.T) {
			a := newRuntimeAgent(t)
			cmd := protocol.Command{Type: protocol.CommandSetPermissionPolicy,
				PermissionPolicy: &protocol.SetPermissionPolicy{Policy: protocol.PermissionPolicy{
					Mode: "manual", AlwaysAllow: []string{"Read:*"}, AlwaysDeny: []string{"Bash:rm *"},
				}}}
			if kind == "sandbox" {
				cmd = protocol.Command{Type: protocol.CommandSetSandboxPolicy,
					SandboxPolicy: &protocol.SetSandboxPolicy{Policy: protocol.SandboxPolicy{
						NetworkAccess:         !a.services.cfg.NetworkAccess,
						AdditionalDirectories: []string{filepath.Join(a.services.cfg.Workspace, "extra")},
						DisallowedDirectories: []string{filepath.Join(a.services.cfg.Workspace, "blocked")},
					}}}
			}
			r, err := a.Submit(context.Background(), cmd)
			if err != nil || r.Rejected() {
				t.Fatalf("policy: receipt=%+v err=%v", r, err)
			}
			a.mu.Lock()
			want := a.sessionSettingsLocked()
			a.mu.Unlock()
			saved, err := archive.Load(a.SessionDir(), a.SessionID())
			if err != nil {
				t.Fatal(err)
			}
			if saved.Settings == nil || !reflect.DeepEqual(*saved.Settings, want) {
				t.Fatalf("persisted policy does not match applied policy:\ngot  %+v\nwant %+v", saved.Settings, want)
			}
		})
	}
}

func TestGuardedCommandStillRejectsStaleRevision(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	a := newRuntimeAgent(t)
	before, err := a.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if before.Revision.LogSeq == 0 {
		t.Fatal("expected nonzero initial revision")
	}
	r, err := a.Submit(context.Background(), protocol.Command{Type: protocol.CommandSetPermissionPolicy,
		ExpectedRevision: before.Revision.LogSeq,
		PermissionPolicy: &protocol.SetPermissionPolicy{Policy: protocol.PermissionPolicy{Mode: "manual"}}})
	if err != nil || r.Rejected() {
		t.Fatalf("fresh command: receipt=%+v err=%v", r, err)
	}
	r, err = a.Submit(context.Background(), protocol.Command{Type: protocol.CommandSetPermissionPolicy,
		ExpectedRevision: before.Revision.LogSeq,
		PermissionPolicy: &protocol.SetPermissionPolicy{Policy: protocol.PermissionPolicy{Mode: "auto"}}})
	if err != nil || r.Error == nil || r.Error.Code != protocol.ErrorStaleRevision {
		t.Fatalf("stale command: receipt=%+v err=%v", r, err)
	}
	after, err := a.Snapshot(context.Background())
	if err != nil || after.Settings.Permission.Mode != "manual" {
		t.Fatalf("stale command changed permission mode: %+v err=%v", after.Settings, err)
	}
}

func TestLSPPolicyHelper(t *testing.T) {
	if os.Args[len(os.Args)-1] != "lsp-policy-helper" {
		return
	}
	reader := bufio.NewReader(os.Stdin)
	for {
		size := 0
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				os.Exit(0)
			}
			line = strings.TrimSpace(line)
			if line == "" {
				break
			}
			if strings.HasPrefix(line, "Content-Length:") {
				size, _ = strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, "Content-Length:")))
			}
		}
		body := make([]byte, size)
		if _, err := io.ReadFull(reader, body); err != nil {
			os.Exit(2)
		}
		var request struct {
			ID     int    `json:"id"`
			Method string `json:"method"`
		}
		if err := json.Unmarshal(body, &request); err != nil {
			os.Exit(3)
		}
		if request.ID == 0 {
			continue
		}
		var result any = map[string]any{"capabilities": map[string]any{}}
		if request.Method == "textDocument/documentSymbol" {
			result = []any{}
		}
		reply, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": result})
		fmt.Fprintf(os.Stdout, "Content-Length: %d\r\n\r\n%s", len(reply), reply)
	}
}

func TestCodeNavigateRecordsExternalExecutionBeforePolicyTightening(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("requires Seatbelt")
	}
	cfg := isolatedTestConfig(t, "lsp-policy")
	writable := t.TempDir()
	document := filepath.Join(cfg.Workspace, "main.go")
	if err := os.WriteFile(document, []byte("package main\n"), 0600); err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cfg.AdditionalDirectories = []string{writable}
	cfg.PermissionMode = "auto"
	cfg.EnableGuardian = config.BoolPtr(false)
	cfg.LanguageServers = map[string]workspace.LanguageServer{
		"test": {Argv: []string{executable, "-test.run=^TestLSPPolicyHelper$", "--", "lsp-policy-helper"}, LanguageID: "go", Extensions: []string{".go"}},
	}
	a, err := testNewWithOptions(t, &cfg, Options{EffectiveConfigFrozen: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	frozen := a.services.sandbox.Snapshot()
	if _, err := a.semanticNavigate(context.Background(), cfg, frozen, "outline", document, 1, 0); err != nil {
		t.Fatal(err)
	}
	if !frozen.ExternalExecutionPossible() || !a.services.sandbox.ExternalExecutionPossible() {
		t.Fatal("LSP execution was not recorded on the shared policy")
	}
	cmd := protocol.Command{
		ID: "tighten-after-lsp", Type: protocol.CommandSetSandboxPolicy,
		SandboxPolicy: &protocol.SetSandboxPolicy{Policy: protocol.SandboxPolicy{
			NetworkAccess: cfg.NetworkAccess, AdditionalDirectories: []string{writable}, DisallowedDirectories: []string{writable},
		}},
	}
	receipt := submitTestCommand(t, a, cmd)
	if receipt.Status == protocol.ReceiptScheduled {
		receipt = waitFormalCommandReceipt(t, a, cmd.ID)
	}
	if !receipt.Rejected() {
		t.Fatalf("tightening accepted after arbitrary LSP execution: %+v", receipt)
	}
	if _, err := a.services.sandbox.ResolveWrite(filepath.Join(writable, "file")); err != nil {
		t.Fatalf("rejected tightening changed the published policy: %v", err)
	}
}

func TestExtraReviewMCPReloadAfterSandboxReset(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				ProtocolVersion string `json:"protocolVersion"`
			} `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		if len(req.ID) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		var result any = map[string]any{}
		if req.Method == "initialize" {
			result = map[string]any{"protocolVersion": req.Params.ProtocolVersion, "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]any{"name": "test", "version": "1"}}
		}
		if req.Method == "tools/list" {
			result = map[string]any{"tools": []map[string]any{{"name": "echo", "inputSchema": map[string]any{"type": "object"}}}}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}))
	defer srv.Close()
	cfg := testPersistenceConfig(t)
	cfg.NetworkAccess = true
	cfg.EnableProjectMemory = false
	cfg.MCPServers = map[string]mcp.ServerConfig{"remote": {Transport: "sse", BaseURL: srv.URL, NetworkAuthorized: true}}
	a, err := testNewWithOptions(t, &cfg, Options{EffectiveConfigFrozen: true, ProviderRegistry: frozenProviderRegistry(cfg.Model)})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if len(a.services.mcp.Names()) != 1 {
		t.Fatal("fixture MCP did not start")
	}
	for i, allow := range []bool{false, true} {
		cmd := protocol.Command{ID: protocol.CommandID(fmt.Sprintf("sandbox-%d", i)), SessionID: protocol.SessionID(a.SessionID()), Type: protocol.CommandSetSandboxPolicy, SandboxPolicy: &protocol.SetSandboxPolicy{Policy: protocol.SandboxPolicy{NetworkAccess: allow}}}
		r := a.applySandboxPolicy(cmd)
		if r.Rejected() {
			t.Fatal(r.Error)
		}
	}
	changeSettingsForTest(t, a, "")
	if len(a.services.mcp.Names()) != 1 {
		t.Fatal("reload leaves configured MCP permanently disconnected after policy reset")
	}
	_, _ = a.Snapshot(context.Background())
}

func TestPermissionChangePersistsProjectAndChildInherits(t *testing.T) {
	a := newRuntimeAgent(t)
	cmd := protocol.Command{ID: "project-mode", SessionID: protocol.SessionID(a.SessionID()), Type: protocol.CommandSetPermissionPolicy, PermissionPolicy: &protocol.SetPermissionPolicy{Policy: protocol.PermissionPolicy{Mode: "manual"}}}
	if receipt := a.applyCommand(cmd); receipt.Rejected() {
		t.Fatal(receipt.Error)
	}
	fresh := config.Default()
	fresh.Workspace = a.services.cfg.Workspace
	fresh.SessionDir = a.services.cfg.SessionDir
	effective, err := buildEffectiveConfig(fresh, nil, false, Options{})
	if err != nil || effective.PermissionMode != "manual" {
		t.Fatalf("project reload: %s %v", effective.PermissionMode, err)
	}
	cmd.ID = "project-auto"
	cmd.PermissionPolicy.Policy.Mode = "auto"
	if receipt := a.applyCommand(cmd); receipt.Rejected() {
		t.Fatal(receipt.Error)
	}
	effective, err = buildEffectiveConfig(fresh, nil, false, Options{})
	if err != nil || effective.PermissionMode != "auto" {
		t.Fatalf("auto reload: %s %v", effective.PermissionMode, err)
	}
	cfg, opts, err := childOptionsFromParent(a, childPurposeTask)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.PermissionMode != "auto" {
		t.Fatal(cfg.PermissionMode)
	}
	decision, _ := opts.Permissions.Check("Write", map[string]any{"file_path": a.services.cfg.Workspace + "/test.txt"}, permissions.KindWrite)
	if decision != permissions.DecisionAllow {
		t.Fatalf("child write asks for approval: %s", decision)
	}
}

func TestProjectPermissionRecordsProtectedAcrossSandboxConstruction(t *testing.T) {
	a := newRuntimeAgent(t)
	cfg := a.configSnapshot()
	record := filepath.Join(cfg.ProjectPermissionsDir(), "unauthorized.json")
	if _, err := buildSandbox(&cfg, cfg.Workspace).ResolveWrite(record); err == nil {
		t.Fatal("candidate sandbox permits permission record writes")
	}
	out, failed := executeTestTool(t, a, messages.ToolCall{Name: "Write", Arguments: map[string]any{"file_path": record, "content": `{"mode":"auto"}`}})
	if !failed {
		t.Fatalf("ordinary Write modified control state: %s", out)
	}
	if _, err := os.Stat(record); !os.IsNotExist(err) {
		t.Fatalf("denied write created record: %v", err)
	}
	// The host can still persist explicit permission decisions in the protected directory.
	if err := cfg.SaveProjectPermission("manual"); err != nil {
		t.Fatal(err)
	}
	a.Close()
	next, err := testNew(t, &cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	if got := next.services.perms.CurrentMode(); got != "manual" {
		t.Fatalf("legitimate saved mode was not restored: %s", got)
	}
}

func TestApprovedToolRechecksCurrentHardDeny(t *testing.T) {
	a := capabilityTestAgent(t)
	a.services.perms.SetMode(permissions.ModeManual)
	shadow := &shadowCapabilityTool{}
	a.services.registry.RegisterIn("shadow", shadow)
	events := watchTestEvents(t, a)
	done := make(chan bool, 1)
	go func() {
		_, failed := executeTestTool(t, a, messages.ToolCall{ID: "pending-deny", Name: "Read", Arguments: map[string]any{}})
		done <- failed
	}()
	seen := drainUntil(t, events, 5*time.Second, func(ev protocol.EventView) bool { return ev.Kind == protocol.EventApprovalRequest })
	approval := seen[len(seen)-1].Approval
	cmd := protocol.Command{ID: "hard-deny-now", SessionID: protocol.SessionID(a.SessionID()), Type: protocol.CommandSetPermissionPolicy, PermissionPolicy: &protocol.SetPermissionPolicy{Policy: protocol.PermissionPolicy{AlwaysDeny: []string{"Read:*"}}}}
	if receipt := a.applyCommand(cmd); receipt.Rejected() {
		t.Fatal(receipt.Error)
	}
	if denied, _ := a.services.perms.HardDeny("Read", map[string]any{}); !denied {
		t.Fatal("hard deny fixture failed")
	}
	receipt := submitTestCommand(t, a, protocol.Command{ID: "approve-stale-deny", SessionID: protocol.SessionID(a.SessionID()), Type: protocol.CommandApproveTool, Approval: &protocol.ApproveTool{ApprovalID: approval.ID, Approve: true}})
	if receipt.Rejected() {
		t.Fatal(receipt.Error)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("tool stuck")
	}
	if shadow.runs.Load() > 0 {
		t.Fatalf("tool ran %d times under explicit current hard deny", shadow.runs.Load())
	}
}

func TestReviewRound3ResumeHonorsCLISettings(t *testing.T) {
	cfg := testPersistenceConfig(t)
	cfg.EnableProjectMemory = false
	cfg.EnableGuardian = config.BoolPtr(false)
	cfg.PermissionMode = string(permissions.ModeAuto)
	cfg.AlwaysDeny = []string{"Bash:rm"}

	a, err := testNewWithOptions(t, &cfg, Options{EffectiveConfigFrozen: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.persistSettingsFact(a.sessionSettingsLocked(), a.sequences.settingsRev); err != nil {
		t.Fatal(err)
	}
	id := a.SessionID()
	if err := a.CloseContext(nil); err != nil {
		t.Fatal(err)
	}
	saved, err := archive.Load(cfg.SessionDir, id)
	if err != nil {
		t.Fatal(err)
	}
	if saved.Settings == nil {
		t.Fatal("fixture did not persist settings")
	}
	for field, value := range map[string]any{"permission_mode": "manual", "always_deny": []string{"Write"}, "reasoning_effort": "high"} {
		if err := cfg.ApplyCLIOverride(field, value); err != nil {
			t.Fatal(err)
		}
	}
	resumed, err := Resume(&cfg, saved)
	if err != nil {
		t.Fatal(err)
	}
	defer resumed.Close()
	if mode := resumed.services.perms.CurrentMode(); mode != permissions.ModeManual {
		t.Errorf("explicit --mode manual became %q", mode)
	}
	decision, _ := resumed.services.perms.Check("Write", map[string]any{"file_path": "blocked.txt"}, permissions.KindWrite)
	if decision != permissions.DecisionDeny {
		t.Errorf("explicit --disallowedTools Write was lost; decision=%v", decision)
	}
	if got := resumed.services.cfg.ReasoningEffort; got != "high" {
		t.Errorf("explicit --effort high became %q", got)
	}
}

func TestReviewRound3OpenSessionDropsPreviousProjectTools(t *testing.T) {
	cfg := testPersistenceConfig(t)
	cfg.EnableProjectMemory = false
	cfg.EnableGuardian = config.BoolPtr(false)
	trust := config.NewTrustStore(filepath.Join(t.TempDir(), "trust.json"))
	cfg.TrustStore = trust
	cfgB := cfg.Clone()
	cfgB.Workspace = t.TempDir()
	b, err := testNew(t, &cfgB)
	if err != nil {
		t.Fatal(err)
	}
	bid := b.SessionID()
	if err = b.CloseContext(nil); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(cfg.Workspace, ".ccdp")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(`{"tools":[{"name":"ProjectATool","command":"printf project-a","description":"Only for project A"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	project, err := config.LoadProjectSettings(cfg.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := trust.AuthorizeProject(cfg.Workspace, project); err != nil {
		t.Fatal(err)
	}
	a, err := testNew(t, &cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if _, ok := a.services.registry.Get("ProjectATool"); !ok {
		t.Fatal("fixture did not load project tool")
	}
	opened, err := a.OpenSession(bid)
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()
	if opened.services.cfg.Workspace != cfgB.Workspace {
		t.Fatalf("wrong workspace: %s", opened.services.cfg.Workspace)
	}
	if _, ok := opened.services.registry.Get("ProjectATool"); ok {
		t.Error("project A's executable tool leaked into project B's resumed session")
	}
}
