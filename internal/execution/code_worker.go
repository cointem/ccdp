package execution

import (
	"context"
	"os/exec"

	"ccdp/internal/sandbox"
)

// CodeWorker uses a separate deny-by-default profile, never the workspace
// profile (which deliberately allows host reads). There is no shell, network,
// project/session read, filesystem write, or process-fork permission.
func CodeWorker(ctx context.Context, args ...string) (*Process, error) {
	id, _ := ctx.Value(controllerContextKey{}).(string)
	c := controllerFor(id)
	if c == nil {
		return nil, ErrEnvironmentUnavailable
	}
	executable, err := c.Binary()
	if err != nil {
		return nil, err
	}
	profile, err := CodeWorkerProfile(executable)
	if err != nil {
		return nil, err
	}
	p := newProcess(exec.CommandContext(ctx, sandbox.BackendPath, append([]string{"-p", profile, "--", executable}, args...)...))
	p.cmd.Dir = "/"
	p.cmd.Env = []string{"LANG=C", "TZ=UTC", "GOMAXPROCS=2"}
	return bindController(p, ctx, &sandbox.Sandbox{ExecutorID: id}), nil
}

type controllerContextKey struct{}

// WithController routes infrastructure workers through the root executor.
func WithController(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, controllerContextKey{}, id)
}

// CodeWorkerProfile delegates to internal/sandbox so all SBPL generation lives
// in a single package.
func CodeWorkerProfile(executable string) (string, error) {
	return sandbox.CodeWorkerProfile(executable)
}
