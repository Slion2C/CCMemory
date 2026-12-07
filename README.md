# AgentRepo

以仓库为中心，统一管理多设备上的代码工作区、Agent 和会话，让开发工作跨设备、跨 Agent 持续推进。

当前可用的主力能力是本地会话管理：读取本机原生会话，在网页中搜索、查看历史，并继续或新建会话（网页终端与 Agent 共享同一个 PTY）。Hub / Runner 多设备连接、内容寻址存储、原生状态导出恢复、代码检查点、实时投影、同 Agent 接力和跨 Agent 交接均已实现；真实双机与跨 Agent 的端到端验收仍在推进，详见[当前进展](#当前进展)。产品边界见 [PRODUCT.md](PRODUCT.md)，界面约定见 [DESIGN.md](DESIGN.md)。

## 支持的 Agent

| 配置名 | 显示名 | 默认原生目录 |
| --- | --- | --- |
| `claude` | Claude Code | `~/.claude`（`CLAUDE_CONFIG_DIR`） |
| `codex` | Codex | `~/.codex`（`CODEX_HOME`） |
| `opencode` | OpenCode | `~/.local/share/opencode` |
| `agy` | Antigravity | `~/.gemini/antigravity-cli` |
| `pi` | Pi | `~/.pi/agent` |
| `grok` | Grok | `~/.grok`（`GROK_HOME`） |

目录发现、历史读取、原生状态适配与交接适配统一由 [internal/agentcatalog](internal/agentcatalog) 描述，新增 Agent 只需增加一个描述文件。非默认位置或可执行入口可用 `--agent-home name=path` / `--agent-bin name=path` 指定；`claude`、`codex` 仍保留 `--claude-home` / `--codex-home` 等旧参数。

## 产品模型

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

单个 Go 二进制，内嵌 React 前端，按子命令运行：

| 模式 / 命令 | 职责 |
| --- | --- |
| `local`（默认） | 扫描本机原生会话，提供网页、HTTP API 与网页终端；只监听 `127.0.0.1` |
| `hub` | 多设备控制服务：管理员登录、设备配对、访问令牌、仓库身份、内容寻址存储 |
| `runner` | 设备端，主动连接 Hub，上报工作区与会话，执行受管会话与检查点 |
| `verify` | 离线校验已停止 Hub 的数据库引用与内容文件 |
| `runner-stop` / `code-reclaim` / `baseline-tasks` / `backup` / `restore` / `migrate` | 运行停止、代码恢复尝试退役、离线基线任务管理、备份恢复、PR #72 候选库离线转换 |

默认数据目录为 `~/.agentrepo`（`--data-dir` 可覆盖）。每次启动会话由独立 Worker 驱动一个 PTY 和一个 Agent 进程，关闭网页不会结束 Agent。Hub 的 CAS 位于 `<data-dir>/hub/objects/<sha256[:2]>/<sha256>`，Runner 身份保存在 `<data-dir>/runner/device.json`。包职责见[目录结构](docs/directory-structure.md)，目标架构见[总体架构](docs/architecture.md)与[模块架构](docs/module-architecture.md)。

## 当前进展

里程碑按“真实验收通过才算完成”记录；代码合并或模拟测试通过不等于双机、跨 Agent 验收完成。

| 里程碑 | 能力 | 进展 |
| --- | --- | --- |
| M1.0 本地会话管理 | 一个入口查找本机会话，网页与原生终端操作同一进程 | 已实现，自动化验收通过；真实 Agent 验收待执行 |
| M1.1 多设备统一管理 | 查看不同设备的会话，停止源执行后换设备继续 | 进行中：配对、仓库身份、内容存储、导入监听、远程终端与输入锁、同 Agent 接力已实现；双机验收与往返边界仍在推进 |
| M1.2 第二种 Agent 覆盖 | Codex、Claude 分别完成同 Agent 跨设备接力 | 进行中：两种 Agent 的适配与接力路径已实现；六种 Agent 均已接入发现、历史与原生状态适配，双机验收待完成 |
| M2 工作区一致 | 携带代码和上下文换设备，知道最后同步到哪里 | 保存、恢复、维护与灾备已实现；双机验收待完成 |
| M3 跨 Agent 交接 | 同一任务切换 Agent，并能回查交接依据 | 已实现（#74–#81）：Claude ↔ Codex 双向，Claude → Codex 已完成真实验收，Codex → Claude 待验收；OpenCode、Antigravity、Pi、Grok 已接入交接适配接口 |
| M4a 任务协作 | 分派、跟踪、验收多个会话的工作 | 规划 |
| M4b 知识记忆 | 新会话中查到有来源的项目知识和已确认结论 | 规划 |

切片编号、依赖与验收说明见[里程碑](docs/milestones.md)和[需求待办](docs/requirements.md)。现行功能规则见[设计文档索引](docs/design/README.md)。

## 快速开始

需安装 Go、Node.js/npm 和 GNU Make；Windows 下 Makefile 还需 Bash 环境（如 Git Bash）。首次构建先安装依赖：

```powershell
make deps                      # 安装 Go 与前端依赖
make build                     # 构建前端到 web/dist 并编译 bin/agentrepo
.\bin\agentrepo.exe --port 7433
```

Local 页面顶栏提供「启动 Hub」：在本机用独立数据目录和端口启动 Hub 子进程，输入管理员口令即可登录。启动器只记录上次位置，不保存口令；该 Hub 与 Local 同生命周期，只启动 Hub，不会自动启动 Runner 或完成配对。

常用检查命令：

```bash
make vet                       # go vet
make test                      # Go 单元测试
make e2e                       # Playwright 端到端测试
make test-runner-integration   # 真实 Hub/双 Runner/PTY 集成测试（Windows 或支持 namespace 的 Linux）
make check                     # vet + test + e2e
```

CI 在 PR、推送到 `main` / `integration/cross-agent-handoff`、合并队列和手动触发时运行：Linux 静态检查、前端单测与构建、Linux/Windows 全量 Go 测试与 race 检查。双 Runner 集成测试的场景与辅助代码见[双 Runner 测试结构](docs/directory-structure.md#双-runner-集成测试)，故障场景与协议细节见[执行协议](docs/design/execution-protocol.md)。

## Hub 与 Runner

```bash
# Hub：必须设置管理员口令，否则无法用口令登录
AGENTREPO_ADMIN_PASSWORD=change-me make run-hub PORT=7433 HUB_DATA_DIR=work/hub

# Runner：首次用一次性配对码，之后复用 device.json 中的设备令牌
make run-runner HUB_URL=http://127.0.0.1:7433 PAIR_TOKEN=arp_... DEVICE_NAME=laptop
```

跨设备功能需要 Hub 与 Runner 同时运行：Runner 发现本地候选，用户在 Hub 点「导入并监听」后才上传历史；接力、检查点、跨 Agent 交接和远程终端都绑定到已导入的 Hub 会话。运行停止证明、租约与重启围栏规则见[执行协议](docs/design/execution-protocol.md)、[维护设备与租约](docs/design/lineage-protocol.md)；同 Agent 接力见[网页接力](docs/design/same-agent-handoff.md)，跨 Agent 交接见[会话交接](docs/design/cross-agent-handoff.md)，检查点见[代码与上下文检查点](docs/design/checkpoints.md)。

## 安全与部署

`local` 模式没有登录认证，**不得通过反向代理或任何方式暴露到网络**。`hub` 默认只监听回环地址；非回环访问必须配置原生 TLS（`--listen-host` + `--tls-cert/--tls-key` + `--public-origin`），或使用同机 HTTPS 反代 / Tailscale 等私有入口（`--trust-same-host-proxy`）。

多设备、手机访问、Linux 部署与备份恢复见[部署说明](docs/deployment.md)；Runner 用户级安装、自启与安全停止见[Runner 安装与生命周期](docs/runner-installation.md)；认证升级、令牌撤销与仓库授权见[Hub 认证安全](docs/authentication-security.md)。升级会作废旧网页登录与旧访问令牌，需重新登录和签发；设备令牌不受影响。

使用过 PR #72 候选版本的 Hub 数据库，升级前请执行 [PR #72 候选库离线迁移](docs/pr72-offline-migration.md)。六平台发布、校验和与版本查询见[发布说明](docs/releasing.md)，全局版本入口为 `agentrepo --version [--json]`。

## 文档目录

```text
docs/
├── requirements.md            需求待办：切片任务、约束与验收
├── milestones.md              里程碑与发布切片
├── architecture.md            总体架构
├── module-architecture.md     模块边界与读写分离
├── directory-structure.md     目录结构：包职责与运行时路径
├── technology-stack.md        技术栈选择
├── deployment.md              Hub 传输、Linux 部署与备份恢复
├── runner-installation.md     Runner 安装、自启与安全停止
├── authentication-security.md Hub 认证、令牌与仓库授权
├── releasing.md               发布构建、版本与校验和
├── pr72-offline-migration.md  PR #72 候选库离线迁移
├── design/                    现行功能设计（索引见 design/README.md）
├── adr/                       架构决策记录（索引见 adr/README.md）
├── agents/                    供 AI Agent 使用的协作约定
└── archive/                   已取代的过程文档，仅供追溯
```

参与开发前请阅读 [AGENTS.md](AGENTS.md)：包边界由 `internal/architecture` 测试强制，前端改动需重新构建 `web/dist`，Agent 相关修复需按 `test-agent-integration` skill 做全链路验证。
