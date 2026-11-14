# 目标模块架构：能力模块与读写分离

状态：目标设计，部分已实施。决策见 [ADR-0005](adr/0005-capability-modules.md)；当前目录见 [directory-structure.md](directory-structure.md)；Phase A 的拆分记录已[归档](archive/app-orchestration.md)。

实施进度：Phase A（组合根 + `runnerengine` + `checkpointengine`）已完成；`lineage` 的所有协议动作已迁入纯决策模块（见 [lineage-decision.md](design/lineage-decision.md)），历史链原语已进入 `kernel/history`，项目与工作区类型及纯规则已进入 `workspace`，目录/历史/属性用例已进入 `catalog`（类型仍由 `sessions` 提供）。Phase B–E 的 legacy 兼容窗口仍未结束；`access` 已成为独立授权模块，`execution` 已承载 legacy execution/handoff 状态机（仍待改为 lineage 读投影），`protocol/live` 已共享常量与 fence/cursor/dependency 类型。`internal/live` 已承接原 `runner/livesync` 的纯规划，live 的协议写入也统一走 `ProtocolRunner.Send`；runnerengine 中的 live 编排仍待迁移。

## 1. 判定标准

一个模块职责清晰，意味着：

- **一个变化原因**：同一类需求只改一个模块。
- **interface 是测试面**：调用方和测试跨同一个 seam；测试不需要启动 HTTP 或真实 SQLite。
- **依赖指向稳定的一侧**：domain 不引用 adapter；adapter 不引用组合根。
- **数据权威唯一**：每类事实只有一个写入者，读模型可重建。
- **组合根只组合**：`app` 不实现规则；跨层工作流有显式的 orchestration 模块。

## 2. 目标模块

```mermaid
flowchart TB
  cmd["cmd/agentrepo"] --> app["app · 组合根"]
  app --> re["runnerengine"]
  app --> ce["checkpointengine"]
  app --> ho["handoffengine"]
  app --> hh["handoffhub · Hub 用例"]
  app --> hp["httpapi / cmd"]
  ho --> lineage
  ho --> hd["handoff"]
  hh --> hd
  hd --> kernel
  re --> catalog["catalog"]
  re --> lineage["lineage"]
  re --> execution["execution"]
  re --> live["live"]
  re --> workspace["workspace"]
  re --> terminal["terminal"]
  ce --> lineage
  ce --> workspace
  lineage --> kernel["kernel"]
  lineage --> wl["protocol/live"]
  lineage --> workspace
  execution --> lineage
  live --> lineage
  live --> wl
  workspace --> kernel
  catalog --> kernel
  access["access"] --> catalog
  access --> auth["auth"]
  content["content"] --> access
  hp --> access
  hp --> content
  hp --> lineage
  hp --> execution
  storage["storage/* · transport/* · agents/*<br/>implement module ports; composed by app"]
  classDef comp fill:#1e3a8a,color:#ffffff,stroke:#93c5fd,stroke-width:2px
  classDef mod fill:#d1fae5,color:#064e3b,stroke:#059669
  classDef wire fill:#fef3c7,color:#78350f,stroke:#d97706
  class app comp
  class re,ce,ho,hh,hd,catalog,lineage,execution,live,workspace,access,content mod
  class wl wire
```

### 模块职责

| module | 唯一职责 | 对外 interface | 现状来源 |
| --- | --- | --- | --- |
| `kernel` | 共享值类型与不变量：ID、哈希、错误、clock、`HistoryHead` | 类型与纯函数 | `sessions` 中的基础类型、`lineage` 的 Head |
| `auth` | 管理员口令、浏览器会话、访问令牌 | `Auth` | 现有 `auth` |
| `devices` | 配对码、设备令牌、设备存在状态 | `Devices` | 现有 `devices` |
| `catalog` | 本地会话发现、历史读、属性 | `List` / `Refresh` / `History` / `Annotate` | `sessions` 去掉 legacy execution |
| `access` | 仓库、项目、会话、对象的授权决策 | `Decide` / `Filter` / `CanBlob` | `sessions/access.go` + `content/blobs.go` 的规则 + `httpapi` 过滤器 |
| `content` | CAS 对象、分片上传、引用 | `Content` | 现有 `content`（移除内嵌授权规则） |
| `lineage` | 协议权威：Run / Copy / Lease / Checkpoint / history chain；协议事务所有者 | `Apply(Request) Result`、`Snapshot` | 现有 `lineage`（移除项目目录） |
| `workspace` | 项目目录、默认工作区、会话绑定、Git 探测与合并 | `Catalog` / `Bind` / `Integrate` | `lineage/projects.go`、`gitmeta`、`app/project_workspaces.go` |
| `execution` | Run 生命周期读模型、Handoff 读模型、stop evidence 展示 | `View` / `HandoffView`（写入仍经 lineage） | legacy `sessions/execution.go`、`transfer.go` 转投影 |
| `checkpointengine` | 设备端原生 + 代码检查点生命周期 | `Capture` / `Publish` / `Restore` / `Retire` / `Reclaim` | `app/code_*`、`agentstate`、`codecheckpoint`、`gitcheckpoint` 的编排 |
| `live` | 投影 / 增量规划、诊断 | `Plan` / `Diagnostics` | `internal/live`（原 `runner/livesync`）、`lineage/live.go` 的规划部分 |
| `terminal` | 启动登记、会话锁、PTY | `Manager` | 现有 `terminal` |
| `runnerengine` | 设备侧一条 Runner 生命周期 | `New` / `Run` / `Close` | `app/runner_*` |
| `handoff` | 跨 Agent 交接的纯状态机、记录类型、摘要结构校验与失败码 | `Decide*` / `ValidateSummary` | 已实现（ADR-0006） |
| `handoffhub` | Hub 侧交接用例：管理员动作、设备阶段上报、摘要 CAS 复核与目标谱系/绑定端口 | `New` / `NewDevice` | 已实现（ADR-0006） |
| `handoffengine` | 源端预检/停止/摘要与目标端创建/绑定的设备侧编排 | `New` / `Run` | 已实现（ADR-0006） |
| `handoffadapter` | 跨 Agent 交接的设备侧共享管线与 per-Agent native seam：摘要、目标创建、cut/receipt 存储、Agent registry | `Source` / `Target` / `Registry` | `app/handoff_*` |
| `agentcatalog` | Agent 身份、显示名、默认 home/env、可执行文件、transcript/state adapter、probe 与 handoff 工厂的唯一目录 | `Agent` / `Catalog` / `Config` | `agents/*` + `handoffadapter` |
| `app` | 组合根 | `Run(Config)` | `app/mode.go`、`resources.go` |
| `protocol/live` | Hub 与 Runner 共用的 live 线格式 | 纯类型与常量 | 消灭 `lineage/live.go` 与 `livesync` 的手工镜像 |

`agentstate`、`codecheckpoint`、`gitcheckpoint` 保持独立 deep module，作为 `checkpointengine` 的 adapter；不把它们拆进 domain。

## 3. 依赖规则

写入 `internal/architecture/tests_test.go`：

1. `kernel` 不引用任何 `internal/` 包（除标准库）。
2. domain 模块（`auth`、`devices`、`catalog`、`access`、`content`、`lineage`、`workspace`、`execution`、`live`、`terminal`、`handoff`、`handoffhub`）不得引用 `app`、`runnerengine`、`checkpointengine`、`handoffengine`、`storage/*`、`transport/*`、`agents/*`。`handoffhub` 只组合 `handoff` 与 app 注入的端口（记录、源会话解析、摘要 CAS、目标谱系创建/绑定），不打开存储或 HTTP。
3. `storage/*`、`transport/*`、`agents/*` 只能引用它们实现的 port 与 `kernel`/`protocol/*`，不得引用 `app` 或 engine。
4. `runnerengine`、`checkpointengine`、`handoffengine` 可以引用 domain 模块，但不得互相 import；`runnerengine` 需要的 Checkpoint 能力、`handoffengine` 需要的停止与上报能力由 app 注入 consumer-side port。`handoffadapter` 只能被 `app` import；它可以引用 `handoffengine`、`agents/*`、domain 与 `platform`，但不得引用 `storage/*`、`transport/*`、`handoffhub` 或兄弟 engine。`agentcatalog` 只能被 `app` 与 `cmd/agentrepo` import；它可以引用 `agents/*`、`agentstate`、`sessions`、`handoffadapter` 与 `platform`，但不得引用 `storage/*`、`transport/*`、`handoffhub` 或 engine。
5. `app` 可以引用所有层，是唯一构造具体 adapter 的地方。
6. 不允许循环依赖；`protocol/live` 不得引用 domain 模块。
7. 新包名不得落入 legacy 名单（`service`、`repository`、`handler`、`mode`、`model`、`adapters`）。

### 需要明确的边界

- `workspace` 与 `lineage` 的依赖方向：目录类型归 `workspace`；`lineage` 的协议事务需要读写绑定，建议 `lineage → workspace`（lineage 调用 workspace 的规则），而不是反向。若绑定必须与协议状态同事务，由 lineage 持有事务、workspace 提供纯函数。
- `execution` 不拥有写侧状态机；它只读 lineage 的持久事实并构建视图。legacy `sessions.ExecutionView` 的 `apply/transfer/Fence` 在 Phase C 删除。

## 4. 数据权威与读写分离（P4）

| 事实 | 唯一写入者 | 读模型 |
| --- | --- | --- |
| Lineage / Run / Copy / Lease / Checkpoint / history chain | `lineage` 事务 | `execution`、Hub session 列表 |
| 项目目录、默认工作区、会话绑定 | `workspace`（经 lineage 事务调用） | Hub projects、session workspace |
| 本地会话发现、历史、属性 | `catalog` | `/api/sessions`、历史页 |
| CAS 对象与引用 | `content` | 下载、verify |
| live 投影 / 增量位置 | `live`（经 lineage 接受后提交） | live status、搜索 |
| 代码与原生检查点 | `checkpointengine` | 检查点列表、恢复条件 |

读模型规则：

- `execution.ExecutionView`、Hub session 视图、live status 都可以从持久事实重建；不是第二个权威。
- legacy HTTP execution API 在兼容窗口内读取 `execution` 投影；窗口结束后删除投影与 legacy 路由。
- `execution_operation_journal` 只记录操作进度，不再参与 authority 判断。

## 5. 与 Phase A 的关系

[app 拆分记录](archive/app-orchestration.md) 的五刀是 **Phase A**（已完成）：

1. 先抽 `runnerengine` / `checkpointengine`，app 退回组合根。
2. 同时删除生产不可达的 legacy canonical 发送路径与 Agent 格式泄漏。

Phase A 完成后，目标模块中的 `catalog`、`execution`、`workspace`、`live`、`access` 还未拆分；它们由后续 Phase B–E 完成。Phase A 不改变协议、HTTP 或 wire 行为。

## 6. 迁移阶段

| Phase | 内容 | 验收 |
| --- | --- | --- |
| A | app 拆分：两个 engine、删死路径、Agent 知识归位、app < 2k | `go test -p 1 ./...`、`go vet`、无 HTTP/wire 变化 |
| B | 抽出 `access`；抽出 `protocol/live` 消灭 live 类型镜像 | 授权规则只有一个实现；Mirror grep 为空 |
| C | `sessions` 拆成 `catalog` + `execution` 读模型；删除 legacy `ExecutionView` 状态机 | legacy 路由仍可读；无第二套状态机 |
| D | 抽出 `workspace`；把 live 纯规划并入 `live` | lineage 不再持有项目目录规则；live 规划有独立测试 |
| E | 收紧 architecture test；更新 `AGENTS.md` / `directory-structure.md` | 规则全部通过；文档与包边界一致 |

每个 Phase 独立可合并；C/D 的顺序可交换，但 `workspace` 的事务边界必须先确定。

## 7. 这套结构解决的冗余

| 冗余 | 在目标结构中的归属 |
| --- | --- |
| execution 双模型 | `lineage` 写、`execution` 读；legacy 状态机删除 |
| canonical 双发送 | Phase A slice 1 删除死路径 |
| 代码快照双引擎 | `checkpointengine` 内部策略 + 两个 adapter |
| native restore 双编排 | `checkpointengine.Restore` + `runnerengine` 的单一 prepare 流程 |
| wire 镜像 | `protocol/live` 共享类型；`protocol/hub` 与 `devices` 收敛 |
| 授权三处 | `access` 单一决策模块；`content` 与 `httpapi` 只调用 |
| workspace 双表示 | `workspace` 一个权威表示，legacy 字段由它派生 |
| content.Files 直通层 | Phase B 评估删除；没有第二个 adapter 就不保留 seam |

## 8. 开放问题

- `workspace` 与 `lineage` 的事务边界：同一 SQLite 事务内由谁持有？
- `catalog` 是重命名 `sessions`，还是保留 `sessions` 名字、只移除 legacy 子域？
- `kernel` 的抽取范围：只放值类型和纯函数，避免变成新的杂物间。
- legacy HTTP execution API 的兼容窗口有多长；谁在使用旧 Runner。
- 读模型是实时投影还是持久化缓存；如果持久化，失效与重建规则是什么。
- `protocol/hub` 是否合并进 `devices` 的 wire 类型，还是保留独立协议包。
