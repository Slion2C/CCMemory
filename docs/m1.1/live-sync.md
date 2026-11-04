# 实时投影与事件增量（批次 B）

本文件描述 `internal/runner/livesync` 与 `internal/app/runner_live.go` 当前实际实现，以及仍未完成的部分。它不改变 lineage 协议，不推进规范历史头，也不改变 `recoverable` 的判定。

## 三类上传对象

- **历史投影（history-only）**：只含 user/assistant 文本。工具调用、工具输出、参数不进入投影。CAS kind `history-projection`，信封固定 `canonical=false`、`recoverable=false`。每个待确认信封持久化规划时的 fence，租约、epoch、runtime generation 变化后丢弃，不在新权限下重放。
- **事件增量（partial-live）**：从已确认游标起算的原生字节范围，上传前脱敏（`SanitizeScope`，使用 `redact.Text`）。原生文件保持原样，游标与前缀哈希仍按原始字节推进。CAS kind `event-delta-scope`。清单固定 `recoverable=partial`、`canonical=false`。
- **依赖（companion）**：每轮由 adapter 的 `Collect` 枚举当前依赖闭包，按原始字节摘要比较。仅新增或变更的文件上传脱敏副本（CAS kind `event-delta-dep`），清单记录逻辑路径、原始摘要与对象摘要。依赖变化可以在没有新字节时单独提交，不移动游标。

## 游标与提交

- `Ledger` 持久保存已确认偏移、`[0, offset)` 的 SHA-256 与哈希状态。增量从游标起算，不再从基线重发尾部。
- `CommitDelta` 从原生文件重读 `[From, To)`，校验 `RawSHA256`，推进前缀哈希，合并依赖闭包，保存游标后才删除任务。重放提交是幂等的。
- 清单不含时间戳，同一范围和同一权限生成的字节相同。`BatchID` 绑定 lineage、copy、基线、原始范围摘要、前缀摘要、依赖更新、租约、epoch、runtime generation 与 expectedHead。
- 改写检测：文件身份、头部哈希、`[0, offset)` 前缀摘要、history_base、依赖缺失任一变化都会要求新基线；压缩或归档源为 `blocked`，游标不动。

## 基线与引导（显式授权）

- 没有已提交基线时，实时上传不会自动整包上传。需要显式设置 `--live-bootstrap` 才允许自动建立基线（包括改写后的新基线）。默认关闭时，增量等待手动完整检查点。
- 基线整包发布前先按字节预算预留空间。预算不足时不发布。
- `--checkpoint-interval` 仍是完整检查点的唯一定时整包上传，默认关闭。

## 调度与预算

- 投影防抖 5 秒，增量防抖默认 60 秒（`--delta-interval`）。MaxWait 按首次未提交变化计时，持续写入的源仍会按时上传。
- 预算持久化到 `runner/live/budget.json`（`--delta-bytes-per-hour`，默认 256 MiB），重启不重置。每次上传尝试（含重试）和基线发布都计入。
- 后台 goroutine 与 `client.Run` 共用取消信号，停止时最多等待 5 秒。

## 已验证

- livesync 单元与循环测试：脱敏后的 scope 与原始摘要、依赖-only 提交、超过 8 MiB 的多轮覆盖无重叠、提交幂等、ACK 丢失重放、预算重启持久化、防抖 MaxWait。
- app 级增长测试：经真实 `Capture` 建立基线后，三轮追加，每轮 scope 与追加字节一致，上传远小于转录大小，投影不含工具输出。
- 上述测试在 `-race` 下通过。

## 仍未完成

这些条目没有实现，不能视为完成：

1. **canonical 正文通道**：`ProtocolRunner.observe` / `upload` 仍实时通过 `history.batch` 上传全部 tool 正文。投影与增量只是额外上传，没有降低工具实时流量。需要把正文上传与租约注册/心跳分离，并纳入增量调度与预算。
2. **Hub 原子 live 发布动作**：Hub 还没有 projection/delta/baseline 元数据的发布动作。CAS 对象上传仍只是 staging，Hub 不在事务内校验 lease、epoch、runtime generation、copy、expectedHead。Runner 侧围栏存在 TOCTOU。
3. **远程读取与搜索**：没有按 lineage 分页读取 projection/delta 的端点，前端也没有 history-only 视图。
4. **Hub checkpoint 验证**：Hub 仍信任 Runner 上报的 `recoverability` 字符串，没有在 Hub 侧用可信证据重新推导。
5. **BlobClient 内部重试**：预算按 `PutFile` 调用计量，不统计 `BlobClient` 内部分块重试的实际字节。
6. **Codex 附件**：Codex 的附件收集没有实现，依赖闭包目前只覆盖 adapter 的 `Collect` 结果。
7. **集成 seam 测试**：真实 HTTP、Hub、Runner 端到端测试未补齐（多轮 >8 MiB 经 HTTP、lost ACK 各崩溃点、跨 lease 变化等）。
