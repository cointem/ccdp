package execution

import (
	"context"
	"os/exec"

	"ccdp/internal/sandbox"
)

const FileWorkerArgument = "--ccdp-internal-files-v1"

// FileWorkerProfile permits only the fixed Go file service. It cannot fork,
// load project executables or use network services, even if a shell can.
func FileWorkerProfile(policy *sandbox.Sandbox, readRoot string) (string, error) {
	if err := CheckEnvironment(policy); err != nil {
		return "", err
	}
	c := controllerFor(policy.ExecutorID)
	if c == nil {
		return "", ErrEnvironmentUnavailable
	}
	if err := c.Protect(policy); err != nil {
		return "", err
	}
	binary, err := c.Binary()
	if err != nil {
		return "", err
	}
	if readRoot != "" {
		return policy.FileWorkerProfileWithin(binary, readRoot)
	}
	return policy.FileWorkerProfile(binary)
}

func StartFileWorker(ctx context.Context, policy *sandbox.Sandbox, profile string) (*Process, error) {
	binary, err := ExecutorBinary(policy)
	if err != nil {
		return nil, err
	}
	p := newProcess(exec.CommandContext(ctx, sandbox.BackendPath, "-p", profile, "--", binary, FileWorkerArgument))
	p.cmd.Dir, p.cmd.Env = "/", []string{"LANG=C", "GOMAXPROCS=2"}
	return bindController(p, ctx, policy), nil
}
