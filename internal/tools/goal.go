package tools

import (
	"encoding/json"
	"fmt"
	"strings"

	"ccdp/internal/protocol"
)

// GoalControl is supplied by the runtime for the invoking session. It owns
// persistence, goal identity checks, accounting and continuation scheduling.
type GoalControl interface {
	GetGoal() (*protocol.Goal, error)
	CreateGoal(objective string, tokenBudget *int64) (*protocol.Goal, error)
	UpdateGoal(status, reason string) (*protocol.Goal, error)
}

type CreateGoalTool struct{}
type GetGoalTool struct{}
type UpdateGoalTool struct{}

func NewCreateGoalTool() *CreateGoalTool { return &CreateGoalTool{} }
func NewGetGoalTool() *GetGoalTool       { return &GetGoalTool{} }
func NewUpdateGoalTool() *UpdateGoalTool { return &UpdateGoalTool{} }

func (*CreateGoalTool) Name() string { return "CreateGoal" }
func (*GetGoalTool) Name() string    { return "GetGoal" }
func (*UpdateGoalTool) Name() string { return "UpdateGoal" }

func (*CreateGoalTool) Description() string {
	return `Create a persistent goal only when explicitly requested by the user or system instructions; do not infer goals from ordinary tasks. Set token_budget only when an explicit token budget is requested. Fails if an unfinished goal exists; use UpdateGoal only for status changes. This does not grant any additional permissions.`
}

func (*GetGoalTool) Description() string {
	return `Get the current session's goal, including status, budgets, token and elapsed-time usage, and remaining token budget. A missing goal is returned as null. This does not start or resume work.`
}

func (*UpdateGoalTool) Description() string {
	return `Update the existing goal's status.
Set status to "paused" only at the user's explicit request to pause this goal, never on your own initiative. Report the returned status and stop goal work.
Set status to "complete" only after all requested work is finished and verified against current authoritative evidence; give concrete validation or delivery evidence in reason. When marking a budgeted goal achieved, report the final token usage from the tool result to the user.
Set status to "blocked" only when the same blocking condition has repeated for at least three consecutive goal turns (counting the original turn and automatic continuations) and no meaningful progress can proceed without user input or an external change. If a previously blocked goal is resumed, start a fresh 3-turn blocked audit. Once the blocked threshold is satisfied, set status to "blocked" rather than looping indefinitely.
Do not use "blocked" merely because the work is hard, slow, uncertain, incomplete, or would benefit from clarification.
Do not mark a goal complete merely because its budget is nearly exhausted or because you are stopping work.
You cannot use this tool to edit the objective, increase a budget, or resume work.`
}

func (*CreateGoalTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object", "additionalProperties": false,
		"properties": map[string]any{
			"objective":    map[string]any{"type": "string", "minLength": 1, "description": "The concrete result the user explicitly asked to pursue as a persistent goal."},
			"token_budget": map[string]any{"type": "integer", "minimum": 1, "description": "Optional positive token budget, only when explicitly requested. Omit for no goal-specific token limit."},
		},
		"required": []string{"objective"},
	}
}

func (*GetGoalTool) Parameters() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false}
}

func (*UpdateGoalTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object", "additionalProperties": false,
		"properties": map[string]any{
			"status": map[string]any{"type": "string", "enum": []string{"complete", "blocked", "paused"}},
			"reason": map[string]any{"type": "string", "minLength": 1, "description": "Completion evidence, a verified blocker and what would resolve it, or the user's pause request."},
		},
		"required": []string{"status", "reason"},
	}
}

func (*CreateGoalTool) Execute(ctx *Context, args map[string]any) (Result, error) {
	return executeText(ctx, args, func(ctx *Context) (string, error) {
		controller, err := goalController(ctx, "objective", "token_budget")
		if err != nil {
			return "", err
		}
		objective := strings.TrimSpace(StringArg(ctx.Args, "objective", ""))
		if objective == "" {
			return "", fmt.Errorf("CreateGoal: objective must be a non-empty string")
		}
		var budget *int64
		if raw, supplied := ctx.Args["token_budget"]; supplied {
			if raw == nil {
				return "", fmt.Errorf("CreateGoal: token_budget must be a positive integer")
			}
			n, err := IntArgChecked(ctx.Args, "token_budget", 0)
			if err != nil || n <= 0 {
				return "", fmt.Errorf("CreateGoal: token_budget must be a positive integer")
			}
			value := int64(n)
			budget = &value
		}
		goal, err := controller.CreateGoal(objective, budget)
		return goalResult(goal, err)
	})
}

func (*GetGoalTool) Execute(ctx *Context, args map[string]any) (Result, error) {
	return executeText(ctx, args, func(ctx *Context) (string, error) {
		controller, err := goalController(ctx)
		if err != nil {
			return "", err
		}
		goal, err := controller.GetGoal()
		return goalResult(goal, err)
	})
}

func (*UpdateGoalTool) Execute(ctx *Context, args map[string]any) (Result, error) {
	return executeText(ctx, args, func(ctx *Context) (string, error) {
		controller, err := goalController(ctx, "status", "reason")
		if err != nil {
			return "", err
		}
		status := StringArg(ctx.Args, "status", "")
		if status != "complete" && status != "blocked" && status != "paused" {
			return "", fmt.Errorf("UpdateGoal: status must be complete, blocked or paused")
		}
		reason := strings.TrimSpace(StringArg(ctx.Args, "reason", ""))
		if reason == "" {
			return "", fmt.Errorf("UpdateGoal: reason must describe completion evidence, the blocker or the pause request")
		}
		goal, err := controller.UpdateGoal(status, reason)
		return goalResult(goal, err)
	})
}

func goalController(ctx *Context, allowedArgs ...string) (GoalControl, error) {
	if err := ctx.checkResources(); err != nil {
		return nil, err
	}
	if ctx.Context != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if ctx.Goals == nil {
		return nil, fmt.Errorf("goals are not available in this session")
	}
	for name := range ctx.Args {
		allowed := false
		for _, candidate := range allowedArgs {
			if name == candidate {
				allowed = true
				break
			}
		}
		if !allowed {
			return nil, fmt.Errorf("goal tool: unexpected argument %q", name)
		}
	}
	return ctx.Goals, nil
}

func goalResult(goal *protocol.Goal, err error) (string, error) {
	if err != nil {
		return "", err
	}
	if goal == nil {
		return "null", nil
	}
	type goalToolResponse struct {
		*protocol.Goal
		RemainingTokens *int64 `json:"remaining_tokens,omitempty"`
	}
	resp := goalToolResponse{Goal: goal}
	if goal.TokenBudget > 0 {
		rem := goal.TokenBudget - goal.TokensUsed
		if rem < 0 {
			rem = 0
		}
		resp.RemainingTokens = &rem
	}
	data, err := json.Marshal(resp)
	return string(data), err
}
