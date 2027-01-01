package query

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"ccdp/internal/atomicfile"
	"ccdp/internal/execution"
	"ccdp/internal/permissions"
	"ccdp/internal/protocol"
	"ccdp/internal/workspace"
)

// RunExternal executes a prechecked argv external command (such as /diff)
// under the session sandbox and permission boundary.
func (s *Service) RunExternal(ctx context.Context, cmd protocol.Command) (string, error) {
	ext := cmd.External
	argv := append([]string{ext.Program}, ext.Args...)
	command := FormatExternalCommand(argv)
	readOnly := ExternalCommandReadOnly(argv)
	var authorizationErr error
	if readOnly && argv[0] == "git" {
		authorizationErr = s.host.AuthorizeGitQuery(ctx, cmd.ID, argv)
	} else {
		authorizationErr = s.host.AuthorizeCommand(ctx, cmd.ID, "Bash", map[string]any{"command": command}, permissions.KindShell)
	}
	if authorizationErr != nil {
		return "", authorizationErr
	}
	sb, dir := s.host.SandboxAndWorkspace()
	env := execution.SanitizedEnvironment(os.Environ())
	request := execution.Request{Context: ctx, Dir: dir, Sandbox: sb, Env: env, OutputLimit: CommandOutputLimit}
	var res execution.Result
	var err error
	if readOnly && argv[0] == "git" {
		res, err = execution.RunReadOnlyGit(ctx, argv, request)
	} else {
		res, err = execution.RunArgv(ctx, argv, request)
	}
	if err != nil {
		return strings.TrimSpace(res.Output), err
	}
	if res.TimedOut {
		return strings.TrimSpace(res.Output), errors.New("external command timed out")
	}
	if res.ExitCode != 0 {
		output := strings.TrimSpace(res.Output)
		return output, ExternalCommandFailure(ext.Program, res.ExitCode, output)
	}
	return strings.TrimSpace(res.Output), nil
}

// RunExport authorizes and writes the session's Markdown export to resolved.
func (s *Service) RunExport(ctx context.Context, cmd protocol.Command, resolved string) (string, error) {
	args := map[string]any{"file_path": resolved}
	if err := s.host.AuthorizeCommand(ctx, cmd.ID, "Write", args, permissions.KindWrite); err != nil {
		return "", err
	}
	data := []byte(s.ExportMarkdown())
	if err := atomicfile.WriteFile(resolved, data, 0o644); err != nil {
		return "", err
	}
	return fmt.Sprintf("exported %d bytes to %s", len(data), resolved), nil
}

// RunInit authorizes and writes the project instruction template exclusively.
func (s *Service) RunInit(ctx context.Context, cmd protocol.Command, path string) (string, error) {
	args := map[string]any{"file_path": path}
	if err := s.host.AuthorizeCommand(ctx, cmd.ID, "Write", args, permissions.KindWrite); err != nil {
		return "", err
	}
	if _, err := os.Lstat(path); err == nil {
		return "", fmt.Errorf("%s already exists", path)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return "", err
	}
	ok := false
	defer func() {
		_ = f.Close()
		if !ok {
			_ = os.Remove(path)
		}
	}()
	if _, err := io.WriteString(f, workspace.InstructionTemplate); err != nil {
		return "", err
	}
	if err := f.Sync(); err != nil {
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	ok = true
	return "wrote " + path + " (edit it with project guidance)", nil
}

func ExternalCommandFailure(program string, exitCode int, output string) error {
	if strings.Contains(output, "Not a git repository") {
		return fmt.Errorf("%s failed: workspace is not a git repository", program)
	}
	if reason := firstOutputLine(output); reason != "" {
		return fmt.Errorf("%s exited with status %d: %s", program, exitCode, reason)
	}
	return fmt.Errorf("%s exited with status %d", program, exitCode)
}

func firstOutputLine(output string) string {
	for _, line := range strings.Split(output, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			return TruncateRunes(line, 200)
		}
	}
	return ""
}

func TruncateRunes(s string, maxLen int) string {
	r := []rune(s)
	if len(r) <= maxLen {
		return s
	}
	return string(r[:maxLen]) + "…"
}

func FormatExternalCommand(argv []string) string {
	parts := make([]string, len(argv))
	for i, arg := range argv {
		parts[i] = shellQuoteCommand(arg)
	}
	return strings.Join(parts, " ")
}

func shellQuoteCommand(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}

func ExternalCommandReadOnly(argv []string) bool {
	if len(argv) < 2 {
		return false
	}
	return permissions.ReadOnlyGitArguments(argv)
}
