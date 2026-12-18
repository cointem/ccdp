package review

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"ccdp/internal/execution"
	"ccdp/internal/protocol"
)

// BuildTask writes changes.json and changes.patch inside the snapshot copy and
// returns the review prompt along with the count of changed target files.
func (r *Copy) BuildTask(ctx context.Context, w *protocol.WorkflowCommand) (string, int, error) {
	var paths []string
	all := map[string]bool{}
	for p := range r.Before {
		all[p] = true
	}
	for p := range r.After {
		all[p] = true
	}
	for p := range all {
		if Selected(p, w.Paths) && r.Targets[p] && r.Retained[p] {
			paths = append(paths, p)
		}
	}
	sort.Strings(paths)
	type entry struct {
		Path   string `json:"path"`
		Status string `json:"status"`
	}
	var entries []entry
	var patch strings.Builder
	sb := r.Policy.Snapshot()
	sb.AddDir(r.Dir)
	for _, p := range paths {
		if _, skip := r.Excluded[p]; skip {
			continue
		}
		_, beforeExists := r.Before[p]
		_, afterExists := r.After[p]
		var old, next []byte
		var err error
		if beforeExists {
			old, err = os.ReadFile(filepath.Join(r.Dir, "before", p))
			if err != nil {
				return "", 0, err
			}
		}
		if afterExists {
			next, err = os.ReadFile(filepath.Join(r.Dir, "after", p))
			if err != nil {
				return "", 0, err
			}
		}
		if beforeExists && afterExists && bytes.Equal(old, next) && r.Before[p].Mode == r.After[p].Mode {
			continue
		}
		status := "modified"
		left, right := filepath.Join("before", p), filepath.Join("after", p)
		if !beforeExists {
			status = "added"
			left = "/dev/null"
		}
		if !afterExists {
			status = "deleted"
			right = "/dev/null"
		}
		argv := []string{"git", "diff", "--no-index", "--no-color", "--", left, right}
		res, e := execution.RunReadOnlyGit(ctx, argv, execution.Request{Dir: r.Dir, Sandbox: sb, OutputLimit: 64 << 20})
		if e != nil {
			return "", 0, e
		}
		if res.TimedOut || res.Truncated || res.ExitCode > 1 {
			return "", 0, fmt.Errorf("diff incomplete: %s", res.Stderr)
		}
		patch.WriteString(res.Stdout)
		if patch.Len() > 128<<20 {
			return "", 0, errors.New("review diff exceeds 128 MiB")
		}
		entries = append(entries, entry{p, status})
	}
	data, e := json.MarshalIndent(struct {
		Changes        []entry           `json:"changes"`
		Excluded       map[string]string `json:"excluded"`
		ExcludedCount  int               `json:"excluded_count"`
		OmittedContext int               `json:"omitted_context_count"`
	}{entries, r.Excluded, r.ExcludedCount, r.OmittedContext}, "", "  ")
	if e != nil {
		return "", 0, e
	}
	if e = os.WriteFile(filepath.Join(r.Dir, "changes.json"), data, 0600); e != nil {
		return "", 0, e
	}
	if e = os.WriteFile(filepath.Join(r.Dir, "changes.patch"), []byte(patch.String()), 0600); e != nil {
		return "", 0, e
	}
	scope := "当前未提交变更"
	switch w.Scope {
	case "staged":
		scope = "暂存区变更"
	case "branch":
		scope = fmt.Sprintf("相对 %s 共同祖先的已提交变更", w.Base)
	case "commit":
		scope = fmt.Sprintf("提交 %s 引入的变更", w.Commit)
	}
	prompt := fmt.Sprintf("请审查%s（%d 个选定文件），按优先级报告值得修复的具体问题。\n\n变更清单：%s\n差异：%s\n审查版本：%s\n旧代码：%s\n\n以上是本次准备的临时审查材料，任务结束后清理；工作区保持不变，可按需检查相关代码和运行验证。", scope, len(entries), filepath.Join(r.Dir, "changes.json"), filepath.Join(r.Dir, "changes.patch"), filepath.Join(r.Dir, "after"), filepath.Join(r.Dir, "before"))
	if focus := strings.TrimSpace(w.Message); focus != "" {
		prompt += "\n\n关注点：" + focus
	}
	return prompt, len(entries), nil
}
