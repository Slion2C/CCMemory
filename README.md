# AgentRepo

以仓库为中心，统一管理多设备上的代码工作区、Agent 和会话，让开发工作能够跨设备、跨 Agent 持续推进。仓库名 CCMemory，产品名 AgentRepo。

## v2 修订说明

本版按已确认的修订收束设计，决定与理由见 [已决事项](docs/decisions.md)。主要改动：

- 交互定为托管 PTY：本机原生终端窗口与网页共享同一 PTY；后台 Watcher 增量读取原生 JSONL。`codex app-server --stdio` 与 `claude -p` 的 stream-json 只留在调研中，不作为实施路线。
- 运行形态改为单一 Go 程序的 `local` / `hub` / `runner` 三种模式。元数据用 SQLite（WAL、`busy_timeout`、FTS5），大文件用本地内容寻址目录。
- 仓库身份改为规范化的 Git 远程 URL；同一克隆的多个 worktree 用 `git rev-parse --git-common-dir` 归并。
- 最小可恢复单元是检查点：Git 快照 + 原生会话包 + JSONL 字节偏移。保存检查点与在另一台设备恢复是两个独立操作。
- 源设备失联时不自动接管。用户可 Force Takeover，并用递增的 `owner_version` 隔离旧设备。
- 里程碑调整为 M1.0、M1.5、M2、M3。

## 产品模型

会话属于仓库，机器和 Agent 是可以更换的执行者。用户关注任务进展与下一位执行者，平台负责恢复对应代码和上下文。

```text
仓库 Repository（规范化远程 URL）
├── 工作区 Workspace（某设备上的 worktree；问答会话可以没有）
├── 任务 Task → 看板卡片、关联会话、分支与 PR
├── 会话 Session
│   ├── 原生会话链：按 Agent 类型各保留一条（Claude、Codex）
│   ├── 执行 Run：某设备、某次 Agent 执行、一个 owner_version
│   │   └── launchId：该 Run 内的一次 PTY 进程启动
│   └── 检查点 Checkpoint → Git 快照 + 原生会话包 + JSONL 偏移
└── 共享记忆 Memory（Hub SQLite / FTS5）
```

同一会话可以被多个客户端观看。同一时间只有一个设备持有执行权，该设备上只有一个客户端持有输入锁。更换 Agent 时平台会话保持不变，按 Agent 类型延续各自的原生会话链。

## 文档导航

| 文档 | 阅读目的 |
| --- | --- |
| [产品需求](docs/requirements.md) | 目标、领域对象、功能范围、约束与验收场景 |
| [总体架构](docs/architecture.md) | 三种运行模式、PTY 与 Watcher、执行权与输入锁、发布/订阅 |
| [技术栈选择](docs/technology-stack.md) | 已决组件、不采用项、版本基线与验证门槛 |
| [检查点](docs/checkpoint.md) | 检查点格式、保存与恢复、Force Takeover、孤立备份 |
| [工作区一致性方案](docs/workspace-consistency.md) | 仓库身份、worktree 生命周期、Git 快照与恢复 |
| [已决与待决](docs/decisions.md) | 已确认决定及理由，以及仍开放的事项 |
| [里程碑](docs/milestones.md) | M1.0、M1.5、M2、M3 的交付范围与退出条件 |
| [Agent 接入研究](docs/research/agent-integration.md) | 官方接口与认证边界；与 v2 冲突处已加注 |
| [开源实现参考](docs/research/open-source-reference.md) | 固定源码提交的实现核对；与 v2 冲突处已加注 |

设计文档都在 `docs/` 下。调研文档保留原文，只在与本版决定冲突的位置加注。

## 交付顺序

| 阶段 | 目标 | 状态 |
| --- | --- | --- |
| M1.0 | 本机会话管理与共享 PTY；聚合键改为远程 URL + worktree | 已交付，含小修 |
| M1.5 | 同 Agent 跨设备检查点恢复，含运行锁与 Force Takeover | 下一阶段 |
| M2 | Claude Code 与 Codex 的交接包，并作为原生 resume 失败的兜底 | 依赖 M1.5 |
| M3 | 仓库共享记忆，以及关联会话、worktree 与 PR 的轻量任务看板 | 依赖 M2 |

阶段完成以 [里程碑中的退出条件](docs/milestones.md) 为准。向量检索，以及 Gemini CLI、OpenCode、Cursor 等更多 Agent，排在 M3 之后再考虑。

## 技术基线

单一 Go 1.25+ 程序，三种模式共用领域模型与网页前端：

| 模式 | 职责 |
| --- | --- |
| `local`（默认） | 内嵌 Hub 与本机 Runner，适合单机 |
| `hub` | 中心节点：SQLite 与内容寻址目录，不在本机启动 Agent |
| `runner` | 设备端，经 WSS 连接 Hub，负责 PTY、进程监督与 JSONL 上传 |

网页端为 React / TypeScript / Vite。设备 Runner 主动连接 Hub。Git 使用系统 Git CLI。Go 是主语言；只有明确需要官方 TypeScript SDK 的特有能力时，再评估小型桥接进程。

组件取舍、明确不采用的项目和验证门槛见 [技术栈选择](docs/technology-stack.md)。

## 当前设计方向

- 代码快照放在 Git 的隐藏引用 `refs/agentrepo/checkpoints/<session_key>/<checkpoint_id>`，由 `git stash create`（或临时 `GIT_INDEX_FILE`）生成，不改动 HEAD 和暂存区，不推送 `refs/heads`。
- Hub 保存会话、执行权、检查点清单、脱敏后的原生会话包和记忆。Runner 经 Hub API 上传和下载，不直接打开 Hub 的数据库或文件目录。
- 问答会话可以不建 worktree。会改代码的会话使用隔离 worktree，并有创建与回收规则。
- 接手恢复到选定检查点。合并或变基到默认分支是独立操作。
- 原始会话历史、交接包和共享记忆分开存放。交接包持久化当时实际发送的版本。
- 平台不托管模型 API Key。Git 凭据和 Agent 登录留在设备上。

## 验收链路

M1.5 的闭环：电脑 A 上的 Agent 改到一半，用户合盖离开。平台上已有该会话最近一次 READY 检查点。用户在电脑 B 执行 Force Takeover，从该检查点恢复代码和同一个 Agent 的原生会话，然后继续。先在单机的两个目录或两个 worktree 上跑通，再做跨设备。

M2 在这条链路上增加更换 Agent：恢复代码后，用确定性交接包开启另一种 Agent 的原生会话。源设备与目标设备不需要同时在线。
