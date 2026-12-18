// Package workerdispatch centralizes internal worker subprocess dispatch so
// packages never call os.Exit from init(). Worker packages register their
// argument and handler as pure metadata, and entrypoints (main / TestMain)
// invoke RunIfWorker explicitly before initializing application state.
package workerdispatch

import (
	"fmt"
	"os"
	"slices"
	"sync"
)

var (
	mu       sync.RWMutex
	handlers = map[string]func() int{}
)

// Register binds a single internal worker CLI argument to its runner.
// Duplicate or empty registrations panic immediately at startup.
func Register(arg string, run func() int) {
	if arg == "" {
		panic("workerdispatch: empty worker argument")
	}
	if run == nil {
		panic(fmt.Sprintf("workerdispatch: nil handler for %q", arg))
	}
	mu.Lock()
	defer mu.Unlock()
	if _, exists := handlers[arg]; exists {
		panic(fmt.Sprintf("workerdispatch: duplicate registration for %q", arg))
	}
	handlers[arg] = run
}

// Dispatch runs the matching registered worker when args has the form
// [binary, workerArg]. It returns (exitCode, true) when handled.
func Dispatch(args []string) (int, bool) {
	if len(args) != 2 {
		return 0, false
	}
	mu.RLock()
	run, ok := handlers[args[1]]
	mu.RUnlock()
	if !ok {
		return 0, false
	}
	return run(), true
}

// RunIfWorker dispatches os.Args if it matches a registered internal worker
// and exits the process with the worker's exit code.
func RunIfWorker() {
	if code, handled := Dispatch(os.Args); handled {
		os.Exit(code)
	}
}

// Registered returns a sorted snapshot of all registered internal worker arguments.
func Registered() []string {
	mu.RLock()
	defer mu.RUnlock()
	out := make([]string, 0, len(handlers))
	for arg := range handlers {
		out = append(out, arg)
	}
	slices.Sort(out)
	return out
}
