# AgentRepo

以仓库为中心，统一管理多设备上的代码工作区、Agent 和会话，让开发工作能够跨设备、跨 Agent 持续推进。

**当前状态：M1.0 本地会话管理已实现并可运行。** 当前分支包含本地目录浏览、历史分页、共享终端（默认嵌入网页右侧面板）、互斥与未知状态处理；跨设备、Runner 与会话交接仍为设计草案。设计与验收文档见下方导航。

界面采用「左侧会话管理 + 右侧工作区」：按项目折叠会话，支持搜索、收藏、隐藏和会话选项；右侧切换终端与历史。侧栏可收起，窄屏使用导航抽屉。产品边界见 [PRODUCT.md](PRODUCT.md)，界面约定见 [DESIGN.md](DESIGN.md)。

## 产品模型

会话属于仓库，机器和 Agent 是可以更换的执行者。用户关注任务进展与下一位执行者，平台负责恢复对应代码和上下文。

```text
仓库 Repository
├── 任务 Task → Issue / PR
├── 会话 Session → 关联任务、协作消息、历史
│   ├── 执行 Run 1：电脑 A / Claude Code
│   ├── 执行 Run 2：电脑 B / Codex
│   └── 检查点 Checkpoint → 代码版本 + 会话同步位置
├── 各设备上的工作区 Workspace
└── 项目文档与共享记忆 Memory
```

同一会话可以被多个客户端查看，但同一时间只有一个有效执行者。更换 Agent 时延续平台会话，分别建立各 Agent 的原生会话。

## 快速开始（M1.0 本地会话管理）

构建单二进制并启动本地服务（只监听 `127.0.0.1`）：

```powershell
go build -o bin\agentrepo.exe .\cmd\agentrepo

.\bin\agentrepo.exe --port 7433 `
  --data-dir "$env:USERPROFILE\.agentrepo" `
  --codex-home "$env:USERPROFILE\.codex" `
  --claude-home "$env:USERPROFILE\.claude"
```

如果 PATH 中的 `codex` / `claude` 是 npm 的 `.cmd` / `.ps1` 包装器，需要显式指定可直接执行的入口（下面的路径以本机实际安装位置为准）：

```powershell
.\bin\agentrepo.exe --port 7433 `
  --data-dir "$env:USERPROFILE\.agentrepo" `
  --codex-home "$env:USERPROFILE\.codex" --claude-home "$env:USERPROFILE\.claude" `
  --codex-bin "D:\InstallPath\nodejs\node_modules\@openai\codex\bin\codex.js" `
  --claude-bin "D:\InstallPath\nodejs\node_modules\@anthropic-ai\claude-code\bin\claude.exe"
```

服务启动后会在终端打印回环地址（例如 `http://127.0.0.1:7433`），用浏览器打开即可。`--port 0` 会随机选端口；`--data-dir` 保存管理属性与终端启动登记，默认 `~/.agentrepo`。

**终端默认在网页中运行。** 继续或新建会话时不会弹出原生控制台窗口：终端直接嵌入右侧面板，输入、Ctrl+C、尺寸与重放都在网页完成。Worker 的诊断写入 `<data-dir>/logs/<id>.log`，启动失败可据此排查。如果确实需要可见的原生窗口（例如在原生 CLI 里完成首次登录），加 `--native-terminal`：每个会话会额外打开一个原生控制台，网页与原生窗口共享同一个 PTY 与同一个 Agent 进程。旧参数 `--hidden-terminal` 仍被接受，但已弃用——隐藏现在是默认行为，无需再传。

`--codex-bin` / `--claude-bin` 用于指定真实 Agent 入口；当 PATH 里是 npm 的 `.cmd` / `.ps1` 包装器时必须显式指定（路径以本机实际安装位置为准）。

**安全边界（必须遵守）**：本服务只监听 `127.0.0.1`，**没有登录认证，是单用户本机工具**。它不是多用户服务，也不提供任何远程访问能力。**不得通过反向代理（Nginx、Caddy、frp、Tailscale Funnel 等）或任何其他方式把它暴露到网络**；一旦可从其他机器访问，任何能连上该端口的人都能读取本机会话历史、启动原生 Agent 并操作终端。需要远程访问时，M1.0 不支持，请等待后续带认证与权限的版本。

Web 资源已随 `web/dist` 提交；只有修改 `web/src` 时才需要重新构建：

```powershell
cd web
npm install --prefer-offline --no-audit --no-fund
npm run build
cd ..
```

测试与验收：

```powershell
go test ./...
go vet ./...
go build ./...
cd web
npx playwright test
npx playwright test tests/acceptance.spec.ts
```

端到端测试使用合成原生目录与 PTY 回显假 Agent，不调用模型；服务以默认的隐藏终端模式启动，测试不会在桌面上弹出原生终端窗口。`--native-terminal` 是唯一的可见原生窗口开关，网页终端始终是默认界面。测试不能替代真实 Codex / Claude 验收，见[端到端验收包](docs/acceptance-m1.0.md)。

## 文档导航

| 文档 | 阅读目的 |
| --- | --- |
| [产品需求](docs/requirements.md) | 目标、领域对象、功能范围、约束与验收场景 |
| [总体架构](docs/architecture.md) | 控制层、设备执行层、持久化及交接流程 |
| [技术栈选择](docs/technology-stack.md) | 推荐组件、替代方案、版本边界和实施前验证门槛 |
| [Agent 接入研究](docs/research/agent-integration.md) | 官方接口、认证边界、原生恢复与跨平台限制 |
| [开源实现参考](docs/research/open-source-reference.md) | 固定源码提交的实现核对，以及对 Go 架构的具体借鉴 |
| [里程碑](docs/milestones.md) | M1—M4 的交付范围、依赖和退出条件 |
| [本地会话管理使用说明](docs/local-session-management.md) | 继续/新建会话、启动状态、互斥与 `unknown` 确认 |
| [网页实时终端协议](docs/local-terminal-protocol.md) | 浏览器只读查看原生终端的通道、帧格式、重放与背压 |
| [原生记录告警分类](docs/native-warnings.md) | 损坏、截断、不支持、超大与无效 ID 的告警与只读行为 |
| [M1.0 端到端验收包](docs/acceptance-m1.0.md) | 自动化验收场景，以及真实 Codex / Claude 的保存、退出、恢复、继续清单 |
| [工作区一致性方案](docs/workspace-consistency.md) | Git 托管、会话分支、检查点及恢复协议 |

## 交付顺序

| 阶段 | 目标 |
| --- | --- |
| M1 | 同 Agent 会话统一管理与跨设备独占运行 |
| M2 | 会话工作区检查点与跨设备恢复 |
| M3 | 不同 Agent 之间的会话交接 |
| M4a | 基于仓库的协作任务分派与结果反馈 |
| M4b | 项目文档知识与跨会话共享记忆 |

M1.0 的本地会话管理已实现（见上方快速开始）；M2–M4 仍为设计草案。阶段完成以[里程碑中的退出条件](docs/milestones.md)为准。

## 推荐技术基线

Go 控制服务与 Go Runner、React / TypeScript / Vite 网页端、net/http / chi、PostgreSQL / pgx / sqlc、服务器持久磁盘与原生 Git CLI。Runner 主动连接控制服务器，通过结构化协议调用本机 Agent；首版保持单控制实例。Go 作为主语言，以维护者熟悉的技术为基础；只有明确需要 TS SDK 特有能力时再评估小型桥接进程。

该基线尚未安装或验证。Agent 接入尤其需要先通过技术验证：当前 Codex app-server 官方文档仍有实验性及生产支持限制，同 Agent 的跨设备恢复也不能仅凭存在 resume 接口认定可用。详见[技术栈选择](docs/technology-stack.md)。

## 当前设计方向

- Git 托管平台保存已上传的代码版本；平台记录每个检查点对应的确切 commit SHA。
- 平台管理仓库、会话、执行权、交接和上下文；设备 Runner 执行本地恢复和 Agent 启停。
- 每个独立修改代码的会话使用隔离工作区，并行任务通过分支和 PR 汇合。
- 接手恢复到指定检查点；更新默认分支是独立操作。
- 原始会话历史、任务协作消息和共享记忆分别管理，保留来源引用。

M2 的 WIP 提交方案仍是建议：它保证纳入范围的代码内容可恢复，但改变原 HEAD 和暂存划分。如果首版要求完整恢复原 HEAD、暂存区和未暂存状态，应采用更完整的 Git 快照模型。详见[待确认项](docs/workspace-consistency.md#待确认项)。

## 第一条完整验收链路

电脑 A 的 Claude Code 在会话工作区完成部分修改，平台成功保存代码与上下文检查点，并确认源执行停止。随后电脑 A 下线。用户在电脑 B 选择同一仓库和会话，使用 Codex 恢复检查点、回查历史、继续实现与测试，最终关联原任务的 PR。

该链路是 M1—M3 累积验收目标，不代表 M1 单独具备全部能力。源设备突然失联且无法确认旧执行停止时，平台阻止自动启动第二个执行者。
