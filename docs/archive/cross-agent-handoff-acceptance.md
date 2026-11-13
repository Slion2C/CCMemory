# 跨 Agent 交接真实验收记录（2026-11-08、2026-11-09）

本页从 [跨 Agent 会话交接](../design/cross-agent-handoff.md) 移出，保留当时的环境与结果。


自动化测试使用隔离数据目录、SQLite/CAS 与假 Agent；真实 Agent 验收需要本机已登录的 Claude 与 Codex。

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
