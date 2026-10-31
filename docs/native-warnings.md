# 原生记录告警分类（#14）

扫描（`POST /api/refresh` / `GET /api/sessions` 触发的目录扫描）与历史读取
（`GET /api/sessions/{key}/history`）共用同一套告警分类。每个告警都有稳定的
`kind`（机器可读，见响应中的 `warningDetails`）与中文消息（`warnings`）。

单条坏记录只产生告警，不会中断请求，也不会隐藏同一目录里其他可读会话；
原生 JSONL 始终只读，测试会在扫描、刷新、列表和历史读取前后校验字节不变与
目录列表不变（无 sidecar 文件）。

## 分类

| kind | 触发条件 | 行为 | 中文消息示例 |
| --- | --- | --- | --- |
| `corrupt` | 无法解析的 JSON 行，或记录结构损坏（如 `payload` 不是对象） | 跳过该行，其余记录继续解析 | `第 3 行起出现损坏数据，无法解析（共 2 条），已跳过` |
| `truncated` | 以换行结束但 JSON 被截断（原生写入进程中途退出） | 跳过该行并告警；文件末尾未换行的记录视为写入中，静默忽略 | `第 4 行起出现截断的未完成记录，无法解析（共 1 条），已跳过` |
| `unsupported` | 语法有效、但本版本不认识的记录类型、事件类型或内容块类型 | 跳过该条内容并告警 | `第 5 行起出现暂不支持的内容（记录类型 "future-record"），已跳过（共 1 条）` |
| `oversized` | 单条记录超过历史读取窗口（2 MiB） | 跳过该记录，游标仍向前移动；页面不重复、不丢其他记录 | `有 1 条记录超过 2 MiB，已跳过；请在原生 Agent 中查看完整内容` |
| `invalid_id` | 原生会话 ID 不是 UUID，或记录里没有会话 ID | 不纳入目录，文件保持原样 | `原生会话 ID "not-a-uuid" 不是 UUID，已跳过` |
| `unsupported_agent` | 配置了本版本没有适配器的 Agent | 跳过该原生目录 | `不支持的 Agent "mystery"，已跳过其原生目录` |

聚合规则：同一文件（扫描）或同一页（历史）内按 `kind` 汇总，只保留首次出现的
位置和总数；`unsupported` 最多列出 5 个不同对象，其余用“等 N 种”概括。
因此一个含数百条坏行的文件只会产生少量告警。

## 已知但不展示的记录

以下记录类型会被识别并静默跳过，不产生 `unsupported` 告警：

- Codex：`session_meta`、`response_item`、`event_msg`、`turn_context`、
  `token_usage_record`、`world_state`、`compacted`、
  `inter_agent_communication_metadata`、`retained_context`，以及较新版本用于
  内部记录的 `security_risk_score`、`realtime_item`、`replacement_history`、
  `replacement_history_metadata`、`guardian_history`、`guardian_metadata`、
  `mcp_resource_origins`、`resume_metadata`、`trigger_turn`、
  `user_instructions`、`assistant_context`。
- Claude：`user`、`assistant`、`system`、`summary`、`custom-title`、`ai-title`、
  `queue-operation`、`attachment`、`api-request`、`api-request-blob`、
  `api-request-shape`、`atis-latch`、`isolation-latch`、`last-prompt`、`mode`、
  `memory-mode`、`file-history-snapshot`、`file-history-delta`、
  `attribution-snapshot`、`history-suppression`、`tools-used`、`cost-state`、
  `started`、`result`、`launched`、`compact_boundary`，以及 `agent-name`、
  `agent-color`、`agent-setting`、`pr-link`、`worktree-state`、
  `content-replacement`、`fork-context-ref`、`observer-ref` 等元数据记录；
  `isSidechain` 标记与其回合同样会被识别并排除。

## 有意不支持的内容

- 子代理记录（Codex `source.subagent`、Claude 的 `subagents/` 与 `isSidechain`）
  不进入目录，这是产品边界，不是告警。
- 非 JSONL 文件、Claude 深层子目录（如 `memory/`）不扫描。
- 首条记录超过扫描窗口（256 KiB）时无法读取会话身份，会同时给出 `oversized`
  与 `invalid_id` 告警，文件保持原样且不纳入目录。
- 超大记录（> 2 MiB）在历史视图中跳过；扫描本身不读取整份文件。
- 不展开 Codex 分页历史（`history_base`）和工具记录的结构化细节。
