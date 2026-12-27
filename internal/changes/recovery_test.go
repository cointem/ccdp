package changes

import (
	"testing"

	"ccdp/internal/session"
)

func TestMutationsAfterCheckpoint(t *testing.T) {
	point := session.RecoveryPointRecorded{ID: "point", Workspace: "w"}
	first := session.FileMutationRecorded{ID: "a", Workspace: "w"}
	confirmed := first
	confirmed.After = "snapshot"
	records := []session.Record{
		{Event: session.FileMutationRecorded{ID: "old", Workspace: "w"}},
		{Event: &point}, {Event: first},
		{Event: session.FileMutationRecorded{ID: "b", Workspace: "w"}},
		{Event: &confirmed},
		{Event: session.FileMutationRecorded{ID: "a", Workspace: "other"}},
	}
	got := MutationsAfter(records, point)
	if len(got) != 2 || got[0].After != "snapshot" || got[1].ID != "b" {
		t.Fatalf("mutations: %+v", got)
	}
}
