package workerdispatch

import (
	"slices"
	"testing"
)

func TestDispatchAndRegistered(t *testing.T) {
	const arg = "--ccdp-test-worker-dispatch"
	t.Cleanup(func() {
		mu.Lock()
		delete(handlers, arg)
		mu.Unlock()
	})

	called := false
	Register(arg, func() int {
		called = true
		return 42
	})

	if !slices.Contains(Registered(), arg) {
		t.Fatalf("Registered() = %v, missing %q", Registered(), arg)
	}
	if code, ok := Dispatch([]string{"ccdp", "--other"}); ok || code != 0 {
		t.Fatalf("unexpected match for unknown arg: code=%d ok=%v", code, ok)
	}
	if code, ok := Dispatch([]string{"ccdp", arg, "extra"}); ok || code != 0 {
		t.Fatalf("unexpected match for extra args: code=%d ok=%v", code, ok)
	}
	code, ok := Dispatch([]string{"ccdp", arg})
	if !ok || code != 42 || !called {
		t.Fatalf("Dispatch = (%d, %v), called=%v", code, ok, called)
	}
}
