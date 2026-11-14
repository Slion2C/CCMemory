# ADR-0004：Runner 与 Checkpoint 编排引擎

状态：接受，Phase A 已实施。日期：2026-11-06。

## 背景

`internal/app` 是唯一的组装根，但已经长成 Runner 侧的服务层。当前非测试代码约 6.6k 行，其中约 55% 是 Runner 编排（配对、发现、协议装配、live 上传、恢复、工作区合并、runner-stop），约 27% 是设备端 Checkpoint 生命周期（代码采集、恢复尝试账本、退役、回收）。

结构原因不是文件摆放，而是依赖规则：core 包不得引用 `storage/*`、`transport/*` 或 `agents/*`，于是任何同时需要「领域规则 + 存储/传输」的行为只剩 `app` 一个合法去处。规则保护了 core 的纯度，却把所有跨层变化吸进了组装根。结果：

- `runRunner` 需要具体类型断言来装配，测试钩子（`resumeProbe`、`stateEngine`、`SessionAcquisition`、`BeforePersist`）长在 34 字段的 `Config` 上。
- `ProtocolRunner` 的领域逻辑以闭包形式写在 app；后台采集通过手工复制 18 个字段 clone，新增字段会静默漂移。
- app 里同时存在 legacy execution 与 lineage、`codecheckpoint` bundle 与 `gitcheckpoint` hidden-ref 两套快照，以及生产不可达的 legacy canonical 发送路径。
- 协议规则最厚的 `internal/sessions/lineage` 包内覆盖率只有 2.8%，却几乎没有自己的测试 seam。

## 决定

引入一个显式的 **orchestration 层**，由两个新 module 组成：

| module | 职责 | interface |
| --- | --- | --- |
| `internal/runnerengine` | 设备端一条 Runner 生命周期：配对/控制、发现、`ProtocolRunner` 装配、live worker、native restore、工作区合并、`runner-stop` 服务 | `New(Options) (*Engine, error)`、`Run(ctx) error`、`Close() error` |
| `internal/checkpointengine` | 设备端 Checkpoint 生命周期：采集、发布、恢复、退役、回收 | `Capture`、`Publish`、`Restore`、`Retire`、`Reclaim`，全部无状态操作 |

`internal/app` 退回组合根：解析 `Config`、打开资源、构造两个 engine、调用 `Run`。Hub 端的 backup / maintenance / stop-evidence 校验仍留在 app（体量小且与 CLI 命令绑定）；local 模式胶水也留在 app。

### 依赖规则

- 两个 engine 可以引用 core、`agents`、`storage/*`、`transport/*`、`platform/*`；**不得引用 `internal/app`**。
- 两个 engine 之间**不得互相 import**。`runnerengine` 需要的 Checkpoint 能力由它在 `Options` 里声明为 consumer-side port，由 app 注入具体的 `*checkpointengine.Engine`。
- `storage/*`、`transport/*`、`agents/*` 与 core **不得 import engine**，避免依赖反转。
- `internal/app` 可以 import engine。
- engine 的构造参数就是 seam：只接受它需要的 2–5 个方法，不复制整个 `gitcheckpoint` / `hubclient` API。

### 兼容边界

- lineage 是唯一权威的 execution 模型。legacy `sessions.ExecutionView` 只保留在 HTTP 适配层做读投影；`runnerengine` 不 import 它。旧 Runner 兼容窗口结束后再删除 legacy 路径。
- 代码快照沿用现有策略并显式化：Git workspace 隐藏引用优先；`codecheckpoint` bundle 仅在 native-only 时作为 fallback。`checkpointengine` 内部封装这个选择，对外只有一个 `Capture`。
- 生产不可达的 legacy Runner 分支（`Protocol == nil`）在迁移 slice 1 删除。

## 理由

- **locality**：每类编排只有一个 module，新增行为不再默认落进 app。
- **leverage**：app 只学两个小 interface；测试可以 fake 一个 port，而不是摆 23 个闭包。
- **testability**：两个 engine 可以脱离启动流程测试；app 的测试退回装配与端到端。
- 规则没有放宽 core 的纯度：新的跨层行为有了合法去处，而不是继续挤进组装根。

## 影响

- `internal/architecture/tests_test.go` 增加 orchestration 层的 import 规则与 engine 互斥规则。
- `docs/directory-structure.md`、`AGENTS.md` 增加新层说明。
- 迁移分五刀，每刀行为不变、可独立合并；迁移记录见 [app 拆分设计](../archive/app-orchestration.md)。

## 被否决的方案

- **继续把编排留在 app，只按文件整理**：变化仍集中在组装根，下一轮又会重新长出同样的结构。
- **建共享 `internal/ports` 包**：没有真实变化点的端口只会增加一层间接；consumer-side port 已足够。
- **让 `runnerengine` 直接 import `checkpointengine`**：两者会形成模块级耦合，Checkpoint 的测试与复用都被 Runner 生命周期绑住。
- **立即删除 legacy execution**：旧 Runner 是否仍在场是产品事实，不该由这次拆分替它决定；先用端口隔离，再按兼容窗口删除。
- **把 Hub maintenance 一并放进 `checkpointengine`**：它依赖 SQLite/CAS，与设备端 Git/hubclient 上下文不同，合包会把两个 seam 混在一起。

## 后续决策（不在本 ADR 范围）

- legacy HTTP execution API 的删除时间。
- 是否最终删除 `codecheckpoint` fallback。
- `Config` 按模式拆分。
- `lineage` 决策核心的纯化（独立重构，见 app 拆分设计中的候选 1）。
