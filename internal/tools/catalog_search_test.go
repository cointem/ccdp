package tools

import (
	"testing"
)

func TestSearchFiltersBeforeRanking(t *testing.T) {
	r := NewRegistry()
	for _, name := range []string{"Alpha_Search", "Beta_Search"} {
		r.Register(&definitionTool{name: name, schema: map[string]any{"type": "object"}})
	}
	lease := r.Acquire()
	if names, load := lease.Search("", "search", nil); load || len(names) != 2 {
		t.Fatalf("ambiguous: %v %v", names, load)
	}
	allowed := map[string]bool{"Beta_Search": true}
	if names, load := lease.Search("", "search", allowed); !load || len(names) != 1 || names[0] != "Beta_Search" {
		t.Fatalf("filtered: %v %v", names, load)
	}
	if names, load := lease.Search("Alpha_Search", "", allowed); load || len(names) != 0 {
		t.Fatalf("hidden: %v %v", names, load)
	}
}
