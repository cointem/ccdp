package goal

import (
	"testing"
	"time"

	"ccdp/internal/protocol"
)

func TestBudgetLimitAndResume(t *testing.T) {
	g := New("id", "goal", nil, time.Now())
	g.TokensUsed = 10
	g.RunModelCalls = 3
	budget := int64(10)
	g, err := Apply(g, protocol.GoalCommand{Action: "budget", TokenBudget: &budget}, false)
	if err != nil || g.Status != protocol.GoalBudgetLimited {
		t.Fatalf("limit: %+v %v", g, err)
	}
	if _, err := Apply(g, protocol.GoalCommand{Action: "resume"}, false); err == nil {
		t.Fatal("resumed exhausted goal")
	}
	budget++
	g, err = Apply(g, protocol.GoalCommand{Action: "resume", TokenBudget: &budget}, false)
	if err != nil || g.Status != protocol.GoalActive || g.RunModelCalls != 0 || g.TokensUsed != 10 {
		t.Fatalf("resume: %+v %v", g, err)
	}
}
