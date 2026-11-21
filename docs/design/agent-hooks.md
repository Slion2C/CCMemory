# Agent Hook 注入

状态：Claude Code 已接入进程级 Hook；Codex 具备 Hook 能力但暂无进程级挂载点（见「Codex」）。

## 目的

对话视图原先只能从 transcript 推断活动态。推断看不到 Claude 的权限弹窗——那个状态只存在于
终端屏幕里，所以 Claude 侧永远不会有 `awaiting_approval`，输入栅栏也就形同虚设。Hook 让
Agent 自己上报这些事件，同时提供权威的 `sessionId` 绑定。

## 约束

- **零全局配置污染**：不写 `~/.claude/settings.json`，不写 `$CODEX_HOME/hooks.json`。
- **Hook 永不阻断 Agent**：上报器任何失败都静默退出 0，且不写 stdout（Claude 会把 Hook
  stdout 并入模型上下文）。
- **失败即降级**：没有 Hook 时，活动态回退到 transcript 推断；绑定回退到启动快照匹配。

## 链路

```
worker 启动
  └─ listenWorkerChannel → 控制面用 controlToken（/input、/checkpoint-gate、/pause、/terminal）
  └─ POST /hook 只接受独立的 hookToken（回环 + 随机 Bearer）
  └─ hookInjection(agent, endpoint)
       ├─ env: AGENTREPO_HOOK_ADDR / _TOKEN / _LAUNCH   （两种 Agent 都有）
       └─ claude: --settings <JSON>                      （进程级，仅本次启动）
Agent 触发 Hook
  └─ `<agentrepo> __hook claude`  读 stdin → 归一化 → POST /hook
       └─ worker reporter 写 <data-dir>/launches/<id>.state
             activity / activityUpdatedAt / nativeSessionId / transcriptPath
服务端 /api/status
  └─ Hook 报告（15s 内）优先；否则 transcript 推断
  └─ Hook 给出的 sessionId 直接绑定（权威），否则用启动前快照排除法
```

Hook Token 是**独立的最小权限密钥**：控制面（`/input`、`/checkpoint-gate`、`/pause`、`GET /terminal`）使用
`.endpoint` 里的 controlToken，只有 `POST /hook` 接受通过 `AGENTREPO_HOOK_TOKEN` 注入 Agent 的
hookToken。Agent 或 Hook 脚本读取环境变量只能上报活动，不能向自身 PTY 注入输入、读取终端输出或抢占
checkpoint 锁。

## 事件与活动态

归一化事件（`internal/protocol/hook`）在两种命名格式间统一：`SessionStart` 与
`session-start`、`PreToolUse` 与 `pre-tool-use` 视为同一事件。

| 归一化事件 | 原生来源 | 活动态 |
| --- | --- | --- |
| `session_start` | Claude `SessionStart` / Codex `session-start` | `idle`（并写入绑定） |
| `prompt_submit` | `UserPromptSubmit` / `user-prompt-submit` | `thinking` |
| `tool_start` | `PreToolUse` / `pre-tool-use` | `running_tool` |
| `tool_end` | `PostToolUse` / `post-tool-use` | `thinking` |
| `approval` | `PermissionRequest` / `permission-request`，或含 permission 的 `Notification` | `awaiting_approval` |
| `compact` | `PreCompact` / `pre-compact` 等 | `thinking` |
| `stop` | `Stop` / turn complete | `idle` |

Claude 的 `Notification` 也会用于「等待输入」等提示，因此只有消息包含
permission/approval/confirm/allow 时才判定为审批，避免把普通通知当成阻塞回合。

`awaiting_approval` 会同时让 `POST /api/launches/{id}/input` 返回 409，前端显示「切到终端处理审批」。

## 权威性与过期

- Hook 活动态在 **15 秒**内视为权威；超时后回到 transcript 推断。Hook 被移除或线程崩溃时，
  launch 不会永久卡在 `waiting`。
- Hook 给出的 `sessionId` 与 `transcriptPath` 写入 state 文件，`/api/status` 读取后按
  `(agent, native id, home)` 精确解析目录行并持久绑定；这条路径不依赖启动快照，也不依赖
  cwd/mtime 猜测。
- 绑定一旦写入不可更改（worker 的会话锁仍是原来的 `new-*` key）。

## Claude

`--settings` 接受 JSON 字符串，因此每个 launch 的 Hook 配置只存在于该进程的 argv 里。注入的
六个事件都指向同一条短命令：

```json
{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"<exe> __hook claude","timeout":5}]}], ...}}
```

executable 路径含空格时会被双引号包裹。worker 的随机 token 只通过环境变量传递，不写进设置 JSON。

## Codex

Codex 的 `hooks` 是稳定特性，事件为 `session-start`、`user-prompt-submit`、`pre-tool-use`、
`permission-request`、`post-tool-use`、`pre-compact` 等，配置来自 `hooks.json`，并且有
`--dangerously-bypass-hook-trust` 这样的信任门槛。当前没有等价的进程级参数（`-c` 未暴露
hooks 表路径），因此本轮**不注入**：worker 只传环境变量，活动态继续由 transcript 推断。

后续若要启用，需要满足其一：

1. 确认 `-c hooks.<event>=...` 可覆盖（用真实 `codex exec` 验证配置解析，而不是只读 `--help`）；
2. 由用户显式执行 `agentrepo hooks install --codex`，在 `$CODEX_HOME/hooks.json` 中合并条目并
   保留备份，而不是启动时静默改写；
3. 使用 Codex 的插件清单（`plugin.json` 的 `"hooks"` 字段）配合可覆盖的插件路径。

## 验证

```powershell
go test ./internal/protocol/hook -count=1
go test ./internal/terminal/worker -run "TestHook|TestClaudeLaunchReceives" -count=1 -v
go test ./internal/transport/httpapi -run "TestHookBinding" -count=1 -v
```

`TestClaudeLaunchReceivesProcessScopedHooks` 用 Node 脚本冒充 Claude：它断言 argv 里出现了
`--settings`、六个事件齐全，并通过注入的环境变量把 `session_start` / `tool_start` 真正 POST 到
worker，最后校验 state 文件里的 `nativeSessionId` 与 `activity`。
