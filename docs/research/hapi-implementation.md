# HAPI 实现方式核对

核对日期：2026-10-28。状态：上游源码研究，未运行 HAPI、安装依赖、调用模型或验证发布版本。

> **v2 注记（2026-10-31）**：本文对 HAPI 源码的描述保持原样。文中建议 AgentRepo 使用 PostgreSQL、按 M1–M4 划分里程碑，以及把 app-server 当作运行方式，均已取消，以 [已决事项](../decisions.md) 和 [里程碑](../milestones.md) 为准。SQLite、Hub / Runner 分工和停止失败时保留归属，仍然值得对照。

源码固定于 [`64f464190fecace26d74228c8e9dc4cbbdc464d3`](https://github.com/tiann/hapi/tree/64f464190fecace26d74228c8e9dc4cbbdc464d3)。下文链接均指向该提交，不能直接推导为已发布版本能力。

## 结论

HAPI 最值得借鉴的是 **Hub / Runner / Agent 适配器分工、远程控制协议、消息投递状态，以及执行进程生命周期管理**。

它的主要路径是：Agent 运行在某台机器，本地 CLI / Runner 连接 Hub，用户通过网页或终端访问和控制。
当前核对的 resume 路径仍绑定原机器或原主机，不构成 AgentRepo 所需的“搬移原生状态和代码检查点到另一台设备执行”。
后者需要 AgentRepo 自己实现并验收，不能因为网页可以在另一台设备打开，就认定执行已迁移。
依据见下文“恢复与机器归属”。

## 组件边界

| 组件 | 已核对实现 | AgentRepo 可借鉴内容 |
| --- | --- | --- |
| Hub | HTTP API、Socket.IO 接入、SSE 更新和 SQLite 状态保存 | 控制层负责目录、持久状态和路由，Agent 留在设备运行 |
| Runner | 设备侧后台管理、启动与停止会话、本机控制服务 | Go Runner 统一监督本机执行，分离设备连接和 Agent 适配 |
| Agent CLI 包装层 | 将原生会话、权限、消息和生命周期映射到平台协议 | 平台 Session ID 与 Agent 原生 ID 分开，按能力暴露功能 |
| Web / 原生客户端 | 经 Hub REST 获取与修改状态，经 SSE 接收更新 | 用户界面不直接依赖设备上的 Agent 私有协议 |

Hub 职责与持久化在 [Hub README](https://github.com/tiann/hapi/blob/64f464190fecace26d74228c8e9dc4cbbdc464d3/hub/README.md#L3-L12) 中说明；本机控制服务提供 spawn / stop API，并仅监听 loopback，见 [controlServer.ts](https://github.com/tiann/hapi/blob/64f464190fecace26d74228c8e9dc4cbbdc464d3/cli/src/runner/controlServer.ts#L87-L110)、[监听配置](https://github.com/tiann/hapi/blob/64f464190fecace26d74228c8e9dc4cbbdc464d3/cli/src/runner/controlServer.ts#L194-L205)。

## 状态、会话消息与文件存储

Hub 的 `Store` 直接使用 `bun:sqlite`，开启 WAL；不是把所有会话写进代码 Git 仓库。
会话表保存机器关联、metadata / agent state 及其版本、active 和序号等；消息表保存 session_id、内容、seq、local_id、invoked_at 和 delivery_state。
同会话的非空 local_id 有唯一索引，可用于抵御重复消息插入。
来源：[数据库初始化](https://github.com/tiann/hapi/blob/64f464190fecace26d74228c8e9dc4cbbdc464d3/hub/src/store/index.ts#L85-L122)、[核心表结构](https://github.com/tiann/hapi/blob/64f464190fecace26d74228c8e9dc4cbbdc464d3/hub/src/store/index.ts#L403-L459)。

文件并非全部集中在 Hub：

- 普通会话上传由 Hub 转发 session RPC，设备侧上传处理器在本机 blobs 目录创建会话临时目录并写文件。
- Scratchlist 附件单独保存于 Hub 的 `HAPI_HOME/scratchlist-attachments`，返回可引用的路径元数据。
- 因而“Hub 已有聊天消息”不能证明目标机器已有原生会话或其全部附件。

来源：[上传 RPC](https://github.com/tiann/hapi/blob/64f464190fecace26d74228c8e9dc4cbbdc464d3/hub/src/sync/rpcGateway.ts#L429-L435)、[设备文件目录](https://github.com/tiann/hapi/blob/64f464190fecace26d74228c8e9dc4cbbdc464d3/cli/src/modules/common/handlers/uploads.ts#L89-L106)、[写入文件](https://github.com/tiann/hapi/blob/64f464190fecace26d74228c8e9dc4cbbdc464d3/cli/src/modules/common/handlers/uploads.ts#L203-L247)、[Hub 附件存储](https://github.com/tiann/hapi/blob/64f464190fecace26d74228c8e9dc4cbbdc464d3/hub/src/scratchlistAttachments/storage.ts#L28-L78)。

对 AgentRepo 的建议：保留既定 PostgreSQL 选择，不因上游使用 SQLite 而更换；借鉴 local_id、版本和投递状态模型。
原生快照和附件应有统一清单、校验与上传完成状态；不要依赖执行设备的本地上传目录作为跨设备恢复唯一来源。

> **v2 注记**：上一则建议中的 PostgreSQL 已不采用。元数据改为 Hub 上的 SQLite（[D17](../decisions.md)）。这是本项目自己的决定，不是把 Hub 换成 bun:sqlite。local_id、版本、投递状态，以及“设备本地目录不能充当唯一跨设备来源”仍然有效。原生包经 Hub API 上传。

## 通信与可靠性

| 通道 | 实际实现 | 边界 |
| --- | --- | --- |
| CLI ↔ Hub | Socket.IO，CLI namespace 与 terminal namespace 分离 | 不等于原生 WebSocket，Go 无须为兼容上游复制其传输栈 |
| Hub → 设备 RPC | 按 session / machine 前缀注册方法，经 socket ack 返回结果 | 网络超时不证明设备操作未发生 |
| Web / native → Hub | REST；更新通过 `/events` SSE | SSE 用于实时刷新，不作为唯一持久事实来源 |
| Runner 本机控制 | loopback HTTP | 本机启动、停止等管理入口与公网通道分开 |

来源：[Socket.IO server](https://github.com/tiann/hapi/blob/64f464190fecace26d74228c8e9dc4cbbdc464d3/hub/src/socket/server.ts#L1-L17)、[组件通道约束](https://github.com/tiann/hapi/blob/64f464190fecace26d74228c8e9dc4cbbdc464d3/AGENTS.md#L36-L39)、[RPC 注册与重连](https://github.com/tiann/hapi/blob/64f464190fecace26d74228c8e9dc4cbbdc464d3/cli/src/api/rpc/RpcHandlerManager.ts#L29-L73)、[RPC 调用](https://github.com/tiann/hapi/blob/64f464190fecace26d74228c8e9dc4cbbdc464d3/hub/src/sync/rpcGateway.ts#L667-L705)。

SSE 支持 `Last-Event-ID` 恢复，但重放是带 epoch 的进程内有界缓冲，超过范围或进程重启会产生 gap，需要客户端重新同步。
这不能替代数据库事件存储或检查点确认。
来源：[SSE 路由](https://github.com/tiann/hapi/blob/64f464190fecace26d74228c8e9dc4cbbdc464d3/hub/src/web/routes/events.ts#L43-L99)、[重放缓冲与 epoch](https://github.com/tiann/hapi/blob/64f464190fecace26d74228c8e9dc4cbbdc464d3/hub/src/sse/sseManager.ts#L31-L59)、[gap 判断](https://github.com/tiann/hapi/blob/64f464190fecace26d74228c8e9dc4cbbdc464d3/hub/src/sse/sseManager.ts#L156-L185)。

AgentRepo 可继续采用 Go WSS + 请求 ID / operation ID、浏览器 REST + SSE；需要明确未知结果、查询状态和幂等重试，不能直接把 Socket.IO ack 当持久完成。

## 恢复与机器归属

CLI `hapi resume` 先获取目标，再检查 machineId；如果目标归属其他机器，直接报错。
它还检查原目录存在，因此不是仅凭 Hub 历史即可在任意机器恢复。
来源：[机器检查](https://github.com/tiann/hapi/blob/64f464190fecace26d74228c8e9dc4cbbdc464d3/cli/src/commands/resume.ts#L52-L66)、[resume 入口](https://github.com/tiann/hapi/blob/64f464190fecace26d74228c8e9dc4cbbdc464d3/cli/src/commands/resume.ts#L235-L278)。

Hub resume 选择 session metadata 记录的在线 machineId；部分 Agent 允许 host 匹配回退，没有任意目标机器选择或原生存储上传 / 下载步骤。
没有原机器或匹配主机在线时返回 `no_machine_online`。
来源：[机器解析](https://github.com/tiann/hapi/blob/64f464190fecace26d74228c8e9dc4cbbdc464d3/hub/src/sync/syncEngine.ts#L319-L334)、[resume 目标解析](https://github.com/tiann/hapi/blob/64f464190fecace26d74228c8e9dc4cbbdc464d3/hub/src/sync/syncEngine.ts#L3319-L3349)。

Claude 等非 Codex 的 active remote session 可以先 handoff-local 再启动本地模式；这里 local / remote 描述控制与交互方式，不表示设备 A → B。
Codex shared 模式则直接 attach；找到已运行 runtime 时复用，找不到但会话仍 active 时拒绝 cold resume，并明确报错 `no hot migration`。
来源：[CLI 分支](https://github.com/tiann/hapi/blob/64f464190fecace26d74228c8e9dc4cbbdc464d3/cli/src/commands/resume.ts#L255-L278)、[Codex attach / cold resume](https://github.com/tiann/hapi/blob/64f464190fecace26d74228c8e9dc4cbbdc464d3/cli/src/codex/shared/frontend.ts#L51-L68)。

结论：本次查见“多客户端访问同一执行、原机器恢复”，未建立 AgentRepo M1 / M2 所需跨设备执行迁移的证据。
不据此断言上游所有目录永远没有其他迁移功能；此结论限定于本次核对的公开启动 / resume / shared runtime 主链路。

## Codex shared app-server 生命周期

一个普通 CLI 执行拥有私有引擎，可以连接多个 frontend；并非全机器所有 Agent 共用一个无归属全局服务。
终端 attachment 使用同一 runtime executable，执行 `--remote ... resume <threadId>`；Runner 启动和终端启动的所有者生命周期不同。
来源：[runtime 定义](https://github.com/tiann/hapi/blob/64f464190fecace26d74228c8e9dc4cbbdc464d3/cli/src/codex/shared/runtime.ts#L41-L62)、[终端 attachment](https://github.com/tiann/hapi/blob/64f464190fecace26d74228c8e9dc4cbbdc464d3/cli/src/codex/shared/frontend.ts#L20-L48)、[启动所有者](https://github.com/tiann/hapi/blob/64f464190fecace26d74228c8e9dc4cbbdc464d3/cli/src/codex/shared/frontend.ts#L70-L86)。

shared runtime 启动 `app-server --listen`，记录 wrapper / server PID 与进程 generation marker。
线程 ownership 记录写入原生 CODEX_HOME 及 HAPI runtime 目录；冷恢复持 store-wide lock，并检查原 owner 或孤儿 server 是否可能存活。
来源：[启动](https://github.com/tiann/hapi/blob/64f464190fecace26d74228c8e9dc4cbbdc464d3/cli/src/codex/shared/runtime.ts#L317-L342)、[owner schema 和存活判断](https://github.com/tiann/hapi/blob/64f464190fecace26d74228c8e9dc4cbbdc464d3/cli/src/codex/shared/registry.ts#L11-L48)、[owner 保存与加锁](https://github.com/tiann/hapi/blob/64f464190fecace26d74228c8e9dc4cbbdc464d3/cli/src/codex/shared/registry.ts#L69-L99)。

停止流程先关闭 admission，等待启动及操作结束，尝试 suspend，再断开控制连接并停止进程树。
只有确认 engine 已死亡才释放 ownership；杀进程失败会保留归属供 orphan recovery，而非直接宣告可恢复。
来源：[shutdown](https://github.com/tiann/hapi/blob/64f464190fecace26d74228c8e9dc4cbbdc464d3/cli/src/codex/shared/runtime.ts#L117-L150)。

该代码针对受控 engine 与可观察进程树；不能把 app-server 已退出自动等价为任意脱离进程树的后台任务都已停止。AgentRepo 的停止验收还需明确其可监督范围。

单个会话的 Abort 仅调用 `turn/interrupt`；KillSession 走 root end。多个 root 共用 wrapper 时，停止某个 root 需要 detach，避免误杀其余 root。
来源：[控制方法](https://github.com/tiann/hapi/blob/64f464190fecace26d74228c8e9dc4cbbdc464d3/cli/src/codex/shared/root.ts#L485-L519)、[shared root 停止决策](https://github.com/tiann/hapi/blob/64f464190fecace26d74228c8e9dc4cbbdc464d3/cli/src/runner/sharedSessionStop.ts#L163-L189)。

对 AgentRepo：首版优先一 Run 一受控进程树；共享进程不是必要前提。借鉴“进程身份不能只看 PID、未知存活状态保守阻止恢复、turn interrupt 与执行停止分开”的约束。

## 对 Go 实现与里程碑的影响

> **v2 注记**：下表的 M1–M4 是修订前的阶段号。对应关系改为 M1.0 本机 PTY、M1.5 同 Agent 检查点、M2 交接包、M3 记忆与看板。下文“不需要复刻 SQLite”指不必为了模仿 HAPI 而绑定它的运行时；v2 另行选用 SQLite。进程入口是同一个程序的 `local` / `hub` / `runner`，不是长期拆开的 control 与 runner 两个服务。共享 app-server 不作为实施路线。

| 阶段 | 可直接借鉴的设计 | AgentRepo 必须补足的能力 |
| --- | --- | --- |
| M1 | Hub / Runner 边界、平台与原生 ID 映射、机器能力、恢复失败状态 | 跨机器原生状态包、兼容检查、中心执行权及设备侧有效性检查 |
| M2 | worktree 隔离方向、原机工作区读取接口 | Git 代码检查点与会话快照的完整性清单、远端确认、目标恢复校验 |
| M3 | 各 Agent 独立适配与平台消息模型 | 实际发送的跨 Agent 交接包、历史与附件回查、双向接力验收 |
| M4 | 消息 local_id / invoked / delivery 状态、实时视图 | 仓库任务模型、可靠委派、结果确认、共享记忆来源和版本 |

上述“补足”是 AgentRepo 方案建议，不是 HAPI 已实现能力的描述。
上游确有 `git worktree add -b` 创建隔离工作区的代码，见 [worktree 创建](https://github.com/tiann/hapi/blob/64f464190fecace26d74228c8e9dc4cbbdc464d3/cli/src/runner/worktree.ts#L119-L149)；这仍不等于跨机器检查点传输。
Go 模块可以划分为 control / runner / adapters / protocol / checkpoint；不需要复刻 Bun、SQLite 或 Socket.IO 才能复用这些思想。
中心数据库执行权也不能单独阻止失联本地进程写文件；设备侧停止与有效期策略必须与“只允许一个执行者”承诺配套。

## 许可与验证边界

上游使用 [GNU AGPL v3 LICENSE](https://github.com/tiann/hapi/blob/64f464190fecace26d74228c8e9dc4cbbdc464d3/LICENSE#L1-L16)。本研究仅记录事实和设计参考，未复制上游实现到 AgentRepo；复用源码前需单独核对许可适用方式。
未安装或运行上游，未测试模型调用、设备断线、原生恢复、Windows 进程清理或发布包能力。
下一步应为 AgentRepo 编写独立协议和故障验收用例，再以锁定版本进行真实双设备验证。
