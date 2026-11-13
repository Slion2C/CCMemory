# ADR-0001：首个 Agent 组合与认证就绪探针

状态：已接受（M1.1，工单 #23）。更新日期：2026-11-01。

## 背景

M1.1 只验证一个确定的 Agent 组合，而不是同时支持 Claude Code 与 Codex 的所有版本。原生会话的目录编码、JSONL 结构与认证状态都随 CLI 版本变化；在没有真实跨机探针的情况下扩大范围，等于把未经验证的假设带进恢复流程。

## 决策

### 1. 首个组合锁定为 Claude Code

- Agent 名称固定为 `claude`。
- 支持的 CLI 版本为 `>= 2.1.296` 且 `< 2.2.0`（左闭右开）。本机实测写入版本为 `2.1.316`。
- 导出时检查原生记录中的 `version`：取最高值，越界返回 `ErrCLIVersionUnsupported`，不生成状态包。
- 恢复时检查目标 CLI 的 `--version`：越界返回 `ErrCLIVersionIncompatible`，不写任何目标文件。目标版本低于源但仍在区间内时只产生警告，不阻断。
- 原生布局以 `<home>/projects/<encoded-cwd>/<sessionId>.jsonl` 与会话目录 `<sessionId>/` 为准。项目目录编码为：将 cwd 中每个非 `[A-Za-z0-9]` 字符替换为一个 `-`。Windows 上该名称不区分大小写。

### 2. 认证就绪使用 `claude auth status`（M1.1-Q3）

- 只读执行 `claude auth status`，解析 JSON 中的 `loggedIn` 与 `authMethod`。
- 绝不读取 `~/.claude.json`、`.credentials.json`、系统钥匙串或任何令牌文件；平台只关心“目标设备是否已就绪”，凭据始终留在目标设备。
- 以下情况一律判为未就绪并记录原因：非零退出、非 JSON、缺少 `loggedIn`、`loggedIn` 不为 `true`。
- `PlanRestore` 在 `AuthReady == false` 时返回 `ErrAuthNotReady`，提示用户在目标设备执行 `claude auth login`。
- 探测有界：3 秒超时、关闭 stdin、不分配 PTY、输出上限 64 KiB（长工作区路径下的认证 JSON 会超过 512 字节），超过上限明确报错。版本越界时**不执行**认证探测；不保存认证输出或凭据。
- 只有 `--version` 与 `auth status` 两个有界只读探测会被调用；它们不是 Agent 启动。

### 3. 平台矩阵

| 平台 | 状态 | 说明 |
| --- | --- | --- |
| Windows | 已实测导出 | 真实会话导出通过；cwd 大小写不敏感，使用 `EqualFold` 与分隔符归一化。 |
| Linux | 已实测恢复 | WSL Ubuntu + 原生 Linux CLI `2.1.316` 恢复通过（65 行、33 条 cwd 全部重写）；原生 `--resume` 人工确认待执行。POSIX 路径大小写敏感。 |
| macOS | 同一 POSIX 路径，本轮未实测 | 不得对外宣称已支持；复测后再更新本表与里程碑文档。 |

### 4. 原生恢复探针结论

Claude Code 2.1.317 在单台 Windows 上的探针（[记录](../archive/m1.1/native-probe-matrix.md)）：

- 只保留主 transcript 时 `--resume` 与新回合通过；缺主 transcript 时 CLI 退出码 1。运行中移除 subagent 伴随文件仍可恢复。file-history、session-env、shell snapshots、home 级 `history.jsonl` 未被 CLI 生成，是否必需未定。
- 主记录放在源 cwd 编码目录时，CLI 仍按会话 ID 恢复，但新记录追加到源编码路径。打包必须把文件放在目标 cwd 的编码目录，不能依赖 CLI 容错。
- 待验证：Happier 在项目目录名超过 120 字符时改用截断名加路径 SHA-256 前 16 位，本项目 `EncodeProjectDir` 没有长度上限。若真实 CLI 对长路径另有规则，恢复文件会落在 CLI 不追加的目录，需用长 cwd 实测。

## 未采用的方案

- **Claude Agent SDK 的 `SessionStore`**：它是 TS/Python SDK 能力，Go Runner 需要额外桥接并引入第二种运行时；官方说明镜像写入失败不打断 Agent，读取接口可能只返回压缩后的上下文链。首版直接搬移原生 JSONL，并按明确的 session ID `--resume`。
- **代管 claude.ai 登录**：Claude 计划登录下 `claude -p` 与 Agent SDK 计入订阅额度，官方不允许未经批准的第三方产品提供 claude.ai 登录（2026-10 核对）。AgentRepo 只调用设备上已登录的 CLI，不提取、复制或集中托管 OAuth token。

## 后果

- 版本区间是硬锁：升级 Claude Code 后若未复测，导出与恢复都会显式阻断，而不是静默产生空白会话。目标 CLI 低于记录写入版本但仍在区间内时只产生 `Plan.Warnings`，不阻断。
- 恢复目标只接受已验证平台（当前 Windows、Linux）。在 macOS 上计算或应用恢复计划会返回 `ErrTargetOSMismatch`，即使 macOS 作为**源**的清单可以通过校验；实测并更新本 ADR 前不得放开。
- 认证探测失败不会自动降级；用户必须先在目标设备完成原生登录。
- 原生记录中的嵌套绝对路径（如 `attachment.snapshot.workingDirectory`）不做启发式重写，只重写每条顶层记录的 `cwd`。真实探针负责验证恢复是否完整；若失败，只对 CLI 实际读取的字段做窄范围补充。
- 状态包只包含 `projects/<encoded>/<sessionId>` 子树，凭据、`settings*.json` 与整份 home 不在清单内。会话目录内若出现 `.credentials.json`、`auth.json`、`settings*.json`、`.env` 等凭据形状文件，导出会排除它们并产生 `ExportResult.Warnings`，上传路径不会收到其内容。
- 会话正文不做内容级脱敏：若用户在历史中粘贴过令牌，该文本会随原生记录进入状态包。逐行改写正文会破坏原生格式并让 `resume` 失效，因此这里只保证**凭据文件**不进入状态包；目标设备完成恢复后应按需清理历史。

## 版本升级复测清单

发布新的 Claude Code 版本前，逐项完成：

1. 在源设备与目标设备确认 `claude --version`、`claude auth status` 的输出结构未变。
2. 按 [scripts/recovery-probes/README.md](../../scripts/recovery-probes/README.md) 在 Windows → Linux（WSL）各跑一次真实探针，确认恢复出的原生会话可以 `--resume`。
3. 更新 `internal/agents/claude/state.go` 中的 `MinCLIVersion` / `MaxCLIVersion`，以及本 ADR 与探针记录。
4. 运行 `go test ./internal/agents ./internal/transport/hubclient ./internal/runner` 与真实探针测试。
5. 若新增平台或 Agent，先写新的 ADR，不要直接放宽现有区间。
