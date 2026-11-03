# 会话执行与同步协议（目标设计）

本文整理当前执行权模型与“Runner 实时观察本地会话、用户自行运行 Agent、跨设备接管、冲突分叉”的讨论结论。当前实现见 [execution-ownership.md](m1.1/execution-ownership.md) 和 [handoff.md](m1.1/handoff.md)；本文是目标设计，标注为“现状差距”的部分尚未实现。

## 结论

1. 同一原生会话文件在本地只有一个写者：要么 Runner 启动的受管进程，要么用户自己启动的 Agent。该互斥由 Agent 自身的会话占用保证，Runner 不通过杀进程来竞争。Runner 必须能识别“Agent 因会话被用户进程占用而拒绝启动”这类错误（`native_busy`），并与认证缺失、版本不兼容、工作区错误、进程启动后异常退出等失败区分；否则无法正确决定是否释放租约、是否允许重试、是否需要停止证明。
2. 平台只协调跨设备、跨副本的上传责任，用 writer lease（写租约）+ epoch 表达；受管 Run 额外拥有进程控制与停止证明，本地自用会话只有观察与租约。
3. 租约过期不等于进程停止。旧持有者可能仍在本地写文件，平台必须把它标记为 stale writer，而不是 stopped。
4. 旧 epoch 永远不能写回原 lineage；冲突默认 fork，不覆盖、不合并。
5. 受管 Run 的停止证明只能由持有原始监督句柄的同一个 Runner 实例给出；本地自用进程没有停止证明，不能发起交接。
6. 受管会话的生命周期归当前 Runner 监督者所有：Runner 正常退出前必须结束自己负责的会话（停止进程、收集证据、刷新历史/检查点、释放租约）；异常退出无法保证时只能标记 stale / `stop_unknown`，不能声称会话已正常结束。

## 1. 术语

| 术语 | 含义 |
|---|---|
| lineage | 平台逻辑会话，例如 X0；跨设备稳定，是历史与授权的归属 |
| copy | 某台设备上的原生文件实例；同一 lineage 可以有多份 copy |
| native key | Agent + 原生 session id，本机身份；跨设备可能重复 |
| managed run | Runner 通过 Worker / Windows Job 启动的进程，可停止、可取证 |
| native_busy | Agent 适配器确认目标原生会话已被其他进程占用，受管启动未接管 |
| local-user writer | 用户自行启动的 Agent；Runner 只能观察，不能控制 |
| checkpoint C | 一致的 `(history offset, file head hash, native manifest)` |
| writer lease | `(lineage, epoch, holder, mode, base, expiresAt)`，代表上传责任 |
| common base | 双方最后一致的 checkpoint，分叉点 |
| fork X1 | 从 X0@C 派生的新 lineage，拥有独立执行权与上传通道 |
| open fork | 源 Agent 仍在写的分叉；增量持续上传，暂不要求最终原生包 |

## 2. 不变量

- **本地唯一写者**：同一个原生会话文件，同一时刻只能有一个 Agent 进程。Runner 的受管启动遇到占用必须失败，不得杀掉用户进程来抢占。
- **占用错误可识别**：Agent 因用户进程占用而拒绝启动时，Runner 必须给出可区分的 `native_busy`；无法确认时走 `unknown` 保守路径，不能猜成 `native_busy`，也不能猜成可重试失败。
- **观察常驻**：Runner 在运行期间持续监控本地 Agent 会话文件，无论会话是受管还是用户自启、是否持有写租约；监控本身不产生写权。只有 Runner 退出才暂停，下次启动重新扫描并恢复。
- **一个 lineage 同时只有一个活跃 lease**。新持有者必须使用更大的 epoch。
- **只有 lease holder 能上传**。Hub 在同一事务里校验 `epoch` 与 `base`，旧 epoch 一律拒绝。
- **lease 过期 ≠ 进程停止**。旧进程可能仍在本地运行，只能标记 `stale writer`。
- **停止证明只来自受管监督**。只有持有原始 Worker / Job 句柄的同一个 Runner 实例才能证明进程树归零、输入关闭。
- **监督者负责正常结束**。Runner 正常退出必须先结束它接管的受管会话并提交停止证明；不能只关闭 Job 句柄后离开。异常退出则进入 stale / `stop_unknown`，等待重连协调。
- **文件静默不等于停止**。不能用 mtime 或一段时间没有新增来伪造 `stopped`。
- **冲突不覆盖**。双方在共同 base 之后都有新增时，保留双方，创建 fork。
- **分叉需要新身份**。fork 必须有新的 copy / lineage 身份；原生 UUID 冲突必须显式处理。
- **交接不移除源副本**。交接只转移执行权与上传责任：停止源端受管 Run、提交停止证明与检查点、激活目标设备的新 epoch；源端原生文件保留为旧 copy，不删除、不截断。删除是独立的显式操作，不能作为交接的隐含步骤。

## 3. 角色与本地唯一写者

```mermaid
flowchart LR
    subgraph HostA["主机 A"]
        UA["用户启动的 Agent<br/>local-user"]
        MA["Runner 受管 Agent<br/>managed"]
        FA["原生文件 X0<br/>同一时刻只允许一个写者"]
        RA["Runner A<br/>观察 / 监督"]
        UA -->|"Agent 占用会话"| FA
        MA -->|"Worker + Job 占用会话"| FA
        RA -. 只读完整行 .-> FA
    end

    H["Hub<br/>lineage / writer lease / checkpoint"]
    RA <-->|"observer / lease / history"| H
    RB["Runner B"] <-->|"lease / history"| H
    RB -->|"按检查点物化"| FB["主机 B 的原生副本"]
    FB --> MB["B 的受管运行"]
```

要点：

- 本地占用由 Agent 保证，Runner 不是本地互斥的仲裁者。Runner 的职责是观察文件、上传历史、维护租约，以及在自己启动受管进程时尊重 Agent 的占用结果。
- Hub 只看到“哪个设备持有某条 lineage 的上传租约”，看不到用户进程。用户进程的活跃程度只能通过文件增长推断。

## 4. 本机副本状态

```mermaid
stateDiagram-v2
    [*] --> Absent
    Absent --> Materialized: pull / import / checkpoint
    Materialized --> ManagedStarting: Runner 启动受管 Run
    ManagedStarting --> ManagedRunning: Agent 进程已启动
    ManagedStarting --> Materialized: start_failed 且证明未接管
    ManagedStarting --> StopUnknown: 无法证明进程未创建或已归零
    ManagedRunning --> ManagedStopping: stop / handoff
    ManagedStopping --> ManagedStopped: 完整停止证明
    ManagedStopping --> StopUnknown: 证明缺失
    StopUnknown --> ManagedStopped: 同一 Runner 后续补齐
    Materialized --> UserRunning: 用户自己启动 Agent
    UserRunning --> Materialized: Agent 退出
    ManagedStopped --> UserRunning: 用户续用
    ManagedStopped --> Materialized: 空闲
    UserRunning --> StaleWriter: 租约过期或新 epoch 被取得
    ManagedRunning --> StaleWriter: Runner 离线且租约过期
    StaleWriter --> Forked: Hub 在共同 base 建 X1
    Forked --> UserRunning: 作为 X1 继续
    Forked --> ManagedRunning: 作为 X1 受管启动
```

说明：

- `StaleWriter` 是同步/授权状态，不表示进程已经退出。它仍可能在本地写文件。
- `ManagedRunning → StaleWriter` 只发生在 Runner 离线、租约过期、其他设备取得新 epoch 时。Runner 重连后必须先停止本地进程并补齐停止证明，才能把 Run 标成 `ManagedStopped`。
- `ManagedStopped → UserRunning` 表示正常停止后用户又在本机启动 Agent；如果此时 X0 的租约已被其他设备持有，一发现本地增长就进入 `StaleWriter`，新增内容进入 X1。仅监听、没有新增时不触发。
- `Forked` 表示本机副本被重新归属到 X1；原 lineage X0 由新持有者继续。

## 5. Writer lease 状态

```mermaid
stateDiagram-v2
    [*] --> Idle
    Idle --> ManagedLease: 受管 Run 启动并获准
    Idle --> ObservedLease: 观察者注册并获准
    ManagedLease --> Idle: 停止证明 + 释放
    ObservedLease --> Idle: 空闲超时或用户释放
    ManagedLease --> Expired: 心跳超时
    ObservedLease --> Expired: 心跳超时
    Expired --> ManagedLease: 其他设备取得 epoch+1
    Expired --> ObservedLease: 其他设备取得 epoch+1
    Expired --> Reconciling: 旧持有者重连
    Reconciling --> Idle: Adopt 或 Discard
    Reconciling --> Forked: 旧持有者有分叉内容
    Forked --> Idle: 新 lineage 建立租约
```

说明：

- epoch 单调递增，不因过期、重启或切换持有者而回退。
- `ManagedLease` 与 `ObservedLease` 的区别只在进程控制和停止证明；上传校验相同。
- 过期后旧持有者与新持有者可能同时认为自己在写，Hub 以 epoch 为准：旧 epoch 的上传一律拒绝。
- 旧持有者重连时先进入 `Reconciling`，由 Hub 决定 Adopt、Discard 或 Fork，Runner 不自行裁决。

## 6. 关键时序

### 6.1 用户本地运行，Runner 观察上传

```mermaid
sequenceDiagram
    participant U as 用户
    participant A as Agent 用户启动
    participant F as 原生文件
    participant R as Runner A
    participant H as Hub

    U->>A: 启动会话 X0
    A->>F: 占用会话并追加 JSONL
    R->>F: 监听并读取完整行
    R->>H: observer.register(base=C, head=H0)

    alt 租约空闲且 C 是 X0 祖先
        H->>H: 授予 observed lease(epoch=E)
        H-->>R: lease(E)
    else 租约被其他设备持有
        H->>H: 创建 X1(parent=X0@C)
        H-->>R: fork(X1, epoch=1)
        Note over R,H: 本地增量只上传到 X1，不写 X0
    end

    loop 每个完整行批次
        R->>H: history.batch(lease=E, base, head, lines)
        H->>H: 校验 epoch 与 base
        H-->>R: ack(offset, head)
    end

    U->>A: 退出
    R->>H: observer.idle / release
```

要点：

- Runner 只读取完整 JSONL 行，不占用写权，也不尝试停止用户进程。
- 如果平台已经有别的活跃写者，Runner 不应把本地增量写进 X0，而是直接进入 fork 通道。
- 用户进程仍在写时，X1 是 open fork；历史增量可以持续上传，最终原生包等进程退出或用户点击“固定检查点”后再导出。

### 6.2 受管启动遇到本地占用

```mermaid
sequenceDiagram
    participant Adm as 管理员
    participant H as Hub
    participant R as Runner
    participant A as Agent
    participant U as 用户进程

    U->>A: 已占用同一原生会话
    Adm->>H: start(X0, run, nativeKey)
    H->>H: 授予 managed lease(epoch+1)
    H->>R: 下发启动
    R->>A: resume(nativeKey)
    A-->>R: session busy
    R->>H: start_failed(reason=native_busy, processCreated=false)
    H->>H: Run 标记 failed / not_started，释放租约
    Note over R,U: Runner 不杀用户进程；本地唯一写者仍由 Agent 保证
```

要点：

- `native_busy` 必须由 Agent 适配器确认，不能由通用启动失败推断；识别不了就归入 `unknown`，按第 8.1 节保守处理。
- `native_busy` 是独立的启动失败类别，不能与“进程启动后又退出”混用。
- 如果 Agent 先创建短命进程再退出，失败上报应带 `processCreated=true`、`treeExited=true`；无法证明进程树归零时进入 `stop_unknown`。
- 确认没有受管进程接管时，不需要停止证明；Run 不能进入 `stopped`，也不产生执行权。
- 平台 UI 应提示“本机会话被用户进程占用”，并给出等待退出或改为本地观察的选项。

### 6.3 A 释放或失去 X0 写租约、B 取得新 epoch、A 的本地副本继续增长

触发条件有两种，后续协调相同：

- Runner A 正常停止受管会话，提交 `stopped` + 最终检查点 C，并释放写租约；
- Runner A 离线或心跳中断，租约过期。

```mermaid
sequenceDiagram
    participant A as Runner A
    participant UA as Agent A 用户启动
    participant H as Hub
    participant B as Runner B
    participant AB as Agent B 受管

    Note over A,H: A 正常停止（stopped + 检查点 C + 释放租约）或离线导致租约过期
    B->>H: 申请 X0 写租约
    H->>H: 租约空闲/已过期，从 C 授予 epoch+1
    B->>AB: 从 C 物化并启动
    AB->>H: 推进 X0 历史与检查点

    UA->>UA: 用户在 A 本地自行启动 Agent，继续写本地 X0 副本
    A->>A: Runner A 仍在线监听（或下次启动扫描）发现本地增长
    A->>H: reconcile(base=C, localHead=HA)
    H->>H: 校验 C 为祖先；确认 X0 活跃租约在 B

    alt 本地 tail 为空
        H-->>A: no-op / stale，刷新本地副本
    else 本地 tail 非空且 B 持有活跃租约
        H->>H: fork X1(parent=X0@C)
        H-->>A: fork(X1)
        A->>H: 上传 C 之后的增量到 X1
    else 本地 tail 非空但 X0 未推进且租约空闲
        H-->>A: adopt，授予新 epoch
    end
```

要点：

- **监听不等于持有写租约**。Runner A 可以一直 watch 本地文件；只有发现本地新增、且 X0 租约空闲/可取得时，才申请 observed lease。否则只做只读观察，新增进入 fork 候选。
- A 正常停止时释放的是受管 lease，不会因为“仍在监听”而自动续租；否则 B 永远无法在 A 空闲时取得 X0。
- 当 B 持有 X0 的活跃租约时，A 的本地增量不能上传到 X0；Hub 确认后创建 X1，A 只把这段增量上传到 X1。本地 Agent 仍然写同一份原生文件，“写 X1”指上传到 X1 这条平台 lineage，不是在本地另建文件。
- 如果租约空闲且 X0 head 仍等于 C，A 可以申请新 epoch 并 Adopt，此时增量续写 X0；如果 tail 为空，按 stale / no-op 处理，不创建 X1。
- 是否写回 X0 由 lease 决定，不由 Runner 是否在线决定：A 在线但没有 lease 时不能写 X0；A 持有 lease 时（包括刚通过 Adopt 取得）才能写。
- 谁先取得 lease，谁拥有 X0；后到者只能 fork 或等待，不能双写。
- A 的本地进程仍在运行时，X1 是 open fork；不能声称 A 已停止。
- 如果 A 之后要彻底结束本地进程，仍需按受管流程（如果它是受管进程）或用户手动退出（如果是本地自用）处理。

### 6.4 在线受管交接（现有流程）

```mermaid
sequenceDiagram
    participant H as Hub
    participant RA as Runner A
    participant RB as Runner B

    H->>RA: prepare handoff
    RA-->>H: transfer_report(source preflight)
    H->>RB: transfer_report(target plan)
    H->>RA: stop + flush
    RA-->>H: stopped(stop evidence + checkpoint C)
    H->>H: activate(epoch+1, target)
    H->>RB: start target
    RB-->>H: running
```

这条路径仍要求完整停止证明；源端在 `stopped` 之后可以离线。它与 6.3 的区别是：6.3 没有停止证明，因此不是交接，而是租约过期后的派生与分叉。

交接是一个操作组合，不是文件搬迁：

- 结束源端的受管 Run（停止进程、flush 历史、提交停止证明），得到检查点 C。
- Hub 在同一事务里把 lineage 的活跃 lease 切到目标设备的更大 epoch。
- 目标设备从 C 物化出自己的原生副本并启动；它得到的是新的 copy，不是源文件的移动。
- 源端原生文件在交接后仍然保留，只是不再持有 lease，成为旧 copy；后续是否删除由用户/管理员显式决定，不能由交接流程自动完成。
- 不在交接中删除源副本：目标启动失败时源副本仍可能是唯一可用副本；保留源副本也是后续 stale / fork 协调的依据。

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
            W-->>R: 停止证明 + 最终 cursor
            R->>H: stopped(evidence + checkpoint)
            H->>H: Run=stopped，释放 lease
        else 停止超时或无法证明
            R->>H: stop_unknown / stale writer
            H->>H: 不允许接管，等待租约过期
        end
    end
    R-->>O: 退出
```

补充：

- 如果正常退出过程中 Hub 不可达，Runner 仍要在本地停止进程，把停止证据和最终 cursor 写入 `runner/runs/`，下次连接后幂等上报；不能因为网络失败留下无人监督的进程。
- Hub 暂时不可达本身不是退出条件：Runner 应继续本地运行，界面显示 Hub 未连接，需要 Hub 的功能不可用；重连后恢复同步与协调。
- 先尝试让 Agent 正常退出（关闭输入/中断），超时后再终止 Job；无论哪条路径，都必须验证整个 Job 的活跃进程为 0，并刷新历史到最终 cursor。
- 用户自启会话不在此循环中：Runner 退出前 flush 已读历史、释放 observer lease，不停止用户进程；重启后重新扫描并继续观察。
- 与 6.4 的区别：6.4 是把执行权交接给目标设备；6.5 是 Runner 自己退出，必须结束会话，不能留下一个没有监督者的 Run。

## 7. 失去写租约后的协调决策表

设 C 为 A 最后确认的共同 base，`X0 head` 是平台当前历史头，`A tail` 是 A 在 C 之后的本地新增。

| 平台租约状态 | X0 在 C 之后 | A 在 C 之后 | 结果 |
|---|---|---|---|
| 活跃租约在 B（managed 或 observed） | 任意 | 有 | **Fork X1**；A 不写 X0 |
| 活跃租约在 B | 任意 | 无 | A 是过期副本；只读或刷新 |
| 无活跃租约 / 已过期 | 无新增 | 有 | **Adopt**：A 取新 epoch 续写 X0 |
| 无活跃租约 / 已过期 | 无新增 | 无 | No-op；A 释放 |
| 无活跃租约 / 已过期 | 有新增 | 有 | **Fork X1** |
| 无活跃租约 / 已过期 | 有新增 | 无 | A 过期；刷新 |
| C 不是 X0 的祖先（文件重置/截断） | 任意 | 任意 | Reject 或 Fork；禁止覆盖 |
| 两侧 tail 完全一致 | 任意 | 有且相同 | Adopt / 去重 |

补充：

- “活跃租约在 B”即使 B 还没有写入，也默认 Fork。因为 B 可能随时写入，A 的增量不能进入同一条 lineage。只有 B 显式让出（释放租约）后，A 才能按“无活跃租约”处理。
- 该表同样适用于在线实时协调：Runner A 不需要先离线再重连；只要发现本地增长且租约不在自己手里，就立即走 Fork / Reject。
- 监听本身不产生租约。A 正常停止后即使仍在 watch X0，X0 的 lease 仍是 Idle；B 可以先取得。之后 A 本地再增长，按“活跃租约在 B + A 有 tail”处理。
- Adopt 时 A 的历史头成为 X0 的新头；B 的旧 copy 变成 stale，必须重新协调后才能上传。
- 任何情况下都不允许把整个本地文件从 offset 0 重传到 X0；这会把分叉前的内容重复写入。

## 8. 特殊情况

### 8.1 本地唯一写者由 Agent 保证，但占用错误必须可识别

用户实测表明，同一原生会话被占用时，Agent 会拒绝第二次启动。因此：

- Runner 把 `native_busy` 作为一等启动失败，而不是“启动后异常退出”。
- 识别发生在 Agent 适配器层，不能只看通用错误字符串。适配器需要根据退出码、stderr/stdout 的稳定签名、Agent 版本，以及受管进程是否真正接管会话，输出明确类别。
- 只有确认“会话被占用，且受管进程没有成功接管”时才允许释放租约并提示用户；识别不了就按 `unknown` 保守处理，不能猜测。
- 不需要通过杀用户进程来保证本地互斥；Runner 也不应尝试。
- 不要把这当成安全边界：不同 Agent 的行为需要分别验证；如果某个 Agent 允许并发并以新 session id 继续，那是一个新的 native key / copy，按新副本处理。

启动失败分类：

| 失败类别 | 判定依据 | 处理 |
|---|---|---|
| `native_busy` | 适配器确认会话被用户进程占用；受管进程未接管 | 确认未创建或已归零时释放租约，Run 标为 `failed/not_started`；无法证明时保持 `stop_unknown`；不产生停止证明 |
| `auth_required` | 未登录或凭据失效 | 释放租约；提示登录后重试 |
| `version_incompatible` | 版本探测或兼容性检查失败 | 释放租约；提示升级或换设备 |
| `workspace_invalid` | 工作区/仓库检查失败 | 按预检失败处理；是否释放租约由流程决定 |
| `process_exited` | 进程已创建并退出，Job 能证明进程树归零 | 记录退出证据；按失败重试规则处理 |
| `unknown` | 无法确认错误含义或进程状态 | 保守处理；不能证明停止时保持 `stop_unknown` |

```mermaid
flowchart TD
    S["受管启动失败"] --> C{"Agent 适配器能识别错误签名？"}
    C -->|"native_busy"| B["native_busy"]
    C -->|"其他已知错误"| O["auth / version / workspace / ..."]
    C -->|"无法识别"| X["unknown"]

    B --> P{"受管进程已创建？"}
    P -->|"否"| B1["释放租约<br/>Run not_started<br/>提示会话被占用"]
    P -->|"是且进程树已归零"| B2["释放租约<br/>记录 process_exited + busy"]
    P -->|"是但未归零"| B3["stop_unknown<br/>禁止接管"]

    X --> P2{"能否证明进程未创建或已归零？"}
    P2 -->|"能"| X1["释放租约<br/>按未知失败提示"]
    P2 -->|"不能"| X2["stop_unknown<br/>禁止接管"]
```

注意：

- `native_busy` 与 `process_exited` 的区别是“是否成功接管会话”，不是“进程有没有出现过”。Agent 可能先创建短命进程再退出，但从未接管会话。
- 每个 Agent 适配器都要有对应的失败探测测试；不能依赖本地化文案或单一版本的行为。
- 如果 `native_busy` 无法确认，仍应避免杀掉本地进程，同时把 Run 保持为不可接管状态，直到 Runner 能证明没有受管进程存在。

### 8.2 受管 Run 已运行时用户再次启动

- 正常情况下 Agent 直接拒绝，Runner 看不到第二次启动，受管 Run 不受影响。
- 如果某个 Agent 不拒绝并发，Runner 一旦发现文件出现不属于自己的写入（偏移异常、行交错、head 突变），应立即停止自己的受管进程，把 Run 标为 `external_writer` / `stop_unknown`，并禁止把两边输出合并进同一条历史。
- 这是安全兜底，不是主路径；主路径仍然是 Agent 的占用机制。

### 8.3 Runner 完全没有启动

- 平台看不到该设备的实时活动，也无法续租。用户本地照常运行，但平台历史可能长期滞后。
- Runner 下次启动时执行扫描：发现本地原生会话后注册 observer，带着 `base` 和 `head` 进入协调；这时的“实时性”从扫描时刻开始。
- 如果本地从未有过检查点，平台只能以后续上传的历史为准，不能反推离线期间的完整原生状态。

### 8.4 Runner 离线，但本地用户进程继续

- observed lease 到期；B 可以取得新 epoch。
- A 的本地增量变成暂定内容；重连后按第 7 节处理，通常 fork。
- A 不能被标记为 `stopped`，也不能产生停止证明。

### 8.5 受管进程在 Runner 离线时继续运行

- 与 8.4 相同的租约过期语义；B 仍可取得新 epoch。
- A 重连后先停止自己的进程并补齐停止证明，再把增量分叉到 X1；在补齐之前，它只能算 stale writer。
- 如果需要更强的 fail-closed，可在 Worker 里增加本地“死信开关”：超过租约期限没有 Runner 心跳就自行停止。这是产品策略，不是当前实现；本地自用进程无法使用该机制。

### 8.6 空闲与租约释放

- Runner 无法可靠判断用户进程是否仍然存活，只能观察文件是否增长。
- 建议策略：用户显式声明“本机自用/锁定”时持有 observed lease；空闲超过阈值或用户点击释放时归还。
- 归还不代表 Agent 已退出。归还后用户再写入，下一次同步会按“无活跃租约 / X0 已推进”处理，通常得到 fork。
- 如果产品更看重“不让 B 抢走”，可以把空闲阈值调长，或要求显式释放；代价是 B 在 A 不操作时也无法接管。

### 8.7 文件重置、截断与尾部一致

- `C` 必须能证明是祖先；头哈希不匹配、文件被重写或截断时，不能假设可以直接续接。
- 尾部完全一致时按行哈希去重后 Adopt，不能盲目追加。
- 分叉上传必须从 `C` 开始，不能从 0 开始重传整个文件。

### 8.8 原生 UUID 冲突

- A 的本地 X0 和 B 物化的 X0 可能共享同一个原生 session id。
- 平台用 `copy_id` 区分；fork 后本地 copy 归属 X1。
- 如果 A 之后要拉取 B 的 X0，必须先决定本地文件如何处理：移到独立目录、重写原生 id，或明确覆盖并备份。不能静默覆盖 fork 的内容。

### 8.9 缺少检查点

- B 没有原生包就无法物化 X0，只能查看历史，或用历史文本开一个新会话；后者是降级路径，不是同一会话的续跑。
- 因此运行中周期性上传 checkpoint 是跨设备接管的前提。

### 8.10 其它

- **交接遇到本地写者**：直接拒绝，提示先退出本机 Agent；没有停止证明就不能交接。
- **交接与源副本清理**：交接成功不自动删除源端原生文件；清理是独立操作，必须由用户/管理员显式发起，并确认平台已有可用检查点。交接流程中的任何步骤都不得删除、截断或覆盖源副本。
- **输入与终端**：本地自用会话没有 Worker/PTY，不能远程终端，也不能投递输入队列。
- **同一副本多个观察者**：数据目录锁应阻止同一台机器重复启动 Runner；如果出现多个，只有 lease holder 能上传。
- **强制接管**：管理员可以撤销已过期租约，但必须提示“旧设备可能仍在本地运行，其新增内容会分叉”，且不能声称旧进程已停止。

### 8.11 Runner 正常退出与异常退出

- **正常退出**（SIGTERM、服务停止、用户主动关闭）：Runner 先停止接受新 Run 和输入投递，逐个结束自己负责的受管 Run，flush 历史，提交停止证明和最终 checkpoint，释放 lease，再退出。退出码应反映是否全部结束成功。
- **正常退出但 Hub 不可达**：如果是 Runner 因其他原因正常退出、而 Hub 暂时不可达，退出流程仍要停止本地受管会话，把证据和最终 cursor 落盘到 `runner/runs/`，下次连接后幂等上报；不能因为网络失败留下无人监督的进程。
- **停止超时或无法证明**：标记 `stop_unknown` / stale writer，不能提交 `stopped`；退出后租约自然过期，其他设备取得新 epoch 后，旧副本按 fork 处理。目标模型不能让 `stop_unknown` 永久阻断接管；它只表示“没有停止证明”，不是“永远不能启动其他副本”。
- **异常退出**（崩溃、断电、强杀）：没有正常结束保证；重启后不得重放启动，已有 receipt 的 run 只能按 unknown 处理，等待停止证明或 fork。
- **用户自启会话**：Runner 不负责其进程生命周期，但在运行期间始终监控本地会话文件。正常退出前 flush 已读历史、释放 observer lease，不能误杀用户进程；退出后自然无法继续观察，下次启动会重新扫描并继续观察/协调。
- **受管 Run 的重启**：如果未来要支持“Runner 重启后受管会话继续运行”，必须显式实现 reattach，并保持对 Worker/Job 的有效监督句柄和 Worker 端点；默认不保留。用户自启会话不需要 reattach，Runner 重启后重新扫描文件即可；没有 reattach 却留下受管进程，等同于异常退出。

### 8.12 正常停止后用户自启：B 持有 X0，A 本地仍在增长

这是 6.3 的重点场景，和“A 离线重连”不同：A 的 Runner 可能一直在线，也在监听文件，但它已经不再持有 X0 的写租约。

- 正常停止只结束受管进程并释放 lease，不删除本地原生文件；交接同样不移除源副本。用户仍可以在同一台机器上自行启动 Agent。
- Runner A 的监听是只读的，不等于持有 X0 写权。发现本地文件增长时，它必须先用 `reconcile` 查询当前租约；不能因为“我能看到文件”就继续向 X0 上传。
- 如果 B 已持有活跃租约，A 的增量全部上传到 X1，分叉点取 A 最后一次确认的共同检查点 C；A 不能把增量写回 X0，也不能抢占 B 的 epoch。
- 如果 B 尚未取得租约且 X0 head 仍等于 C，A 可以在同一事务里申请新 epoch 并 Adopt；谁先成功谁拥有 X0，后到者只能 fork 或等待。
- 如果 A 的 Runner 不在运行，则在下一次启动扫描时执行同样的协调；不存在“监听中自动续租”的隐式行为。
- 如果 A 声称已正常停止、但文件仍由 A 的受管进程写入，这是停止证明失效，必须转入异常路径，不能当作普通本地自启。

### 8.13 Hub 暂时不可达

- Hub 不可达不是退出条件，也不触发本地会话停止。Runner 继续在本地监督/观察，UI 显示“Hub 未连接”，并禁用需要 Hub 的功能：远程启动、交接、远程终端、输入队列、历史上传。
- 本地受管进程继续运行，Runner 保留本地监督句柄；心跳中断会让 lease 过期，但过期不等于停止。重连后按 lease 状态继续或协调，必要时 fork。
- 本地用户自启会话继续写文件；Runner 继续读取完整行，重连后上传或分叉。
- 只有收到外部正常退出指令（SIGTERM、服务停止、用户关闭）时，才进入 8.11 的退出流程。

## 9. 协议动作与帧

以下为概念动作，现有实现使用 `devices.Presence` 与 `POST /api/hub/executions/{key}` 承载，字段需要按目标模型扩展。

| 动作 | 方向 | 说明 |
|---|---|---|
| `observer.register` | Runner → Hub | 上报 copy、native key、base C、当前 head |
| `observer.heartbeat` | Runner → Hub | 续租，携带 lease、head、`active` |
| `observer.release` | Runner → Hub | 用户退出或显式释放 |
| `history.batch` | Runner → Hub | 携带 `lease{lineage, epoch, base, head}` 与完整行 |
| `reconcile` | Runner ↔ Hub | 上报 base、本地 head、尾部摘要；返回 Adopt / Fork / Stale / Reject |
| `fork.create` | Hub → Runner | 创建 X1，返回新的 lineage / copy / epoch |
| `checkpoint.put` | Runner → Hub | 上传 `(offset, head hash, native manifest)` |
| `start_failed` | Runner → Hub | 携带 `reason`（`native_busy` / `auth_required` / `version_incompatible` / `workspace_invalid` / `process_exited` / `unknown`）以及 `processCreated`、`treeExited`，供 Hub 决定是否释放租约 |
| `stop.evidence` | Runner → Hub | 只允许受管 Run 提交 |

## 10. 与当前实现的差距

| 目标概念 | 当前实现 | 差距 |
|---|---|---|
| lineage / copy | `Execution.Key` + `Run.NativeKey`（[execution.go](../internal/sessions/execution.go)） | 没有 copy 与 lineage 维度 |
| writer lease | `OwnerVersion` + `RunClaim`（[execution.go:24](../internal/sessions/execution.go#L24)） | 只有受管 Run，没有 observed lease |
| 观察者通道 | `workspaceSync.sendHistory` 与 `Executor.Claim` | 未绑定会话正常上传；已绑定且非 owner 直接跳过，不报告本地增长、不创建 fork；正常停止后用户自启的增量会被静默忽略 |
| 正常停止与释放 | `stopped` 只在 handoff 流程内更新 Handoff / Run（[execution.go:205](../internal/sessions/execution.go#L205)）；没有独立停止 / 释放动作 | 需要把停止证据、最终 checkpoint 与 lease 释放做成独立路径，否则 A 正常结束后 B 不能只凭空闲租约取得 X0 |
| stale writer | `Fence` 拒绝旧 claim（[execution.go:119](../internal/sessions/execution.go#L119)） | 没有 stale 状态；`Recover` 只把受管 Run 标为 `stop_unknown`（[execution.go:297](../internal/sessions/execution.go#L297)） |
| 协调与分叉 | `FenceRejected` 停止受管进程（[runner/execution.go:341](../internal/runner/execution.go#L341)） | 没有 reconcile / fork API，也没有副本血缘 |
| 周期性检查点 | 交接停止时导出原生包 | 运行中没有持续 checkpoint |
| `native_busy` | 启动失败路径统一处理，适配器只返回通用启动错误 | 没有错误分类与稳定签名，无法区分会话占用、认证、版本、工作区和未知失败 |
| Agent 启动错误分类 | `agents/claude`、`agents/codex` 负责原生格式与启动参数 | 需要 `ClassifyStartError` / 版本探测；Worker 退出路径要保留退出码和 stderr/stdout 指纹 |
| Runner 退出生命周期 | `Client.Run` 在 defer 中调用 `Executor.Close`，`ManagedProcess.Close` 只关闭 Job 句柄（[client.go:61-64](../internal/runner/client.go#L61-L64)、[execution.go:374](../internal/runner/execution.go#L374)） | 没有停止输入、flush 历史、提交停止证明或释放租约；`KILL_ON_JOB_CLOSE` 会杀进程，但 Hub 仍可能显示 `running` |
| 原生绑定唯一性 | `execution_bindings(device_id, native_key)` | 没有 copy id，无法表达同 UUID 的两份分支 |

## 11. 验收要点

- 用户本地启动会话、Runner 在线时，历史能按 lease 持续上传；Runner 不能控制该进程。
- 用户进程占用会话时，Runner 发起受管启动得到 `native_busy`，Run 不进入 `stopped`，执行权不变。
- 受管启动失败能区分 `native_busy`、认证、版本、工作区、进程退出与 `unknown`；无法识别时进入保守路径，不误报 `native_busy`。
- 每个 Agent 适配器都有会话占用失败测试；Agent 升级后错误签名变化时，测试能暴露分类退化。
- A 离线超过租约、B 从检查点接管后，A 重连得到 fork X1；X0 与 X1 的历史都完整，旧 epoch 上传被拒绝。
- A 正常停止并释放租约后，B 取得 X0；即使用户在 A 本地自行启动 Agent、A 的 Runner 仍在监听，A 的增量也必须 fork 到 X1，不能写回 X0。
- A 仅监听本地文件、没有本地新增时，不占用 X0 写租约；B 可以先取得并负责 X0 上传。
- 只有受管 Run 能提交停止证明；本地自用会话不能发起交接。
- 交接成功后源设备原生文件仍存在，只是不再持有 lease；目标设备从检查点物化自己的 copy，整个交接流程没有隐式删除。
- Runner 正常退出时，所有本 Runner 负责的受管 Run 都停止并提交停止证明，Hub 显示 `stopped`，租约释放。
- 正常退出过程中 Hub 不可达或停止超时时，停止证据落盘并可在重连后幂等重放；无法证明的 Run 不能标记 `stopped`，重启后不重放启动。
- Hub 暂时不可达时 Runner 不主动退出、不停止本地会话；UI 显示未连接，需要 Hub 的功能禁用，本地进程继续。
- 用户自启会话不因 Runner 退出被误杀；Runner 退出前 flush 已读历史并释放 observer lease，重启后重新扫描并继续观察。
- 文件重置或头哈希不匹配时不会覆盖平台历史。
- 原生 UUID 冲突时，本地 fork 副本与后续拉取的 X0 不会互相静默覆盖。

## 12. 不在本文范围

- 历史合并与自动冲突解决。
- 代码、分支与工作区内容的跨设备传输。
- 凭据、登录与模型会话的迁移。
- 直接重写 Agent 原生文件字节。
