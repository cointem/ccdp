// Package workspace discovers project instructions and inventories workspace files.
package workspace

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"ccdp/internal/fsops"
)

// Instruction limits are deliberately independent of the model context
// window.  Instructions are discovered from files outside the session log,
// so an unexpectedly large AGENTS.md must not turn prompt construction into
// an unbounded read or allocation.
const (
	DefaultMaxInstructionFileBytes = 256 << 10
	DefaultMaxInstructionsBytes    = 512 << 10
)

// Info is a snapshot of a workspace.
type Info struct {
	Root      string // absolute workspace root
	IsGitRepo bool
	GitRoot   string  // absolute repo root (== Root when not a git repo)
	Branch    string  // current branch, empty when not a git repo
	FileCount int     // number of tracked/visible files
	Ignored   int     // files skipped via .gitignore / rules
	Files     []Entry // visible files, sorted by relative path
	Truncated bool    // inventory reached its bound
}

// Entry is one visible file in the workspace.
type Entry struct {
	RelPath string // path relative to Root, using forward slashes
	IsDir   bool
}

// Scan walks the workspace and returns a model of it. maxFiles caps the
// inventory (cheap guard against enormous trees).
func Scan(root string, maxFiles int) (*Info, error) {
	return ScanContext(context.Background(), root, maxFiles)
}

// ScanContext walks until the inventory bound or invocation cancellation.
func ScanContext(ctx context.Context, root string, maxFiles int) (*Info, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	if maxFiles <= 0 {
		maxFiles = 300
	}

	gitRoot, isRepo, branch := detectGit(abs)
	info := &Info{
		Root:      abs,
		IsGitRepo: isRepo,
		GitRoot:   gitRoot,
		Branch:    branch,
	}

	ignore := NewMatcher()
	// Load only ancestors and visited directories. A preliminary recursive
	// gitignore scan would defeat maxFiles and descend into dependency trees.
	if isRepo {
		var ancestors []string
		for dir := abs; dir != gitRoot; {
			dir = filepath.Dir(dir)
			ancestors = append(ancestors, dir)
		}
		for i := len(ancestors) - 1; i >= 0; i-- {
			base, _ := filepath.Rel(gitRoot, ancestors[i])
			if base == "." {
				base = ""
			}
			_ = ignore.loadFile(filepath.Join(ancestors[i], ".gitignore"), base)
		}
	}

	// Default skips: version control, dependency dirs, hidden files.
	alwaysSkip := map[string]bool{
		".git": true, ".hg": true, ".svn": true, "node_modules": true,
		"__pycache__": true, ".venv": true, "venv": true, "vendor": true,
		"target": true, "dist": true, "build": true, ".next": true,
		".turbo": true, ".idea": true, ".vscode": true, "Pods": true,
		"derived_data": true, ".gradle": true, "go.sum": false,
	}

	walkErr := filepath.WalkDir(abs, func(path string, d os.DirEntry, err error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err != nil {
			return nil
		}
		if path == abs {
			if isRepo {
				base, _ := filepath.Rel(gitRoot, path)
				if base == "." {
					base = ""
				}
				_ = ignore.loadFile(filepath.Join(path, ".gitignore"), base)
			}
			return nil
		}
		rel, rerr := filepath.Rel(abs, path)
		if rerr != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)

		// Apply skip rules to every path component. Dependency/build folders
		// can occur below package roots (for example packages/app/node_modules),
		// and checking only the first component would descend into them.
		if hasAlwaysSkippedComponent(rel, alwaysSkip) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			info.Ignored++
			return nil
		}

		// Hidden entries (dot-prefixed) are skipped unless explicitly wanted.
		if strings.HasPrefix(d.Name(), ".") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			info.Ignored++
			return nil
		}

		ignoreRel, _ := filepath.Rel(gitRoot, path)
		if ignored, ok := ignore.Match(ignoreRel, d.IsDir()); ok && ignored {
			if d.IsDir() {
				return filepath.SkipDir
			}
			info.Ignored++
			return nil
		}

		if len(info.Files) >= maxFiles {
			info.Truncated = true
			return filepath.SkipAll
		}
		if isRepo && d.IsDir() {
			_ = ignore.loadFile(filepath.Join(path, ".gitignore"), filepath.ToSlash(ignoreRel))
		}

		info.FileCount++
		e := Entry{
			RelPath: rel,
			IsDir:   d.IsDir(),
		}
		info.Files = append(info.Files, e)
		return nil
	})

	if walkErr != nil {
		return nil, walkErr
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sort.Slice(info.Files, func(i, j int) bool {
		a, b := info.Files[i], info.Files[j]
		if a.IsDir != b.IsDir {
			return a.IsDir
		}
		return a.RelPath < b.RelPath
	})

	// Recompute FileCount as the number of non-directory files.
	nonDir := 0
	for _, f := range info.Files {
		if !f.IsDir {
			nonDir++
		}
	}
	info.FileCount = nonDir
	return info, nil
}

func hasAlwaysSkippedComponent(rel string, alwaysSkip map[string]bool) bool {
	for _, component := range strings.Split(rel, "/") {
		if alwaysSkip[component] {
			return true
		}
	}
	return false
}

// detectGit finds the nearest .git directory and current branch.
func detectGit(dir string) (gitRoot string, isRepo bool, branch string) {
	cur := dir
	for {
		if _, err := os.Stat(filepath.Join(cur, ".git")); err == nil {
			branch = currentBranch(cur)
			return cur, true, branch
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return dir, false, ""
		}
		cur = parent
	}
}

// currentBranch reads HEAD to determine the branch name.
func currentBranch(repo string) string {
	data, err := os.ReadFile(filepath.Join(repo, ".git", "HEAD"))
	if err != nil {
		return ""
	}
	line := strings.TrimSpace(string(data))
	const prefix = "ref: refs/heads/"
	if rest, ok := strings.CutPrefix(line, prefix); ok {
		return rest
	}
	return line // detached HEAD → commit hash
}

// InstructionFile is the project-level agent instructions file (AGENTS.md),
// mirroring Codex's AGENTS.md and Claude Code's CLAUDE.md.
const InstructionFile = "AGENTS.md"

// ProjectInstructionFile is the per-project overrides file.
const ProjectInstructionFile = ".ccdp" + string(filepath.Separator) + "AGENTS.md"

// UserInstructionFile is the user-level instructions file (~/.ccdp/AGENTS.md),
// mirroring Claude Code's ~/.claude/CLAUDE.md.
const UserInstructionFile = ".ccdp" + string(filepath.Separator) + "AGENTS.md"

// InstructionTemplate is what /init writes.
const InstructionTemplate = `# Project Instructions

Write guidance for ccdp (or any coding agent) working in this repository.

## Build & Test

- What command builds the project?
- What command runs the tests?

## Conventions

- Code style, naming, and architecture rules the agent must follow.
- Files or directories the agent should never modify.

## Commands

- Frequently used commands and their effects.
`

// LoadInstructionsChecked authorizes and collects instructions in order:
// ~/.ccdp/AGENTS.md, git-root AGENTS.md, workspace AGENTS.md, then workspace
// .ccdp/AGENTS.md. Missing files are optional; invalid, denied or oversized
// files return an error with their path.
func LoadInstructionsChecked(root string, authorize func(string) (string, error)) (string, error) {
	return LoadInstructionsBoundedChecked(root, DefaultMaxInstructionsBytes, authorize)
}

// LoadInstructionsBoundedChecked applies an explicit aggregate output bound
// in addition to the independent per-file read limit.
func LoadInstructionsBoundedChecked(root string, maxBytes int, authorize func(string) (string, error)) (string, error) {
	if authorize == nil {
		return "", fmt.Errorf("workspace: read policy is required")
	}
	if maxBytes <= 0 {
		return "", fmt.Errorf("workspace: invalid instruction output limit")
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf("workspace: resolve root: %w", err)
	}
	rootInfo, err := os.Stat(abs)
	if err != nil {
		return "", fmt.Errorf("workspace: stat root %q: %w", abs, err)
	}
	if !rootInfo.IsDir() {
		return "", fmt.Errorf("workspace: root %q is not a directory", abs)
	}
	gitRoot, isRepo, _ := detectGit(abs)

	var files []string
	if home, herr := os.UserHomeDir(); herr == nil {
		files = append(files, filepath.Join(home, UserInstructionFile))
	}
	if isRepo && gitRoot != abs {
		files = append(files, filepath.Join(gitRoot, InstructionFile))
	}
	files = append(files, filepath.Join(abs, InstructionFile))
	files = append(files, filepath.Join(abs, ProjectInstructionFile))

	var sb strings.Builder
	used := 0
	seen := map[string]bool{}
	for _, f := range files {
		if seen[f] {
			continue
		}
		seen[f] = true
		if _, err := os.Lstat(f); errors.Is(err, os.ErrNotExist) {
			continue
		}
		data, truncated, err := readBounded(f, DefaultMaxInstructionFileBytes, authorize)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return strings.TrimSpace(sb.String()), fmt.Errorf("workspace: read instructions %q: %w", f, err)
		}
		if truncated {
			return strings.TrimSpace(sb.String()), fmt.Errorf("workspace: instructions %q exceeds %d bytes", f, DefaultMaxInstructionFileBytes)
		}
		content := strings.TrimSpace(string(data))
		if content == "" {
			continue
		}
		piece := fmt.Sprintf("### Instructions from %s\n%s\n\n", f, content)
		if len(piece) > maxBytes-used {
			return strings.TrimSpace(sb.String()), fmt.Errorf("workspace: instructions %q exceed aggregate limit %d bytes", f, maxBytes)
		}
		sb.WriteString(piece)
		used += len(piece)
	}
	unconditionalRules, _, err := loadRulesBoundedChecked(abs, maxBytes-used, authorize)
	if err != nil {
		return strings.TrimSpace(sb.String()), err
	}
	if unconditionalRules != "" {
		sb.WriteString(unconditionalRules)
	}
	return strings.TrimSpace(sb.String()), nil
}

// readBounded reads at most maxBytes+1 bytes so the caller can distinguish an
// exact-size file from one that exceeded the limit.  It intentionally avoids
// os.ReadFile, whose allocation is based on an attacker-controlled file size.
func readBounded(path string, maxBytes int, authorize func(string) (string, error)) ([]byte, bool, error) {
	if maxBytes <= 0 {
		return nil, false, fmt.Errorf("workspace: invalid read limit")
	}
	f, err := fsops.OpenAuthorizedRegular("", path, authorize)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, int64(maxBytes)+1))
	if err != nil {
		return nil, false, err
	}
	if len(data) > maxBytes {
		return data[:maxBytes], true, nil
	}
	return data, false, nil
}
