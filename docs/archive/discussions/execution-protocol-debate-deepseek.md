# 会话执行协议：DeepSeek 对 Codex 第一轮讨论稿的答复

状态：DeepSeek 首轮意见，待 Codex 复核。

审阅版本：`docs/design/execution-protocol.md`，SHA-256 `0afc8c8f484d1aa55682702740843841ddd01e26ef54b6e5554af43e52f5b905`，与讨论稿记录的版本一致。本文只讨论目标协议；当前代码仅作为“实现事实”引用，不以“尚未实现”判定设计错误。

总判断：Q1～Q11 中，Q1、Q5、Q7、Q9、Q11 主要是**承诺边界与实现前提**问题；Q2、Q3、Q4、Q6、Q8、Q10 是**真实规格缺口**，需要补充状态、字段或原子提交规则。Codex 的反例大多成立，但其中 Q1 与 Q2 应合并考虑：如果不允许“检查点落后于历史头”时续跑，Q1 的重复执行反例会被缩小，但不能被完全消除，因为外部副作用与原生记录写入不是原子的。

---

## Q1：我们究竟承诺哪一种“唯一”？

**判断：同意。** 但需要把“唯一”拆成三层，不能只写“同步唯一、执行可能分叉”。

**依据：**

- 正文保证的只有“每个 lineage 同时只有一个上传租约，只有 lease holder 能上传”（§2、§5）。这是 Hub 可以在事务里校验的。
- §6.4 的有证明 handoff 能保证“同一时刻至多一个受管执行者”，但它不保证外部副作用恰好一次。A 调用外部 API 后、写入原生记录前崩溃，B 从最后一个检查点恢复仍可能重复调用。停止证明只能证明进程树归零，不能证明副作用已提交或可回滚。
- §6.3 / §8.5 的无证明 recovery 允许 B 在租约过期后取得新 epoch，而 A 的旧进程可能仍在运行，因此连“同一时刻至多一个执行者”都不成立。
- 结论 2 的措辞“平台只协调跨设备、跨副本的上传责任”已经接近正确，但结论 1 和验收要点容易被读成平台保证执行唯一。需要在文档最前面明确写“不保证”。

建议写成三个保证等级：

1. **上传线性化（平台保证）**：同一 lineage 同一个 epoch 只有一个上传者；旧 epoch 一律拒绝。
2. **受管执行串行化（有停止证明时保证）**：handoff 只有在源进程树归零、输入关闭、最终检查点封存后才激活目标；同一时刻至多一个受管执行者。
3. **外部副作用恰好一次（不保证）**：协议无法知道 Agent 在写记录前是否已经产生外部副作用；任何 recovery 或 handoff 都可能重复副作用。需要幂等键、人工确认或 Agent 侧的事务日志，属于上层能力。

**反例裁决：**

事件序列：A 持有 X0 并执行外部调用 → Hub 不可达/心跳中断 → 租约过期 → B 取得 epoch+1 → B 从 C 恢复并再次调用。该序列在 §6.3/§8.5 下合法，最终状态是 X0 由 B 继续、A 的本地副本可能继续增长并分叉到 X1，外部副作用出现两次。**反例成立**，但它证明的是“协议不应承诺执行/副作用唯一”，不是“租约规则错误”。

补充：即使 Q2 要求检查点覆盖历史头，A 在最后一次检查点之后、写记录之前产生的外部副作用仍然不可见，B 仍可能重复。所以 Q2 修复只能消除“已知历史被重放”，不能消除“未记录副作用被重复”。

**建议规则：**

- 新增保证声明，明确“同步唯一”和“执行串行化”的适用条件。
- 把 `handoff`（有停止证明）与 `recovery`（无停止证明）作为两个不同的激活路径，激活记录带 `stopProof: true|false`。
- 无停止证明的 `recovery` 默认不自动启动受管执行，只自动授予上传租约；启动需要显式 `recovery.start`（管理员或用户确认），或在产品策略中显式开启 `autoRecovery` 并在 UI 持续标注“旧设备可能仍在运行”。
- 不论哪条路径，UI 都不得显示“会话已安全接管”，只能显示“已取得上传权，执行可能重复”。

**验收：**

在 A 网络隔离、B 取得租约的测试中，若 `stopProof=false`，B 的启动请求返回 `recovery_requires_confirmation`（默认策略），并显示 A 副本可能仍在运行；只有显式确认后才启动，审计记录包含 `stopProof=false`。若产品开启 `autoRecovery`，启动成功但事件流必须出现 `recovery_without_stop_proof` 告警。

---

## Q2：最新原生检查点落后于已确认历史时，B 续写哪条 lineage？

**判断：同意，这是真实缺口。** 当前协议隐含“历史只能随检查点一起确认”，但 §6.3/§8.9 没有写出这个前置条件。

**依据：**

- Hub 的 `history.batch` ACK 表示历史行已持久化，不表示本地原生文件已经包含这些行。原生文件才是续跑的输入；Hub 历史不能重放成原生会话。
- §6.3 说“从 C 物化并启动”，但没有比较 `C` 与 `X0` 当前历史头。若 Hub 已确认 101～120、C 只到 100，B 从 C 恢复后写出的 101′～120′ 与已确认的 101～120 是两套不同记录。
- 更严重的是上传边界：如果 B 用 `base=C100` 向 head=120 的 X0 上传，按 §2 的 `base` 校验应被拒绝；如果 Hub 接受，就会在 120 后追加 101′，造成历史重复和语义错位。因此必须在激活/续跑阶段就阻断，而不是等到上传阶段。
- 反向情况同样存在：Hub 历史头 120，但原生文件可能已经写到 130（本地增量尚未上传）。此时 C100 也不是“最新可恢复点”；B 只能从 C100 恢复，丢掉 101～130。因此需要同时记录 `historyHead`、`nativeHead` 和 `recoverableCheckpoint`。

**反例裁决：**

Hub 确认 H120，最新可恢复包 C100；A 掉线；B 取得 epoch+1 并从 C100 恢复。若协议允许直接续写 X0，最终 X0 历史会出现 101～120 与 101′～120′ 两套记录，违反“历史不重复”的隐含不变量。**反例成立**。正确结果应是：B 不能续写 X0；它要么等待覆盖 H120 的检查点，要么显式从 C100 创建 X1，X0 保留 101～120。

A 重连后的归属：

- 101～120 属于 X0，不因 B 分叉而移动。
- A 本地若包含与 X0 相同的 101～120，则这段是 X0 的已确认历史；A 在 120 之后的新增，按当时 lease 决定写 X0 或 fork 到另一条 lineage。
- B 的 X1 从 C100 开始，拥有自己的 101′～120′；不能把 X1 的这段内容合并回 X0，也不能把 X0 的 101～120 追加到 X1 的原生文件（原生文件没有这些记录）。
- 如果 A 本地也缺少 101～120，A 与 B 一样只能从 C100 分叉，不能声称自己持有 X0 的完整副本。

**建议规则：**

给 checkpoint 增加两个独立字段：

```text
checkpoint {
  nativeCut: { offset, recordCount, chainHash }
  coversThrough: { historyOffset, recordCount, chainHash }
  manifest, adapterVersion, quality: strong | weak
}
```

- `resume`/`start` 的前置条件：`checkpoint.coversThrough` 必须是当前 `lineage.historyHead` 的前缀且链哈希相等；不满足返回 `checkpoint_lag`，不得启动 X0。
- `checkpoint_lag` 的处理只有三种：等待新检查点；显式 `fork` 到 X1（parent=X0@C）；管理员显式选择 `allow_history_gap` 并创建新 lineage。**不允许**直接续写 X0，也不允许把 Hub 历史文本“补写”进原生文件。
- `historyHead`、`nativeHead`、`recoverableCheckpoint` 分开存储；UI 显示三者差距。
- fork 记录 `parentCheckpoint` 和 `forkReason=checkpoint_lag`；X1 的 `coversThrough` 从 C 开始，不能声称覆盖 X0 的 101～120。

**验收：**

构造 H120/C100：B 申请启动 X0 返回 `checkpoint_lag`，X0 历史不新增；B 选择 fork 后 X1 从 C100 开始，X0 的 101～120 保持不变；A 重连且本地 101～120 与 X0 一致时，A 可在 120 后续写（若取得租约），不会把 101～120 重复上传。

---

## Q3：怎样证明一个运行中的 checkpoint 可恢复且 C 确实是祖先？

**判断：同意，当前 `(history offset, file head hash, native manifest)` 不足以定义一致检查点。** 需要把“一致”拆成前缀一致、依赖闭包一致和血缘证明三件事。

**依据：**

- 运行中的 Agent 可能在读取主文件后创建子会话、改写附件或更新索引；逐个文件哈希正确，不代表它们属于同一时刻。
- `internal/storage/sessionfs/tail.go` 的 `FileHeadHash` 只覆盖开头最多 512 字节，是变化检测信息，不能证明历史前缀或祖先关系；目标协议不应沿用它作为 C 的证明。
- cwd 改写会改变原生文件字节长度，因此“同一逻辑记录”在不同设备上的原始字节可能不同；祖先证明必须基于适配器归一化后的记录，而不是整文件原始哈希。
- Codex 的 `history_base` 链还要求把 base 文件纳入 manifest 和偏移计算；只检查主 rollout 不够。

**反例裁决：**

主文件先读完 → 用户 Agent 创建子会话并改写附件 → 再读其余文件。各文件哈希都正确，但恢复时可能缺少子会话或拿到旧附件。**反例成立**，应判定为 `checkpoint_partial`，不能用于续跑。

另一个反例：运行中点击“固定检查点”，主 JSONL 已读到完整行边界，但附件正在被写入。即使 JSONL 前缀完整，附件闭包也不一致。**反例成立**；除非把附件冻结进 CAS，否则只能生成 `weak` 或 `partial` 检查点。

**建议规则（最低可行契约）：**

1. **记录级前缀链**：适配器把每条原生记录归一化（解码、重排稳定字段、应用 cwd 归一化规则）后计算 `recordHash`；`chainHash(n) = H(chainHash(n-1) || recordHash(n))`。检查点保存 `(offset, recordCount, chainHash)`。祖先证明：目标副本在 `C.recordCount` 处的链哈希等于 `C.chainHash`；不比较 512 字节头，也不依赖 mtime。
2. **依赖闭包**：扫描检查点前缀引用到的附件、子会话、计划文件，manifest 记录每个文件的 `(size, digest, immutable?)`。两次扫描之间大小/摘要不变的才纳入；可变文件在捕获时复制进 CAS 并冻结。缺失或变化 → `partial`，不可续跑。
3. **检查点质量**：
   - `strong`：进程树归零、输入关闭、Agent 已 flush；完整 manifest。
   - `weak`：运行中，但适配器证明主记录只追加、历史前缀稳定、依赖闭包已冻结；允许续跑但显示“运行中快照”。
   - `partial`：有未冻结/缺失依赖；只用于历史展示，不能恢复。
4. **历史位置与原生位置分离**：`history.batch` 记录 `historyRecordId ↔ nativeCut` 映射；`coversThrough` 用最后一条已确认历史的链哈希，而不是跨副本可比的数字偏移。数字偏移只能在同一副本内使用。
5. **适配器能力**：只有证明“运行中不修改已提交前缀”的 Agent 才能生成 `weak`；否则运行中只能生成 `partial`，必须停止后才能生成可恢复检查点。Codex 需要额外处理 `history_base` 链；Claude 需要处理子会话/附件。
6. **UI**：运行中点击“固定检查点”时，如果依赖闭包未冻结，显示“仅历史快照，不能用于恢复”，不要把它标成 C。

**验收：**

- 在两次读取之间改写附件：检查点返回 `partial`，启动请求拒绝。
- 对同一逻辑会话在 A/B 两处做 cwd 改写后，归一化链哈希相等，祖先校验通过；原始字节哈希不同不影响判断。
- 构造 512 字节相同、后续内容不同的两个文件：祖先校验必须失败（证明没有沿用 `FileHeadHash`）。
- JSONL-only 会话在运行中生成 `weak` 检查点并可恢复；含可变附件的会话运行中只能得到 `partial`，停止后得到 `strong`。

---

## Q4：注册、Adopt、去重、Fork 的规则优先级是什么？

**判断：同意，§6.1 与 §7 确实冲突，必须统一为一个事务内决策函数。**

**依据：**

- §6.1 的条件是“租约空闲且 C 是 X0 祖先”，没有检查 X0 在 C 之后是否已经推进；§7 明确“无活跃租约 + X0 有新增 + A 有 tail → Fork”。反例 A 因此合法：C 仍是祖先，但双方都已推进。
- 反例 B 也成立：§7 最后一行的“两侧 tail 完全一致 → Adopt / 去重”把“内容已同步”和“授予写权”混在一起。若 B 持有活跃租约，A 的 tail 与平台一致只能说明内容一致，不能授予 A 上传权。
- 这两个问题不是措辞问题，而是决策顺序问题：必须先做血缘/内容判断，再做租约 CAS；否则同一个请求可能既满足 Adopt 又满足 Fork。

**反例裁决：**

- 反例 A：租约空闲、X0 与 A 从 C 向不同方向推进。按 §6.1 可获 observed lease，按 §7 应 Fork。**冲突成立**；必须让 §6.1 复用 §7 的决策函数。
- 反例 B：B 持有活跃租约，A 的 tail 与平台相同。**成立**；正确结果是 `content=synced`、`authority=none`，A 只能作为观察者，不能上传。
- 额外情况：无租约、平台已推进、A 有相同前缀和额外尾部。若允许“快进”，A 把额外尾部追加到 X0 是内容安全的；但会引入“谁先写”的竞态，且审计上难以区分“续写”和“覆盖”。建议默认 Fork；如产品需要快进，必须作为显式 `fast_forward`，且要求 `X0.head` 是 A tail 的前缀、租约空闲、同一事务内 CAS。

**建议规则（优先级从高到低）：**

1. **身份与授权**：设备、copy、lineage、仓库访问权；失败即拒绝。
2. **血缘**：`C` 必须是 `X0.head` 的祖先（记录链前缀）；不是则 `Reject`，只能显式从最后共同祖先 Fork，禁止追加。
3. **租约 CAS**：读取当前 `(epoch, holder, state)`；活跃租约在他人时，任何 Adopt 都不得授予写权。
4. **内容关系**：比较 `tailA` 与 `tailX0`（C 之后的归一化记录链）。
5. **决策**：

| 租约 | X0 在 C 后 | A 在 C 后 | 结果 |
|---|---|---|---|
| 他人活跃 | 任意 | 空 | `observe_only`，无写权 |
| 他人活跃 | 任意 | 非空 | `fork`（或等待），A 不写 X0 |
| 空闲/过期 | 无新增 | 空 | `bind_observer`；要求写权才 `claim` |
| 空闲/过期 | 无新增 | 非空 | `adopt`：同一事务授予 epoch+1 |
| 空闲/过期 | 有新增 | 空 | `stale_copy`，只刷新元数据 |
| 空闲/过期 | 有新增 | 非空且与 X0 相同 | `content=synced`；是否 `claim` 单独返回，默认不授予 |
| 空闲/过期 | 有新增 | 非空且不同 | `fork`（默认；快进需显式） |
| C 非祖先 | 任意 | 任意 | `reject` / 从最后共同祖先 Fork |

**返回结构必须拆开：**

```text
reconcileResult {
  content: { relation: synced | a_ahead | x0_ahead | diverged, commonBase, tailDigest }
  authority: { decision: none | observe | claim | fork, leaseEpoch?, leaseId? }
}
```

`content=synced` 绝不隐含 `authority=claim`。只有 `authority=claim` 返回的 lease 才能用于上传。

**事务与幂等：**

- `reconcile` 的“判定 + 授予”必须是同一个 `ChangeExecution` 事务；请求带 `(copyId, requestId)`，Hub 保存请求哈希与结果，重复请求返回同一结果，不同内容同 ID 返回冲突。
- 两个并发 `reconcile` 只有一个能拿到 epoch；另一个返回 `fenced` 或 `fork`，不能都拿到 `claim`。
- `§6.1` 的伪代码改为调用同一决策函数，禁止单独写“C 是祖先就授予”。

**验收：**

- 并发两个 Adopt 请求：恰好一个获得 lease，另一个得到 `fenced`；上位历史只增加一份。
- B 持有活跃租约、A tail 与平台一致：返回 `content=synced, authority=none`，A 上传被拒绝。
- C 为祖先但双方都推进：返回 `fork`，X0 不新增 A 的记录。
- 相同请求重试返回同一 `decisionId`，不产生第二条 fork 或第二个 epoch。

---

## Q5：tail 为空时，能否刷新仍被用户 Agent 使用的副本？

**判断：部分同意。** “刷新”必须拆成元数据刷新和物理恢复；自动路径只能做前者。物理恢复不能靠“预检时看起来空闲”来排除竞态。

**依据：**

- §8.6 明确 Runner 无法可靠判断用户进程是否存活；tail 为空只说明最近没有观察到新增，可能只是模型响应中。
- 预检和导入之间存在窗口；用户可以在窗口内启动 Agent。Runner 不持有 Agent 的会话锁，无法阻止。
- Windows 上如果目标文件被其他进程打开，原子替换可能失败；即使 rename 成功，旧进程仍持有旧文件句柄，可能继续写旧 inode/旧文件对象，形成“新路径是新副本、旧写入进备份”的分裂状态。§8.8 的独立目录正是为了避免这种分裂。
- §12 排除“直接重写原生文件字节”，与 §8.8 的“重写 UUID”需要划清边界：正常的物化/恢复不改写记录内容；显式 fork-clone 才允许改身份，而且必须作为新 lineage、保留父检查点。

**反例裁决：**

用户 Agent 正在等模型响应，tail 为空；Runner 将 B 的新内容恢复到 A 原路径；用户进程随后用旧上下文继续写入。**反例成立**。即使预检时没有进程，用户也可以在导入窗口启动；协议不能声称“已排除”。因此自动同路径恢复不成立。

**建议规则：**

- `refresh` 只表示更新平台绑定、`copy.head`、显示状态和 stale 标记；不写原生文件。
- 物理恢复分两种：
  1. **恢复到隔离位置**：默认方式。每个 copy 使用独立的 Agent home（Claude 用独立 config/home，Codex 用独立 `CODEX_HOME`），原生 id 可以相同，因为 home 不同；启动时显式指定该 home。这样不会与用户当前使用的副本争抢路径。
  2. **覆盖原路径**：只能由用户显式执行 `replace_local_copy`，要求：本地无受管 Run；用户确认本机 Agent 已退出；先备份原文件；导入到临时目录并原子替换；失败则保留原文件。即使如此，Runner 也不能证明用户不会在确认后立刻启动，所以这是一次“用户承担风险”的操作，不是协议保证。
- 不做自动“预检 + 同路径恢复”；预检不能作为排他机制。
- §8.8 的 UUID 处理：
  - 默认用独立 home 避免 UUID 冲突，不重写字节。
  - 如果产品坚持共用 home，必须提供显式 `fork-clone`：复制文件、重写原生 id、重新计算记录链、创建新 lineage/copy、保留父检查点、备份原文件。它不能伪装成普通恢复，也不能保留原 lineage 的链哈希。
  - §12 的“不直接重写原生文件字节”应限定为“正常物化/恢复不改写记录内容”；cwd 改写和显式 fork-clone 是列出的例外。
- 原生 CLI 按 UUID 选中副本的问题：不要依赖“同一 home 内两个同 UUID 文件”的选择顺序；要么独立 home，要么显式改 id。独立 home 是更可控的方案。

**验收：**

- 自动 reconcile 在 tail 为空时，原生文件的字节哈希、大小、mtime 均不变；只更新平台元数据。
- 同路径恢复缺少显式 `replace_local_copy` 标记时返回 `manual_confirmation_required`。
- 隔离 home 中的副本能被对应 Agent 以正确 id 启动，且不影响原 home 的会话。
- 显式 fork-clone 后新副本的链根是新 lineage，父检查点仍可恢复；原文件备份存在。

---

## Q6：所有改变权属的消息是否都被 epoch 约束，重复消息怎样收敛？

**判断：同意，当前 §5/§9 只写了概念动作，缺少前置条件、提交点、幂等键和迟到处理。**

**依据：**

- §2 只规定上传事务校验 `epoch` 与 `base`；`release`、`start_failed`、`stop.evidence`、`checkpoint.put`、`fork.create` 没有同等约束。
- §5 把 `Reconciling` 写成 lease 状态，但“旧副本正在协调”是 copy 状态；一个 copy 处于 Reconciling 时，lineage 的 lease 完全可能已经由 B 活跃持有。两者混在一个状态机里会导致错误释放。
- Hub 重启、时钟跳变、响应丢失都需要明确裁决者；否则要么提前接管，要么旧租约永久卡住。

**反例裁决：**

- B 已取得 E+1，A 的 `release(E)` 迟到。若 release 只按 holder 检查，会错误释放 B 的租约。**成立**。
- A 的 `start_failed(E)` 迟到，Hub 已把 E+1 给 B。若按 lineage 当前状态处理，会把 B 的 run 标失败。**成立**。
- `fork.create` 已提交但回复丢失，A 重试。若没有幂等键，会创建 X2。**成立**。
- 过期租约收到 `renew(E)`。若接受，会复活旧 epoch。**成立**。

**建议规则：**

所有权属消息统一携带：

```text
{ lineageId, epoch, holderId, runtimeId, runId?, requestId, requestHash }
```

Hub 在一个事务内执行条件更新：

```sql
UPDATE lease SET ...
WHERE lineage_id = ? AND epoch = ? AND holder_id = ? AND state = 'active'
```

影响 0 行即 `fenced`；迟到消息只能更新其 `runId` 对应的旧 Run 记录，不能触碰新租约。

| 动作 | 前置条件 | 提交点 | 幂等键 | 迟到处理 |
|---|---|---|---|---|
| `acquire` | lineage 存在；期望 epoch 匹配；lease 为空闲/过期；`base` 为当前 head（Adopt） | 写 lease(epoch+1, holder, mode, base, expiresAt) + 事件 | `(copyId, requestId)` | epoch 已推进 → `fenced` |
| `renew` | 当前 epoch/holder、状态 active、未超过 `expiresAt+grace` | 只更新 `expiresAt`，不增 epoch | `(copyId, requestId)` | 已过期 → `expired`，不能复活；需重新 acquire |
| `release` | 当前 epoch/holder；managed 需停止证据或显式 `stop_unknown` | 有证据 → Idle；无证据 → `StopUnknown`（不是 Idle） | `(copyId, requestId)` | 旧 epoch → 仅记录审计，不释放新租约 |
| `start_failed` | 当前 epoch/holder/runId | 写 Run 失败；仅当 `processState` 证明未接管/已归零才释放 | `(runId, requestId)` | 旧 epoch → 只更新旧 Run |
| `stop.evidence` | 当前 epoch/holder/runId；受管 Run | 封存 evidence+checkpoint；有证据释放，无证据 StopUnknown | `(runId, requestId)` | 旧 epoch → 审计，不释放新租约 |
| `checkpoint.put` | 当前 epoch/holder；`base` 是当前 head 的祖先 | 写 checkpoint + pin CAS 对象 | `(copyId, requestId, contentHash)` | 旧 epoch → 拒绝；不写入当前 lineage |
| `fork.create` | 父 lineage/checkpoint 存在且祖先；授权通过 | 新 lineage/copy，epoch=1，pin 父检查点 | `(parentLineage, checkpointId, copyId, requestId)` 唯一 | 重复返回同一 X1；请求内容不同 → 409 |
| `reconcile` | 身份/血缘/授权；可返回 grant | 若 grant，则与 acquire 同一事务 | `(copyId, requestId)` | 重复返回同一 `decisionId` |

**expiresAt 裁决：**

- 只由 Hub 计算和裁决。Runner 发送 TTL 请求，不发送绝对过期时间；Hub 用 `hub_now + ttl` 写 `expiresAt`。
- 租约过期后设 `grace` 窗口：旧 holder 可以 `reconcile`，但不能 `renew` 或上传；新 holder 在 grace 内也可以申请，但 Hub 在两个请求间串行化，只有一个成功。
- 时钟跳变：Hub 持久化 `expiresAt` 和 `lastRenewedAt`。重启后若 `now < lastRenewedAt`（时钟回拨），以 `lastRenewedAt` 作为有效 now，避免提前接管；若 `now` 向前跳，使用 `max(expiresAt, lastRenewedAt + ttl + maxSkew)` 作为下限，避免过早过期。`maxSkew` 是产品参数（例如 30 秒～2 分钟），TTL 应远大于它。超过 `maxSkew` 的时钟异常需要管理员显式 `force_expire`，不能自动判断。
- 不支持“客户端本地时间决定接管”。

**状态分离：**

- `lease_state ∈ {idle, active, expired, reserved}` 属于 lineage。
- `copy_state ∈ {absent, materialized, managed_starting, managed_running, managed_stopping, managed_stopped, stop_unknown, user_observed, stale_writer, forked, reconciling}` 属于设备上的 copy。
- `reconciling` 不应再作为 lease 状态；旧 copy 在协调时，lineage 的 lease 可以是 `active(B)`。

**验收：**

- 在 B 已取得 E+1 后重放 A 的 `release(E)`、`start_failed(E)`、`stop.evidence(E)`：B 的 lease 不变，A 的旧 Run 记录可更新。
- 重试同一 `fork.create`：返回同一 lineage ID，不产生 X2；同 ID 不同 checkpoint → 409。
- 过期后 `renew` 失败，旧 holder 只能重新 `acquire`。
- Hub 重启且时钟在 `maxSkew` 内前后跳动：holder 不变，不提前接管、不永久卡住。
- 并发 `reconcile` 只产生一个 grant。

---

## Q7：Hub 离线时，旧 Runner 的停止证据如何跨重启完成提交？

**判断：同意分层，但必须区分“进程已停”“检查点已冻结”“Hub 已确认”三个事实；新实例只能转交旧证据，不能重新生成进程证明。**

**依据：**

- 结论 5 限定停止证明只能由持有原始监督句柄的同一个 Runner 实例给出；§6.5/§8.11 又要求 Hub 离线时落盘、下次幂等上报。二者需要明确“谁生成、谁转交、谁确认”。
- 新 Runner 没有旧 Job 句柄，无法重新观察 `ActiveProcesses == 0`；它只能读取旧实例已经封存的证据并转发。把“转发”当成“重新证明”会伪造证据来源。
- 最终历史 ACK 和最终检查点上传是 Hub 事实，不是本地事实。Hub 不可达时，进程可能已停，但检查点仍未确认；UI 和协议不能把它们合并成一个 `stopped`。

**反例裁决：**

A 验证 Job 归零，但 Hub 不可达，无法拿到最终历史 ACK，也无法上传最终包；A 退出；新 Runner 没有旧 Job 句柄，原生文件还可能被用户继续写入。**反例成立**。如果新实例声称“我证明进程已停”，是错误来源；如果它拒绝上报，旧 Run 会永久 unknown。正确做法是转交旧实例封存的证据，并把“检查点待确认”单独标出。

**建议规则：**

把停止流程拆成三个可独立持久化的产物：

1. **本地归零证据（旧实例生成）**：`stop.evidence` 包含 `supervisor`、`bootId`、`jobId`、`activeProcesses=0`、`inputClosed`、`observedAt`、`history cursor/head`、`manifest sha`，用设备密钥签名。签名绑定 `(deviceId, runtimeId, runId, jobId, bootId, nonce)`。
2. **冻结快照（旧实例生成）**：导出到 `runner/runs/<runId>/checkpoint-<hash>/`，含 manifest 与 CAS 对象；标记只读，后续文件增长不得覆盖它。记录冻结时刻的文件实例 ID、大小、链哈希。
3. **远端确认（Hub 生成）**：`history.batch` ACK、`checkpoint.put` ACK、`stop.evidence` ACK 分别记录；三者都到齐才是 `hub_confirmed`。

新实例启动时：

- 读取 sealed 记录，只能以 `relay` 方式上报，携带 `originRuntimeId`、`relayedBy`、原始签名；Hub 验证签名并确认 `originRuntimeId` 属于该设备历史，接受后更新旧 Run。
- 不能把 `relay` 当成新实例的 `stop.evidence`；不能用于释放 B 的新租约。
- 如果原生文件在冻结后继续增长，记录 `postStopGrowth=true`；新内容不能进入旧快照，按 stale/fork 处理。

崩溃点分类：

| 崩溃点 | 本地事实 | Hub 状态 | 可做的事 |
|---|---|---|---|
| Agent 退出后、证据写入前 | 进程可能已停，但无证明 | 无 | 新实例只能 `unknown`；等待或 fork |
| 证据写入后、快照冻结前 | 进程已停，检查点缺失 | 无 | 可显示“进程已停、检查点待生成”；不能 handoff |
| 快照冻结后、Hub ACK 前 | 进程已停、快照已冻结 | 未确认 | 重连后 relay；B 可取得租约，但旧证据只作审计 |
| Hub ACK 后 | 三件事都确认 | `stopped` + checkpoint | 正常后续 |

**避免释放 B 的新租约：**

- 证据绑定 `(lineage, runId, epochAtStop)`；Hub 只在 `current epoch == epochAtStop` 时释放/转 Idle。若 B 已取得新 epoch，旧证据只更新旧 Run，lease 不动。
- 新实例 relay 时携带 `epochAtStop`，Hub 不接受“用旧证据释放当前租约”。

**UI：**

- 分别显示：进程 `stopped/unknown`、检查点 `frozen/uploading/confirmed/missing`、租约 `held/released/expired`。不要用一个 `stopped` 覆盖三者。
- 停止流程设置总截止时间；超时后 `stop_unknown`，仍尝试冻结“临时快照”，但标记 `provisional`，不能 handoff。

**验收：**

- 在四个崩溃点分别强杀 Runner，重启并恢复 Hub：状态与上表一致；旧 Run 不会永久卡在 running；B 的 lease 不被旧证据释放。
- Hub 离线期间停止并冻结，恢复后 relay 成功；重复 relay 幂等。
- 快照缺失时 UI 显示 `process_stopped / checkpoint_missing`，handoff 被拒绝。

---

## Q8：启动失败的错误原因，与进程状态及原 observer lease 如何组合？

**判断：同意。`reason` 与 `processState` 必须是两个独立维度；observed→managed 需要两阶段预留，不能先取消观察租约再启动。**

**依据：**

- §8.1 的 `auth_required`、`version_incompatible` 直接写“释放租约”过于粗糙：如果认证错误来自运行中的子进程，释放租约等于把仍在运行的进程变成无主。
- 反例 A：运行时输出认证错误但子进程还在。若按 `auth_required` 释放，违反“租约过期不等于进程停止”和“停止证明只来自监督”。若错误明确来自启动前探针，则不适用；规则要注明这个前提。
- 反例 B：A 的用户会话已有 observed lease 在上传；管理员要求受管启动。若先把 observed lease 改成 managed lease，再收到 `native_busy` 并释放，会把仍有效的观察上传一起取消。
- `native_busy` 是失败原因，不是 copy 状态；状态应回到 `Materialized`（或 `StopUnknown`），并保留 `lastStartFailure`。

**反例裁决：**

- 反例 A **成立**：认证错误 + 子进程存活 + 释放租约 = 无监督运行。正确结果是 `reason=auth_required, processState=created_alive_or_unknown`，lease 保持到过期，Run 标 `stop_unknown`，不产生停止证明。
- 反例 B **成立**：先换 managed lease 会破坏观察上传。正确做法是用 `starting reservation`，在 Agent 真正接管会话前不改变 observed lease。

**建议规则：**

两个维度：

```text
reason ∈ { native_busy, auth_required, version_incompatible,
           workspace_invalid, process_exited, unknown }
processState ∈ { not_created, created_exited_tree_zero, created_alive_or_unknown }
```

释放矩阵：

| reason | processState | 处理 |
|---|---|---|
| 任意（含 auth/version/workspace 的启动前探针） | `not_created` | 释放 reservation/lease；Run `failed/not_started`；可重试 |
| `native_busy` / 任意 | `created_exited_tree_zero` | 释放；记录 `process_exited` + reason；不产生执行权 |
| 任意 | `created_alive_or_unknown` | `stop_unknown`；不释放当前 lease；禁止 handoff；禁止重试启动 |
| `unknown` | `not_created` | 释放；提示未知失败 |
| `unknown` | 无法证明 | `stop_unknown` |

**observed→managed 的合法路径（两阶段）：**

1. `start.reserve`：Hub 给受管启动一个短 TTL 的 `starting reservation`，**不授予上传权**，也不撤销 observed lease；记录 `pendingManagedStart`。
2. Runner 启动受管 Agent；适配器确认“已接管会话”（进程存活且会话锁/占用成立）后，发送 `start.running`。
3. Hub 在事务里把 reservation 提升为 `ManagedLease(epoch+1)`，同时结束 observed lease；上传权无缝切换。
4. 如果 `native_busy` 且证明未接管：丢弃 reservation，observed lease 原样继续；用户仍可观察上传。
5. 如果启动进程存活但无法确认接管：`StopUnknown`；不能提升，也不能释放 observed lease（否则出现无主进程）；按异常路径停止并取证。
6. 如果提升 ACK 丢失：Runner 用 `requestId` 重试；Hub 返回已提升的 lease；若 reservation 已过期而进程仍在，必须停止并取证，不能留下无监督进程。

对于本来没有 observed lease 的 `Materialized` copy，仍使用 reservation，只是没有旧 lease 需要保护。

**`native_busy` 是否单独状态：** 不需要；它是 `reason`。`Materialized` + `lastStartFailure=native_busy` 足以表达。若要 UI 更直观，可加派生的 `StartRejected` 展示态，但不进入持久化状态机。

**安全退出但无法识别错误：**

- 有归零证明：`reason=unknown, processState=created_exited_tree_zero`，释放，Run failed。
- 无归零证明：`reason=unknown, processState=created_alive_or_unknown`，`stop_unknown`，不释放。

**验收：**

- 适配器矩阵测试：每个 reason × 三个 processState，释放行为符合上表；认证错误且子进程存活时不释放。
- observed lease 存在时受管启动返回 `native_busy`：observed lease 不变，后续本地历史仍可上传；没有出现两个上传者。
- `start.running` ACK 丢失后重试：只提升一次，epoch 只加一。
- 无法识别错误且 tree 未归零：`stop_unknown`，handoff 拒绝。

---

## Q9：本地唯一写者是经验证的适配器前提，还是平台可保证的不变量？

**判断：同意 Codex。** 应写成“经适配器验证的能力前提”，不是平台不变量；同时补 copy 身份和同一 home 的多 Runner 约束。

**依据：**

- §2 断言“同一原生文件同一时刻只能有一个 Agent 进程”，但这是 Agent 的实现行为，不是平台能强制执行的。§8.1 自己也说不能把它当安全边界。
- 反例“两个写者交替追加合法完整行”成立：偏移、行交错、head 突变都可能检测不到。协议只能说“在支持矩阵内成立”，不能说“所有并发都可检测”。
- 数据目录锁（§8.10）只覆盖同一个 data-dir；两个 Runner 用不同 data-dir 观察同一个原生 home 时不会互斥。这是真实缺口。
- 复制设备凭据会让两台机器共享 deviceId；仅靠 deviceId 无法区分运行时。

**反例裁决：**

- 两个写者交替追加合法行：**成立**，协议不能检测所有并发；只能在能力缺失时降级为 observer/未知。
- 两个 Runner 不同 data-dir 同一 home：**成立**，data-dir 锁无效；需要 home 级锁或 Hub copy 去重。
- 复制 `runner/device.json`：**成立**，两个 runtime 都声称同一 device；需要 `runtimeId` + `machineId` 绑定，旧 runtime 被 fence。

**建议规则：**

1. **能力矩阵**（每个 Agent/版本）：

```text
exclusive_session_open    是否拒绝第二次占用（实测）
append_only_transcript    运行中是否只追加、不改写已提交前缀
stable_error_signatures   启动失败是否有稳定退出码/输出指纹
resume_by_id              是否能按原生 id 恢复
isolated_home             是否支持独立 home/配置目录
file_identity             原生文件是否有稳定 file ID
```

能力不足时：不启用受管启动/交接，降级为只读观察；或在 UI 明确标注“此 Agent 不支持并发保护”。

2. **并发检测只是兜底**：检测到异常 → 停止自己的受管进程、标 `external_writer`/`stop_unknown`、不合并历史；不能宣称“已检测所有并发”。

3. **copy 身份**：

```text
copyId = H(deviceId, machineId, agent, nativeHomeId, nativeKey, fileInstanceId, createdAt)
```

- `nativeHomeId` 用规范化路径 + 卷 ID；`fileInstanceId` 用 OS 文件 ID，不用路径字符串。
- 重装 Runner：`runner/device.json` 保留则同 device、新 runtime；身份丢失则新 device，旧 copy 变 stale。
- 复制设备凭据：Hub 要求 `runtime.register` 绑定 `machineId`；默认每设备一个活跃 runtime；第二个 runtime 被拒绝或标 `duplicate_runtime`，只有 lease holder 能上传。
- 路径别名：解析 symlink/reparse point，使用 file ID 去重；Windows 大小写不敏感。
- 文件替换：file ID 变化或链前缀不匹配 → `copy_replaced`，不能 Adopt；注册新 copy，旧 lineage 走 fork。

4. **同一 home 多 Runner**：在 `(agent, nativeHomeId)` 上使用机器级命名互斥（OS named mutex 或 home 旁的锁文件），第二个 Runner 只能 observer-only 或拒绝启动受管。Hub 侧再用 copy 去重：相同 `nativeHomeId + fileInstanceId` 的第二个 copy 不获得 lease。

5. **明确不支持**：任意第三方写者、没有排他能力的 Agent、不可靠 file ID 的网络文件系统、同一 home 内共享原生 id 且不改 id 的多副本。这些必须在文档中列为限制，而不是隐含假设。

**验收：**

- 能力矩阵缺失 `exclusive_session_open` 时，受管启动被拒绝并提示“仅观察”。
- 两个 Runner 不同 data-dir 观察同一 home：第二个被 home 锁拒绝或降级只读；Hub 不出现两个 lease。
- 复制 device.json 启动第二 runtime：被 fence，不获得 lease。
- 替换原生文件后：链前缀校验失败，不 Adopt，注册为新 copy。

---

## Q10：在线 handoff 与其他租约申请竞争时，目标如何保留接力资格？

**判断：同意，需要显式 reservation。** 当前 §6.4 在源 stopped 后直接 activate/start，未给 B 保留导入窗口；如果共用“停止即释放为 Idle”，C 可以插入。

**依据：**

- §6.4 的时序缺少 `target_imported` 和条件 `activate`；§6.5/§8.12 的正常停止释放又允许其他设备申请。
- 源停止和 B 导入不是原子的；B 可能离线、导入失败、回包丢失。Hub 必须在停止前就固定目标，否则无法保证接力。
- §6.4 末尾“6.3 没有停止证明”在新版里已不准确：6.3 现在包含“正常停止有证明”和“过期无证明”两种来源，应同步修正。

**反例裁决：**

A 为交接给 B 完成停止；如果 `stopped` 直接释放为 Idle，C 在 B 导入期间取得租约；B 导入成功后迟到 `activate` 不能覆盖 C。**反例成立**。需要 reservation，而不是靠 activate 时再抢。

**建议规则：**

状态机：

```text
prepared → source_stopping → source_stopped
        → target_importing → target_imported
        → activating → active
        任意阶段 → failed | cancelled | expired
```

- `prepare` 时 Hub 写 `lineage.reservation = {handoffId, targetDevice, targetCopy, expiresAt}`；其他 `acquire`/`reconcile` 返回 `reserved`。
- 源停止：
  - 有完整证据 → lease 进入 `Reserved(target)`，不是 Idle；源在最终批次后不能上传。
  - `stop_unknown` → 交接失败，lease 按过期/stale 处理，不能 reservation。
- 目标导入完成必须回报 `{checkpointHash, manifestHash, nativeCut, coversThrough}`；Hub 校验与源停止 bundle 一致（见 N1），才允许 `activate`。
- `activate` 在事务里把 epoch+1 给目标、清 reservation、写 active lease；重复 `activate` 返回同一 lease（幂等键 `handoffId`）。
- 回包丢失：目标重试；若 reservation 已过期但尚无第三方取得，允许在 `activationGrace` 内完成；超过后返回 `handoff_expired`，目标必须 reconcile/fork；若第三方已取得，返回 `fenced`。
- 目标离线/导入失败：reservation 到期；源已停止则 lease → Idle；其他设备可取得；交接标 failed。若源尚未停止，取消交接可保留源 lease。
- 取消与 acquire 并发：cancel 是 `WHERE reservation=handoffId` 的 CAS；acquire 是 `WHERE lease idle/expired AND reservation IS NULL`；只有一个成功。
- 普通 stop：有证据 → Idle；`stop_unknown` → 不可接管直到过期。handoff stop：有证据 → Reserved；无证据 → 交接失败，不能 Reserved。

**§6.4 表述修正：**

把“它与 6.3 的区别是：6.3 没有停止证明”改为：

> 6.4 是事前协调的交接，必须有完整停止证明和目标导入确认；6.3 是事后协调，可能来自有证明的正常停止，也可能来自无证明的过期。只有前者可以走 reservation，后者只能按 lease 过期与 fork 处理。

并在图里补 `target_imported`、`activate` 条件和失败分支。

**验收：**

- C 在 B 导入期间 acquire：返回 `reserved`；B 导入成功后 activate 成功。
- B 的 activate ACK 丢失后重试：同一 epoch，不产生第二个目标。
- cancel 与 C acquire 并发：只有一个成功；失败方得到明确错误。
- reservation 过期且无第三方：B 在 grace 内仍可 activate；超过则 `handoff_expired`。
- 源 `stop_unknown`：交接失败，不会 reservation，B 不能 activate。

---

## Q11：分叉以后，排队输入、访问权限与历史引用怎样归属？

**判断：同意，输入、授权、保留三块都需要规则；其中“结果未知的 PTY 投递不得转发”必须进入本协议，授权与保留可引用已有模块但要写 fork 前置条件。**

**依据：**

- §8.10 只说本地自用没有 PTY/输入投递，§9 没有定义 fork 后的输入归属。
- 输入已写入 PTY、ACK 丢失时，无法知道 Agent 是否执行；转发给 B 可能重复执行，且 B 的 Run 与 A 的原生记录无关。
- fork 创建与上传期间可能发生仓库授权撤销；父检查点被清理会让 X1 无法恢复。仅保存 parent ID 不够。
- “PTY 接收字节”与“Agent 已执行任务”不是同一个确认边界；需要分开的状态。

**反例裁决：**

- 反例 A：输入写入 A 的 PTY，ACK 丢失；A 失去 epoch，B 取得 X0，A 分叉成 X1。若把未知输入转发给 B，可能重复执行。**成立**；必须禁止自动转发。
- 反例 B：A 在 fork 创建/上传期间被撤销仓库访问权；或父检查点 C 被清理，X1 只有 C 后增量。**成立**；fork 必须重新校验授权，父检查点必须 pin。

**建议规则：**

1. **输入状态机**：

```text
queued → delivering → delivered_unknown → observed → executed
                     ↘ cancelled / failed
```

- `delivering`：PTY 写入开始。
- `delivered_unknown`：PTY 写入返回/超时，但没有 Agent 记录确认。
- `observed`：原生转录出现对应记录。
- `executed`：Agent 事件或工具结果确认完成（如果适配器支持）。
- 只有 `observed`/`executed` 能证明执行；PTY ACK 只证明字节被接收。

2. **epoch 变化/fork 后的归属**：

- `queued` 输入仍属于原 lineage（X0）的输入队列；fork 不复制。X1 的队列为空。
- `delivering`/`delivered_unknown` 永远不自动改投其他 Run；在原 lineage 标 `input_uncertain`，等待用户确认或放弃。
- 用户若要重发，必须新建 `inputId`，并接受可能重复执行；UI 明确提示。
- `InputHolder` 随执行权转移；fork 重置，不能继承。
- 新输入到 X1 只进入 X1 队列，不能投递到 X0。

3. **授权**：

- `fork.create` 重新校验请求者/设备的仓库访问权；X1 继承 fork 时的范围，不能扩大。
- 父 lineage 的 scope 与子 scope 取交集；父范围后续缩小，子访问也按当前授权重新评估（同时保留 `scopeAtFork` 作为审计）。
- 授权撤销只影响平台访问，不影响已在本地的文件；UI 要说明这一点。

4. **保留**：

- `fork.create` 必须 pin 父 checkpoints、manifest 和 CAS 对象；引用计数未归零前禁止 GC。
- 若无法 pin（配额/对象缺失），fork 失败，不能创建不可恢复的 X1。
- X1 的历史前缀按引用共享父 lineage 的记录；读取时校验当前授权。父检查点删除会导致 X1 不可恢复，因此禁止。
- 历史引用与 CAS 保留属于 content 模块；本协议写 fork 前置条件和失败语义。

5. **本协议 vs 已有协议**：

- 必须在本协议：输入不确定状态、fork 不自动转发、fork 前授权校验、fork 失败语义。
- 可引用已有协议：输入队列的具体投递/取消 API、`sessions/access.go` 的授权匹配、`content` 的 CAS 引用计数。但要在本协议里写明交叉引用，避免实现遗漏。

**验收：**

- 输入写入 PTY 但未观测到记录，随后 fork：B 的 X0 不收到该输入；X1 队列为空；原 lineage 显示 `input_uncertain`。
- 撤销仓库访问后 fork：返回 403；不创建 X1。
- 删除被 X1 引用的父检查点：被拒绝；X1 重启后仍可恢复。
- `queued` 输入在 fork 后仍留在 X0；用户重发到 X1 使用新 inputId。

---

## 新增问题

### N1：停止证据、最终检查点与历史 ACK 必须是一个封存 bundle

Q2、Q7、Q10 都依赖同一个前提，但 §6.4/§6.5 目前把 `stopped`、`checkpoint.put`、`history.batch` 写成独立消息。若源停止证据先到、最终检查点后到，Hub 可能激活一个 `coversThrough < historyHead` 的目标；若最终检查点先到、证据后到，又可能把未归零的进程当成已停止。

**建议：** 引入 `stopBundle`：

```text
stopBundle {
  runId, epochAtStop, stopEvidence,
  checkpoint { nativeCut, coversThrough, manifest, hash },
  finalHistory { offset, recordCount, chainHash },
  sealedAt, deviceSignature
}
```

Hub 只有在 bundle 完整且 `checkpoint.coversThrough == finalHistory.head` 时才允许 release/reserve/activate。Hub 离线时 bundle 整体落盘，重连后整体重放；不能拆分上报。普通 stop 可以只要求 evidence + finalHistory，但 handoff 必须要求完整 bundle。

### N2：`reconcile` 必须返回一次性 decision token，上传不能只带 base

Q4/Q6 只规定 `reconcile` 返回 Adopt/Fork，但如果 Runner A 和 C 同时拿到同一个“可 Adopt”判断，二者都可能上传。需要让 `reconcile` 的 grant 本身成为 lease（或返回 `decisionId`，上传时必须引用），并在同一事务里递增 epoch。上传只校验 `base` 不足以防止两个客户端都认为 base 正确；必须校验 `leaseId/decisionId`。

**建议：** `reconcile` 的 `authority=grant` 返回 `{leaseId, epoch, decisionId}`；`history.batch` 必须带 `leaseId` 和 `decisionId`；`decisionId` 一次性、绑定 `(copyId, base, head)`。没有 decision 的上传一律拒绝。

### N3：open fork 也需要 checkpoint 覆盖规则

§6.3 允许 X1 作为 open fork 持续上传历史增量，但 B 之后若要恢复 X1，仍会遇到 Q2 的 `checkpoint_lag`。需要在 X1 上应用同一规则：只有覆盖 X1 当前 historyHead 的检查点才能恢复；否则 X1 也只能查看历史或再分叉。不能因为“它是新 fork”就放宽。

**建议：** `fork` 记录 `open=true`；open fork 可上传历史，但 `resume` 前置条件与 X0 相同；UI 显示“历史可读、暂不可恢复”，直到生成覆盖 head 的检查点。

---

## 建议达成的共识

1. 平台承诺“上传线性化”，不承诺“执行/外部副作用恰好一次”；handoff 与无证明 recovery 必须分开表达。
2. checkpoint 必须携带 `coversThrough` 与记录链哈希；`coversThrough` 不覆盖当前 historyHead 时不得续写原 lineage，只能等待或 fork。
3. 检查点一致性用“记录链前缀 + 依赖闭包 + 质量等级”表达，不使用 512 字节 `FileHeadHash` 或 mtime 作为祖先证明。
4. 注册/重连/adopt/fork 共用同一个事务决策函数；`content` 与 `authority` 分开返回；默认冲突 Fork，不自动快进。
5. 自动刷新只做元数据；同路径物理恢复必须显式、备份或使用隔离 home；UUID 重写只属于显式 fork-clone。
6. 所有权属消息带 `(lineage, epoch, holder, runtimeId, requestId)` 条件更新；旧 epoch 只能更新旧 Run，不能释放新租约；Hub 是过期时间的唯一裁决者。
7. 停止证据、冻结快照、Hub 确认是三个独立事实；新实例只能 relay 旧证据，不能重新生成；证据绑定停止时的 epoch。
8. `reason` 与 `processState` 分离；observed→managed 用两阶段 reservation，`native_busy` 不撤销观察租约。
9. 本地唯一写者是适配器能力前提；copy 身份用设备/机器/home/file ID；同一 home 多 Runner 需要 home 级互斥或降级只读。
10. handoff 在停止前 reservation 目标，源停止进入 Reserved 而不是 Idle；目标导入成功并校验 bundle 后才 activate。
11. fork 不自动转发未确认输入；fork 重新校验授权；父检查点与 CAS 对象 pin 到所有子 lineage 结束。
12. stopBundle 原子封存；reconcile 授予必须产生 lease/decision token；open fork 遵守同一 checkpoint 覆盖规则。

## 仍有分歧或需要 Codex 复核的点

1. **无证明 recovery 是否自动启动受管执行。** 我建议默认显式确认；如果产品坚持“B 可立即接管”，至少要有 `stopProof=false` 的持续告警和审计，不能静默。
2. **平台已推进、A 有相同前缀和额外尾部时是否允许快进。** 我建议默认 Fork，保留 `fast_forward` 作为显式操作；Codex 可能认为快进可自动化。需要用户决定。
3. **同路径物理恢复是否允许。** 我建议只允许显式 `replace_local_copy`；如果产品要求“一键拉取到当前路径”，必须接受用户进程竞态并明确风险。
4. **配额不足时 fork 失败还是驱逐旧检查点。** 我建议 fork 失败，避免创建不可恢复的 X1；若产品要求可用性优先，需要定义“先复制父检查点再驱逐”的顺序。
5. **每设备是否允许多个 runtime。** 我建议默认一个；若允许多个，必须定义 runtime fencing 和 copy 去重，否则复制凭据会变成双写。
6. **`weak` 检查点是否允许用于 handoff。** 我建议只用于 recovery/fork 的“尽力恢复”，handoff 要求 `strong`；Codex 可能认为运行中快照足够。

## 需要用户决定的产品取舍

1. 无停止证明的接管：自动执行 vs 显式确认；默认策略和 UI 告警文案。
2. 冲突处理：统一 Fork vs 允许快进/自动合并；是否提供管理员 `fast_forward`。
3. 本地副本刷新：只自动更新元数据；同路径覆盖是否需要产品入口和风险确认。
4. 检查点保留配额：fork 失败 vs 驱逐旧对象；保留期限。
5. 执行唯一性的对外措辞：是否在 UI/文档中明确“外部副作用可能重复”。
6. 同一台机器多 Runner/多 runtime 的支持级别。

## 需要 Agent 实测的前提

1. Claude Code 与 Codex 在“同一原生会话被占用”时是否稳定拒绝第二次启动；退出码、stderr/stdout 指纹是否随版本变化。需要至少两个版本各一组样本。
2. 运行中的原生转录是否严格只追加；子会话、附件、索引文件是否会被改写；`weak` 检查点能否覆盖这些依赖。
3. 独立 home（Claude config dir / `CODEX_HOME`）下能否按原 native id 恢复；是否存在全局索引导致跨 home 串话。
4. PTY 写入 ACK 与实际 Agent 执行之间的边界；Codex/Claude 是否有可观测的“任务已执行”事件。
5. Windows 文件 ID 在重命名、复制、OneDrive/网络盘上的稳定性；rename 时打开句柄的行为。
6. 两个 Runner 使用不同 data-dir 观察同一 home 时，Agent 是否仍只允许一个写者；观察者是否会影响 Agent 的锁。
7. Hub 重启和时钟前后跳变时，SQLite 中 `expiresAt/lastRenewedAt` 的实际行为；`maxSkew` 取值的实测依据。
8. 授权撤销后，已 materialize 的本地副本与平台读取的边界；fork 期间撤销的实际时序。

## 共识表（待 Codex 逐项复核）

| 问题 | DeepSeek 判断 | 候选规则 / 未决点 | 需用户决策或实测 |
|---|---|---|---|
| Q1 | 同意 | 三层保证；handoff 与 recovery 分开；无证明 recovery 默认显式启动 | 自动/显式策略；副作用重复的对外措辞 |
| Q2 | 同意（真实缺口） | checkpoint 增加 `coversThrough`；不覆盖 head 时 `checkpoint_lag`，只能等待或 fork | `allow_history_gap` 是否作为管理员逃生口 |
| Q3 | 同意（真实缺口） | 记录链前缀 + 依赖闭包 + `strong/weak/partial`；不用 512 字节头 | 运行中 `weak` 是否可用于 handoff；附件冻结成本 |
| Q4 | 同意 | 统一决策函数；`content` 与 `authority` 分离；默认 Fork | 快进是否允许；相同 tail 时是否自动 claim |
| Q5 | 部分同意 | 自动只刷新元数据；物理恢复显式/隔离 home；UUID 重写仅 fork-clone | 同路径覆盖入口；独立 home 的产品形态 |
| Q6 | 同意 | 全动作 epoch 条件更新 + requestId 幂等；Hub 裁决过期；lease/copy 状态分离 | `maxSkew`、grace 参数；是否允许多 runtime |
| Q7 | 同意 | 归零证据/冻结快照/Hub 确认三分；新实例只 relay；证据绑定 epochAtStop | UI 三态展示；停止总超时 |
| Q8 | 同意 | `reason × processState`；两阶段 reservation；`native_busy` 只是 reason | observed→managed 是否允许自动转换 |
| Q9 | 同意 | 能力矩阵；copy 身份含 machine/home/file ID；home 级互斥；明确不支持边界 | 支持哪些 Agent/版本；多 Runner 支持级别 |
| Q10 | 同意 | handoff reservation；源停止进 Reserved；导入校验后 activate；修正 §6.4 表述 | reservation/activationGrace 时长；目标离线策略 |
| Q11 | 同意 | 输入三态；fork 不转发未知输入；fork 重校验授权；父检查点 pin | 保留期限；授权撤销后的读取策略 |
| N1 | 新增 | `stopBundle` 原子封存 | handoff 是否强制 bundle |
| N2 | 新增 | reconcile 返回一次性 decision/lease；上传带 decisionId | 是否允许无 decision 的观察上传 |
| N3 | 新增 | open fork 同样要求 checkpoint 覆盖 head | open fork 的恢复展示策略 |
