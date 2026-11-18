# ADR-0007：OpenCode Agent 接入边界与原生状态策略

状态：提议（只读路径已探针，状态导出与恢复未经探针验证）。更新日期：2026-11-15。

本文基于 `anomalyco/opencode`（`dev @ d432a06`，2026-11-15；最新发行版 `v1.19.5`，2026-10-28）源码与 OpenAPI 规范（`packages/protocol/openapi.json`）制定，并于 2026-11-15 在 Windows 11 上用真实 CLI（npm `@opencode/cli` 2.3.0，`opencode v2.3.0`）对只读发现、历史解码与启动参数做了探针（`internal/agents/opencode/real_opencode_test.go`，需 `AGENTREPO_REAL_OPENCODE=1` 才运行）。依赖一次真实回合或状态包往返的行为仍标为`待探针`。

## 背景

AgentRepo 已在 ADR-0001、ADR-0002 与 ADR-0006 中接入 Claude Code 与 Codex（均为本地 JSONL 原生存储）。OpenCode 将全部会话写入单一 SQLite 数据库（`<data>/opencode.db`），且大多数 CLI 命令默认通过 HTTP 与共享后台服务通信（`packages/cli/src/services/server-connection.ts`），这与前两者直接扫描目录与 JSONL 文件的前提不同。在开展编码前，需要先行锁定状态存取边界、多 XDG 目录隔离、会话 ID 校验、派生记录、终端启动与跨 Agent 交接规则。

## 决策

### 1. Agent 标识与版本硬锁

- Agent 名称固定为 `opencode`，显示名为 `OpenCode`。
- 支持的 CLI 版本区间为 `>= 2.3.0` 且 `< 2.4.0`（按 v2.3.0 实测；区间在阶段 6 写入代码前，导出与恢复仍显式阻断）。越界返回既有的 `ErrCLIVersionUnsupported` / `ErrCLIVersionIncompatible`。
- 会话发现、历史读取与本地终端启动不搬移原生状态，允许在不依赖版本锁定状态下运行。v2.3.0 上已验证两条真实会话的发现与历史解码，以及受管启动参数 `--standalone --session <id>`；在浏览器终端里真实续接并完成一个回合仍待人工确认（会消耗模型额度）。

### 2. 禁止直接读写 `opencode.db`，全部经由官方 CLI

- AgentRepo **绝不**直接打开、读取、写入、迁移或加锁 `opencode.db`。
- 全部会话列举、导出、导入与非交互运行均经由官方 CLI（`opencode api …`、`opencode session export/import`、`opencode run`）执行。
- 理由：OpenCode 自身服务串行化数据库访问；数据库为共享实时库且 schema 演进频繁（2026-01 以来已有 59 次迁移），且 Windows 路径在库内归一化为正斜杠（`packages/core/src/database/path.ts`），绕过 CLI 直接读库极易产生版本耦合与锁冲突。

### 3. 原生 home 映射与多环境变量隔离

- `opencode` 的原生 home 定义为其数据目录（`data` dir，默认 `$XDG_DATA_HOME/opencode` 或 `~/.local/share/opencode`；Windows 同样基于 `os.homedir()` 拼接，`packages/util/src/global-roots.ts`）。路径解析可通过 `opencode debug paths` 检查：Windows 11 + v2.3.0 实测输出 `home`、`data`（`<home>/.local/share/opencode`）、`cache`、`config`、`state`、`tmp`、`bin`、`log`、`repos`、`db`，与上述推导一致。
- 因单个 OpenCode home 跨越多个 XDG 环境变量及 `OPENCODE_DB`（`packages/cli/src/database-path.ts`），`command.CLI` 可执行文件描述符需支持从一个 home 根派生并设置多组环境变量。
- **用户默认 home**：AgentRepo 不注入任何 XDG 或数据库环境变量，使 `~/.config/opencode` 等用户既有配置继续生效。
- **AgentRepo 隔离 home 根 `R`**：原生 home 为 `R/data/opencode`；启动子进程时设置 `XDG_DATA_HOME=R/data`、`XDG_CONFIG_HOME=R/config`、`XDG_STATE_HOME=R/state`、`XDG_CACHE_HOME=R/cache`，并取消设置 `OPENCODE_DB`（避免指向默认或外部库）。
- **风险记录**：上述 `XDG_*` 变量会透传给 OpenCode 派生的子工具进程，可能影响同样遵循 XDG 规范的外部工具。
- **Runner 侧决定：不建隔离 home**（2026-11-15 决策，理由见第 8 节凭据存放位置）。Runner 上的 OpenCode 恢复、执行、检查点与交接摘要都使用用户默认 home，即共享的 `opencode.db` 与登录凭据；隔离仅靠 `--standalone` 保证进程受管，不靠目录隔离。恢复与导入会把会话写进用户日常使用的 OpenCode，这与 Claude/Codex 写入独立 Runner home 的行为不同，按此记录接受。

### 4. 与共享后台服务的隔离

- 所有由 AgentRepo 启动的 OpenCode 进程（包括终端会话与 `opencode api` 只读发现读取，覆盖隔离 home 与用户默认 home）均附带 `--standalone`（`DaemonOptOut: "--standalone"`，`packages/cli/src/commands/commands.ts`）：防止 CLI 附着到外部共享后台服务并在 AgentRepo 受管进程树之外继续运行回合，从而破坏停止证据与隔离控制。
- 在用户默认 home 上已有外部共享服务运行时，再启一个私有 `--standalone` 服务器并发操作同一数据库是否安全标为`待探针`。

### 5. 派生只读 Transcript（Phase 3 能力）

- 每个会话在 `<data-dir>/derived/<agent>/<home-hash>/<sessionID>.jsonl` 下维护一份派生只读 JSONL，由 `experimental.session.export`（`GET /api/experimental/session/{id}/export`，返回 `{data:{info, messages}}` 权威投影记录）物化生成。
- 第 1 行为稳定的 `meta` 行（不含每轮变化的 `time.updated`），其后仅写入**已落定（settled）**消息——若最后一条消息为 `type:"assistant"` 且缺少 `time.completed`（仍在流式输出），暂不写入派生文件，直至其完成。
- 派生目录下维护侧车索引 `.index.json`（`{"<id>": <time.updated>}`）：`time.updated` 未变且派生文件存在时跳过导出；若新导出结果不是前一次派生文件内容的字节追加（例如发生 `revert` 或 `compaction`），则通过 `WriteDerived` 整份原子重写；列表不再包含的会话会同步移除其派生 `.jsonl` 文件及索引项。
- 使用 `experimental.session.log`（`GET /api/experimental/session/{id}/log?after=<seq>&follow=true|false`）做按序增量同步列为后续优化，`待探针`（该端点仍为实验接口）。
- **性能实测与导出预算**：每次 `opencode api --standalone` 调用都要启动私有服务器，v2.3.0 实测单次约 1.0–1.8 秒（列表 1.7 秒、导出 1.2 秒）；两个会话的首轮扫描 3.5 秒，无变化的次轮扫描 1.9 秒。若一次扫描导出全部会话，会话较多的 home 会超过 30 秒同步超时且一个都列不出来，因此：
  - 列表调用覆盖全部会话，尚未导出的会话立即按列表信息写出仅含 `meta` 行的派生文件（标题与目录即可用）；
  - 每次扫描最多完整导出 8 个会话（`exportBudgetPerScan`），按 `time.updated` 倒序；
  - 其余会话在后续扫描补齐，历史与 live 读取时也会按需调用 `MaterializeSession`；
  - `meta` 行只由列表信息生成，导出到达时由 `WriteDerived` 原地追加，文件身份不变。
  若实测单次调用开销仍不可接受，改为由适配器维持一个按 home 复用、空闲自动退出的私有 `opencode serve` 进程，`待探针`。

### 6. 会话列举口径与非 UUID 会话 ID

- 会话列举调用 `session.list`（`GET /api/session`），传入 `parentID=null` 以排除子代理会话，跨项目拉取且不主动按单目录过滤；`archived` 会话**不列入**列表。
- OpenCode 会话 ID 匹配 `^ses`，不是 UUID。会话 ID 校验由全局 UUID 检查（当前 `sessions.ValidSessionID`）调整为归属各 `TranscriptAdapter` 的 per-Agent 校验规则。

### 7. 终端启动与 `--standalone` 监督

- OpenCode 支持 `opencode [directory] --session <id>` 在 ID 不存在时直接以该 ID 创建会话（`packages/cli/src/commands/handlers/default.ts`，v2.3.0 实测：用预分配 ID 执行 `run --session` 后会话即以此 ID 存在）。决定：
  - **网页本地终端新建会话不预分配 ID**，由 OpenCode 自行生成；
  - **受管运行（Hub 初始化）与跨 Agent 交接目标预分配 ID**。共享 home 里存在多份会话，Runner 无法靠"目录里只有一个会话"来断定新建的是哪一个；预分配后按 ID 精确绑定，避免误绑用户已有会话。
- **副本身份用会话键，不用文件身份**：派生 transcript 是缓存，OpenCode 改写历史（消息补丁、压缩）会让 `WriteDerived` 整份替换它，NTFS 文件身份随之改变。若把副本身份绑在文件上，Runner 下次扫描就认不出同一个会话，必须要求检查点（`checkpoint_lag`）。因此 `sessions.Session.Derived` 标记物化会话，`runner.CopyInstanceID` 对其返回会话键，Hub 绑定与 Runner 扫描共用这一规则；文件型 Agent 仍用文件身份。v2.3.0 实测：删除派生缓存并重启 Runner（文件身份改变）后，会话仍以同一副本续跑。
- **原生检查点**：不透明状态包没有可解析的原生文件，检查点采集、Runner 上传与 Hub 校验都改用适配器把冻结包渲染成派生记录流（`PackageTranscriptRenderer`），再按该字节流计算 cut/head；三处使用同一渲染结果，边界一致。没有真实 resume 证据时检查点标记为 `partial`，不冒充 `verified`。v2.3.0 实测：停止状态下手动保存检查点成功。
- **实时同步**：OpenCode 没有按会话的原生文件闭包，Runner 的文件级依赖与 delta 采集对不透明状态包直接跳过，不产生周期性错误。
- 恢复既有会话使用 `--session <id>`；受管启动的守护进程退出（daemon opt-out）参数为 `--standalone`。Windows 上 npm 全局安装经 `opencode.cmd` 找到真实入口 `node_modules/@opencode/cli/bin/opencode.exe`；受管启动参数实测为 `--standalone --session <id>`，新建会话为 `--standalone`。决策：所有由 AgentRepo 启动的 OpenCode 进程（受管终端与 CLI 只读发现）均使用 `--standalone`，因为若 TUI 附着到用户共享后台服务，回合会在 AgentRepo 监督的进程树之外继续运行，导致停止证据失真；在已有外部共享服务运行的用户默认 home 上另起私有服务器并发访问同一数据库是否安全标为`待探针`。
- 隐藏的权限绕过参数（`--yolo`、`--dangerously-skip-permissions`）AgentRepo **绝不**传递。

### 8. 状态包、恢复与凭据排除

- **导出状态包**：内容为 `opencode session export <id>` 输出的原始 JSON（**不传 `--sanitize`**，脱敏会破坏恢复）与清单。
- **导出与导入的形状不一致（实测）**：`session export` 输出 `{"data":{"info":…,"messages":[…]}}`，而 `session import` 只接受**内层**对象 `{"info":…,"messages":[…]}`（CLI 会在其外层补 `location`）。直接导入导出文件会得到 `Bad Request`。已实现的状态包以逻辑路径 `package.json`（文件类型 `opaque-package`）保存压缩后的内层对象 `{"info":…,"messages":[…]}`；恢复时直接写入该内层对象，不再包一层 `data`。
- **恢复**：在目标 home 中执行 `opencode --standalone session import <file> --directory <targetCWD>`（`packages/cli/src/commands/handlers/session/import.ts`）。v2.3.0 在隔离 home 中实测：导入成功并打印 `Imported session: <id>`；`--directory` 生效，导出回来的 `location.directory` 已是目标目录；消息 ID 保持不变。对同一内容重复导入同样成功，未出现 409；目标已存在且内容不同时的行为`待探针`。因此"绝不覆盖"由 AgentRepo 侧强制保证：恢复前先调用只读导出查询目标 home 中同 ID 会话，仅当确认不存在（404/not found）时才将状态包写入 `target.Home` 内的 `0600` 唯一临时文件（所有正常与异常返回路径均显式清理，仅极端崩溃时可能残留临时路径）并执行导入；若目标已存在，对比 `info.id` 与规范化 `messages` JSON，一致则幂等跳过并成功返回，不一致则以清单冲突错误阻断且绝不覆盖。
- **路径重写**：`cwd` 迁移动作由 `import --directory` 完成；工具输出中的嵌套绝对路径不做启发式重写（沿用 ADR-0001 政策）。
- **凭据排除**：`session export` 按设计不包含 provider 凭据；仍明文约定数据目录下的 `auth.json` 等凭据形状文件绝不进入状态包。
- **探测超时（实测）**：OpenCode CLI 首次调用要启动内置运行时，本机实测 `auth list --format json` 冷启动 6.5 秒、热启动约 0.5 秒；默认 3 秒的有界探测会把"登录就绪"误判为超时。`agentstate` 增加可选的 `VersionProbeTimer` / `AuthProbeTimer`（两者独立），OpenCode 分别设为 10 秒与 15 秒，仍是有界只读命令。
- **凭据存放位置（实测/源码）**：provider 凭据存在 `opencode.db` 的 `credential` 表（`packages/core/src/credential.ts`，迁移 `20261007190000_azure_cli_external_credential` 等），不是 home 下的文件。因此 Runner 的登录文件复用（`HomeFiles`）对 OpenCode 无效；按第 3 节的决定，Runner 不为 OpenCode 建隔离 home，而是使用设备级的原生 home（配置了 `--agent-home opencode=…` 时以配置为准），凭据随共享数据库可用。
- **引擎接缝（不透明状态包）**：OpenCode 通过 `agentstate` 的不透明状态包（`OpaquePackageAdapter`）复用现有的 `Manifest`（`agentrepo.native-state/1`）与 CAS 传输/暂存管线，包内仅携带单个 `opaque-package` 对象（`package.json`）；`Engine.ApplyRestore` 校验暂存对象哈希后直接委托适配器执行恢复，而不由引擎写文件；Hub 侧仅限纯文本的恢复校验（`recovery_package`）不覆盖不透明状态包，对其显式 fail closed（`ErrUnsupported`）。

### 9. 认证就绪探针

- 只读执行 `opencode auth list --format json`（`packages/cli/src/commands/handlers/auth/list.ts`），至少存在一个 `connections` 非空的 integration 时判为就绪。v2.3.0 上未登录时输出 `[]` 且退出码 0，按未就绪处理并提示先登录，不报错。
- 绝不读取凭据文件，也绝不调用会输出密钥的 `opencode auth export`。
- 已登录时的 `connections` 结构尚未实测（本机未登录），`待探针`；解析只取 integration 标识，不输出连接内容。

### 10. 跨 Agent 交接（ADR-0006 适配）

- **源端摘要回合**：`opencode run --standalone --fork --archived --session <id> --format json <摘要 skill>`。v2.3.0 实测：`--fork` 新建一个带 `fork.sessionID`/`boundary` 元数据的独立会话并在其中执行回合，原会话消息数不变；`--archived` 让该会话不出现在 `archived=false` 的列表里（AgentRepo 的发现只查这一种）。因此摘要不写回用户会话，也不进入 AgentRepo 的会话列表；摘要取回后对 fork 执行一次尽力而为的 `session delete`，失败则保留为归档会话。**与 ADR-0006 的差异**：OpenCode 没有可恢复的“源码切点”隔离环境（凭据在共享数据库里），`SharedNativeStore` 显式标记该偏离并跳过隔离切点恢复，摘要直接以归档 fork 方式在设备原生 home 的实时会话上运行；停止证据保证该会话在摘要开始前没有新的受管回合，但无法阻止用户在其他客户端并发写入。绝不传递 `--yolo`、`--dangerously-skip-permissions` 等越权参数。当前摘要回合依赖摘要 skill 约束与 `--fork --archived` 隔离执行，是否追加只读 `--agent` 或权限参数选择仍标为`待探针`。
- **目标端创建**：在目标 home（非隔离）预分配 `ses_<hex>` 会话 ID 并执行 `opencode run --standalone --session <预分配 id> --format json <注入消息>`，从 NDJSON 流解析 `idle`（`outcome=succeeded`）或最终助手文本判定首轮状态；即使回合失败或超时仍记录预分配 ID 作为幂等回执，使创建重试复用同一会话 ID 而不重建。首轮结束后经只读 `GET /api/experimental/session/<id>/export` 导出会话，编码为脱敏后的 `agentrepo-display-v1` 历史并校验第一条真实用户消息等于注入消息后方才绑定。
- **`run --format json` 实测形状**（v2.3.0，一次真实回合）：stdout 为逐事件 NDJSON，每行含 `type`（如 `step_start`、`tool_use`、文本事件）、`timestamp`、`sessionID` 与 `part`；会话 ID 出现在每一行，因此目标端可在回合结束前就记录身份。`session export` 的 `info` 在会话无标题时不输出 `title` 字段，列表接口同样如此，派生 `meta` 行以列表信息为准。

### 11. 平台矩阵

| 平台 | 状态 | 说明 |
| --- | --- | --- |
| Windows | 只读路径已实测 | v2.3.0：发现、历史解码、`--standalone` 只读查询、受管启动参数与 npm 入口解析通过（`real_opencode_test.go`）。状态包恢复与浏览器终端续接待验证。 |
| Linux | 待实测 | 需验证 XDG 隔离、派生同步与 `session import` 恢复。 |
| macOS | 不支持 | 未经实测不得对外宣称已支持（沿用 ADR-0001 规则）。 |

## 未采用的方案

- **直接读取 `opencode.db`**：schema 变更频繁（已达 59 次迁移），且存在与运行中后台服务并发锁库及 WAL 可见性问题，改由官方 CLI 隔离访问细节。
- **直接写入 `opencode.db`**：绕过 OpenCode 服务层的校验与事件投影，极易破坏数据库一致性，且无法复用 `--directory` 迁移语义。
- **导出时启用 `--sanitize`**：脱敏会改写消息与文件引用，导致导入恢复后会话失真或无法正常续聊。
- **在隔离 home 中使用共享后台服务**：默认服务固定绑定用户真实环境与数据库，隔离 home 进程若不加 `--standalone` 会污染用户真实数据。

## 后果

- 需要扩展 `command.CLI` 以支持单 home 根派生多个环境变量，并允许 `opencode` 默认 home 保持环境变量为空。
- 需要将会话 ID 校验下沉到 `TranscriptAdapter`，取消全局 `^UUID$` 假定，并在 `agentcatalog` 登记 `opencode`。
- `opencode.db` 与后台服务的升级变化全部由 CLI 门面吸收，代价是发现与派生导出依赖进程调用开销。
- **隔离 home 的凭据问题（已决策：Runner 不隔离）**：凭据在数据库里，AgentRepo 自建的隔离 home 缺少登录信息，因此 Runner 侧 OpenCode 直接使用用户默认 home，只保证进程受管（`--standalone`）。代价是恢复的会话进入用户日常数据库、并发访问同一数据库的风险由第 4 节记录；AgentRepo 不再为 OpenCode 创建 `runner/homes/.../opencode`。
- 活动态可由派生 transcript 推算；是否结合 `experimental.session.log` 中的 `busy`/`idle` 事件（`packages/cli` 未见进程级 hook 参数）属于`待探针`。

## 版本升级复测清单

锁定或升级 `opencode` 支持版本区间前，逐项完成：

1. 在源设备与目标设备确认 `opencode --version`、`opencode debug paths` 与 `opencode auth list --format json`（含 `--standalone`）的输出结构未变，并重跑 `AGENTREPO_REAL_OPENCODE=1 go test ./internal/agents/opencode/`。
2. 验证默认 home 下 `--standalone` 查询与外部共享服务并存时的行为；本机无共享服务运行，该组合`待探针`。
3. 跑通 `session list`（`parentID=null`）、`session export`、`session import --directory`（含 409 冲突阻断）与非交互恢复续聊的真实探针。
4. 验证 `opencode run --standalone --format json` 的只读摘要 agent/权限参数与目标端预分配 `--session` 创建幂等性。
5. 在 Windows 与 Linux 完成上述实测后，更新本 ADR 的版本区间、平台矩阵与 `待探针` 项，并在代码登记后运行全套单元测试。
