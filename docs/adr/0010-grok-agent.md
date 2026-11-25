# ADR-0010：Grok CLI（`grok`）Agent 接入边界与原生状态策略

状态：提议（Windows 11 + `grok` 1.0.88 已实测只读发现、历史解码、受管启动、终端输入、原生会话绑定、检查点上传、检查点恢复、实时投影、增量与停止证据；真实跨 Agent 交接、Linux 与 macOS 待验证）。更新日期：2026-11-22。

本文基于本机真实 `grok` 二进制（`1.0.88`，`C:\Users\35009\.grok\bin\grok.exe`）、`grok --help`、`grok models`、`grok inspect`、真实 headless 回合，以及一次完整的 Hub + Runner 受管会话往返实测。

## 背景

Grok 是 xAI 的编码 Agent CLI（Grok Build TUI）。它与已接入 Agent 的差异在于：

1. 原生 home 由 `GROK_HOME` 决定，默认 `~/.grok`；
2. 会话按 cwd 编码分目录：`<home>/sessions/<URL 编码 cwd>/<UUID>/`，完整路径为 `updates.jsonl`、`summary.json` 以及 `chat_history.jsonl`、`events.jsonl`、`signals.json` 等伴随文件；
3. `updates.jsonl` 是权威对话日志，记录 ACP `session/update` 与 xAI 扩展 `_x.ai/session/update` 通知；`/resume` 与会话恢复以它为准；
4. `summary.json` 是一个**多行美化 JSON 文档**，携带 `info.id`、`info.cwd`、`generated_title`、`session_summary` 等索引信息；
5. 原生记录不携带 CLI 版本，`updates.jsonl` 也不携带 `cwd`；
6. 首次进入一个工作目录会询问 `Do you trust the contents of this directory?`，项目信任状态属于 Agent 自身。

## 决策

### 1. Agent 标识、运行表面与版本锁定

- Agent 名称固定为 `grok`，显示名为 `Grok`。
- 原生 home 默认为 `<user-home>/.grok`，优先采用 `GROK_HOME`。
- 支持的 CLI 版本区间锁定为 `>= 1.0.0` 且 `< 2.0.0`；当前实测 `1.0.88`。
- `grok --version` 输出 `grok 1.0.88 (<hash>)`，由公共版本解析器提取语义版本。
- 登录探针执行 `grok models`：未登录输出包含 `You are not authenticated`，登录后输出 `Default model:` / `Available models:`。

### 2. Home 隔离与 Runner

- `CLI.HomeVars` 只设置 `GROK_HOME=<home>`。
- `IsolatedRunnerHome() = true`：Grok 通过 `GROK_HOME` 而不是用户目录决定原生 store，Runner 可以为每条 lineage 建立独立 home。
- 默认 home 等于 Grok 自身默认值时通过 `SkipDefault` 保留用户环境。
- `HomeFiles()` 复用 `auth.json`、`config.toml`、`mcp_credentials.json`；会话、项目信任记录与日志不复制。
- 无 `DaemonOptOut`：受管启动使用前台 TUI，实测 PTY 与网页输入正常。

### 3. 原生 Transcript（直接读取 `updates.jsonl`，不物化）

- `RootDir = <home>/sessions`；`Match` 只接受 `<编码 cwd>/<UUID>/updates.jsonl` 三层结构，`session_search.sqlite`、`prompt_history.jsonl` 等目录级文件不参与匹配。
- `Inspect` 从 `summary.json` 读取 `info.id` / `info.cwd` / 标题；缺失时回退 `updates.jsonl` 中的 `cwd`、首条真实用户消息与组目录 `.cwd`。
- `Decode` 映射 ACP 会话更新：
  - `user_message_chunk` / `user_message` → 用户文本；
  - `agent_message_chunk` / `agent_message` → 助手文本；
  - `agent_thought_chunk` → 不进入可读视图；
  - `tool_call` / `tool_call_update` → 工具调用与结果；
  - xAI 扩展的 `turn_completed`、`retry_state`、`hook_execution`、`background_tasks`、`auto_compact_*`、`subagent_*` 等簿记记录被识别并静默跳过，只有真正未知的类型产生 Unsupported 警告。
- `TurnEnded` 以 `turn_completed`、`response_completed`、`stop`、`session_ended`、`usage`、`end` 作为回合边界；`tool_call_update` 的完成状态同样视为边界。`DeriveTurnState` 从尾部推断 `thinking` / `running_tool` / `idle`。

### 4. 原生状态包

- 包含 `updates.jsonl`（`KindTranscript`，主记录）与 `summary.json`（`KindCompanion`）。
- logical path 为 `sessions/<源编码 cwd>/<会话 UUID>/updates.jsonl|summary.json`。
- `RecordInfo` 对任意可解析的 Grok update 返回受支持版本下限 `1.0.0`：原生记录没有 CLI 版本，且 `summary.json` 是多行文档，引擎的逐行扫描无法从中读取版本；真实 CLI 版本仍由 Runner 启动探针把关。
- `SourceCWD` 优先扫描到的 cwd，其次 `summary.json` 的 `info.cwd`，最后组目录 `.cwd`。
- 恢复只改写 cwd：`summary.json` 作为 JSON 文档整体重写；`updates.jsonl` 没有 cwd，因此字节不变。引擎要求主记录报告一次已迁移 cwd，适配器在源 cwd 已知时计入该次迁移。
- `chat_history.jsonl` 等伴随文件不进入状态包；CLI 文档说明 `updates.jsonl` 驱动 `/resume`，实测检查点恢复后原对话完整出现在恢复终端中。
- 认证文件永不进入包；`auth.json` / `config.toml` / `mcp_credentials.json` 由 Runner 在隔离 home 中复用。

### 5. 跨 Agent 交接（ADR-0006 适配）

- **源端摘要**：`SeedHome` 复制登录与配置；执行
  `grok --resume <id> -p <摘要提示> --output-format plain --tools read_file,grep,list_dir --no-subagents`。
- **目标端创建**：预生成 UUID，执行
  `grok --session-id <uuid> --prompt-file <临时文件> --output-format plain`；首轮成功后以目标会话文件回填历史。
- 已通过 catalogue conformance；真实 Grok ↔ 其他 Agent 的端到端交接仍未验收。

### 6. 检查点

- Grok 原生记录是可脱敏文本，因此检查点上传与恢复可用，不需要像 `agy` 那样 fail closed。
- 手动检查点与停止后的最终检查点均已在本机真实会话中验证；`restorable=true`。
- 恢复会在目标 home 的 `sessions/<目标编码 cwd>/<UUID>/` 写入 `updates.jsonl` 与 `summary.json`，随后由受管启动 `--resume <id>` 继续同一原生会话。

### 7. 未覆盖与风险

- Linux、macOS 未验证。
- 真实跨 Agent 交接未验证。
- 原生 `auth.json` 的刷新与过期行为未纳入自动化探针。
- `chat_history.jsonl`、`events.jsonl` 等伴随文件未打包；若未来 Grok 恢复语义依赖它们，需要扩展状态包。
