package main

import (
	"os"
	"slices"
	"testing"

	"ccdp/internal/codemode"
	"ccdp/internal/execution"
	"ccdp/internal/workerdispatch"
)

func TestMain(m *testing.M) {
	workerdispatch.RunIfWorker()
	os.Exit(m.Run())
}

func TestAllInternalWorkersRegistered(t *testing.T) {
	got := workerdispatch.Registered()
	for _, want := range []string{
		execution.ExecutorArgument,
		execution.FileWorkerArgument,
		codemode.WorkerArgument,
	} {
		if !slices.Contains(got, want) {
			t.Fatalf("missing internal worker registration %q in %v", want, got)
		}
	}
}
