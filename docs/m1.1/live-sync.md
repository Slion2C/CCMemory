# 低带宽实时投影与事件增量（批次 B）

本文件记录 `internal/runner/livesync`、`internal/app/runner_live.go` 的规则和限制。它不改变 lineage 协议，不推进规范历史头，也不改变 `recoverable` 的判定。

## 三类上传对象

- **历史投影（history-only）**：脱敏后的用户/助手文本、每条原始记录的 SHA-256、源偏移、记录 ID、批次 ID 和投影头。CAS kind 为 `history-projection`，信封固定 `mode=history-only`、`canonical=false`、`recoverable=false`。
- **事件增量（partial-live）**：基线之后的原始 JSONL 字节范围（CAS kind `event-delta-scope`）加一个增量清单（kind `event-delta`，固定 `recoverable=partial`、`canonical=false`）。范围内包含完整工具调用、参数、结果和退出状态，因为是原始记录，没有解析丢失。
- **完整检查点（checkpoint）**：沿用 `--checkpoint-interval`，默认关闭，显式设置后才按间隔执行完整导出上传。

## 幂等与重放

- 投影头是原始记录哈希的链式哈希。同一输入重新规划得到相同的批次 ID 和相同字节。
- 待确认的信封和增量任务写入 `runner/live/`。ACK 丢失后，下一次 tick 重放同一文件，CAS 按摘要去重。
- 投影 ACK 只能从本地位置开始。重复的 ACK 不移动游标。
- 进程在保存位置后、删除待确认文件前崩溃，下一次只会重复应用同一 ACK，结果不变。

## 基线与重写判定

`PlanDelta` 在以下情况强制新基线：文件头哈希变化（重写）、文件变短（截断）、Codex `history_base` 变化、基线依赖对象在本地缺失。投影同样在文件头变化或变短时进入新代际，并要求从偏移 0 重读。

## 围栏

每次上传前重新读取 Hub 快照。租约 ID、claim epoch、runtime generation 任一变化即拒绝；规范历史头记录数回退，或记录数相同但哈希不同，也拒绝。变化后的旧任务被删除，不会在新租约上重放。

## 调度与限流

- 防抖：文件大小变化后静默 `--delta-interval`（默认 60 秒）才上传；持续变化时最多等待 5 倍间隔。
- 限流：`--delta-bytes-per-hour`（默认 256 MiB）。超限则本轮跳过，下一轮再试。限额在内存中计数，重启后重新开始。
- 后台 goroutine 独立运行。`Step` 只把最新快照交给它，不阻塞启动、输入。Runner 停止时最多再等 5 秒。

## 限制（必须知道）

- **Hub 不校验 lease 对 CAS 对象的写入。** 围栏只在 Runner 侧执行。过期 Runner 仍可上传 blob，但这些对象不改变 lineage，也不会成为 READY。
- **远程查看与搜索的读取接口未实现。** 投影和增量目前只以 CAS 引用形式存在，Hub 没有索引它们的界面。
- **头哈希只校验文件开头**，与现有历史同步的语义一致。中段改写而开头不变时检测不到。
- **未对真实 Claude Code 或 Codex 运行恢复验证**，因此没有任何 `passed` 证据。
- 基线依赖是基线清单中的非主文件对象。它们的存在性只检查本地 `checkpoint-objects`，不检查原生 home 中的伴随文件。
- 新增代码没有跑 `-race`：本机当前环境未开启 cgo。
