# ADR-0008：Antigravity CLI（`agy`）接入边界与原生状态策略

状态：提议（只读发现、占用锁、流式协议与无损原生恢复已通过本地 Mock Gemini 探针验证；Linux 实机与真实 OAuth 账号端到端回合待验证）。更新日期：2026-11-19。

本文基于 Windows 11 上真实 `agy` 二进制（`v1.5.9` 与 `v1.5.12`）的只读目录实测与本地 Mock Gemini（`GOOGLE_GEMINI_BASE_URL`）零额度探针，并参考 `happier-dev/happier`（`a5402e74`）与 `xhluca/session-migrate`（`antigravity.py`）的实践边界制定。

## 背景

AgentRepo 已通过 ADR-0001 / ADR-0002 / ADR-0006 / ADR-0007 接入 Claude Code、Codex 与 OpenCode。Antigravity CLI（`agy`）与前两者不同：

1. 会话主状态存储在每会话独立的 SQLite 数据库（`~/.gemini/antigravity-cli/conversations/<uuid>.db`），内部为未公开的二进制 Protobuf；
2. 同时在 `~/.gemini/antigravity-cli/brain/<uuid>/.system_generated/logs/transcript.jsonl` 持久化只追加 JSONL 记录（不含 `cwd`、`title` 与 `parent_conversation_id`）；
3. 元信息索引位于共享的 `conversation_summaries.db`（WAL 模式）；
4. 实测证实 `agy` 仅响应 `USERPROFILE` / `HOME` 决定 `~/.gemini/antigravity-cli` 位置，忽略 `AGY_*`、`GEMINI_DIR`、`GEMINI_HOME`、`XDG_*` 等环境变量，也不支持在根命令传递 `--gemini-dir`。

在开展编码前，需要先行锁定 `agy` 的目录隔离、派生发现、占用锁、非预分配新建会话绑定、无损原生恢复与跨 Agent 交接边界。

## 决策

### 1. Agent 标识、运行表面与版本锁定

- Agent 名称固定为 `agy`，显示名为 `Antigravity`，直接驱动用户交互式 `agy` CLI（不引入独立下载的 `agy_acp_server`）。
- 原生 home 默认为 `<user-home>/.gemini/antigravity-cli`。
- 支持的 CLI 版本区间锁定为 `>= 1.5.0` 且 `< 1.6.0`（已实测 `1.5.9` 创建的会话可由 `1.5.12` 在异目录无损恢复并继续追加）。越界返回既有的 `ErrCLIVersionUnsupported` / `ErrCLIVersionIncompatible`。
- `agy --version` 直接输出语义版本（实测 ~0.2s）。

### 2. 进程模型、Home 隔离与 Hooks 边界

- **无需 `DaemonOptOut`**：`agy` 每次启动在进程内拉起私有语言服务（监听随机回环端口），不附着外部共享守护进程，直接受 AgentRepo Worker 的 Windows Job Object / Linux PID namespace 监督。
- **设备级共享 home（`IsolatedRunnerHome() = false`）**：由于交互式终端不能改写 `USERPROFILE` / `HOME`（会破坏子进程中的 `git`/`ssh`/`gh`/`go` 等工具），Runner 侧与 OpenCode 一样使用设备级原生 home（或显式 `--agent-home agy=<dir>`）。
- **无进程级 Hooks（`CLI.Hooks = ""`）**：实测 `agy --settings '{"hooks":...}'` 报错 `unknown setting "hooks"`。遵循 `docs/design/agent-hooks.md` 的“零全局配置污染”原则，不修改 `~/.gemini/config/hooks.json` 或 `.agents/hooks.json`，活动态完全由派生 transcript 推断。

### 3. 派生只读 Transcript（`TranscriptMaterializer`）

`agy` 原生 `transcript.jsonl` 缺少 `cwd`、`title` 与 `parent_conversation_id`，且 `sessionfs` 仅在文件 `(size, mtime)` 变化时重跑 `Inspect`。因此实现 `TranscriptMaterializer`，在 `<data-dir>/derived/agy/<home-hash>/<uuid>.jsonl` 物化派生只读日志：

- **元信息索引读取**：以只读模式（`?mode=ro`，必要时走只读快照避免 WAL 锁阻塞）读取 `conversation_summaries.db`：
  - 必须过滤 `app_data_dir = 'antigravity-cli'`（实测该表混有历史 IDE `app_data_dir = 'antigravity'` 记录）；
  - 排除 `parent_conversation_id != ''` 的子代理会话；
  - 将 `workspace_uris`（JSON 数组中的 `file://` URI，含 URL 编码中文解码）映射为本地 `cwd`，`title` 为空时回退 `preview` 或首条 `USER_INPUT`。
- **冷恢复未入索引会话的回退**：刚通过 `RestorePackage` 写入 `conversations/<uuid>.db` 的会话尚未写入 `conversation_summaries.db`（由 `agy` 下次启动对账）。对本地存在 `.db` 但不在索引中的会话，直接只读提取 `trajectory_metadata_blob`（`id = 'main'`）中的 workspace URI 与 `brain/<uuid>/` 的 `transcript.jsonl`，保证恢复后立即可被发现且 `CWD` 准确。
- **记录同步与解码**：
  - 第 1 行为稳定的 `meta` 行（`id`、`cwd`、`title`），其后同步追加原生 `transcript.jsonl` 记录；
  - `USER_INPUT.content` 剥离 `<USER_REQUEST>...</USER_REQUEST>` 与 `<ADDITIONAL_METADATA>...</ADDITIONAL_METADATA>` 包装；
  - `PLANNER_RESPONSE` 解析文本与 `tool_calls`，`GENERIC` / `ERROR_MESSAGE` / `CHECKPOINT`（压缩分割线）按对应角色与块解码；
  - `TurnEnded` 判定：`type == "PLANNER_RESPONSE" && status == "DONE" && len(tool_calls) == 0`。

### 4. 原生占用锁（`presence/<uuid>.lock`）

- 实测 `agy` 为活跃会话持有 `<home>/presence/<uuid>.lock`。
- **Windows 差异**：与 Codex 不同，对活跃的 `agy` 锁文件调用 `CreateFile(..., share=0)` 仍会成功，必须使用 `LockFileEx(LOCKFILE_EXCLUSIVE_LOCK | LOCKFILE_FAIL_IMMEDIATELY)`，返回 `ERROR_LOCK_VIOLATION (33)` 方可判定被其他原生客户端占用。
- Unix 下通过 `flock` 非阻塞排他锁探测（`待探针` Linux 实机行为）。

### 5. 终端启动与非预分配新建会话绑定

- 恢复既有会话使用 `--conversation <id>`。
- **不实现 `NewSessionIDGenerator`**：实测 `agy --conversation <不存在的UUID>` 会打印警告并静默创建新随机 UUID，因此：
  1. 恢复/接力启动前必须强校验 `<home>/conversations/<id>.db` 存在，绝不静默降级为新会话；
  2. Hub 模式下在共享 home 新建会话时，`discoverNewSession` 不能依赖“目录只有一个会话”或预分配 ID，需要配合启动前 ID 快照差集或 `--log-file` 解析 `Created conversation <uuid>` 完成精确绑定。

### 6. 无损原生状态包（`OpaquePackageAdapter` + `PackageTranscriptRenderer`）

实测证实（`1.5.9` 与 `1.5.12`）：**完整拷贝 `conversations/<uuid>.db` + `brain/<uuid>/`，且仅对 `trajectory_metadata_blob`（`id = 'main'`）中的 `file://` workspace URI 做精确 Protobuf wire 替换，即可在异目录、跨版本（`1.5.9 → 1.5.12`）无损恢复完整上下文、thinking/signature 与工具记录，且新 `CWD` 完全生效，旧路径零残留；`agy` 会自行重建 `conversation_summaries.db`。**

- **导出（`ExportPackage`）**：
  - 实现 `OpaquePackageAdapter`，输出单一确定性归档 `package.tar`（`KindOpaque`），内含：
    - `meta.json`（`id`、`sourceCwd`、`workspaceUri`、`title`、`cliVersion`）；
    - `conversation.db`（通过 SQLite 在线备份/一致性快照读取，兼容活跃 WAL）；
    - `brain/<uuid>/`（常规文件与目录，拒绝符号链接、排除任何凭据文件、受体积与数量上限约束）。
  - 实现 `PackageTranscriptRenderer`，直接从 `package.tar` 提取 `meta.json` 与 `transcript.jsonl` 渲染派生记录流，供 Hub 检查点 cut/head 校验与离线历史读取使用。
- **恢复（`RestorePackage`）**：
  - **绝不覆盖**：若目标 `<home>/conversations/<uuid>.db` 已存在，校验内容一致则幂等跳过，不一致则报错阻断；
  - **有界 Protobuf wire 改写**：仅解析并重写 `trajectory_metadata_blob`（`id = 'main'`）中精确等于源 workspace `file://` URI 的字段为目标 workspace `file://` URI（不修改 `steps` 表，不依赖 `.proto` 定义，不触碰共享的 `conversation_summaries.db` 与 `jetbox_summaries_proto.pb`）；
  - **写入顺序**：先原子写入 `brain/<uuid>/`，最后原子落盘 `conversations/<uuid>.db`。
- **实时同步与文本校验**：因实现 `OpaquePackageAdapter`，`runnerengine` 自动跳过文件闭包轮询；Hub 侧 `recovery_package` 纯文本校验对不透明状态包显式 fail-closed（沿用 ADR-0007 规则）。

### 7. 认证就绪探针

- `agy` 无 `auth status` 子命令；采用 `agy models` 作为只读探针（不消耗模型额度，实测需联网耗时 ~5s，`AuthProbeTimer` 设为 `15s`，`VersionProbeTimer` 设为 `10s`）。
- 未登录或配置了 `"modelProvider": "gemini"` 但缺少 `GEMINI_API_KEY` 时返回非零退出码；解析输出中存在至少一行模型 ID（`<id>\t<display>`）即判为就绪。
- 实测发现 Windows 下 OAuth 凭据位于 `~/.gemini` 之外（覆盖 `USERPROFILE`/`HOME` 后 `agy models` 仍就绪）；Linux 下 OAuth 凭据位于 `~/.gemini/antigravity-cli/antigravity-oauth-token`（来自 `session-migrate` 验证记录，`待探针`）。

### 8. 跨 Agent 交接（ADR-0006 适配）

- **源端摘要（`SourceNative`）**：
  - `agy` 无 `--fork` 命令行参数；因此将本地切点中的 `conversation.db` 与 `brain/<uuid>/`（外加原 home 的 `settings.json`；Linux 下同步必要只读 auth 文件）暂存到隔离临时 `USERPROFILE`/`HOME` 目录，执行：
    `agy --conversation <id> --mode plan --output-format stream-json -p <prompt>`
  - **关键实测约束**：绝不同时传递 `--disable-slash-commands`，否则 `--mode plan` 会失效；隔离目录运行保证原会话零污染，且由于进程退出后 `updater/update.lock` 可能短暂残留，临时目录清理需做有界重试。
- **目标端创建（`TargetNative`）**：
  - 实测 `-p -` 与无参 `-p` 均不从 stdin 读取 prompt；必须使用：
    `agy --input-format stream-json --output-format stream-json --mode plan`
    通过 stdin 写入单行 NDJSON：`{"event":"user","message":{"role":"user","content":"<注入消息>"}}`（绕开 Windows/Linux argv 长度限制，支持最高 8 MiB 摘要）。
  - 从 stdout 首行 `{"event":"init","conversation_id":"<uuid>",...}` 立即捕获并持久化 `ThreadID`（即使后续超时也可幂等复用），结束后校验 `brain/<id>/.system_generated/logs/transcript.jsonl` 首条 `USER_INPUT` 等于注入消息后方才绑定。

### 9. 平台矩阵

| 平台 | 状态 | 说明 |
| --- | --- | --- |
| Windows | 探针已验证 | `v1.5.9` / `v1.5.12`：目录布局、LockFileEx 占用锁、`stream-json` 协议、`trajectory_metadata_blob` URI 改写与跨版本异目录恢复已通过本地 Mock Gemini 探针验证。 |
| Linux | 待探针 | 需实机验证 `flock` 占用锁、非 root `HOME` 隔离下的 OAuth 凭据行为与 `real_agy_test.go`。 |
| macOS | 不支持 | 未经实测不得对外宣称已支持（沿用 ADR-0001 / ADR-0007 规则）。 |

## 验证门禁

在 `internal/agents/agy/real_agy_test.go`（由环境变量 `AGENTREPO_REAL_AGY=1` 控制）中内置轻量本地 HTTP Mock Gemini 服务（`modelProvider: "gemini"` + `GEMINI_API_KEY` + `GOOGLE_GEMINI_BASE_URL`），零额度、免 OAuth 验证真实 `agy` 二进制的：版本/认证探针、派生发现与增量同步、`stream-json` 目标创建、隔离 `HOME` 源摘要、以及 `ExportPackage → RestorePackage` 跨目录无损恢复。
