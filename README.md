# AgentRepo

以仓库为中心，统一管理多设备上的代码工作区、Agent 和会话，让开发工作能够跨设备、跨 Agent 持续推进。

当前可运行的是本地会话管理：读取本机 Codex / Claude Code 会话，在网页中搜索、查看历史，并继续或新建会话（网页终端与 Agent 共享同一个 PTY）。Hub / Runner 多设备连接、内容存储与原生状态导出恢复已有实现，完整跨设备交接仍在推进。产品边界见 [PRODUCT.md](PRODUCT.md)，界面约定见 [DESIGN.md](DESIGN.md)。

## 产品模型

以下为目标产品模型；当前已实现本机执行互斥，跨设备运行权与交接协调仍在规划和实现中。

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

## 架构

单个 Go 二进制，内嵌 React 前端，按子命令运行：

| 模式 | 职责 |
| --- | --- |
| `local`（默认） | 扫描本机原生会话目录，提供网页、HTTP API 与网页终端；只监听 `127.0.0.1` |
| `hub` | 多设备控制服务：管理员登录、设备配对、仓库身份、内容寻址存储 |
| `runner` | 设备端，主动连接 Hub，上报会话与工作区 |
| `verify` | 离线校验已停止 Hub 的数据库引用与内容文件 |

每次启动会话由独立 Worker 进程驱动一个 PTY 和一个 Agent 进程，关闭网页不会结束 Agent。当前包职责与文件布局见[目录结构](docs/directory-structure.md)，目标架构（交接协调、协作、知识记忆等）见[总体架构](docs/architecture.md)。

跨设备 Runner 的用户级安装、自启与安全停止说明见 [Runner 安装与生命周期](docs/runner-installation.md)。三平台配套工具尚待实机验收，不会自动修改本机自启或 Tailscale 设置。

使用过 PR #72 候选版本的 Hub 数据库，升级前请执行 [PR #72 候选库离线迁移](docs/m1.1/pr72-offline-migration.md)。

## 快速开始

需安装 Go、Node.js/npm 和 GNU Make；Windows 下 Makefile 还需 Bash 环境（如 Git Bash）。首次构建先安装依赖：

```powershell
make deps                      # 安装 Go 与前端依赖
make build                     # 构建前端与 bin/agentrepo.exe
.\bin\agentrepo.exe --port 7433
make check                     # go vet + go test + Playwright（默认使用本机 Chrome）
```

`local` 模式没有登录认证，**不得通过反向代理或任何方式暴露到网络**。PATH 中的 `codex` / `claude` 是 npm 包装器时，用 `--codex-bin` / `--claude-bin` 指定可执行入口；完整参数见 `agentrepo --help`。

多设备或手机访问请使用 [Tailscale 部署说明](docs/deployment.md)：支持云服务器共享 Hub，或电脑同机 Hub + Runner（不需要每位用户拥有云服务器或公网 IP）。配套 Linux 服务和一致性备份流程尚待真实主机验收；不得暴露 `local` 模式，部署完成不等于跨设备原生恢复已验证。

认证升级、同机 Serve 信任、访问令牌撤销与显式仓库授权见 [Hub 认证安全](docs/authentication-security.md)。升级会作废旧网页登录与旧访问令牌，需重新登录和签发；设备令牌不受影响。当前安全改动及管理界面仍待构建和实际回归，不代表已完成安全验收。

## 计划历程

| 里程碑 | 用户获得的能力 | 进展 |
| --- | --- | --- |
| M1.0 本地会话管理 | 一个入口查找本机会话，网页与原生终端操作同一进程 | 已实现，自动化验收通过；真实 Agent 验收待执行 |
| M1.1 多设备统一管理 | 查看不同设备的会话，停止源执行后换设备继续 | 进行中：Hub 认证与设备配对、仓库身份、内容存储、Claude 原生状态导出恢复已实现；运行权与跨设备接力未完成 |
| M1.2 第二种 Agent | Codex、Claude 分别完成同 Agent 跨设备接力 | 进行中：Codex 原生状态适配已实现，跨设备验收待完成 |
| M2 工作区一致 | 携带代码和上下文换设备，知道最后同步到哪里 | 规划 |
| M3 跨 Agent 交接 | 同一任务切换 Agent，并能回查交接依据 | 规划 |
| M4a 任务协作 | 分派、跟踪、验收多个会话的工作 | 规划 |
| M4b 知识记忆 | 新会话中查到有来源的项目知识和已确认结论 | 规划 |

发布切片（R01–R13）、依赖与顺序见[里程碑](docs/milestones.md)，任务与验收说明见[需求待办](docs/requirements.md)。

## 发布与版本信息

六平台发布构建、SHA-256 校验和、手动 draft Release 及版本查询见 [发布说明](docs/releasing.md)。全局版本入口为 `agentrepo --version` 或 `agentrepo --version --json`，不会启动 Hub/Runner。发布工具和 CI 本次尚未执行验收，不代表已有可下载发行包。

## 文档目录

```text
docs/
├── requirements.md          需求待办：领域对象、切片任务、约束与验收
├── milestones.md            里程碑与发布切片：总览、依赖与交付顺序
├── releasing.md             六平台发布、版本信息、校验和与手动 draft Release
├── architecture.md          总体架构：控制层、设备执行层、持久化与交接流程
├── runner-installation.md   Runner 用户级安装、自启、安全停止与卸载
├── technology-stack.md      技术栈选择：推荐组件、替代方案与验证门槛
├── directory-structure.md   目录结构：仓库目录、Go 包职责与运行时数据目录
├── deployment.md            Tailscale 部署、Linux Hub 与一致性备份恢复（待实机验收）
├── authentication-security.md Hub 认证、令牌撤销、仓库授权与升级迁移（待回归）
├── adr/                     架构决策记录
│   ├── 0001-first-agent-combination.md   首个 Agent 组合（Claude Code）与认证就绪探针
│   └── 0002-codex-native-state.md        Codex 原生会话与历史基底链恢复
├── m1.1/
│   └── repository-identity.md            跨设备仓库身份（#20）
├── research/                外部方案调研
│   ├── agent-integration.md              Agent 接入技术核对
│   ├── hapi-implementation.md            HAPI 实现方式核对
│   ├── happier-implementation.md         Happier 实现参考
│   └── open-source-reference.md          开源实现参考与 Go 落地建议
└── agents/                  供 AI Agent 使用的协作约定
    ├── issue-tracker.md                  Issue 跟踪（GitHub）
    ├── triage-labels.md                  分诊标签
    └── domain.md                         领域文档使用方式
```
