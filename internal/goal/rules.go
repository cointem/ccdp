package goal

import (
	"errors"
	"time"

	"ccdp/internal/protocol"
)

func New(id, objective string, budget *int64, now time.Time) *protocol.Goal {
	g := &protocol.Goal{ID: id, Objective: objective, Status: protocol.GoalActive, CreatedAt: now.UTC(), UpdatedAt: now.UTC()}
	if budget != nil {
		g.TokenBudget = *budget
	}
	return g
}

// Apply updates an existing goal copy using a validated session command.
// A nil result without an error clears the goal.
func Apply(g *protocol.Goal, c protocol.GoalCommand, busy bool) (*protocol.Goal, error) {
	if g == nil {
		return nil, errors.New("no goal is set")
	}
	switch c.Action {
	case "edit":
		if busy {
			g.PendingObjective = c.Objective
		} else {
			g.Objective = c.Objective
			g.PendingObjective = ""
		}
		if c.TokenBudget != nil {
			g.TokenBudget = *c.TokenBudget
		}
		if g.Status == protocol.GoalComplete {
			g.Status = protocol.GoalPaused
			g.Reason = "objective edited; resume to continue"
		}
	case "pause":
		if g.Status != protocol.GoalComplete && g.Status != protocol.GoalBudgetLimited {
			g.Status = protocol.GoalPaused
			g.Reason = "paused by user"
		}
	case "resume":
		if busy {
			return nil, errors.New("wait for the current turn to stop before resuming the goal")
		}
		if g.Status == protocol.GoalComplete {
			return nil, errors.New("goal is complete; set a new goal or edit it first")
		}
		if c.TokenBudget != nil {
			g.TokenBudget = *c.TokenBudget
		}
		if g.TokenBudget > 0 && g.TokensUsed >= g.TokenBudget {
			return nil, errors.New("goal token budget is exhausted; increase it or set budget off")
		}
		g.Status = protocol.GoalActive
		g.Reason = ""
		g.RunModelCalls = 0
	case "budget":
		g.TokenBudget = *c.TokenBudget
		enforceBudget(g)
	case "clear":
		return nil, nil
	}
	return g, nil
}

func enforceBudget(g *protocol.Goal) {
	if g.Status == protocol.GoalActive && g.TokenBudget > 0 && g.TokensUsed >= g.TokenBudget {
		g.Status = protocol.GoalBudgetLimited
		g.Reason = "goal token budget reached"
	}
}

func Restore(g *protocol.Goal) (*protocol.Goal, error) {
	if g == nil {
		return nil, nil
	}
	if g.PendingObjective != "" {
		g.Objective = g.PendingObjective
		g.PendingObjective = ""
		if g.Status != protocol.GoalBlocked {
			g.Status = protocol.GoalPaused
			g.Reason = "pending edit restored; resume to continue"
		}
	}
	if g.Status == protocol.GoalActive {
		g.Status = protocol.GoalPaused
		g.Reason = "session restored; resume the goal to continue"
	}
	return g, nil
}
