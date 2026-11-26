# 执行协议框架

本文记录[会话执行与同步协议](execution-protocol.md)的已实现部分：能力、代码边界、API、迁移与验证范围。决策见 [ADR-0003](../adr/0003-session-execution-protocol-details.md)。

底层框架只描述 Runtime、Lineage、Copy、Run、Lease、Reservation、Checkpoint 和停止证据。**Handoff 不是实体，也不是底层状态机**；接力由上层依次调用停止、固定检查点、恢复和启动操作。旧页面的进度字段保留在独立的编排日志，读取时从统一事实生成视图。底层拒绝 `handoff.*` 动作。

Hub 与生产 Runner 已切换到新协议：Runner 注册 runtime generation、规范化 home、识别文件实例，使用租约上传规范历史；不再调用旧 `history_batch` 或旧受管启动 reducer。现有网页 API 保留为兼容视图。

**临时默认策略：按用户要求，受管 Worker 启动成功后默认通过原生会话占用确认。** 默认路径使用 `assumed-native-<runId>` 记录这一假设，随后申请 managed lease；真实 Codex/Claude 的占用识别尚未接入。若组装时配置 `SessionAcquisition`，仍必须通过该验证器，验证失败照常停止进程。双 Runner 集成使用模拟 Agent 验证默认放行链路，不代表真实原生排他性已认证。

## 已实现

| 能力 | 行为 |
| --- | --- |
| lineage / copy / runtime | 独立身份；copy 持久绑定；同一设备、home、文件实例、native key 只有一个有效 copy；第二个 runtime 默认拒绝，管理员显式替换按 generation CAS |
| 上传租约 | observed / managed 共用 fencing；绑定 lease ID、epoch、device、runtime、generation、copy；Hub 时钟在进入写事务后采样；租约 60 秒 |
| 启动占位及升级 | 60 秒 reservation 不授予上传权；observed 升级期间仍可上传；只有 `sessionAcquired=yes` 才提交 managed 并递增 epoch |
| 启动失败 | reason 与 processState 分开；`native_busy` 保留 observed lease；没有接管才标 `not_started`；未证明进程归零保留 `stop_unknown`，禁止后续直接激活 |
| 历史 | 完整 UTF-8 JSONL、逐记录链哈希、expected/resulting head CAS；历史单独存表，可分页读取；旧 epoch 的已提交批次重试也被 fence |
| 幂等 | `(principal, action, requestId)` + 服务端重算请求摘要；同键异体拒绝；额外 `(lineage, leaseId, batchId)` 防止 ACK 丢失后换 requestId 重复追加 |
| 协调 | 同时返回 content / authority；前缀只读、共同 base 未推进可 Adopt、分歧返回 fork；reconcile 本身不创建分支 |
| 检查点 | 校验覆盖位置属于历史链；`verified` 与 `partial` 都只允许尝试恢复（`CanAttemptRestore`），存储的标签不是证明；验证器拒绝存储的 `verified` 标签，恢复就绪只来自签名验证结果（`/api/hub/protocol/recovery/*`）；检查点、CAS pin 与回执同事务提交 |
| 分叉 | 显式从共同历史前缀或父检查点建立新 lineage/copy；复制已确认历史前缀、保留父引用；原 copy 上传绑定退休，原 Run 仍可补交停止证据；不修改或删除本地文件 |
| 停止和恢复 | 普通停止只需进程树归零证明及最终历史 ACK，不强制等待检查点；旧证据只更新旧 Run；未知旧 Run 的受管恢复要求管理员确认，策略可禁止 |
| 权限 | 每次重试重新检查仓库范围与 runtime；证据/上传由设备令牌提交，浏览器管理员不能伪造 Runner 回报；拒绝未知字段及未知协议版本 |

租约过期和 runtime 替换均只把旧 Run 标成 `stop_unknown`。读取或后续操作时计算过期状态，epoch 永不回退。请求重试返回首次结果快照，不延长原租约；调用方必须检查 `expiresAt`，失效后重新协调。心跳必须使用新 requestId。

租约期限仍是 60 秒，但 Runner 的生产续期周期是 20 秒（`DefaultHeartbeatInterval`）：空闲 Step 不再每次（5 秒）都续租，只在到期前按周期或 `expiresAt` 临近时发送。续期类回执（`observer.heartbeat`、`init.heartbeat`）是幂等可重放的，因此每 `(principal, action)` 只保留最新 32 条；其他动作的回执永久保留，用于证明已接受的规范历史或生命周期转换。旧版本积累的无界续期回执在 Hub 启动时自动裁剪，物理文件空间用停止状态的 `verify --compact` 回收。

## 代码边界

- `internal/sessions/lineage`：纯领域规则、消息类型、记录链、存储与检查点验证接口；不依赖 SQLite、HTTP 或具体 Agent。
- `internal/storage/sqlite/lineage.go`、迁移 `0009_lineage_protocol.sql`：单写事务、runtime/copy/lineage、历史、幂等回执、CAS 引用保留。任何回调失败整体回滚。
- `internal/transport/httpapi/lineage.go`：认证后的协议 API；沿用 Hub Host/Origin 和严格 JSON 解析。
- `internal/transport/hubclient/lineage.go`：`ProtocolAction`、`ProtocolState`、`ProtocolHistory`；保留 `fenced`、`checkpoint_lag` 等可判断错误。
- `internal/runner/protocol.go`：租约与 Copy 观察、启动消费凭据、离线停止证据和重放；`orchestration.go` 接续现有上层准备/导入流程。
- `internal/app/protocol_checkpoint.go`：检查点验证器组装。
- `internal/storage/sqlite/execution_view.go`：旧 API 的兼容投影；`0010_unified_execution_entities.sql` 与 `execution_migration.go` 合并旧执行数据。

`protocol_object_pins` 对 `blob_objects` 使用 `ON DELETE RESTRICT`；删除父 lineage 或清理 CAS 前必须处理引用。离线清理（`verify --prune-unreferenced`，需停止 Hub）只删除没有引用、pin 或上传任务的对象；尚无在线删除对象的 API。GC 必须先处理 pin，不能先删文件再检查数据库。

`CheckpointVerifier` 是可信能力接口，必须核验完整 manifest 依赖闭包、原生切点与平台历史覆盖的映射，以及 live capture 的一致性合同。它在写事务内执行，只应读取已准备好的受信任材料，不得回调同一 SQLite writer 或执行无界网络操作。生产组装已注册停止后快照验证器：逐个校验 CAS 哈希和完整依赖闭包，重算主记录的 nativeCut 与规范历史链。`live` 与 `quiesced` 都接受，`live` 只表示没有停止证明。不能只凭请求里的字符串宣称可恢复。

## API

| 接口 | 返回 |
| --- | --- |
| `POST /api/hub/protocol/actions` | `Result`，包含状态及本次 content/authority 等结果 |
| `GET /api/hub/protocol/snapshot` | 当前设备 runtime、授权范围内的 lineage 与 copy；带 `ETag`，可用 `If-None-Match` 得到 304 空响应（标签绑定调用方身份） |
| `GET /api/hub/protocol/lineages/{id}` | 当前 State |
| `GET /api/hub/protocol/lineages/{id}/history?after=0` | From / Through / Head 和完整 JSONL lines；after 是已读记录数，每页最多 128 条、4 MiB |

写请求使用 `lineage.Request`，`version=1`，所有动作都需要 `requestId`。`requestHash` 可省略，但 Hub 总会重算并存储；提供时必须等于 `lineage.HashRequest` 的结果。摘要计算针对类型化 JSON envelope，排除 `requestHash`，包含 requestId。批次幂等另行排除 requestId。

初次接入顺序：

1. `runtime.register`：提交 device/runtime/machine ID，初次 generation 为 0；保存 Hub 返回的 generation，之后原样携带完整 Runtime。
2. `lineage.create`：提交新的 lineageId 与稳定 repoKey，历史初始值用 `lineage.EmptyHead()`。
3. `copy.register`：注册 copyId、deviceId、homeId、fileInstanceId、nativeKey、lineageId。Runner 使用规范化 home 路径，并持有 `<home>/.agentrepo-runner/server.lock` 以阻止两个 Runner 同时观察同一 home；文件实例使用系统文件 ID；服务端不会把任意路径字符串当作已验证的物理身份。
4. `observer.register`：提供共同 base、base 后的完整 lines、localHead；需要写租约时显式 `wantLease=true`。没有新增且无写请求时不占租约。
5. `history.batch`：携带返回的 Claim、batchId、expectedHead、lines、resultingHead。所有转换均在同一个事务检查，客户端不得用旧响应推进新 epoch 的 cursor。
6. 每 60 秒租约期限内发送 `observer.heartbeat`；过期后不能续租，改为 reconcile/重新注册。

协议历史是**已由 Runner 脱敏后的规范 JSONL 流**，不是直接暴露的原生文件。链算法使用 `agentrepo-history-v1` 初值和 `agentrepo-record-v1\0 + previousHash + uint64be(recordBytes) + record`，每条含末尾 LF；每批最多 4096 条、4 MiB，当前 HTTP 请求体还有 1 MiB 上限，应按较小上限分批。原生 nativeCut 的 offset/hash 与该流的 offset/hash 是不同坐标，映射必须由验证器证明。

`start.reserve` 绑定 runtime/copy/run/reservation；无 observed lease 的非空历史启动必须指定覆盖当前 head 的可尝试恢复检查点。升级使用 `lease.upgrade`，新启动使用 `lease.activate`。这些 API 只管理许可，不能替 Runner 启动或终止 OS 进程。

常见错误：`fenced`（409，HTTP 带 `X-AgentRepo-Fenced: stop`，WebSocket 返回 `fenced` 帧，Runner 收到即停止对应受控操作）、`protocol_conflict`（409）、`checkpoint_lag`（409）、`recovery_confirmation_required`（409）、`protocol_capability_unavailable`（501）。无权限与不存在统一返回 404，避免泄露其他仓库的身份。

## 数据迁移与退出

迁移 0010 在单个事务中读取旧执行数据，将 Run、Copy 和停止证据写入统一记录，并将编排日志缩减为 ID 引用。全部成功后才删除 `executions / execution_bindings / execution_ids`。遇到同名新 lineage 或不合法数据整体回滚，不覆盖已有协议状态。

旧字节 cursor 仅作为 `LegacyCursor` 保存；旧 manifest 标记 `partial`，不伪造成哈希链或认证检查点。旧运行不获得新租约或 generation。旧网页字段由规范记录投影，历史展示直接读取协议记录，旧展示消息保留作为历史档案。

退出时先经 Worker `/pause` 不可逆关闭输入，再终止受管进程树（Windows Job 或 Linux PID namespace）并确认归零，然后刷完完整 JSONL、等待 Hub 确认，再持久化停止事实与本地快照，最后尝试上传。网络不可用时凭据留在 `runner/protocol-runs/`，下次启动先重放，再释放旧 runtime、注册新 generation。缺少本地正常退出记录或存在模糊启动时不自动替换 runtime，必须显式恢复。临时 Hub 断连本身不伪造停止事实。

Runner 固定对象保存在 `runner/checkpoint-objects/`；恢复目标位于 `runner/homes/<run-hash>/<agent>/`，不覆盖用户原生 home。当前没有这些对象的自动回收；新 home 的认证与版本检查仍由原生引擎执行。

### 手动与定时检查点

除受管停止时的 `quiesced` 检查点外，Runner 还会为当前持有租约的会话捕获 `live` 检查点：先冻结原生包，再把包内主记录的脱敏历史上传到对应 cut，最后提交 `checkpoint.put`。顺序保证 `coversThrough` 在提交时是 Hub 历史的真实前缀；若冻结期间文件仍被写入，导出会因闭包校验失败而跳过，下一次扫描重试。

- **手动保存**：Hub 管理员在会话面板点击“保存原生检查点”，`POST /api/hub/sessions/{id}/commands` 的 `checkpoint` 动作把请求写入 lineage；请求只记录意图和目标设备，由持有租约的 Runner 在下次扫描时执行。请求按 `checkpointRequestId` 清除，2 分钟后过期。
- **定时上传**：`agentrepo runner --checkpoint-interval=<间隔>` 控制周期，默认 `0` 即关闭；手动请求不受该开关影响。每次捕获仍经过完整闭包校验，未变化的文件由 CAS 按摘要去重。
- `live` 只表示捕获时没有停止证明；包本身经过整包重读校验。是否允许某次恢复由 Run、租约和 `coversThrough == historyHead` 规则决定。

## 验证范围

覆盖事务迁移/回滚、重复批次、过期及 runtime fencing、检查点闭包、分叉、启动确认响应丢失后立即停机、离线退出后重放。Windows 双 Runner 集成覆盖停止、独立路径恢复、丢失导入响应、终端桥接与排队输入；使用模拟 Agent 和默认放行策略。真实 CLI 的占用确认及跨物理机器验收仍未完成。

## 同设备原生续跑

历史已同步但观察租约已释放时，页面的本地启动先写入 `pending` Run，等待所属 Runner 验证文件实例及完整历史头；它不创建启动许可、不授予 managed lease。当前维护设备可重新取得 observed lease，再通过 `start.reserve` / `lease.upgrade` 推进；其他设备通过覆盖当前历史的检查点准备和 `start.reserve` / `lease.activate` 接续。文件缺失、被替换或历史不一致时不直接启动；所属 runtime 退出后，尚未消费的 pending Run 转为 `not_started`，允许重试。

### 维护设备与租约

Lineage 持久保存 `maintenanceDeviceId`，与限时的 Lease 和 Runtime 身份分开。首次导入时由观察者建立归属；之后只有成功授予 managed lease 才转移维护责任。`pending`、准备启动、启动失败以及旧 Run 的迟到停止证据都不转移归属。

受管运行的停止证据被接受时，在同一事务内将本设备的 managed lease 降为 observed，清除其 Run 引用，保留上传 claim 以接收最终检查点。A 停止后由 A 继续观察；B 真正激活后责任转到 B，B 停止后由 B 继续观察。B 的启动准备期间 A 可以让出临时租约，但维护归属仍保留到激活成功；准备失败后 A 可重新取得观察租约。

租约过期、Runner 离线、Runtime 更换和 Hub 重启均不清除维护设备。即使其他设备的历史完全一致，也不能仅靠监听接管主历史；非维护设备新增内容仍隔离为待处理分歧。原设备重连后可用新的 Runtime 重新申请观察租约。旧数据缺少该字段时，优先从最高执行 epoch 的 Run 恢复归属；没有执行记录时使用已有租约的设备。

这条路径只用于本机现有 Copy 的续跑。跨设备恢复仍要求检查点覆盖当前历史头；底层无 observed lease 的非空历史启动规则保持不变。
