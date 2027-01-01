package review

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	agentquery "ccdp/internal/agent/query"
	"ccdp/internal/changes"
	"ccdp/internal/execution"
	"ccdp/internal/permissions"
	"ccdp/internal/protocol"
	corereview "ccdp/internal/review"
	"ccdp/internal/sandbox"
)

type gitAuthorizationKey struct{}
type sourceKey struct{}

type source struct {
	root   string
	policy *sandbox.Sandbox
}

// WithSource pins the workspace root and sandbox policy used by git queries.
func WithSource(ctx context.Context, root string, policy *sandbox.Sandbox) context.Context {
	return context.WithValue(ctx, sourceKey{}, source{root: root, policy: policy})
}

// WithGitAuthorization overrides git command authorization for review preparation.
func WithGitAuthorization(ctx context.Context, fn func(context.Context, map[string]any) error) context.Context {
	return context.WithValue(ctx, gitAuthorizationKey{}, fn)
}

// CodingGit preserves stdout bytes (including NUL and trailing newlines) and
// refuses truncated results. Every invocation uses the existing approval gate.
func (s *Service) CodingGit(ctx context.Context, id protocol.CommandID, args ...string) ([]byte, error) {
	argv := append([]string{"git"}, args...)
	parameters := map[string]any{"command": agentquery.FormatExternalCommand(argv)}
	if err := s.host.PrecheckCommand("Bash", parameters, permissions.KindShell); err != nil {
		return nil, err
	}
	authorize := func() error {
		return s.host.AuthorizeCommand(ctx, id, "Bash", parameters, permissions.KindShell)
	}
	if reviewAuthorize, ok := ctx.Value(gitAuthorizationKey{}).(func(context.Context, map[string]any) error); ok {
		authorize = func() error { return reviewAuthorize(ctx, parameters) }
	}
	if err := authorize(); err != nil {
		return nil, err
	}
	dir, sb := s.host.WorkspaceAndSandbox()
	if pinned, ok := ctx.Value(sourceKey{}).(source); ok {
		dir, sb = pinned.root, pinned.policy
	}
	r, err := execution.RunReadOnlyGit(ctx, argv, execution.Request{Dir: dir, Sandbox: sb, OutputLimit: 64 << 20})
	if err != nil {
		return nil, err
	}
	if r.TimedOut {
		return nil, errors.New("Git query timed out")
	}
	if r.Truncated {
		return nil, errors.New("Git query exceeded 64 MiB; narrow the scope")
	}
	if r.ExitCode != 0 {
		return nil, fmt.Errorf("git %s: %s", args[0], strings.TrimSpace(r.Stderr))
	}
	return []byte(r.Stdout), nil
}

func (s *Service) ResolveRef(ctx context.Context, id protocol.CommandID, ref string) (string, error) {
	b, err := s.CodingGit(ctx, id, "rev-parse", "--verify", "--end-of-options", ref+"^{commit}")
	return strings.TrimSpace(string(b)), err
}

func (s *Service) GitSnapshot(ctx context.Context, id protocol.CommandID, tree string) (changes.Snapshot, error) {
	store := s.host.CodingStore()
	root, policy := s.host.WorkspaceAndSandbox()
	out := changes.Snapshot{Root: root, Files: map[string]changes.File{}}
	if tree == "" {
		return store.SaveSnapshot(out)
	}
	entries, err := s.GitEntries(ctx, id, tree, false)
	if err != nil {
		return out, err
	}
	type object struct {
		path, oid string
		mode      uint32
		kind      string
	}
	objects := []object{}
	var input strings.Builder
	for path, entry := range entries {
		if entry.Kind == "submodule" {
			out.Excluded = append(out.Excluded, path+": submodule")
			continue
		}
		if _, err := policy.ResolveRead(filepath.Join(root, path)); err != nil {
			out.Excluded = append(out.Excluded, path+": denied")
			continue
		}
		objects = append(objects, object{path, entry.OID, corereview.GitFileMode(entry.Kind, entry.Mode), entry.Kind})
	}
	sort.Slice(objects, func(i, j int) bool { return objects[i].path < objects[j].path })
	for _, o := range objects {
		input.WriteString(o.oid + "\n")
	}
	if len(objects) == 0 {
		return store.SaveSnapshot(out)
	}
	argv := []string{"git", "cat-file", "--batch"}
	params := map[string]any{"command": agentquery.FormatExternalCommand(argv)}
	if err = s.host.PrecheckCommand("Bash", params, permissions.KindShell); err != nil {
		return out, err
	}
	if err = s.host.AuthorizeCommand(ctx, id, "Bash", params, permissions.KindShell); err != nil {
		return out, err
	}
	r, err := execution.RunReadOnlyGit(ctx, argv, execution.Request{Dir: root, Sandbox: policy, Input: strings.NewReader(input.String()), OutputLimit: 128 << 20})
	if err != nil {
		return out, err
	}
	if r.Truncated || r.TimedOut || r.ExitCode != 0 {
		return out, errors.New("Git snapshot incomplete or over 128 MiB")
	}
	reader := bufio.NewReader(strings.NewReader(r.Stdout))
	for _, o := range objects {
		header, err := reader.ReadString('\n')
		if err != nil {
			return out, err
		}
		fields := strings.Fields(header)
		if len(fields) != 3 || fields[0] != o.oid || fields[1] != "blob" {
			return out, errors.New("invalid Git object response")
		}
		n, err := strconv.Atoi(fields[2])
		if err != nil || n < 0 || n > 128<<20 {
			return out, errors.New("invalid Git blob size")
		}
		data := make([]byte, n)
		if _, err = io.ReadFull(reader, data); err != nil {
			return out, err
		}
		if b, err := reader.ReadByte(); err != nil || b != '\n' {
			return out, errors.New("invalid Git blob framing")
		}
		f, err := store.ImportFile(data, o.mode, o.kind)
		if err != nil {
			return out, err
		}
		out.Files[o.path] = f
	}
	return store.SaveSnapshot(out)
}

func (s *Service) Snapshots(ctx context.Context, cmd protocol.Command) (changes.Snapshot, changes.Snapshot, error) {
	w := cmd.Workflow
	var left, right changes.Snapshot
	var err error
	head, err := s.ResolveRef(ctx, cmd.ID, "HEAD")
	if err != nil {
		if w.Scope != "uncommitted" && w.Scope != "staged" {
			return left, right, err
		}
		// Only an unborn symbolic branch may use an empty base. Permission or
		// repository errors must remain visible.
		symbolic, serr := s.CodingGit(ctx, cmd.ID, "symbolic-ref", "-q", "HEAD")
		if serr != nil || !strings.HasPrefix(strings.TrimSpace(string(symbolic)), "refs/heads/") {
			return left, right, err
		}
		refs, serr := s.CodingGit(ctx, cmd.ID, "for-each-ref", "--format=%(refname)", strings.TrimSpace(string(symbolic)))
		if serr != nil || strings.TrimSpace(string(refs)) != "" {
			return left, right, err
		}
		head = ""
	}
	base := head
	target := head
	if w.Scope == "branch" {
		ref, err := s.ResolveRef(ctx, cmd.ID, w.Base)
		if err != nil {
			return left, right, err
		}
		b, err := s.CodingGit(ctx, cmd.ID, "merge-base", "--all", ref, head)
		if err != nil {
			return left, right, err
		}
		ids := strings.Fields(string(b))
		if len(ids) != 1 {
			return left, right, errors.New("ambiguous or missing merge base")
		}
		base = ids[0]
	}
	if w.Scope == "commit" {
		target, err = s.ResolveRef(ctx, cmd.ID, w.Commit)
		if err != nil {
			return left, right, err
		}
		b, err := s.CodingGit(ctx, cmd.ID, "rev-list", "--parents", "-n", "1", target)
		if err != nil {
			return left, right, err
		}
		parents := strings.Fields(string(b))
		if len(parents) > 2 {
			return left, right, errors.New("merge commit requires explicit parent comparison")
		}
		base = ""
		if len(parents) == 2 {
			base = parents[1]
		}
	}
	left, err = s.GitSnapshot(ctx, cmd.ID, base)
	if err != nil {
		return left, right, err
	}
	switch w.Scope {
	case "uncommitted":
		root, sb := s.host.WorkspaceAndSandbox()
		paths, perr := s.GitWorktreePaths(ctx, cmd, root)
		if perr != nil {
			return left, right, perr
		}
		store := s.host.CodingStore()
		right, err = store.CapturePaths(ctx, root, paths, sb)
		if err == nil {
			for path, file := range right.Files {
				file.Mode = corereview.GitFileMode(file.Kind, file.Mode)
				right.Files[path] = file
			}
			right, err = store.SaveSnapshot(right)
		}
	case "staged":
		// write-tree only writes immutable objects; it never changes the index.
		b, serr := s.StagedTree(ctx, cmd.ID)
		if serr != nil {
			return left, right, serr
		}
		right, err = s.GitSnapshot(ctx, cmd.ID, strings.TrimSpace(string(b)))
	default:
		right, err = s.GitSnapshot(ctx, cmd.ID, target)
	}
	return left, right, err
}

// StagedTree uses a private index because write-tree may refresh cache-tree
// extensions even though it does not change the logical staged entries.
func (s *Service) StagedTree(ctx context.Context, id protocol.CommandID) ([]byte, error) {
	path, err := s.CodingGit(ctx, id, "rev-parse", "--git-path", "index")
	if err != nil {
		return nil, err
	}
	root, sb := s.host.WorkspaceAndSandbox()
	index := strings.TrimSpace(string(path))
	if !filepath.IsAbs(index) {
		index = filepath.Join(root, index)
	}
	if _, err = sb.ResolveRead(index); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(index)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "ccdp-read-index-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	tmp := filepath.Join(dir, "index")
	if len(data) > 0 {
		if err = os.WriteFile(tmp, data, 0600); err != nil {
			return nil, err
		}
	}
	sb.AddDir(dir)
	env := append(execution.ReadOnlyGitEnvironment(os.Environ()), "GIT_INDEX_FILE="+tmp)
	r, err := s.GitExec(ctx, id, root, sb, []string{"git", "write-tree"}, env)
	if err != nil {
		return nil, err
	}
	return []byte(r.Stdout), nil
}

func (s *Service) GitExec(ctx context.Context, id protocol.CommandID, dir string, sb *sandbox.Sandbox, argv []string, env []string) (execution.Result, error) {
	args := map[string]any{"command": agentquery.FormatExternalCommand(argv), "working_directory": dir}
	if err := s.host.PrecheckCommand("Bash", args, permissions.KindShell); err != nil {
		return execution.Result{}, err
	}
	if err := s.host.AuthorizeCommand(ctx, id, "Bash", args, permissions.KindShell); err != nil {
		return execution.Result{}, err
	}
	if len(env) == 0 {
		env = execution.SanitizedEnvironmentFor(execution.EnvironmentGit, os.Environ())
	}
	r, err := execution.RunArgv(ctx, argv, execution.Request{Dir: dir, Sandbox: sb, Env: env, OutputLimit: 4 << 20, Timeout: 5 * time.Minute})
	if err != nil {
		return r, err
	}
	if r.Truncated {
		return r, errors.New("git output exceeded limit")
	}
	if r.TimedOut {
		return r, errors.New("git command timed out")
	}
	if r.ExitCode != 0 {
		return r, fmt.Errorf("%s exited %d: %s", argv[0], r.ExitCode, strings.TrimSpace(r.Output))
	}
	return r, nil
}

// GitEntries discovers metadata only; selection and quotas precede blob I/O.
func (s *Service) GitEntries(ctx context.Context, id protocol.CommandID, ref string, index bool) (map[string]corereview.File, error) {
	if ref == "" && !index {
		return map[string]corereview.File{}, nil
	}
	args := []string{"ls-tree", "-rz", ref}
	if index {
		args = []string{"ls-files", "--stage", "-z"}
	}
	listing, err := s.CodingGit(ctx, id, args...)
	if err != nil {
		return nil, err
	}
	return corereview.ParseGitEntries(listing, index)
}

// GitWorktreePaths keeps gitlinks out of regular-file capture.
func (s *Service) GitWorktreePaths(ctx context.Context, cmd protocol.Command, root string) ([]string, error) {
	entries, err := s.GitEntries(ctx, cmd.ID, "", true)
	if err != nil {
		return nil, err
	}
	other, err := s.CodingGit(ctx, cmd.ID, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return nil, err
	}
	for _, p := range strings.Split(string(other), "\x00") {
		if p != "" {
			entries[p] = corereview.File{Path: p, Kind: "regular"}
		}
	}
	paths := make([]string, 0, len(entries))
	for path, entry := range entries {
		if entry.Kind == "submodule" {
			for _, selected := range cmd.Workflow.Paths {
				if selected == path {
					return nil, errors.New("submodule paths are not supported: " + path)
				}
			}
			continue
		}
		info, err := os.Lstat(filepath.Join(root, path))
		if os.IsNotExist(err) || errors.Is(err, syscall.ENOTDIR) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if info.IsDir() {
			continue
		}
		paths = append(paths, path)
	}
	sort.Strings(paths)
	return paths, nil
}

func (s *Service) OpenBlobs(ctx context.Context, cmd protocol.Command, r *corereview.Copy) (*corereview.BlobReader, error) {
	argv := []string{"git", "cat-file", "--batch"}
	params := map[string]any{"command": agentquery.FormatExternalCommand(argv)}
	if err := s.host.PrecheckCommand("Bash", params, permissions.KindShell); err != nil {
		return nil, err
	}
	var err error
	if authorize, ok := ctx.Value(gitAuthorizationKey{}).(func(context.Context, map[string]any) error); ok {
		err = authorize(ctx, params)
	} else {
		err = s.host.AuthorizeCommand(ctx, cmd.ID, "Bash", params, permissions.KindShell)
	}
	if err != nil {
		return nil, err
	}
	p, err := execution.StartReadOnlyGit(execution.StartRequest{Context: ctx, Argv: argv, Dir: r.Root, Sandbox: r.Policy})
	if err != nil {
		return nil, err
	}
	in, err := p.StdinPipe()
	if err != nil {
		execution.CleanupStartedProcess(p)
		return nil, err
	}
	out, err := p.StdoutPipe()
	if err != nil {
		execution.CleanupStartedProcess(p)
		return nil, err
	}
	if err = p.Start(); err != nil {
		return nil, err
	}
	return corereview.NewBlobReader(p, in, out), nil
}
