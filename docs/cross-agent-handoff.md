# 跨 Agent 会话交接

状态：设计完成，待实施。配套决策见 [ADR-0006](adr/0006-cross-agent-handoff.md)。本文描述流程、数据与接口；实现时以 ADR 的决策为准。

## 范围

首版只支持 Hub 模式下已绑定 Lineage 的受管会话，方向为 Claude → Codex。目标设备可以与源设备相同。local 模式、反向方向与更多 Agent 组合不在首版范围内。

跨 Agent 交接不迁移原生状态，也不复用同 Agent Handoff 的 `executions` 状态机。它产生一条新的 Lineage，并通过 `Parent.Kind = handoff` 记录来源。

## 模块划分

- `internal/handoff`：纯状态机、记录类型、摘要结构校验与失败码。状态转换写成 `Decide*` 纯函数，输入显式，返回新状态与 effects；不打开存储。
- `internal/handoffengine`：设备侧编排。源端负责预检、停止、隔离快照与摘要运行；目标端负责 app-server 创建、可恢复性验证与 copy 上报。所有外部能力经 consumer-side ports 注入。
- `internal/app`：组合根。注入停止、摘要运行、目标创建、存储与 Hub 上报；只有 `app` 导入 `handoffengine`。
- `storage/sqlite` 与 `lineage`：保存 `handoffs` 记录、目标 Lineage 与绑定事实；`handoff` 不另建写权威。

`handoffengine` 不导入 `runnerengine` 或 `checkpointengine`；同 Agent Handoff 的停止与上报复用以 port 形式注入。实现时在 `internal/architecture/tests_test.go` 增加依赖规则。

## 状态机

| 状态 | 进入条件 | 退出 |
| --- | --- | --- |
| `requested` | 管理员提交 `sourceLineageId`、目标设备、目标 cwd、目标 Agent | 预检开始；或校验失败 → `failed` |
| `preflighting` | 源会话受管且当前没有活动交接；目标设备在线、目标 Agent 可用、目标工作区同仓库同提交且干净 | 预检通过 → `stopping`；失败 → `failed(preflight_failed)` |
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
2. **预检**：源 Runner 检查源工作区同仓库、同提交、干净，且当前没有未确认输入；目标 Runner 检查目标设备在线、目标 Agent 已安装、已登录、支持 app-server `thread/start`，目标工作区同仓库、同提交、干净。任何失败都在停止之前返回 `preflight_failed`。
3. **停止源会话**：复用 #25 的停止流程。只有停止证明（输入关闭、进程树归零）、历史 ACK 与最终历史 head 都就绪才继续。源 Runner 随后把原生 home 复制到本机隔离快照，记录 `cutId` 与 adapter 版本；快照不上传 Hub，也不进入 CAS。
4. **生成摘要**：源 Runner 在隔离 home 中非交互恢复源会话，注入内嵌的 summary skill 与运行提示；源工作区只读。运行超时、无输出或缺少固定标题即失败。成功后源 Runner 脱敏并把摘要正文上传 Hub CAS，上报哈希、字节数、token 估算、skill 版本、脱敏条目数与规则版本。
5. **确认**：Hub 校验六个标题存在且顺序正确，记录 `summary_ready`。管理员在面板查看摘要全文与脱敏条目数，可重新生成、取消或确认。
6. **创建目标会话**：确认后 Hub 建立目标 Lineage（`Agent` = 目标 Agent，标题带“（Claude → Codex）”后缀，`Parent.Kind = handoff`，`Parent.Head` = 源码切点）。目标 Runner 下载摘要，通过 app-server `thread/start` 创建会话，把注入消息作为第一条用户消息；创建运行使用只读沙箱与禁止审批，保证即使模型尝试行动也无法改文件。等待“仅确认收到”的首轮结束后，用 `thread/resume` 验证注入消息在历史中。若首轮未在超时内完成但 `thread/resume` 能看到注入消息，仍按可恢复处理并绑定，避免留下无人认领的 thread；只有注入消息缺失才算 `target_create_failed`。
7. **绑定**：目标 Runner 上报 native key 与 copy；Hub 把 copy 绑定到目标 Lineage，导入含注入消息的首批历史并写 `HistoryHead`，标记 `ready`。用户在目标设备执行 `codex resume <id>` 继续工作。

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

所有动作按 `handoffId` 幂等；重复上报返回已提交结果，不重复执行副作用。进度沿用现有会话/执行进度通道，UI 轮询或订阅现有事件，不新增流式协议。

## 失败与重试

| 失败码 | 含义 | 重试规则 |
| --- | --- | --- |
| `preflight_failed` | 目标或源预检不通过 | 修正后重试预检；源未停止 |
| `stop_failed` | 停止证明不完整或源端异常 | 按 #25 停止规则重试；不可证明时保持锁定 |
| `summarize_timeout` | 摘要运行超时 | 用同一源码切点重试 |
| `summarize_invalid` | 无输出或六段结构不合规 | 用同一源码切点重试或重新生成 |
| `target_unavailable` | 目标设备/Agent 在创建时不可用 | 重新预检后重试，未创建会话 |
| `target_create_failed` | app-server 创建或可恢复性验证失败 | 仅证明未启动进程时重试 |
| `target_bind_failed` | 原生会话已创建但绑定/历史导入失败 | 用同一 native key 重试绑定，不重新创建 |

`summary_ready` 后重新生成使用同一源码切点，替换摘要并把尝试次数加一；旧摘要保留在 CAS。目标会话一旦创建不可重建，只能 resume。

## 安全与审计

- 发起、确认、取消、重新生成、重试均要求 Hub 管理员。
- 摘要正文仅管理员与目标设备 Runner 可见；进度跟随会话可见性。
- 摘要离开源设备前，复用 `checkpointengine/redact.go` 的规则并叠加源 Agent 进程环境变量值脱敏；记录规则版本与条目数。Hub 落库前再校验一次。
- 每次阶段转换写审计事件：操作者、设备、from/to、失败码、摘要哈希、交接 ID。

## 验收

自动化测试使用隔离工作区、SQLite/CAS、真实 Hub/Runner 与假 Agent，覆盖：

- 状态机每次转换、取消边界与重试规则；
- 预检失败不停止源会话；
- 摘要结构校验、超时与重新生成；
- 目标创建不可恢复时 `target_create_failed`、绑定失败重试不产生第二个原生会话；
- `Parent.Kind = handoff` 不出现在分支列表；
- 同一源会话的活动交接互斥。

真实 Agent 验收：

1. 在 Claude 会话完成一段工作并提交、保持工作区干净。
2. 从会话面板发起交接，确认源会话停止且摘要六段完整。
3. 确认摘要后，目标设备上 `codex resume <id>` 能看到注入消息与 provenance，并能继续对话。
4. 源会话仍可 `claude --resume <id>` 继续，不被锁定。
