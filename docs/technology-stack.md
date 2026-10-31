# 技术栈选择

状态：v2 已决基线。整理日期：2026-10-31。

M1.0 的本机会话与共享 PTY 已经交付。Hub、SQLite、检查点和跨设备恢复从 M1.5 开始按本基线实现。产品约束见 [需求](requirements.md)，决定见 [已决事项](decisions.md)。

## 选型结论

采用 **一个 Go 1.25+ 程序、React / TypeScript 网页、SQLite、本地内容寻址目录、系统 Git CLI**。个人使用、两三台设备、一个写数据库的 Hub 进程。

| 层次 | 选择 | 阶段 | 原因 |
| --- | --- | --- | --- |
| 语言与运行时 | Go 1.25+；网页 TypeScript strict | M1.0 起 | 控制与设备端同一种语言，交付单个二进制 |
| 工程管理 | Go Modules；网页使用 pnpm | M1.5 | 单仓。协议类型从 Go 结构体生成或与之同步 |
| 进程模式 | `local` / `hub` / `runner` | M1.5 | 单机即 `local`；多设备时一台跑 Hub，其余跑 Runner |
| 网页 | React 19、Vite、React Router、TanStack Query | M1.0 起 | 浏览器观看会话和 PTY；首版不用独立桌面壳 |
| HTTP | `net/http` + chi v5 | M1.5 | 标准 handler、中间件和流式响应 |
| 协议 | Go 结构体定义 REST、WSS 与 SSE 消息 | M1.5 | 单人维护。需要时生成 TypeScript，不再平行维护第二份 schema |
| 元数据 | SQLite，WAL，`busy_timeout`，FTS5 | M1.5 | 单写者事务足够保存执行权、事件序号和记忆 |
| SQLite 驱动 | `modernc.org/sqlite`（纯 Go，无需 CGO） | M1.5 | 与单二进制一致，并提供 FTS5 |
| 会话文件 | Hub 旁的内容寻址目录，SHA-256 | M1.5 | 原生包和附件。经 HTTP 分片进出，不经 Runner 直写 |
| 设备通道 | Runner 主动 WSS，`coder/websocket` | M1.5 | 设备不开放入站端口 |
| 浏览器通道 | REST + SSE 处理状态；WebSocket 转发 PTY 字节 | M1.0 起有 PTY；M1.5 经 Hub 转发 | SSE 负责可补读事件，PTY 需要双向字节 |
| 本机执行 | PTY + 进程树监督 | M1.0 已交付 PTY | Unix 进程组，Windows Job Object。Unix PTY 使用 `creack/pty`，Windows 使用 ConPTY |
| Agent | 交互式 CLI。Watcher 读原生 JSONL | M1.0 起 | 与原生窗口、网页共用一个进程 |
| Git | 系统 Git CLI，`git stash create`，隐藏引用 | M1.5 | 不改 HEAD 与 index，不推 `refs/heads` |
| 记忆检索 | SQLite FTS5 | M3 | 先全文和来源。向量检索排在 M3 之后 |
| 测试与日志 | `go test`、`httptest`、`log/slog`；网页 Vitest / Playwright | M1.5 | 集成测试使用真实 SQLite 文件 |
| 部署 | 一个二进制加一个数据目录 | M1.5 | 数据目录中有 SQLite 文件和 blob。HTTPS 用已有的 Tailscale 或反代 |

初始化时锁定 Go 1.25 系列中实际使用的维护版本，以及上表库的具体版本。下限是 Go 1.25，不把文档写成必须 Go 1.27。Node.js 只用于构建网页和将来可能的 SDK 桥接，不是 Hub 或 Runner 的运行前提。

## 不采用

下列项目曾出现在上一版基线或调研建议中。v2 不把它们放进实施范围。

| 项目 | 理由 |
| --- | --- |
| PostgreSQL、pgx、sqlc、goose | 一个 Hub 进程、一个写者。SQLite 的事务和条件更新够用，不必再运维数据库服务和查询生成链 |
| 独立 Outbox、Redis、RabbitMQ、Kafka | 状态与事件写在同一个 SQLite 事务，按序号补发 |
| Docker Compose、Caddy | 没有多容器边界。证书和内网由使用者现有的 Tailscale 或反代处理 |
| OpenAPI 与 JSON Schema 两套代码生成 | 协议源是 Go 结构体。双重生成适合多团队契约，不适合当前仓库 |
| 以 `codex app-server --stdio` 或 `claude -p` stream-json 替换 PTY | 会失去原生窗口与网页共享的 TUI。app-server 官方仍标实验性。研究记录保留在 [接入研究](research/agent-integration.md)，需要 TS SDK 特有能力时再单独立项 |
| 会话间消息总线和委派状态机 | M3 用任务看板关联会话、分支和 PR |
| 每台设备一个数据库，或 Runner 直接打开 Hub 的库文件 | 执行权只能有一个写者。Runner 走 Hub API |

主语言仍是 Go。全 TypeScript 的控制服务不作为方案。官方 TS SDK 若在 PTY 路线之外仍有无法替代的能力，再增加由 Runner 监督的小型桥接，而不是把 Runner 改写成 Node 程序。

## 主语言与网页

Go 负责 Hub、Runner、Git 调用、PTY 和 JSONL 解析。网页负责仓库、会话、检查点和终端视图。类型从 `internal/protocol` 的结构体生成到 `web/`，或在同一次修改里同步手写类型并加契约测试。运行时校验在 Hub 入口做，不能只依赖前端类型。

首版网页由 Go 进程提供静态资源。路由用 React Router，服务端状态用 TanStack Query。SSR 和应用商店分发不在 M1.5 的范围内。

## SQLite

Hub 启动时设置：

- `journal_mode=WAL`
- `busy_timeout=5000`
- `foreign_keys=ON`
- `synchronous=NORMAL`

迁移用嵌入二进制的 SQL 文件，由 Hub 启动时写入 `schema_migrations`。只有 Hub 进程会迁移，不存在多个副本同时改 schema。查询写在 Go 里，靠近调用它的事务。执行权更新使用预期 `owner_version` 的条件更新，事务在写完事件行后结束。

FTS5 索引已确认记忆和需要全文查找的会话标题。中文与代码标识符混排时，先用 Unicode61，效果以仓库内样本为准，见 [待决 Q7](decisions.md)。开启端到端加密后，记忆正文不进 FTS5。

集成测试打开真实的 SQLite 文件，覆盖条件更新、WAL 和 `busy_timeout`。不用另一个数据库的锁语义来代替。

## PTY、Watcher 与进程

交互路径是 PTY。Watcher 只负责磁盘上的 JSONL：等到一行完整后推进偏移，把增量交给 Runner 上传。解析失败的行原样保留并报告，不丢弃后宣称同步完成。

Unix 上 `creack/pty` 创建 PTY，子进程放入新的进程组，停止时向整组发信号并等待退出。Windows 上 ConPTY 提供同一套字节流，Job Object 收束进程树，包括关闭时终止。两种实现分开验证。`.cmd` 包装器的退出不等于包装器拉起的 CLI 已退出。

Runner 在本地按 `run_id` 记录启动状态、`owner_version`、`launch_id` 和已上传偏移，使用原子替换的元数据文件。日志尾部不完整时截到上一条完整记录。启动是否成功未知时先核查本机进程和 Hub 上的 Run，不因为应答丢失再启动一次。

Agent 适配器声明自己是否支持 probe、启动、resume、中断、停止证据、JSONL 路径和伴随文件。不支持的能力返回明确状态。resume 接口存在，只说明可以尝试，跨设备是否成功以恢复记录为准。

CLI 版本写在检查点和原生链节点上。同一大版本内的小版本允许 resume。失败则在 M2 起改用交接包，并记录 `break_reason`。

## 通信

设备协议至少一次投递，消费侧按 `message_id` 去重。业务应答在 SQLite 提交之后返回；执行结果另报已执行、失败或未知。未知时查询 `run_id`，不把超时当成失败后立刻重做。

浏览器 SSE 保存 `Last-Event-ID`，服务端用事件表补读。超出保留期时要求客户端按当前会话状态重同步，并标明出现了空隙。保留期见 [待决 Q1](decisions.md)。

PTY 输入在 Runner 上核对 `input_lock_version`，Hub 转发前先丢掉明显过期的帧，避免把已接管的按键送到进程。

## 执行权

会话行保存 `owner_device_id`、`active_run_id` 和 `owner_version`。条件更新失败表示版本已变，调用方重新读取状态。SQLite 的锁随事务结束，不代替进程监督，也不代替 Force Takeover 的用户确认。

实现保留 `PREPARING`、`RUNNING`、`UNKNOWN`、`SUPERSEDED`。界面在 `UNKNOWN` 时给出 Force Takeover，而不是第二个“启动”按钮。

## 会话文件与 Git

blob 目录按 SHA-256 分层。写入用临时文件，校验后再换到最终路径。清单写入 SQLite 成功，检查点才可以是 READY。哈希已存在的对象可以复用。上传中断留下的临时文件可按上传 ID 清理。

备份对象是 SQLite 文件、blob 目录，以及远程上仍在保留期内的 `refs/agentrepo/` 引用。只复制数据库而不复制 blob，恢复出来的检查点不能标为可读。

Git 的调用方式、排除清单和恢复命令见 [工作区一致性方案](workspace-consistency.md) 与 [检查点](checkpoint.md)。

## 记忆

M3 的记忆表保存正文、来源会话、检查点、时间和确认状态。FTS5 只索引已确认条目。内容哈希用于去重，不表示结论正确。Agent 工具写入的默认状态是待确认。

MCP 由本机 Runner 监听，转调 Hub。它不是第二份记忆数据库。平台不把外部 MCP Memory Service 当作事实来源；若将来连接，来源和确认状态仍要映射到本表。

## 部署、认证与日志

Hub 的数据目录由使用者指定。`local` 默认绑定 loopback。对其他设备暴露时，监听地址应是使用者自己的网络，例如 Tailscale。证书不由本项目内置的反代发放。

单用户。浏览器使用服务端会话和 HttpOnly cookie。设备配对签发可撤销凭据，上传接口把凭据限制在被授权的 `session_key`。WebSocket 校验来源和身份。

`log/slog` 输出诊断。对话正文留在会话存储里，不写入默认日志。

## 验证门槛

| 门槛 | 证据 | 未通过时 |
| --- | --- | --- |
| 工具链 | 锁定的 Go 1.25+ 可以构建 `local`、`hub`、`runner`；网页可以构建 | 调整版本后再宣称基线可用 |
| 共享 PTY | 原生窗口与网页看到同一画面；抢占后旧客户端的输入无效 | 不能把 M1.0 小修标为完成 |
| 仓库身份 | 同一远程、不同 worktree 合成一个仓库；无远程时标明仅本机 | 继续按 cwd 展示视为未完成小修 |
| 检查点 | stash 对象不改动采集前的 HEAD 与 index；目标 worktree 的 status 与 index 与采集时一致 | 不能标 READY |
| 同 Agent 恢复 | 单机两个目录先通过，再跨设备。resume 的原生 ID 与链一致 | M1.5 不完成 |
| 失联 | 心跳超时不启动第二个 Run；Force Takeover 后旧设备不能发布 | 补齐版本校验和进程终止 |
| 退路 | M2 中 resume 失败会留下交接包字节和新的 `native_session_id`，界面区分两种模式 | 不能把空会话记为成功 |
| 脱敏 | 含令牌的 JSONL 上传副本中不再有该令牌；本机原文件仍在 | 阻止该检查点 READY |

`go test` 与 race detector 覆盖状态转换和条件更新。Playwright 覆盖网页上的保存、恢复和输入抢占。真实双设备与真实 CLI 单独记录，假适配器的测试不代替它们。

调研阶段的只读核对仍放在 [接入研究](research/agent-integration.md)。那些笔记里的“尚未运行恢复”描述的是当时的核对范围；M1.0 产品能力以 [里程碑](milestones.md) 为准。
