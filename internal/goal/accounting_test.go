package goal

import (
	"math"
	"testing"
	"time"

	"ccdp/internal/llm"
	"ccdp/internal/protocol"
)

func TestGoalAccountingEstimatesOnlyMissingUsageFields(t *testing.T) {
	partial := llm.StreamResult{PromptReported: true, PromptTokens: 100, CachedTokens: 20, Text: "partial output with several tokens"}
	tokens, estimated := AttemptTokens(999, partial)
	if !estimated || tokens <= 80 || tokens >= 999 {
		t.Fatalf("missing output was omitted or input discarded: tokens=%d estimated=%t", tokens, estimated)
	}
	partial.CompletionReported = true
	tokens, estimated = AttemptTokens(999, partial)
	if estimated || tokens != 80 {
		t.Fatalf("explicit output zero estimated: tokens=%d estimated=%t", tokens, estimated)
	}
	tokens, estimated = AttemptTokens(999, llm.StreamResult{PromptReported: true, CompletionReported: true})
	if estimated || tokens != 0 {
		t.Fatalf("explicit zeros estimated: tokens=%d estimated=%t", tokens, estimated)
	}
}

func TestChargeBudgetAndOverflow(t *testing.T) {
	now := time.Unix(12, 0)
	g := protocol.Goal{TokenBudget: 10, TokensUsed: 8, Status: protocol.GoalActive}
	if err := Charge(&g, 2, true, now); err != nil {
		t.Fatal(err)
	}
	if g.Status != protocol.GoalBudgetLimited || g.TokensUsed != 10 || g.ModelCalls != 1 || g.RunModelCalls != 1 || !g.TokensEstimated || !g.UpdatedAt.Equal(now) {
		t.Fatalf("charge: %+v", g)
	}
	if LimitReason(&g, 1) != "goal model-call limit reached" || LimitReason(&g, 0) != "goal token budget reached" {
		t.Fatal("unexpected budget precedence")
	}
	g.TokensUsed = math.MaxInt64
	if err := Charge(&g, 1, false, now); err == nil || g.ModelCalls != 1 || g.TokensUsed != math.MaxInt64 {
		t.Fatal("overflow must leave counters unchanged")
	}
}
