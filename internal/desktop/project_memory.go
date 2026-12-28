package desktop

import (
	"crypto/rand"
	"fmt"
	"slices"
	"strings"

	"ccdp/internal/config"
	"ccdp/internal/projectmemory"
	"ccdp/internal/protocol"

	"github.com/egoist/mygo/ui"
)

type projectMemoryState struct {
	scopeIndex int // 0 = project, 1 = user
	dir        string
	entries    []projectmemory.Entry
	usage      map[string]projectmemory.UsageStat

	selectedID   string
	editTitle    string
	editKind     string
	editBody     string
	originalBody string

	creating bool
	newTitle string
	newKind  string
	newBody  string

	consolidating bool
	notice        string
	problem       string
}

func (a *app) resolveMemoryDir() string {
	if a.configPath != "" {
		if cfg, err := config.LoadFrom(a.configPath); err == nil && cfg.ProjectMemoryDir != "" {
			return cfg.ProjectMemoryDir
		}
	}
	if a.host != nil {
		if cfg := a.host.settings.Load(); cfg != nil && cfg.ProjectMemoryDir != "" {
			return cfg.ProjectMemoryDir
		}
	}
	return config.Default().ProjectMemoryDir
}

func (a *app) openMemoryStore(workspacePath string, scopeIndex int) (*projectmemory.Store, error) {
	base := a.resolveMemoryDir()
	if scopeIndex == 1 {
		return projectmemory.OpenUser(base, false)
	}
	return projectmemory.Open(base, workspacePath, false)
}

func (a *app) loadProjectMemoryState(workspacePath string, scopeIndex int) *projectMemoryState {
	state := &projectMemoryState{
		scopeIndex: scopeIndex,
		usage:      map[string]projectmemory.UsageStat{},
		newKind:    defaultMemoryKind(scopeIndex),
	}
	a.reloadProjectMemory(state, workspacePath)
	return state
}

func defaultMemoryKind(scopeIndex int) string {
	if scopeIndex == 1 {
		return "user"
	}
	return "feedback"
}

func (a *app) reloadProjectMemory(m *projectMemoryState, workspacePath string) {
	store, err := a.openMemoryStore(workspacePath, m.scopeIndex)
	if err != nil {
		m.entries, m.dir, m.problem = nil, "", err.Error()
		return
	}
	entries, err := store.List()
	if err != nil {
		m.entries, m.dir, m.problem = nil, store.Directory(), err.Error()
		return
	}
	m.dir = store.Directory()
	m.entries = entries
	m.usage = store.Usage()
	m.problem = ""

	if m.selectedID != "" {
		for _, e := range entries {
			if e.ID == m.selectedID {
				m.selectEntry(e)
				return
			}
		}
	}
	if len(entries) > 0 {
		m.selectEntry(entries[0])
	} else {
		m.selectedID, m.editTitle, m.editKind, m.editBody, m.originalBody = "", "", defaultMemoryKind(m.scopeIndex), "", ""
	}
}

func (m *projectMemoryState) selectEntry(e projectmemory.Entry) {
	m.selectedID = e.ID
	m.editTitle = e.Title
	m.editKind = e.Kind
	m.editBody = e.Body
	m.originalBody = e.Body
	m.creating = false
}

func (m *projectMemoryState) dirty() bool {
	if m == nil {
		return false
	}
	if m.creating {
		return strings.TrimSpace(m.newBody) != "" || strings.TrimSpace(m.newTitle) != ""
	}
	return m.selectedID != "" && m.editBody != m.originalBody
}

func (a *app) projectConversation(p *projectPage) *conversation {
	var recent *conversation
	for id, conv := range a.conversations {
		if conv.client == nil || !conv.connected || conv.rootID != id || !p.matchesWorkspace(conv.view.Settings.Workspace) {
			continue
		}
		if id == a.current {
			return conv
		}
		if recent == nil || conv.updatedAt.After(recent.updatedAt) {
			recent = conv
		}
	}
	return recent
}

func (a *app) submitProjectConsolidate(p *projectPage, dryRun bool) {
	m := p.memory
	if m == nil || m.consolidating {
		return
	}
	conv := a.projectConversation(p)
	if conv == nil {
		m.problem = "语义整理需要连接到当前项目的活跃会话才能调用模型；请先打开该项目的一个会话。"
		return
	}
	m.consolidating = true
	m.notice, m.problem = "已提交语义整理任务…", ""
	cmd := protocol.Command{
		ID:            protocol.CommandID("desktop-mem-" + rand.Text()),
		SessionID:     conv.view.SessionID,
		ExpectedRunID: conv.view.RunID,
		Type:          protocol.CommandProjectMemory,
		ProjectMemory: &protocol.ProjectMemoryCommand{Action: "consolidate", DryRun: dryRun},
	}
	go func() {
		receipt, err := conv.client.Submit(a.ctx, cmd)
		a.dispatch(func() {
			if a.projectPage != p || p.memory != m {
				return
			}
			m.consolidating = false
			if err != nil {
				m.problem, m.notice = err.Error(), ""
				return
			}
			if receipt.Rejected() && receipt.Error != nil {
				m.problem, m.notice = receipt.Error.Message, ""
				return
			}
			if dryRun {
				m.notice = "已提交整理预览请求（--dry-run），结果将显示在对应会话日志中。"
			} else {
				m.notice = "已提交语义整理请求，完成后点击「刷新」查看最新记忆。"
			}
		})
	}()
}

func (a *app) projectMemoryView(c *ui.Context, p *projectPage, card ui.Color) {
	if p.memory == nil {
		p.memory = a.loadProjectMemoryState(p.path, 0)
	}
	m, t := p.memory, c.Theme()
	ui.Text(c, "记忆").FontSize(28).FontWeight(650)

	settingsCard(c, card, "记忆范围与维护", func() {
		ui.Row(c).AlignItems(ui.Center).Gap(10).Wrap().Children(func() {
			ui.Segmented(c, &m.scopeIndex, "项目记忆", "用户记忆").Label("记忆范围").OnChange(func() {
				m.selectedID, m.creating = "", false
				m.newKind = defaultMemoryKind(m.scopeIndex)
				m.notice, m.problem = "", ""
				a.reloadProjectMemory(m, p.path)
			})
			ui.Button(c, "新建记忆").OnClick(func() {
				m.creating = true
				m.newKind = defaultMemoryKind(m.scopeIndex)
				m.newTitle, m.newBody = "", ""
				m.notice, m.problem = "", ""
			})
			ui.Button(c, "刷新记忆").OnClick(func() {
				a.reloadProjectMemory(m, p.path)
				if m.problem == "" {
					m.notice = "已刷新"
				}
			})
			if m.scopeIndex == 0 {
				ui.Button(c, "预览整理").Disabled(m.consolidating).OnClick(func() { a.submitProjectConsolidate(p, true) })
				ui.Button(c, "语义整理").Disabled(m.consolidating).OnClick(func() { a.submitProjectConsolidate(p, false) })
			}
		})
		if m.dir != "" {
			ui.Text(c, fmt.Sprintf("%d / %d 条 · %s", len(m.entries), projectmemory.MaxEntries, m.dir)).
				FontSize(12).TextColor(t.TextMuted).Selectable()
		}
		if m.problem != "" {
			ui.Text(c, m.problem).FontSize(12).TextColor(t.Danger).Selectable()
		} else if m.notice != "" {
			ui.Text(c, m.notice).FontSize(12).TextColor(t.TextMuted)
		}
	})

	if m.creating {
		settingsCard(c, card, "新建记忆", func() {
			kinds := []string{"feedback", "project", "reference", "user"}
			if !slices.Contains(kinds, m.newKind) {
				m.newKind = defaultMemoryKind(m.scopeIndex)
			}
			ui.Row(c).Gap(12).AlignItems(ui.Stretch).Children(func() {
				textField(c, "标题（可选）", "简短概括主题", &m.newTitle)
				field(c, "类别", func() {
					ui.Select(c, &m.newKind, kinds).Label("记忆类别").Height(34)
				})
			})
			ui.TextArea(c.Key("memory-new-body"), &m.newBody).Label("新记忆内容输入框").Lines(5, 10).FontSize(13).
				Placeholder("记录长期偏好、纠错、项目决策或外部参考（禁止写入密钥或凭据）…")
			ui.Row(c).Gap(8).Children(func() {
				ui.PrimaryButton(c, "保存新记忆").Disabled(strings.TrimSpace(m.newBody) == "").OnClick(func() {
					store, err := a.openMemoryStore(p.path, m.scopeIndex)
					if err != nil {
						m.problem = err.Error()
						return
					}
					saved, err := store.Update(a.ctx, projectmemory.Entry{
						Title: m.newTitle, Kind: m.newKind, Body: m.newBody, SourceCommand: "desktop",
					}, "")
					if err != nil {
						m.problem = err.Error()
						return
					}
					m.selectedID, m.creating = saved.ID, false
					m.newTitle, m.newBody = "", ""
					a.reloadProjectMemory(m, p.path)
					m.notice = "已保存记忆 " + saved.ID
				})
				ui.Button(c, "取消新建").OnClick(func() { m.creating = false })
			})
		})
	}

	settingsCard(c, card, "已保存记忆", func() {
		if len(m.entries) == 0 {
			ui.Text(c, "暂无已保存记忆。可在「设置 → 通用」开启长期记忆，或点击「新建记忆」手动添加。").
				FontSize(13).TextColor(t.TextMuted)
			return
		}
		ui.Column(c).Gap(6).Children(func() {
			for _, e := range m.entries {
				entry := e
				selected := entry.ID == m.selectedID && !m.creating
				meta := fmt.Sprintf("%s · %s", entry.Kind, entry.UpdatedAt.UTC().Format("2006-01-02"))
				if stat := m.usage[entry.ID]; stat.ReadCount > 0 {
					meta += fmt.Sprintf(" · 读取 %d 次", stat.ReadCount)
				}
				row := ui.ButtonBase(c.Key("mem-"+entry.ID)).Label("选择记忆 "+entry.ID).Padding(10, 12).Radius(8).
					Justify(ui.Start).TextColor(t.Text)
				if selected {
					row.Background(t.Border)
				} else if row.Hovered() {
					row.Background(t.SurfaceHover)
				}
				row.Children(func() {
					ui.Column(c).Grow(1).MinWidth(0).Gap(3).Children(func() {
						ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
							ui.Text(c, entry.Title).FontSize(13).FontWeight(600).SingleLine()
							ui.Text(c, meta).FontSize(11).TextColor(t.TextMuted).SingleLine()
						})
						ui.Text(c, entry.Summary).FontSize(12).TextColor(t.TextMuted).SingleLine()
					})
				}).OnClick(func() {
					m.selectEntry(entry)
					m.notice, m.problem = "", ""
				})
			}
		})
	})

	if m.selectedID != "" && !m.creating {
		settingsCard(c, card, "编辑记忆 · "+m.selectedID, func() {
			kinds := []string{"feedback", "project", "reference", "user"}
			if !slices.Contains(kinds, m.editKind) {
				m.editKind = defaultMemoryKind(m.scopeIndex)
			}
			ui.Row(c).Gap(12).AlignItems(ui.Stretch).Children(func() {
				textField(c, "标题", "自动从正文提取", &m.editTitle)
				field(c, "类别", func() {
					ui.Select(c, &m.editKind, kinds).Label("编辑记忆类别").Height(34)
				})
			})
			ui.TextArea(c.Key("memory-edit-"+m.selectedID), &m.editBody).Label("记忆正文输入框").Lines(6, 12).FontSize(13)
			ui.Row(c).Gap(8).Children(func() {
				ui.PrimaryButton(c, "保存记忆").Disabled(strings.TrimSpace(m.editBody) == "").OnClick(func() {
					store, err := a.openMemoryStore(p.path, m.scopeIndex)
					if err != nil {
						m.problem = err.Error()
						return
					}
					saved, err := store.Update(a.ctx, projectmemory.Entry{
						ID: m.selectedID, Title: m.editTitle, Kind: m.editKind, Body: m.editBody, SourceCommand: "desktop",
					}, m.originalBody)
					if err != nil {
						m.problem = err.Error()
						return
					}
					m.selectedID = saved.ID
					a.reloadProjectMemory(m, p.path)
					m.notice = "已更新记忆 " + saved.ID
				})
				ui.Button(c, "忘记记忆").OnClick(func() {
					store, err := a.openMemoryStore(p.path, m.scopeIndex)
					if err != nil {
						m.problem = err.Error()
						return
					}
					id := m.selectedID
					if err := store.Delete(a.ctx, id); err != nil {
						m.problem = err.Error()
						return
					}
					m.selectedID = ""
					a.reloadProjectMemory(m, p.path)
					m.notice = "已忘记记忆 " + id
				})
			})
		})
	}
}
