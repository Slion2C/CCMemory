# app 拆分设计：组合根与两个 orchestration engine

状态：Phase A 已实施（2026-11-06），本页作为迁移记录归档。决策见 [ADR-0004](../adr/0004-orchestration-engines.md)，当前模块结构见 [目标模块架构](../module-architecture.md) 与 [目录结构](../directory-structure.md)。文中行数、文件归属和接口草案是当时的快照。

实施进度：slice 0-3 已完成，`runnerengine.Engine.Run` 已接管 Runner 生命周期，`Config` 已按 Agent / Local / Hub / Runner 嵌入拆分，`app` 非测试代码约 1563 行。legacy `sessions.ExecutionView` 的删除仍等待兼容窗口决策。

本设计是 [目标模块架构](../module-architecture.md) 的 **Phase A**：先抽出 `runnerengine` / `checkpointengine`，让 app 退回组合根。`catalog`、`execution`、`workspace`、`live`、`access` 的拆分属于后续 Phase B–E，本文不替代那份目标结构。

## 1. 问题

`internal/app` 现在同时承担四种职责：

| 职责 | 代表文件 | 非测试行数 |
| --- | --- | --- |
| 组合（Config → 资源 → 模式入口） | `mode.go`、`resources.go` | 约 0.7k |
| Runner 编排 | `runner_live.go`、`hub_runner.go`、`runner_protocol.go` 等 9 个文件 | 约 3.6k |
| 设备端 Checkpoint 生命周期 | `code_*.go`、`checkpoint_*.go`、`protocol_checkpoint.go` | 约 1.8k |
| local / Hub 胶水与 CLI | `local_preflight.go`、`checkpoint_backup.go`、`checkpoint_maintenance.go` | 约 0.3k |

结构原因不是文件命名，而是依赖规则：core 不得引用 `storage/*`、`transport/*`、`agents/*`，所以任何「领域规则 + 存储/传输」的行为只剩 `app` 一个合法去处。规则保护了 core，却把变化都吸进了组装根：

- `Config` 34 个字段，混着 CLI、模式配置与测试钩子（`resumeProbe`、`stateEngine`、`SessionAcquisition`、`BeforePersist`）。
- `ProtocolRunner` 是 42 字段 / 23 个可设 hook 的 struct；领域逻辑以闭包写在 app；后台采集通过手工复制 18 个字段 clone。
- app 里同时存在 legacy execution 与 lineage、`codecheckpoint` bundle 与 `gitcheckpoint` hidden-ref 两套快照，以及生产不可达的 legacy canonical 发送路径。

依赖图现状（只画关键边）：

```mermaid
flowchart TB
  app["internal/app · 6.6k"]
  app --> runner["runner · ProtocolRunner / Executor"]
  app --> ctx["runner/livesync"]
  app --> st["storage/sessionfs · gitcheckpoint · gitmeta · sqlite"]
  app --> tp["transport/hubclient"]
  app --> ag["agents + agentstate"]
  app --> term["terminal"]
  classDef appfill fill:#1e3a8a,color:#ffffff,stroke:#93c5fd,stroke-width:2px
  class app appfill
```

## 2. 目标结构

```mermaid
flowchart TB
  cmd["cmd/agentrepo"] --> app["internal/app · 组合根"]
  app --> re["internal/runnerengine"]
  app --> ce["internal/checkpointengine"]
  re -. "Checkpoints port（app 注入）".-> ce
  re --> core["core · runner / sessions / terminal / agentstate"]
  ce --> core
  re --> st["storage/* · transport/*"]
  ce --> st
  app --> hub["Hub maintenance · local 胶水 · legacy adapter · serve"]
  classDef comp fill:#1e3a8a,color:#ffffff,stroke:#93c5fd,stroke-width:2px
  classDef eng fill:#d1fae5,color:#064e3b,stroke:#059669,stroke-width:2px
  class app comp
  class re,ce eng
```

- `app`：解析 `Config`、`openResources`、构造 engine、调用 `Run`、启动 `serve`；保留 Hub 端 backup / maintenance / stop-evidence 校验、local 预检与 legacy 兼容 adapter。
- `runnerengine`：一条 Runner 生命周期。持有配对/控制连接、`runnerSource` 发现、`ProtocolRunner` 装配、live worker、native restore、工作区合并、`runner-stop` localhost 服务、受管进程与终端输入桥。
- `checkpointengine`：设备端 Checkpoint 生命周期。采集（原生状态 + 代码）、发布、恢复、退役、回收；attempt ledger、失败记录、脱敏都在 implementation 内。

## 3. Interface

### 3.1 `internal/runnerengine`

```go
type Options struct {
    DataDir, HubURL, PairToken, DeviceName string
    CodexHome, ClaudeHome, CodexBin, ClaudeBin string
    RefreshInterval, CheckpointInterval, DeltaInterval time.Duration
    DeltaBytesPerHour int64
    LiveBootstrap bool

    Transport  Transport          // ProtocolAction / Snapshot / History / Executions
    Source     WorkspaceSource    // sessionfs
    Adapters   map[string]sessions.TranscriptAdapter
    Terminal   *terminal.Manager
    Checkpoints Checkpoints       // app 注入 *checkpointengine.Engine
    Executor   *runner.Executor   // app 构造，含临时 legacy PrepareTransfer adapter
    Legacy     LegacyExecution    // 可选；兼容窗口结束后置 nil
    Ready      func()
}

func New(Options) (*Engine, error)
func (e *Engine) Run(ctx context.Context) error   // pairing → control → scan → protocol → live
func (e *Engine) Close() error

type Checkpoints interface {
    Capture(ctx context.Context, req CaptureRequest) (lineage.Checkpoint, error)
    Publish(ctx context.Context, req PublishRequest) error
}

type LegacyExecution interface {
    Orchestrate(ctx context.Context, token string, p *runner.ProtocolRunner) error
}
```

- `Run` 独占 tick；app 不再知道 Step 顺序。
- `Checkpoints` 的请求类型由 `runnerengine` 自己声明，不能引用 `checkpointengine` 的类型；app 提供一个薄 adapter，把 `runnerengine.CaptureRequest` 映射到 `checkpointengine.CaptureRequest`。这是“两个 engine 不互相 import”的代价，也是组合根该做的事。
- `LegacyExecution` 是唯一为旧 Hub handoff 保留的 seam；它只出现在 `Options` 里，legacy 类型不会进入 engine 内部。`Executor` 与 `Legacy` 通常指向同一个 `*runner.Executor`：前者用于 `Start` / `MaintainManaged`（当前受管运行的正常路径），后者只用于 `Orchestrate`（兼容窗口后置 nil 并删除）。

### 3.2 `internal/checkpointengine`

```go
func New(Options) *Engine

func (e *Engine) Capture(ctx context.Context, req CaptureRequest) (lineage.Checkpoint, error)
func (e *Engine) Publish(ctx context.Context, req PublishRequest) error
func (e *Engine) Restore(ctx context.Context, req RestoreRequest) (RestoreResult, error)
func (e *Engine) Retire(ctx context.Context, req RetireRequest) error
func (e *Engine) Reclaim(ctx context.Context, req ReclaimRequest) (ReclaimReport, error)
```

`Options` 只接收它需要的能力：

```go
type Options struct {
    DataDir    string
    State      *agentstate.Engine
    Workspaces WorkspaceSnapshot // gitcheckpoint 的 Capture / PushRemote / Pin / Verify
    Bundles    CodeBundle        // codecheckpoint 的 Capture / Verify
    Transport  PublishTransport  // hubclient 的对象上传
    Adapters   map[string]sessions.TranscriptAdapter
}
```

- `Capture` / `Publish` 分开：前者本地写文件，后者网络 IO，重试语义不同。
- 快照策略在 engine 内部：有 Git workspace 时用 `Workspaces`，仅 native-only 时用 `Bundles`。对外没有“二选一”参数。
- attempt ledger、失败记录、`checkpoint_redact` 都是 implementation detail。
- `CaptureRequest` 携带由 `runnerengine` 提供的 `Gate func(ctx) (release func(), error)`（受管运行的空闲/回合边界）；engine 不反向依赖 runnerengine。

## 4. 依赖规则（写入 `internal/architecture/tests_test.go`）

- `internal/runnerengine`、`internal/checkpointengine` 可以 import core、`agents`、`storage/*`、`transport/*`、`platform/*`。
- 两个 engine **不得 import `internal/app`**。
- 两个 engine **不得互相 import**；`runnerengine.Checkpoints` 由 app 注入。
- `storage/*`、`transport/*`、`agents/*` 与 core **不得 import engine**。
- `internal/app` 可以 import engine。
- 新包名不得落入 legacy 名单（`service`、`repository`、`handler`、`mode`、`model`、`adapters`）。

## 5. 文件归属

| 现文件 | 行数 | 去向 |
| --- | ---: | --- |
| `mode.go` | 681 | app（`runRunner` 收薄，其余模式入口保留） |
| `resources.go` | 58 | app |
| `local_preflight.go` | 46 | app |
| `transfer.go` | 146 | app（legacy adapter，兼容窗口后删除） |
| `execution.go` | 295 | 拆分：`runnerProcess` → runnerengine；`runnerExecutor` / Executor callbacks → app（legacy adapter） |
| `checkpoint_backup.go` | 156 | app（Hub/CLI） |
| `checkpoint_maintenance.go` | 134 | app（Hub/CLI） |
| `protocol_checkpoint.go` | 189 | app（Hub 侧 stop-evidence 校验） |
| `occupancy.go` | 16 | `internal/agents/codex`（导出 occupancy API） |
| `canonical_scan.go` | 187 | runnerengine |
| `runner_live.go` | 1450 | runnerengine |
| `runner_live_report.go` | 105 | runnerengine |
| `runner_live_status.go` | 151 | runnerengine |
| `runner_protocol.go` | 501 | runnerengine（capture/publish 闭包迁往 checkpointengine） |
| `hub_runner.go` | 605 | runnerengine |
| `runner_control.go` | 225 | runnerengine |
| `runner_discovery.go` | 149 | runnerengine |
| `project_workspaces.go` | 131 | runnerengine |
| `checkpoint_download.go` | 54 | runnerengine（native restore 缓存） |
| `checkpoint_jobs.go` | 76 | runnerengine（采集调度） |
| `checkpoint_boundary.go` | 35 | checkpointengine（回合边界） |
| `checkpoint_redact.go` | 129 | checkpointengine（发布前脱敏） |
| `code_checkpoint.go` | 120 | checkpointengine |
| `code_restore.go` | 311 | checkpointengine |
| `code_restore_command_windows.go` / `_other.go` | 12 / 7 | checkpointengine |
| `code_retire.go` | 171 | checkpointengine |
| `code_reclaim.go` | 220 | checkpointengine |
| `code_attempt_ledger.go` | 169 | checkpointengine |
| `code_attempt_failure.go` | 46 | checkpointengine |

Agent 格式泄漏随 slice 1 移回 adapter：

- `historyBaseOf` → `agents/codex` 的导出函数。
- `nativeSessionOccupied` → `agents/codex`（新增导出 API，app 删除 `occupancy.go`）。
- `prepareNativeHome` 的凭据文件名 → Agent adapter 的 home 布局方法（claude / codex 各自实现）。

## 6. 迁移切片

每刀独立可合并，行为不变；验收命令统一为 `go test -p 1 ./... -count=1`、`go vet ./...`，不改 HTTP / wire / 协议行为。

### Slice 0 — 锁规则

- 新增 [ADR-0004](../adr/0004-orchestration-engines.md)。
- `architecture/tests_test.go` 增加第 4 节的 import 规则。
- `AGENTS.md` 与 `docs/directory-structure.md` 增加 orchestration 层说明（可在 slice 4 一并完成）。
- 不搬代码。

### Slice 1 — 删死路径 + Agent 知识归位

- 删除 `runner/client.go` 的 `Protocol == nil` 分支、`sendHistory`、`runner/sync.go` 中仅被该分支使用的 legacy 发送实现及对应测试。
- `historyBaseOf`、`nativeSessionOccupied`、`prepareNativeHome` 的文件名清单移回 `agents/codex` / adapter。
- 结果：app 少约 700 行，且后续 engine 不需要知道 Codex 格式。

### Slice 2 — 抽 `checkpointengine`

- 新建 `internal/checkpointengine`，接收第 5 节归属为它的文件。
- 定义 `WorkspaceSnapshot`、`CodeBundle`、`PublishTransport` 三个窄端口；策略（workspace 优先，bundle fallback）移入 engine。
- `runner_protocol.go` 的 Capture / Publish 改为调用 engine；`checkpoint_jobs` 的串行化仍由 runnerengine 负责。
- 测试随代码移动；app 的 `checkpoint_integration_test.go` 等端到端测试保留。

### Slice 3 — 抽 `runnerengine`

- 新建 `internal/runnerengine`，接收第 5 节归属为它的文件，定义 `Options` / `New` / `Run` / `Close`。
- 定义 `Checkpoints`、`LegacyExecution`、`Transport`、`WorkspaceSource` 端口；app 注入具体实现。
- `runRunner` 只剩构造 `Options` 与调用 `Run` / `Close`。
- 46 个 app 测试文件中的单元/组件测试随代码移动；只保留启动、装配和跨模式端到端测试。

### Slice 4 — 收尾

- `app` 非测试代码 < 2k 行。
- 更新 `docs/directory-structure.md`、`AGENTS.md`、`docs/architecture.md` 的失效链接。
- `Config` 按模式拆分、legacy HTTP execution API 删除、bundle fallback 是否删除，留作后续独立决策。

## 7. 测试策略

- 单元测试跟 module 走：`checkpointengine` 的 snapshot 策略、ledger、restore 失败分支；`runnerengine` 的 tick、capture 调度、live 预算、shutdown。
- app 只保留启动/装配级集成测试与跨模式端到端测试。
- 新包必须有 `tests_test.go`（`make tests-entry` 规则）。
- Windows-only 测试（`hub_windows_test.go`、`execution_windows_test.go`、`transfer_windows_test.go`）在 slice 3 后仍从 app 跑，或随对应代码移动；不得因为拆包而降低覆盖。

## 8. 风险与缓解

| 风险 | 缓解 |
| --- | --- |
| live capture / native restore 行为漂移 | 每刀 move-only；先跑现有测试，再改结构 |
| 新包与 storage/transport 形成循环 | architecture test 在 slice 0 先加规则 |
| 测试钩子散落 | 随代码移入 engine 的 `Options`；不在 app 增加新钩子 |
| legacy 兼容被提前破坏 | `LegacyExecution` 端口由 app 注入；slice 1 只删确认不可达的分支 |
| `Config` 继续膨胀 | slice 4 前不新增 `Config` 字段；新模式参数进 engine `Options` |

## 9. 不在本轮范围

这些是 Phase B–E 的内容，见 [目标模块架构](../module-architecture.md)：

- `internal/sessions/lineage` 的决策核心纯化与包级重组。
- `sessions` → `catalog` + `execution` 读模型；删除 legacy `ExecutionView` 状态机。
- `access` 授权收口；`workspace` 与 `live` 的独立模块。
- Hub 端 maintenance / backup 的独立 `hubops`。
- `Config` 按模式拆分。
- legacy HTTP execution API 的删除时间。
- `codecheckpoint` bundle 是否最终删除。
