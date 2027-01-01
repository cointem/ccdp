package review

import (
	"strings"
	"testing"

	"ccdp/internal/config"
)

func TestBindInstructionsIdempotent(t *testing.T) {
	cfg := config.Default()
	BindInstructions(&cfg)
	first := cfg.SystemPrompt
	BindInstructions(&cfg)
	if cfg.SystemPrompt != first || !strings.Contains(first, "# 代码审查") {
		t.Fatalf("BindInstructions was not idempotent")
	}
}
