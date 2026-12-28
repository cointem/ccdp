<p align="center">
  <img src="assets/readme-icon.png" width="128" height="128" alt="ccdp 的蓝色地鼠图标">
</p>

<h1 align="center">ccdp</h1>

<p align="center">ccdp 是用 Go 编写的编程助手。连接你选择的模型，即可在终端或 macOS 桌面端读代码、改文件、跑测试。</p>

<p align="center">
  <a href="#开始使用">终端快速开始</a> ·
  <a href="#macos-桌面端">macOS 桌面端</a> ·
  <a href="docs/usage.md">使用指南</a>
</p>

## 开始使用

在 macOS 上安装 Go 1.27.3 或更高版本。命令行版使用 ripgrep 搜索代码，可用 `brew install ripgrep` 安装。

```bash
git clone https://github.com/cointem/ccdp.git
cd ccdp
go install ./cmd/ccdp
```

将 Go 的安装目录（默认是 `$(go env GOPATH)/bin`）加入 `PATH`。使用默认的 OpenAI 接口时，在同一个终端设置密钥并从项目目录启动 ccdp。

```bash
export CCDP_API_KEY="你的 OpenAI API 密钥"
cd /path/to/your/project
ccdp
```

要使用其他服务，先在 `~/.ccdp/config.json` 填写接口地址、协议和模型名。支持 Chat Completions、Responses 和 Anthropic Messages。[查看配置示例](docs/usage.md#模型配置)

进入会话后可以直接提要求，例如「找出这个项目的测试入口，运行测试并解释失败原因」。执行中按 `Enter` 可以补充要求，按 `Ctrl+C` 可以中断。下次运行 `ccdp -c` 即可选择之前的会话。

## macOS 桌面端

Apple Silicon 用户可以下载 macOS ZIP，解压后把 `ccdp.app` 拖入「应用程序」。桌面版自带 ripgrep，与终端共用模型配置、权限设置和历史会话。[下载桌面版](https://github.com/cointem/ccdp/releases/latest)

首次打开时，按 `⌘,` 进入「设置」，添加模型供应商并保存。按 `⌘O` 打开项目，点项目旁的「+」开始对话。[桌面端使用说明](docs/usage.md#macos-桌面端)

## 在项目中使用

- **控制权限**　默认的 `auto` 模式在已授权范围内直接执行。需要逐次确认文件修改和命令时，用 `ccdp --mode manual` 启动。[权限与沙箱](docs/usage.md#权限与沙箱)
- **接入项目约定和工具**　把构建命令、测试方法和代码约定写进 `AGENTS.md` 或按路径生效的 `.ccdp/rules/*.md`。重复使用的流程可以写成 Skill，外部工具通过 MCP 接入，工具执行前后的检查可以交给 Hooks。[扩展](docs/usage.md#扩展)
- **在脚本中调用**　运行 `ccdp -p "检查当前改动" --output-format json` 获取 JSON 结果。需要交互审批的操作会被拒绝。[脚本运行](docs/usage.md#脚本运行)

## 开发

在 macOS 宿主终端、仓库根目录运行以下命令。完整测试需要系统提供的 Seatbelt 沙箱和本地 HTTP 监听能力。

```bash
go build ./cmd/ccdp
go test ./...
go vet ./...
```

修改沙箱或执行环境后，用以下命令检查真实后端和并发访问。

```bash
CCDP_SEATBELT_INTEGRATION=1 go test ./...
go test -race ./internal/runtimepath ./internal/fsops ./internal/sandbox ./internal/execution
```

桌面应用可用 `sh scripts/build-macos.sh` 打包。[桌面端构建与测试](internal/desktop/README.md#development)

反馈问题时，请附上运行命令、错误信息和脱敏后的配置。[提交 Issue](https://github.com/cointem/ccdp/issues)
