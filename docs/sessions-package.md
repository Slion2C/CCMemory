# internal/sessions 包类图

本文描述 `internal/sessions` 的类型关系与职责边界，供修改执行权、交接、目录或授权代码前快速定位。执行权、观察者、写租约与冲突分叉的总体协议见 [execution-protocol.md](execution-protocol.md)，细节规则见 [ADR-0003](adr/0003-session-execution-protocol-details.md)。

- 依赖方向由 `internal/architecture/tests_test.go` 强制：本包不得引用 `app`、`storage`、`transport`、`agents`，也不得直接使用 `database/sql`、`net/http`、WebSocket 或 SQLite。
- 图中的关系符号：`*--` 组合，`o--` 聚合，`-->` 关联，`..>` 依赖或返回。
- 类图之外的纯函数模块见文末。

## 1. 服务层与端口

[service.go](../internal/sessions/service.go) 中的 `Service` 只持有机注入的接口和函数，不打开存储、不选择进程模式。

```mermaid
classDiagram
    direction LR

    class Service {
        -Store store
        -Source source
        -HistoryReader content
        -string deviceID
        -LegacyAnnotations legacy
        -RepositorySupport repositories
        -EventBroker events
        -Mutex mu
        +New(...) Service
        +List()
        +Refresh()
        +Get(key)
        +Roots()
        +History(key, before)
        +SessionsFor(repos)
        +Authorize(repos, key)
        +Annotation(key)
        +SetAnnotation(key, a)
        +Apply(item)
        +Problem()
        +SetBeforePersist(fn)
        +SubscribeEvents()
        +PublishEvent(event)
        +EventsAfter(repos, after)
        +LatestEventSeq()
        +AuthorizeEvent(repos, event)
        +DeviceSnapshotProvided(device)
        +DeviceSnapshotStates()
    }

    class Store {
        <<interface>>
        +Workspaces(ctx)
        +DeviceSnapshotProvided(ctx, device)
        +DeviceSnapshotStates(ctx)
        +Annotations(ctx)
        +Annotation(ctx, key)
        +SetAnnotation(ctx, key, a)
        +ReplaceDirectory(ctx, device, items, roots, workspaces)
        +ImportAnnotations(ctx, path, checksum, data)
    }

    class Source {
        <<interface>>
        +List(ctx)
        +Get(ctx, key)
        +Roots(ctx)
        +Refresh(ctx)
    }

    class HistoryReader {
        <<interface>>
        +History(ctx, session, before)
    }

    class LegacyAnnotations {
        <<interface>>
        +Path()
        +Read()
    }

    class RepositorySupport {
        +Enrich(ctx, device, sessions)
        +Online(device)
        +Refreshed()
    }

    class Snapshot {
        +Session[] Sessions
        +Root[] Roots
        +string[] Warnings
        +WarningDetail[] Details
        +bool Scanned
    }

    class EventBroker {
        -map subs
        -bool closed
        +Subscribe()
        +Publish(event)
        +Close()
    }

    Service "1" --> "1" Store : 持久化端口
    Service "1" --> "1" Source : 目录来源
    Service "1" --> "1" HistoryReader : 历史读取
    Service "1" --> "1" LegacyAnnotations : 旧属性导入
    Service "1" --> "1" RepositorySupport : Git/在线状态函数
    Service "1" *-- "1" EventBroker : 事件扇出
    Source ..> Snapshot : Refresh 返回
    Snapshot o-- Session
    Snapshot o-- Root
    Snapshot o-- WarningDetail
    EventBroker o-- HubEvent : 分发
```

要点：

- `RepositorySupport` 是函数注入（`Enrich`、`Online`、`Refreshed`），本包决定何时刷新，但不执行 Git 子进程。
- `Snapshot.Scanned == false` 表示该来源无可扫描内容（Hub 模式），`Service.Refresh` 会保留已存目录。

## 2. 目录、历史与仓库模型

[session.go](../internal/sessions/session.go)、[repository.go](../internal/sessions/repository.go)、[history.go](../internal/sessions/history.go) 中的共享数据结构。

```mermaid
classDiagram
    class Session {
        +string DeviceID
        +string DeviceName
        +string RepoKey
        +string RepoName
        +bool LocalOnly
        +string Key
        +string ID
        +string Agent
        +string Title
        +string CWD
        +string Project
        +time Updated
        +int64 Size
        +bool Favorite
        +bool Hidden
        +string SyncKey
        +string File
        +string Home
    }

    class Annotation {
        +string Title
        +bool Favorite
        +bool Hidden
        +ApplyTo(session) Session
    }

    class Root {
        +string Agent
        +string Home
    }

    class RepoWorkspace {
        +string DeviceID
        +string DeviceName
        +bool Online
        +string CWD
        +string Project
        +string RepoKey
        +string RepoName
        +bool LocalOnly
        +string WorktreeRoot
        +string CommonDir
        +string RemoteURL
        +string HeadSHA
        +bool Clean
        +bool StatusKnown
        +bool IsGit
        +time UpdatedAt
    }

    class RepositorySummary {
        +string RepoKey
        +string Name
        +bool LocalOnly
        +int SessionCount
        +RepoWorkspace[] Workspaces
    }

    class Message {
        +string Role
        +string Text
        +string Time
    }

    class History {
        +Message[] Messages
        +int64 Before
        +bool HasMore
        +string[] Warnings
        +WarningDetail[] WarningDetails
        +SyncBoundary SyncState
        +SyncBoundary SyncBoundary
    }

    class SyncedMessage {
        +int64 LineOffset
        +int64 LineEndOffset
        +int MsgIndex
        +string Role
        +string Kind
        +string Text
        +string Timestamp
    }

    class HistoryCursor {
        +int64 Offset
        +string FileHeadHash
        +int64 SyncedRecords
    }

    class SyncBoundary {
        +string DeviceID
        +string DeviceName
        +bool DeviceOnline
        +int64 CommittedOffset
        +int64 SyncedRecords
        +string SyncedAt
    }

    class HubEvent {
        +int64 Seq
        +string EventType
        +string DeviceID
        +string SessionKey
        +string RepoKey
        +int64 CommittedOffset
        +int64 SyncedRecords
        +string CreatedAt
    }

    Session ..> Annotation : ApplyAnnotation 覆盖
    RepositorySummary o-- RepoWorkspace : 多工作区
    History o-- Message : 分页消息
    History --> SyncBoundary : 同步边界
    HubEvent ..> Session : SessionKey 定位
```

要点：

- `Session.Key` 是浏览器契约中的平台会话 key；`SyncKey` 是 Hub 历史表使用的未命名空间 key；`File`、`Home` 是内部句柄。后三者都标了 `json:"-"`，不进入浏览器契约。
- `SyncState` 只是 `SyncBoundary` 的类型别名。
- `Annotation.ApplyTo` 的规则：空标题不覆盖原生标题，收藏/隐藏总是取存储值。

## 3. 告警与原生转录适配

[warning.go](../internal/sessions/warning.go) 与 [transcript.go](../internal/sessions/transcript.go)。扫描（catalog）和历史读取共用同一套告警分类。

```mermaid
classDiagram
    class WarningKind {
        <<enumeration>>
        corrupt
        truncated
        unsupported
        oversized
        invalid_id
        unsupported_agent
    }

    class Warning {
        +WarningKind Kind
        +string Detail
        +string Subject
        +string Limit
        +String() string
    }

    class WarningDetail {
        +string Kind
        +string Message
    }

    class Aggregator {
        -map groups
        +Add(warning, at)
        +Summaries(location) Warning[]
    }

    class TranscriptInfo {
        +string ID
        +string CWD
        +string Title
        +bool Excluded
    }

    class TranscriptAdapter {
        <<interface>>
        +Name() string
        +RootDir(home) string
        +Match(rel) bool
        +Titles(home) map
        +Inspect(path, size) TranscriptInfo
        +Decode(line) Message[]
        +ResumeArgs(id) string[]
    }

    Warning --> WarningKind : 分类
    Warning ..> WarningDetail : API 序列化
    Aggregator o-- Warning : 按类聚合
    TranscriptAdapter ..> TranscriptInfo : Inspect
    TranscriptAdapter ..> Warning : 非致命问题
    TranscriptAdapter ..> Message : Decode
```

要点：

- `WarningKind` 的具体字符串属于 API 契约（`warningDetails`），不要随意重命名。
- `Aggregator` 把同类问题折叠成一条摘要，并记录首个位置与不同 subject。
- 适配器实现位于 `internal/agents/claude`、`internal/agents/codex`；本包只定义接口。

## 4. 执行权与交接状态机

[execution.go](../internal/sessions/execution.go)、[transfer.go](../internal/sessions/transfer.go)、[input.go](../internal/sessions/input.go)。`Executions` 只是门面，所有状态迁移集中在 `Execution.apply` 的 action switch。

```mermaid
classDiagram
    class Executions {
        -ExecutionStore store
        +Get(ctx, key)
        +List(ctx)
        +Apply(ctx, key, request)
        +Control(ctx, key, request, send)
        +Recover(ctx, deviceID, runtimeID)
    }

    class ExecutionStore {
        <<interface>>
        +ChangeExecution(ctx, key, change)
        +ReadExecution(ctx, key)
        +ListExecutions(ctx)
    }

    class Execution {
        +string Key
        +int64 OwnerVersion
        +string CurrentRun
        +string ActiveHandoff
        +int64 InputVersion
        +string InputHolder
        +Run[] Runs
        +Handoff[] Handoffs
        +Transfer Transfer
        +QueuedInput[] Inputs
        -Fence(claim, allowStopping)
        -apply(request)
        -clearInput()
    }

    class Run {
        +string ID
        +string DeviceID
        +string RuntimeID
        +string NativeKey
        +int64 OwnerVersion
        +string State
        +Claim(key) RunClaim
    }

    class RunClaim {
        +string SessionKey
        +string RunID
        +string DeviceID
        +string RuntimeID
        +int64 OwnerVersion
    }

    class Handoff {
        +string ID
        +string SourceRun
        +Run Target
        +string State
        +StopEvidence Evidence
    }

    class StopEvidence {
        +string Supervisor
        +uint32 ActiveProcesses
        +bool InputClosed
        +int64 HistoryOffset
        +string HistoryHead
        +string ManifestSHA256
    }

    class Transfer {
        +string ID
        +Run Source
        +Run Target
        +string TargetCWD
        +string Phase
        +string Error
        +int Attempt
        +string PreviewSHA
        +RepoWorkspace SourceWorkspace
    }

    class TransferReport {
        +int Attempt
        +string Phase
        +string Error
        +string ManifestSHA
        +RepoWorkspace Workspace
    }

    class QueuedInput {
        +string ID
        +string Text
        +string State
        +string RunID
    }

    class ExecutionRequest {
        +string Action
        +Run Run
        +RunClaim Claim
        +string HandoffID
        +StopEvidence Evidence
        +TransferReport Report
        +string InputID
        +string InputText
        +string InputHolder
        +int64 InputVersion
        +string TargetCWD
        +bool FailureStopped
    }

    Executions --> ExecutionStore : 单写事务端口
    Executions ..> ExecutionRequest : Apply / Control 入参
    Executions ..> Execution : 读取聚合
    Execution o-- Run : Runs 历史 + CurrentRun 当前
    Execution o-- Handoff : Handoffs 历史 + ActiveHandoff 在途
    Execution o-- Transfer : 0..1 接力流程
    Execution o-- QueuedInput : 持久输入队列
    Handoff --> Run : Target
    Handoff --> StopEvidence : 完整停止证明
    Transfer --> Run : Source / Target
    Transfer --> RepoWorkspace : SourceWorkspace
    Run ..> RunClaim : Claim()
    ExecutionRequest --> Run
    ExecutionRequest --> RunClaim
    ExecutionRequest --> StopEvidence
    ExecutionRequest --> TransferReport
```

关键不变量：

- `Execution.Key` 是平台会话身份，交接期间不变；`Run.NativeKey` 是原生会话身份，两者不可混用。
- `CurrentRun` 指向当前持有执行权的 Run；交接期间仍指向源 Run，`activate` 后才切到目标。
- `OwnerVersion` 只在持有完整停止证据后执行 `activate` 时递增，并复制到目标 Run；断连、Hub 重启、Runner 实例变化都不会递增。
- `Fence` 同时比较 `runID/deviceID/runtimeID/nativeKey/ownerVersion`，旧 Claim 一律 `ErrExecutionFenced`。
- `Handoff` 保存执行权交接与停止证明；`Transfer` 单独记录用户可见的预检/导入/重试流程，预检不改变 `CurrentRun`。
- `Inputs + InputVersion + InputHolder` 是独立的输入通道：持有输入权不等于持有执行权，交接或激活会撤销输入锁。
- `Executions.Control` 把 `apply` 与 `send()` 放进同一个 `ChangeExecution` 事务，避免先校验、后转移运行权的竞态。

## 端口与生产实现

| 端口 | 生产实现 | 说明 |
|---|---|---|
| `Store` | `sqlite.Store` | 目录快照、属性、设备快照状态 |
| `ExecutionStore` | `sqlite.Store` | `executions.state_json`，并以全局表约束 Run/Handoff ID 与原生会话绑定 |
| `Source` | `sessionfs.Source`（local）/ `sqlite.Source`（hub） | 目录来源 |
| `HistoryReader` | `sessionfs.HistoryReader` | 本地 transcript 分页 |
| `LegacyAnnotations` | `sessionfs.LegacyAnnotations` | 只读导入旧 `metadata.json` |
| `TranscriptAdapter` | `agents/claude`、`agents/codex` | 原生格式解析 |
| `RepositorySupport` | `gitmeta.Enrich` + `devices` 回调 | 由 `app.openResources` 注入 |

## 类图之外的纯函数模块

- [identity.go](../internal/sessions/identity.go)：`NormalizeRemoteURL`、`LocalRepoKey`、`LocalRepoName`、`ScopeWorkspace`、`ValidCommitSHA`。
- [access.go](../internal/sessions/access.go)：`FilterSessions`、`FilterByRepo`、`Decide`，内部使用私有的 `repoGrantMatcher` 解析 grant。
- [repositories.go](../internal/sessions/repositories.go)：`RepositoriesFor`、`AggregateRepositories`。
- [key.go](../internal/sessions/key.go)：`Key(agent, id)`、`NativeKey`。
- [directory.go](../internal/sessions/directory.go)、[errors.go](../internal/sessions/errors.go)：`ErrUnavailable`、`ErrStaleCursor`、`ErrMetadataCorrupt` 等错误值。
- `redact/`：单向依赖本包，提供 `redact.Text`、`redact.Message`、`redact.Messages`，用于 Runner 上传前对内存副本脱敏。

## 维护说明

- 新增类型或改变关系时同步更新本页；Mermaid 图可在 GitHub 或 Markdown 预览中直接渲染。
- 新增 import 前先运行 `internal/architecture` 测试，确认没有引入被禁止的依赖或循环。
