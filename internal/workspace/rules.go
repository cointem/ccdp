package workspace

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

// RulesDir is the per-project and user-level directory for modular Markdown rules.
const RulesDir = ".ccdp" + string(filepath.Separator) + "rules"

// PathRule is a conditional Markdown instruction loaded lazily when matching
// workspace-relative file paths are touched during a session.
type PathRule struct {
	Path  string
	Paths []string
	Body  string
}

// Matches reports whether any normalized relative path matches one of the
// rule's path globs.
func (r PathRule) Matches(relPaths []string) bool {
	for _, rel := range relPaths {
		rel = normalizeRulePath(rel)
		if rel == "" {
			continue
		}
		for _, pattern := range r.Paths {
			if MatchRuleGlob(pattern, rel) {
				return true
			}
		}
	}
	return false
}

// RenderMatchedRules formats all conditional rules matched by touched paths.
func RenderMatchedRules(rules []PathRule, relPaths []string) string {
	if len(rules) == 0 || len(relPaths) == 0 {
		return ""
	}
	var sb strings.Builder
	for _, r := range rules {
		if !r.Matches(relPaths) {
			continue
		}
		if sb.Len() == 0 {
			sb.WriteString("# Path-scoped project rules\n\n")
		}
		fmt.Fprintf(&sb, "### Rules from %s\n%s\n\n", r.Path, r.Body)
	}
	return strings.TrimSpace(sb.String())
}

// LoadPathRulesChecked discovers and authorizes conditional rules (those with
// a frontmatter `paths` list) from ~/.ccdp/rules, <git-root>/.ccdp/rules, and
// <workspace>/.ccdp/rules.
func LoadPathRulesChecked(root string, authorize func(string) (string, error)) ([]PathRule, error) {
	_, conditional, err := loadRulesBoundedChecked(root, DefaultMaxInstructionsBytes, authorize)
	return conditional, err
}

func loadRulesBoundedChecked(root string, maxBytes int, authorize func(string) (string, error)) (unconditional string, conditional []PathRule, err error) {
	if authorize == nil {
		return "", nil, fmt.Errorf("workspace: read policy is required")
	}
	if maxBytes < 0 {
		return "", nil, fmt.Errorf("workspace: invalid instruction output limit")
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return "", nil, fmt.Errorf("workspace: resolve root: %w", err)
	}
	gitRoot, isRepo, _ := detectGit(abs)

	var dirs []string
	if home, herr := os.UserHomeDir(); herr == nil {
		dirs = append(dirs, filepath.Join(home, RulesDir))
	}
	if isRepo && gitRoot != abs {
		dirs = append(dirs, filepath.Join(gitRoot, RulesDir))
	}
	dirs = append(dirs, filepath.Join(abs, RulesDir))

	var files []string
	seenDir := map[string]bool{}
	for _, dir := range dirs {
		if seenDir[dir] {
			continue
		}
		seenDir[dir] = true
		dirFiles, walkErr := collectRuleFiles(dir)
		if walkErr != nil {
			return "", nil, walkErr
		}
		files = append(files, dirFiles...)
	}

	var sb strings.Builder
	used := 0
	seenFile := map[string]bool{}
	for _, f := range files {
		if seenFile[f] {
			continue
		}
		seenFile[f] = true
		data, truncated, readErr := readBounded(f, DefaultMaxInstructionFileBytes, authorize)
		if readErr != nil {
			if errors.Is(readErr, os.ErrNotExist) {
				continue
			}
			return strings.TrimSpace(sb.String()), conditional, fmt.Errorf("workspace: read rule %q: %w", f, readErr)
		}
		if truncated {
			return strings.TrimSpace(sb.String()), conditional, fmt.Errorf("workspace: rule %q exceeds %d bytes", f, DefaultMaxInstructionFileBytes)
		}
		patterns, body, parseErr := parseRuleFrontmatter(string(data))
		if parseErr != nil {
			return strings.TrimSpace(sb.String()), conditional, fmt.Errorf("workspace: parse rule %q: %w", f, parseErr)
		}
		body = strings.TrimSpace(body)
		if body == "" {
			continue
		}
		if len(patterns) > 0 {
			if len(body) > maxBytes-used {
				return strings.TrimSpace(sb.String()), conditional, fmt.Errorf("workspace: rules exceed aggregate limit %d bytes", maxBytes)
			}
			used += len(body)
			conditional = append(conditional, PathRule{Path: f, Paths: patterns, Body: body})
			continue
		}
		piece := fmt.Sprintf("### Instructions from %s\n%s\n\n", f, body)
		if len(piece) > maxBytes-used {
			return strings.TrimSpace(sb.String()), conditional, fmt.Errorf("workspace: rule %q exceeds aggregate limit %d bytes", f, maxBytes)
		}
		sb.WriteString(piece)
		used += len(piece)
	}
	return strings.TrimSpace(sb.String()), conditional, nil
}

func collectRuleFiles(dir string) ([]string, error) {
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("workspace: stat rules %q: %w", dir, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return nil, fmt.Errorf("workspace: rules directory %q must be a real directory", dir)
	}
	var out []string
	walkErr := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == dir {
			return nil
		}
		name := d.Name()
		if strings.HasPrefix(name, ".") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if strings.HasSuffix(strings.ToLower(name), ".md") {
			out = append(out, p)
		}
		return nil
	})
	if walkErr != nil {
		return nil, fmt.Errorf("workspace: walk rules %q: %w", dir, walkErr)
	}
	sort.Strings(out)
	return out, nil
}

// parseRuleFrontmatter extracts an optional `paths` glob list from YAML or JSON
// frontmatter delimited by `---` lines.
func parseRuleFrontmatter(raw string) ([]string, string, error) {
	normalized := strings.ReplaceAll(raw, "\r\n", "\n")
	if !strings.HasPrefix(normalized, "---\n") {
		return nil, raw, nil
	}
	meta, rest, found := strings.Cut(normalized[4:], "\n---")
	if !found {
		return nil, raw, nil
	}
	if rest != "" && !strings.HasPrefix(rest, "\n") {
		return nil, raw, nil
	}
	rest = strings.TrimPrefix(rest, "\n")
	meta = strings.TrimSpace(meta)
	if meta == "" {
		return nil, rest, nil
	}
	if strings.HasPrefix(meta, "{") {
		var obj struct {
			Paths []string `json:"paths"`
		}
		if err := json.Unmarshal([]byte(meta), &obj); err != nil {
			return nil, "", fmt.Errorf("invalid JSON frontmatter: %w", err)
		}
		return cleanRulePatterns(obj.Paths), rest, nil
	}
	var patterns []string
	inPaths := false
	for _, line := range strings.Split(meta, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if strings.HasPrefix(trimmed, "paths:") {
			inPaths = true
			value := strings.TrimSpace(strings.TrimPrefix(trimmed, "paths:"))
			if value == "" {
				continue
			}
			if strings.HasPrefix(value, "[") && strings.HasSuffix(value, "]") {
				inner := strings.TrimSpace(value[1 : len(value)-1])
				if inner != "" {
					for _, part := range strings.Split(inner, ",") {
						patterns = append(patterns, unquoteYAMLValue(part))
					}
				}
			} else {
				patterns = append(patterns, unquoteYAMLValue(value))
			}
			inPaths = false
			continue
		}
		if inPaths && strings.HasPrefix(trimmed, "-") {
			item := strings.TrimSpace(strings.TrimPrefix(trimmed, "-"))
			if item != "" {
				patterns = append(patterns, unquoteYAMLValue(item))
			}
			continue
		}
		if !strings.HasPrefix(line, " ") && !strings.HasPrefix(line, "\t") {
			inPaths = false
		}
	}
	return cleanRulePatterns(patterns), rest, nil
}

func unquoteYAMLValue(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && ((s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'')) {
		return s[1 : len(s)-1]
	}
	return s
}

func cleanRulePatterns(patterns []string) []string {
	var out []string
	for _, p := range patterns {
		p = normalizeRulePath(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func normalizeRulePath(p string) string {
	p = strings.TrimSpace(strings.ReplaceAll(p, "\\", "/"))
	p = strings.TrimPrefix(p, "./")
	p = strings.TrimPrefix(p, "/")
	p = strings.TrimSuffix(p, "/")
	return p
}

// MatchRuleGlob matches a forward-slash relative path against a glob supporting
// `*`, `?`, `[...]`, and recursive `**` directory segments.
func MatchRuleGlob(pattern, relPath string) bool {
	pattern = normalizeRulePath(pattern)
	relPath = normalizeRulePath(relPath)
	if pattern == "" || relPath == "" {
		return false
	}
	return matchSegments(strings.Split(pattern, "/"), strings.Split(relPath, "/"))
}

func matchSegments(pat, segs []string) bool {
	for len(pat) > 0 {
		if pat[0] == "**" {
			// Collapse consecutive ** segments.
			for len(pat) > 1 && pat[1] == "**" {
				pat = pat[1:]
			}
			if len(pat) == 1 {
				return true
			}
			for i := 0; i <= len(segs); i++ {
				if matchSegments(pat[1:], segs[i:]) {
					return true
				}
			}
			return false
		}
		if len(segs) == 0 {
			return false
		}
		matched, err := path.Match(pat[0], segs[0])
		if err != nil || !matched {
			return false
		}
		pat, segs = pat[1:], segs[1:]
	}
	return len(segs) == 0
}
