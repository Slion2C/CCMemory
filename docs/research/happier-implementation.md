# Happier 实现参考

状态：源码研究，尚未验证运行；核对日期：2026-10-28。

> **v2 注记（2026-10-31）**：本文对 Happier 固定提交的源码描述保持原样。文中建议采用 PostgreSQL + pgx/sqlc、用会话分支保存代码检查点、以及沿用多阶段在线交接，均已取消，见 [已决事项](../decisions.md)。平台会话与原生会话分开、停止确认不能只用界面上的 owner、交接包要保存实际发送内容，这些观察仍然有效。

## 研究范围与证据边界

- 上游：`happier-dev/happier`，本次固定源码 SHA：`c1e74e521fa2e725702ae21b472afe46a9d2d6c6`。
- 使用浅克隆与稀疏检出阅读源码、测试和随源码保存的文档；未安装依赖、运行上游代码、执行测试或调用模型。
- 以下“已见实现”指该 SHA 下存在相应调用链；“测试源码”不表示本次测试通过。
- 开发分支中的实现、文档声明、已发布二进制的实际可用能力分别判断，不能相互代替。
- 根许可证为 MIT；这里只记录许可证，不作使用范围或合规结论。[许可证](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/LICENCE#L1-L21)

## 1. 服务端技术栈与状态存储

已见实现：HTTP API 使用 Fastify，实时连接使用 Socket.IO。
这与 AgentRepo 已选的 Go HTTP/WebSocket 实现语言不同，但不影响借鉴设备连接、状态持久化和恢复协议的分工。
[HTTP API](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/server/sources/app/api/api.ts#L104-L113)；[Socket.IO](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/server/sources/app/api/socket.ts#L101-L110)。

已见实现：数据库通过 Prisma 访问；主 schema 的 datasource 为 PostgreSQL。
运行时 provider 枚举另外包含 PGlite、SQLite 和 MySQL，使用环境配置选择；这不是数据库性能或并发等价性的证明。
[主 datasource](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/server/prisma/schema.prisma#L4-L18)；[provider 选择](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/server/sources/storage/prisma.ts#L60-L82)。

已见实现：Session 记录平台会话 ID、metadata、metadataVersion、agentState、agentStateVersion 和 seq。
SessionMessage 另外记录本地消息 ID、顺序、角色、内容、源时间和服务端摄入时间，并对 `(sessionId, localId)` 建唯一约束。
[Session](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/server/prisma/schema.prisma#L291-L306)；[SessionMessage](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/server/prisma/schema.prisma#L667-L694)。

对 AgentRepo 的建议：继续采用 Go＋PostgreSQL＋pgx/sqlc；借鉴独立会话 ID、版本化元数据、消息顺序与幂等键。
会话内容使用数据库及受控文件存储，不因代码使用 Git 就把完整聊天放进 Git。
首版无需为参考上游而增加多种数据库后端。

> **v2 注记**：存储改为 Go + SQLite，不使用 pgx/sqlc（[D17](../decisions.md)、[D20](../decisions.md)）。独立会话 ID、版本化元数据和幂等键仍然采用。聊天历史放在 Hub，不放进 Git；Git 只保存代码快照的隐藏引用。

## 2. 设备 daemon 与连接

已见实现：daemon 的机器连接携带 machineId、runtimeId、CLI 版本、安装证明及启动来源等身份信息。
它主动连接服务端 `/v1/updates`；Socket.IO 自带重连被关闭，连接交给外层 supervisor 管理。
[机器 transport](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/api/machine/connection/createMachineSocketTransport.ts#L11-L44)。

已见实现：服务端另有机器 socket ownership registry，既有本机 owner map，也有可选 Redis owner、TTL、续期和显式 takeover 逻辑。
这些机制的键是账号与 machineId，管理机器 daemon 的连接归属，不能直接当成“全平台某个会话只有一个 Agent 进程”的证明。
[registry 配置与声明](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/server/sources/app/api/socket/machineSocketOwnershipRegistry.ts#L5-L35)；[认领及续期](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/server/sources/app/api/socket/machineSocketOwnershipRegistry.ts#L38-L69)；[键与本地状态](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/server/sources/app/api/socket/machineSocketOwnershipRegistry.ts#L114-L143)。

对 AgentRepo 的建议：Go Runner 主动建立长连接；稳定设备 ID 与本次进程 runtime ID 分开。
连接是否在线、执行权是否有效、Agent 进程是否停止，分别保存和判断；首版单控制服务无需照搬 Redis registry。

## 3. 访问权限、执行设备归属与停止确认

已见实现：会话分享权限分 view、edit、admin，是否能批准工具权限另有字段。
这是访问与操作权限，不等同于某台设备持有会话执行权。
[分享权限](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/server/prisma/schema.prisma#L1255-L1278)。

已见实现：handoff 源端先调用 `stopSessionForHandoff`；返回 failed 时拒绝继续导出，而不是仅更改界面显示的 owner。
停止实现会等待已跟踪 runner 退出，缺少退出观察器或信号未完整发送时返回不完整停止，并有超时升级终止分支。
[交接前停止](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/api/machine/rpcHandlers.sessionHandoff.ts#L2157-L2178)；[停止与退出确认](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/daemon/sessions/stopSession.ts#L510-L564)。

已见实现：协调器按目标恢复、目标确认、会话绑定、目标提交、源清理的阶段推进，并拒绝把已存在或被接管的目标 runner 当作本次新恢复成功。
进入绑定后关闭取消窗口；源清理失败可返回带警告的成功，而不是假装整个过程都未发生。
[恢复至完成调用链](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/session/handoff/orchestration/sessionHandoffCoordinator.ts#L400-L477)。

已见实现：目标绑定以带重试的元数据更新写入 machineId、目标目录、目标原生恢复 ID 及 handoff 记录。
这条链路说明平台会话 ID 与执行设备绑定分离；本次未验证所有启动入口是否提供全局独占保证。
[绑定更新](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/session/handoff/orchestration/sessionHandoffTargetBinding.ts#L18-L50)；[交接记录](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/session/handoff/orchestration/sessionHandoffTargetBinding.ts#L80-L91)。

对 AgentRepo 的建议：复用分阶段交接思想，在 Go 控制服务保留唯一的 Run/执行权状态机。
先确认旧 runner 停止，再授权新执行；设备失联仅表示停止状态未知，不自动视作可接管。
带版本的执行权只能约束受控接口，不能自行阻止断网机器上的任意本地写入；必须依靠 Runner 的进程监督和离线策略。

> **v2 注记**：保存检查点与从检查点恢复是两个操作，不再做成双方同时在线的多阶段交接状态机（[D9](../decisions.md)）。源设备在线时仍先确认停止再移交执行权。失联不自动接管，但增加了用户发起的 Force Takeover（[D10](../decisions.md)）。执行权版本约束不了断网机器上的本地写入，这一点不变；旧设备重连后终止残留进程。

## 4. 原生会话传输与工作区传输

已见实现：Claude bundle 保存 remoteSessionId 及对应 JSONL transcript 的文件范围。
Codex bundle 会递归收集 paginated history 的基底 rollout，检查缺失、歧义与循环，说明“只复制一个最新聊天文件”不足以概括原生恢复。
[Claude 导出](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/backends/claude/handoff/exportClaudeSessionBundle.ts#L97-L113)；[Codex history 链](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/backends/codex/handoff/exportCodexSessionBundle.ts#L24-L61)。

已见实现：provider resolver 通过 Agent catalog 进行能力判断，不支持 existing-state 的 Agent 会被拒绝。
原生身份、目标路径与存储模式交给 provider 实现恢复。
[catalog 恢复入口](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/backends/catalog.ts#L86-L115)。

已见实现：协调器抽象 direct_peer 与 server_routed_stream 两类传输路径；目标准备、导入与启动为不同步骤。
工作区传输是可选参数，不和原生会话 bundle 混为一个不可分割动作。
[协调端口](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/session/handoff/orchestration/sessionHandoffCoordinator.ts#L49-L100)。

已见实现：工作区恢复适配器调用 replication engine，采用 one_way_safe 模式和 baseline；请求 sync_changes 但无 baseline 时转为 transfer_snapshot。
因此，上游存在独立的工作区复制引擎，不能归纳成仅通过 Git 分支同步。
[工作区恢复引擎](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/session/handoff/workspaceReplicationAdapter/sessionHandoffWorkspaceReplicationAdapter.ts#L294-L329)。

随源码文档仍标 Claude、OpenCode 支持而 Codex 实验性；已有原生状态无需传输的模式明确标开发行为。
共享 transcript 不能代替目标机器的原生会话文件，provider 登录也不由 handoff 自动完成。
[支持范围](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/docs/content/docs/sessions/session-handoff.mdx#L40-L57)；[认证与 provider 限制](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/docs/content/docs/sessions/session-handoff.mdx#L84-L105)。

对 AgentRepo 的建议：M1 先验证各 Agent 的导出、导入、原生身份确认，不把全量 home 或认证目录直接上传。
M2 继续采用 Git 托管＋会话分支＋明确 SHA 的代码检查点；保留原生会话与工作区的独立 artifact 清单。
暂不引入上游的 P2P、relay、blob pack 和持续复制整套引擎。

> **v2 注记**：代码检查点使用 `refs/agentrepo/checkpoints/...` 上的 stash 对象，不使用会话分支（[D11](../decisions.md)）。原生包与 Git 快照仍然分列在同一份检查点清单里。不引入 P2P、relay 和持续目录复制。阶段号见 [里程碑](../milestones.md)：同 Agent 恢复是 M1.5，跨 Agent 交接是现在的 M2。

## 5. 跨 Agent 切换与实际交接内容

已见实现：跨 Agent 协调器采用严格 idle、确认停止、提交目标视图、分界记录、持久 Pending 输入和目标激活的流程。
曾在当前机器运行的目标 Agent 可使用本机保存的原生身份并补充离开期间增量；其他目标使用有界 replay 文本。
[切换契约与状态顺序](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/session/agentTransition/sessionAgentTransitionCoordinator.ts#L76-L112)。

随源码文档现写该能力自 0.2.11 提供，与此前“仅开发源码”的旧结论不同。
本次未对照 release 包逐项实测，因此只能报告该 SHA 文档的版本声明；该文档也仍包含标记为 development 的扩展行为。
[版本声明](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/docs/content/docs/sessions/continue-with-another-agent.mdx#L6-L19)；[开发扩展](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/docs/content/docs/sessions/continue-with-another-agent.mdx#L29-L45)。

随源码文档明确：跨 Agent 切换本身不迁移机器；只适用可读取托管历史、当前 Agent 严格 idle 且 CLI 支持的会话。
简报按字符限制，传递近期文本、计划和历史指针；之前的图片与文件不进入简报。
[适用条件](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/docs/content/docs/sessions/continue-with-another-agent.mdx#L68-L80)；[简报内容](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/docs/content/docs/sessions/continue-with-another-agent.mdx#L91-L106)。

需主动区别的实现：其展示卡片按当前条件重建 brief，原 brief 被接收后丢弃；文档明确重建内容可能与实际发送不同。
构建器确实由 transition 与 preview 共用，但共用函数不代表持久保存实际输入。
[重建限制](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/docs/content/docs/sessions/continue-with-another-agent.mdx#L110-L122)；[共用 brief 构建器](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/session/agentTransition/buildSessionAgentTransitionActivationBrief.ts#L75-L85)。

对 AgentRepo 的建议：复用“平台会话连续、原生会话分别建立”的模型和有界上下文＋历史入口。
M3 应将实际发送的交接包持久化并计算摘要，关联源检查点、目标 Run 和历史边界，避免事后重建冒充当时输入。
跨机器与跨 Agent 组合交接需要 AgentRepo 自己的完整验收，不能把上游两个单项能力相加当作证明。

> **v2 注记**：交接包的持久化保留，阶段改为现在的 M2（[D12](../decisions.md)）。生成方式是本地确定性模板，可选附加源 Agent 的自总结；不依赖事后重建。Codex 分页历史链的上游实现只作背景，本项目不把 `history_base` 解析列为恢复前提（[D16](../decisions.md)）。

## 6. 已阅读的测试源码与仍待验证事项

- 测试源码：协调器覆盖先检查能力再修改源状态、existing-state 及完整步骤顺序。[测试](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/session/handoff/orchestration/sessionHandoffCoordinator.test.ts#L115-L152)
- 测试源码：Codex bundle 覆盖分页历史基底链和基底缺失；这不是跨设备真实模型续接通过的证据。[测试](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/backends/codex/handoff/codexSessionBundle.test.ts#L11-L69)
- 测试源码：目标准备 job lease 覆盖过期 owner 与后续 acquisition 的 fencing；该 lease 的作用域是准备任务，不是完整会话执行权。[测试](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/session/handoff/prepare/sessionHandoffPrepareTargetJobLease.fencing.test.ts#L84-L134)
- 尚未验证：实际 release 与开发分支对应关系、两台 Windows 设备恢复、外部工具子进程是否完全停止、不同 Agent 版本之间原生状态兼容性。
- 尚未验证：断网源执行者的写入约束、崩溃重试、附件可达性，以及 Git 检查点与原生历史在同一边界的一致性。

## 7. 对 AgentRepo 的落地结论

> **v2 注记**：下表沿用修订前的 M1–M4。现行阶段是 M1.0、M1.5、M2、M3。表中“Go 控制服务 + 本机 Runner”的分工仍然成立，实现上是一个程序的三种模式，存储是 SQLite。

| 里程碑 | 采用的思想 | 保持自己的实现边界 |
| --- | --- | --- |
| M1 | daemon 主动连接、平台 ID 与原生 ID 分离、能力检查、确认停止后接手 | Go 控制服务持有执行权状态；本机 Runner 负责进程监督 |
| M2 | 原生状态与工作区独立传输，检查完整性后恢复 | 代码以 Git 检查点为主，暂不复制完整 workspace replication 引擎 |
| M3 | 有界文本交接、原生身份按 Agent 隔离、历史回查 | 保存实际交接包；组合跨机器和跨 Agent 流程单独验收 |
| M4 | 平台会话容纳多个 Agent 执行，消息有顺序与幂等身份 | 仓库任务、文档与记忆仍按自身需求建设，不从上游宣传推导完整覆盖 |

本研究支持借鉴协议分工和恢复状态机，不构成更换 Go 技术栈、承诺上游性能或宣称已完成运行验证的依据。
