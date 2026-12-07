<p align="center">
  <img src="web/public/favicon.svg" alt="AgentRepo" width="96" height="96" />
</p>

<h1 align="center">AgentRepo</h1>

<p align="center">
  以仓库为中心，统一管理多设备上的代码工作区、Agent 与会话 —— 让开发任务跨设备、跨 Agent 持续推进。
</p>

<p align="center">
  <img src="https://img.shields.io/badge/go-1.27.4-00ADD8?logo=go&logoColor=white" alt="Go 1.27.4" />
  <img src="https://img.shields.io/badge/status-M1.0%20local%20ready-blue" alt="status" />
  <img src="https://img.shields.io/badge/platform-windows%20%7C%20linux%20%7C%20macos-lightgrey" alt="platform" />
</p>

<p align="center">
  <a href="#快速开始">快速开始</a> ·
  <a href="#功能">功能</a> ·
  <a href="#支持的-agent">支持的 Agent</a> ·
  <a href="#当前进展">当前进展</a> ·
  <a href="#文档">文档</a> ·
  <a href="#参与开发">参与开发</a>
</p>

---

AgentRepo 是一个**单 Go 二进制**（内嵌 React + xterm.js 前端）。它读取本机 Codex / Claude Code 等 Agent 的原生会话，在网页里搜索、查看历史、继续或新建会话，并进一步把会话、检查点与执行权扩展到多台设备与多种 Agent。

当前可用的主力能力是 **M1.0 本地会话管理**。Hub / Runner 多设备连接、内容寻址存储、原生状态导出与恢复、代码检查点、实时投影、同 Agent 接力与跨 Agent 交接**均已实现**；真实双机与跨 Agent 的端到端验收仍在推进 —— 进展按「真实验收通过才算完成」记录，见[当前进展](#当前进展)。

> [!NOTE]
> 产品边界见 [PRODUCT.md](PRODUCT.md)，界面约定见 [DESIGN.md](DESIGN.md)。仓库尚未发布任何 tag 或预编译二进制，安装方式为源码构建。

## 快速开始

需要 Go 1.27.4+、Node.js / npm 与 GNU Make（Windows 下需 Bash 环境，如 Git Bash）。

```bash
make deps                      # 安装 Go 与前端依赖
make build                     # 构建前端到 web/dist 并编译 bin/agentrepo
./bin/agentrepo --port 7433    # Windows：.\bin\agentrepo.exe --port 7433
```

浏览器打开 <http://127.0.0.1:7433> 即可使用。不带子命令时默认按 `local` 模式启动。

```bash
agentrepo --version            # 必须作为首个参数
agentrepo --version --json
```

`make help` 列出全部目标。

## 功能

- **本地会话管理** — 读取本机原生会话目录与分页历史；显示名称、收藏与隐藏独立保存，**不修改原生记录**。
- **共享 PTY 的网页终端** — 网页与 Agent 操作同一个进程；默认只读，显式开启输入；**关闭网页不会结束 Agent**。
- **多设备统一管理** — Hub 负责配对、仓库身份、访问令牌与内容寻址存储；Runner 上报工作区与会话并执行受管会话。
- **同 Agent 接力** — 停止源执行后，在另一台设备继续同一 Agent 会话。
- **跨 Agent 交接** — 同一任务切换 Agent（Claude ↔ Codex 等），并可回查交接依据。
- **代码与上下文检查点** — 保存与恢复代码现场及原生会话状态。
- **实时同步** — 事件增量、规范历史与投影通道，带字节预算与续传。
- **执行权与租约** — 运行停止证明、租约与重启围栏，保证同一会话同一时间只有一个有效执行者。
- **六种 Agent 接入** — 目录发现、历史读取、原生状态适配与交接适配统一由 [`internal/agentcatalog`](internal/agentcatalog) 描述，**新增 Agent 只需增加一个描述文件**。

## 支持的 Agent

| 配置名 | 显示名 | 默认原生目录 |
| --- | --- | --- |
| `claude` | Claude（Claude Code） | `~/.claude`（`CLAUDE_CONFIG_DIR`） |
| `codex` | Codex | `~/.codex`（`CODEX_HOME`） |
| `opencode` | OpenCode | `~/.local/share/opencode` |
| `agy` | Antigravity | `~/.gemini/antigravity-cli` |
| `pi` | Pi | `~/.pi/agent` |
| `grok` | Grok | `~/.grok`（`GROK_HOME`） |

非默认位置或可执行入口可用 `--agent-home name=path` / `--agent-bin name=path` 指定；`claude`、`codex` 仍保留 `--claude-home` / `--codex-home` 等旧参数。

## 工作方式

```text
仓库 Repository
├── 任务 Task → Issue / PR
├── 会话 Session → 关联任务、协作消息、历史
│   ├── 执行 Run：电脑 A / Claude Code → 电脑 B / Codex
│   └── 检查点 Checkpoint → 代码版本 + 会话同步位置
├── 各设备上的工作区 Workspace
└── 项目文档与共享记忆 Memory
```

会话属于仓库，机器和 Agent 是可以更换的执行者。同一会话同一时间只有一个有效执行者；更换 Agent 时延续平台会话，分别建立各 Agent 的原生会话。

## 运行模式

| 模式 / 命令 | 职责 |
| --- | --- |
| `local`（默认） | 扫描本机原生会话，提供网页、HTTP API 与网页终端；只监听 `127.0.0.1` |
| `hub` | 多设备控制服务：管理员登录、设备配对、访问令牌、仓库身份、内容寻址存储 |
| `runner` | 设备端，主动连接 Hub，上报工作区与会话，执行受管会话与检查点 |
| `verify` | 离线校验已停止 Hub 的数据库引用与内容文件 |
| `runner-stop` / `code-reclaim` / `baseline-tasks` / `backup` / `restore` / `migrate` | 运行停止、代码恢复尝试退役、离线基线任务管理、备份恢复、PR #72 候选库离线转换 |

- 默认数据目录 `~/.agentrepo`，可用 `--data-dir` 覆盖。
- 每次启动的会话由独立 Worker 驱动**一个 PTY + 一个 Agent 进程**。
- Hub 的内容寻址存储位于 `<data-dir>/hub/objects/<sha256[:2]>/<sha256>`；Runner 身份保存在 `<data-dir>/runner/device.json`。

## 使用示例

**浏览并继续本机会话**

```bash
agentrepo local --port 7433
```

左侧按项目分组列出本机原生会话（搜索、新建、收藏、隐藏），右侧在「历史」与「终端」间切换。

**自定义 Agent 目录与可执行入口**

```bash
agentrepo local \
  --agent-home codex=/data/codex-home \
  --agent-bin  codex=/opt/codex/bin/codex \
  --data-dir   /data/agentrepo
```

**多设备：Hub + Runner**

```bash
# Hub：必须设置管理员口令，否则无法用口令登录
AGENTREPO_ADMIN_PASSWORD=change-me make run-hub PORT=7433 HUB_DATA_DIR=work/hub

# Runner：首次用一次性配对码，之后复用 device.json 中的设备令牌
make run-runner HUB_URL=http://127.0.0.1:7433 PAIR_TOKEN=arp_... DEVICE_NAME=laptop
```

跨设备功能需要 Hub 与 Runner 同时运行：Runner 发现本地候选，用户在 Hub 点「导入并监听」后才上传历史；接力、检查点、跨 Agent 交接与远程终端都绑定到**已导入的 Hub 会话**。

> [!TIP]
> Local 页面顶栏提供「启动 Hub」：在本机用独立数据目录和端口启动 Hub 子进程，输入管理员口令即可登录。启动器只记录上次位置，**不保存口令**；该 Hub 与 Local 同生命周期，不会自动启动 Runner 或完成配对。

## 安全

> [!WARNING]
> `local` 模式没有登录认证，**不得通过反向代理或任何方式暴露到网络**。

`hub` 默认只监听回环地址；非回环访问必须二选一：

- 原生 TLS：`--listen-host` + `--tls-cert` / `--tls-key` + `--public-origin`；
- 同机 HTTPS 反代或 Tailscale 等私有入口：`--trust-same-host-proxy`。

升级会作废旧网页登录与旧访问令牌，需重新登录和签发；设备令牌不受影响。使用过 PR #72 候选版本的 Hub 数据库，升级前请先执行 [PR #72 候选库离线迁移](docs/pr72-offline-migration.md)。

## 平台

| 平台 | 架构 | 状态 |
| --- | --- | --- |
| Windows | amd64 / arm64 | 本地开发与 CI 覆盖；双 Runner 集成测试可运行 |
| Linux | amd64 / arm64 | CI 覆盖；需支持 user/PID namespace 才能跑双 Runner 集成测试 |
| macOS | amd64 / arm64 | 仅为发布构建目标，**未做平台验收** |

发布流程、校验和与版本查询见[发布说明](docs/releasing.md)：六平台归档目前只有人工构建步骤，没有可下载产物。

## 当前进展

里程碑按「**真实验收通过才算完成**」记录；代码合并或模拟测试通过不等于双机、跨 Agent 验收完成。

| 里程碑 | 能力 | 进展 |
| --- | --- | --- |
| M1.0 本地会话管理 | 一个入口查找本机会话，网页与原生终端操作同一进程 | 已实现，自动化验收通过；真实 Agent 验收待执行 |
| M1.1 多设备统一管理 | 查看不同设备的会话，停止源执行后换设备继续 | 进行中：配对、仓库身份、内容存储、导入监听、远程终端与输入锁、同 Agent 接力已实现；双机验收与往返边界仍在推进 |
| M1.2 第二种 Agent 覆盖 | Codex、Claude 分别完成同 Agent 跨设备接力 | 进行中：两种 Agent 的适配与接力路径已实现；六种 Agent 均已接入发现、历史与原生状态适配，双机验收待完成 |
| M2 工作区一致 | 携带代码和上下文换设备，知道最后同步到哪里 | 保存、恢复、维护与灾备已实现；双机验收待完成 |
| M3 跨 Agent 交接 | 同一任务切换 Agent，并能回查交接依据 | 已实现（#74–#81）：Claude ↔ Codex 双向，Claude → Codex 已完成真实验收，Codex → Claude 待验收；OpenCode、Antigravity、Pi、Grok 已接入交接适配接口 |
| M4a 任务协作 | 分派、跟踪、验收多个会话的工作 | 规划 |
| M4b 知识记忆 | 新会话中查到有来源的项目知识和已确认结论 | 规划 |

## 文档

| 分类 | 文档 |
| --- | --- |
| 产品与需求 | [PRODUCT.md](PRODUCT.md) · [DESIGN.md](DESIGN.md) · [需求待办](docs/requirements.md) · [里程碑](docs/milestones.md) |
| 架构 | [总体架构](docs/architecture.md) · [模块架构](docs/module-architecture.md) · [目录结构](docs/directory-structure.md) · [技术栈](docs/technology-stack.md) · [ADR 索引](docs/adr/README.md) |
| 功能设计 | [设计文档索引](docs/design/README.md) · [执行协议](docs/design/execution-protocol.md) · [会话交接](docs/design/cross-agent-handoff.md) · [检查点](docs/design/checkpoints.md) |
| 运维与发布 | [部署](docs/deployment.md) · [Runner 安装](docs/runner-installation.md) · [认证安全](docs/authentication-security.md) · [发布](docs/releasing.md) |
| 协作与归档 | [Agent 协作约定](docs/agents/) · [归档文档](docs/archive/README.md)（已取代，仅供追溯） |

## 参与开发

参与前请阅读 [AGENTS.md](AGENTS.md)，其中规定了包边界、验证流程与提交信息格式。

- **包边界**由 `internal/architecture` 测试强制，违规导入会导致测试失败。
- **前端改动**需重新构建 `web/dist`（该目录随仓库提交并内嵌进二进制）。
- **Agent 相关修复**（原生记录/状态、启动与终端、会话发现、检查点、实时投影、交接）需按 `test-agent-integration` skill 做全链路验证，单元测试不足以证明修复。
- **提交信息**使用 Conventional Commits：`<type>(<scope>): <summary>`。

```bash
make vet                       # go vet
make test                      # Go 单元测试
make e2e                       # Playwright 端到端测试
make test-runner-integration   # 真实 Hub / 双 Runner / PTY 集成测试
make check                     # vet + test + e2e
```

## 许可证

仓库当前**未包含 LICENSE 文件**，也未在文档中声明授权条款。在补充正式许可证之前，请按「保留所有权利」对待；若计划开源或对外分发，需要先确定并添加许可证。
