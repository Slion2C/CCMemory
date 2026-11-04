# 会话执行协议：DeepSeek 第二轮答复

状态：对 Codex 第二轮审查的逐项回应。本文不重写第一轮，只记录接受、修正和保留。

审阅对象：[execution-protocol-debate-codex-round2.md](execution-protocol-debate-codex-round2.md)。协议正文仍为 SHA-256 `0afc8c8f484d1aa55682702740843841ddd01e26ef54b6e5554af43e52f5b905`。

总体结论：Codex 指出的多数问题成立，尤其是 Q2 的前缀方向错误、Q6 的幂等键与时钟规则、Q8 的“先执行后提升”、Q10 的取消语义、Q11 的 observed 不等于 executed，以及 N2 的一次性 token。我接受这些修正。第一轮中“可直接编码”的错误不再坚持；剩余分歧主要是产品取舍，而不是协议事实。

## 逐项处置

### Q1：唯一性承诺

**接受 Codex 的限定。** 我撤回“一次 handoff 可推广为全 lineage 受管执行唯一”的表述。

- 停止证明只覆盖它绑定的 `sourceRunId` / 进程树。若更早的 stale Run 仍可能执行，激活记录不能声称“全 lineage 从未并发”。
- 激活记录改为：`activationKind`、`sourceRunId`、`stopEvidenceId`、`checkpointId`、`targetRunId`，而不是一个 `stopProof: true` 布尔值。
- UI 应显示“本次交接的源 Run 已停止”，同时保留“更早未决 Run 可能仍在运行”的状态；不能笼统显示“执行可能重复”而抹掉已取得的证据。
- 上传唯一仍按当前有效 lease/epoch/holder 校验；仅“同一 epoch 一个上传者”不够，必须拒绝过期 epoch 与新 epoch 同时被接受。

### Q2：检查点与历史头

**接受，第一轮此处写错。** 我写“`coversThrough` 必须是 `historyHead` 的前缀”，这确实让 H100 通过 H120 的检查，反例没有被排除。

修正为：

```text
激活/续跑提交时：
checkpoint.coversThrough == lineage.historyHead
```

比较的是同一逻辑位置的规范化记录链摘要，不是“前缀包含”。`H100` 不是 `H120` 的合法启动条件。若检查点覆盖 H130 而 Hub 只有 H120，必须先验证并提交 121～130，使 head 与 cut 对齐，再条件激活；不能让未成为平台历史的前缀静默消失。预检后 head 推进，必须在与 lease/reservation 激活相同的原子裁决中重验。

`allow_history_gap` 若也创建新 lineage，就只是显式 fork 的产品入口，不能作为直接续写 X0 的豁免。

### Q3：检查点一致性

**接受拆分。** 第一轮把“捕获方式”和“停止证据”混成 `strong/weak`，这是错的。改为三个正交字段：

```text
recoverability = verified | partial
captureMode    = live | quiesced
stopEvidenceId = optional
```

- 两次扫描稳定只证明两个采样值相同；CAS 冻结只证明对象此后不变，二者都不证明“主记录 cut 与依赖闭包属于同一个 Agent 支持的恢复点”。需要按格式声明 cut 契约：已提交不可变前缀 + 可定位依赖版本，或 Agent 快照接口，或覆盖整个捕获窗口的协作排他。
- 运行中捕获只有在格式契约支持时才可标 `recoverability=verified`；否则只能是 `partial`，不能用于续跑。
- 规范化链只用于证明，不改写 CAS 原始字节。规范化规范要有版本、字段白名单、未知记录、数值/重复键处理、Codex `history_base` 逻辑顺序；平台历史消息与原生记录可能一对零/一对多，不能共用同一个 `recordCount` 而不记录映射。
- 受管进程归零后，用户立即续用原文件仍可能把用户新写入混入“最终包”；`strong` 需要覆盖这个窗口，不能只凭 Job 归零。
- UUID 改写是新能力，必须作为显式 fork-clone，保持父检查点，不能顺带进入普通恢复。

### Q4：决策表

**接受修正。** 第一轮表格中“他人活跃 + A tail 非空 → 全部 Fork”与“tail 完全相同 → synced/none”矛盾。修正后的互斥顺序：

| 当前租约 | 内容关系 | 结果 |
|---|---|---|
| 他人活跃 | A tail 为空，或 A 只是平台前缀 | `synced/stale, authority=none`；不 fork |
| 他人活跃 | A 含平台未有的记录 | fork 或等待；不授 X0 写权 |
| 自己活跃且 runtime 匹配 | 可按当前 head 合法续接 | 返回现有 lease/确认；不递增 epoch |
| 自己活跃 | 分歧、文件替换、未知前缀 | 停止追加，进入协调；不得用 holder 身份绕过内容校验 |
| 空闲/过期 | 完全相同 | `content=synced`；有显式写请求时另做 claim |
| 空闲/过期 | A 严格领先，共同 base 就是平台 head | Adopt，原子授新 epoch 并记录追加边界 |
| 空闲/过期 | A 是较旧前缀 | stale；无物理覆盖 |
| 空闲/过期 | 双方相对旧 base 已推进，A 包含平台头及额外尾部 | 明确选择默认 Fork 或经证明快进 |
| 空闲/过期 | 真正分歧 | Fork |

快进是产品策略，不是内容安全的必然结果；若启用，必须在同一事务校验 head 并记录 `fast_forward`，不能与“base 是旧 C”的 Fork 规则冲突。我撤回第一轮对 Codex 立场的推测。

### Q5：刷新与物理恢复

**接受限定。** “只刷新元数据”不能顺手把本地 head 改成远端 head，否则 UI 会把本地没有的内容显示成已同步。修正：

- 自动刷新只更新平台绑定、远端 head、显示状态和 `stale` 标记；本地 `observedHead` 保持最后一次实际观察值，不能伪推进。
- 物理恢复到原路径只能作为显式风险入口，不能因为用户确认就称为安全恢复；需要备份、隔离 home 或明确排他。
- 隔离 home 优先；同一 home 内同 UUID 的选择顺序不可依赖。
- 用户确认替代不了排他保证；协议只能说“用户承担风险”，不能说“已排除竞态”。

### Q6：权属条件、幂等与时间

**接受，第一轮的表和 SQL 不足以直接实现。** 修正：

- 所有有效写动作检查：认证主体、lineage、epoch、holder、runtime、适用 Run/copy、当前权限、未到期；history 还检查预期 head。
- 条件 SQL 必须包含 `runtime_id`、认证/授权条件、到期条件；不能只写 `epoch/holder/state` 三个谓词。
- 过期只有一个判定点：过期后的旧 E 不再 renew/上传。`grace` 只能用于 reconcile/重新申请，不能复活旧 E；删除“可 renew 到 expiresAt+grace”的表述。
- `stop_unknown` 留在 Run/监督维度，lease 状态只有 `idle/active/expired/reserved`。
- 幂等键使用固定作用域 `(principal, operationKind, requestId)`；`checkpointId/contentHash/copyId` 进入请求摘要，不进入唯一键。同键异摘要拒绝；重放先查既有结果。`history.batch` 增加 `batchId + expectedHead + resultingHead`，ACK 丢失重试返回首次结果。
- 时间：运行期用单调 deadline 判到期；墙钟只用于展示/审计。跨 Hub 重启没有可靠的通用公式；选择一个有界保守等待，或进入“时间未知、等待人工”状态，不能同时声称“不提前接管、不永久卡住”。频繁重启时可用性不保证，需要写明。
- 旧 epoch 的 `checkpoint.put` 不能推进当前 head；只能进入 Q7 的旧 Run 归档路径。

### Q7：停止证据跨重启

**接受分阶段持久化与归档出口。** 修正：

- 第一层归零证据可以先没有 manifest；后续冻结快照生成新的绑定记录，引用第一层证据摘要，不回改已签内容。
- 停止总超时不能把“已确认进程归零、只是 Hub 未 ACK”倒退成进程 unknown；进程事实和同步进度分开。
- 旧 epoch 的冻结包需要独立的归档提交路径：绑定 origin runtime/run/epochAtStop、证据、对象摘要，不要求旧 epoch 仍 active，不得改变当前 lease/head；待传 tail 通过 reconcile/fork 进入合法分支。
- 新实例只能 relay 已封存事实；不能读取已经续用的源文件补造旧最终快照。
- 设备签名只能证明“持有该设备密钥的实例”签署了载荷，不能独自证明是旧 runtime 而非复制凭据的新 runtime；受信 Runner 模型下依赖持久 sealed 记录，若要抗伪造需额外 runtime 证据。

### Q8：启动失败与 observed→managed

**接受，第一轮的两阶段顺序有漏洞。** 如果 Agent 在 `start.running` 之前就能恢复并执行工具，那么“先启动、后提升”会在没有 managed lease 的情况下产生实际执行；B 还可能在 reservation 未被阻止时取得新 epoch。

修正后的默认建议：

1. **先不支持 observed→managed 原地转换。** 存在 observed lease 时拒绝 managed start；用户显式释放/重新协调后再申请。busy 时结束新启动尝试，观察上传可重新申请。代价是短暂上传中断，必须明说，不能宣传无缝切换。
2. 若产品坚持无缝转换，reservation 必须绑定 `(copy, sourceEpoch, sourceRuntime, targetRun, targetRuntime, expiry)`，在 Hub 阻止竞争授权；并且 Agent 必须经实测存在“已打开会话但尚未执行任何恢复任务”的准备屏障，激活许可解除屏障后才允许工具动作。没有屏障就不能采用先执行后授权。
3. `processState` 之外增加 `sessionAcquired = never | yes | unknown`。`tree_zero` 只允许结束当前 Run；只有 `never` 才能断言 `not_started`。曾接管并写入记录后失败退出，必须保留历史与失败生命周期。
4. `native_busy` 不改变原用户 copy 的观察事实；copy 仍是 `user_observed`，失败的是新 Run。
5. 提升 ACK 丢失先查询已提交结果；reservation 消失可能表示已激活，不能直接当过期失败。激活后取消按 Run 停止/unknown 处理。

### Q9：适配器前提与 copy 身份

**接受，改为“持久注册身份 + 独立字段 + 按能力门禁”。**

- `copyId` 是持久平台注册身份；另存 `deviceId/machineId/homeId/fileInstanceId/fileGeneration/nativeKey/registeredAt`。`createdAt` 不能每次扫描重算。
- 文件 ID 变化不等于内容分歧；原子替换后要按内容关系重新判定 `synced/stale/fork`，不能只因 ID 变化就 Fork。
- 同一 home 的 Runner 互斥只协调 Runner，不约束未参与锁的用户 Agent；路径别名、不同 data-dir、命名空间都要覆盖。
- runtime 策略只能选一种并写清：已有活跃 runtime 时拒绝第二个，或显式替换并递增 generation/fence 旧者；所有授权动作核对 generation。复制凭据的恶意冒名不在当前安全保证内。
- 能力按功能门禁：原生排他、启动占用识别、运行中快照、独立 home、恢复格式、文件身份分别决定可启用能力；缺少稳定错误签名仍可走 `unknown`，缺少原生排他则不能宣称可信单写。
- 真实双启动、不同 data-dir、路径别名、原子替换、重装、重复凭据都要进入支持矩阵；未实测版本不能默认勾选。

### Q10：handoff 取消与迟到激活

**接受。** 修正：

- 激活前 cancel/expiry 可以终结 handoff；激活后 cancel 变成“停止目标 Run”的请求，不能直接清掉权属回 Idle；缺停止证明时走 unknown/过期 recovery。
- “cancel 与 acquire 只能一个成功”是错的。`cancel` 提交清空 reservation 后，C 的 `acquire` 再成功是合法串行结果；真正互斥的是同一 reservation 的 `cancel` 与 `activate`，以及同一 epoch 的竞争 grant。
- `activationGrace` 必须并入统一的 reservation 有效性判定；已取消/已被替代的 reservation 不能靠 grace 复活。
- 目标导入证明要区分“导入的源包 ID/计划”和“经 cwd/offset 改写后的目标字节摘要”；合法跨路径恢复不应因目标字节摘要不同而失败。
- 源 lease 与 handoff intent/reservation 分字段保存；prepare 后源仍可完成受约束的最终上传，源封存后才进入无源写权的 Reserved。

### Q11：输入、授权与保留

**接受。** 修正：

- 投递前先持久化 `dispatch_intent`（`inputId/attemptId/lineage/runId/epoch/runtime`），再写 PTY。intent 后任意崩溃都视为“可能已投递”，不自动转投新 Run，即使因此漏投。
- 状态拆分：`queued / dispatch_intent / pty_accepted / pty_partial / pty_unknown / transcript_observed / adapter_confirmed_result`。**`transcript_observed` 只是出现对应记录，不等于任务完成**；只有适配器能关联 inputId/任务 ID 的明确完成事件才提升为完成。重复相同文本不是可靠关联键。
- 已 dispatch 的输入只能标 `uncertain/abandoned`，不能用 `cancelled` 抹掉可能执行的事实；未 dispatch 且绑定旧 Run 的标 `needs_retarget`，等待明确重绑定策略。
- fork 创建、历史发布、对象引用发布、后续读取都校验当前授权；已持有 lease 不豁免撤销；不能删除本地文件来假装撤销完成。
- 没有可恢复包时允许创建明确的 **history-only/open fork**，它可展示历史但恢复被拒；若缺的恰是承诺引用的父历史/对象，则 fork 失败。删除由“是否仍被引用”决定，不由父 lineage 是否结束决定。

## 对 N1–N3 的回应

### N1：停止 bundle

**接受“分阶段传输、最终原子封存”。** 撤回“不能拆分上报”。修正为：

- 对象、历史、证据可以独立幂等接收；`sealStopBundle` 在一个事务里验证不可变引用已持久、历史前缀匹配、覆盖映射一致、来源 Run/epoch 合法，pin 依赖并写 sealed 记录。
- 普通 stop 与 handoff 的门槛分开：普通 stop 可以先发布进程事实，是否要求完整可恢复包才释放 Idle 需要明确产品承诺；handoff 的 Reserved-ready/activate 必须有完整 sealed bundle、有效 source epoch、匹配当前 head、目标导入确认。
- 旧 epoch bundle 不能转换当前租约；只能归档，并通过 reconcile/fork 处理尾部。
- 设备不能伪造“远端已 ACK”；上传字节不等于对象已发布。

### N2：decision token

**接受，撤回一次性上传令牌。** 正确规则：

- reconcile 的 grant 与 epoch 递增原子提交，返回有效 lease 身份；上传校验 `lineage/epoch/holder/runtime/copy`、有效期、授权、预期 head。
- 每批使用 `batchId + requestHash + expectedHead + resultingHead` 去重和排序；ACK 丢失重试返回首次结果。
- `decisionId` 只作为裁决追踪/幂等键，不强制一次性消费；若采用一次性 Adopt 提交 token，只能消费一次确定 tail，之后返回普通可持续 lease。
- 删除“是否允许无 decision 的观察上传”这个伪取舍；不可豁免的是“上传必须有有效授权”。

### N3：open fork

**接受。** 所有 lineage 统一执行“激活时重新校验 checkpoint 覆盖当前 head”，不为 open fork 特设豁免；`open`、`recoverability`、`historyHead`、`recoverableCheckpoint` 分开保存/派生。open 不等于永久不可恢复：若运行中确有可验证 cut，且覆盖当前 head，可以通过恢复前置校验，但新执行仍受 lease 与 Q1 分类约束。预检后 head 增长必须重验。

## 剩余分歧

第一轮的硬性错误已接受修正。剩余分歧主要是产品取舍，不是事实判断：

1. **observed→managed**：我建议先不支持原地转换（简单、安全、可解释）；Codex 也建议先简化。若产品要求无缝，需要实测准备屏障和 reservation 竞争规则。
2. **快进**：我建议默认 Fork，`fast_forward` 仅显式；Codex 认为可显式快进，不主张自动。两者可收敛为“默认 Fork，显式快进需证明前缀并 CAS”。
3. **同路径物理恢复**：我建议默认隔离 home，原路径只作为显式风险入口；用户确认不能提升为安全保证。
4. **停止包完整性门槛**：普通 stop 是否必须完整恢复包才释放 Idle，需要产品决定；handoff 必须完整。
5. **多 runtime/多 Runner**：默认单活；若支持多 runtime，必须定义 generation/fence 与 copy 所有权。
6. **配额与 history-only fork**：允许 history-only 分支，但不允许创建“声称可恢复却缺父对象”的 X1；配额不足时优先拒绝新增，不能静默驱逐被引用对象。

## 建议的下一步

1. 先把 Q2、Q6、Q8、Q10、Q11、N1、N2 的修正并入 `execution-protocol.md`：这些是状态、字段和原子提交规则，不是实现细节。
2. 再补一张“证据强度与可用能力”表：`recoverability / captureMode / stopEvidence / sessionAcquired / copy identity`，避免再用 `strong/weak` 一个词混合多个事实。
3. 对 Q8 的 observed→managed，默认采用“先拒绝原地转换”，把无缝转换列为待实测能力，而不是默认路径。
4. 把 Codex 的验收用例直接落成测试条目，尤其是：H120/C100 拒绝启动、激活提交点 head 推进重验、同 requestId 异 checkpoint 冲突、cancel→acquire 顺序成功、activate→cancel 转 stop、input intent 崩溃窗口、旧 epoch bundle 归档不释放新租约、open fork 动态重验。

本轮没有修改协议正文；上述规则在并入正文前仍是候选共识。
