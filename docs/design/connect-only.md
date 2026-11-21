# 仅遥控会话（connect-only）与结构化审批

本文件描述 `--session-policy=connect-only`、按需终端转发和结构化审批的实际行为。它不改变 lineage 的历史链语义，也不把远程控制变成可恢复的备份。

## 1. 策略是会话事实，不是界面开关

`TransportPolicy` 存在 lineage 状态上，取值 `sync`（默认，空值等价）或 `connect-only`，并带 `TransportPolicyVersion`。策略在 `start.reserve` 时冻结进 Run，因此一个已经在跑的 Run 不会因为随后修改会话策略而改变行为。

- Runner 用 `--session-policy=connect-only` 决定**新建** lineage 的策略；未知取值在解析阶段就被拒绝，不会静默退回 `sync`。
- 已有会话改策略需要管理员调用 `session.policy` 动作。该动作要求：调用者已认证且为管理员、会话没有活动预留／租约／待处理检查点请求、当前 Run 已停止。不满足时返回 `transport_policy_refused`，不会半途改变策略。
- Hub 在 `Snapshot.Capabilities` 中宣告 `connect-only/v1`。缺少该能力的一端必须拒绝策略，而不是退回备份。

## 2. 双端拒绝内容上传

Hub 对 connect-only 会话拒绝以下动作，即使请求来自旧客户端或残留 outbox：

| 动作 | 结果 |
|---|---|
| `history.batch` | `transport_policy_refused` |
| `live.publish` | 同上 |
| `checkpoint.put`、`checkpoint.progress` | 同上 |
| `fork.create`、`branch.capture` | 同上 |
| `observer.register`／`reconcile` 且携带 `Lines` | 同上 |

仍然允许的是控制事实：`copy.register`、`lineage.create`、`observer.register`（不带正文）、心跳、`start.reserve`、`lease.activate`、`run.stop`、`stop.evidence`、诊断上报。

Runner 在相同边界上自行停止：`observe` 只做元数据握手，不再读取原生文件；`flushCanonical`、`sendProjection`、`sendDelta`、`captureBaselineTask`、`captureCheckpoint`、定时采集全部直接返回；`uploadWith` 作为兜底再判一次。

旧 outbox 被保留但暂停，不删除、不改写、不重发。已存在于 Hub 的历史不自动删除；界面必须说明"旧历史仍存在，此后不备份"。

## 3. 停止语义：记录未同步，而不是伪造终态

connect-only 的停止证据带 `historyUnsynced: true`：

- `FinalHistory` 仍是 Hub 当前头，不冒充本地最终头；
- `checkpointId` 必须为空；
- 不推进 `HistoryHead`，不产生可恢复命名，不满足 handoff。

`stop.evidence` 对这类证据要求 `FinalHistory == state.HistoryHead` 且没有 checkpoint，因此它既不能挂上包里没有的检查点，也不能被后续流程当作真实最终包。

## 4. 按需终端：没有观看者就不上传正文

Hub 与 Runner 通过设备能力 `terminalDemand` 协商。协商成功后的帧序列：

1. Hub 在 relay 的 ready 帧里带 `demand: true`，Runner 据此进入门控模式；
2. 第一个浏览器连上时，Hub 下发 `{"type":"demand","active":true}`；
3. 最后一个浏览器离开时下发 `active:false`，同时清除 Hub 侧回放缓冲。

Runner 只跳过网络转发，仍然持续排空本地 PTY，因此 Agent 不会因为没人看而阻塞。重连后 Hub 发送的回放标记会如实报告丢弃量：缓冲区已清空时 `bytes=0`，`dropped` 等于此前累计输出。

旧 Runner 不宣告该能力，Hub 不发 `demand` 帧并保持原行为；旧 Hub 不发带 `demand` 的 ready 帧，Runner 保持持续转发。`demand` 帧在 Runner 侧被识别为控制帧，不会写入终端输入。

**门控只对 connect-only 会话生效。** 同步会话保持历史行为：首个观看者出现前产生的输出仍会进入 Hub 缓冲并可回放。

Hub 侧中转缓冲上限为 `RemoteReplayLimit`（256 KiB），与本地终端的 1 MiB 回放预算分开。

## 5. 按操控端暂停备份（手机只遥控）

会话级 `connect-only` 是**永久**策略。日常更常见的情形是：会话跑在电脑上，手机只是打开来看和操作，希望"我在手机上用的时候不要往 Hub 备份"。这由**操控端自我声明**实现，而不是给会话写入策略。

**一次性开启**：在手机浏览器访问 `GET /api/client-policy?remoteOnly=1`（需已登录）。该浏览器从此带上 `agentrepo_remote_only=1` 的 Cookie，终端 WebSocket 握手会自动携带，因此**无需界面改动**。关闭用 `remoteOnly=0`。也可以用 `POST /api/client-policy {"remoteOnly":true}`。

**读取当前选择**：无参数的 `GET /api/client-policy`（同源或地址栏导航）返回 `{"remoteOnly":true|false}` 且不修改 Cookie，供界面在刷新后渲染开关；设置和读取都要求已登录，跨站链接不能翻转该偏好。`--trust-same-host-proxy` 下 Cookie 按 HTTPS 语义加 `Secure`。

**生效范围**：该浏览器**附着某个会话的终端时**，Hub 拒绝这个会话的全部内容上传（历史、投影、增量、检查点、fork），返回 `remote_control_active`；控制类动作（心跳、租约、启停证据、审批）照常。

**边界**：

- 只影响这一个会话、这一段时间。手机断开终端后备份立即恢复，电脑端始终保有完整功能。
- 电脑端同时开着同一会话不受影响：它自己的附着不声明 remote-only。
- 同一会话被两台手机同时附着时，任一 remote-only 存在即暂停。
- 未声明该偏好的浏览器行为完全不变。
- 拒绝是**暂时**的：Runner 保留待办任务，静默跳过约 2 分钟再试，不丢弃 outbox，也不在每次重试时重算前缀。

**未覆盖**：只看会话列表、不开终端时不触发暂停。这是"使用时才暂停"的定义，不是"这台设备永久不备份"；需要永久效果请用第 1 节的会话策略。

## 6. 结构化审批

审批是一段有界协议，不是屏幕识别。

**请求**：Agent 侧适配器报告"正被阻塞的提示"，Runner 补齐会话／运行／设备身份后上传。Hub 只接受运行中的当前 Run，身份字段全部由认证信息推导，正文不能指定。

**决定**：只有已认证的浏览器可以提交，且执行设备自己的令牌被明确拒绝——拥有 Run 的设备不能批准它自己的提示。决定绑定 `revision` 与 `digest`，两者任一不符即返回冲突，因此一个为旧命令抓取的决定无法复用到新提示上。

**确认**：只有拥有该 Run 的设备可以调用 confirm，报告 `consumed` 与固定错误码。手机收到 `decided` 只表示答案已记录；`confirmed` 才表示 Agent 接受。适配器失败时记录 `unknown`，不重放一个结果未知的动作。

**幂等**：相同决定重复提交返回原结果；相反决定返回冲突；过期提示返回 410 并保持未决语义。

**限制**：`pending` 每 Run 最多 16 个，标题 200 字节，详情 64 KiB，说明 1 KiB，决定只接受 `allow_once`／`deny`。放不下的提示回终端处理，绝不截断后直接批准。

**默认关闭**：`ApprovalAdapter` 为 nil 时不产生任何结构化审批，所有提示都在终端回答。本版本不包含任何真实 Agent CLI 的审批适配器；`ApprovalAdapter` 是留给已验证适配器的接口。

## 7. 未覆盖

- 没有 APNs／FCM／Web Push；手机离线时提示留在原终端。
- 没有端到端加密：Hub 中转期间可以读取终端的正文与审批详情。声明这一点，不宣称 E2EE。
- 没有在 Hub 侧实现"每进程总回放预算"以外的内存配额统计。
- 没有真实 Agent CLI、模型、凭据或双设备验收。
