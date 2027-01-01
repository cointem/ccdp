package coding

import (
	"testing"

	"ccdp/internal/changes"
)

type stubHost struct {
	Host
	sid           string
	noPersistence bool
	sessionDir    string
}

func (s stubHost) SessionID() string          { return s.sid }
func (s stubHost) NoSessionPersistence() bool { return s.noPersistence }
func (s stubHost) SessionDir() string         { return s.sessionDir }

func TestServiceStoreInitializationAndTruncation(t *testing.T) {
	initial := changes.New("")
	svc := New(stubHost{sid: "s1", noPersistence: true}, initial, "s1")
	if svc.Store() != initial {
		t.Fatal("expected initial in-memory store to be reused for matching session")
	}
	if got := truncateRunes("abcdef", 3); got != "abc…" {
		t.Fatalf("truncateRunes = %q, want abc…", got)
	}
}
