package agent

import (
	"encoding/json"
	"strings"
	"testing"

	"ccdp/internal/mcp"
	"ccdp/internal/permissions"
	"ccdp/internal/skills"
)

func TestBuildPermissionsSkillsAndMCPReports(t *testing.T) {
	permReport := buildPermissionsReport(&queryRuntimeSnapshot{
		permissions: permissions.Snapshot{
			Mode: permissions.ModeManual,
			Policy: permissions.Policy{
				AlwaysAllow: []string{"Bash:go test *"},
				AlwaysDeny:  []string{"Bash:rm -rf *"},
			},
		},
	})
	if permReport.Mode != "manual" || len(permReport.AlwaysAllow) != 1 || len(permReport.AlwaysDeny) != 1 {
		t.Fatalf("unexpected permissions report: %+v", permReport)
	}

	skillsReport := buildSkillsReport([]skills.Skill{
		{Name: "z-user", Source: "user", Description: "user skill", Body: "user body"},
		{Name: "a-proj", Source: "project", Description: "proj skill", Body: "proj body", Path: "/repo/.ccdp/skills/a-proj"},
	})
	if len(skillsReport.Skills) != 2 || skillsReport.Skills[0].Name != "a-proj" || skillsReport.Skills[1].Name != "z-user" {
		t.Fatalf("project skills should sort before user skills: %+v", skillsReport.Skills)
	}

	mcpReport := buildMCPReport([]mcp.ServerSnapshot{
		{
			Name:      "exa",
			Transport: "http",
			BaseURL:   "https://mcp.exa.ai/mcp?api_key=secret-token",
			Tools: []mcp.ToolDef{
				{
					Name:        "search",
					Description: "web search",
					InputSchema: map[string]any{"type": "object"},
				},
			},
		},
	})
	if len(mcpReport.Servers) != 1 || len(mcpReport.Servers[0].Tools) != 1 {
		t.Fatalf("unexpected MCP report: %+v", mcpReport)
	}
	if strings.Contains(mcpReport.Servers[0].Target, "secret-token") {
		t.Fatalf("MCP target leaked secret query parameter: %q", mcpReport.Servers[0].Target)
	}
	if mcpReport.Servers[0].Tools[0].QualifiedName != "mcp__exa__search" {
		t.Fatalf("unexpected qualified name: %q", mcpReport.Servers[0].Tools[0].QualifiedName)
	}
	if _, err := json.Marshal(mcpReport); err != nil {
		t.Fatalf("marshal MCPReport failed: %v", err)
	}
}
