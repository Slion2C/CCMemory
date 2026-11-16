# ADR-0006：跨 Agent 会话交接

状态：接受，首版已实施（#74–#81）。日期：2026-11-08。现行流程、数据与接口见 [跨 Agent 会话交接](../design/cross-agent-handoff.md)。

## 背景

现有 Handoff（ADR-0003、`docs/design/same-agent-handoff.md`）只处理同一 Agent 在不同设备间的接力：停止源 Run、固定检查点、导入目标设备的原生文件、恢复目标 Run。它假设两端使用同一种原生格式，传输的是完整原生状态。

用户提出的场景不同：在 Claude 会话 S 上工作，想让 Codex 接手。两种 Agent 的原生格式不兼容，完整状态无法迁移；能够迁移的是“这个会话在做什么”。因此平台需要在源会话停止后让源 Agent 自己产出一份摘要，保存到 Hub，再在目标 Agent 上创建一个可恢复的新会话，并把摘要作为可见的第一条用户消息注入。

这不是同 Agent Handoff 的一种参数化，而是另一条流程：没有检查点恢复，没有原生状态传输，核心产物是摘要与新会话。

## 决定

### 1. 应用层编排，独立资源

跨 Agent 交接由 `app` 组合、`lineage` 提供事实，使用独立的 Hub 资源与 Runner 动作，不复用同 Agent 接力的编排。首版仅支持 Hub 模式下已绑定 Lineage 的受管会话。

理由：同 Agent 接力的语义是同一逻辑会话更换执行设备，交接后仍是同一个 Run 谱系；跨 Agent 交接产生新的 Lineage，把两者混在一起会让状态、授权与失败语义互相污染。

### 2. 状态机显式包含停止

`requested → preflighting → stopping → summarizing → summary_ready → target_creating → ready`，另有 `failed` 与 `cancelled`。

- `preflighting` 必须在停止之前完成：目标设备在线、目标 Agent 已安装、已登录、支持非交互创建会话，目标工作区同仓库、同代码树且干净。
- `stopping` 复用 #25 的停止证明、历史 ACK 与 fencing；停止后得到的最终历史 head 与源设备上的原生文件快照共同构成源码切点。
- `summary_ready` 是人工确认点。目标会话创建不可逆，摘要又是模型产物，未确认不得创建。
- `target_creating` 起不可取消。

### 3. 摘要由源 Agent 自己产出

摘要运行在源设备上进行：复制原生 home 到隔离目录，以非交互方式恢复源会话，注入版本化的摘要 skill，运行结束后捕获其输出。源工作区只读，禁止写入与改动原生文件。

对于使用共享设备级存储而无法隔离恢复的 Agent（例如将凭据与会话同存于单一数据库的 OpenCode，见 ADR-0007 §3、§10），源适配器通过 `SharedNativeStore` 显式标记该偏离：摘要管线跳过隔离目录创建与切点恢复，直接在该 Agent 设备级原生 home 上以归档 fork 回合执行只读摘要并尽力清理临时 fork；切点清单仍由前序步骤校验其 Agent、版本与会话身份。

摘要必须包含固定顺序的六段：

1. 主要请求和意图
2. 当前工作涉及的文件和代码片段
3. 所有用户消息
4. 待办任务
5. 正在的工作
6. 下一步建议

“所有用户消息”逐条保留原文，不截断。摘要不设硬性 token 上限；skill 只给约 8k tokens 的软目标，平台记录实际字节数与 token 估算值。单次运行设超时与输出上限，超时或无输出即失败，不用截断历史兜底。

skill 文档随二进制内嵌，版本取内容哈希并写入摘要记录；开发期允许本地覆盖，但记录始终写实际使用的哈希。

### 4. 摘要与关系持久化

摘要正文存 CAS；新建 `handoffs` 表保存状态、源 Lineage 与切点、目标 Lineage、目标设备、目标工作区、失败码、尝试次数、摘要哈希/大小、skill 版本与时间戳。

目标 Lineage 的 `Parent` 指向源 Lineage 与源码切点，并增加 `Kind` 判别：

- `fork`：现有检查点分支，`CheckpointID` 必填；
- `handoff`：跨 Agent 交接，`CheckpointID` 为空，`Head` 为源码切点。

分支列表与项目排序必须按 `Kind` 过滤，交接不得显示为检查点分支。

### 5. 目标会话创建与注入

目标 Runner 通过目标 Agent 的 **target adapter** 创建会话，把摘要正文加 provenance 尾块作为第一条可见用户消息；消息末尾明确要求“仅确认收到，不执行任何任务”。首轮结束后用该 Agent 的原生恢复机制验证注入消息在历史中，才上报创建成功。

- Codex adapter：app-server `thread/start`，首轮结束后用新进程 `thread/resume` 验证。
- Claude adapter：`claude -p --output-format json` 创建可 resume 的会话，解析 `session_id`，再用原生 transcript 校验注入消息。

Runner 上报 native key 与 copy 后，Hub 把 copy 绑定到目标 Lineage，导入含注入消息的首批历史并写入 `HistoryHead`，随后标记 `ready`。目标 Lineage 在确认创建时先建立，绑定前没有 copy。

目标标题为源标题加 `（<Source> → <Target>）`，Agent 为目标 Agent；UI 显示交接来源徽标并可跳回源会话。

### 6. 失败、重试与幂等

固定失败码：`preflight_failed`、`stop_failed`、`summarize_timeout`、`summarize_invalid`、`target_unavailable`、`target_create_failed`、`target_bind_failed`。每个失败码带可读原因与是否可重试。

- 摘要失败与 `summary_ready` 后的重新生成都使用同一源码切点，可重复运行；重新生成替换摘要，旧摘要保留在 CAS，尝试次数递增。
- 目标创建只有在证明没有启动进程时才允许重试；目标会话一旦创建不可重建，只能 resume。
- 绑定失败保留目标 Lineage，允许用同一 native key 重试绑定，不重新创建会话。
- 同一源 Lineage 同时只允许一个活动交接。取消不回滚已经发生的停止；源会话保持可 resume，不做锁定。

### 7. 安全与可见性

- 发起、确认、取消、重新生成、重试均要求 Hub 管理员。
- 摘要正文仅管理员与目标设备 Runner 可见；进度跟随会话可见性。
- 摘要离开源设备前按既有 checkpoint 脱敏规则并叠加源 Agent 进程环境变量值脱敏，记录规则版本与脱敏条目数；Hub 落库前再校验一次。
- 每次阶段转换写审计事件，包含操作者、设备、from/to、失败码与摘要哈希。

### 8. 数据生命周期

交接记录与摘要长期保留，随源或目标 Lineage 删除而级联删除；不设自动过期。`summary_ready` 不会因用户暂时离开而超时。

### 9. 模块归属

- `internal/handoff`：纯状态机、记录类型、摘要结构校验与失败码；不打开存储、不依赖 transport/agents。
- `internal/handoffhub`：Hub 侧交接用例（管理员动作、设备阶段上报、摘要 CAS 复核、目标谱系创建/绑定端口）；只引用 `handoff` 与注入端口，不打开存储、HTTP 或 Agent。
- `internal/handoffengine`：源端预检/停止/摘要与目标端创建/绑定的设备侧编排，通过 consumer-side ports 获取停止、摘要运行、目标创建、存储与上报能力。
- `app`：唯一组合根，注入 ports 并保持组合代码在既有预算内；只有 `app` 导入 `handoffengine` 与 `handoffadapter`。
- `internal/handoffadapter`：设备侧 Agent 交接适配模块，承载摘要与目标创建的共享管线、per-Agent `SourceNative` / `TargetNative` seam、cut/receipt 本地制品与 registry。`app` 只构造并注入；Claude 与 Codex 各实现两个 native seam，新增 Agent 只需增加适配器，不改状态机、Hub 资源或 lineage 关系模型。
- Hub 侧记录写入沿用 `storage/sqlite` 与现有 lineage 事务，不新建写权威。

`handoffengine` 与 `runnerengine`、`checkpointengine` 互不导入；`handoffhub` 与 `handoffengine` 也互不导入。需要复用的停止与上报能力由 `app` 以 port 注入。`internal/architecture/tests_test.go` 将 `handoffhub` 纳入 domain 规则并强制这些边界。

## 理由

- **摘要而不是状态迁移**：不同 Agent 的原生格式不可兼容，摘要是最小可用的跨格式载体。
- **停止在摘要之前**：摘要必须描述一个不再变化的切点；先摘要再停止会漏掉最后的工作。
- **人工确认点**：目标会话创建不可逆，确认能把“摘要跑偏”挡在创建之前。
- **独立资源**：与同 Agent Handoff 的失败语义、授权和状态机不同，混用会让两者都难以解释。
- **Hub 持有关系、Runner 上报副本**：沿用现有 lineage 权威模型，目标会话的历史来自真实原生记录，而不是平台伪造。

## 影响

- Codex app-server 在官方文档中仍标为实验性，不承诺生产稳定。跨 Agent 目标创建与恢复验证依赖它，因此版本区间保持硬锁，只经本机 stdio 调用。
- `lineage.Parent` 增加 `Kind`，分支列表与项目视图需要按 Kind 过滤；旧的 fork 数据按 `fork` 读取。
- 新增 `handoffs` 表与摘要 CAS 对象；删除 Lineage 时级联清理。
- 新增摘要 skill 文档与内嵌；新增源设备隔离摘要运行与目标设备经 target adapter 创建运行两种 Runner 编排。
- Hub 新增管理员资源与目标设备作用域的摘要下载；UI 会话面板新增入口、进度视图、摘要预览与来源徽标。
- 首版已支持 Claude ↔ Codex 双向；状态机、Hub 资源与 lineage 关系模型保持 Agent 无关，新增 Agent 只需实现 source/target 适配器。源与目标必须不同；未知 Agent 在创建时拒绝。

## 被否决的方案

- **复用同 Agent 接力的状态机**：交接后不是同一个 Lineage，混用会破坏“执行设备唯一”的语义。
- **让平台直接读历史生成摘要**：平台无法替代模型理解意图，且会引入一套与 Agent 无关的摘要逻辑。
- **把摘要作为系统提示注入**：用户 resume 时看不到来源，会话被复制或导出后也无法自解释。
- **先创建目标会话再生成摘要**：目标会话没有内容可创建，且会让未确认的摘要直接成为目标历史。
- **自动继续，不设确认点**：摘要质量未经验证时创建不可逆的目标会话，失败只能靠用户手动清理。
- **local 模式也支持**：缺少服务器侧摘要存储与第二设备编排，会引入平行实现。

## 开放问题

- 摘要 token 估算方式与 UI 展示口径。当前使用字节数估算，UI 展示估算值。
