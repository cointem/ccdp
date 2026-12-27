package execution

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"time"
)

// HostShellRequest describes a user-configured host shell command (such as
// lifecycle hooks) that runs directly on the host outside the agent sandbox,
// while keeping bounded output, timeouts, and process-group cleanup.
type HostShellRequest struct {
	Context     context.Context
	Command     string
	Dir         string
	Timeout     time.Duration
	Input       io.Reader
	Env         []string
	OutputLimit int
}

// RunHostShell executes req.Command via /bin/sh directly on the host without
// Seatbelt sandboxing or credential stripping. Callers must only use this for
// trusted, user-authorized host hooks—never for model-generated shell commands.
func RunHostShell(req HostShellRequest) (Result, error) {
	if strings.TrimSpace(req.Command) == "" {
		return Result{}, fmt.Errorf("execution: empty command")
	}
	base := req.Context
	if base == nil {
		base = context.Background()
	}
	timeout := req.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	cctx, cancel := context.WithCancel(base)
	defer cancel()

	cmd := newProcess(exec.CommandContext(cctx, "/bin/sh", "-c", req.Command))
	cmd.SetTimeout(timeout)
	cmd.cmd.Dir = req.Dir
	if req.Env != nil {
		cmd.cmd.Env = req.Env
	}
	if req.Input != nil {
		cmd.cmd.Stdin = req.Input
	}

	limit := req.OutputLimit
	if limit <= 0 {
		limit = DefaultOutputLimit
	}
	stdoutCollector := &limitedBuffer{limit: limit}
	stderrCollector := &limitedBuffer{limit: limit}
	cmd.cmd.Stdout = stdoutCollector
	cmd.cmd.Stderr = stderrCollector

	runErr := cmd.Run()
	resStdout, resStderr := stdoutCollector.String(), stderrCollector.String()
	resOutput := resStdout
	if resStderr != "" {
		if resOutput != "" {
			resOutput += "\n"
		}
		resOutput += resStderr
	}
	collector := &limitedBuffer{limit: limit}
	_, _ = collector.Write([]byte(resOutput))

	res := Result{
		Output:    collector.String(),
		Stdout:    resStdout,
		Stderr:    resStderr,
		Truncated: collector.Truncated() || stdoutCollector.Truncated() || stderrCollector.Truncated(),
	}
	if errors.Is(runErr, exec.ErrWaitDelay) {
		res.Truncated = true
		res.Output += "\n[command output pipe closed after descendant cleanup]"
	}
	processFailed := runErr != nil && !benignPipeClose(runErr) && !errors.Is(runErr, exec.ErrWaitDelay)
	if (cmd.Reason() == "timed_out" || cctx.Err() == context.DeadlineExceeded) && processFailed {
		res.TimedOut = true
		res.ExitCode = -1
		res.Output += fmt.Sprintf("\n[command timed out after %s]", timeout)
		return res, nil
	}
	if runErr == nil || benignPipeClose(runErr) || errors.Is(runErr, exec.ErrWaitDelay) {
		return res, nil
	}
	if ee, ok := runErr.(interface{ ExitCode() int }); ok {
		res.ExitCode = ee.ExitCode()
		return res, nil
	}
	return res, fmt.Errorf("execution: %w", runErr)
}
