package desktop

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"ccdp/internal/fsops"
	"ccdp/internal/workspace"

	"github.com/egoist/mygo/ui"
)

var validRuleFileName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}\.md$`)

type projectRuleDoc struct {
	name, text, original string
	version              *fsops.Version
	readError            error
	isNew                bool
}

type projectRulesState struct {
	docs        []projectRuleDoc
	selected    int
	creating    bool
	newName     string
	loadError   string
	notice      string
	problem     string
}

func loadProjectRules(workspacePath string) *projectRulesState {
	state := &projectRulesState{selected: -1}
	rulesDir := filepath.Join(workspacePath, workspace.RulesDir)
	info, err := os.Lstat(rulesDir)
	if errors.Is(err, os.ErrNotExist) {
		return state
	}
	if err != nil {
		state.loadError = err.Error()
		return state
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		state.loadError = ".ccdp/rules 必须是普通目录，不能是符号链接"
		return state
	}
	entries, err := os.ReadDir(rulesDir)
	if err != nil {
		state.loadError = err.Error()
		return state
	}
	var names []string
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".") || e.IsDir() || !strings.HasSuffix(strings.ToLower(name), ".md") {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		rel := filepath.Join(workspace.RulesDir, name)
		doc := readProjectRule(workspacePath, rel)
		state.docs = append(state.docs, doc)
	}
	if len(state.docs) > 0 {
		state.selected = 0
	}
	return state
}

func readProjectRule(workspacePath, relPath string) projectRuleDoc {
	doc := projectRuleDoc{name: filepath.ToSlash(relPath)}
	root, err := os.OpenRoot(workspacePath)
	if err != nil {
		doc.readError = err
		return doc
	}
	defer root.Close()
	data, version, err := fsops.ReadAt(root, relPath, workspace.DefaultMaxInstructionFileBytes)
	switch {
	case errors.Is(err, os.ErrNotExist):
		doc.isNew = true
	case err != nil:
		doc.readError = err
	case !utf8.Valid(data):
		doc.readError = errors.New("文件不是有效的 UTF-8 文本")
	default:
		doc.text, doc.original, doc.version = string(data), string(data), &version
	}
	return doc
}

func (d *projectRuleDoc) save(ctx context.Context, workspacePath string) error {
	if d.readError != nil {
		return d.readError
	}
	if !d.isNew && d.original == d.text {
		return nil
	}
	if len(d.text) > workspace.DefaultMaxInstructionFileBytes {
		return fmt.Errorf("规则文件超过 %d KiB 上限", workspace.DefaultMaxInstructionFileBytes/1024)
	}
	rel := filepath.FromSlash(d.name)
	rulesDir := filepath.Join(workspacePath, workspace.RulesDir)
	if err := os.MkdirAll(rulesDir, 0o700); err != nil {
		return err
	}
	root, err := os.OpenRoot(workspacePath)
	if err != nil {
		return err
	}
	defer root.Close()
	lock, err := fsops.LockPath(filepath.Join(workspacePath, rel))
	if err != nil {
		return err
	}
	defer lock.Close()
	info, err := root.Lstat(rel)
	switch {
	case errors.Is(err, os.ErrNotExist) && d.version == nil:
	case errors.Is(err, os.ErrNotExist):
		return errors.New("规则文件已被删除，请重新读取")
	case err != nil:
		return err
	case d.version == nil || fsops.FromInfo(info) != *d.version:
		return errors.New("规则文件已在其他位置修改，请重新读取")
	case info.Mode().Perm()&0222 == 0:
		return errors.New("规则文件为只读")
	}
	version, err := fsops.PublishAt(ctx, root, rel, []byte(d.text), 0o644, d.version)
	if err == nil {
		d.version, d.original, d.isNew = &version, d.text, false
	}
	return err
}

func (d *projectRuleDoc) remove(workspacePath string) error {
	if d.isNew {
		return nil
	}
	rel := filepath.FromSlash(d.name)
	root, err := os.OpenRoot(workspacePath)
	if err != nil {
		return err
	}
	defer root.Close()
	lock, err := fsops.LockPath(filepath.Join(workspacePath, rel))
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := root.Remove(rel); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (s *projectRulesState) dirty() bool {
	if s == nil {
		return false
	}
	for _, doc := range s.docs {
		if doc.text != doc.original || doc.isNew {
			return true
		}
	}
	return false
}

func normalizeNewRuleFileName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return "", errors.New("请输入规则文件名，例如 api.md")
	}
	if !strings.HasSuffix(strings.ToLower(name), ".md") {
		name += ".md"
	}
	if !validRuleFileName.MatchString(name) {
		return "", errors.New("文件名仅支持字母、数字、点、横线和下划线")
	}
	return name, nil
}

func ruleScopeSummary(text string) string {
	normalized := strings.ReplaceAll(text, "\r\n", "\n")
	if !strings.HasPrefix(normalized, "---\n") {
		return "始终生效"
	}
	meta, _, found := strings.Cut(normalized[4:], "\n---")
	if !found || !strings.Contains(meta, "paths") {
		return "始终生效"
	}
	return "按 paths 路径懒加载"
}

func (a *app) projectRulesCard(c *ui.Context, p *projectPage, card ui.Color) {
	if p.rules == nil {
		p.rules = loadProjectRules(p.path)
	}
	r, t := p.rules, c.Theme()
	settingsCard(c, card, "条件规则（.ccdp/rules/*.md）", func() {
		ui.Text(c, "在文件顶部声明 paths: frontmatter 后，仅当会话触及匹配路径时才按需加载；不写 paths 则与 AGENTS.md 一同生效。").
			FontSize(12).TextColor(t.TextMuted)
		if r.loadError != "" {
			ui.Text(c, r.loadError).FontSize(12).TextColor(t.Danger).Selectable()
		}
		ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
			ui.Button(c, "新建规则").OnClick(func() {
				r.creating = !r.creating
				r.notice, r.problem = "", ""
			})
			ui.Button(c, "刷新规则").OnClick(func() {
				p.rules = loadProjectRules(p.path)
				p.rules.notice = "已刷新规则列表"
			})
		})
		if r.creating {
			ui.Row(c).Gap(8).AlignItems(ui.End).Children(func() {
				textField(c, "规则文件名", "例如 api.md", &r.newName)
				ui.PrimaryButton(c, "创建规则").OnClick(func() {
					name, err := normalizeNewRuleFileName(r.newName)
					if err != nil {
						r.problem = err.Error()
						return
					}
					rel := filepath.ToSlash(filepath.Join(workspace.RulesDir, name))
					for i, existing := range r.docs {
						if existing.name == rel {
							r.selected, r.creating, r.newName = i, false, ""
							r.notice, r.problem = "已切换到同名规则", ""
							return
						}
					}
					template := "---\npaths:\n  - \"src/**\"\n---\n\n在这里填写匹配路径时生效的规则。\n"
					r.docs = append(r.docs, projectRuleDoc{name: rel, text: template, isNew: true})
					r.selected, r.creating, r.newName = len(r.docs)-1, false, ""
					r.notice, r.problem = "已创建草稿，请保存生效", ""
				})
			})
		}
		if len(r.docs) == 0 {
			ui.Text(c, "当前项目暂无 .ccdp/rules/*.md 规则文件。").FontSize(12).TextColor(t.TextMuted)
		} else {
			ui.Row(c).Gap(6).Wrap().Children(func() {
				for i, doc := range r.docs {
					label := filepath.Base(doc.name)
					if doc.text != doc.original || doc.isNew {
						label += " *"
					}
					btn := ui.Button(c.Key(doc.name), label).FontSize(12)
					if i == r.selected {
						btn.Background(t.Border)
					}
					idx := i
					btn.OnClick(func() {
						r.selected = idx
						r.notice, r.problem = "", ""
					})
				}
			})
			if r.selected >= 0 && r.selected < len(r.docs) {
				doc := &r.docs[r.selected]
				dirty := doc.readError == nil && (doc.text != doc.original || doc.isNew)
				ui.Row(c).AlignItems(ui.Center).Gap(8).Children(func() {
					ui.Text(c, doc.name).FontSize(12).FontWeight(600).Selectable()
					ui.Text(c, "· "+ruleScopeSummary(doc.text)).FontSize(12).TextColor(t.TextMuted).Grow(1).MinWidth(0)
					ui.PrimaryButton(c, "保存规则").FontSize(12).Disabled(!dirty).OnClick(func() {
						if err := doc.save(a.ctx, p.path); err != nil {
							r.problem = err.Error()
							return
						}
						r.notice, r.problem = "已保存规则 "+filepath.Base(doc.name), ""
					})
					ui.Button(c, "删除规则").FontSize(12).OnClick(func() {
						name := filepath.Base(doc.name)
						if err := doc.remove(p.path); err != nil {
							r.problem = err.Error()
							return
						}
						r.docs = slices.Delete(r.docs, r.selected, r.selected+1)
						if r.selected >= len(r.docs) {
							r.selected = len(r.docs) - 1
						}
						r.notice, r.problem = "已删除规则 "+name, ""
					})
				})
				if doc.readError != nil {
					ui.Text(c, doc.readError.Error()).FontSize(12).TextColor(t.Danger).Selectable()
				} else {
					ui.TextArea(c.Key("rule-"+doc.name), &doc.text).Label("规则内容输入框").Lines(5, 10).FontSize(13).
						Placeholder("---\npaths:\n  - \"internal/api/**/*.go\"\n---\n规则正文…")
				}
			}
		}
		if r.problem != "" {
			ui.Text(c, r.problem).FontSize(12).TextColor(t.Danger).Selectable()
		} else if r.notice != "" {
			ui.Text(c, r.notice).FontSize(12).TextColor(t.TextMuted)
		}
	})
}
