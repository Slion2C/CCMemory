# 会话执行与同步协议（目标设计）

本文整理当前执行权模型与“Runner 实时观察本地会话、用户自行运行 Agent、跨设备接管、冲突分叉”的讨论结论，并纳入 2026-11-03 的产品决策基线。当前实现见 [execution-ownership.md](m1.1/execution-ownership.md) 和 [handoff.md](m1.1/handoff.md)；本文是目标设计，标注为“现状差距”的部分尚未实现。

本文是总体协议说明。细节补充、完整时序、特殊情况和验收见 [ADR-0003：会话执行与同步协议细节](adr/0003-session-execution-protocol-details.md)；讨论记录见 [docs/adr/discussions/](adr/discussions/)。文中引用的 `§6.2`、`§8.1`、`§11` 等均指该 ADR 的对应章节；本文末尾的概要和索引不改变 ADR 的章节编号。规则冲突时，以 ADR-0003 的字段、提交条件和异常分支为准。

2026-11-03 [执行协议框架](m1.1/execution-protocol-framework.md) 已接入 Hub 与 Runner，并提供旧执行数据的事务迁移和网页兼容视图。Handoff 仅是上层操作编排，底层不定义 Handoff 实体或阶段。真实 Codex/Claude 的原生占用确认能力尚未认证，按用户要求暂以受管 Worker 启动成功默认放行；具体实现与验证边界见该说明。

## 结论

1. **上传线性化**：同一 lineage 同时只有一个活跃写租约；只有 lease holder 能上传；旧 epoch 一律拒绝。平台不承诺执行唯一，也不承诺外部副作用恰好一次。
2. **本地单写者由 Agent 保证**：同一原生会话文件同一时刻只有一个 Agent 进程；Runner 不杀用户进程来抢占。Runner 必须能识别 `native_busy`，并与认证、版本、工作区、进程退出和未知失败区分。
3. **lineage、copy、lease 分离**：同一 lineage 可以有多份 copy；Adopt 只是让某份 copy 取得该 lineage 的写租约，不会把 X1 改名成 X0。同一份本地 copy 不能同时向两条 lineage 上传。`ObservedLease` 与 `ManagedLease` 都具备上传会话的能力；区别是 `ManagedLease` 还表示 Runner 已成功在本地接管会话运行实例，`ObservedLease` 可以在此条件下原地升级为 `ManagedLease`。
4. **租约过期不等于进程停止**：旧持有者可能仍在本地写文件，只能标 `stale writer`，不能标 `stopped`。
5. **有停止证明的 handoff 与无证明的 recovery 分开**：handoff 保证指定 source Run 的停止先于目标启动；recovery 允许旧执行者仍存在，默认需要显式确认后才启动受管执行。同一 Runner 的 observed → managed 升级不属于 recovery，按 6.2 先尝试启动。
6. **停止证明只覆盖它绑定的 source Run**：不能自动证明更早的 stale Run 已停止；激活记录必须引用 `sourceRunId` 和 `stopEvidenceId`。
7. **监督者负责正常结束**：Runner 正常退出前必须结束自己负责的受管会话（停止进程、封存证据、刷新历史/检查点、释放或保留租约）；异常退出只能标 stale / `stop_unknown`。
8. **检查点必须覆盖历史头才能直接续跑**：直接续写 lineage 要求 `checkpoint.coversThrough == lineage.historyHead`；否则返回 `checkpoint_lag`，只能等待或显式 fork。管理员只能创建带 `historyGap` 标记的新 lineage，不能强制从旧检查点续写 X0。
9. **冲突默认 fork**：双方在共同 base 后都有新增时保留双方，默认不合并、不覆盖；`fast_forward` 只作为管理员显式操作，必须逐条校验前缀。
10. **单设备单活跃 runtime**：默认每个设备只有一个活跃 Runner runtime；第二个实例被拒绝或显式替换并递增 generation 后 fence 旧者。复制凭据的恶意冒名不在当前安全保证内。
11. **引用必须保留**：被 fork、恢复或历史引用的父检查点、manifest 和 CAS 对象必须 pin；配额不足时拒绝新增或创建明确的 history-only fork，不能静默驱逐被引用对象。
12. **输入确认边界**：PTY 接收字节不等于 Agent 已执行；`transcript_observed` 不等于任务完成。未确认的投递不得自动转投其他 Run。

## 决策基线（2026-11-03）

| 决策 | 锁定行为 | 正文 |
| --- | --- | --- |
| 1. 无停止证明的 recovery | B 可自动取得 `ObservedLease`；受管启动默认需显式确认；管理员可强制，高风险仓库可禁止；UI 标 `stale` / `stop_unknown` | 6.3、8.4、11 |
| 2. 冲突处理 | 默认 Fork；`fast_forward` 仅管理员显式操作，要求空闲租约、严格前缀、逐条链哈希一致、同事务 CAS 与审计 | 7、8.14、11 |
| 3. 刷新与物理恢复 | 自动刷新只更新元数据；物理恢复默认隔离 home；同路径仅显式 `replace_local_copy`；已绑定 X1 的 copy 不静默改绑 | 6.3、8.8、11 |
| 4. observed → managed | 允许原地升级；保留 observed lease 先尝试启动，`native_busy` 则升级失败并保留观察租约；启动成功后再提交 managed lease；提交失败必须停止已启动进程 | 5、6.2、8.1 |
| 5. 正常停止与释放 | 进程、检查点、Hub 确认分层；普通 stop 在停止证据 + 最终历史后释放 Idle，检查点未完成记 `recoverable=false`；handoff 必须有 sealed bundle | 6.5、8.11、11 |
| 6. 单设备 runtime | 单活跃 runtime；第二个拒绝或显式替换并递增 generation/fence；home 级互斥；copy 身份持久注册 | 8.8、8.15 |
| 7. 保留与配额 | 父检查点/manifest/CAS 引用计数 pin；配额不足拒绝新增或创建 history-only fork；不静默驱逐被引用对象 | 8.16 |
| 8. 检查点落后 | `coversThrough == historyHead` 才能直接续跑；否则 `checkpoint_lag`，等待或 Fork；管理员只能创建 `historyGap` 新 lineage，不能强制续写 X0 | 8.9、11 |

## 1. 术语

| 术语 | 含义 |
| --- | --- |
| lineage | 平台逻辑会话，例如 X0；跨设备稳定，是历史与授权的归属 |
| copy | 某台设备上的原生文件实例；同一 lineage 可以有多份 copy |
| copyId | copy 的持久平台身份，绑定设备、home、文件实例和 native key |
| native key | Agent + 原生 session id，本机身份；跨设备可能重复 |
| managed run | Runner 通过 Worker / Windows Job 启动的进程，可停止、可取证 |
| native_busy | Agent 适配器确认目标原生会话已被其他进程占用，受管启动未接管 |
| local-user writer | 用户自行启动的 Agent；Runner 只能观察，不能控制 |
| nativeCut | 原生记录切点：完整记录边界、记录数、记录链哈希、适配器版本 |
| checkpoint C | 一致的 `(nativeCut, coversThrough, manifest, recoverability)` |
| coversThrough | 检查点覆盖到的平台历史位置及其记录链哈希 |
| historyHead | 平台已确认的 lineage 历史头 |
| recoverableCheckpoint | Hub 已知、可验证、依赖闭包完整的最新检查点 |
| recoverability | `verified`（可恢复）或 `partial`（只能展示，不能恢复） |
| captureMode | `quiesced`（已停止/排他）或 `live`（运行中捕获） |
| stopBundle | 停止证据 + 最终检查点 + 最终历史 + 封存签名 |
| writer lease | `(lineage, epoch, holder, mode, base, expiresAt)`，代表上传责任；mode 为 observed 或 managed |
| start reservation | 受管启动前的条件占位；不是 writer lease，不能上传；`sessionAcquired=yes` 后才提交 managed lease |
| common base | 双方最后一致的 checkpoint，分叉点 |
| fork X1 | 从 X0@C 派生的新 lineage，拥有独立执行权与上传通道 |
| open fork | 源 Agent 仍在写的分叉；增量持续上传，暂不要求最终原生包 |
| open | 源 Agent 仍在写、尚未封存最终检查点的状态；不是永久不可恢复豁免 |
| history-only fork | 只有历史可展示、没有覆盖 head 的可恢复包的分支 |
| historyGap | 新 lineage 明确标记其历史未覆盖原 lineage 当前 head |
| fast_forward | 管理员显式把 A 的额外尾部追加到 X0，必须逐条校验前缀 |
| sessionAcquired | 启动尝试是否真正接管会话：`never / yes / unknown` |
| runtime generation | 同一设备替换 Runner 实例时递增的代次，用于 fence 旧 runtime |

## 2. 不变量

- **本地唯一写者**：同一个原生会话文件，同一时刻只能有一个 Agent 进程。Runner 的受管启动遇到占用必须失败，不得杀掉用户进程来抢占。
- **占用错误可识别**：Agent 因用户进程占用而拒绝启动时，Runner 必须给出可区分的 `native_busy`；无法确认时走 `unknown` 保守路径，不能猜成 `native_busy`，也不能猜成可重试失败。
- **观察常驻**：Runner 在运行期间持续监控本地 Agent 会话文件，无论会话是受管还是用户自启、是否持有写租约；已选监听会话即使没有新增内容，也持续申请并维护 observed lease，标识由谁负责推送更新；仍须 Hub 校验内容关系、授权和唯一持有者。停止监听释放观察租约，Runner 重启后恢复监听选择。
- **一个 lineage 同时只有一个活跃 lease**。新持有者必须使用更大的 epoch；`epoch` 单调递增，不因过期、重启或切换持有者回退。
- **只有 lease holder 能上传**。Hub 在同一事务里校验 `leaseId/epoch/holder/runtime/copy`、有效期、授权和预期 head；旧 epoch 一律拒绝。
- **lease 过期 ≠ 进程停止**。旧进程可能仍在本地运行，只能标记 `stale writer`。
- **停止证明只来自受管监督**，且只覆盖其绑定的 source Run；不能证明更早的 Run，也不能证明用户自启进程。
- **监督者负责正常结束**。Runner 正常退出必须先结束它接管的受管会话并提交停止证明；不能只关闭 Job 句柄后离开。异常退出则进入 stale / `stop_unknown`，等待重连协调。
- **文件静默不等于停止**。不能用 mtime 或一段时间没有新增来伪造 `stopped`。
- **检查点覆盖历史头才能直接续跑**。`coversThrough != historyHead` 时只能等待或 fork。
- **冲突不覆盖**。双方在共同 base 之后都有新增时，保留双方，创建 fork；默认不自动快进。
- **分叉需要新身份**。fork 必须有新的 lineage / copy 身份；原生 UUID 冲突必须显式处理。
- **Adopt 不改变 lineage 身份**。X1 仍是 X1；同一份本地 copy 同一时刻只能绑定一条 lineage 用于上传。
- **交接不移除源副本**。交接只转移执行权与上传责任：停止源端受管 Run、提交停止证明与检查点、激活目标设备的新 epoch；源端原生文件保留为旧 copy，不删除、不截断。删除是独立的显式操作，不能作为交接的隐含步骤。
- **引用不静默删除**。被 fork/恢复引用的检查点、manifest、CAS 对象必须保留到引用归零。
- **无确认投递不转投**。PTY 字节接收、转录观察、任务完成是三个不同事实；结果未知的输入不得自动发给另一个 Run。
- **外部副作用不保证恰好一次**。协议只保证租约下的上传线性化；恢复、快进或重试不能撤销已经发生的外部调用。

## 3. 角色与本地唯一写者

```mermaid
flowchart LR
    subgraph HostA["主机 A"]
        UA["用户启动的 Agent<br/>local-user"]
        MA["Runner 受管 Agent<br/>managed"]
        FA["原生文件 copyA<br/>同一时刻只允许一个写者"]
        RA["Runner A<br/>观察 / 监督 / 无 X0 lease 时只读"]
        UA -->|"Agent 占用会话"| FA
        MA -->|"Worker + Job 占用会话"| FA
        RA -. 只读完整行 .-> FA
    end

    H["Hub<br/>lineage / writer lease / checkpoint"]
    RA <-->|"observer / lease / history"| H
    RB["Runner B"] <-->|"lease / history"| H
    RB -->|"按检查点物化"| FB["主机 B 的原生 copyB"]
    FB --> MB["B 的受管运行"]
```

要点：

- 本地占用由 Agent 保证，Runner 不是本地互斥的仲裁者。Runner 的职责是观察文件、上传历史、维护租约，以及在自己启动受管进程时尊重 Agent 的占用结果。
- Hub 只看到“哪个设备持有某条 lineage 的上传租约”，看不到用户进程。用户进程的活跃程度只能通过文件增长推断，不能据此证明进程存活或退出。
- **观察不等于上传权**：Runner A 没有 X0 lease 时，即使本地文件在增长，也不能把增量写入 X0；只能 `reconcile` 后进入 X1，或等待重新取得 lease。
- **刷新不等于上传**：A 的 UI 点击“刷新到最新”是从 Hub 拉取 X0 元数据/检查点，方向是 Hub → A；不会让 A 的本地增量进入 X0。

## 4. 本机副本状态

```mermaid
stateDiagram-v2
    [*] --> Absent
    Absent --> Materialized: pull / import / checkpoint
    Materialized --> ManagedStarting: Runner 启动受管 Run
    UserObserved --> ManagedStarting: 请求受管启动（observed 升级）
    ManagedStarting --> ManagedRunning: sessionAcquired=yes
    ManagedStarting --> Materialized: start_failed 且 processState=not_created/created_exited_tree_zero 且 sessionAcquired=never（无 observed lease）
    ManagedStarting --> UserObserved: native_busy / 升级失败（保留 observed lease）
    ManagedStarting --> ManagedStopped: start_failed 且 created_exited_tree_zero 且 sessionAcquired=yes
    ManagedStarting --> StopUnknown: 无法证明未创建或已归零
    ManagedRunning --> ManagedStopping: stop / handoff
    ManagedStopping --> ManagedStopped: 完整停止证明
    ManagedStopping --> StopUnknown: 证明缺失
    StopUnknown --> ManagedStopped: 同一 Runner 后续补齐
    Materialized --> UserObserved: 观察到用户 Agent 写入
    UserObserved --> Materialized: 用户声明退出 / 原生活跃度变化
    ManagedStopped --> UserObserved: 用户续用
    ManagedStopped --> Materialized: 空闲
    UserObserved --> StaleWriter: 租约过期或新 epoch 被取得
    ManagedRunning --> StaleWriter: Runner 离线且租约过期
    StaleWriter --> Forked: Hub 在共同 base 建 X1
    Forked --> UserObserved: 作为 X1 继续
    Forked --> ManagedRunning: 作为 X1 受管启动
```

说明：

- `UserObserved` 只表示“观察到用户 Agent 在写”，不表示已经证明进程存活；`UserObserved → Materialized` 描述原生活跃度变化，不是停止证明，也不自动取消监听责任；副本状态与观察租约分开。
- `StaleWriter` 是同步/授权状态，不表示进程已经退出。它仍可能在本地写文件。
- `ManagedRunning → StaleWriter` 只发生在 Runner 离线、租约过期、其他设备取得新 epoch 时。Runner 重连后必须先停止本地进程并补齐停止证明，才能把 Run 标成 `ManagedStopped`。
- `ManagedStopped → UserObserved` 表示正常停止后用户又在本机启动 Agent；如果此时 X0 的租约已被其他设备持有，一发现本地增长就进入 `StaleWriter`，新增内容进入 X1。仅监听、没有新增时不触发。
- `ManagedStarting → ManagedStopped` 且 `sessionAcquired=yes` 表示 Agent 曾接管会话并写入记录、随后进程树归零；它保留 Run 历史，但不能标成 `not_started`。只有 `sessionAcquired=never` 才允许按“未接管”处理；无 observed lease 时回到 `Materialized`，observed 升级时回到 `UserObserved`。
- `UserObserved → ManagedStarting` 是 observed lease 升级；`native_busy` / 升级失败时回到 `UserObserved` 并保留 observed lease。无 observed lease 的受管启动失败才回到 `Materialized`。
- `Forked` 表示本机 copy 被重新归属到 X1；原 lineage X0 由新持有者继续。`Forked` 不会因为之后 Adopt X0 而自动改回，必须显式解绑/换 copy。
- `recoverability` 不是副本状态：同一状态下既可能有覆盖 head 的检查点，也可能只有旧检查点；用独立字段表达。

## 5. Writer lease 状态

```mermaid
stateDiagram-v2
    [*] --> Idle
    Idle --> ManagedLease: 受管启动成功 + sessionAcquired=yes
    Idle --> ObservedLease: 观察者注册并获准
    ManagedLease --> Idle: 停止证据 + 释放
    ObservedLease --> Idle: 显式释放 / 空闲超时
    ObservedLease --> ManagedLease: 启动成功 + 升级提交 epoch+1
    ObservedLease --> ObservedLease: native_busy / 升级失败，保留观察
    ManagedLease --> Expired: 心跳超时
    ObservedLease --> Expired: 心跳超时
    Expired --> ManagedLease: 其他设备受管启动成功 + sessionAcquired=yes
    Expired --> ObservedLease: 其他设备取得 epoch+1
    ManagedLease --> Reserved: handoff 停止并封存 bundle
    Reserved --> ManagedLease: 目标导入确认 + activate + 启动成功
    Reserved --> Idle: 取消 / 过期 / 启动失败
```

说明：

- lease 状态只有 `Idle / ManagedLease / ObservedLease / Expired / Reserved`。`Reconciling` 是 copy 状态，不是 lease 状态；`StopUnknown` 是 Run/copy 状态，不是 lease 状态。
- `ObservedLease` 与 `ManagedLease` 都具有上传会话的能力，上传校验相同。`ObservedLease` 只表示当前 Runner 在观察并负责上传，不表示 Runner 已接管本地执行实例，也不代表执行独占；`ManagedLease` 还表示 Runner 已成功在本地接管并监督会话运行实例，因此具备进程控制和停止证明。
- “弱持有”只表示 `ObservedLease` 可过期、可释放、可被新 epoch 撤销，且不需要停止证明；它不表示多个 Runner 可以共享上传权，同一 lineage 仍只有一个有效 epoch。
- `ObservedLease` 可以原地升级为 `ManagedLease`。升级流程是“保留 observed lease → 尝试受管启动 → 启动成功后提交 mode 变更”：Agent 因本地进程占用而拒绝时，升级失败、Run 不启动、observed lease 保留；启动成功并确认 `sessionAcquired=yes` 后，Hub 在同一事务里校验 lease(E) 仍属于同一 holder/runtime/copy、未过期且未被 fence，然后把 lease 提升为 managed 并递增 epoch。
- 如果启动成功但 `lease.upgrade` 提交失败（observed lease 已过期、被新 epoch fence 或 runtime 不匹配），Runner 必须立即停止刚启动的进程并提交证据；不能留下没有 managed lease 的执行进程。无法证明停止时进入 `stop_unknown`。
- 无 observed lease 的受管启动在 `sessionAcquired=yes` 之前只持有 start reservation，不产生 `ManagedLease`；启动成功后才提交 managed lease，启动失败则取消 reservation。`ManagedLease` 不得被用来表示“尚未成功接管本地运行实例”的状态。
- `ObservedLease` 与 `ManagedLease` 一样按 lineage 唯一，不是“多观察者订阅”。不同 Runner 可以各自 watch 本地 copy，但同一 lineage 同时只能有一个 `ObservedLease` holder；其他 Runner 只能只读、等待或 fork，不能上传。`observer.register` 必须在事务里 CAS 当前 lease；活跃 holder 不同时返回 `authority=none`，再按 §7 决定 `synced / stale / fork`，不能因为“只是观察”而授予第二个 observed lease。
- 过期后旧持有者与新持有者可能同时认为自己在写，Hub 以 epoch 为准：旧 epoch 的上传一律拒绝。
- 过期后的旧 lease 不能续租或复活；只能 `reconcile` 或重新申请新 epoch。`grace` 只用于协调，不延长旧 epoch 的上传权。
- 旧持有者重连时先做 `reconcile`；`reconcile` 只返回内容关系与授权决定，不自行创建 fork。copy 进入 `Reconciling` 时，lineage 的 lease 可能仍由 B 活跃持有。
- `Reserved` 不是 Idle：handoff 源停止后，租约为目标保留；普通 stop 才释放为 Idle。
- 只有 `ManagedLease` 能进入 `Reserved`。`ObservedLease` 没有受管进程监督句柄，不能直接发起 handoff；必须先通过 6.2 的升级路径取得 `ManagedLease`，再按受管停止/handoff 流程处理。

## 关键流程概要

完整时序、异常分支和提交条件见 [ADR-0003：会话执行与同步协议细节](adr/0003-session-execution-protocol-details.md)。

- **用户本地运行**：Runner 只读监听本地会话文件；`observer.register` 取得 `ObservedLease` 后才能上传。租约在别的 Runner 手里时，本地增量不得写入 X0；按内容关系返回 `synced / stale / fork`。
- **受管启动**：存在 observed lease 时先尝试启动，`native_busy` 则保留 observed lease；无 observed lease 时先创建 start reservation，只有 `sessionAcquired=yes` 后才提交 `ManagedLease`。
- **失去租约或重连**：B 可以取得新 epoch；A 的本地新增按共同 base fork 到 X1，不能写回 X0。只有 `checkpoint.coversThrough == historyHead` 才能从检查点直接续跑，否则返回 `checkpoint_lag`。
- **在线交接**：源端停止并封存完整 `stopBundle` 后进入 `Reserved`；目标导入成功并启动确认后才提交 managed lease。
- **Runner 退出**：停止自己负责的受管 Run，提交停止证据、最终历史和检查点；无法证明停止时保持 `stop_unknown`，不误杀用户自启进程。
- **冲突处理**：默认 Fork，不自动合并或覆盖；`fast_forward` 仅管理员显式操作，要求空闲租约、严格前缀、逐条链哈希一致和同事务 CAS。

## 细节索引

| 主题 | 位置 |
| --- | --- |
| 完整时序（6.1～6.5） | ADR-0003 §6 |
| 失去租约后的协调决策表 | ADR-0003 §7 |
| 特殊情况（`native_busy`、`checkpoint_lag`、UUID、输入等） | ADR-0003 §8 |
| 协议动作与帧 | ADR-0003 §9 |
| 与当前实现的差距 | ADR-0003 §10 |
| 验收要点 | ADR-0003 §11 |
| 范围边界 | ADR-0003 §12 |
| 讨论记录 | [docs/adr/discussions/](adr/discussions/) |
