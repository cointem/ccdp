# 使用指南

[返回首页](../README.md)

安装和启动步骤见 [README](../README.md#开始使用)。这里说明会话中的常用操作、模型配置和扩展方式。

[日常使用](#日常使用) · [macOS 桌面端](#macos-桌面端) · [模型配置](#模型配置) · [权限与沙箱](#权限与沙箱) · [记忆](#记忆) · [持续目标](#持续目标) · [脚本运行](#脚本运行) · [桌面操作](#桌面操作) · [扩展](#扩展)

## 日常使用

### 常用命令

| 命令 | 用途 |
| --- | --- |
| `/model`、`/effort`、`/verbosity` | 选择模型、推理强度和回答详细程度 |
| `/mode` | 选择 `auto` 或 `manual` 审批模式 |
| `/context`、`/compact` | 查看上下文占用、立即压缩 |
| `/resume`、`/fork [n]` | 恢复会话、交互式选择分支位置或从指定消息分支 |
| `/rewind` | 回退对话历史、创建或恢复文件检查点 |
| `/review`、`/diff` | 审查改动、查看工作区差异 |
| `/agents`、`/agent <id>`、`/pending` | 查看子任务、定向控制（含 `parent`/`root`/`stop-tree`）、处理审批与提问 |
| `/goal <目标>`、`/tasks` | 持续执行目标、查看工作清单 |
| `/transcript`、`/export [path]` | 阅读完整消息和工具输出、导出 Markdown |
| `/sandbox`、`/permissions`、`/trust` | 交互式管理沙箱目录策略、管理权限规则、授权项目配置 |

运行中按 `Enter` 补充当前任务，按 `Tab` 将消息排到下一轮；命令或文件补全菜单打开时，`Tab` 优先补全。提问面板中按 `Esc` 取消整组提问，Agent 收到取消结果后可继续执行。按 `Ctrl+C` 中断整轮任务。子任务审批会先提示，通过 `/pending` 或 `/agents` 进入处理。

普通子任务默认共享当前项目目录，并继承派发时已完成的对话。子 agent 写入的报告和代码可直接在主工作区查看。多个子 agent 同时写代码时，应分配不同文件。需要独立副本时，派发时指定 `workspace=isolated`；需要空白上下文时指定 `context=fresh`。

子任务结束后，主 agent 自动收到最终答复。中途同步用 `SendMessage`，消息在后台投递，只有失败时才在界面提示。追加任务用 `FollowupAgent`。两者都使用派发时返回的 `agent_id`。


以 `/` 开头但未匹配到命令的输入（例如 `//` 代码注释、`/tmp/example.go` 路径），以及无法解析的命令输入，会原样作为普通消息发送，保留缩进和换行。

`/rewind` 回退对话历史；文件恢复使用检查点和恢复流程。查看子 Agent 会话不会自动授予审批权限。

工作清单随会话保存和恢复，保留任务顺序、状态和优先级。更新未保存成功时，仍显示上一次已保存的清单。

### 常用按键

| 按键 | 用途 |
| --- | --- |
| `Enter` | 发送；运行中补充当前任务 |
| `Tab` | 运行中将消息排到下一轮；补全菜单打开时优先补全 |
| `Option+Enter` / `Ctrl+J` | 换行 |
| `Esc` 连按两次 | 500 毫秒内清空当前草稿（文字和图片），不打断任务 |
| `Ctrl+C` / 空输入时 `Esc` | 中断当前执行；空闲时连续两次 `Ctrl+C` 退出 |
| `Shift+Tab` | 切换审批模式：auto ↔ manual |
| `Ctrl+O` | 打开完整转录阅读器 |
| `Ctrl+R` | 搜索输入历史 |
| `Ctrl+G` | 使用 `$EDITOR` 或 `$VISUAL` 编辑草稿 |
| `Ctrl+V` | 粘贴剪贴板图片；没有图片时粘贴文本 |
| 输入 `@` | 补全工作区路径 |

macOS 图片粘贴使用 **Control+V**。普通聊天的滚轮滚动由 TUI 处理，拖选文字后松开鼠标会复制选区；使用终端原生选择需按终端的鼠标覆盖键，通常为 `Shift` 拖选。阅读器与选择器支持 `PgUp` / `PgDn`。

项目约定可以写进 `AGENTS.md`，也可按模块拆到 `.ccdp/rules/*.md`（用户级为 `~/.ccdp/AGENTS.md` 与 `~/.ccdp/rules/*.md`）；在规则文件头部通过 `paths:` frontmatter 声明 glob 路径后，仅当会话触及匹配文件时才按需加载，不占用常驻上下文。`/init` 可创建项目指令文件。

## macOS 桌面端

按 `⌘,` 打开「设置」，在「模型供应商」里填写 API 地址、协议、密钥和模型 ID。「通用」里可以选择默认模型、备用模型、权限模式，以及长期记忆、只读模式与后台历史提取/自动整理开关。按 `⌘S` 保存后，新配置从下一次模型请求起生效。通过 Finder 启动时，若密钥只在终端通过 `export` 设置，请从同一终端启动应用，或在设置中直接填写密钥。

按 `⌘O` 打开项目，按 `⌘N` 新建会话。`Enter` 发送消息，`Shift+Enter` 换行。侧栏可以搜索和恢复历史会话，对话中可以查看工具输出、处理审批和打开子任务。图片粘贴、斜杠命令面板和 diff 审阅请在终端使用。

项目名旁的「… → 编辑项目」可以修改侧栏显示名、查看工作目录和会话数。「项目指令」可以编辑仓库的 `AGENTS.md`、`.ccdp/AGENTS.md` 以及 `.ccdp/rules/*.md` 条件规则；「记忆」可以查看和编辑项目/用户长期记忆、查看读取次数、忘记条目，或在活跃会话下触发预览/语义整理。项目的置顶、折叠状态和显示名会在下次启动时恢复。

在「自定义」里可以管理插件、技能和 MCP 服务。「技能」支持按名称或说明搜索、按个人或项目筛选，也可以从含 `SKILL.md` 的目录导入技能。「插件」可以从本地目录安装或卸载技能型插件。插件根目录需包含 `.codex-plugin/plugin.json` 和 `skills/<技能名>/SKILL.md`，安装位置是 `~/.ccdp/skills/.plugins/`，其中的技能也可在终端使用。项目菜单的「当前项目的扩展」列出 MCP 服务、Hooks、自定义工具及其信任状态。

从源码启动桌面端可运行 `go run ./cmd/ccdp-desktop -d /path/to/your/project`。用 `-r <session-id>` 恢复会话，或用 `-config-file <path>` 指定配置。`sh scripts/build-macos.sh` 会校验图标和 ripgrep，打包到 `build/desktop/darwin-arm64/ccdp.app`（Intel Mac 为 `darwin-amd64`）。默认使用本地 ad-hoc 签名，分发签名与公证可在 `mygo.json` 中配置。[桌面端实现与测试](../internal/desktop/README.md)

## 模型配置

模型按 `provider/model` 选择，供应商的地址、密钥与协议放在同一条配置中。可以同时配置多个供应商，使用 `/model` 或 `ccdp -m <provider/model>` 切换。

首次连接自定义服务时，创建 `~/.ccdp/config.json`。以下示例使用 OpenAI 兼容的 Chat Completions 接口。将 `base_url` 和两处 `my-model` 换成服务商的 API 地址和模型 ID，并按该模型的实际限制填写窗口和输出上限。

```json
{
  "model": "my-provider/my-model",
  "providers": {
    "my-provider": {
      "base_url": "https://your-api.example/v1",
      "api_key_env": "MY_MODEL_API_KEY",
      "wire_api": "chat",
      "models": {
        "my-model": {
          "context_window": 128000,
          "max_output_tokens": 8192
        }
      }
    }
  }
}
```

`my-provider` 是自定义的供应商名称。在启动 ccdp 的终端设置示例中指定的密钥环境变量。

```bash
export MY_MODEL_API_KEY="你的 API 密钥"
```

| `wire_api` | 协议 |
| --- | --- |
| `chat` | OpenAI 兼容 Chat Completions |
| `responses` | OpenAI Responses |
| `anthropic` | Anthropic Messages |

OpenAI 兼容服务和本地模型服务可通过 `base_url` 接入。实际支持的工具调用、图片、推理参数和输出格式取决于模型与服务端。

`anthropic` 优先使用增量工具声明。网关明确拒绝这项 Beta 时，ccdp 会在同一 Messages 接口用顶层 `tools` 重试，当前客户端后续请求这个模型时会沿用普通格式。

- `api_key_env` 指定密钥环境变量；也可用 `api_key`，两者不能同时配置。
- `context_window` 和 `max_output_tokens` 按模型配置，建议填写服务端支持的值。省略时分别使用 200000 和 32000；输出上限必须小于上下文窗口。
- `input` 按模型声明输入模态（支持 `"text"`、`"image"`，省略时默认支持图片）。纯文本模型可配置 `"input": ["text"]`；向纯文本模型发送或切换包含图片的会话时，图片会自动降级为文本占位符，原图仍保留在历史中以便切回多模态模型后继续使用。
- `fallback_model` 使用完整的 `provider/model`。主模型遇到 429、5xx 或可重试的连接错误，重试后仍未输出内容且还有轮次额度时，本回合可切换一次备用模型。下一回合恢复主模型。401、403 等认证或权限错误会直接显示。
- 备用模型优先沿用当前推理档位。如果已知支持的档位不包含当前值，优先用 `medium`，其次用最低支持档位。显式配置 `"supported_reasoning_efforts": []` 时，备用请求省略推理档位。主模型设置保持不变。
- `reasoning_effort` 默认 `medium`，可用 `/effort` 或 `--effort` 调整；`verbosity` 未配置时省略，可用 `/verbosity` 或 `--verbosity` 设置。
- 设置变化影响后续请求；已经发出的请求使用自己的配置快照。不支持的参数会显示 API 错误。

<details>
<summary>常用运行参数配置</summary>

以下运行参数可按需加入上方示例的 JSON 顶层对象。

```json
{
  "reasoning_effort": "medium",
  "verbosity": "low",
  "permission_mode": "auto",
  "max_parallel_tools": 4,
  "max_concurrent_agents": 4,
  "enable_project_memory": true,
  "memory_read_only": false,
  "memory_history": false,
  "bash_timeout_seconds": 120,
  "max_turns": 20,
  "compact_threshold": 0.8,
  "keep_after_compact": 12,
  "additional_directories": ["/path/to/another/project"],
  "disallowed_directories": ["~/.ssh"],
  "always_allow": ["Bash:go test *"],
  "always_deny": ["Bash:git push*"],
  "enable_web_tools": true
}
```

`reasoning_effort` 接受 `none|minimal|low|medium|high|xhigh|max`；`verbosity` 接受 `low|medium|high`。模型是否支持这些档位由服务商决定。`max_turns: 0` 表示不限制每轮模型调用次数。

在桌面端点击输入框右下角的模型名，可以调整当前会话的推理强度或切换模型。回复生成中或工具执行中也可以调整，新设置从下一次模型请求生效。滑杆只列出该模型支持的档位。自定义模型可在 `providers.<id>.models.<model>` 的 `supported_reasoning_efforts` 中列出服务商支持的值，例如 `["low", "medium", "high"]`。空数组可隐藏该模型的档位。

项目覆盖配置位于 `.ccdp/settings.json`，用 `/reload` 重新加载。CLI 和环境变量中的显式设置优先；用 `/config` 检查最终生效值。

`max_parallel_tools` 控制同一请求中的工具并发，`max_concurrent_agents` 控制运行中的普通子任务；默认均为 4，范围均为 1–16。修改会影响后续调度，不会中止已经运行的任务。

同一批里的 WebFetch、官方 Exa 搜索和本地只读工具共享并发上限，结果按调用顺序返回。写文件、Bash 和普通 MCP 调用仍会等待前面的工具完成。

使用 Responses 或 Anthropic Messages 流式接口时，主 Agent 收到完整的工具块就可以提前运行开头连续的 Read、Glob、Rg、LS，最多提前运行一批。需要审批或配置了 PreToolUse 钩子时，按常规流程执行。回复失败或截断时会丢弃预读结果。Chat Completions 仍在回复结束后调度工具。

`bash_timeout_seconds` 设置前台命令的默认超时，后台命令默认不设执行期限。工具输出预算使用字节：`max_result_size_bytes` 限制单个结果，`max_tool_output_bytes_per_turn` 限制整轮结果。前台命令或 `Process(action="wait")` 运行期间收到队头 steer 消息时，会自动无损转入后台或让出等待以便先回复用户；这类临时转后台的命令会保持当前轮处于“等待后台任务”直到其完成或被停止（显式 `background=true` 的常驻命令不阻塞本轮结束），TUI 与桌面端都会在输入框上方轻提示当前后台任务内容。

长输出通过 `ReadOutput(output_id, offset, limit)` 按字节续读，包括 WebFetch 全文和已结束命令的保留日志。停止进程或释放临时日志后，已保存的输出仍可读取；运行中的命令通过 `Process` 查看进度或发送输入。

查文件名用 `Glob`，查文件内容用 `Rg`。例如 `Rg(pattern="Start(", literal=true, path="src")` 会列出对应路径和行号，可直接交给 `Read`。`context`、`before` 和 `after` 可以扩大命中附近的摘录，超过预算时结果会注明实际保留的行数。

Exa 是 ccdp 默认安装的托管 MCP 服务，可在桌面端「自定义 → MCP」或会话的 `/mcp` 中查看。模型通过 `mcp__exa__web_search_advanced_exa` 搜索，支持按域名、日期和类别筛选。可直接使用匿名额度。要使用个人额度，在桌面端「设置 → MCP → exa → 配置 MCP」填写 Exa API 密钥并保存，或在用户配置文件设置 `exa_api_key`。留空时读取启动 ccdp 的环境变量 `EXA_API_KEY`，两者均为空时匿名搜索。[Exa MCP 服务说明](https://exa.ai/mcp)

Exa 额度用尽或限流时，工具会返回相应错误。已有来源网址时可以用 `WebFetch` 读取 HTML 或文本。

</details>

## 权限与沙箱

启动时直接使用当前配置与项目已保存的权限模式，默认 **`auto`**。可用 `--mode manual` 显式选择逐次审批；审批模式与网络配置分别生效。恢复会话使用当前配置与有效的已保存限制。

| 模式 | 行为 |
| --- | --- |
| `auto` | 已授权环境内的文件修改、构建、测试、Shell 和进程输入直接执行；新增访问范围或未知工具等例外才请求决定 |
| `manual` | 文件修改、非只读命令等需要审批 |

需要先规划时，直接在消息中要求先给方案即可。`always_deny` 优先于 `always_allow`；两种模式都遵守明确拒绝、只读子任务和沙箱边界。`Process.read`、`Process.wait`、`Process.stop` 只操作当前会话的已有句柄，无需新审批。`/diff` 提供隔离执行的只读差异查询。

同一命令及其后代进程可以相互发送信号，支持 `kill`、`kill(pid, 0)`、`timeout` 和测试框架回收自己启动的 daemon。跨命令管理后台服务时，用 `Bash(background=true)` 运行服务的前台模式，通过返回的句柄调用 `Process.stop`；任意宿主进程不在这个授权范围内。

工作区默认可读写，外部主机文件及 `~/.ccdp` 下的会话与运行日志默认只读；禁读目录、常见凭证目录以及 `~/.ccdp/config.json`、`~/.ccdp/auth.json` 不可读，控制文件不可写。本地操作在独立执行环境中运行，不会自动退回无沙箱执行。

外网访问与本机开发 TCP/UDP 通信始终开启。若使用本机 HTTP 代理，在用户配置中设置 `network_proxy`（例如 `http://127.0.0.1:7897`）或 `CCDP_NETWORK_PROXY`。

工作区、额外可写目录、当前会话临时目录和项目缓存内默认允许 Unix stream/datagram socket 的监听和连接，不依赖外网开关。只读、禁读、受保护目录和其他会话仍不可通过 socket 访问。临时 IPC 使用 `$TMPDIR` 或 `$XDG_RUNTIME_DIR`，二者指向短路径的私有目录，避免 macOS Unix socket 路径长度限制；直接写公共 `/tmp` 不在默认授权内。用 `/sandbox add <dir>` 增加读写及目录内 Unix socket 权限，`/sandbox add --read-only <dir>` 指定只读目录，`/sandbox deny <dir>` 屏蔽目录，`/sandbox` 查看环境状态。

开发进程可以创建自己的伪终端，Python `multiprocessing` 的随机命名信号量可用；匿名 socket、文件锁和文件映射共享内存也可正常使用。macOS 的 setuid `/bin/ps` 在 Seatbelt 下仍无法执行，可用已有 `Process` 句柄管理命令，或用 `lsof` 检查文件和端口。

子进程继承当前 Seatbelt。需要再次初始化 Seatbelt 的程序（包括 CCDP 自身的执行器集成测试）应从沙箱外的宿主终端运行。运行时会在创建私有目录前检查后端；若提示 `sandbox backend unavailable` 和 `sandbox_apply: Operation not permitted`，增加目录授权或修改 `TMPDIR` 无法修复这类初始化失败。普通项目测试不需要另起 Seatbelt，可继续在 Bash 中执行。

额外访问按资源合并等待，批准后继续原调用；父会话与普通子任务共享资源决定，once 授权不扩散。相同拒绝不再重复审核或弹窗，连续三轮重复拒绝会结束无效工具循环。可选 guardian 只审例外，格式错误、额度耗尽或不可用都不会自动放行。

项目配置中的 Hooks、MCP、自定义工具和权限放宽需要用户通过 `/trust` 授权；配置变化后需重新授权，`/trust revoke` 可撤销信任。恢复会话不会重新授予临时 capability。

撤权或执行器丢失后若清理不确定，会记录受影响的可写目录并暂停该环境，重启不能清除记录；聊天、诊断、已有结果和进程清理仍可用。不共享受影响目录的工作区可以继续，并使用新的临时目录。结果不明的调用不重跑，可用 `/sandbox` 查看当前环境状态。

## 记忆

记忆默认开启（无已保存记忆时不建目录、不产生后台调用），用于保存长期偏好、用户纠正、经过确认的有效做法、项目决策与外部参考，可以直接说“记住……”“把……改成……”“忘记……”。任务进度、猜测、可从代码或 git 直接推导的事实以及密钥均不会写入长期记忆（写入层会直接拦截常见密钥与凭据）；可复用的多步流程建议沉淀到 `.ccdp/skills/<name>/SKILL.md`。

默认写入项目范围，明确通用于所有项目的偏好才写用户范围。同一 Git 仓库的 worktree 共享项目记忆；子 Agent 通过父任务获得相关记忆，由父 Agent 检查后保存新经验。记忆索引按类别优先级、更新时间和读取热度排序（单范围索引上限 8 KiB），并在推荐前要求对照当前代码核实。

- `/memory` 打开交互式记忆管理面板：方向键选择条目，按 `Enter` 查看完整正文或删除（无需手输 ID），在列表中可直接按 `d` / `Backspace` 快捷删除，底部还可一键预览/执行语义整理或切换模式；`/memory read <id>` 仍可直接按 ID 查看。
- `/memory search <关键词>` 搜索项目记忆；模型也可指定用户范围搜索。
- `/memory save <内容>` 手动保存；`/memory save --user <内容>` 保存通用偏好。不需要标题、摘要或版本号。
- `/memory edit <id> <原文> | <新文>` 修改唯一匹配的片段；`/memory delete <id>` 忘记一条记忆。用户范围使用 `user:<id>`。
- `/memory consolidate [--dry-run]` 对项目记忆执行受双 Scope 快照保护的语义合并、相对日期绝对化与过时临时状态清理；加 `--dry-run` 仅预览变更不落盘。
- `/memory on` 自动读写，`/memory readonly` 只读取，`/memory off` 不读取或生成。切换后会同时作用于当前会话并持久化到 `~/.ccdp/config.json`，下次启动依然生效；也可直接修改配置项 `enable_project_memory`、`memory_read_only`。`--no-session-persistence` 下只读且不修改配置文件。
- `/memory history on` 开启可选后台历史提取与自动语义整理，`off` 关闭；会同步持久化到 `~/.ccdp/config.json` 的 `memory_history`（默认关闭）。开启后后台在空闲至少一分钟时检查（间隔至少五分钟）：分批提取已完成且未由主 Agent 直接写入记忆的回合，并在满足周期/会话数或条目阈值门控时触发自动整理；不阻塞正常聊天，且前台修改始终优先。
- `/memory extract [session-id]` 手动触发一批历史提取，省略 ID 时使用当前会话。只接收同一项目的根会话，跳过关闭记忆、只读、未完成、撤回和过大的回合；自动提取还跳过当时未开启历史提取或主 Agent 已直接写过记忆的回合。

正文是 Markdown 文件，可通过 `/memory` 查看实际目录。默认根目录为 `~/.ccdp/projects`，可以用 `project_memory_dir` 调整。每个范围最多 64 条有效记忆、每条 8 KiB、合计 256 KiB；读取统计独立记录于 `.usage.json`，读取失败不会阻止聊天，保存失败会明确报错。

## 持续目标

用 `/goal` 开始需要多轮推进的任务：

```text
/goal --budget 100000 完成登录模块并通过测试
/goal                         查看目标、状态和用量
/goal pause                   暂停目标与运行中的子任务
/goal resume                  继续执行
/goal edit <新目标>            修改目标，保留已用预算
/goal budget 200000            调整预算；off 移除预算
/goal clear                   停止并清除当前目标
```

目标在回答结束后继续推进，直到完成、阻塞、暂停或达到预算/轮次限制。同一会话只有一个当前目标；目标不会扩大权限或跳过审批。

预算计入非缓存输入与输出 token，包含关联子 Agent 和压缩调用；未报告用量时使用估算，在途请求可能使最终用量略超预算。恢复会话后需显式 `/goal resume`；`Esc` / `Ctrl+C` 中断时会暂停目标。

## 脚本运行

```bash
ccdp -p "解释这个项目的入口和主要模块" --max-turns 10
ccdp -p "检查当前改动" --output-format json
ccdp -p "检查当前改动" --output-format stream-json

ccdp --goal "完成登录模块并通过测试" --goal-budget 100000
ccdp -r <session-id> --resume-goal --output-format json

ccdp -c                       # 交互式选择历史会话
ccdp -r <session-id>           # 恢复指定会话
ccdp -l                       # 列出会话
ccdp --replay <session-id>     # 只读导出 Markdown 回放

ccdp review --staged           # 审查暂存区
ccdp review --base main        # 审查相对指定分支的改动
```

Headless 按当前权限配置直接启动，无需额外确认。它不能交互审批：需要审批的操作会被拒绝，提问会被取消。

`--timeout` 设置 headless 超时秒数，`--max-turns` 限制模型调用次数。持续目标中调用次数累计，自动续跑不会重置；`--goal` 与 `-p`、流式输入、`-c` 互斥。

<details>
<summary>流式输入与持续目标退出码</summary>

用 `ccdp --input-format stream-json < input.ndjson` 接收流式输入。输出支持 `text`、`json` 和 `stream-json`；持续目标的 JSON 结果包含 `goal`，流式输出包含 `goal_changed` 和最终 `goal_stop`。

持续目标退出码：`0` 完成、`1` 执行错误、`2` 超时、`3` 阻塞、`4` 预算或轮次限制、`5` 暂停或清除、`130` 信号中断。`--resume-goal` 必须配合 `-r`，可用 `--goal-budget` 调整预算。

</details>

完整 CLI 参数见 `ccdp -h`。会话默认保存在 `~/.ccdp/sessions`；`--no-session-persistence` 可关闭持久化。恢复不会自动重跑结果未知的副作用。会话转录可能包含项目内容和工具输出，分享前应检查。

## 批量工具调用

Code Mode 默认开启。模型可以通过 `RunCode` 在一次调用里组合读取、搜索和结果处理，再返回需要的汇总。它使用纯 Go 的 Goja 引擎，无需另外安装 JavaScript 运行时；macOS 下支持 `CGO_ENABLED=0` 构建。

每个内部工具仍经过权限与审批检查，执行记录可以在 TUI 中展开查看。需要关闭时，在用户配置或项目设置中添加 `"code_mode_enabled": false`，然后重启或执行 `/reload`。

## 扩展

| 扩展方式 | 配置位置或入口 |
| --- | --- |
| 项目指令与条件规则 | `AGENTS.md`、`.ccdp/AGENTS.md`、`~/.ccdp/AGENTS.md`、`.ccdp/rules/*.md`、`~/.ccdp/rules/*.md`（支持 `paths` 按路径懒加载） |
| Skills | `.ccdp/skills/<name>/SKILL.md`、`~/.ccdp/skills/<name>/SKILL.md` |
| 自定义斜杠命令 | `.ccdp/commands/<name>.md`、`~/.ccdp/commands/<name>.md`，支持 `$ARGUMENTS` |
| MCP | 配置文件的 `mcp_servers`；支持 stdio、Streamable HTTP 和 SSE |
| Hooks | 配置文件的 `hooks`；支持工具调用、输入、压缩和会话生命周期事件 |
| 自定义 shell 工具 | 配置文件的 `tools`；JSON 参数从 stdin 输入，stdout 返回结果 |

项目级 Skills 和自定义命令优先于同名用户级内容。`/skills`、`/mcp`、`/hooks` 支持交互式浏览已加载扩展（`/skills` 与 `/mcp` 可直接打开阅读器查看正文与工具 Schema），`/config` 查看生效配置与已注册模型 Provider。内置工具与模型直接注册；自定义工具和 MCP 通过配置加载。

<details>
<summary>MCP 和 Hooks 配置示例</summary>

以下字段可加入模型配置对象。stdio 示例中的程序需要预先安装；远程示例需要替换为实际服务器地址。

```json
{
  "mcp_servers": {
    "local": {
      "command": "/absolute/path/to/mcp-server",
      "args": []
    },
    "remote": {
      "transport": "sse",
      "base_url": "https://example.com/mcp",
      "network_authorized": true
    }
  },
  "hooks": {
    "PreToolUse": [
      {
        "matcher": "Bash|Write",
        "hooks": [{ "command": "./guard.sh", "timeout": 30 }]
      }
    ]
  }
}
```

桌面端「自定义 → MCP」与「设置 → MCP」打开同一管理页。新增服务写入用户配置的 `mcp_servers`。已有服务的详情标明来源和文件路径，编辑或卸载会更新该文件，新会话使用新配置。卸载默认 Exa 会同时移除文件中的个人 Exa 密钥，并写入 `"exa": null`，之后可以从 MCP 页重新安装。

用户配置中添加其他服务时会保留 Exa。用 `"mcp_servers": {"exa": {"disabled": true}}` 可停用它。显式空表 `"mcp_servers": {}` 会关闭全部 MCP 服务。已信任项目显式配置的服务表会替换用户服务表。

`http` 使用 Streamable HTTP 连接公网服务，支持配置的网络代理。`on_demand_tools` 可以提供离线工具目录，调用时再连接并核对远端目录。

`sse` 连接优先使用 Streamable HTTP，初始化返回 404/405 时回退旧 SSE。`network_authorized` 授权连接服务器，每次工具操作仍受权限检查。MCP 支持工具目录热刷新与断连清理。

Hooks 在宿主环境直接运行（不进 agent 沙箱，便于发系统通知、写全局日志或调用本机工具），用户级与已信任的项目级 Hooks 按事件合并执行，同一配置中可按事件混用简写 `["cmd"]` 与结构化 `[{"matcher": "...", "hooks": [...]}]`。stdin JSON 包含 `session_id`、`cwd`、`permission_mode`、`model`、`model_supports_images`、`hook_event_name`、`message` 等字段（`UserPromptSubmit` 附带冻结图片的 `images[].file_path`，`Stop` 在每轮回复结束时触发并附带 `stop_hook_active`）。stdout 返回统一扁平 JSON，包含 `decision`（`allow`/`ask`/`deny`/`block`）、`reason`、`continue`（`false` 停止循环）、`systemMessage`（向用户展示状态）和 `additionalContext`（工具后置结果追加，或以内部用户上下文注入当轮对话流而不改写顶层 `system`）。只有显式返回 `decision: "deny"/"block"` 或退出码 `2` 才会拦截；脚本异常、超时或输出非法 JSON 统一 fail-open（状态栏提示错误但不阻断流程）。

#### macOS 上为纯文本模型启用 OCR

[macos-ocr.swift](../scripts/hooks/macos-ocr.swift) 使用系统 Vision 在本机识别简体中文和英文。安装 Xcode Command Line Tools 后，在仓库根目录编译一次即可。

```sh
mkdir -p "$HOME/.ccdp/hooks"
swiftc -O scripts/hooks/macos-ocr.swift -o "$HOME/.ccdp/hooks/macos-ocr"
```

将以下配置合并到 `~/.ccdp/config.json`。已有 `UserPromptSubmit` 时，把命令追加到现有列表，保留其他 hook。

```json
{
  "hooks": {
    "UserPromptSubmit": ["\"$HOME/.ccdp/hooks/macos-ocr\""]
  }
}
```

在目标模型配置中设置 `"input": ["text"]`，重启 CCDP 后用 `/hooks` 检查，再粘贴截图并提问。省略 `input` 或声明支持图片时跳过 OCR。

只有本次提交的图片会被识别，切换模型不会补识别历史图片。识别成功后状态栏会显示一行文字预览。识别文字按图片编号追加到用户上下文，会随请求发送给模型并进入会话历史。无法提取文字时显示图片编号，结果过长时截断并提示，两种情况都不会拦截提交。

</details>

