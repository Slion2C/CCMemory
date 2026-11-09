# 跨 Agent 会话交接

状态：M1.x 已实现（#74–#80），#81 补齐失败重试、审计与生命周期；统一的 source/target Agent 适配器已支持 Claude ↔ Codex 双向。配套决策见 [ADR-0006](adr/0006-cross-agent-handoff.md)。本文描述流程、数据与接口；实现时以 ADR 的决策为准。

## 范围

仅支持 Hub 模式下已绑定 Lineage 的受管会话，源与目标 Agent 必须不同（当前支持 Claude ↔ Codex 两个方向）。目标设备可以与源设备相同。local 模式与更多 Agent 组合不在当前范围内；新增 Agent 通过 source/target 适配器扩展。

跨 Agent 交接不迁移原生状态，也不复用同 Agent Handoff 的 `executions` 状态机。它产生一条新的 Lineage，并通过 `Parent.Kind = handoff` 记录来源。

## 实现状态与运行条件

已实现：

- Hub 管理端创建、查询、确认、取消、重试、重新生成与摘要预览；
- 源设备预检、停止证明、本地原生切点、隔离摘要运行与摘要上传；
- 目标设备经 target adapter 创建会话，用该 Agent 的原生恢复机制验证注入消息、绑定 copy 并导入首批历史；
- 失败码与可重试性、创建证据、事件审计、Lineage 删除级联清理与本地切点清理。

运行模式与参数（`cmd/agentrepo`）：

- Hub：`agentrepo hub --data-dir <dir> --admin-password <pw> [--public-origin <url>]`。摘要 CAS 位于 `<data-dir>/hub/handoff-summaries/`。
- Runner：`agentrepo runner --hub <url> --pair-token <arp_...>`（或已保存的设备令牌）。用 `--codex-bin` / `--claude-bin` 指向真实可执行文件或 npm 包装脚本；用 `--codex-home` / `--claude-home` 指定原生目录。
- 源设备与目标设备都需要各自 Agent 的可执行文件；版本由 source/target 适配器锁定：
  - Claude：`2.1.296`（含）至 `2.2.0`（不含）。源摘要使用隔离 home + `--resume --print`；目标创建使用 `claude -p --output-format json`，注入消息经 stdin 传入（不放进 argv），解析 `session_id` 并用原生 transcript 校验注入消息。
  - Codex：`0.163.0`（含）至 `0.167.0`（不含）。源摘要使用 `thread/resume` + `turn/start`；目标创建使用 app-server `thread/start`、`turn/start`、`thread/resume`、`thread/turns/list`。
  超出范围时预检失败为 `preflight_failed`，创建阶段失败为 `target_unavailable`。

超时与输出上限：

- 摘要运行：单次 15 分钟（`handoffSummaryTimeout`）；输出最多 8 MiB（与 `handoff.MaxSummaryBytes` 一致），超过即 `summarize_invalid`；无输出同样是 `summarize_invalid`；超时为 `summarize_timeout`。
- 目标首轮：Codex 默认 90 秒（app-server `TurnTimeout`），超时后仍以新进程 `thread/resume` 的持久化历史判定；Claude 默认 5 分钟（`claudeTargetTimeout`），超时后仍解析已输出的 `session_id`，stdout 为空时扫描目标 home 中本次新建、cwd 匹配且首条真实用户消息等于注入消息的 transcript。找到原生会话即可上报绑定；只有无法证明线程身份时才记录为 `target_create_failed` 且证据为 `unknown`。
- 目标会话一旦创建不可重建：失败上报带线程身份时，Hub 记录身份并只允许重试绑定，禁止再次 `thread/start` 或 `claude -p`。本地回执（`<data-dir>/handoff-targets/<handoffId>-<attempt>.json`）会在上报丢失时跨 attempt 复用；只有 Hub 接受且真正记录了线程身份的上报才会清除回执。
- 所有阶段在 Hub 侧保持人工或设备驱动的幂等重试，没有自动过期。

已知限制：

- 仅 Hub 模式；源与目标 Agent 必须不同，且必须在同一仓库、同一代码树且工作区干净。
- 摘要运行依赖源设备对应 Agent 的登录态；摘要超时不会用截断历史兜底。
- 目标首轮在目标设备未登录时可能超时；只要 Codex `thread/resume` 或 Claude 原生 transcript 能看到注入消息仍按成功绑定，否则失败。
- Codex `thread/start` 已产生响应丢失且没有线程 ID，或 Claude 超时后既无 `session_id` 也扫描不到本次新建的 transcript 时，只能判定为 `unknown` 并永久锁定该交接；这是为避免创建第二个原生会话的保守取舍。
- 不自动清理可重试失败或 `summary_ready` 的本地切点；它们会一直保留到重试成功、取消或不可重试失败。

## 模块划分

- `internal/handoff`：纯状态机、记录类型、摘要结构校验与失败码。状态转换写成 `Decide*` 纯函数，输入显式，返回新状态与 effects；不打开存储。
- `internal/handoffhub`：Hub 侧用例。管理员创建/取消/确认/重试/重新生成/预览摘要，设备侧预检、停止、摘要、目标上报与作用域读取；记录、源会话解析、摘要 CAS 与目标谱系创建/绑定全部经 app 注入的端口。
- `internal/handoffengine`：设备侧编排。源端负责预检、停止、隔离快照与摘要运行；目标端负责经 target adapter 创建会话（Codex 走 app-server，Claude 走 `claude -p --output-format json`）、可恢复性验证与 copy 上报。所有外部能力经 consumer-side ports 注入。
- `internal/app`：组合根。注入停止、摘要运行、目标创建、存储与 Hub 上报；只有 `app` 导入 `handoffengine` 与 `handoffadapter`。
- `internal/handoffadapter`：设备侧 Agent 适配模块。共享管线负责回执先行、切点恢复、注入校验、错误分级、脱敏上传与本地 cut/receipt 制品；每个 Agent 只实现 `SourceNative` / `TargetNative` seam。`Registry` 按记录的源/目标 Agent 分发；新增 Agent 只增加适配器，不改状态机、Hub 资源或 lineage 关系模型。
- `storage/sqlite` 与 `lineage`：保存 `handoffs` 记录、目标 Lineage 与绑定事实；`handoff` 与 `handoffhub` 不另建写权威。

`handoffengine` 不导入 `runnerengine` 或 `checkpointengine`；同 Agent Handoff 的停止与上报复用以 port 形式注入。`handoffhub` 与 `handoffengine` 互不导入，也不得引用 `app`、`storage/*`、`transport/*` 或 `agents/*`；规则由 `internal/architecture/tests_test.go` 强制。

## 状态机

| 状态 | 进入条件 | 退出 |
| --- | --- | --- |
| `requested` | 管理员提交 `sourceLineageId`、目标设备、目标 cwd、目标 Agent | 预检开始；或校验失败 → `failed` |
| `preflighting` | 源会话受管且当前没有活动交接；目标设备在线、目标 Agent 可用、目标工作区同仓库同代码树且干净 | 预检通过 → `stopping`；失败 → `failed(preflight_failed)` |
| `stopping` | 预检通过 | 停止证明、最终历史 head、本机原生快照就绪 → `summarizing`；失败 → `failed(stop_failed)` |
| `summarizing` | 源码切点固定 | 摘要通过结构校验 → `summary_ready`；超时/无输出/结构不合规 → `failed(summarize_*)` |
| `summary_ready` | 摘要已存 CAS | 管理员确认 → `target_creating`；重新生成；取消 → `cancelled` |
| `target_creating` | 管理员确认，目标 Lineage 已建立 | 目标会话创建、可恢复性验证、copy 绑定、历史导入完成 → `ready`；失败 → `failed(target_*)` |
| `ready` | 目标会话可由用户 resume | 终态 |
| `failed` | 任一阶段失败 | 按失败码决定是否可重试 |
| `cancelled` | 管理员在 `summary_ready` 及之前取消 | 终态 |

`target_creating` 起不可取消。取消不回滚已经发生的停止；源会话保持原样，可继续 resume。

同一源 Lineage 同时只允许一个活动交接；交接进入终态后，下一次交接从新的源码切点开始。

## 流程

1. **创建请求**：管理员在会话面板选择目标设备、绝对 cwd 与目标 Agent。Hub 校验源会话已绑定 Lineage、没有活动交接，写入 `handoffs` 记录。
2. **预检**：源 Runner 检查源工作区同仓库、同代码树、干净，且当前没有未确认输入；目标 Runner 检查目标设备在线、目标 Agent 已安装、已登录，且对应 target adapter 可用（Codex 的 app-server 协议/版本受支持，Claude 支持从 stdin 读取提示的 `-p --output-format json`），目标工作区同仓库、同代码树、干净。任何失败都在停止之前返回 `preflight_failed`。
3. **停止源会话**：复用 #25 的停止流程。只有停止证明（输入关闭、进程树归零）、历史 ACK 与最终历史 head 都就绪才继续。源 Runner 随后把原生 home 复制到本机隔离快照，记录 `cutId` 与 adapter 版本；快照不上传 Hub，也不进入 CAS。
4. **生成摘要**：源 Runner 在隔离 home 中非交互恢复源会话，注入内嵌的 summary skill 与运行提示；源工作区只读。运行超时、无输出或缺少固定标题即失败。成功后源 Runner 脱敏并把摘要正文上传 Hub CAS，上报哈希、字节数、token 估算、skill 版本、脱敏条目数与规则版本。
5. **确认**：Hub 校验六个标题存在且顺序正确，记录 `summary_ready`。管理员在面板查看摘要全文与脱敏条目数，可重新生成、取消或确认。
6. **创建目标会话**：确认后 Hub 建立目标 Lineage（`Agent` = 目标 Agent，标题带 `（<Source> → <Target>）` 后缀，`Parent.Kind = handoff`，`Parent.Head` = 源码切点）。目标 Runner 下载摘要，通过目标 Agent 的 target adapter 创建会话，把注入消息作为第一条用户消息；创建运行使用只读沙箱或等价的只读模式，保证即使模型尝试行动也无法改文件。Codex 走 app-server `thread/start`，首轮结束后用新进程 `thread/resume` 验证；Claude 走 `claude -p --output-format json`，注入消息经 stdin 传入，解析 `session_id` 并用原生 transcript 校验注入消息。已有线程身份但无法读取或校验时按 `target_bind_failed` 重试绑定；没有可证明的线程身份才按创建失败处理，其中能证明未启动为 `not_started`，无法证明为 `unknown`。
7. **绑定**：目标 Runner 上报 native key 与 copy；Hub 把 copy 绑定到目标 Lineage，导入含注入消息的首批历史并写 `HistoryHead`，标记 `ready`。用户在目标设备执行 `codex resume <id>` 或 `claude --resume <id>` 继续工作。

## 数据模型

`handoffs` 记录：

- `id`、`status`、`failureCode`、`failureMessage`、`attempt`
- `sourceLineageId`、`sourceAgent`、`sourceDeviceId`、`sourceCopyId`
- `cutId`、`sourceHead`、`sourceAdapterVersion`
- `targetLineageId`、`targetAgent`、`targetDeviceId`、`targetCwd`
- `summarySha256`、`summaryBytes`、`summaryTokensEstimated`
- `skillVersion`、`redactionRuleVersion`、`redactionCount`
- `createdAt`、`updatedAt`、`readyAt`

摘要正文存 CAS。记录与对象随源或目标 Lineage 删除而级联清理，不设自动过期。

`Parent` 增加 `Kind` 字段：

- `fork`：现有检查点分支，`CheckpointID` 必填；
- `handoff`：跨 Agent 交接，`CheckpointID` 为空，`Head` 为源码切点。

分支列表、项目排序与“会话数量”统计必须按 `Kind` 过滤，交接不得显示为检查点分支。

## 摘要 skill 契约

skill 文档随二进制内嵌，版本取内容哈希。开发期允许本地覆盖，但记录始终写实际使用的哈希。

行为约束：

- 只输出摘要，不继续执行任务，不修改任何文件；
- 文件片段必须来自会话历史或对源工作区的只读读取；
- 不确定的信息显式标注“不确定”；
- 不输出模型无法从会话或工作区验证的猜测；
- 除摘要正文外不输出任何前言、后记或解释。

输出结构固定为六个二级标题，顺序不可变：

1. `## 主要请求和意图`
2. `## 当前工作涉及的文件和代码片段`
3. `## 所有用户消息`
4. `## 待办任务`
5. `## 正在的工作`
6. `## 下一步建议`

各段要求：

- **主要请求和意图**：用户要达成的目标、约束、验收条件。
- **当前工作涉及的文件和代码片段**：路径加关键片段；片段可来自历史或只读读取。
- **所有用户消息**：按时间顺序逐条保留原文，不截断、不概括。
- **待办任务**：区分用户明确要求与模型推断，推断项标注“推断”。
- **正在的工作**：切点时刻已完成与未完成的状态。
- **下一步建议**：具体动作、风险与需要用户决策的点。

软目标约 8k tokens，只影响其他段落的详略；用户消息不因软目标被截断。平台记录实际字节数与 token 估算值，不设硬上限。

平台在摘要运行结束后从隔离恢复的源快照中提取全部用户消息，要求每一条原文都出现在「所有用户消息」段；缺失、截断或改写按 `summarize_invalid` 处理。该检查只针对用户消息原文，不判断模型是否真的遵守了“仅确认收到”的意图。

## 注入消息

目标会话的第一条可见用户消息由三部分组成：

- 摘要正文；
- provenance 尾块，由平台追加：

```text
---
交接来源
源会话：<title>（<sourceLineageId>）
源 Agent：<sourceAgent>
源设备：<deviceId>
源码切点：<sourceHead 短哈希> / <cutId>
交接 ID：<handoffId>
摘要技能：handoff-summary@<skillVersion 前 12 位>
脱敏：<redactionCount> 处
---
```

- 行为指令：`这是从另一个 Agent 会话交接来的摘要。请仅回复“已收到”，不要执行任何任务、不要修改任何文件，等待用户后续指令。`

provenance 必须可见并随消息保存，使目标会话被复制或导出后仍能自解释。

## 接口

以下为 Hub 管理员资源，认证与 #25 管理员操作一致：

- `POST /api/hub/handoffs`：创建交接。
- `GET /api/hub/handoffs/{id}`：状态、失败信息与摘要预览。
- `GET /api/hub/handoffs?sourceLineageId=...`：按源会话查询。
- `POST /api/hub/handoffs/{id}`：`confirm`、`cancel`、`retry`、`regenerate`。

Runner 使用设备 token：

- `GET /api/hub/handoffs/assigned`：拉取本设备待执行的阶段任务。
- `POST /api/hub/handoffs/{id}`：`preflight_report`、`stop_report`、`summary_report`、`target_report`。
- `GET /api/hub/handoffs/{id}/summary`：仅目标设备 Runner 与管理员可读。
- `GET /api/hub/handoffs/{id}/status`：源/目标设备读取自己持有的交接状态，用于本地切点清理；管理员不能使用该路径，设备也不能读取其他设备的交接。

所有动作按 `handoffId` 幂等；重复上报返回已提交结果，不重复执行副作用。进度沿用现有会话/执行进度通道，UI 轮询或订阅现有事件，不新增流式协议。

## 失败与重试

| 失败码 | 含义 | 重试规则 | 面板按钮 |
| --- | --- | --- | --- |
| `preflight_failed` | 目标或源预检不通过 | 重新预检；源未停止 | 重新预检 |
| `stop_failed` | 停止证明不完整或源端异常 | 按 #25 停止规则重试；不可证明时保持锁定 | 重试停止源会话 |
| `summarize_timeout` | 摘要运行超时 | 用同一 `CutID` 重试或重新生成 | 用同一源码切点重试摘要 |
| `summarize_invalid` | 无输出、超限或六段结构不合规 | 用同一 `CutID` 重试或重新生成 | 用同一源码切点重试摘要 |
| `target_unavailable` | 目标设备/Agent 在创建时不可用 | 重新预检后重试，未创建会话 | 重新预检后重试 |
| `target_create_failed` | target adapter 创建或可恢复性验证失败（Codex 为 app-server，Claude 为 `claude -p --output-format json`） | 见下表的创建证据规则 | 按证据显示绑定或创建 |
| `target_bind_failed` | 原生会话已创建但绑定/历史导入失败 | 用同一 native key/thread 重试绑定，不重新创建 | 用同一原生会话重试绑定 |

`target_create_failed` 必须携带目标设备能证明的创建证据（记录字段 `targetCreateProof`）：

| 证据 | 含义 | 重试行为 |
| --- | --- | --- |
| `not_started` | 失败发生在目标 CLI/app-server 成功启动原生会话之前（Codex 为 `thread/start` 之前，Claude 为 `claude -p` 未能启动），可证明没有进程/thread | 允许重新创建目标会话 |
| `thread_exists` | 适配器已获得线程身份（Codex app-server 返回的 thread，或 Claude 已打印/扫描到的 `session_id`），原生会话已存在 | 只允许用同一 `threadId` 读取历史并绑定，禁止第二次创建 |
| `unknown` / 空 | 无法证明是否已启动（例如 Codex `thread/start` 响应丢失且没有线程 ID；Claude 超时后既无 `session_id` 也扫描不到本次 transcript） | 保持锁定，`retry` 明确返回 `ErrNotRetryable`，面板不提供创建按钮 |

`summary_ready` 后重新生成使用同一源码切点，替换摘要并把尝试次数加一；旧摘要保留在 CAS。目标会话一旦创建不可重建，只能 resume。所有重试判断集中在 `handoff.RetryPlan`，Hub 与面板使用同一套规则和文案。

## 安全与审计

- 发起、确认、取消、重新生成、重试均要求 Hub 管理员。
- 摘要正文仅管理员与目标设备 Runner 可见；进度跟随会话可见性。
- 摘要离开源设备前，复用 `checkpointengine/redact.go` 的规则并叠加源 Agent 进程环境变量值脱敏；记录规则版本与条目数。Hub 落库前再校验一次。
- 每次阶段转换写审计事件：操作者、设备、from/to、失败码、摘要哈希、交接 ID；记录变更与事件在同一事务提交。
- 覆盖的动作：`created`、`preflight_report`、`stop_report`、`summary_report`、`regenerated`、`confirmed`、`target_report`、`retried`、`cancelled`。失败、绑定失败与 `ready` 都由对应阶段的 `*_report` 事件记录（`to_status = failed|ready`），重复上报同一结果不重复写事件。
- `handoff_events` 没有指向 `handoffs` 的外键（`action` 外键只指向动作查找表），删除 Lineage 级联删除 `handoffs` 记录后审计事件仍保留；这是刻意的审计保留策略，不随记录删除。

## 数据生命周期

- 删除源或目标 Lineage 时，`handoffs` 通过外键级联删除。删除事务在级联前收集该 Lineage 拥有的 `summary_sha256`，提交后由 `handoffSummaryCleaner` 检查是否仍有其他交接引用该哈希，再删除 CAS 正文；内容寻址去重时不会误删共享正文。`Parent.Kind = handoff` 的子 Lineage 不是检查点分支，不阻止删除源 Lineage；目标 Lineage 继续作为独立会话存在，只有 `Parent.Kind = fork` 的子分支仍按原规则拒绝级联。
- 审计事件不级联删除，保留用于追溯。
- 源设备本地快照 `<data-dir>/handoff-cuts/<handoffId>-<attempt>/`：`ready`、`cancelled`、`handoff` 记录已删除或失败不可重试后清理；可重试的 `failed` 与 `summary_ready` 保留，因为重试/重新生成仍使用同一 `CutID`。`summary_ready` 不会因用户离开而超时。
- 同一源 Lineage 同时只允许一个活动交接；由 SQLite 部分唯一索引和 Hub 服务共同保证，冲突返回 `ErrActiveConflict`。

## 验收

自动化测试使用隔离工作区、SQLite/CAS、真实 Hub/Runner 与假 Agent，覆盖：

- 状态机每次转换、取消边界与重试规则；
- 预检失败不停止源会话；
- 摘要结构校验（忽略正文中以 `##` 开头的未知标题）、用户消息原文校验、超时与重新生成；
- Hub 落库前重新应用脱敏规则并拒绝仍含敏感内容的摘要，记录 Hub 侧规则版本与条目数；
- 源/目标 Agent 必须是不同且受支持的 Agent；未知 Agent 或同 Agent 在创建时拒绝；
- 目标创建不可恢复时 `target_create_failed`、绑定失败重试不产生第二个原生会话；
- 目标创建失败的有 thread / 无 thread / 无证据三种证据，及其对应重试路径；
- 每个阶段转换（含失败、重试、取消、重新生成、绑定、ready）都有审计事件；
- 删除源或目标 Lineage 级联删除交接记录、保留审计事件并清理未共享的摘要正文；
- `Parent.Kind = handoff` 不出现在分支列表；
- 同一源会话的活动交接互斥。

## 真实 Agent 验收记录

见文末“真实验收结果”。自动化测试使用隔离数据目录、SQLite/CAS 与假 Agent；真实 Agent 验收需要本机已登录的 Claude 与 Codex。

真实 Agent 验收（每个方向至少一次）：

1. 在源会话完成一段工作并提交、保持工作区干净。
2. 从会话面板发起交接，确认源会话停止且摘要六段完整。
3. 确认摘要后，目标设备上能看到注入消息与 provenance，并能继续对话：
   - Claude → Codex：`codex resume <id>`；
   - Codex → Claude：`claude --resume <id>`。
4. 源会话仍可 resume，不被锁定。

## 真实验收结果（2026-11-08）

环境：Windows 11；`codex-cli 0.166.0`；全局 npm 包 `@anthropic-ai/claude-code 2.0.34`（默认 PATH 中没有 `claude` shim，需设置 `CLAUDE_CODE_GIT_BASH_PATH=D:\Git\bin\bash.exe` 才能启动）。

已验证：

- `codex login status` 输出 `Logged in using ChatGPT`。
- 真实 app-server 能力探测：`version=0.166.0 platform=windows`，方法包含 `thread/start`、`turn/start`、`thread/resume`、`thread/turns/list`，处于支持范围 `0.163.0`（含）至 `0.167.0`（不含）。目标预检现在先调用同一 `Probe`，协议/版本不支持会在停止源会话之前失败。
- 真实目标创建：`AGENTREPO_REAL_CODEX_APP_SERVER=1` 下创建了原生 thread，`thread/resume` 在全新 app-server 进程中确认了注入消息与持久化 rollout；隔离 `CODEX_HOME` 未登录导致首轮 8 秒超时（`turnStatus=timeout`），按设计走可恢复路径而非创建失败。交接记录保存 `targetTurnStatus` 与 `targetRecovered`，Hub 再从目标上报的历史中核对第一条用户消息就是注入消息。
- 复现命令（本机已安装处于支持范围的 Codex）：

  ```text
  AGENTREPO_REAL_CODEX_APP_SERVER=1 go test ./internal/agents/codex/appserver -run TestRealCodexAppServerCreate -v
  ```

  测试使用临时 `CODEX_HOME`，不读取用户凭据；未登录时按可恢复超时记录，不向真实模型提交任务。

2026-11-09 手工环境补充：

- 使用 VSCode 扩展内置的 Claude `2.1.314` 与 Codex `0.166.0` 完成了真实 Claude → Codex 交接：源会话停止、摘要六段（3224 字节）、管理员确认、目标 Lineage `lin-ho-4ed1ed4d7c9e3022cb92a9346c4c4f31`、目标线程 `01a1bbd4-8679-78b2-8d78-e95007b681d6`，状态 `ready`。
- 源会话在 `summary_ready` 后恢复并推进了历史；确认仍以冻结的源码切点成功，没有被当前历史头阻塞。
- 目标 rollout 已存在且可由 `codex resume` 打开；本次未在目标会话里继续对话。
- Codex → Claude 的适配器（Codex 源摘要、Claude 目标创建）已实现并通过假 Agent 测试，尚未做真实登录态验收。

未完成与阻塞：

- 默认 PATH 中的 Claude CLI 曾为 `2.0.34`，低于适配器支持的 `2.1.296`（含）至 `2.2.0`（不含）；需显式使用符合范围的二进制（如 VSCode 扩展内置的 `2.1.314`）。
- Codex → Claude 的真实摘要/目标创建尚未验收。

复现完整验收所需条件：

1. 源设备安装源 Agent 的符合范围版本并登录：Claude `2.1.296`（含）至 `2.2.0`（不含）或 Codex `0.163.0`（含）至 `0.167.0`（不含）；同一仓库工作区干净且已提交。
2. 目标设备安装目标 Agent 的符合范围版本并登录；Codex 需要 app-server，Claude 需要支持从 stdin 读取提示的 `-p --output-format json`。
3. 启动 Hub（`agentrepo hub --data-dir ... --admin-password ...`）与源/目标 Runner（`--hub`、`--pair-token` 或设备令牌），把源会话登记为受管 Lineage。
4. 按面板流程发起交接，确认源会话停止且摘要六段完整；确认后目标设备能打开注入会话：
   - Claude → Codex：`codex resume <thread>`；
   - Codex → Claude：`claude --resume <session>`。
   源会话仍可 resume。

尚未验证：Codex → Claude 的真实源摘要与 Claude 目标创建、真实摘要质量与脱敏条目数、跨物理设备配对。

代码一致性按源预检上报的 Git tree SHA 比较，允许系统快照提交与源 HEAD 不同；缺少 tree SHA 的旧记录仍回退到提交一致检查，重新预检后可取得新证据。工作区干净要求保持不变。
