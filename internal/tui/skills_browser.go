package tui

import (
	"fmt"
	"strconv"
	"strings"

	"ccdp/internal/protocol"
	tea "github.com/charmbracelet/bubbletea"
)

type skillsUIState struct {
	report    protocol.SkillsReport
	lastIndex int
}

func (m *Model) skillsState() *skillsUIState {
	if m.skills == nil {
		m.skills = &skillsUIState{}
	}
	return m.skills
}

func (m *Model) openSkillsBrowser(report protocol.SkillsReport) {
	m.openSkillsBrowserAt(report, 0)
}

func (m *Model) openSkillsBrowserAt(report protocol.SkillsReport, selected int) {
	st := m.skillsState()
	st.report = report

	projectCount, userCount := 0, 0
	for _, s := range report.Skills {
		if s.Source == "project" {
			projectCount++
		} else {
			userCount++
		}
	}

	var options []SelectorOption
	if len(report.Skills) == 0 {
		options = append(options, SelectorOption{
			ID:          "empty",
			Disabled:    true,
			Label:       "当前未加载任何 Skill",
			Description: "可在 .ccdp/skills/<name>/SKILL.md 或 ~/.ccdp/skills/<name>/SKILL.md 添加",
		})
	} else {
		for i, s := range report.Skills {
			scopeLabel := "用户"
			if s.Source == "project" {
				scopeLabel = "项目"
			}
			label := fmt.Sprintf("[%s] %s", scopeLabel, sanitizeANSI(s.Name))
			if desc := sanitizeANSI(strings.Join(strings.Fields(s.Description), " ")); desc != "" {
				label += "\n" + desc
			}
			options = append(options, SelectorOption{
				ID:    strconv.Itoa(i),
				Label: label,
			})
		}
	}

	title := fmt.Sprintf("Skills（共 %d 个 · 项目 %d / 用户 %d）", len(report.Skills), projectCount, userCount)
	if selected >= len(options) {
		selected = max(0, len(options)-1)
	}
	m.startSelectorAt(title, options, selected, true, selectorAction{Kind: selectorSkills})
}

func (m *Model) executeSkillsSelection(optionID string) tea.Cmd {
	if m.skills == nil {
		return nil
	}
	idx, err := strconv.Atoi(optionID)
	if err != nil || idx < 0 || idx >= len(m.skills.report.Skills) {
		return nil
	}
	m.skills.lastIndex = idx
	return m.openSkillReader(m.skills.report.Skills[idx])
}

func (m *Model) openSkillReader(skill protocol.SkillView) tea.Cmd {
	scopeLabel := "user"
	if skill.Source == "project" {
		scopeLabel = "project"
	}
	title := fmt.Sprintf("Skill · %s (%s)", sanitizeANSI(skill.Name), scopeLabel)
	return m.openTextReader(title, formatSkillViewText(skill), func(m *Model) {
		if m.skills != nil {
			m.openSkillsBrowserAt(m.skills.report, m.skills.lastIndex)
		}
	})
}

func formatSkillViewText(skill protocol.SkillView) string {
	var out strings.Builder
	scopeLabel := "user"
	if skill.Source == "project" {
		scopeLabel = "project"
	}
	fmt.Fprintf(&out, "%s (%s)\n", skill.Name, scopeLabel)
	if skill.Path != "" {
		fmt.Fprintf(&out, "Path: %s\n", skill.Path)
	}
	if desc := strings.TrimSpace(skill.Description); desc != "" {
		fmt.Fprintf(&out, "Description: %s\n", desc)
	}
	if body := strings.TrimSpace(skill.Body); body != "" {
		out.WriteString("\n")
		out.WriteString(body)
	}
	return strings.TrimRight(out.String(), "\n")
}
