# ADR-0009：Pi（`pi`）Agent 接入边界与原生状态策略

状态：提议（只读目录、版本、会话格式与认证探针已按 `@earendil-works/pi-coding-agent` `1.1.0` 在 Windows 11 实测；Hub + Runner 受管启动、终端输入、原生会话绑定、检查点上传与停止已通过真实端到端验证；真实模型响应因本机凭据返回 401 未验证，Linux 与 macOS 待验证）。更新日期：2026-11-21。

本文基于本机真实 `pi` 二进制（`1.1.0`，`dist/bundle/cli.js`）的只读目录、`pi --help`、`pi auth check` 与会话格式实测，并参考包内 `docs/session-format.md`、`docs/sessions.md`、`docs/environment-variables.md` 与 `docs/cli.md`。

## 背景

Pi 是 `@earendil-works/pi-coding-agent` 提供的编码 Agent CLI。它与 Claude Code、Codex、OpenCode、Antigravity 的差异在于：

1. 原生会话直接是一个只追加 JSONL 文件，不需要派生物化或数据库导出；
2. 会话文件按 cwd 编码分目录：`<home>/sessions/--<编码 cwd>--/<ISO 时间戳>_<id>.jsonl`，`<home>` 默认是 `~/.pi/agent`；
3. 整个原生 home 由 `PI_CODING_AGENT_DIR` 决定，因此交互式终端可以安全隔离 home，不必改写 `USERPROFILE` / `HOME`；
4. 会话文件头记录 `id`、`cwd` 与 `version`（会话格式 1–3），**不记录 CLI 版本**；
5. `--session-id` 允许调用方预分配新会话 ID，`--print` 支持从 stdin 读取注入消息；
6. 没有每会话写锁文件。

## 决策

### 1. Agent 标识、运行表面与版本锁定

- Agent 名称固定为 `pi`，显示名为 `Pi`。
- 原生 home 默认为 `<user-home>/.pi/agent`，并优先采用 `PI_CODING_AGENT_DIR`。
- 支持的 CLI 版本区间锁定为 `>= 1.0.0` 且 `< 2.0.0`；当前实测 `1.1.0`。越界返回既有的 `ErrCLIVersionUnsupported` / `ErrCLIVersionIncompatible`。
- `pi --version` 直接输出语义版本。

### 2. Home 隔离与 Runner

- `CLI.HomeVars` 只设置 `PI_CODING_AGENT_DIR=<home>`，并显式 unset `PI_CODING_AGENT_SESSION_DIR`。Pi 的默认会话布局是 `<home>/sessions/--<编码 cwd>--/`；一旦设置自定义 session dir，Pi 会把所有会话平铺到同一目录，原生 resume 与目录发现都会偏离默认语义。用户 `settings.json` 中的 `sessionDir` 设置不在支持范围内。
- `IsolatedRunnerHome() = true`：Pi 通过环境变量而不是用户目录决定 store，因此 Runner 可以为每条 lineage 建立独立 home。
- 默认 home 等于 Pi 自身默认值时通过 `SkipDefault` 保留用户环境；不会改写 `USERPROFILE` / `HOME`。
- `HomeFiles()` 复用 `auth.json`、`settings.json`、`models-store.json`，不复制会话、扩展或项目信任记录。
- 无 `DaemonOptOut`：`pi` 是前台 TUI，无需脱离受监督进程树。

### 3. 原生 Transcript（直接读取，不物化）

Pi 会话文件就是可读 transcript，`TranscriptAdapter` 直接读取原生 JSONL：

- `RootDir = <home>/sessions`；`Match` 只接受 `<编码 cwd>/<session>.jsonl` 两层结构；
- `Inspect` 读取有界前缀：头部给出 `id` / `cwd`，最新 `session_info.name` 是显式标题，否则回退首条真实用户消息；
- `Decode` 映射：
  - `message.role = user`：字符串或 text/image 内容块；
  - `message.role = assistant`：text / toolCall，thinking 不进入可读视图；
  - `message.role = toolResult`：以 `toolCallId` 关联工具结果；
  - `message.role = system`：仅承载系统提示与工具声明，不进入可读对话；
  - `bashExecution`：显示为 `! <command>` 用户记录；
  - `custom_message`：`display=false` 时隐藏；
  - `compaction` / `branch_summary`：系统分隔通知；
  - `session_info`、`model_change`、`thinking_level_change`、`usage`、`custom`、`context_edit`、`label`：不产生消息。
- `TurnEnded` 以 assistant 的 `stopReason` 判定：`stop` / `length` / `error` / `aborted` 结束回合，`toolUse` / `pending` 不结束。
- `DeriveTurnState` 从尾部记录推断 `thinking` / `running_tool` / `idle`。
- 不注入进程级 Hooks：Pi 扩展可以通过 `-e` 注入，但首版不改用户全局配置，活动态由 transcript 推断。
- `ResumeArgs(id) = ["--session-id", id]`：该参数打开精确项目会话，不存在时创建；`NewSessionIDGenerator` 使用 UUIDv4，管理启动因此可以精确绑定新会话（`--session` 仅打开，预分配 ID 尚不存在时会直接失败）。

### 4. 无损原生状态包

Pi 会话没有伴随文件；一个包就是一份 JSONL：

- logical path 为 `sessions/<源编码 cwd>/<原文件名>.jsonl`，`KindTranscript`；
- 导出时 `RecordInfo` 返回头部 `id` / `cwd`，以及受支持下限 `1.0.0` 作为 CLI 版本；
  原生会话格式版本写入 `agentData.sessionFormatVersion`（1–3），由 `ValidateData` 校验；
- 恢复只改写头部顶层 `cwd`，其余字节原样复制；文件名保持不变；
- 目标路径重新编码为目标 cwd：`TargetRoot = <home>/sessions/--<目标 cwd>--`；
- `parentSession`（`/fork`、`/clone` 记录）保持原值，仅作为来源元数据，不参与上下文重建；
- 拒绝符号链接与非常规文件；认证文件永不进入包。

### 5. 占用与并发

- Pi 不为单个会话持有写锁文件，因此 `Occupied` 返回 false、`WriterLockPath` 为空。
- AgentRepo 自身的会话锁仍是受管启动的唯一进程级互斥；同一原生会话被两个 Pi 进程同时打开的风险由启动流程和会话锁兜底，不依赖 Pi。

### 6. 跨 Agent 交接（ADR-0006 适配）

- **源端摘要（`SourceNative`）**：
  - 使用隔离 home 恢复来源切点，`SeedHome` 复制 `auth.json` / `settings.json` / `models-store.json`；
  - 执行：
    `pi --session <id> --print --tools read,grep,find,ls --no-extensions --no-mcp --no-skills --no-prompt-templates --no-context-files <摘要提示>`
  - 只读工具白名单与禁用扩展/MCP/技能/项目上下文共同保证摘要回合不执行任务、不修改文件、不受目标项目信任状态影响。
- **目标端创建（`TargetNative`）**：
  - 预生成 UUID，执行 `pi --print --session-id <id>`，注入消息经 stdin 传入（摘要上限 8 MiB，超过 argv 限制）；
  - 返回预分配 `ThreadID`，由共享管线回执先行、首条用户消息校验与绑定；
  - **不限制工具集**：Pi 会把启动时的工具声明持久化到会话，限制工具会让后续交互永久丢失写入能力；注入消息本身已要求只回复"已收到"；
  - 不传 `--approve` / `--no-approve`，目标项目是否受信任沿用 Pi 自己的信任存储。

### 7. 认证就绪探针

- 版本探针：`pi --version`，超时 10 秒。
- 认证探针：`pi auth check --provider <provider> --json`，超时 20 秒。
  - 默认 provider 为 `anthropic`；可用 `AGENTREPO_PI_AUTH_PROVIDER` 覆盖；
  - `pi auth check` 在未就绪时以非零码退出但仍在 stdout 输出结构化 JSON，因此适配器在判定退出码前先解析输出；
  - `status=ready` 即就绪，`authType` 作为登录方式；`not_ready` / `invalid` 的 `reason` 进入操作者提示。

### 8. 平台矩阵

| 平台 | 状态 | 说明 |
| --- | --- | --- |
| Windows | 端到端已验证 | `1.1.0`：目录布局、`--version`、`auth check`、会话 JSONL 格式、npm shim 解析、Hub 受管启动（`--session-id`）、终端首个消息、原生会话绑定、检查点上传与停止已实测。本机模型调用因 `ANTHROPIC_API_KEY` 返回 401，未验证真实模型响应。 |
| Linux | 待探针 | 需实机验证 `PI_CODING_AGENT_DIR` 隔离、OAuth 凭据位置与真实 `pi` 回合。 |
| macOS | 不支持 | 未经实测不得对外宣称已支持（沿用既有 ADR 规则）。 |

## 验证门禁

- `internal/agents/pi`：`Inspect` / `Decode` / `TurnEnded` / `DeriveTurnState` / `EncodeSessionDir` / `FindSessionFile` 单元测试，以及 `agentstate` 的 Export → Stage → PlanRestore → ApplyRestore 头行 cwd 重写与源文件零修改集成测试。
- `internal/handoffadapter`：`UserMessages` 与 `ReadSession` 使用真实 JSONL 结构验证。
- `internal/agents/pi/real_pi_test.go`（`AGENTREPO_REAL_PI=1`）对真实二进制执行版本与帮助探针；设置 `AGENTREPO_PI_SESSION_FILE` 时还会用真实 Pi 写出的会话文件验证 `Inspect` / `Decode` / `EncodeSessionDir` 与完整的导出恢复往返。不调用模型、不消耗额度。
- `.claude/skills/test-agent-integration` 的 Hub + Runner 流程：`pi` 在 Runner capability 中为 `available:true`，Hub 以预分配 ID 启动，终端输入写入原生 JSONL，Run 从 `initializing` 进入 `running`，检查点上传成功，停止后为 `stopped`。
