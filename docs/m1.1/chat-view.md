# 对话视图（结构化 Transcript 视图）

状态：已实现 Local 模式与 Runner→Hub 紧凑投影；Hook 注入仍未实现（见「未实现」）。

## 定位

对话视图是**同一会话的第二种渲染**，不是第二个 Agent 会话。终端 `__terminal` worker 独占 PTY
和原生会话文件，Agent 进程、权限、模型与工具配置都不变；对话视图只读取 Agent 自己写入的原生
JSONL，并把输入写回同一个 PTY。因此两个视图不可能出现内容漂移，关闭对话视图也不影响终端。

与多数远程 Agent 客户端的差别：这里不做 ACP 之类的协议桥，也不复制会话。支持一个 Agent 意味
着为它写一份 transcript 解析器，而不是等它实现客户端协议。

## 数据流

```
Claude/Codex TUI ──写──▶ 原生 JSONL
                            │
        sessionfs.Streamer ─┴─▶ backlog / append / reset（GET /api/sessions/{key}/stream）
                            │
              runner livesync ─▶ 紧凑结构化投影（Runner→Hub，受 budget.json 约束）
                            │
        React ChatView ─────┴─▶ 消息 / 工具卡片 / Diff / 任务清单 / 提问 / 审批提示
                            │
        POST /api/launches/{id}/input ──▶ worker POST /input ──▶ 同一 PTY
```

## 归一化

`internal/agents/internal/transcript/structured.go` 把两种原生格式归一化为 `sessions.StructuredMeta`：

| 字段 | 含义 |
| --- | --- |
| `kind` | `text` / `tool_call` / `tool_result` / `plan` / `question` / `approval_request` / `system_notice` |
| `callId` | Claude `tool_use.id` / Codex `call_id`，用于把调用与结果合成一张卡片 |
| `summary` | 一行摘要（命令首行、文件路径），≤ 200 B |
| `files` | 改动文件的增删行数 + ≤ 24 行 unified 预览 |
| `plan` / `questions` | `TodoWrite` / `update_plan`、`AskUserQuestion` / `request_user_input` |

边界是刻意的：摘要、预览、问题文本都有上限，原始大输出永远留在终端或规范历史里。

## 三种帧

- `backlog`：打开时的一段最新窗口（`tail` 查询参数，默认 256 KiB，上限 1 MiB），`hasOlder`
  表示更早内容要用 `GET /api/sessions/{key}/history?before=` 分页。
- `append`：新增的完整记录。半行（正在写入的记录）不会被解码。
- `reset`：原生文件被截断或在原地重写（例如 `/rewind`）时下发，客户端重建窗口。

文件头哈希在**打开时固定窗口长度**（≤ 512 B）。否则一个不足 512 B 的文件每次追加都会改变
「前 512 字节」的哈希，把每条新记录误判成重写。

## 输入写回的安全栅栏

`POST /api/launches/{id}/input`（`id` 为客户端幂等键）：

1. launch 必须是 `running`；
2. `kind=prompt` 时，若派生活动态是 `awaiting_approval`，返回 409 并提示切到终端；
3. `kind=prompt` 用 Bracketed Paste 包裹并过滤控制字符后追加 `\r`；`kind=interrupt` 只写 `0x03`；
4. 由 worker 现有的 `inputMu` + SHA-256 幂等去重保证重试不重发。

审批类交互**绝不**由 GUI 代答：TUI 选择器的状态只存在于终端内存屏幕里，盲发 `y\r` 可能误授权。

## 活动态（零 Hook 兜底）

`DeriveTurnState` 只根据记录的闭合情况推断 `idle` / `thinking` / `running_tool` /
`awaiting_approval`，读的是文件尾部 64 KiB。`GET /api/status` 用它填充 `launches[].activity`，
并在新会话还没写 transcript 时按 `(agent, cwd, mtime >= created)` 把 launch 绑定到原生会话
（`nativeSessionId`）。`transcriptPath` 只在服务端使用，不进入响应。

## 低带宽投影

`livesync` 的投影仍固定 `canonical=false`、`recoverable=false`、`authority=history-only`，
640 KiB 信封上限与 `budget.json` 计费不变。区别只在于 `compactForProjection`：

- 无结构元数据的记录仍只投影 user/assistant 文本（未知工具输出永不上传）；
- 有结构元数据的记录投影为卡片：`callId`、工具名、≤ 200 B 摘要、≤ 20 行预览；
- `tool_result` 保留首尾各 256 B，超出即 `bodyOmitted=true`。

## 未实现

- **Agent Hook 注入**：原计划在 `__terminal` 子进程注入进程级 Hook（`SessionStart` /
  `PermissionRequest` / `Stop`）。当前用 transcript 推导活动态替代，因此 `awaiting_approval`
  依赖 Agent 把审批事件写进会话文件（Codex `exec_approval_request` / Claude 无对应记录时不会
  出现该状态，只会提示在终端确认）。
- **Hub 端完整卡片**：Hub 侧渲染的是紧凑投影，`bodyOmitted` 的正文需要切到终端或规范历史查看，
  `HubWorkspace` 仍以终端为主视图。
