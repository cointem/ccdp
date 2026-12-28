package workspace

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ccdp/internal/sandbox"
)

func TestRuleGlobMatching(t *testing.T) {
	cases := []struct {
		pattern string
		path    string
		want    bool
	}{
		{"internal/agent/**/*.go", "internal/agent/step.go", true},
		{"internal/agent/**/*.go", "internal/agent/sub/deep.go", true},
		{"internal/agent/**/*.go", "internal/agent/step.md", false},
		{"internal/agent/**/*.go", "internal/tools/file.go", false},
		{"**/*.sql", "migrations/001.sql", true},
		{"**/*.sql", "schema.sql", true},
		{"cmd/*", "cmd/ccdp", true},
		{"cmd/*", "cmd/ccdp/main.go", false},
		{"docs/**", "docs/usage.md", true},
		{"docs/**", "docs/a/b/c.md", true},
	}
	for _, tc := range cases {
		if got := MatchRuleGlob(tc.pattern, tc.path); got != tc.want {
			t.Errorf("MatchRuleGlob(%q, %q) = %v, want %v", tc.pattern, tc.path, got, tc.want)
		}
	}
}

func TestRulesSplitStaticAndPathScopedWithAuthorization(t *testing.T) {
	root, home := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	rulesDir := filepath.Join(root, ".ccdp", "rules")
	if err := os.MkdirAll(rulesDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rulesDir, "01-always.md"), []byte("Always run go vet."), 0o600); err != nil {
		t.Fatal(err)
	}
	apiRule := "---\npaths:\n  - \"internal/api/**/*.go\"\n  - \"cmd/server/**\"\n---\nValidate all API payloads."
	if err := os.WriteFile(filepath.Join(rulesDir, "02-api.md"), []byte(apiRule), 0o600); err != nil {
		t.Fatal(err)
	}
	policy := sandbox.New(root)
	static, err := LoadInstructionsChecked(root, policy.ResolveRead)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(static, "Always run go vet.") || strings.Contains(static, "Validate all API payloads.") {
		t.Fatalf("unexpected static instructions:\n%s", static)
	}
	conditional, err := LoadPathRulesChecked(root, policy.ResolveRead)
	if err != nil || len(conditional) != 1 {
		t.Fatalf("conditional=%+v err=%v", conditional, err)
	}
	if got := RenderMatchedRules(conditional, []string{"internal/tui/commands.go"}); got != "" {
		t.Fatalf("matched unrelated path: %q", got)
	}
	if got := RenderMatchedRules(conditional, []string{"internal/api/v1/handler.go"}); !strings.Contains(got, "Validate all API payloads.") {
		t.Fatalf("missed matching path: %q", got)
	}
}
