# 对话视图（结构化 Transcript 视图）

状态：已实现 Local 模式与 Runner→Hub 紧凑投影；Hook 注入仍未实现（见「未实现」）。

## 定位

对话视图是**同一会话的第二种渲染**，不是第二个 Agent 会话。终端 `__terminal` worker 持有 PTY，
Agent 写入原生会话文件；Agent 进程、权限、模型与工具配置都不变。对话视图读取原生
JSONL，并把输入写回绑定的 PTY。关闭对话视图不影响终端。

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
4. worker 在 `inputMu` 下校验 GUI 写入与网页终端输入权互斥；需先关闭终端的网页输入；
5. SHA-256 幂等去重保证同一 ID 重试不重发，输入结果未知时前端沿用原 ID；
6. `sessionKey` 校验对话与 PTY 的绑定；可选 `expectedHeadHash` 不匹配则拒绝发送。

审批类交互**绝不**由 GUI 代答：TUI 选择器的状态只存在于终端内存屏幕里，盲发 `y\r` 可能误授权。

## 活动态（零 Hook 兜底）

`DeriveTurnState` 只根据记录的闭合情况推断 `idle` / `thinking` / `running_tool` /
`awaiting_approval`，读的是文件尾部 64 KiB。`GET /api/status` 用它填充 `launches[].activity`，
并在启动前保存已有原生会话 ID 的快照。新建 `new-*` launch 只匹配同 `(agent, home, cwd)`、
启动后更新且不在快照中的唯一候选；多候选或缺少启动快照时保持未绑定，不按最新 mtime 猜测。
绑定持久保存为独立记录，worker 原始锁不变；前端只向精确匹配的会话开放输入。
`transcriptPath` 只在服务端使用，不进入响应。

## 低带宽投影

`livesync` 的投影仍固定 `canonical=false`、`recoverable=false`、`authority=history-only`，
640 KiB 信封上限与 `budget.json` 计费不变。区别只在于 `compactForProjection`：

- 无结构元数据的记录仍只投影 user/assistant 文本（未知工具输出永不上传）；
- 有结构元数据的记录投影为卡片：`callId`、工具名、≤ 200 B 摘要、≤ 20 行预览；
- `tool_result` 保留首尾各约 256 B，超出即 `bodyOmitted=true`；
- 所有正文和元数据先脱敏再裁剪；不完整私钥块也隐藏；
- 每个结构化消息按 JSON 序列化后的总大小限制到 2 KiB，含转义开销。多工具调用保留各自
  的关联信息，进一步省略的预览、计划或问题选项带 `bodyOmitted`；规范历史批次也将 `Meta`
  的序列化大小计入发送端和接收端限额。

## 未实现

- **Agent Hook 注入**：原计划在 `__terminal` 子进程注入进程级 Hook（`SessionStart` /
  `PermissionRequest` / `Stop`）。当前用 transcript 推导活动态替代，因此 `awaiting_approval`
  依赖 Agent 把审批事件写进会话文件（Codex `exec_approval_request` / Claude 无对应记录时不会
  出现该状态，只会提示在终端确认）。
- **Hub 端完整卡片**：Hub 侧渲染的是紧凑投影，`bodyOmitted` 的正文需要切到终端或规范历史查看，
  `HubWorkspace` 仍以终端为主视图。
