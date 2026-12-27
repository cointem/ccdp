// Package commands contains the command metadata shared by interactive and
// headless clients.  It intentionally has no dependency on Bubble Tea or on
// the runtime: command metadata is data, while execution belongs to a client
// and ultimately goes through protocol.SessionClient.
package commands

import (
	"sort"
	"strings"
)

// Feedback describes how a command's result is presented by a client.
type Feedback string

const (
	FeedbackReport    Feedback = "report"
	FeedbackSelector  Feedback = "selector"
	FeedbackNotice    Feedback = "notice"
	FeedbackOperation Feedback = "operation"
)

// BusyRule describes admission while a session has an active operation.  The
// runtime remains authoritative; this value is only used by clients to give
// an early, consistent explanation and to select an appropriate presentation.
type BusyRule string

const (
	BusyAllow  BusyRule = "allow"
	BusyReject BusyRule = "reject"
	BusyQueue  BusyRule = "queue"
)

// Subcommand describes one structured subcommand for level-2 completion and
// argument hints.
type Subcommand struct {
	Name      string
	ArgHint   string
	Help      string
	NeedsArgs bool
}

// Entry is the complete metadata for one slash command. Name is the stable
// canonical command name; aliases are alternate spellings accepted by the
// parser and completion UI.
type Entry struct {
	Name                 string
	Aliases              []string
	Help                 string
	ArgHint              string
	NeedsArgs            bool
	Subcommands          []Subcommand
	Feedback             Feedback
	Busy                 BusyRule
	Transcript           bool
	TransientSubcommands []string
	Mutation             bool
}

// Catalog is an immutable command directory after construction. Methods
// return copies, so clients cannot mutate the shared command metadata.
type Catalog struct {
	entries []Entry
	byName  map[string]Entry
	byID    map[string]string
}

func cloneEntry(e Entry) Entry {
	e.Aliases = append([]string(nil), e.Aliases...)
	e.TransientSubcommands = append([]string(nil), e.TransientSubcommands...)
	e.Subcommands = append([]Subcommand(nil), e.Subcommands...)
	return e
}

// New builds a catalog from entries. Names are normalized to lower case and
// duplicate aliases are rejected by retaining the first declaration. The
// returned catalog owns copies of all caller-provided slices.
func New(entries []Entry) Catalog {
	c := Catalog{byName: make(map[string]Entry), byID: make(map[string]string)}
	for _, src := range entries {
		name := strings.ToLower(strings.TrimSpace(src.Name))
		if name == "" {
			continue
		}
		e := cloneEntry(src)
		e.Name = name
		e.Aliases = normalizeNames(src.Aliases)
		e.TransientSubcommands = normalizeNames(src.TransientSubcommands)
		if e.Feedback == "" {
			e.Feedback = FeedbackReport
		}
		if e.Busy == "" {
			e.Busy = BusyAllow
		}
		if _, exists := c.byName[name]; exists {
			continue
		}
		c.entries = append(c.entries, e)
		c.byName[name] = e
		c.byID[name] = name
		for _, alias := range e.Aliases {
			if _, exists := c.byName[alias]; exists {
				continue
			}
			c.byName[alias] = e
			c.byID[alias] = name
		}
	}
	return c
}

func normalizeNames(names []string) []string {
	seen := make(map[string]struct{}, len(names))
	out := make([]string, 0, len(names))
	for _, raw := range names {
		name := strings.ToLower(strings.TrimSpace(raw))
		name = strings.Trim(name, "/")
		if name == "" {
			continue
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// OrderedEntries returns canonical entries in their curated declaration order.
func (c Catalog) OrderedEntries() []Entry {
	out := make([]Entry, len(c.entries))
	for i, e := range c.entries {
		out[i] = cloneEntry(e)
	}
	return out
}

// Entries returns canonical entries in stable alphabetical order. Aliases
// remain attached to their canonical entry.
func (c Catalog) Entries() []Entry {
	out := c.OrderedEntries()
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// ShouldTranscript centralizes the feedback lifetime for a command and its
// first subcommand. Clients should not maintain a second switch that guesses
// whether a command's output is durable or transient.
func (c Catalog) ShouldTranscript(name string, args []string) bool {
	e, ok := c.Lookup(name)
	if !ok {
		return true
	}
	if !e.Transcript {
		return false
	}
	if len(args) > 0 {
		for _, transient := range e.TransientSubcommands {
			if strings.EqualFold(args[0], transient) {
				return false
			}
		}
	}
	return true
}

// Lookup resolves a canonical name or alias. A leading slash is accepted for
// callers that pass the raw token from a composer.
func (c Catalog) Lookup(name string) (Entry, bool) {
	name = strings.ToLower(strings.TrimSpace(name))
	name = strings.TrimPrefix(name, "/")
	e, ok := c.byName[name]
	if !ok {
		return Entry{}, false
	}
	return cloneEntry(e), true
}

// Canonical returns the stable name for a canonical name or alias.
func (c Catalog) Canonical(name string) (string, bool) {
	name = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(name), "/"))
	canonical, ok := c.byID[name]
	return canonical, ok
}

// Names returns every accepted spelling (canonical names and aliases) in
// stable order. It is the source for completion; custom commands are added by
// the caller because their scope and trust are session/workspace specific.
func (c Catalog) Names() []string {
	names := make([]string, 0, len(c.byName))
	for name := range c.byName {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// Suggestions returns all accepted spellings with the supplied prefix. The
// prefix may include a leading slash but must not include arguments.
func (c Catalog) Suggestions(prefix string) []string {
	prefix = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(prefix), "/"))
	var out []string
	for _, name := range c.Names() {
		if strings.HasPrefix(name, prefix) {
			out = append(out, name)
		}
	}
	return out
}

// Match returns canonical entries matching query, ranked from exact/prefix
// down to substring, fuzzy subsequence, and description keyword matches.
// An empty query returns all canonical entries in curated frequency order.
func (c Catalog) Match(query string) []Entry {
	query = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(query), "/"))
	if query == "" {
		return c.OrderedEntries()
	}
	type scored struct {
		entry Entry
		tier  int
		order int
	}
	var results []scored
	for i, e := range c.entries {
		tier := matchEntryTier(e, query)
		if tier >= 0 {
			results = append(results, scored{entry: cloneEntry(e), tier: tier, order: i})
		}
	}
	sort.Slice(results, func(i, j int) bool {
		if results[i].tier != results[j].tier {
			return results[i].tier < results[j].tier
		}
		return results[i].order < results[j].order
	})
	out := make([]Entry, len(results))
	for i, r := range results {
		out[i] = r.entry
	}
	return out
}

// MatchSubcommands returns subcommands of cmdName matching query, ranked from
// exact/prefix to substring, fuzzy, and description matches.
func (c Catalog) MatchSubcommands(cmdName, query string) []Subcommand {
	e, ok := c.Lookup(cmdName)
	if !ok || len(e.Subcommands) == 0 {
		return nil
	}
	query = strings.ToLower(strings.TrimSpace(query))
	if query == "" {
		return e.Subcommands
	}
	type scored struct {
		sub   Subcommand
		tier  int
		order int
	}
	var results []scored
	for i, s := range e.Subcommands {
		name := strings.ToLower(s.Name)
		tier := -1
		switch {
		case name == query:
			tier = 0
		case strings.HasPrefix(name, query):
			tier = 1
		case strings.Contains(name, query):
			tier = 2
		case fuzzyMatch(name, query):
			tier = 3
		case strings.Contains(strings.ToLower(s.Help), query):
			tier = 4
		}
		if tier >= 0 {
			results = append(results, scored{sub: s, tier: tier, order: i})
		}
	}
	sort.Slice(results, func(i, j int) bool {
		if results[i].tier != results[j].tier {
			return results[i].tier < results[j].tier
		}
		return results[i].order < results[j].order
	})
	out := make([]Subcommand, len(results))
	for i, r := range results {
		out[i] = r.sub
	}
	return out
}

func matchEntryTier(e Entry, query string) int {
	if e.Name == query {
		return 0
	}
	for _, a := range e.Aliases {
		if a == query {
			return 0
		}
	}
	if strings.HasPrefix(e.Name, query) {
		return 1
	}
	for _, a := range e.Aliases {
		if strings.HasPrefix(a, query) {
			return 2
		}
	}
	if strings.Contains(e.Name, query) {
		return 3
	}
	if fuzzyMatch(e.Name, query) {
		return 4
	}
	if strings.Contains(strings.ToLower(e.Help), query) {
		return 5
	}
	for _, sub := range e.Subcommands {
		if strings.Contains(strings.ToLower(sub.Name), query) {
			return 5
		}
	}
	return -1
}

// fuzzyMatch reports whether all runes of query appear in target in order.
func fuzzyMatch(target, query string) bool {
	if query == "" {
		return true
	}
	qr := []rune(query)
	qi := 0
	for _, r := range target {
		if r == qr[qi] {
			qi++
			if qi == len(qr) {
				return true
			}
		}
	}
	return false
}

// Help renders the command directory. This text is generated from the same
// entries used for completion, so help and suggestions cannot drift.
func (c Catalog) Help() string {
	entries := c.Entries()
	maxName := len("command")
	for _, e := range entries {
		label := "/" + e.Name
		if len(e.Aliases) > 0 {
			label += " (" + strings.Join(prefixed(e.Aliases), ", ") + ")"
		}
		if len(label) > maxName {
			maxName = len(label)
		}
	}
	var b strings.Builder
	b.WriteString("ccdp commands\n")
	b.WriteString(strings.Repeat("─", maxName+35))
	b.WriteByte('\n')
	for _, e := range entries {
		label := "/" + e.Name
		if len(e.Aliases) > 0 {
			label += " (" + strings.Join(prefixed(e.Aliases), ", ") + ")"
		}
		b.WriteString(label)
		b.WriteString(strings.Repeat(" ", maxName-len(label)+2))
		b.WriteString(e.Help)
		b.WriteByte('\n')
	}
	b.WriteString("\nCustom commands: markdown files in ~/.ccdp/commands/<name>.md or .ccdp/commands/<name>.md become /name; $ARGUMENTS is replaced by the args.\n")
	b.WriteString("Keys\n  Enter        send/steer                    ⌥Enter       newline (⌃J also works)\n  Tab          queue message while running; complete when a menu is open\n  ↑/↓          edit multiline input or browse input history\n  Home/End     move within input\n  ⌃C           interrupt agent; press twice when idle to quit\n  ⌘C           native terminal copy\n  trackpad     native history; PgUp/PgDn or ⌃U/⌃D scroll the view\n  ⌃O           read transcript (review details in approval)\n  ⌃A           browse agents\n  Question     Enter answer · Esc cancel\n  Approval     ↑/↓ choose · Enter confirm · Esc later · /pending reopen\n  esc          dismiss or return; interrupt when running\n  /transcript  read full messages and tool output\n  Reader       / search · n next · o raw · c copy · esc return\n")
	return b.String()
}

func prefixed(names []string) []string {
	out := make([]string, len(names))
	for i, name := range names {
		out[i] = "/" + name
	}
	return out
}

// Default is the command directory for the current CLI, ordered by common
// interactive usage frequency so the slash-command palette surfaces high-value
// commands first.
func Default() Catalog {
	return New([]Entry{
		{Name: "model", Help: "切换当前模型", Feedback: FeedbackSelector, Busy: BusyAllow, Mutation: true},
		{Name: "effort", Help: "调整推理强度 (Reasoning Effort)", Feedback: FeedbackSelector, Busy: BusyAllow, Mutation: true},
		{Name: "mode", Help: "切换审批模式 (auto / manual)", Feedback: FeedbackSelector, Busy: BusyAllow, Mutation: true},
		{Name: "context", Help: "查看上下文窗口占用与累计 Token", Feedback: FeedbackReport, Busy: BusyAllow, Transcript: true},
		{Name: "compact", Help: "立即压缩当前对话上下文", Feedback: FeedbackOperation, Busy: BusyReject, Mutation: true},
		{
			Name: "review", Help: "审查代码改动", Feedback: FeedbackReport, Busy: BusyAllow, Transcript: true,
			Subcommands: []Subcommand{
				{Name: "uncommitted", Help: "审查当前未提交改动"},
				{Name: "staged", Help: "审查暂存区 (staged) 改动"},
				{Name: "branch", ArgHint: "<base>", Help: "审查相对指定分支的改动", NeedsArgs: true},
				{Name: "commit", ArgHint: "<oid>", Help: "审查指定提交的改动", NeedsArgs: true},
				{Name: "list", Help: "列出当前会话的审查记录"},
				{Name: "report", ArgHint: "<id>", Help: "查看指定审查报告", NeedsArgs: true},
				{Name: "save", ArgHint: "<id>", Help: "重试保存指定审查报告", NeedsArgs: true},
			},
		},
		{
			Name: "rewind", Help: "管理检查点或回退对话历史", ArgHint: "[list|create|prepare|apply|recover|<n>]", Feedback: FeedbackOperation, Busy: BusyReject, Mutation: true,
			Subcommands: []Subcommand{
				{Name: "list", Help: "列出当前会话的恢复点"},
				{Name: "create", ArgHint: "[说明]", Help: "手动创建完整工作区检查点"},
				{Name: "prepare", ArgHint: "<id> [--mode code|conversation|both]", Help: "预览恢复计划", NeedsArgs: true},
				{Name: "apply", ArgHint: "<plan-id>", Help: "执行已生成的恢复计划", NeedsArgs: true},
				{Name: "recover", ArgHint: "<plan-id>", Help: "继续未完成的恢复计划", NeedsArgs: true},
			},
		},
		{Name: "diff", Help: "查看工作区 git diff", ArgHint: "[path...]", Feedback: FeedbackReport, Busy: BusyAllow, Transcript: true},
		{Name: "agents", Help: "浏览子 Agent 状态、进度与待审批项", Feedback: FeedbackSelector, Busy: BusyAllow},
		{
			Name: "agent", Help: "查看或控制子 Agent", ArgHint: "<id|root|parent|stop-tree>", Busy: BusyAllow,
			Subcommands: []Subcommand{
				{Name: "root", Help: "返回主 Agent 会话"},
				{Name: "parent", Help: "返回上级 Agent 会话"},
				{Name: "stop-tree", Help: "停止主任务与全部子任务"},
			},
		},
		{Name: "pending", Help: "打开待处理的审批或提问", Feedback: FeedbackSelector, Busy: BusyAllow},
		{
			Name: "goal", Help: "设置或管理持续推进目标", ArgHint: "[目标|pause|resume|edit|budget|clear]", Feedback: FeedbackReport, Transcript: true, TransientSubcommands: []string{"pause", "resume", "clear", "budget"}, Busy: BusyAllow, Mutation: true,
			Subcommands: []Subcommand{
				{Name: "pause", Help: "暂停当前持续目标与子任务"},
				{Name: "resume", Help: "恢复已暂停的持续目标"},
				{Name: "edit", ArgHint: "<新目标>", Help: "修改目标内容并保留已用预算", NeedsArgs: true},
				{Name: "budget", ArgHint: "<tokens|off>", Help: "调整或取消目标 Token 预算", NeedsArgs: true},
				{Name: "clear", Help: "停止并清除当前持续目标"},
			},
		},
		{Name: "tasks", Help: "显示或隐藏当前任务清单", Feedback: FeedbackSelector, Busy: BusyAllow},
		{Name: "transcript", Help: "打开完整转录阅读器（支持搜索与复制）", Feedback: FeedbackSelector, Busy: BusyAllow},
		{Name: "resume", Help: "恢复历史会话", ArgHint: "[session-id]", Feedback: FeedbackSelector, Busy: BusyReject, Mutation: true},
		{Name: "fork", Help: "从指定消息分支出新会话", ArgHint: "[n]", Feedback: FeedbackOperation, Busy: BusyReject, Mutation: true},
		{Name: "clear", Help: "清空当前对话历史", Feedback: FeedbackOperation, Busy: BusyReject, Mutation: true},
		{
			Name: "memory", Help: "管理长期自动记忆", Feedback: FeedbackReport, Busy: BusyAllow, Transcript: true,
			TransientSubcommands: []string{"on", "readonly", "off", "save", "edit", "delete", "tidy", "history", "extract"}, Mutation: true,
			Subcommands: []Subcommand{
				{Name: "on", Help: "开启自动读写记忆"},
				{Name: "readonly", Help: "设为只读记忆模式"},
				{Name: "off", Help: "关闭自动记忆"},
				{Name: "read", ArgHint: "<id>", Help: "查看指定记忆正文", NeedsArgs: true},
				{Name: "search", ArgHint: "<关键词>", Help: "搜索项目记忆", NeedsArgs: true},
				{Name: "save", ArgHint: "[--user] <内容>", Help: "手动保存一条记忆", NeedsArgs: true},
				{Name: "edit", ArgHint: "<id> <原文> | <新文>", Help: "编辑指定记忆片段", NeedsArgs: true},
				{Name: "delete", ArgHint: "<id>", Help: "删除指定记忆", NeedsArgs: true},
				{Name: "tidy", Help: "合并重复的项目记忆并刷新索引"},
				{Name: "history", ArgHint: "<on|off>", Help: "开关后台历史自动提取", NeedsArgs: true},
				{Name: "extract", ArgHint: "[session-id]", Help: "手动触发一批历史记忆提取"},
			},
		},
		{
			Name: "sandbox", Help: "查看或调整 Seatbelt 沙箱目录策略", Feedback: FeedbackReport, Busy: BusyAllow, Transcript: true, Mutation: true,
			Subcommands: []Subcommand{
				{Name: "add", ArgHint: "<dir>", Help: "增加可读写目录授权", NeedsArgs: true},
				{Name: "add --read-only", ArgHint: "<dir>", Help: "增加只读目录授权", NeedsArgs: true},
				{Name: "deny", ArgHint: "<dir>", Help: "屏蔽指定目录访问", NeedsArgs: true},
				{Name: "revoke all", Help: "撤销当前会话全部临时授权"},
			},
		},
		{
			Name: "permissions", Help: "查看或管理权限规则 (allow / deny)", Feedback: FeedbackReport, Busy: BusyAllow, Transcript: true,
			TransientSubcommands: []string{"allow", "deny", "remove"}, Mutation: true,
			Subcommands: []Subcommand{
				{Name: "allow", ArgHint: "<规则>", Help: "添加始终允许规则（如 Bash:go test *）", NeedsArgs: true},
				{Name: "deny", ArgHint: "<规则>", Help: "添加始终拒绝规则", NeedsArgs: true},
				{Name: "remove", ArgHint: "<allow|deny> <规则>", Help: "移除已有权限规则", NeedsArgs: true},
			},
		},
		{Name: "mcp", Help: "查看已连接的 MCP 服务与工具", Feedback: FeedbackReport, Busy: BusyAllow, Transcript: true},
		{Name: "hooks", Help: "浏览已配置的生命周期 Hooks", Feedback: FeedbackSelector, Busy: BusyAllow},
		{Name: "skills", Help: "列出可用 Skills", Feedback: FeedbackReport, Busy: BusyAllow, Transcript: true},
		{Name: "config", Help: "查看当前生效的运行时配置", Feedback: FeedbackReport, Busy: BusyAllow, Transcript: true},
		{Name: "doctor", Help: "运行环境与沙箱自检", Feedback: FeedbackReport, Busy: BusyAllow, Transcript: true},
		{Name: "reload", Help: "重新加载项目 .ccdp/settings.json", Feedback: FeedbackOperation, Busy: BusyReject, Mutation: true},
		{
			Name: "trust", Help: "信任或撤销信任当前项目配置", Feedback: FeedbackOperation, Busy: BusyReject, Mutation: true,
			Subcommands: []Subcommand{
				{Name: "revoke", Help: "撤销当前项目的配置信任"},
			},
		},
		{Name: "verbosity", Help: "调整回答详细程度 (Verbosity)", Feedback: FeedbackSelector, Busy: BusyAllow, Mutation: true},
		{Name: "export", Help: "将当前对话导出为 Markdown", ArgHint: "[path]", Feedback: FeedbackOperation, Busy: BusyAllow, Mutation: true},
		{Name: "init", Help: "在工作区创建 AGENTS.md 项目指令文件", Feedback: FeedbackOperation, Busy: BusyReject, Mutation: true},
		{Name: "help", Aliases: []string{"?"}, Help: "显示命令与快捷键帮助", Feedback: FeedbackReport, Busy: BusyAllow, Transcript: true},
		{Name: "quit", Aliases: []string{"exit"}, Help: "退出 ccdp", Feedback: FeedbackNotice, Busy: BusyAllow},
	})
}
