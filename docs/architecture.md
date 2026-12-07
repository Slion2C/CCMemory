# 总体架构

状态：产品总体目标架构，包含尚未实现的能力；当前后端目录见[目录结构](directory-structure.md)，目标模块边界见[目标模块架构](module-architecture.md)。本地会话、Hub / Runner 控制连接、内容存储与原生状态引擎已落地，不代表完整跨机交接已验证。

领域对象与产品约束以[产品需求](requirements.md)为准；阶段范围见[里程碑](milestones.md)。以下是逻辑组件边界，不要求每个模块部署为独立服务。

## 组件关系

```mermaid
flowchart TB
    UI["统一客户端<br/>仓库 · 会话 · 设备 · 任务"]

    subgraph Control["平台控制层"]
        API["API 与事件推送"]
        Repo["仓库与任务管理"]
        Session["会话与执行管理"]
        Handoff["检查点与交接协调<br/>运行权 · 完整性 · 恢复条件"]
        Collab["协作消息与任务分派"]
        Memory["文档知识与共享记忆"]
    end

    subgraph Persistence["持久化职责"]
        DB[("元数据与事件<br/>会话 · 执行 · 消息 · 检查点清单")]
        Content[("上下文与附件<br/>原始历史 · 原生状态 · 日志")]
        Knowledge[("项目知识与检索索引")]
    end

    subgraph Devices["设备执行层"]
        subgraph A["电脑 A"]
            RunnerA["Runner<br/>连接 · 启停 · 同步 · 恢复"]
            AdapterA["Agent 适配器<br/>Claude Code / Codex"]
            WorkA["隔离 worktree"]
            RunnerA --> AdapterA --> WorkA
        end
        subgraph B["电脑 B / 服务器"]
            RunnerB["Runner<br/>连接 · 启停 · 同步 · 恢复"]
            AdapterB["Agent 适配器<br/>Claude Code / Codex"]
            WorkB["隔离 worktree"]
            RunnerB --> AdapterB --> WorkB
        end
    end

    Git["Git 托管平台<br/>提交 · 会话分支 · Issue / PR"]

    UI <--> API
    API --> Repo
    API --> Session
    API --> Handoff
    API --> Collab
    API --> Memory
    Repo --> DB
    Session --> DB
    Session --> Content
    Handoff --> DB
    Handoff --> Content
    Collab --> DB
    Memory --> Knowledge
    Memory -. "来源回查" .-> Content
    Session <--> RunnerA
    Session <--> RunnerB
    Handoff <--> RunnerA
    Handoff <--> RunnerB
    Collab <--> RunnerA
    Collab <--> RunnerB
    RunnerA <--> Content
    RunnerB <--> Content
    AdapterA <--> Memory
    AdapterB <--> Memory
    Repo <--> Git
    WorkA <--> Git
    WorkB <--> Git
```

图中设备均具备运行能力，但同一会话不会同时在两个设备执行。并行任务使用不同会话和隔离工作区。

## 模块职责

| 模块 | 职责 | 实施边界 |
| --- | --- | --- |
| 仓库管理 | 仓库身份、远程地址、本地路径映射、文档及 Issue / PR 关联 | 仓库身份不使用本地绝对路径作为全局键 |
| 会话管理 | 统一历史、平台会话与原生会话映射、执行生命周期 | 原始记录与平台归一化事件分别保留 |
| 交接协调 | 停止确认、运行权版本、检查点发布、目标恢复与失败处理 | 代码持久保存与执行权变更是不同状态 |
| 设备 Runner | Agent 发现、能力报告、进程管理、工作区采集与恢复 | 设备凭据保持本地，向平台报告是否就绪 |
| Agent 适配器 | 启停、恢复、消息输入、事件转换和原生状态处理 | 逐项声明支持能力，不能静默降级 |
| 协作模块 | 定向通信、任务委派、进度和结果关联 | 投递状态与任务状态分开 |
| 知识模块 | 文档索引、记忆存取、来源与有效性 | 索引可重建，原始依据需要持久保存 |

## 数据权威与存储

| 数据 | 权威记录 | 本地状态 |
| --- | --- | --- |
| 已同步代码 | Git 托管上的提交及平台指定的 commit SHA | 各设备 checkout / worktree |
| 会话归属、运行权、交接状态 | 平台持久化元数据 | Runner 缓存及本地执行记录 |
| 原始对话、原生状态和附件 | 平台持久内容及版本引用 | 原生工具文件及上传前暂存 |
| 项目知识 | 有来源和有效状态的知识记录 | 派生检索索引或缓存 |

Git 负责代码版本，平台负责哪次代码检查点属于哪个会话及由谁运行。使用 Git 方案后，首版无需另建代码对象存储；上下文与附件仍需独立持久化职责。Hub 用 SQLite 保存元数据，内容寻址存储（CAS）保存上下文与附件，只由 Hub 进程打开；后续通过存储接口扩展对象存储。选型理由见[技术栈选择](technology-stack.md)。

## Hub 内容寻址存储与备份恢复

Hub 的数据目录布局：

| 路径 | 内容 |
| --- | --- |
| `hub/agentrepo.db` | SQLite 元数据：目录、设备、内容对象与引用 |
| `hub/objects/<前两位 sha256>/<sha256>` | 按整体 SHA-256 寻址的内容对象，只追加，不原地修改 |
| `hub/uploads/<uploadId>/<n>.part` | 未完成上传的暂存分片，可随时丢弃 |

内容传输全部走 HTTPS 分片接口，WSS 只承载控制帧（hello、心跳、能力），因此大文件上传或下载不会阻塞控制通道。

上传分片先校验 `X-Part-SHA256` 再写入暂存区；complete 时服务端单遍重算每片和整体哈希，通过后才把对象原子发布到 `objects/`，最后在单个短事务中写入对象行与引用。文件先于数据库行落盘，所以崩溃最多留下无行引用的孤儿对象，不会出现引用指向缺失内容。中断的续传状态在 24 小时内有效；相同整体哈希的对象只保存一份，complete 时复用物理文件并追加引用。

备份（必须先停止 Hub，确保 SQLite 已 checkpoint）：

1. 停止 Hub 进程。
2. 复制 `hub/agentrepo.db` 与 `hub/objects/` 到备份位置；两者的对应关系由 `blob_objects` / `blob_refs` 记录。
3. 不要复制 `hub/uploads/`，未完成上传不支持恢复。

恢复与校验：

1. 把数据库和对象树恢复到新数据目录的相同相对位置。
2. 运行 `agentrepo verify --data-dir <数据目录>`。命令获取数据目录锁，以只读方式打开数据库（不执行迁移、不写入设备或清理记录），核对对象行、引用与物理文件，并以 JSON 输出报告；`ok` 为 false 时退出码非零。数据库必须来自已停止的 Hub，且处于当前版本的结构（打开的 Hub 会先迁移）。
3. 报告字段：`objects` / `refs` 计数，`missing`（有行无文件）、`corrupt`（大小或哈希不符）、`brokenRefs`（引用存在但对象行缺失）、`orphans`（无行引用的文件，不影响 `ok`）；`issues[].kind` 还包括 `ref_missing_object`、`temp_file` 与 `unexpected_entry`。`missing`、`corrupt`、`brokenRefs` 任一非零都会让 `ok` 为 false；校验未通过时先补齐或重新上传对象，不要对外启动 Hub。

运行中的 Hub 也可由管理员调用 `GET /api/hub/content/verify` 获得同一报告。

局限：校验只能发现“数据库行 ↔ 物理文件”的不一致。如果数据库行与对象文件被同一个备份一起丢失，校验无法知道该内容曾经存在；这需要 #23 的会话 manifest 提供必需哈希根。Range 下载只返回服务端的一段字节，完整性应结合 ETag / `X-Content-SHA256` 与 verify 接口判断，不能把单次分段响应当作整体已校验。

设备范围：`devices.allowed_repos` 对既有设备默认为 `["*"]` 以保持旧行为；从本版本起配对码上的仓库范围会真正写入设备记录。需要最小权限时，应重新配对为窄范围。默认下载授权是上传设备本人和管理员/本地模式；同仓库其他设备默认不可读取对象，跨设备交接授权由后续切片补充。

## 执行与交接状态

执行实例的建议状态：

```text
PREPARING → RUNNING → STOPPING → STOPPED
     └───────────→ FAILED ←────────┘

失联时记录可达性异常及停止状态未知，不能直接等同 STOPPED。
```

同 Agent 交接不是实体或状态机，只是上层对停止、检查点、恢复和启动操作的编排，规则见[会话执行与同步协议](design/execution-protocol.md)。

目标只有获得有效执行权且恢复检查完成后才能启动 Agent。首版跨设备运行权转移要求源执行停止确认；无法确认时停止推进。单纯租约过期不能证明旧设备停止执行。

平台保存执行权版本。Runner 在启动、续接和重连时校验；旧执行权不能继续提交平台状态。后续如需失联自动接管，还必须设计实际执行与写入隔离，仅有数据库锁或拒绝旧事件不足以防止旧进程改文件。

## 跨设备、同 Agent 接手

适用于电脑 A / Claude Code → 电脑 B / Claude Code，或电脑 A / Codex → 电脑 B / Codex。平台会话 ID 保持不变，在目标设备创建新的执行实例；优先恢复已保存的 Agent 原生会话，而不是仅发送摘要后创建空白会话。

下图描述正常交接成功路径。M1 要求双方工作区预先准备在同一确定提交且状态干净；M2 增加代码检查点上传与目标恢复能力。恢复准备与 Agent 启动分开，目标拿到会话文件时尚未获得启动许可。

```mermaid
sequenceDiagram
    autonumber
    actor U as 用户
    participant P as 控制服务器
    participant A as 设备 A / Runner / 同一 Agent
    participant S as 服务器持久化会话存储
    participant G as Git 托管平台
    participant B as 设备 B / Runner / 同一 Agent

    U->>P: 请求将会话切换到 B，携带请求 ID
    P->>P: 按会话串行受理，校验当前执行者及运行权版本
    P->>B: 预检 Agent、版本、认证、路径与工作区条件
    B-->>P: 报告具备恢复条件

    P->>A: 暂停接收新输入，停止当前执行
    A->>A: 确认 Agent 和受控写入停止，原生状态落盘
    alt M1：工作区已预先对齐
        A->>A: 确认源工作区干净，记录基准 commit SHA
    else M2：由平台保存代码检查点
        A->>G: 上传代码检查点及必要提交
        G-->>A: 确认检查点可获取
    end
    A->>S: 上传原生会话快照、历史和必要附件
    S-->>A: 确认内容持久保存，返回版本引用
    A->>P: 提交停止确认、会话同步位置和检查点清单
    P->>S: 校验原生状态、历史及附件完整性
    S-->>P: 返回校验结果
    P->>P: 保存完整检查点和源执行停止记录
    Note over A,P: 源设备此后可以离线；其原执行不能自行重启

    P->>P: 条件更新运行权版本，失效旧权并指定 B 为恢复目标
    P->>B: 下发检查点、路径映射及目标运行权版本
    B->>S: 下载指定版本的原生状态、历史与附件
    S-->>B: 返回持久化内容
    alt M1：校验已有工作区
        B->>B: 再次确认工作区干净且提交匹配
    else M2：恢复会话工作区
        B->>G: 获取指定代码检查点
        G-->>B: 返回必要 Git 对象
        B->>B: 在隔离 worktree 恢复并校验代码
    end
    B->>B: 按适配器规则导入原生状态，暂不启动 Agent
    B-->>P: 报告准备完成，提交本地原生会话映射
    P->>P: 保存新 Run 与原生会话映射，校验运行权仍有效
    P->>B: 下发启动许可，绑定 Run ID 和运行权版本
    B->>B: 按 Run ID 去重，使用原生恢复能力启动 Agent
    B-->>P: 回报运行状态及后续会话事件
    P-->>U: 切换完成，展示执行设备和恢复位置
```

### 原生状态与存储边界

- 原生快照由 Agent 适配器采集和导入，包括恢复需要的文件与元数据；登录凭据仍由目标设备自身提供。
- 控制服务器的持久化存储保存版本化的会话内容，元数据记录快照引用和同步位置。各设备保留实际运行使用的本地副本。
- 目标设备按适配器规则处理路径和原生标识。原生 ID 是否保持不变取决于 Agent 能力，平台会话 ID 始终保持不变。
- 校验会话快照与代码检查点的对应关系，不能将更新的原生状态与更早的代码版本任意组合。
- 同步历史仅用于查看仍不足以证明原生恢复成功；启动后还应检查实际恢复的原生会话和执行映射。
- 原生包作为检查点持久化到 Hub CAS 并 pin 引用，目标从 Hub 恢复，源 Runner 可以离线。未采用 Happier 式在线中转：它的交接包只存在源机本地，服务端只转发分片，源机离线后无法补出恢复材料。工作区也不引入它的 P2P/relay 持续复制引擎，代码以 Git 检查点为准。

### 原生状态包与恢复计划（#23）

流程引擎位于 `internal/agentstate`，Claude / Codex 格式实现位于 `internal/agents/claude` 与 `internal/agents/codex`。引擎使用会话类型、原子文件工具及 `agents/command` 命令解析，传输通过 `UploadFunc` / `FetchFunc` 注入，因此不绑定 Hub/Handler 授权，也不启动任何 Agent。首个锁定组合见 [ADR-0001](adr/0001-first-agent-combination.md)，原生探针结论见 ADR-0001 §4 与 [ADR-0002](adr/0002-codex-native-state.md)，探针记录已[归档](archive/m1.1/native-probe-matrix.md)。

- **逻辑路径**：清单只记录 `projects/<源项目目录>/<sessionId>.jsonl` 与会话目录下的伴随文件 `projects/<源项目目录>/<sessionId>/<相对路径>`。凭据、`settings*.json` 与整份 home 不在清单内；会话目录内若出现凭据形状文件会被排除并告警。会话正文不做内容级脱敏，理由见 ADR-0001。
- **内容寻址**：每个文件与清单本身都以 SHA-256 寻址；清单固定字段顺序、按路径排序、2 空格缩进并带末尾换行，其哈希 `ManifestSHA256` 供 #24 绑定检查点。
- **两阶段契约**：`Stage` 只取回并校验对象；`PlanRestore` **只读**地计算目标路径与哈希（阻断项包括 OS、CLI 版本、认证、目标 home/cwd、路径冲突与哈希）；`ApplyRestore` 才写文件。任何一步失败都显式阻止，不降级为新建空白会话。
- **路径迁移**：逐字节替换每条记录**顶层** `cwd` 的字符串值，其余字节（键序、空白、BOM、CRLF）原样保留；子代理 JSONL 同样处理，`.meta.json` 与 tool-results 不重写。历史记录中的嵌套绝对路径保持原样，是否为恢复所需由真实探针判定。
- **写入顺序**：伴随文件先写、主记录最后写；每个文件都经过“目标目录内临时文件 → 边写边哈希 → 原子替换”。中途失败或目标被并发修改时，不会留下看似可恢复的会话。
- **不启动进程**：`ApplyRestore` 返回 `nil` 仅表示“原生状态已就位”。启动许可、停止确认、跨设备下载授权与目标预检属于 #24/#25。
- **Agent 适配点**：引擎负责清单、内容寻址、两阶段计划与原子写入；每个 Agent 的原生布局、文件采集、记录识别、路径重写、探针参数与独有状态由 `Adapter` 实现（[adapter.go](../internal/agentstate/adapter.go)）。新增 Agent 时通过 `agentstate.New` 显式注入适配器，不在引擎里按 Agent 分支。
- **Agent 独有数据**：清单的 `agentData` 是适配器版本化的 JSON（上限 1 MiB，序列化前压缩），参与 `ManifestSHA256`。`claude` 适配器不使用该字段，清单中出现 `agentData` 会被判无效。

Codex 通过同一适配接口支持独立 rollout 与 `history_base` 基底链；上面的 `projects/` 逻辑路径和顶层 `cwd` 规则属于 Claude。Codex 按物理 rollout ID 采集完整依赖文件，保留未被继承的尾部；只修改两类记录的 `payload.cwd` 与迁移所需的基底字节偏移。清单记录版本化依赖闭包，恢复先验证全部对象，再按依赖顺序重算偏移，基底写入原生归档目录、主记录最后进入活动目录。不复制配置、认证或 SQLite 索引；缺失/循环/损坏/冲突均阻断，子代理与本地附件仍明确拒绝。兼容范围与实测证据见 [ADR-0002](adr/0002-codex-native-state.md)，自动化恢复回归见[状态包测试](../internal/agents/statetest/state_codex_test.go)。

### 异常与离线分支

| 情况 | 处理 |
| --- | --- |
| B 预检失败 | 保持 A 的执行归属，返回缺失条件，不开始停止与迁移 |
| A 停止失败或状态未知 | 暂停交接，阻止 B 启动；心跳超时不作为停止确认 |
| 原生状态或代码上传不完整 | 不发布该检查点，不将交接显示为完成 |
| A 已离线，但停止确认与检查点完整 | 从已保存检查点进入目标预检及恢复流程，无需重新联系 A |
| A 突然失联，缺少停止确认 | 可以查看已同步历史；首版不自动启动 B 接管运行 |
| B 在恢复时失败 | 保持会话未运行，保留检查点；按交接 ID 重试，不自动重启 A |
| 启动响应丢失 | 查询同一 Run ID 的状态，避免重新创建 Agent 进程 |
| 交接期间收到新输入 | 持久保存并排队，切换完成后交给唯一有效执行者 |
| A 重连并报告旧运行权 | 拒绝旧执行的受控操作和状态变更，保留残留文件供检查 |

上述异常应在状态机中保留已完成步骤和失败原因。M1 的恢复前提未满足时，不能自动跳到 M2 或改用新建空会话来绕过校验。

## 跨设备、跨 Agent 接手

```mermaid
sequenceDiagram
    autonumber
    actor U as 用户
    participant A as 电脑 A / Claude
    participant P as 平台
    participant G as Git 托管
    participant S as 上下文存储
    participant B as 电脑 B / Codex

    U->>P: 请求交接
    P->>A: 停止执行并采集稳定状态
    A->>A: 确认 Agent 和受控写入停止
    A->>G: 推送代码检查点
    A->>S: 上传历史、原生状态及附件
    A->>P: 提交停止确认和检查点清单
    P->>G: 确认代码检查点可获取
    P->>S: 校验必要内容完整性
    P->>P: 持久保存可恢复检查点
    Note over A: 此后源设备可以下线
    P->>B: 检查目标能力、环境和工作区
    B-->>P: 报告恢复条件
    P->>P: 失效旧执行权，分配目标恢复权
    B->>G: 获取并恢复指定代码版本
    B->>B: 校验工作区及必要环境
    P->>S: 保存实际发送的交接包
    P->>B: 发送交接包与历史引用
    B->>B: 建立 Codex 原生会话
    B-->>P: 确认恢复完成
    P->>B: 允许启动新执行
    B-->>U: 展示接手结果并继续任务
```

交接允许将源执行已经停止时的最后完整检查点作为起点。源设备突然失联时，恢复素材可能可读，但新执行能否启动仍受独占约束控制。

## 首版模块组织建议

平台控制层可先作为单个应用的内部模块实现，设备 Runner 与平台之间保留明确协议。Agent 适配器通过统一契约声明能力，避免把某个工具的原生会话格式扩散到其他业务模块。

首版每个 Run 使用独立受管 Agent 进程或 app-server，不让多个 Run 共享一个 Agent 引擎：杀死共享引擎会影响其他会话，只 detach 一个 root 又不能证明其后台任务全部停止。先证明单个 Run 的停止边界，再考虑共享优化（调研见[开源实现核对](archive/research/open-source-reference.md)）。稳定设备 ID、本次 Runner 的 runtime ID 和 Agent 执行 Run ID 分开；连接 owner 只描述连接归属，不替代会话执行权。恢复计划计算与文件应用分离，目标在准备和校验完成后再启动。

协议至少需要关联仓库 ID、会话 ID、执行 ID、执行权版本、请求幂等标识及检查点 ID。具体接口和数据表在实施阶段制定。
