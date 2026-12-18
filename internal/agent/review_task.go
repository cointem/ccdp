package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"ccdp/internal/execution"
	"ccdp/internal/permissions"
	"ccdp/internal/protocol"
	"ccdp/internal/review"
	"ccdp/internal/session"
)

type reviewFile = review.File
type reviewCopy = review.Copy

func (a *Agent) openReviewBlobs(ctx context.Context, cmd protocol.Command, r *reviewCopy) (*review.BlobReader, error) {
	argv := []string{"git", "cat-file", "--batch"}
	params := map[string]any{"command": formatExternalCommand(argv)}
	if err := a.precheckCommand("Bash", params, permissions.KindShell); err != nil {
		return nil, err
	}
	var err error
	if authorize, ok := ctx.Value(reviewGitAuthorizationKey{}).(func(context.Context, map[string]any) error); ok {
		err = authorize(ctx, params)
	} else {
		err = a.authorizeCommand(ctx, cmd.ID, "Bash", params, permissions.KindShell)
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
	return review.NewBlobReader(p, in, out), nil
}

func (a *Agent) populateReviewCopy(ctx context.Context, cmd protocol.Command, r *reviewCopy) error {
	j := review.Job{
		Copy: r, Workflow: *cmd.Workflow,
		Git:       func(ctx context.Context, args ...string) ([]byte, error) { return a.codingGit(ctx, cmd.ID, args...) },
		OpenBlobs: func(ctx context.Context) (*review.BlobReader, error) { return a.openReviewBlobs(ctx, cmd, r) },
	}
	return j.Prepare(ctx)
}

func (a *Agent) prepareReviewCopy(ctx context.Context, cmd protocol.Command) (r *reviewCopy, err error) {
	a.mu.Lock()
	root := a.services.cfg.Workspace
	limits := a.services.cfg.Review.Limits()
	policy := a.services.sandbox.Snapshot()
	a.mu.Unlock()
	if pinned, ok := ctx.Value(reviewSourceKey{}).(reviewSource); ok {
		root, policy = pinned.root, pinned.policy
	}
	review.CleanAbandoned()
	dir, e := os.MkdirTemp("", "ccdp-review-")
	if e != nil {
		return nil, e
	}
	owner, e := review.OwnDirectory(dir)
	if e != nil {
		os.RemoveAll(dir)
		return nil, e
	}
	r = &reviewCopy{Limits: limits, Dir: dir, Root: root, Policy: policy, Owner: owner, Excluded: map[string]string{}}
	ctx = context.WithValue(ctx, reviewSourceKey{}, reviewSource{root, policy})
	defer func() {
		if err != nil {
			_ = os.RemoveAll(dir)
			owner.Close()
		}
	}()
	for _, side := range []string{"before", "after"} {
		if e = os.Mkdir(filepath.Join(dir, side), 0700); e != nil {
			return nil, e
		}
	}
	w := cmd.Workflow
	head, e := a.resolveReviewRef(ctx, cmd.ID, "HEAD")
	if e != nil {
		if w.Scope != "uncommitted" && w.Scope != "staged" {
			return nil, e
		}
		sym, se := a.codingGit(ctx, cmd.ID, "symbolic-ref", "-q", "HEAD")
		if se != nil {
			return nil, e
		}
		refs, se := a.codingGit(ctx, cmd.ID, "for-each-ref", "--format=%(refname)", strings.TrimSpace(string(sym)))
		if se != nil || len(bytes.TrimSpace(refs)) > 0 {
			return nil, e
		}
		head = ""
	}
	base, target := head, head
	switch w.Scope {
	case "branch":
		ref, e := a.resolveReviewRef(ctx, cmd.ID, w.Base)
		if e != nil {
			return nil, e
		}
		b, e := a.codingGit(ctx, cmd.ID, "merge-base", "--all", ref, head)
		if e != nil {
			return nil, e
		}
		ids := strings.Fields(string(b))
		if len(ids) != 1 {
			return nil, errors.New("ambiguous merge base")
		}
		base = ids[0]
	case "commit":
		target, e = a.resolveReviewRef(ctx, cmd.ID, w.Commit)
		if e != nil {
			return nil, e
		}
		b, e := a.codingGit(ctx, cmd.ID, "rev-list", "--parents", "-n", "1", target)
		if e != nil {
			return nil, e
		}
		parents := strings.Fields(string(b))
		base = ""
		if len(parents) > 2 && w.Parent == 0 {
			return nil, errors.New("merge commit requires --parent")
		}
		parent := max(1, w.Parent)
		if len(parents) > 1 {
			if parent >= len(parents) {
				return nil, errors.New("invalid parent number")
			}
			base = parents[parent]
		}
	case "uncommitted", "staged":
	default:
		return nil, fmt.Errorf("unsupported review scope %q", w.Scope)
	}
	r.BaseOID, r.TargetOID = base, target
	if w.Scope == "uncommitted" || w.Scope == "staged" {
		r.TargetOID = ""
	}
	r.Before, e = a.gitEntries(ctx, cmd.ID, base, false)
	if e != nil {
		return nil, e
	}
	if w.Scope != "uncommitted" {
		r.After, e = a.gitEntries(ctx, cmd.ID, target, w.Scope == "staged")
		if e != nil {
			return nil, e
		}
	} else {
		// The index is read once to detect conflicts and obtain tracked modes.
		source, err := os.OpenRoot(root)
		if err != nil {
			return nil, err
		}
		defer source.Close()
		listing, e := a.codingGit(ctx, cmd.ID, "ls-files", "-z", "--cached", "--others", "--exclude-standard")
		if e != nil {
			return nil, e
		}
		conflicts, e := a.codingGit(ctx, cmd.ID, "ls-files", "-u", "-z")
		if e != nil {
			return nil, e
		}
		if len(conflicts) > 0 {
			return nil, errors.New("resolve index conflicts before review")
		}
		r.After = map[string]reviewFile{}
		for _, path := range strings.Split(string(listing), "\x00") {
			if path == "" {
				continue
			}
			if _, ok := r.After[path]; ok {
				continue
			}

			info, e := source.Lstat(path)
			if os.IsNotExist(e) || errors.Is(e, syscall.ENOTDIR) {
				continue
			}
			if e != nil {
				return nil, e
			}
			if info.IsDir() {
				continue
			}
			v := reviewFile{Path: path, Mode: gitFileMode("regular", uint32(info.Mode().Perm())), Kind: "regular"}
			if info.Mode()&os.ModeSymlink != 0 {
				v.Kind, v.Mode = "symlink", 0
			} else if !info.Mode().IsRegular() {
				v.Kind = "nonregular"
			}
			r.After[path] = v
			if e = ctx.Err(); e != nil {
				return nil, e
			}
		}
	}
	if e = a.populateReviewCopy(ctx, cmd, r); e != nil {
		return nil, e
	}
	// Excluded entries are absent on both sides of the textual comparison.
	for path := range r.Excluded {
		for _, side := range []string{"before", "after"} {
			_ = os.Remove(filepath.Join(dir, side, path))
		}
	}
	return r, nil
}

func (a *Agent) runReviewWith(ctx context.Context, cmd protocol.Command, execute reviewExecutor) (output string, outcome protocol.ExecutionOutcome, operationErr error) {
	if cmd.Workflow.Action != "" {
		output, operationErr = a.readReviews(cmd.Workflow)
		return output, protocol.OutcomeSuccess, operationErr
	}
	started := time.Now()
	a.reviewProgress(ctx, cmd.ID, "审查：准备变更材料")
	a.mu.Lock()
	limits := a.services.cfg.Review.Limits()
	a.mu.Unlock()
	prepCtx, cancel := context.WithTimeout(ctx, time.Duration(limits.PrepareSeconds)*time.Second)
	copy, e := a.prepareReviewCopy(prepCtx, cmd)
	defer cancel()
	if e != nil {
		return "审查准备失败：" + e.Error(), protocol.OutcomeFailed, e
	}
	defer func() {
		if err := os.RemoveAll(copy.Dir); err != nil {
			output += "\n\n临时代码清理失败，下次审查会重试回收：" + err.Error()
		}
		_ = copy.Owner.Close()
	}()
	prompt, count, e := copy.BuildTask(prepCtx, cmd.Workflow)
	if e != nil {
		return "审查准备失败：" + e.Error(), protocol.OutcomeFailed, e
	}
	cancel()
	outcome = protocol.OutcomeSuccess
	defer func() {
		if operationErr != nil {
			outcome = protocol.OutcomeFailed
			if errors.Is(operationErr, context.Canceled) {
				outcome = protocol.OutcomeCancelled
			}
			if output == "" {
				output = "审查未完成：" + operationErr.Error()
			}
		}
		if len(copy.Excluded) > 0 {
			if operationErr == nil {
				outcome = protocol.OutcomePartial
			}
			output += fmt.Sprintf("\n\n## 未覆盖项（共 %d 项，最多列出 256 项）\n", copy.ExcludedCount)
			keys := make([]string, 0, len(copy.Excluded))
			for p := range copy.Excluded {
				keys = append(keys, p)
			}
			sort.Strings(keys)
			for _, p := range keys {
				output += fmt.Sprintf("- %q: %s\n", p, copy.Excluded[p])
			}
		}
		if copy.OmittedContext > 0 {
			output += fmt.Sprintf("\n\n辅助上下文有 %d 个文件未复制；不计入选定变更的未覆盖项。", copy.OmittedContext)
		}
		output += fmt.Sprintf("\n\n审查范围：%s；用时 %s。变更材料对应准备期间的内容；实际检查与验证见报告。", cmd.Workflow.Scope, time.Since(started).Round(time.Millisecond))
		row := session.ReviewRecorded{ID: string(cmd.ID), Status: string(outcome), Scope: cmd.Workflow.Scope, BaseOID: copy.BaseOID, TargetOID: copy.TargetOID, StartedAt: started, FinishedAt: time.Now()}
		state := a.codingState()
		state.reviewMu.Lock()
		if state.pendingReviews == nil {
			state.pendingReviews = map[string]pendingReview{}
		}
		state.pendingReviews[row.ID] = pendingReview{row, output}
		state.reviewMu.Unlock()
		if e := a.saveReview(row.ID); e != nil {
			operationErr = errors.Join(operationErr, &reviewSaveError{cause: e, id: row.ID})
		}
	}()
	if count == 0 {
		if len(copy.Excluded) > 0 {
			return "选定范围存在无法检查的文件。", outcome, nil
		}
		return "所选范围无变更。", outcome, nil
	}
	cfg, opts, e := childOptionsFromParent(a, childPurposeReview)
	if e != nil {
		return "", outcome, e
	}
	bindReviewInstructions(&cfg)
	opts.RootContext = ctx
	a.reviewProgress(ctx, cmd.ID, "审查：检查差异与相关代码")
	output, e = execute(ctx, cfg, opts, prompt)
	if e == nil && strings.TrimSpace(output) == "" {
		e = errors.New("review ended without a final report")
	}
	return output, outcome, e
}
