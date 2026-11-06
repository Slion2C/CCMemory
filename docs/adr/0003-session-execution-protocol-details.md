# ADR-0003：会话执行与同步协议细节

状态：目标设计，细节补充。日期：2026-11-03。

总体协议说明见 [execution-protocol.md](../execution-protocol.md)。本 ADR 保留原协议第 6～12 节的完整细节：关键时序、失去租约后的协调决策、特殊情况、协议动作、实现差距、验收要点和范围边界。

章节编号沿用原协议（§6～§12），因此正文中的 `§6.2`、`§8.1`、`§8.9` 等交叉引用仍指向本文对应小节。总体说明只保留结论、术语、不变量和状态模型；规则冲突时，以本文的字段、提交条件和异常分支为准。

## 2026-11-03 边界修订

2026-11-06 分歧处理修订：本文自动 fork / open fork 的历史隔离与上传授权继续保留，但自动产生的 X1 先作为原会话下的**待处理检查点分支**，不计入会话列表，也不能启动。用户显式选择“创建分支会话”后才开放运行；选择丢弃则删除该分支 Hub 数据并暂停该副本同步，保留本地原生文件和代码。此修订覆盖本文自动分叉立即成为新会话的旧产品行为。具体状态、兼容动作及验收见 [检查点分支](../m1.1/checkpoint-branches.md)。

Handoff 仅是上层对停止、检查点、恢复和启动操作的编排，不是领域实体，也不是底层协议状态机。本文时序中的 handoff 名称和关联 ID 属于编排层；底层只处理 Run、Copy、Lease、Reservation、Checkpoint 和停止证据，不接收 `handoff.*` 动作。本修订优先于此前将这些操作合列为协议帧的描述。当前实现和能力限制见 [执行协议框架](../m1.1/execution-protocol-framework.md)。

按用户后续指令，当前组装层临时以受管 Worker 启动成功默认通过原生占用确认，过程句柄标记为 `assumed-native-<runId>`。这是原生适配器完成前的运行策略，不代表已识别 `native_busy`；显式注入的确认能力仍需成功。

## 讨论记录

- [第一轮讨论稿](discussions/execution-protocol-debate.md)
- [DeepSeek 首轮答复](discussions/execution-protocol-debate-deepseek.md)
- [Codex 第二轮审查](discussions/execution-protocol-debate-codex-round2.md)
- [DeepSeek 第二轮答复](discussions/execution-protocol-debate-deepseek-round2.md)

这些讨论稿是形成过程记录，不是规范正文；其中的旧 SHA-256 和“协议正文”链接保留历史含义。

## 6. 关键时序

### 6.1 用户本地运行，Runner 观察上传

```mermaid
sequenceDiagram
    participant U as 用户
    participant A as Agent 用户启动
    participant F as 原生文件 copyA
    participant R as Runner A
    participant H as Hub

    U->>A: 启动会话 X0
    A->>F: 占用会话并追加 JSONL
    R->>F: 监听并读取完整行
    R->>H: observer.register(copyId, nativeCut, base=C, head=H0, historyHead)

    alt 租约空闲且 X0.head == C
        H->>H: 授予 observed lease(epoch=E)
        H-->>R: lease(E)
    else 租约被其他设备持有
        alt 本地 tail 为空或只是 X0 的前缀
            H-->>R: synced / stale, authority=none
            Note over R,H: 只更新元数据，不上传 X0
        else 本地 tail 含 X0 未有的记录
            H->>H: 创建 X1(parent=X0@C)
            H-->>R: fork(X1, epoch=1)
            Note over R,H: 本地增量只上传到 X1
        end
    end

    loop 每个完整行批次
        R->>H: history.batch(lease, batchId, expectedHead, resultingHead, lines)
        H->>H: 校验 lease/epoch/holder/runtime 与 expectedHead
        H-->>R: ack(offset, head)
    end

    U->>A: 退出
    Note over R,H: 仍选中监听时继续维护 observed lease
    U->>R: 停止监听
    R->>H: observer.release
```

要点：

- Runner 只读取完整 JSONL 行，不占用写权，也不尝试停止用户进程。
- 如果平台已经有别的活跃写者，Runner 不应把本地增量写进 X0，而是直接进入 fork 通道；如果本地 tail 为空或只是平台前缀，只做只读同步，不创建 X1。
- 用户进程仍在写时，X1 是 open fork；历史增量可以持续上传，最终原生包等进程退出或用户点击“固定检查点”后再导出。
- 没有 lease 时，A 的本地新增不会进入 X0；`reconcile` 的 `authority=claim` 才是上传授权，`content=synced` 不是。
- 同一份本地 copy 只能绑定一条 lineage 用于上传；如果它已经作为 X1 上传，不能在同一时刻再作为 X0 上传。
- 多个 Runner 并发争取同一 lineage 的 observed lease 时，Hub 以事务串行化：只有一个请求拿到 lease(E)，另一个得到 `authority=none`；没有有效 lease 的 `history.batch` 必须被拒绝，不能改变 X0 head。失败方若有 X0 未有的记录，只能先 `fork.create` 得到 X1，再从共同 base 上传。

### 6.2 受管启动、observed lease 升级与本地占用

```mermaid
sequenceDiagram
    participant Adm as 管理员
    participant H as Hub
    participant R as Runner
    participant A as Agent
    participant U as 用户进程

    Note over A,U: 用户进程可能已占用同一原生会话
    Adm->>H: start(X0, run, nativeKey, copyId)
    alt 该 copy 已有 observed lease(epoch=E)
        H-->>R: 批准升级尝试；observed lease(E) 保持有效
        R->>A: resume(nativeKey)
        alt Agent 成功接管会话
            A-->>R: sessionAcquired=yes
            R->>H: lease.upgrade(lease(E), run, sessionAcquired=yes)
            H->>H: 条件提交 managed lease(epoch=E+1)
            H-->>R: managed lease(E+1)
        else Agent 因用户进程占用拒绝
            A-->>R: native_busy
            R->>H: start_failed(reason=native_busy, processState=not_created, sessionAcquired=never)
            H->>H: 升级失败；Run failed/not_started；observed lease(E) 保留
        end
    else 无 observed lease
        H->>H: 创建 start reservation(run, epoch candidate E+1)
        H->>R: 下发启动
        R->>A: resume(nativeKey)
        alt Agent 成功接管会话
            A-->>R: sessionAcquired=yes
            R->>H: lease.activate(reservation, run, sessionAcquired=yes)
            H->>H: 提交 managed lease(epoch=E+1)
            H-->>R: managed lease(E+1)
        else Agent 因用户进程占用拒绝
            A-->>R: native_busy
            R->>H: start_failed(reason=native_busy, processState=not_created, sessionAcquired=never)
            H->>H: Run failed/not_started；取消 start reservation；不产生 managed lease
        end
    end
    Note over R,U: Runner 不杀用户进程；本地唯一写者仍由 Agent 保证
```

要点：

- **observed lease 可以直接升级为 managed lease**。它只代表当前 Runner 在观察和上传，不代表执行独占；升级不需要用户先释放观察租约。
- **`ManagedLease` 只在 `sessionAcquired=yes` 后提交**。无 observed lease 时，启动前只创建 start reservation；`native_busy` 或 `sessionAcquired=never` 时取消 reservation，不产生 managed lease。observed 升级时，observed lease 在尝试期间继续提供上传能力，成功后才提升为 managed。
- observed → managed 升级不是 recovery，也不是 handoff：它不声称旧用户进程已停止，而是先尝试启动并依赖 Agent 的本地占用检查；如果某个 Agent 允许并发，按 8.2 的外部写者兜底处理。
- 升级顺序是“先尝试启动，后提交提升”：observed lease 在尝试期间保持有效，B 不能取得新 epoch；如果 Agent 成功接管（`sessionAcquired=yes`），Runner 再提交 `lease.upgrade`，Hub 在同一事务里把 mode 改为 managed 并递增 epoch。
- 如果 Agent 因本地用户进程占用而拒绝，返回 `native_busy`、`processState=not_created`、`sessionAcquired=never`；这次升级失败，Run 标 `failed/not_started`，observed lease 保留，不启动任何受管进程。
- 如果启动成功但 `lease.upgrade` 提交失败（observed lease 已过期、被新 epoch fence 或 runtime 不匹配），Runner 必须立即停止刚启动的进程并提交证据；不能留下没有 managed lease 的执行进程。无法证明停止时进入 `stop_unknown`。
- 升级提交后，旧的 observed epoch 立即失效；Runner 必须用新的 managed epoch 重试未确认的 `history.batch`，不能用旧 epoch 的响应推进本地 cursor。
- `native_busy` 必须由 Agent 适配器确认，不能由通用启动失败推断；识别不了就归入 `unknown`，按 8.1 保守处理。
- `native_busy` 是独立的启动失败类别，不能与“进程启动后又退出”混用。
- 如果 Agent 先创建短命进程再退出，失败上报应带 `processCreated=true`、`processState=created_exited_tree_zero`、`sessionAcquired=never`；无法证明进程树归零时进入 `stop_unknown`。
- 只有 `sessionAcquired=never` 才能断言 `not_started`；曾经接管并写入记录后退出，必须保留 Run 生命周期和历史。
- 该 copy 的 observed lease 不因一次受管启动失败而撤销；失败的是新 Run，不是用户进程事实。
- 确认没有受管进程接管时，不需要停止证明；Run 不能进入 `stopped`，也不产生执行权。

### 6.3 A 释放或失去 X0 写租约、B 取得新 epoch、A 的本地副本继续增长

触发条件有两种；后续上传/协调规则相同，但停止证明不同：

- Runner A 正常停止受管会话，提交 `stopped` + 最终检查点 C，并释放写租约；
- Runner A 离线或心跳中断，租约过期。

```mermaid
sequenceDiagram
    participant A as Runner A
    participant UA as Agent A 用户启动
    participant H as Hub
    participant B as Runner B
    participant AB as Agent B 受管

    Note over A,H: A 正常停止（stopBundle + 释放）或离线导致租约过期
    B->>H: 申请 X0 写租约（检查点 C）
    alt C.coversThrough != X0.historyHead
        H-->>B: checkpoint_lag
        Note over B,H: 只能等待覆盖 head 的新包，或显式 fork X1
    else C 覆盖当前 head
        H->>H: 租约空闲/已过期，授予 ObservedLease(epoch+1)
        alt A 有停止证明（普通 stop / handoff）
            B->>AB: 从 C 物化并启动
            AB->>H: 推进 X0 历史与检查点
        else A 无停止证明（租约过期）
            B->>H: recovery.start(stopProof=false) 显式确认
            alt 用户/管理员确认且未被高风险策略禁止
                B->>AB: 从 C 物化并启动
                AB->>H: 推进 X0 历史与检查点
            else 未确认 / 策略禁止
                Note over B,H: 只有 ObservedLease，不启动受管执行
            end
        end
    end

    UA->>UA: 用户在 A 本地自行启动 Agent，继续写本地 X0 copy
    A->>A: Runner A 仍在线监听（或下次启动扫描）发现本地增长
    A->>H: reconcile(copyId, base=C, localHead=HA)

    alt 本地 tail 为空，或只是 X0 前缀
        H-->>A: synced / stale，只更新元数据
        Note over A,H: 不创建 X1，不写 X0
    else 本地 tail 含 X0 未有的记录，且 B 持有活跃租约
        H->>H: fork X1(parent=X0@C 或 A 覆盖到的 X0 head)
        H-->>A: fork(X1, epoch=1)
        A->>H: 上传 C 之后的增量到 X1
    else 本地 tail 含 X0 未有的记录，且租约空闲
        alt X0 在 C 之后未推进
            H-->>A: adopt，授予新 epoch
            A->>H: 存量与新增续写 X0
        else A 覆盖 X0 head 且只是严格领先
            H-->>A: 默认 fork；管理员可显式 fast_forward
        else 双方已分歧
            H-->>A: fork X1
        end
    end
```

要点：

- **监听对应更新责任**。Runner A 对已选监听副本持续申请并维护 observed lease，即使没有新增；只有 Hub 校验通过才取得授权。存在其他有效持有者时不抢占，新增仍按协调规则进入 fork 候选。
- **没有 lease 就不写 X0**。A 在线但没有 lease 时，本地增量不能上传到 X0；Hub 确认后创建 X1，A 只把这段增量上传到 X1。本地 Agent 仍然写同一份原生文件，“写 X1”指上传到 X1 这条平台 lineage，不是在本地另建文件。
- **刷新是拉取，不是上传**。A 的 UI“刷新到最新”只从 Hub 拉取 X0 元数据/检查点；它不授予 X0 写权，也不把 A 的本地增量写回 X0。
- 如果租约空闲且 X0 head 仍等于 C，A 可以申请新 epoch 并 Adopt，此时增量续写 X0；如果 tail 为空或只是前缀，按 synced / no-op 处理，不创建 X1。
- 是否写回 X0 由 lease 决定，不由 Runner 是否在线决定：A 在线但没有 lease 时不能写 X0；A 持有 lease 时（包括刚通过 Adopt 取得）才能写。
- 谁先取得 lease，谁拥有 X0；后到者只能 fork 或等待，不能双写。
- 无停止证明时，B 可以先取得上传租约，但受管启动必须显式确认；未确认时只有 `ObservedLease`，不执行，也不产生 `ManagedLease`。只有启动成功且 `sessionAcquired=yes` 后才提交 managed lease。管理员强制和高风险仓库禁止策略见 8.4。
- **Adopt 不改变 lineage 身份**。A 重新取得 X0 后启动的是 X0，不是之前创建的 X1；X1 仍独立存在。若 A 的本地 copy 已经绑定 X1 且有 X1 记录，不能用同一份 copy Adopt X0，必须使用另一份覆盖 X0 head 的 copy。
- **默认 Fork**。A 覆盖 X0 head 且严格领先时，默认仍创建 X1；只有管理员显式 `fast_forward` 才允许把额外尾部追加到 X0。规则见 8.14。
- A 的本地进程仍在运行时，X1 是 open fork；不能声称 A 已停止。
- 如果 A 之后要彻底结束本地进程，仍需按受管流程（如果它是受管进程）或用户手动退出（如果是本地自用）处理。

### 6.4 在线受管交接

```mermaid
sequenceDiagram
    participant H as Hub
    participant RA as Runner A
    participant RB as Runner B

    H->>RA: handoff.prepare(source=A, target=B, checkpoint rule)
    H->>H: 记录上层编排进度；启动时申请普通 reservation
    RA-->>H: source final history + stopBundle
    H->>H: 校验 source epoch / bundle / coversThrough，lease -> Reserved
    H->>RB: transfer_report(target plan)
    RB-->>H: target imported(sourcePackageId, transformPlan, coversThrough)
    H->>H: 校验导入结果与当前 head
    H->>H: activate reservation(epoch+1, target) 条件提交；Reserved 保持
    H->>RB: start target
    RB-->>H: sessionAcquired=yes
    H->>H: 条件提交 managed lease(epoch+1)
    RB-->>H: running
```

这条路径要求完整停止证明和目标导入确认；源端在 `stopped` 之后可以离线。它与 6.3 的区别：

- 6.4 是事前协调的 handoff，必须有完整 `stopBundle`，目标导入成功后才允许 activate；
- 6.3 是事后协调，不要求 reservation。正常停止可以提供停止证明，过期则没有；普通正常停止不等于 handoff，它释放 Idle，后续由 `reconcile` 决定 Adopt / Fork。

补充：

- `prepare` 时 reservation 与 source lease 分字段保存；源仍可完成受约束的最终上传，源封存后才进入 `Reserved`。
- 目标导入回报必须区分“源包 ID/变换计划”和“目标路径改写后的字节摘要”；合法 cwd 改写导致的目标摘要不同不应被拒绝。
- 激活事务重新校验 reservation generation、source bundle、目标导入、当前 head、授权；预检后 head 推进则拒绝。`activate` 只确认目标取得启动资格并保持 `Reserved`；目标 `sessionAcquired=yes` 后才提交 `ManagedLease`，启动失败则按 reservation 失败处理。
- 激活后取消不能直接清回 Idle；目标已启动时变成“停止目标 Run”的请求，尚未启动时取消 start reservation；缺停止证明时走 unknown/过期 recovery。
- `activate` 与 `cancel` 在同一 handoff/generation 上条件提交：cancel 先提交则 activate 拒绝；activate 先提交则 cancel 返回已激活并要求停止目标。
- `cancel` 成功后第三方再 `acquire` 是合法串行结果，不要求两者互斥。
- 目标离线、导入失败或 reservation 过期：源已停止则 lease -> Idle；其他设备可取得；handoff 标 failed。
- 目标导入成功但 `activate` 回包丢失：目标用 `handoffId` 重试；在统一 reservation 有效期内返回同一激活结果，超过后返回 `handoff_expired`，目标必须 reconcile/fork。
- 交接是一个操作组合，不是文件搬迁：结束源端受管 Run、提交停止证明、切换 lease 到目标更大 epoch、目标从 C 物化自己的 copy。源端原生文件保留为旧 copy，后续是否删除由用户/管理员显式决定，不能由交接流程自动完成。

### 6.5 Runner 正常退出

```mermaid
sequenceDiagram
    participant O as 服务管理器 / 用户
    participant R as Runner
    participant W as Worker / Job
    participant A as Agent
    participant H as Hub

    O->>R: SIGTERM / 正常停止
    R->>R: 停止接受新 Run 与输入投递
    loop 每个本 Runner 负责的受管 Run
        R->>W: 关闭输入，请求正常结束
        W->>A: 让 Agent 退出并写完最后记录
        R->>W: 等待进程树归零（有超时）
        alt 归零且历史已 flush
            W-->>R: 停止证据 + 最终 cursor
            R->>R: 冻结快照，封存 stopBundle
            R->>H: stopped(stopBundle)
            H->>H: Run=stopped，释放 lease 或进入 Reserved
        else 停止超时或无法证明
            R->>H: stop_unknown / stale writer
            H->>H: 不释放为 Idle；等待租约过期
        end
    end
    R-->>O: 退出
```

补充：

- 如果 Hub 不可达，Runner 仍要在本地停止进程，把停止证据、冻结快照和待传历史分别落盘到 `runner/runs/`，下次连接后幂等上报；不能因为网络失败留下无人监督的进程。
- 先尝试让 Agent 正常退出（关闭输入/中断），超时后再终止 Job；无论哪条路径，都必须验证整个 Job 的活跃进程为 0，并刷新历史到最终 cursor。
- **进程事实、检查点、Hub 确认分开**：已确认进程归零时，即使 Hub 未 ACK，也不能把进程状态倒退成 `unknown`；UI 分开显示“进程已停 / 检查点待同步 / 租约已释放”。
- **旧 epoch 的证据只能归档**：如果 B 已取得新 epoch，A 的旧 `stopBundle` 只能更新旧 Run/归档，不能释放 B 的当前租约。
- **普通 stop 与 handoff 的门槛不同**：普通 stop 在停止证据 + 最终历史确认后释放 Idle，即使检查点尚未传完；handoff 必须有完整 sealed bundle 才能进入 Reserved/activate。
- 用户自启会话不在此循环中：Runner 只停止观察、flush 已读历史、释放 observer lease，不停止用户进程。
- 与 6.4 的区别：6.4 是把执行权交接给目标设备；6.5 是 Runner 自己退出，必须结束会话，不能留下一个没有监督者的 Run。

## 7. 失去写租约后的协调决策表

设 C 为 A 最后确认的共同 base，`X0 head` 是平台当前历史头，`A tail` 是 A 在 C 之后的本地新增。所有判断在同一事务里完成，返回 `content` 与 `authority` 两部分。

| 平台租约状态 | 内容关系 | 结果 |
| --- | --- | --- |
| 活跃租约在 B | A tail 为空，或 A 只是 X0 前缀 | `synced/stale, authority=none`；只更新元数据，不 fork |
| 活跃租约在 B | A 含 X0 未有的记录 | **Fork X1**（或等待）；A 不写 X0 |
| 租约在 A 自己且 runtime 匹配 | 可按当前 head 合法续接 | 返回现有 lease/确认；不递增 epoch |
| 租约在 A 自己 | 分歧、文件替换或未知前缀 | 停止追加，进入协调；不得用 holder 身份绕过内容校验 |
| 空闲 / 已过期 | 完全相同 | `content=synced`；有显式写请求时另做 claim，不自动授权 |
| 空闲 / 已过期 | X0 在 C 后未推进，A 有 tail | **Adopt**：A 取新 epoch 续写 X0 |
| 空闲 / 已过期 | X0 在 C 后未推进，A 无 tail | No-op；A 释放 |
| 空闲 / 已过期 | X0 已推进，A 无 tail | A 是过期副本；只读或刷新元数据 |
| 空闲 / 已过期 | X0 已推进，A 覆盖 X0 head 且严格领先 | **默认 Fork**；管理员可显式 `fast_forward` |
| 空闲 / 已过期 | 双方相对 C 已分歧 | **Fork X1** |
| C 不是 X0 的祖先（文件重置/截断） | 任意 | Reject 或从最后共同祖先 Fork；禁止覆盖 |

补充：

- “活跃租约在 B”即使 B 还没有写入，也默认 Fork。因为 B 可能随时写入，A 的增量不能进入同一条 lineage。只有 B 显式让出（释放租约）后，A 才能按“无活跃租约”处理。
- 该表同样适用于在线实时协调：Runner A 不需要先离线再重连；只要发现本地增长且租约不在自己手里，就立即走 Fork / Reject。
- 如果 A 自己持有 observed lease 并请求受管启动，按 6.2 的升级路径处理，不套用本表“返回现有 lease、不递增 epoch”的结果。
- A 正常停止后若仍选中监听，会重新申请 observed lease。用户明确选择 B 启动时，A 让出观察责任且不在该启动期间抢回，B 再接续；之后 A 本地新增仍按冲突分叉规则处理。
- Adopt 时 A 的历史头成为 X0 的新头；B 的旧 copy 变成 stale，必须重新协调后才能上传。Adopt 不会把 X1 改名成 X0，也不会把 X1 的历史并入 X0。
- 任何情况下都不允许把整个本地文件从 offset 0 重传到 X0；这会把分叉前的内容重复写入。
- `fast_forward` 不是默认路径。它要求 X0 租约空闲/已过期、X0 head 是 A tail 的严格前缀、前缀逐条链哈希一致，并在同一事务里校验 head；否则只能 Fork。规则见 8.14。

## 8. 特殊情况

### 8.1 本地唯一写者由 Agent 保证，但占用错误必须可识别

用户实测表明，同一原生会话被占用时，Agent 会拒绝第二次启动。因此：

- Runner 把 `native_busy` 作为一等启动失败，而不是“启动后异常退出”。
- 识别发生在 Agent 适配器层，不能只看通用错误字符串。适配器需要根据退出码、stderr/stdout 的稳定签名、Agent 版本，以及受管进程是否真正接管会话，输出原因、进程状态和接管事实。
- 只有确认“会话被占用，且受管进程没有成功接管”时才允许取消 start reservation 并提示用户；如果这次启动来自 observed lease 升级，则保留 observed lease。若 managed lease 已经提交（`sessionAcquired=yes`），必须按停止/证据流程处理，不能直接当成未启动。识别不了就按 `unknown` 保守处理，不能猜测。
- 不需要通过杀用户进程来保证本地互斥；Runner 也不应尝试。
- 不要把这当成安全边界：不同 Agent 的行为需要分别验证；如果某个 Agent 允许并发并以新 session id 继续，那是一个新的 native key / copy，按新副本处理。

启动失败使用三个独立维度：

```text
reason ∈ { native_busy, auth_required, version_incompatible,
           workspace_invalid, process_exited, unknown }
processState ∈ { not_created, created_exited_tree_zero, created_alive_or_unknown }
sessionAcquired ∈ { never, yes, unknown }
```

| 失败类别 | 判定依据 | 处理 |
| --- | --- | --- |
| `native_busy` | 适配器确认会话被用户进程占用；受管进程未接管 | `processState=not_created` 或 `created_exited_tree_zero` 且 `sessionAcquired=never` 时取消 start reservation；若来自 observed 升级，保留 observed lease；Run 标 `failed/not_started`；无法证明时保持 `stop_unknown`；不产生停止证明 |
| `auth_required` | 启动前探针失败 | `not_created` 时取消 start reservation；若来自 observed 升级，保留 observed lease；提示登录后重试 |
| `auth_required` | 运行中进程报认证错误 | `created_alive_or_unknown`；不释放当前租约，按停止/unknown 处理 |
| `version_incompatible` | 启动前版本探测失败 | `not_created` 时取消 start reservation；若来自 observed 升级，保留 observed lease；提示升级或换设备 |
| `workspace_invalid` | 工作区/仓库检查失败 | 按预检失败处理；若来自 observed 升级，保留 observed lease；无 observed 时取消 start reservation |
| `process_exited` | 进程已创建并退出，Job 能证明进程树归零 | 记录退出证据；`sessionAcquired=never` 才能标 `not_started`；`yes` 时保留 Run 历史；已提交 managed lease 则按停止证据结束，未提交则归档 Run |
| `unknown` | 无法确认错误含义或进程状态 | 能证明未创建/已归零时取消 start reservation，observed 升级保留 observed；不能证明时保持 `stop_unknown` |

```mermaid
flowchart TD
    S["受管启动失败"] --> C{"适配器能识别错误签名？"}
    C -->|"native_busy"| B["native_busy"]
    C -->|"其他已知错误"| O["auth / version / workspace / ..."]
    C -->|"无法识别"| X["unknown"]

    B --> P{"processState？"}
    P -->|"not_created"| B1["无 observed lease：取消 start reservation<br/>有 observed 升级：保留 observed<br/>Run not_started<br/>sessionAcquired=never"]
    P -->|"created_exited_tree_zero"| B2{"sessionAcquired？"}
    B2 -->|"never"| B3["无 observed lease：取消 start reservation<br/>有 observed 升级：保留 observed<br/>Run not_started"]
    B2 -->|"yes / unknown"| B4["保留 Run 历史<br/>按停止/unknown 处理"]
    P -->|"created_alive_or_unknown"| B5["stop_unknown<br/>禁止接管"]

    X --> P2{"能否证明未创建或已归零？"}
    P2 -->|"能"| X1["无 observed lease：取消 start reservation<br/>有 observed 升级：保留 observed<br/>按未知失败提示"]
    P2 -->|"不能"| X2["stop_unknown<br/>禁止接管"]
```

注意：

- `native_busy` 与 `process_exited` 的区别是“是否成功接管会话”，不是“进程有没有出现过”。Agent 可能先创建短命进程再退出，但从未接管会话。
- `sessionAcquired=yes` 表示 Agent 已经打开会话并可能执行过工具；即使之后整树退出，也不能把它标成 `not_started`，必须保留历史、失败记录和停止事实。
- 每个 Agent 适配器都要有对应的失败探测测试；不能依赖本地化文案或单一版本的行为。
- 如果 `native_busy` 无法确认，仍应避免杀掉本地进程，同时把 Run 保持为不可接管状态，直到 Runner 能证明没有受管进程存在。
- 存在 observed lease 时，受管启动走升级路径：observed lease 在尝试期间保持有效，先尝试启动；`native_busy` 或 `sessionAcquired=never` 时升级失败并保留 observed lease；启动成功后再提交 `lease.upgrade`。
- 升级提交失败时，若进程已经启动，Runner 必须停止并提交证据；不能把“启动成功但提升失败”当成普通启动失败，也不能让进程无 managed lease 运行。

### 8.2 受管 Run 已运行时用户再次启动

- 正常情况下 Agent 直接拒绝，Runner 看不到第二次启动，受管 Run 不受影响。
- 如果某个 Agent 不拒绝并发，Runner 一旦发现文件出现不属于自己的写入（偏移异常、行交错、head 突变），应立即停止自己的受管进程，把 Run 标为 `external_writer` / `stop_unknown`，并禁止把两边输出合并进同一条历史。
- 这是安全兜底，不是主路径；主路径仍然是 Agent 的占用机制。

### 8.3 Runner 完全没有启动

- 平台看不到该设备的实时活动，也无法续租。用户本地照常运行，但平台历史可能长期滞后。
- Runner 下次启动时执行扫描：发现本地原生会话后注册 observer，带着 `copyId`、`base`、`nativeCut`、`historyHead` 进入协调；这时的“实时性”从扫描时刻开始。
- 如果本地从未有过检查点，平台只能以后续上传的历史为准，不能反推离线期间的完整原生状态。

### 8.4 Runner 离线，但本地用户进程继续

- observed lease 到期；B 可以取得新 epoch。
- A 的本地增量变成暂定内容；重连后按第 7 节处理，通常 fork。
- A 不能被标记为 `stopped`，也不能产生停止证明。
- **上传租约与受管启动分开**：没有停止证明时，B 可以自动取得 `ObservedLease` 并继续同步；但对 X0 的受管启动必须显式确认（`recovery.start(stopProof=false)`），默认不自动执行。
- 管理员可以强制启动；高风险仓库可以配置为禁止无证明恢复。UI 必须显示 `stale writer` / `stop_unknown`，并提示旧设备可能仍在执行、外部副作用可能重复。
- 显式确认只表示用户接受“旧执行者可能仍存在”的风险，不把 recovery 变成 handoff，也不产生停止证明。
- 同一 Runner 已持有 observed lease 时走 6.2 的升级路径；本节约束的是 B 在 A 租约过期后取得新 epoch 的 recovery。

### 8.5 受管进程在 Runner 离线时继续运行

- 与 8.4 相同的租约过期语义；B 仍可取得新 epoch。
- A 重连后先停止自己的进程并补齐停止证明，再把增量分叉到 X1；在补齐之前，它只能算 stale writer。
- 如果需要更强的 fail-closed，可在 Worker 里增加本地“死信开关”：超过租约期限没有 Runner 心跳就自行停止。这是产品策略，不是当前实现；本地自用进程无法使用该机制。

### 8.6 监听责任与租约释放

- 选中监听即请求承担更新责任；本地副本与 Hub 历史一致、租约空闲时，即使没有新增记录也取得 observed lease，空闲期间持续续签。
- 取消监听释放观察租约，保留文件和已同步历史，不停止用户自启进程。
- 多台 Runner 可发现或监听同一 lineage 的副本，但只有一个有效更新责任持有者，其余不得抢占或向原 lineage 无授权追加。过期/分歧副本仍先协调，不能靠选择绕过历史校验。
- 正常停止受管运行后，仍监听的 Runner 可以重新取得观察租约。用户明确选择另一 Runner 启动时，原观察者释放并暂停重新申领，目标等待释放后继续启动。
- 产品准备/恢复期间可以暂停观察责任申领；这不创建 Handoff 底层实体，也不更改停止证明要求。
- 观察租约在前端显示蓝色，执行租约（managed）显示绿色，无有效租约显示灰色；观察租约不证明 Agent 进程正在运行。

### 8.7 文件重置、截断与尾部一致

- C 必须能证明是祖先；头哈希不匹配、文件被重写或截断时，不能假设可以直接续接。
- 检查点使用记录级前缀链和依赖闭包，不使用 `FileHeadHash` 的 512 字节前缀或 mtime 作为祖先证明。
- 尾部完全一致时按记录链去重后返回 `synced`；是否授予写权是另一项 `authority` 判断，不能混用。
- 分叉上传必须从 C 开始，不能从 0 开始重传整个文件。
- 文件实例 ID 变化不等于内容分歧；替换后要重新校验内容关系，再决定 `synced / stale / fork`。

### 8.8 原生 UUID 冲突与 copy 身份

- A 的本地 X0 和 B 物化的 X0 可能共享同一个原生 session id。
- 平台用 `copyId` 区分；`copyId` 是持久注册身份，另存 `deviceId/machineId/homeId/fileInstanceId/fileGeneration/nativeKey/registeredAt`，不能每次扫描重算。
- 默认每个 copy 使用独立的 Agent home；原生 id 可以相同，因为 home 不同，启动时显式指定。
- 如果产品坚持共用 home，必须提供显式 `fork-clone`：复制文件、重写原生 id、重新计算记录链、创建新 lineage/copy、保留父检查点、备份原文件。它不能伪装成普通恢复。
- fork 后本地 copy 归属 X1；如果 A 之后要拉取 B 的 X0，必须使用另一份 copy 或显式断开 X1 绑定，不能静默覆盖 fork 的内容。
- 正常物化/恢复不改写原生记录内容；cwd 改写和显式 fork-clone 是列出的例外。
- 自动刷新只更新平台绑定、远端 head、显示状态和 `stale` 标记；本地 `observedHead` 保持最后一次实际观察值，不能伪推进到远端 head。
- 物理恢复默认写到隔离 home；同一路径覆盖只能是显式 `replace_local_copy`，要求用户先退出、没有受管 Run、备份原文件，失败时保留原文件。用户确认不能替代排他保证。
- 已绑定 X1 的 copy 不能静默改绑 X0；要拉取 X0 必须使用另一份 copy，或显式断开 X1 绑定并备份。

### 8.9 缺少检查点、`checkpoint_lag` 与最新可恢复包

“最新可恢复原生包”不是最新文件，也不是最新历史消息。它由以下部分组成：

```text
checkpoint {
  nativeCut: { offset, recordCount, chainHash, adapterVersion }
  coversThrough: { historyOffset, recordCount, chainHash }
  manifest: [ { path, size, digest, role, objectId } ]
  recoverability: verified | partial
  captureMode: live | quiesced
  stopEvidenceId?: string
}
```

- `coversThrough == lineage.historyHead` 才允许直接续跑。
- 运行中捕获只有在原生格式契约支持时才可标 `recoverability=verified`；否则只能是 `partial`，不能用于续跑。`captureMode=live` 本身不构成一致性证明。
- 如果 Hub 已确认 H120，但最新可恢复包只覆盖 H100，则 B 启动 X0 返回 `checkpoint_lag`；X0 的 101～120 保留，B 只能等待覆盖 H120 的新包，或显式从 C100 创建 X1。
- 如果包覆盖 H130 而 Hub 只有 H120，必须先验证并提交 121～130，使 head 与 cut 对齐，再条件激活；不能让尚未成为平台历史的前缀静默消失。
- “最新”按 `coversThrough` 在 lineage 历史链上的位置排序，只统计 `recoverability=verified`、依赖闭包完整、Hub 已接受的包。一个更新的 `partial` 包不算可恢复。
- 本地有更新包但未上传时，Hub 看不到它；B 能用的仍是 Hub 已知的最新可恢复包。UI 应分开显示“本地最新”和“平台已知最新”。
- 管理员可以创建带 `historyGap=true` 标记的 X1，保留 X0 的已确认历史；不能强制从旧检查点续写 X0。
- A 重连时，如果本地 101～120 与 X0 一致，可以在 120 之后按 lease 继续；如果本地缺少这段，A 与 B 一样只能从 C100 分叉。
- 只有历史、没有覆盖 head 的可恢复包时，可以创建明确标记的 `history-only fork`；它可展示历史，但恢复请求必须被拒绝。
- `open`、`recoverability`、`historyHead`、`recoverableCheckpoint` 分开保存；open fork 在恢复/激活时同样重验 `coversThrough == historyHead`，open 不等于永久不可恢复。

### 8.10 其它

- **交接遇到本地写者**：直接拒绝，提示先退出本机 Agent；没有停止证明就不能交接。
- **交接与源副本清理**：交接成功不自动删除源端原生文件；清理是独立操作，必须由用户/管理员显式发起，并确认平台已有可用检查点。交接流程中的任何步骤都不得删除、截断或覆盖源副本。
- **输入与终端**：本地自用会话没有 Worker/PTY，不能远程终端，也不能投递输入队列。
- **同一副本多个观察者**：数据目录锁应阻止同一台机器重复启动 Runner；如果出现多个，只有 lease holder 能上传。不同 Runner 的只读监听不构成第二个 `ObservedLease`；它们可以 watch 本地文件，但不能同时向同一 lineage 上传。不同 data-dir 观察同一 home 时，需要机器级 home 锁或 Hub copy 去重；同一 lineage 的多个 copy 仍只有一个有效 observed lease，其余 copy 走 `synced / stale / fork`。
- **强制接管**：管理员可以撤销已过期租约，但必须提示“旧设备可能仍在本地运行，其新增内容会分叉”，且不能声称旧进程已停止。
- **runtime 代次**：所有授权动作核对 `deviceId + runtimeId + generation`；旧 generation 的 release、start_failed、stop.evidence、checkpoint.put 只能更新旧 Run/归档，不能改变当前 lease。

### 8.11 Runner 正常退出与异常退出

- **正常退出**（SIGTERM、服务停止、用户主动关闭）：Runner 先停止接受新 Run 和输入投递，逐个结束自己负责的受管 Run，flush 历史，封存 `stopBundle`，提交停止证据和最终 checkpoint，释放或保留 lease，再退出。退出码应反映是否全部结束成功。
- **正常退出但 Hub 不可达**：Runner 仍要停止本地受管会话，把停止证据、冻结快照和待传历史分别落盘到 `runner/runs/`，下次连接后幂等上报；不能因为网络失败留下无人监督的进程。
- **停止超时或无法证明**：标记 `stop_unknown` / stale writer，不能提交 `stopped`；退出后租约自然过期，其他设备取得新 epoch 后，旧副本按 fork 处理。`stop_unknown` 只表示“没有停止证明”，不是“永远不能启动其他副本”。
- **异常退出**（崩溃、断电、强杀）：没有正常结束保证；重启后不得重放启动，已有 receipt 的 run 只能按 unknown 处理，等待停止证明或 fork。
- **用户自启会话**：Runner 不负责其进程生命周期，但在运行期间始终监控本地会话文件。正常退出前 flush 已读历史、释放 observer lease，不能误杀用户进程；退出后自然无法继续观察，下次启动会重新扫描并继续观察/协调。
- **受管 Run 的重启**：如果未来要支持“Runner 重启后受管会话继续运行”，必须显式实现 reattach，并保持对 Worker/Job 的有效监督句柄和 Worker 端点；默认不保留。没有 reattach 却留下受管进程，等同于异常退出。

### 8.12 正常停止后用户自启：B 持有 X0，A 本地仍在增长

这是 6.3 的重点场景，和“A 离线重连”不同：A 的 Runner 可能一直在线，也在监听文件，但它已经不再持有 X0 的写租约。

- 正常停止只结束受管进程并释放 lease，不删除本地原生文件；交接同样不移除源副本。用户仍可以在同一台机器上自行启动 Agent。
- Runner A 的监听是只读的，不等于持有 X0 写权。发现本地文件增长时，它必须先用 `reconcile` 查询当前租约；不能因为“我能看到文件”就继续向 X0 上传。
- 如果 B 已持有活跃租约，A 的增量全部上传到 X1，分叉点取 A 最后一次确认的共同检查点 C；A 不能把增量写回 X0，也不能抢占 B 的 epoch。
- 如果 B 尚未取得租约且 X0 head 仍等于 C，A 可以在同一事务里申请新 epoch 并 Adopt；谁先成功谁拥有 X0，后到者只能 fork 或等待。
- 如果 A 的 Runner 不在运行，则在下一次启动扫描时执行同样的协调；不存在“监听中自动续租”的隐式行为。
- **Adopt 不会把 X1 变成 X0**。如果 A 的本地 copy 已经绑定 X1 且有 X1 记录，A 不能用同一份 copy Adopt X0；要回到 X0，必须拉取 X0 到另一份 copy，或显式断开 X1 绑定并备份。
- 如果 A 声称已正常停止、但文件仍由 A 的受管进程写入，这是停止证明失效，必须转入异常路径，不能当作普通本地自启。

### 8.13 Hub 暂时不可达

- Hub 不可达不是退出条件，也不触发本地会话停止。Runner 继续在本地监督/观察，UI 显示“Hub 未连接”，并禁用需要 Hub 的功能：远程启动、交接、远程终端、输入队列、历史上传。
- 本地受管进程继续运行，Runner 保留本地监督句柄；心跳中断会让 lease 过期，但过期不等于停止。重连后按 lease 状态继续或协调，必要时 fork。
- 本地用户自启会话继续写文件；Runner 继续读取完整行，重连后上传或分叉。
- 只有收到外部正常退出指令（SIGTERM、服务停止、用户关闭）时，才进入 8.11 的退出流程。

### 8.14 快进（`fast_forward`）

- 默认不启用。双方在 C 后都有新增时，默认 Fork。
- 只有管理员显式操作才允许，且必须同时满足：
  - X0 租约空闲或已过期；
  - X0 当前 head 是 A tail 的严格前缀；
  - 前缀逐条记录链哈希一致，不是仅长度相同；
  - 在同一事务里校验 head 并追加额外尾部；
  - 记录 `fast_forward` 审计事件，注明操作者、base、旧 head、新 head。
- 如果 A 的 tail 与 X0 完全一致，返回 `content=synced, authority=none`，不创建 X1，也不自动授予写权。
- 如果 A 只是 X0 的旧前缀，标记 `stale`，不做物理覆盖。
- 真正分歧（同一位置记录不同）时禁止快进，只能 Fork。
- 快进不影响 X1 的身份；如果之前已经创建 X1，快进只处理 X0，不会合并 X1。

### 8.15 单设备单 runtime 与 copy 身份

- 默认每个设备只有一个活跃 Runner runtime。第二个 runtime 要么被拒绝，要么走显式替换：递增 `runtime generation`，fence 旧者。
- 所有授权动作核对 `deviceId + runtimeId + generation`；旧 generation 的请求不能改变当前 lease。
- 同一原生 home 增加机器级互斥（OS named mutex 或 home 旁锁文件），覆盖路径别名、不同 data-dir 和用户/服务命名空间。它只协调 Runner，不约束未参与锁的用户 Agent。
- `copyId` 是持久注册身份；`fileInstanceId` 变化时重新校验内容关系，不能只凭 ID 变化就 Fork。
- 复制 `device.json` 的第二个实例会被 fence；恶意冒名不在当前安全保证内。
- 能力按功能门禁：原生排他、启动占用识别、运行中快照、独立 home、恢复格式、文件身份分别决定可启用能力；缺少稳定错误签名时走 `unknown`，缺少原生排他时不能宣称可信单写。
- 多 runtime 按 copy 分配所有权暂不支持；如果未来支持，必须定义 copy 去重、generation 和授权规则。

### 8.16 保留、配额与 history-only fork

- 被 fork、恢复或历史引用的父检查点、manifest 和 CAS 对象必须 pin，直到引用归零。
- 删除由“是否仍被引用”决定，不由父 lineage 是否结束决定。
- 配额不足时优先拒绝新增 fork，或创建明确标记的 `history-only fork`；后者可展示历史，但 `recoverability=partial`，恢复请求必须被拒绝。
- 如果缺少的正是承诺引用的父对象，fork 直接失败，不能创建不可恢复的 X1。
- 不能为腾配额静默驱逐仍被引用的对象。

### 8.17 输入、授权与 fork 后归属

- 输入状态：`queued / dispatch_intent / pty_accepted / pty_partial / pty_unknown / transcript_observed / adapter_confirmed_result / cancelled / failed`。
- 投递前先持久化 `dispatch_intent`（`inputId/attemptId/lineage/runId/epoch/runtime`），再写 PTY；intent 后任意崩溃都视为“可能已投递”。
- `pty_accepted` 只表示字节被接收；`transcript_observed` 只表示出现对应记录；只有适配器能关联 inputId/任务 ID 的明确完成事件才提升为完成。重复相同文本不是可靠关联键。
- 已 dispatch 的未知/部分投递不得自动转投其他 Run；只能标 `uncertain/abandoned`。未 dispatch 且绑定旧 Run 的输入标 `needs_retarget`，等待明确重绑定策略。
- fork 创建、历史发布、对象引用发布、后续读取都校验当前授权；已持有 lease 不豁免撤销。
- 没有可恢复包时允许创建 `history-only fork`，但必须明确标记不可恢复；不能把它标成可直接续跑。

## 9. 底层协议动作与上层编排

以下为目标协议的概念动作；已实现的底层动作通过 `POST /api/hub/protocol/actions` 承载，具体支持范围见实现说明。网页兼容接口 `POST /api/hub/executions/{key}` 属于上层。所有改变权属的动作统一携带：

```text
{ lineageId, epoch, holderId, runtimeId, copyId, requestId, requestHash }
```

Hub 在单个事务里做条件更新；影响 0 行即 `fenced`。旧 epoch 只能更新其绑定的旧 Run/归档，不能释放或改变新 lease。幂等键作用域为 `(principal, operationKind, requestId)`，`requestHash` 单独校验请求体；同键异摘要拒绝。所有写动作同时检查认证/授权、runtime generation、lease 有效期和预期 head。

| 动作 | 方向 | 关键字段 | 幂等 / 条件 |
| --- | --- | --- | --- |
| `observer.register` | Runner → Hub | copyId, nativeKey, nativeCut, base, head, historyHead | `(copyId, requestId)`；返回 lease 或 synced/fork |
| `observer.heartbeat` | Runner → Hub | lease, head, active, nativeCut | 当前 epoch/holder/runtime；过期后只能 reconcile |
| `observer.release` | Runner → Hub | lease, reason | 当前 epoch/holder；不产生停止证明 |
| `lease.upgrade` | Runner → Hub | lease(epoch E), runId, sessionAcquired, processHandle | 当前 observed lease + 同 holder/runtime/copy；启动成功后提交 managed lease(epoch E+1) |
| `lease.activate` | Runner → Hub | reservationId, runId, sessionAcquired, processHandle | 当前 start reservation + 同 holder/runtime/copy；`sessionAcquired=yes` 后提交 managed lease(epoch+1) |
| `history.batch` | Runner → Hub | lease, batchId, expectedHead, resultingHead, lines | `(leaseId, batchId)`；ACK 丢失重试返回首次结果 |
| `reconcile` | Runner ↔ Hub | copyId, base, localHead, tailDigest, requestId | 同一事务返回 `content` 与 `authority`；重复返回同一决定 |
| `fork.create` | Hub → Runner | parentLineage, parentCheckpoint, copyId, reason | `(parentLineage, checkpointId, copyId, requestId)` 唯一 |
| `checkpoint.put` | Runner → Hub | nativeCut, coversThrough, manifest, recoverability, captureMode | 当前 lease；旧 epoch 进入归档路径 |
| `start_failed` | Runner → Hub | reason, processState, sessionAcquired, processCreated, treeExited | `(runId, requestId)`；释放条件见 8.1 |
| `stop.evidence` | Runner → Hub | runId, epochAtStop, evidence, checkpoint, finalHistory | 当前 epoch 释放；旧 epoch 归档 |
| `stopBundle.seal` | Runner → Hub | evidence, checkpoint, finalHistory, signature | 事务内验证引用/覆盖/来源；整体幂等 |
| `fast_forward` | Hub → Runner | base, expectedHead, extraTailDigest | 空闲租约 + 前缀逐条一致 + 审计 |
| `archive.stale` | Runner → Hub | runId, epochAtStop, bundle | 旧 epoch 归档；不改变当前 lease/head |
| `runtime.register` | Runner → Hub | deviceId, runtimeId, generation, machineId | 单活；旧 generation fence |
| `input.dispatch_intent` | Runner → Hub | inputId, attemptId, lineage, runId, epoch, runtime | 投递前持久化；重放返回既有状态 |

补充：

- `lease.upgrade` 只能由持有 observed lease 的 Runner 在 `sessionAcquired=yes` 后提交；`lease.activate` 只能由持有 start reservation 的 Runner 提交。两者都只在 `sessionAcquired=yes` 后产生 `ManagedLease`；`native_busy` / `sessionAcquired=never` 不提交，失败时取消 reservation 或保留 observed lease。提交失败时必须停止已启动进程并提交证据。
- `checkpoint.put` 的 `coversThrough` 必须与 `nativeCut` 一致；一个检查点不能声明覆盖它没有的原生记录。
- `history.batch` 必须带 `batchId`、`expectedHead`、`resultingHead`，不能只带 `base`；ACK 丢失后重试返回首次结果，不重复追加。
- 并发 `observer.register` 只有一个不同的注册请求获得租约；同一 `(copyId, requestId)` 的重试返回同一结果。未持有当前 lease 的 `history.batch` 一律拒绝，不能用“本地文件更新”作为上传依据；旧 epoch 的 `checkpoint.put` 只能进入归档路径，不能推进当前 head。
- `start_failed` 的 `reason` 与 `processState` 是两个维度；只有 `processState` 能证明未创建/已归零时才释放。
- `stopBundle.seal` 可以先分别接收对象、历史、证据，最终在事务里封存；不要求单条网络消息原子传输。
- 旧 epoch 的 `checkpoint.put`/`stop.evidence` 只能进入归档路径，不能推进当前 head 或释放新租约。

### 9.1 上层接力编排

以下是编排接口的阶段名称，不是底层动作或持久实体。编排层以通用 requestId、Run ID 和检查点引用关联步骤，按条件组合底层操作。

| 编排操作 | 方向 | 关联信息 | 上层职责 |
| --- | --- | --- | --- |
| `handoff.prepare` | Hub → Runner | sourceRun, targetCopy, reservation | 写 reservation，不改变 source lease |
| `handoff.imported` | Runner → Hub | sourcePackageId, transformPlan, coversThrough | 绑定 reservation generation |
| `handoff.activate` | Hub → Runner | handoffId, targetRun | 条件提交；重复返回同一激活结果 |
| `handoff.cancel` | Hub ↔ Runner | handoffId, reason | 激活前终止；激活后转为停止目标 |

## 10. 实施前差距（历史基线）

下表保留协议制定时的代码基线；实体迁移、Runner 切换和当前仍缺少的原生能力以 [执行协议框架](../m1.1/execution-protocol-framework.md) 为准。

| 目标概念 | 当前实现 | 差距 |
| --- | --- | --- |
| lineage / copy | `Execution.Key` + `Run.NativeKey`（[execution.go](../../internal/sessions/execution.go)） | 没有 copy 与 lineage 维度 |
| writer lease | `OwnerVersion` + `RunClaim`（[execution.go:24](../../internal/sessions/execution.go#L24)） | 只有受管 Run，没有 observed lease / Reserved / runtime generation |
| observed → managed 升级 | 无 | 没有保留 observed lease 的启动尝试、`native_busy` 回退和 `lease.upgrade` 提交 |
| 观察者通道 | `workspaceSync.sendHistory` 与 `Executor.Claim` | 未绑定会话正常上传；已绑定且非 owner 直接跳过，不报告本地增长、不创建 fork；正常停止后用户自启的增量会被静默忽略 |
| 正常停止与释放 | `stopped` 只在 handoff 流程内更新 Handoff / Run（[execution.go:205](../../internal/sessions/execution.go#L205)）；没有独立停止 / 释放动作 | 需要独立 stopBundle、普通 stop 与 handoff 的分层释放 |
| stale writer | `Fence` 拒绝旧 claim（[execution.go:119](../../internal/sessions/execution.go#L119)） | 没有 stale 状态；`Recover` 只把受管 Run 标为 `stop_unknown`（[execution.go:297](../../internal/sessions/execution.go#L297)） |
| 协调与分叉 | `FenceRejected` 停止受管进程（[runner/execution.go:341](../../internal/runner/execution.go#L341)） | 没有 reconcile / fork API，也没有副本血缘 |
| 检查点覆盖 | 交接停止时导出原生包；`FileHeadHash` 只读 512 字节（[tail.go](../../internal/storage/sessionfs/tail.go)） | 没有 `nativeCut`/`coversThrough`/`recoverability`；不能用 512 字节头证明祖先 |
| `checkpoint_lag` | 无 | 没有 `coversThrough == historyHead` 的激活前置条件，也没有等待/分叉分支 |
| `fast_forward` | 无 | 没有显式快进动作、前缀逐条校验或审计 |
| `native_busy` | 启动失败路径统一处理，适配器只返回通用启动错误 | 没有错误分类与稳定签名，无法区分会话占用、认证、版本、工作区和未知失败 |
| Agent 启动错误分类 | `agents/claude`、`agents/codex` 负责原生格式与启动参数 | 需要 `ClassifyStartError` / 版本探测；Worker 退出路径要保留退出码和 stderr/stdout 指纹 |
| Runner 退出生命周期 | `Client.Run` 在 defer 中调用 `Executor.Close`，`ManagedProcess.Close` 只关闭 Job 句柄（[client.go:61-64](../../internal/runner/client.go#L61-L64)、[execution.go:374](../../internal/runner/execution.go#L374)） | 没有停止输入、flush 历史、封存 stopBundle、提交停止证明或释放租约；`KILL_ON_JOB_CLOSE` 会杀进程，但 Hub 仍可能显示 `running` |
| 单设备单 runtime | `datalock` 只锁 data-dir | 没有 runtime generation、home 级互斥或复制凭据 fence |
| 引用保留 | 内容对象有引用模型 | 没有 fork/checkpoint 的 pin 与 GC 防悬空规则 |
| 输入确认 | 输入队列与 PTY 投递 | 没有 dispatch_intent、部分写、observed/executed 的分离 |
| 原生绑定唯一性 | `execution_bindings(device_id, native_key)` | 没有 copy id，无法表达同 UUID 的两份分支 |

## 11. 验收要点

- 用户本地启动会话、Runner 在线时，历史能按 lease 持续上传；Runner 不能控制该进程。
- 用户进程占用会话时，Runner 发起受管启动得到 `native_busy`，Run 不进入 `stopped`，执行权不变；已有 observed lease 不被撤销。
- 受管启动失败能区分 `native_busy`、认证、版本、工作区、进程退出与 `unknown`；只有证明未创建/已归零时才取消 start reservation，且不会因此产生 `ManagedLease`。
- 每个 Agent 适配器都有会话占用失败测试；Agent 升级后错误签名变化时，测试能暴露分类退化。
- A 离线超过租约、B 从检查点接管后，A 重连得到 fork X1；X0 与 X1 的历史都完整，旧 epoch 上传被拒绝。
- A 正常停止并释放租约后，B 取得 X0；即使用户在 A 本地自行启动 Agent、A 的 Runner 仍在监听，A 的增量也必须 fork 到 X1，不能写回 X0。
- A 仅监听本地文件、没有本地新增时，不占用 X0 写租约；B 可以先取得并负责 X0 上传。
- 只有受管 Run 能提交停止证明；本地自用会话不能发起交接。
- 交接成功后源设备原生文件仍存在，只是不再持有 lease；目标设备从检查点物化自己的 copy，整个交接流程没有隐式删除。
- Hub 暂时不可达时 Runner 不主动退出、不停止本地会话；UI 显示未连接，需要 Hub 的功能禁用，本地进程继续。
- Runner 正常退出时，所有本 Runner 负责的受管 Run 都停止并提交停止证明，Hub 显示 `stopped`，租约释放或进入 Reserved。
- Hub 不可达或停止超时时，停止证据落盘并可在重连后幂等重放；无法证明的 Run 不能标记 `stopped`，重启后不重放启动。
- 用户自启会话不因 Runner 退出被误杀；Runner 只释放 observer lease。
- 文件重置或头哈希不匹配时不会覆盖平台历史。
- 原生 UUID 冲突时，本地 fork 副本与后续拉取的 X0 不会互相静默覆盖。
- 无停止证明时，B 可自动取得 `ObservedLease`，但不会自动启动受管 X0；显式确认后才启动，管理员强制和高风险仓库禁止策略都生效，UI 显示 stale/stop_unknown。
- H120/C100 场景：B 启动 X0 返回 `checkpoint_lag`，X0 的 101～120 不变；B 选择 fork 后 X1 从 C100 开始。
- open fork 恢复/激活时同样重验 `coversThrough == historyHead`；open 不被当作永久豁免。
- H130 包到达而 Hub 只有 H120 时，先提交 121～130 或拒绝激活，不能静默丢前缀。
- 激活提交点 head 从 120 推进到 121 时，使用 C120 的激活被拒绝。
- 默认 Fork 生效；`fast_forward` 只在管理员显式操作且前缀逐条一致时成功；分歧时拒绝。
- 自动刷新不改变本地原生文件字节、大小和 mtime；本地 `observedHead` 不被伪推进到远端 head。
- 物理恢复默认落在隔离 home；同路径覆盖缺少显式 `replace_local_copy` 标记时被拒绝。
- 同路径覆盖已绑定 X1 的 copy 时被拒绝，要求使用另一份 copy 或显式断开并备份。
- 存在 observed lease 时受管启动走升级：`native_busy` 时升级失败、Run 不启动、observed lease 保留；启动成功后才提升为 managed lease；升级提交失败时已启动进程被停止。
- 升级尝试期间 observed lease 保持有效，B 不能取得新 epoch；升级提交后旧 observed epoch 的上传被拒绝。
- `ObservedLease` 与 `ManagedLease` 都对当前 lineage 具备上传能力；只有 `ManagedLease` 表示 Runner 已在本地成功接管会话运行实例。
- 无 observed lease 的启动失败只取消 start reservation，不产生 managed lease；只有 `sessionAcquired=yes` 后才提交 managed lease。
- 两个 Runner 同时为同一 lineage 注册 observer：只有一个取得 observed lease；另一个返回 `authority=none`，按内容关系进入 `synced / stale / fork`，不能上传。
- 两个 Runner 并发注册并同时尝试上传：只有 lease holder 的批次推进 X0 head；失败方的批次被拒绝，若走 fork 则只推进 X1。
- 普通 stop 在停止证据 + 最终历史确认后释放 Idle；检查点未完成时标 `recoverable=false`；B 无覆盖 head 的检查点时不能启动；handoff 必须有 sealed bundle。
- 每设备第二个 runtime 被拒绝或显式替换并 fence 旧 generation；复制 device.json 的实例不能取得 lease。
- 配额不足时 fork 失败或产生 history-only fork；被引用对象不被 GC；history-only X1 恢复请求被拒绝。
- 输入 `dispatch_intent` 后崩溃不会自动转投 B；`transcript_observed` 不显示任务完成。
- Adopt 不把 X1 改名成 X0；同一 copy 不能同时向两条 lineage 上传。

## 12. 不在本文范围

- 历史合并与自动冲突解决。
- 代码、分支与工作区内容的跨设备传输。
- 凭据、登录与模型会话的迁移。
- 直接重写 Agent 原生文件字节（显式 fork-clone 的 UUID 改写是单独能力，不属于普通恢复）。
- 外部副作用的恰好一次语义。
- 多 runtime 按 copy 分配所有权的完整方案。

## Hub 会话与显式监听接入修订（2026-11-03）

Hub 的产品列表以 lineage 为稳定会话身份；本地发现只上报候选元数据，用户选中后才注册副本并同步历史。本文的常驻观察规则作用于已纳入管理的副本；受管生成的副本自动纳入监听。Handoff 仍仅是上层操作编排。

会话本身没有并行产品表：标题、Agent 与更新时间属于 lineage 状态，候选与监听选择使用类型化的 `protocol_listening` 记录。管理员启动先写一个 pending Run 作为意图（`origin=hub`），Runner 认领后才转 `initializing`/`starting`；取消启动或准备失败只记录 `not_started` 与失败原因，不产生停止证据。旧执行视图的接力目标同样是 pending Run，但不带 Hub 启动标记，由接力流程导入并注册其副本，两者不能互相准备。

首次新建的 lineage 可以在空历史、无有效租约且无未结束运行时，使用 `init.reserve` 预留初始化 Run；此时没有物理 Copy，也没有写租约。监督者可用 `init.heartbeat` 续期，并在隔离 home 内生成原生文件后通过 `copy.register`、`init.bind_copy` 绑定；随后才允许 `lease.activate`。初始化终端由该 Run/Reservation 围栏保护；到期只能转 `stop_unknown`，不能重放进程。`init.stop` 需要实际监督者的进程树归零证据，不因租约或预留到期伪造停止。

普通停止在最终历史和停止证据确认后可先释放租约。已冻结的最终包可以晚于 stop 上传；只有原 epoch、原 Run/Copy、当前无新租约且包覆盖停止时历史头时，才可补成可恢复检查点，否则仅归档。来自其他 runtime 或旧 epoch 的包不改变新持有者。

Hub 新建、导入选择、目标 Runner 与启动意图位于组装后的产品编排层，不引入另一份历史、运行权或 Handoff 状态模型。

### 监听责任恢复后的最终检查点补传

普通停止后，同一 Runner/Copy 若已恢复 observed lease，仍允许补齐先前已冻结的最终检查点：必须绑定当前已停止 Run 的原已签发 Claim，且覆盖位置同时等于停止证据和当前 Hub 历史头。新的管理租约、其他持有者或历史头推进均不适用该例外，不得借补传覆盖后续运行。

### Linux 受管运行的停止证明

停止证明接受 `windows-job` 与 `linux-pid-namespace` 两种监督者，均要求输入关闭、对应 Run/epoch 和受管进程树归零；不接受普通进程组、父进程退出或租约过期作为替代。

Linux 在 exec Worker 前创建独立 user/PID namespace，由 Worker 担任 namespace init。内核在 init 退出时终止其余后代，Runner 等待 init 被回收后才报告零；活跃 namespace 只报告保守的非零值。该选择避免依赖容器中通常不可写的 cgroup，也能覆盖脱离进程组的子进程。无法创建 namespace 时拒绝启动，不授予 managed lease。测试容器显式开放所需 namespace 系统调用，具体部署权限与验证边界见 [双容器端到端测试](../m1.1/container-e2e.md)。
