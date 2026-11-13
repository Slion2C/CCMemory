# ADR-0005：能力模块与读写分离

状态：接受，分阶段实施。日期：2026-11-06。

实施进度：Phase A 已完成，`runnerengine` 与 `checkpointengine` 已落地并由 `app` 组合；`lineage` 的决策面已纯化，`kernel/history`、`workspace` 与 `catalog` 已抽出首批职责。Phase B–E 的 `access`、`execution` 与 `protocol/live` 尚未开始。

## 背景

当前后端按层组织，但层内的包已经承担了多个变化原因：

- `lineage` 同时是协议权威、项目/工作区目录、分支/保留/恢复门槛和 runtime replacement；`Request` 38 字段、`Transaction` 35 方法，包内覆盖率 2.8%。
- `storage/sqlite` 的一个 `*Store` 承担会话、认证、设备、blob、execution、lineage 六类读写，并包含 `ChangeExecution`、`normalizeExecution` 这类领域迁移。
- `transport/httpapi` 在路由之外还做设备能力策略、stop-evidence 校验和对象作用域授权。
- `sessions` 同时是本地目录、legacy execution/handoff、transfer 和授权。
- `app` 是组合根，但承担了 Runner 编排与设备端 Checkpoint 生命周期。

最严重的重复是 execution 双模型：`sessions.ExecutionView` 有自己的状态机与 journal，lineage 是另一套权威，`runner` 在同一 tick 推进两者。仅按层拆分（P1）能缓解 `app`，但不会消除这类重复。

## 决定

### 1. 按能力分模块，而不是按层分

目标模块：`kernel`、`auth`、`devices`、`catalog`、`access`、`content`、`lineage`、`workspace`、`execution`、`checkpointengine`、`live`、`terminal`、`runnerengine`、`app`。

每个模块只拥有一个变化原因；模块之间通过 consumer-side port 调用；`app` 是唯一组合根。完整职责表与依赖规则见 [目标模块架构](../module-architecture.md)。

### 2. 每类事实只有一个写入者

- `lineage` 是协议事实（Run / Copy / Lease / Checkpoint / history chain）的唯一写入者，并持有协议事务。
- `workspace` 拥有项目目录与绑定规则，经 lineage 的事务调用；不另建权威。
- `catalog` 拥有本地发现与历史读；`content` 拥有 CAS；`live` 拥有投影位置。
- `execution` 不拥有写侧状态机，只读 lineage 的持久事实并构建视图。

### 3. legacy execution 改为读模型（CQRS-lite）

`ExecutionView`、Hub session 视图、live status 是 projection，可以从持久事实重建。legacy HTTP execution API 在兼容窗口内读取投影；窗口结束后删除投影与路由。`execution_operation_journal` 只记录进度，不参与 authority 判断。

### 4. 授权收口到 `access`

`content` 与 `httpapi` 不再各自实现仓库/项目/会话/对象的边界规则；它们调用 `access` 的决策函数。`access` 可以依赖 `catalog` 与 `auth`，但不能依赖 transport 或 storage。

### 5. live 线格式共享

新增 `internal/protocol/live`，承载 Hub 与 Runner 共用的 manifest、record、常量与 hash 规则。`lineage` 与 `live` 都引用它，消除手工镜像。

### 6. 迁移用 Phase A 的 engine 拆分作为第一步

先按 [app 拆分设计](../archive/app-orchestration.md) 抽出 `runnerengine` / `checkpointengine`、删除生产不可达路径、把 Agent 格式知识移回 adapter；再按 Phase B–E 拆分 domain 模块。每一步行为不变、可独立合并。

## 理由

- **locality**：协议规则、授权、工作区、live 规划各有唯一归属。
- **testability**：模块可以脱离 HTTP 与真实 SQLite 测试；lineage 的决策不再只能通过集成测试验证。
- **AI 可导航**：一个需求对应一个模块，边界由 architecture test 强制。
- **不引入分布式复杂度**：仍是单二进制、单 SQLite 事务；读写分离只用于视图，不把系统事件化。

## 影响

- `internal/architecture/tests_test.go` 增加模块依赖规则。
- `AGENTS.md`、`directory-structure.md` 增加目标结构说明；当前目录文档继续描述现状。
- `sessions`、`lineage`、`content`、`httpapi` 会经历包级重组；Phase C/D 是本 ADR 的主要成本。
- legacy HTTP execution API 的兼容窗口成为显式的产品决策，而不是隐含在代码里。

## 被否决的方案

- **只做分层 + orchestration（P1 作为目标）**：能解决 app 膨胀，但保留 lineage god service、execution 双模型和授权三处。
- **严格六边形（每个模块自带 ports & adapters）**：单 SQLite 写事务与包数量使成本过高；当前没有多存储或多传输的近期需求。
- **全系统事件驱动**：读写分离只用于视图；把协议写入也事件化会引入不必要的最终一致性。
- **按进程模式切分（local / hub / runner）**：三种模式共享大量领域逻辑，按模式切分会复制规则并制造三套装配。

## 开放问题

见 [目标模块架构 §8](../module-architecture.md#8-开放问题)。其中最关键的是 `workspace` 与 `lineage` 的事务边界，以及 legacy 兼容窗口的长度。
