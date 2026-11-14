# ADR-0003 实施前差距（历史基线）

本页从 [ADR-0003](../adr/0003-session-execution-protocol-details.md) §10 移出，记录协议制定时（2026-11-03）的代码基线。表中链接指向的代码多已删除或重构，仅供追溯。


下表保留协议制定时的代码基线；实体迁移、Runner 切换和当前仍缺少的原生能力以 [执行协议框架](../design/lineage-protocol.md) 为准。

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

