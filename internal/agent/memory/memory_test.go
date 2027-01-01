package memory

import (
	"strings"
	"testing"

	"ccdp/internal/config"
)

func TestDisabledMemoryReportAndSection(t *testing.T) {
	cfg := config.Default()
	cfg.EnableProjectMemory = false
	section, err := Section(cfg)
	if err != nil || section != "" {
		t.Fatalf("disabled section = %q, err = %v", section, err)
	}
	report, err := BuildReport(cfg, false)
	if err != nil || report.Enabled {
		t.Fatalf("disabled report = %+v, err = %v", report, err)
	}
	text, err := FormatReport(cfg, false)
	if err != nil || !strings.Contains(text, "Memory is off") {
		t.Fatalf("disabled format = %q, err = %v", text, err)
	}
}
