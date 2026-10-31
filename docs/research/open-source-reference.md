# 开源实现参考与 Go 落地建议

核对日期：2026-10-28。状态：源码研究与设计建议。本文是固定提交上的阅读记录；其中对 AgentRepo 技术栈和里程碑的建议若与 v2 冲突，以 [已决事项](../decisions.md) 为准。

> **v2 注记（2026-10-31）**：下文保留。已被取代的建议包括：PostgreSQL + sqlc、以 app-server 作为每个 Run 的执行面、M4a 的会话间委派，以及把跨机器迁移称为当时的 M1/M2。现行基线是单一 Go 程序、SQLite、共享 PTY 与检查点发布/订阅，阶段为 M1.0 / M1.5 / M2 / M3。

本次参考 Happier、HAPI、Agent Sessions Sync 和 MCP Memory Service 的实际源码。固定提交用于复核实现，不将默认分支代码、源码内文档声明或测试文件存在等同于已发布和实测通过。

## 样本与职责

| 项目 | 固定源码提交 | 本次参考范围 |
| --- | --- | --- |
| Happier | `c1e74e521fa2e725702ae21b472afe46a9d2d6c6` | 设备 daemon、会话持久化、原生迁移、工作区与跨 Agent 接力 |
| HAPI | `64f464190fecace26d74228c8e9dc4cbbdc464d3` | Hub / Runner 边界、设备通信、原机恢复、进程 ownership |
| Agent Sessions Sync | `571dc28ed0ef99e8062bd57db085d0c909b7ea80` | 文件同步计划、会话级冲突、活跃文件冻结、路径映射 |
| MCP Memory Service | `375eb73ec62bc23dd2bf7d78c10651a3618032ea` | 知识模型、存储抽象、来源身份与同步兼容性 |

Happier 的详细源码链路见[Happier 实现核对](happier-implementation.md)，HAPI 见[HAPI 实现核对](hapi-implementation.md)。本地研究快照位于已从当前 Git 状态排除的 `work/upstream/`；文档引用使用远程固定提交链接，恢复文档无需保留这些本地快照。

## 先区分三种“接手”

| 能力 | 对象变化 | AgentRepo 处理 |
| --- | --- | --- |
| 本地 / 远程控制切换 | 输入来自不同客户端，执行机器可能始终相同 | 与执行设备迁移分开命名 |
| 在原机器恢复会话 | 原机 Runner 重新启动原生会话 | 可作为恢复功能，不等同跨机器搬迁 |
| 跨机器执行迁移 | 原执行停止，原生状态与代码基础在另一台机器恢复 | 对应 M1 / M2 的核心验收 |

> **v2 注记**：表中“M1 / M2”是修订前的叫法。跨机器、同 Agent 的恢复现在是 M1.5；更换 Agent 是现行 M2。本地与远程控制切换对应输入锁，和执行权迁移仍然分开。

源码中的 local/remote mode、shared session 或 ownership 必须结合具体模块解释。AgentRepo 的 owner 是持续平台会话的有效执行者，不能仅借用 UI 控制模式字段实现独占。

## Happier：参考持续会话与可组合交接

已核对的服务端使用 Fastify、Socket.IO 和 Prisma；主 schema 的 datasource 为 PostgreSQL，运行时还存在其他数据库 provider。[HTTP 实现](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/server/sources/app/api/api.ts#L104-L113)、[数据库选择](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/server/sources/storage/prisma.ts#L60-L82)

源码协调器按目标准备、恢复确认、绑定、目标提交和源清理分阶段处理；源端另有停止确认，不能把连接 owner 变化当成进程停止。工作区恢复适配器调用独立 replication engine，包含 one_way_safe / baseline，不能描述成只依赖 Git。[交接协调器](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/session/handoff/orchestration/sessionHandoffCoordinator.ts#L400-L477)、[工作区复制](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/session/handoff/workspaceReplicationAdapter/sessionHandoffWorkspaceReplicationAdapter.ts#L294-L329)

详细证据、原生迁移和工作区传输链路见[源码核对](happier-implementation.md)。对 AgentRepo 的主要借鉴是：

- 平台会话与机器上的原生会话分别标识；同一平台会话经历多次执行。
- 原生状态传输与工作区处理是不同步骤，单独报告条件和失败。
- Agent 差异收敛到适配器，控制服务只管理通用生命周期和状态。
- 跨 Agent 切换包含上下文构建，并非转换模型内部状态。

当前固定快照中的跨 Agent 文档已声明自 0.2.11 提供，不能继续笼统沿用此前“只有开发源码”的结论；但已发布包、版本兼容和本机验证仍需分别确认。[版本声明](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/docs/content/docs/sessions/continue-with-another-agent.mdx#L6-L19)

AgentRepo 要保持的差异：交接时持久保存实际发送的交接包。不能只在事后从当前历史重新构建一张近似的上下文卡片；同样不能只依据状态更新就断言旧进程已停止。Happier 随源码文档明确说明其简报卡片事后重建，可能与实际发送不同。[简报重建限制](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/docs/content/docs/sessions/continue-with-another-agent.mdx#L110-L122)

## HAPI：参考简单 Hub / Runner 边界和停止状态

已核对的 Hub 使用 bun:sqlite / WAL 存储会话及消息，CLI 经 Socket.IO 接入，网页经 REST / SSE 访问。消息具有 seq、local_id 和 delivery_state；可以借鉴模型，不必为兼容上游改用 Bun 或 Socket.IO。[数据库](https://github.com/tiann/hapi/blob/64f464190fecace26d74228c8e9dc4cbbdc464d3/hub/src/store/index.ts#L85-L122)、[消息表](https://github.com/tiann/hapi/blob/64f464190fecace26d74228c8e9dc4cbbdc464d3/hub/src/store/index.ts#L403-L459)、[SSE](https://github.com/tiann/hapi/blob/64f464190fecace26d74228c8e9dc4cbbdc464d3/hub/src/web/routes/events.ts#L43-L99)

详细证据见[源码核对](hapi-implementation.md)。优先借鉴：

- 浏览器通过 REST 与 SSE 访问，设备通过独立长连接承接控制请求。
- 设备注册、能力上报和本机启动与 Hub 中的会话目录分别处理。
- 停止失败保留 ownership / orphan recovery 信息，不能把失败的清理当成成功释放。
- 共享 app-server 的生命周期与单个原生 root 生命周期分开。

已检查的 resume 链路会校验当前机器，并寻找会话原机器上的在线 Runner。它提供了原机恢复的重要参考，但该链路本身不能作为任意目标机器接收原生快照和代码检查点的证据。[机器校验](https://github.com/tiann/hapi/blob/64f464190fecace26d74228c8e9dc4cbbdc464d3/cli/src/commands/resume.ts#L52-L66)、[恢复目标](https://github.com/tiann/hapi/blob/64f464190fecace26d74228c8e9dc4cbbdc464d3/hub/src/sync/syncEngine.ts#L3319-L3349)

shared runtime 的 shutdown 在确认 engine 已死亡后才释放 ownership，杀进程失败时保留归属信息。该证据只覆盖受控引擎和其监督范围，不能推导任意脱离进程树的后台任务全部停止。[停止实现](https://github.com/tiann/hapi/blob/64f464190fecace26d74228c8e9dc4cbbdc464d3/cli/src/codex/shared/runtime.ts#L117-L150)

AgentRepo M1 建议每个 Run 使用独立受管 Agent 进程或 app-server，暂不引入跨 Run 共享执行引擎。这样可以先证明一个 Run 的停止边界，再考虑多个原生 root 共用引擎的优化；杀死共享引擎可能影响其他会话，而仅 detach 一个 root 又不等于全部后台任务停止。

> **v2 注记**：每个 Run 仍使用自己的受管进程树，这一点保留。执行面改为该进程树上的 PTY，不采用 app-server（[D2](../decisions.md)）。“先证明停止边界，再考虑共享引擎”仍然适用。

## Agent Sessions Sync：参考同步计划，不把文件同步当作运行权

### 已检查的实现

1. `computeSyncPlan` 是无 I/O 的三方比较：LOCAL、REMOTE 与最后同步的 BASE。双方不同修改按同步单元聚合为冲突，并保留原 BASE；其他单元仍可继续处理。[同步计划](https://github.com/Gregor-von-Vitek/agent-sessions-sync/blob/571dc28ed0ef99e8062bd57db085d0c909b7ea80/src/sync/engine.ts#L19-L136)
2. Agent 配置定义原生目录和冲突单元：Claude 主会话与其子目录关联，Codex 按文件处理。不同 Agent 的原生依赖集合需要独立建模。[Agent 配置](https://github.com/Gregor-von-Vitek/agent-sessions-sync/blob/571dc28ed0ef99e8062bd57db085d0c909b7ea80/src/config/agents.ts#L16-L33)
3. 扫描器根据文件大小和修改时间标记跳过项，控制器将对应单元冻结，避免本轮上传、覆盖或删除正在写入的会话。[扫描](https://github.com/Gregor-von-Vitek/agent-sessions-sync/blob/571dc28ed0ef99e8062bd57db085d0c909b7ea80/src/sync/scanner.ts#L24-L83)、[冻结](https://github.com/Gregor-von-Vitek/agent-sessions-sync/blob/571dc28ed0ef99e8062bd57db085d0c909b7ea80/src/sync/controller.ts#L246-L267)
4. 文件上传通过 GitHub blobs / tree / commit / ref，ref 更新设置 `force: false`；遇到远程竞争重新计算本轮同步。[提交和更新](https://github.com/Gregor-von-Vitek/agent-sessions-sync/blob/571dc28ed0ef99e8062bd57db085d0c909b7ea80/src/github/client.ts#L180-L210)、[冲突重试](https://github.com/Gregor-von-Vitek/agent-sessions-sync/blob/571dc28ed0ef99e8062bd57db085d0c909b7ea80/src/sync/controller.ts#L328-L365)
5. 本地 BASE 用临时文件和 rename 保存；Claude 项目目录支持远程逻辑目录与本地路径双向映射。[状态文件](https://github.com/Gregor-von-Vitek/agent-sessions-sync/blob/571dc28ed0ef99e8062bd57db085d0c909b7ea80/src/sync/stateStore.ts#L6-L61)、[路径映射](https://github.com/Gregor-von-Vitek/agent-sessions-sync/blob/571dc28ed0ef99e8062bd57db085d0c909b7ea80/src/util/paths.ts#L31-L69)

### 转化为 Go 设计

- 将 `PlanRestore` 与 `ApplyRestore` 分离。计划列出所需对象、路径映射、冲突与校验条件，执行器仅在授权后应用计划。
- 以适配器生成的原生状态 manifest 定义恢复单元，而不是把所有 Agent 都当成一份 JSONL。
- 恢复进入临时或独立工作区，校验完整后发布；避免边下载边覆盖活动原生目录。
- 冲突保留来源版本，禁止最后写入者静默覆盖；元数据和文件写入分别提供失败恢复路径。
- 修改时间只可作为后台采集的辅助信号，不能证明进程已停止或多文件状态一致。

该项目确实把会话历史保存在 GitHub；这不要求 AgentRepo 同样处理。AgentRepo 保留服务器会话存储，只借鉴同步规划、内容比较、路径处理和冲突保护。会话原生状态和代码检查点不因两者都能放进 Git 就成为同一对象。

## MCP Memory Service：参考知识实体和存储契约

### 已检查的实现

1. `Memory` 独立保存 content、content_hash、tags、memory_type、metadata、embedding 和时间；作者 Agent、来源类型、可信度等从 metadata 读取。[知识实体](https://github.com/doobidoo/mcp-memory-service/blob/375eb73ec62bc23dd2bf7d78c10651a3618032ea/src/mcp_memory_service/models/memory.py#L37-L53)、[来源字段](https://github.com/doobidoo/mcp-memory-service/blob/375eb73ec62bc23dd2bf7d78c10651a3618032ea/src/mcp_memory_service/models/memory.py#L260-L294)
2. MemoryService 写入时归一化标签，记录 hostname、conversation_id 和 agent_id。作者身份归属与认证授权被明确区分。[写入与归属](https://github.com/doobidoo/mcp-memory-service/blob/375eb73ec62bc23dd2bf7d78c10651a3618032ea/src/mcp_memory_service/services/memory_service.py#L445-L480)
3. 存储有抽象基类，工厂选择 SQLite-vec、Cloudflare、Hybrid、Milvus 等实现；部分初始化分支有回退行为。[存储接口](https://github.com/doobidoo/mcp-memory-service/blob/375eb73ec62bc23dd2bf7d78c10651a3618032ea/src/mcp_memory_service/storage/base.py#L96-L108)、[存储工厂](https://github.com/doobidoo/mcp-memory-service/blob/375eb73ec62bc23dd2bf7d78c10651a3618032ea/src/mcp_memory_service/storage/factory.py#L30-L87)
4. 同步协议区分协议范围、事件 schema 和 embedding 身份；协议版本有交集不代表事件一定可解码。[协议与模型身份](https://github.com/doobidoo/mcp-memory-service/blob/375eb73ec62bc23dd2bf7d78c10651a3618032ea/src/mcp_memory_service/storage/sync/protocol.py#L1-L104)

### 转化为 Go 设计

- `MemoryRepository` 与 `KnowledgeService` 分开，API / MCP 共同调用知识服务，避免每个入口自行拼接作者和标签。
- 项目记忆绑定 repository_id、来源会话、检查点、形成时间和确认状态；源 Agent 名称不能作为身份认证凭据。
- 内容 hash 用于去重和完整性，不能证明结论正确。上游默认可信度不等价于本项目的人工确认或已验证事实。
- 存储后端、模型或共享同步降级必须显式展示，不能在本地写入成功后显示跨设备同步完成。
- 增加 embedding 时记录模型、维度和索引版本。设备协议版本、事件 schema、原生快照格式及检索索引版本分别协商或校验。

M4b 先实现平台知识模型与来源链，必要时可通过 HTTP / MCP 集成现有服务；不需要为了使用其 Python 模型栈而将 Go 控制服务整体重写。

> **v2 注记**：文中的 M4b 现为 M3。知识仍在 Hub，不把外部 Python 服务当作事实来源。MCP 由本机 Runner 提供，并转调 Hub。

## 对当前技术栈的结论

保持 Go 控制服务与 Go Runner，网页端保留 React / TypeScript。参考项目提供的是协议、边界和失败处理模式，不要求使用相同语言或运行时。

保留 PostgreSQL + sqlc 的推荐基线。参考项目采用 SQLite 的事实说明 M1 也存在更轻量选择；PostgreSQL 是本项目对长期协作事务和运维方式的取舍，不是独占执行的必要条件。数据库选型本身不保证设备进程已停止。

> **v2 注记**：上一段的 PostgreSQL + sqlc 基线已取消，改为 SQLite（[D17](../decisions.md)、[D20](../decisions.md)）。Go 与 React / TypeScript 的分工保留，并收成一个程序的 `local` / `hub` / `runner`。数据库选型不能证明设备进程已停止，这句话仍然成立。

保持原生 Git CLI 作为代码传输路径，控制服务器保存会话与检查点清单。不上来复制加密 relay、多 root 共享运行时、多种存储后端或跨机器文件镜像的全部实现。

> **v2 注记**：不复制上游的加密 relay。v2 另有可选的内容加密：脱敏后的对话与附件在设备上加密再交给 Hub，密钥不进 Hub，默认关闭，见 [D14](../decisions.md)。这不是多跳转发网络。

## 实施时的参考清单

> **v2 注记**：下表的 M1、M2、M3、M4a、M4b 是修订前的编号。现行 M1.5 对应跨机器恢复与检查点，现行 M2 对应交接包，现行 M3 对应记忆；会话间可靠委派不再单列阶段，改为任务看板。

| 阶段 | 借鉴模块 | AgentRepo 必须另外完成 |
| --- | --- | --- |
| M1 | daemon / runner 注册、原生协议适配、原机 resume、停止失败保留状态 | 跨机器原生恢复、实际进程独占、版本与路径矩阵 |
| M2 | 同步计划、冲突单元、路径映射、临时状态发布 | 代码和原生快照绑定、必要提交可达、完整性与恢复模式 |
| M3 | Agent 切换和上下文准备、分阶段交接 | 保存实际交接包、明确缺失内容、切回时补齐变化 |
| M4a | 持久会话目录、消息编号和任务反馈 | 本项目任务层级、可靠委派、验收及 Issue / PR 关联 |
| M4b | 独立知识实体、统一写入口、存储接口和模型身份 | 仓库隔离、来源证据、确认与废弃流程 |

## 许可证与验证边界

本次仅参考设计，未复制上游实现代码。Agent Sessions Sync 根许可证为 MIT，MCP Memory Service 为 Apache-2.0；其他项目声明见各自详细核对文档。实际复用文件前需检查对应提交、文件头及依赖许可证，本记录不替代具体复用范围的判断。[Sync LICENSE](https://github.com/Gregor-von-Vitek/agent-sessions-sync/blob/571dc28ed0ef99e8062bd57db085d0c909b7ea80/LICENSE)、[Memory LICENSE](https://github.com/doobidoo/mcp-memory-service/blob/375eb73ec62bc23dd2bf7d78c10651a3618032ea/LICENSE)

已验证的是固定提交中的文件、实现分支与引用行号。没有执行上游测试、启动服务、请求模型、完成双设备迁移，也没有吞吐量、可靠性或生产可用性结论。发现测试文件只说明上游写有相应测试，不表示本次测试通过。
