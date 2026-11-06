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

包内覆盖率从约 2.8% 提升到约 13.6%。

## 仍需事务读写

这些动作依赖历史链、回执、事件或外部校验，迁移前需要先定义对应的 effect：

- `observer.register`、`reconcile`：需要 `HeadAt` 读取与历史前缀判断。
- `history.batch`：需要 Append、Receipt、Event effect。
- `live.publish`：需要实时发布校验与回执。
- `checkpoint.put`：需要检查点接受与 CAS 钉住。
- `stop.evidence`、`archive.stale`：需要停止证明与历史围栏。
- `fork.create`、`branch.capture`：需要历史 fork 与回执。

不要在 `Decide*` 里直接调用 `Transaction`；新增存储操作时先增加 effect，并让 `applyDecision` 执行它。测试直接调用决策函数，覆盖成功、拒绝与 copy-on-write 不修改原状态三种情况。
