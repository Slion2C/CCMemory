# 恢复探针与上传边界（批次 A）

本文件记录 `internal/agentstate/recovery.go` 的规则与探针边界。它不改变 manifest 格式或线上协议。

## 三个独立事实

- **文件可读取**：采集到的每个文件都是普通文件且能打开。
- **历史完整**：适配器声明的依赖全部为 `verified`。
- **原生 resume 成功**：在隔离 home 中执行原生 resume，并得到 `passed`。

只有三者同时成立，报告才是 `Ready=true` 且 `recoverability=verified`。版本输出、帮助文本和 `auth status` 都不能作为 resume 证据。

## 依赖状态

| 状态 | 含义 |
| --- | --- |
| `verified` | 采集或导出代码已检查该断言。 |
| `partial` | 文件已采集，但完整性或必要性未经探针证明。 |
| `unavailable` | 已知缺失或损坏。 |

未知状态一律按 `partial` 处理。

## 当前适配器声明

- **Claude**：`main-transcript` 为 `verified`。`session-companions` 在存在伴随文件时为 `partial`，没有伴随文件时为 `verified`。`home-outside-project` 固定为 `partial`，因为 `file-history`、`session-env` 等项目目录外数据不在采集范围内。
- **Codex**：`history-base-chain` 为 `verified`，依据是 `collectCodexChain` 在采集时已校验基底闭包与前缀边界。`native-index` 固定为 `partial`，因为 `state*.sqlite` 与 `session_index.jsonl` 未采集。

因此，在没有新的探针证据之前，两个 Agent 的包都不会被标为 `READY` 或 `recoverable=verified`。

## 探针边界

- `ResumeProbe` 接口在隔离 home 中执行一次原生 resume。默认实现 `UnprovenResumeProbe` 从不启动 Agent，结果恒为 `unproven`。
- `Engine.InspectRecovery` 只在文件全部可读后调用探针。探针 home 与源 home 相同或位于其内部时返回 `ErrProbeHomeIsSource`。
- 探针运行失败记为 `unproven`，不记为 `failed`。基础设施错误不能证明恢复失败。

## 上传边界

- Codex 只采集 `sessions/` 与 `archived_sessions/` 下的 rollout 闭包，不采集索引、历史、认证或锁文件。
- Claude 只采集 `projects/<编码 cwd>/` 下的主 JSONL 及其会话目录，并排除凭据形状的文件名。

## 未验证项

- 本批次没有执行真实 Claude Code 或 Codex 的 resume，因此没有任何 `passed` 证据。
- 本机 Claude Code 为 2.1.318，不是固定的 2.1.317。
- Claude 项目目录外的依赖与 Codex 原生索引是否影响 resume，尚未验证。
