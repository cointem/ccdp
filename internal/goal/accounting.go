// Package goal contains goal accounting, recovery rules and presentation.
package goal

import (
	"encoding/json"
	"errors"
	"math"
	"time"

	"ccdp/internal/llm"
	"ccdp/internal/protocol"
)

// Provider usage is authoritative when present. Persist estimates alongside
// the attempt, so recovery never needs to reconstruct a partial response.
func AttemptTokens(estimatedInput int, result llm.StreamResult) (int64, bool) {
	inputReported := result.PromptReported || result.PromptTokens > 0
	outputReported := result.CompletionReported || result.CompletionTok > 0
	input := int64(max(0, result.PromptTokens-result.CachedTokens))
	if !inputReported {
		input = int64(max(0, estimatedInput))
	}
	output := int64(max(0, result.CompletionTok))
	if !outputReported {
		encoded, _ := json.Marshal(struct {
			Text      string         `json:"text,omitempty"`
			Reasoning string         `json:"reasoning,omitempty"`
			Tools     []llm.ToolCall `json:"tool_calls,omitempty"`
		}{result.Text, result.Reasoning, result.ToolCalls})
		output = int64(llm.EstimateTokens(string(encoded)))
	}
	return input + output, !inputReported || !outputReported
}

// Charge applies a single accepted attempt to an owner-provided goal copy.
// Identity checks and the durable commit stay with the session owner.
func Charge(g *protocol.Goal, tokens int64, estimated bool, now time.Time) error {
	if tokens < 0 || g.TokensUsed > math.MaxInt64-tokens || g.ModelCalls == math.MaxInt || g.RunModelCalls == math.MaxInt {
		return errors.New("goal accounting counter overflow")
	}
	g.TokensUsed += tokens
	g.ModelCalls++
	g.RunModelCalls++
	g.TokensEstimated = g.TokensEstimated || estimated
	g.UpdatedAt = now.UTC()
	enforceBudget(g)
	return nil
}

// LimitReason checks the cumulative goal budget and the current run's call limit.
func LimitReason(g *protocol.Goal, maxTurns int) string {
	if maxTurns > 0 && g.RunModelCalls >= maxTurns {
		return "goal model-call limit reached"
	}
	if g.TokenBudget > 0 && g.TokensUsed >= g.TokenBudget {
		return "goal token budget reached"
	}
	return ""
}
