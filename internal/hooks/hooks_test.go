package hooks

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func testOptions(t *testing.T, dir string) Options {
	return Options{Workspace: dir, Mode: "manual"}
}

func TestPreToolUseDecision(t *testing.T) {
	dir := t.TempDir()
	cfg := Config{
		EventPreToolUse: []HookSpec{
			{Command: `cat > /dev/null << 'EOF'
EOF
echo '{"decision":"deny","reason":"policy"}'
`},
		},
	}
	opts := testOptions(t, dir)
	opts.SessionID = "s1"
	m := NewManager(cfg, opts)
	out := m.PreToolUse(context.Background(), "Bash", map[string]any{"command": "rm x"})
	if out.Decision != DecisionDeny || out.Reason != "policy" {
		t.Errorf("PreToolUse = %+v, want deny/policy", out)
	}
}

func TestPreToolUseAllow(t *testing.T) {
	dir := t.TempDir()
	m := NewManager(Config{
		EventPreToolUse: []HookSpec{{Command: `echo '{"decision":"allow"}'`}},
	}, testOptions(t, dir))
	out := m.PreToolUse(context.Background(), "Write", map[string]any{})
	if out.Decision != DecisionAllow {
		t.Errorf("PreToolUse = %+v, want allow", out)
	}
}

func TestPostToolUseAppendsOutput(t *testing.T) {
	dir := t.TempDir()
	m := NewManager(Config{
		EventPostToolUse: []HookSpec{{Command: `printf '%s' '{"additionalContext":"[checked]","systemMessage":"lint ok"}'`}},
	}, testOptions(t, dir))
	out := m.PostToolUse(context.Background(), "Bash", map[string]any{}, "out")
	if out.AdditionalContext != "[checked]" || out.SystemMessage != "lint ok" {
		t.Errorf("expected additionalContext and systemMessage, got %+v", out)
	}
}

func TestUserPromptSubmitBlock(t *testing.T) {
	dir := t.TempDir()
	m := NewManager(Config{
		EventUserPromptSubmit: []HookSpec{
			{Command: `input=$(cat); case "$input" in *ban*) echo '{"decision":"block","reason":"forbidden topic"}';; esac`},
		},
	}, testOptions(t, dir))
	out := m.UserPromptSubmit(context.Background(), "please ban this")
	if out.Decision != DecisionBlock {
		t.Errorf("UserPromptSubmit = %+v, want block", out)
	}
	out = m.UserPromptSubmit(context.Background(), "normal request")
	if out.Decision != DecisionNone {
		t.Errorf("UserPromptSubmit = %+v, want no decision", out)
	}
}

func TestHooksDoNotInheritLoginShell(t *testing.T) {
	t.Setenv("SHELL", "/definitely/not/a/shell")
	dir := t.TempDir()
	m := NewManager(Config{
		EventUserPromptSubmit: []HookSpec{
			{Command: `input=$(cat); case "$input" in *portable*) printf '{"decision":"block"}';; esac`},
		},
	}, testOptions(t, dir))

	out := m.UserPromptSubmit(context.Background(), "portable hook")
	if out.Decision != DecisionBlock {
		t.Fatalf("hook inherited login shell instead of POSIX sh: %+v", out)
	}
}

func TestNoHooks(t *testing.T) {
	dir := t.TempDir()
	m := NewManager(nil, testOptions(t, dir))
	if m.Has(EventPreToolUse) {
		t.Error("Has should be false with no config")
	}
	if out := m.PreToolUse(context.Background(), "Bash", nil); out.Decision != DecisionNone {
		t.Error("no hooks should produce no decision")
	}
}

func TestSetContextRefreshesHookPayload(t *testing.T) {
	m := NewManager(nil, Options{SessionID: "old", Workspace: "/old", Mode: "manual"})
	m.SetContext("new", "/new", "manual")
	in := m.baseInput(EventPreToolUse)
	if in.SessionID != "new" || in.CWD != "/new" || in.PermissionMode != "manual" {
		t.Fatalf("stale hook context: %+v", in)
	}
}

func TestHookTimeoutNonBlocking(t *testing.T) {
	dir := t.TempDir()
	m := NewManager(Config{
		EventPreToolUse: []HookSpec{{Command: `sleep 5`}},
	}, Options{Workspace: dir, Mode: "manual", Timeout: 200 * time.Millisecond})
	start := time.Now()
	out := m.PreToolUse(context.Background(), "Bash", nil)
	if time.Since(start) > 2*time.Second {
		t.Error("hook should have timed out quickly")
	}
	// A timed-out hook is a non-blocking error: the chain continues and the
	// tool call proceeds (Claude Code semantics — only exit 2 blocks).
	if out.Decision != DecisionNone {
		t.Errorf("timed-out hook should not veto, got %+v", out)
	}
	if out.Reason == "" {
		t.Error("timeout should be recorded in the reason for diagnostics")
	}
}

func TestExitCode2Blocks(t *testing.T) {
	dir := t.TempDir()
	m := NewManager(Config{
		EventPreToolUse: []HookSpec{{Command: `echo "no way" >&2; exit 2`}},
	}, testOptions(t, dir))
	out := m.PreToolUse(context.Background(), "Bash", map[string]any{"command": "x"})
	if out.Decision != DecisionBlock || out.Reason != "no way" {
		t.Errorf("exit 2 should block with stderr reason, got %+v", out)
	}
}

func TestExitOneNonBlocking(t *testing.T) {
	dir := t.TempDir()
	m := NewManager(Config{
		EventPreToolUse: []HookSpec{{Command: `echo "boom" >&2; exit 1`}},
	}, testOptions(t, dir))
	out := m.PreToolUse(context.Background(), "Bash", map[string]any{"command": "x"})
	if out.Decision != DecisionNone {
		t.Errorf("exit 1 is a non-blocking error, got %+v", out)
	}
	if out.Reason == "" {
		t.Error("failure should be recorded for diagnostics")
	}
}

func TestHookFailureIsFailOpenAcrossAllEvents(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		name  string
		event string
		cmd   string
	}{
		{"post-tool exit 1", EventPostToolUse, `false`},
		{"pre-tool exit 1", EventPreToolUse, `false`},
		{"prompt invalid json", EventUserPromptSubmit, `printf 'not-json'`},
		{"pre-compact exit 1", EventPreCompact, `exit 1`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := NewManager(Config{
				tc.event: []HookSpec{{Command: tc.cmd}},
			}, Options{Workspace: dir, Mode: "manual"})
			out := m.Run(context.Background(), tc.event, nil)
			if out.Decision != DecisionNone {
				t.Fatalf("unexpected failure must fail open, got %+v", out)
			}
			if out.Reason == "" {
				t.Fatal("failure diagnostic should be recorded in reason")
			}
		})
	}
}

func TestConcurrentSetContextAndRunUseOneOptionsSnapshot(t *testing.T) {
	w1 := t.TempDir()
	w2 := t.TempDir()
	// The hook accepts exactly the two complete snapshots below. If Run read
	// SessionID, Workspace and Mode independently while SetContext updated
	// them, a mixed tuple would be reported as a deny.
	command := fmt.Sprintf(`input=$(cat)
if printf '%%s' "$input" | grep -Fq '"session_id":"s1","cwd":"%s","permission_mode":"manual"' || printf '%%s' "$input" | grep -Fq '"session_id":"s2","cwd":"%s","permission_mode":"auto"'; then
  printf '{"additionalContext":"ok"}'
else
  printf '{"decision":"deny","reason":"mixed hook options snapshot"}'
fi`, w1, w2)
	opts := testOptions(t, w1)
	opts.SessionID = "s1"
	m := NewManager(Config{EventPreToolUse: []HookSpec{{Command: command}}}, opts)
	stop := make(chan struct{})
	var setter sync.WaitGroup
	setter.Add(1)
	go func() {
		defer setter.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			m.SetContext("s1", w1, "manual")
			m.SetContext("s2", w2, "auto")
		}
	}()
	for i := 0; i < 20; i++ {
		out := m.PreToolUse(context.Background(), "Read", nil)
		if out.Decision == DecisionDeny {
			t.Fatalf("Run observed a mixed mutable hook context: %+v", out)
		}
	}
	close(stop)
	setter.Wait()
}

func TestMatcherFiltersByToolName(t *testing.T) {
	dir := t.TempDir()
	ran := 0
	m := NewManager(Config{
		EventPreToolUse: []HookSpec{
			{Matcher: "Bash", Command: `echo '{"decision":"deny","reason":"bash-hook"}'`},
			{Matcher: "Write|Edit", Command: `echo '{"decision":"deny","reason":"write-hook"}'`},
			{Matcher: `^Git`, Command: `echo '{"decision":"deny","reason":"git-hook"}'`},
			{Command: `echo '{"decision":"deny","reason":"all-hook"}'`},
		},
	}, testOptions(t, dir))
	_ = ran

	// Bash: only the Bash matcher and the catch-all run; first veto wins.
	out := m.PreToolUse(context.Background(), "Bash", map[string]any{"command": "x"})
	if out.Reason != "bash-hook" {
		t.Errorf("matcher should select the Bash hook first, got %+v", out)
	}

	// Write: write-hook (regex alternative) then catch-all.
	out = m.PreToolUse(context.Background(), "Write", map[string]any{"file_path": "a"})
	if out.Reason != "write-hook" {
		t.Errorf("alternatives matcher should match Write, got %+v", out)
	}

	// GitLog: regex anchor matches, catch-all second.
	out = m.PreToolUse(context.Background(), "GitLog", map[string]any{})
	if out.Reason != "git-hook" {
		t.Errorf("regex matcher should match GitLog, got %+v", out)
	}

	// Read: only the catch-all matches.
	out = m.PreToolUse(context.Background(), "Read", map[string]any{"file_path": "a"})
	if out.Reason != "all-hook" {
		t.Errorf("catch-all should run for Read, got %+v", out)
	}
}

func TestAdditionalContextAggregated(t *testing.T) {
	dir := t.TempDir()
	m := NewManager(Config{
		EventUserPromptSubmit: []HookSpec{
			{Command: `echo '{"additionalContext":"ctx-1"}'`},
			{Command: `echo '{"additionalContext":"ctx-2"}'`},
		},
	}, testOptions(t, dir))
	out := m.UserPromptSubmit(context.Background(), "hi")
	if out.AdditionalContext != "ctx-1ctx-2" {
		t.Errorf("additionalContext should aggregate, got %q", out.AdditionalContext)
	}
}

func TestConfigUnmarshalBothShapes(t *testing.T) {
	var simple Config
	if err := unmarshal(t, `{"PreToolUse":["echo hi"]}`, &simple); err != nil {
		t.Fatal(err)
	}
	if len(simple["PreToolUse"]) != 1 || simple["PreToolUse"][0].Command != "echo hi" {
		t.Errorf("simple form not parsed: %+v", simple)
	}

	var structured Config
	if err := unmarshal(t, `{"PreToolUse":[{"matcher":"Bash","hooks":[{"command":"echo yo","timeout":30}]}]}`, &structured); err != nil {
		t.Fatal(err)
	}
	spec := structured["PreToolUse"][0]
	if spec.Matcher != "Bash" || spec.Command != "echo yo" || spec.Timeout != 30 {
		t.Errorf("structured form not parsed: %+v", spec)
	}
}

func unmarshal(t *testing.T, data string, v any) error {
	t.Helper()
	return json.Unmarshal([]byte(data), v)
}

func TestProjectDirEnv(t *testing.T) {
	dir := t.TempDir()
	m := NewManager(Config{
		EventPreToolUse: []HookSpec{{Command: `printf '%s' "{\"additionalContext\":\"$CCDP_PROJECT_DIR\"}"`}},
	}, testOptions(t, dir))
	out := m.PreToolUse(context.Background(), "Bash", nil)
	if out.AdditionalContext != dir {
		t.Errorf("CCDP_PROJECT_DIR = %q, want %q", out.AdditionalContext, dir)
	}
}

func TestHooksRunOnHostOutsideWorkspaceWithHostEnv(t *testing.T) {
	workspace := t.TempDir()
	outside := filepath.Join(t.TempDir(), "hook-outside.log")
	t.Setenv("CCDP_TEST_HOOK_TOKEN", "host-secret-ok")

	m := NewManager(Config{
		EventStop: []HookSpec{{Command: `printf '%s' "$CCDP_TEST_HOOK_TOKEN" > "$CCDP_TEST_OUTSIDE"`}},
	}, Options{
		Workspace: workspace,
		Mode:      "auto",
		Env:       []string{"CCDP_TEST_OUTSIDE=" + outside},
	})
	out := m.Stop(context.Background())
	if out.Reason != "" {
		t.Fatalf("host hook failed: %+v", out)
	}
	got, err := os.ReadFile(outside)
	if err != nil {
		t.Fatalf("read outside file written by host hook: %v", err)
	}
	if string(got) != "host-secret-ok" {
		t.Fatalf("host hook output = %q, want %q", string(got), "host-secret-ok")
	}
}

func TestConfigMixedShapesAndMarshalRoundTrip(t *testing.T) {
	raw := `{
		"Stop": ["echo done"],
		"PreToolUse": [
			{"matcher": "Bash|Write", "hooks": [{"command": "./guard.sh", "timeout": 30}, {"command": "./audit.sh"}]},
			{"matcher": "Read", "hooks": [{"command": "./read-check.sh", "timeout": 10}]}
		]
	}`
	var cfg Config
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatalf("unmarshal mixed config: %v", err)
	}
	if len(cfg[EventStop]) != 1 || cfg[EventStop][0].Command != "echo done" {
		t.Fatalf("Stop hooks = %+v", cfg[EventStop])
	}
	if len(cfg[EventPreToolUse]) != 3 {
		t.Fatalf("PreToolUse hooks = %+v", cfg[EventPreToolUse])
	}
	encoded, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	var roundTripped Config
	if err := json.Unmarshal(encoded, &roundTripped); err != nil {
		t.Fatalf("unmarshal round-tripped config (%s): %v", string(encoded), err)
	}
	got := roundTripped[EventPreToolUse]
	if len(got) != 3 || got[0].Matcher != "Bash|Write" || got[0].Command != "./guard.sh" || got[0].Timeout != 30 ||
		got[1].Matcher != "Bash|Write" || got[1].Command != "./audit.sh" || got[1].Timeout != 0 ||
		got[2].Matcher != "Read" || got[2].Command != "./read-check.sh" || got[2].Timeout != 10 {
		t.Fatalf("round-trip lost matcher/timeout: %+v (json=%s)", got, string(encoded))
	}
}

func TestHookPayloadIncludesModelImagesAndStopActive(t *testing.T) {
	dir := t.TempDir()
	capture := filepath.Join(dir, "payload.json")
	m := NewManager(Config{
		EventUserPromptSubmit: []HookSpec{{Command: `cat > "$CAPTURE_FILE"`}},
		EventStop:             []HookSpec{{Command: `cat > "$CAPTURE_FILE"`}},
	}, Options{
		SessionID: "s-model",
		Workspace: dir,
		Mode:      "auto",
		Env:       []string{"CAPTURE_FILE=" + capture},
	})
	m.SetModel("kunyou/deepseek-v4.1-flash-1017", false)
	m.UserPromptSubmit(context.Background(), "ocr this", ImageInput{
		Path:      "ccdp-clipboard:1",
		MediaType: "image/png",
		FilePath:  "/tmp/fake.png",
	})
	raw, err := os.ReadFile(capture)
	if err != nil {
		t.Fatal(err)
	}
	var in Input
	if err := json.Unmarshal(raw, &in); err != nil {
		t.Fatal(err)
	}
	if in.Model != "kunyou/deepseek-v4.1-flash-1017" || in.ModelSupportsImages == nil || *in.ModelSupportsImages {
		t.Fatalf("model payload = %q supports=%v, want false", in.Model, in.ModelSupportsImages)
	}
	if len(in.Images) != 1 || in.Images[0].Path != "ccdp-clipboard:1" || in.Images[0].FilePath != "/tmp/fake.png" {
		t.Fatalf("images payload = %+v", in.Images)
	}

	m.Stop(context.Background(), true)
	raw, err = os.ReadFile(capture)
	if err != nil {
		t.Fatal(err)
	}
	var stopIn Input
	if err := json.Unmarshal(raw, &stopIn); err != nil {
		t.Fatal(err)
	}
	if !stopIn.StopHookActive || stopIn.HookEventName != EventStop {
		t.Fatalf("stop payload = %+v", stopIn)
	}
}
