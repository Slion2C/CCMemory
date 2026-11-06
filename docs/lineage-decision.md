# Lineage 决策模块

状态：持续迁移（2026-11-06）。`internal/sessions/lineage/decide.go` 是协议规则的纯决策面；`service.go` 的 `transition` 只保留仍需事务读写的动作。

## 模式

每个决策函数接收当前的 `State`、`Request` 和它需要的读取输入，返回：

- `Decision{State, Effects}`：新的状态值与需要事务执行的副作用；
- `handled`：false 表示该动作仍由 `transition` 处理；
- `error`：拒绝时返回错误，调用方不持久化任何状态。

决策不得打开存储，也不得修改传入的 `State`。可变的 map 与指针（`Runs`、`Lease`、`Reservation`、`CheckpointRequest` 等）在 `cloneRunState` 中复制。`service.go` 的 `applyDecision` 执行 `Effect`，然后写回状态。

效果目前包括：

| Effect | 含义 |
| --- | --- |
| `Unpin` | 释放工作区检查点占用的 CAS 引用 |
| `Audit` | 校验一次 Git 恢复绑定 |
| `PutCatalog` | 持久化工作区目录快照 |
| `PutCopy` | 持久化物理副本 |
| `PutListening` | 持久化监听选择行 |
| `Append` | 追加历史批次并返回事件 |
| `PutReceipt` | 持久化幂等回执 |
| `Verify` | 校验检查点绑定 |
| `Pin` | 钉住检查点的 CAS 引用 |
| `PutState` | 持久化一个完整聚合状态 |
| `ForkHistory` | 把历史前缀复制到子 lineage |

## 已迁移

- `workspace.aborted`、`workspace.integration`、`worktree.report`
- `workspace.bind`（`DecideWorkspaceBind`）
- `checkpoint.discarded`、`checkpoint.audit`
- `lineage.create`、`copy.register`
- `init.reserve`、`init.heartbeat`、`init.bind_copy`、`init.stop`
- `run.stop`、`run.fail`
- `observer.heartbeat`、`observer.release`
- `lease.upgrade`、`lease.activate`
- `start_failed`、`checkpoint.progress`
- `start.reserve`（`DecideReserve`）
- `observer.register`、`reconcile`（`DecideObserve`）
- `history.batch`（`DecideHistoryBatch`）
- `checkpoint.put`（`DecideCheckpointPut`）
- `stop.evidence`、`archive.stale`（`DecideStop`）
- `fork.create`、`branch.capture`（`DecideFork`）
- `live.publish`（`DecideLivePublish`）

包内覆盖率从约 2.8% 提升到约 16.2%。

## 现状

`transition` 已不再按 action 分支处理业务规则；它只负责准备读取输入（`HeadAt`、`LiveBatch`、`LiveHead`、`ObjectOwned`、父状态）、调用对应的 `Decide*`，并由 `applyDecision` 执行 effects。

新增协议动作时：

1. 在 `decide.go` 增加或扩展 `Decide*`，保持输入显式、返回新 `State` 与 effects；
2. 只读事实通过参数或读取闭包传入；
3. 写操作新增 effect，并在 `applyDecision` 中实现；
4. 用 table-driven 测试覆盖接受、拒绝和 copy-on-write。

不要在 `Decide*` 里直接调用 `Transaction`；新增存储操作时先增加 effect，并让 `applyDecision` 执行它。测试直接调用决策函数，覆盖成功、拒绝与 copy-on-write 不修改原状态三种情况。
