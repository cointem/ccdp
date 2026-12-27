package goal

import (
	"fmt"

	"ccdp/internal/protocol"
)

func StatusLabel(status protocol.GoalStatus) string {
	switch status {
	case protocol.GoalActive:
		return "进行中"
	case protocol.GoalPaused:
		return "已暂停"
	case protocol.GoalBlocked:
		return "已受阻"
	case protocol.GoalBudgetLimited:
		return "已达预算上限"
	case protocol.GoalComplete:
		return "已完成"
	default:
		return string(status)
	}
}

func formatDuration(seconds float64) string {
	if seconds < 0 {
		seconds = 0
	}
	total := int(seconds + 0.5)
	if total < 60 {
		return fmt.Sprintf("%ds", total)
	}
	mins := total / 60
	secs := total % 60
	if mins < 60 {
		return fmt.Sprintf("%dm %02ds", mins, secs)
	}
	hours := mins / 60
	mins = mins % 60
	return fmt.Sprintf("%dh %02dm", hours, mins)
}

func Report(g *protocol.Goal) string {
	if g == nil {
		return "当前未设置持续目标。使用 `/goal <目标>` 开始。"
	}
	budget := "无限制"
	if g.TokenBudget > 0 {
		budget = fmt.Sprint(g.TokenBudget)
	}
	text := fmt.Sprintf("目标：%s\n状态：%s\nToken：%d / %s\n模型调用：%d 次（本次恢复后 %d 次）\n累计用时：%s",
		g.Objective, StatusLabel(g.Status), g.TokensUsed, budget, g.ModelCalls, g.RunModelCalls, formatDuration(g.ActiveTimeSeconds))
	if g.Reason != "" {
		text += "\n说明：" + g.Reason
	}
	if g.PendingObjective != "" {
		text += "\n待生效修改：" + g.PendingObjective
	}
	if g.TokensEstimated {
		text += "\n注：Token 统计包含估算值。"
	}
	switch g.Status {
	case protocol.GoalActive:
		text += "\n\n可用命令：/goal edit <新目标> · /goal pause · /goal budget <数额|off> · /goal clear"
	case protocol.GoalPaused, protocol.GoalBlocked:
		text += "\n\n可用命令：/goal resume · /goal edit <新目标> · /goal clear"
	case protocol.GoalBudgetLimited:
		text += "\n\n可用命令：/goal budget <数额|off> · /goal edit <新目标> · /goal clear"
	case protocol.GoalComplete:
		text += "\n\n可用命令：/goal <新目标> · /goal edit <新目标> · /goal clear"
	}
	return text
}
