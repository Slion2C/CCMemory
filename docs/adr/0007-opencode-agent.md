# ADR-0007：OpenCode Agent 接入边界与原生状态策略

状态：提议（未经真实探针验证）。更新日期：2026-11-15。

本文基于 `anomalyco/opencode`（`dev @ d432a06`，2026-11-15；最新发行版 `v1.19.5`，2026-10-28）源码与 OpenAPI 规范（`packages/protocol/openapi.json`）制定；所有依赖真实 CLI 运行确认的行为均标为`待探针`。

## 背景

AgentRepo 已在 ADR-0001、ADR-0002 与 ADR-0006 中接入 Claude Code 与 Codex（均为本地 JSONL 原生存储）。OpenCode 将全部会话写入单一 SQLite 数据库（`<data>/opencode.db`），且大多数 CLI 命令默认通过 HTTP 与共享后台服务通信（`packages/cli/src/services/server-connection.ts`），这与前两者直接扫描目录与 JSONL 文件的前提不同。在开展编码前，需要先行锁定状态存取边界、多 XDG 目录隔离、会话 ID 校验、派生记录、终端启动与跨 Agent 交接规则。

## 决策

### 1. Agent 标识与版本硬锁

- Agent 名称固定为 `opencode`，显示名为 `OpenCode`。
- 支持的 CLI 版本区间为`待探针`。在实测锁定区间前，导出与恢复按 ADR-0001 规则显式阻断，返回既有的 `ErrCLIVersionUnsupported` / `ErrCLIVersionIncompatible`。
- 会话发现、历史读取与本地终端启动不搬移原生状态，允许在不依赖版本锁定状态下运行。

### 2. 禁止直接读写 `opencode.db`，全部经由官方 CLI

- AgentRepo **绝不**直接打开、读取、写入、迁移或加锁 `opencode.db`。
- 全部会话列举、导出、导入与非交互运行均经由官方 CLI（`opencode api …`、`opencode session export/import`、`opencode run`）执行。
- 理由：OpenCode 自身服务串行化数据库访问；数据库为共享实时库且 schema 演进频繁（2026-01 以来已有 59 次迁移），且 Windows 路径在库内归一化为正斜杠（`packages/core/src/database/path.ts`），绕过 CLI 直接读库极易产生版本耦合与锁冲突。

### 3. 原生 home 映射与多环境变量隔离

- `opencode` 的原生 home 定义为其数据目录（`data` dir，默认 `$XDG_DATA_HOME/opencode` 或 `~/.local/share/opencode`；Windows 同样基于 `os.homedir()` 拼接，`packages/util/src/global-roots.ts`）。路径解析可通过 `opencode debug paths` 检查。
- 因单个 OpenCode home 跨越多个 XDG 环境变量及 `OPENCODE_DB`（`packages/cli/src/database-path.ts`），`command.CLI` 可执行文件描述符需支持从一个 home 根派生并设置多组环境变量。
- **用户默认 home**：AgentRepo 不注入任何 XDG 或数据库环境变量，使 `~/.config/opencode` 等用户既有配置继续生效。
- **AgentRepo 隔离 home 根 `R`**：原生 home 为 `R/data/opencode`；启动子进程时设置 `XDG_DATA_HOME=R/data`、`XDG_CONFIG_HOME=R/config`、`XDG_STATE_HOME=R/state`、`XDG_CACHE_HOME=R/cache`，并取消设置 `OPENCODE_DB`（避免指向默认或外部库）。
- **风险记录**：上述 `XDG_*` 变量会透传给 OpenCode 派生的子工具进程，可能影响同样遵循 XDG 规范的外部工具。

### 4. 与共享后台服务的隔离

- 所有由 AgentRepo 启动的 OpenCode 进程（包括终端会话与 `opencode api` 只读发现读取，覆盖隔离 home 与用户默认 home）均附带 `--standalone`（`DaemonOptOut: "--standalone"`，`packages/cli/src/commands/commands.ts`）：防止 CLI 附着到外部共享后台服务并在 AgentRepo 受管进程树之外继续运行回合，从而破坏停止证据与隔离控制。
- 在用户默认 home 上已有外部共享服务运行时，再启一个私有 `--standalone` 服务器并发操作同一数据库是否安全标为`待探针`。

### 5. 派生只读 Transcript（Phase 3 能力）

- 每个会话在 `<data-dir>/derived/<agent>/<home-hash>/<sessionID>.jsonl` 下维护一份派生只读 JSONL，由 `experimental.session.export`（`GET /api/experimental/session/{id}/export`，返回 `{data:{info, messages}}` 权威投影记录）物化生成。
- 第 1 行为稳定的 `meta` 行（不含每轮变化的 `time.updated`），其后仅写入**已落定（settled）**消息——若最后一条消息为 `type:"assistant"` 且缺少 `time.completed`（仍在流式输出），暂不写入派生文件，直至其完成。
- 派生目录下维护侧车索引 `.index.json`（`{"<id>": <time.updated>}`）：`time.updated` 未变且派生文件存在时跳过导出；若新导出结果不是前一次派生文件内容的字节追加（例如发生 `revert` 或 `compaction`），则通过 `WriteDerived` 整份原子重写；列表不再包含的会话会同步移除其派生 `.jsonl` 文件及索引项。
- 使用 `experimental.session.log`（`GET /api/experimental/session/{id}/log?after=<seq>&follow=true|false`）做按序增量同步列为后续优化，`待探针`（该端点仍为实验接口）。
- **性能风险**：每次 `opencode api --standalone` 调用都会启动一个私有服务器。每次扫描至少一次列表调用，首次扫描还要逐个导出全部会话；单次扫描受 30 秒同步超时约束，未完成的会话在后续扫描中继续导出，侧车索引只记录已成功导出的会话，因此结果逐步收敛。若实测单次调用开销过大，改为由适配器维持一个按 home 复用、空闲自动退出的私有 `opencode serve` 进程，`待探针`。

### 6. 会话列举口径与非 UUID 会话 ID

- 会话列举调用 `session.list`（`GET /api/session`），传入 `parentID=null` 以排除子代理会话，跨项目拉取且不主动按单目录过滤；`archived` 会话**不列入**列表。
- OpenCode 会话 ID 匹配 `^ses`，不是 UUID。会话 ID 校验由全局 UUID 检查（当前 `sessions.ValidSessionID`）调整为归属各 `TranscriptAdapter` 的 per-Agent 校验规则。

### 7. 终端启动与 `--standalone` 监督

- OpenCode 支持 `opencode [directory] --session <id>` 在 ID 不存在时直接以该 ID 创建会话（`packages/cli/src/commands/handlers/default.ts`）。决定：**本地终端新建会话不预分配 ID**，由 OpenCode 自行生成；**跨 Agent 交接目标创建时预分配 ID**，保证重试幂等。
- 恢复既有会话使用 `--session <id>`；受管启动的守护进程退出（daemon opt-out）参数为 `--standalone`。决策：所有由 AgentRepo 启动的 OpenCode 进程（受管终端与 CLI 只读发现）均使用 `--standalone`，因为若 TUI 附着到用户共享后台服务，回合会在 AgentRepo 监督的进程树之外继续运行，导致停止证据失真；在已有外部共享服务运行的用户默认 home 上另起私有服务器并发访问同一数据库是否安全标为`待探针`。
- 隐藏的权限绕过参数（`--yolo`、`--dangerously-skip-permissions`）AgentRepo **绝不**传递。

### 8. 状态包、恢复与凭据排除

- **导出状态包**：内容为 `opencode session export <id>` 输出的原始 JSON（**不传 `--sanitize`**，脱敏会破坏恢复）与清单。
- **恢复**：在目标 home 中执行 `opencode session import <file> --directory <targetCWD>`（`packages/cli/src/commands/handlers/session/import.ts`）。若服务端返回 409（CLI 输出 `Session already exists`），**绝不覆盖**：目标会话的导出内容与状态包一致时视为同一次恢复的重试，按已恢复处理；不一致时由恢复计划器（`PlanRestore`）作为“目标已存在”显式阻断并上报。一致性的比较口径`待探针`。
- **路径重写**：`cwd` 迁移动作由 `import --directory` 完成；工具输出中的嵌套绝对路径不做启发式重写（沿用 ADR-0001 政策）。
- **凭据排除**：`session export` 按设计不包含 provider 凭据；仍明文约定数据目录下的 `auth.json` 等凭据形状文件绝不进入状态包。

### 9. 认证就绪探针

- 只读执行 `opencode auth list --format json`（`packages/cli/src/commands/handlers/auth/list.ts`），至少存在一个 `connections` 非空的 integration 时判为就绪。
- 绝不读取凭据文件，也绝不调用会输出密钥的 `opencode auth export`。
- 输出 JSON 的精确结构及无后台服务时（配合 `--standalone`）的退出行为：`待探针`。

### 10. 跨 Agent 交接（ADR-0006 适配）

- **源端摘要回合**：将源码切点恢复至隔离 home，随后执行 `opencode run --standalone --session <id> --format json <摘要 skill>`；绝不传递 `--yolo`、`--dangerously-skip-permissions` 等越权参数。只读约束由摘要 skill 与 `--agent`/权限选择共同保障，具体只读 agent 或权限参数选择`待探针`。
- **目标端创建**：在目标 home（非隔离）执行 `opencode run --standalone --session <预分配 id> --format json <注入消息>`，使创建重试复用同一会话 ID；首轮结束后使用原生查询校验注入消息落盘（具体输出解析与恢复校验`待探针`）。

### 11. 平台矩阵

| 平台 | 状态 | 说明 |
| --- | --- | --- |
| Windows | 待实测 | 数据库内路径归一化为正斜杠，恢复与 `--standalone` 行为待验证。 |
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
- `opencode.db` 与后台服务的升级变化全部由 CLI 门面吸收，代价是发现与派生导出依赖进程调用开销，未完成真机探针前状态导出/恢复保持硬阻断。
- 活动态可由派生 transcript 推算；是否结合 `experimental.session.log` 中的 `busy`/`idle` 事件（`packages/cli` 未见进程级 hook 参数）属于`待探针`。

## 版本升级复测清单

锁定或升级 `opencode` 支持版本区间前，逐项完成：

1. 在源设备与目标设备确认 `opencode --version`、`opencode debug paths` 与 `opencode auth list --format json`（含 `--standalone`）的输出结构未变。
2. 验证默认 home 下查询对共享后台服务的影响，决定默认 home 发现是否加 `--standalone`。
3. 跑通 `session list`（`parentID=null`）、`session export`、`session import --directory`（含 409 冲突阻断）与非交互恢复续聊的真实探针。
4. 验证 `opencode run --standalone --format json` 的只读摘要 agent/权限参数与目标端预分配 `--session` 创建幂等性。
5. 在 Windows 与 Linux 完成上述实测后，更新本 ADR 的版本区间、平台矩阵与 `待探针` 项，并在代码登记后运行全套单元测试。
