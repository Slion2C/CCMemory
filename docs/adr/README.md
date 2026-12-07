# 架构决策记录

本目录按编号保存已作出的架构决策，以及被否决的备选方案与理由。ADR 记录**决策当时**的判断，不回写成现行规则；现行规则以 `docs/design/` 与 `docs/` 根目录文档为准，两者冲突时以更新的一方为准并在 ADR 中追加修订说明。

- 新增 ADR 使用下一个四位编号，文件名形如 `00NN-<短横线主题>.md`。
- 状态取值：`提议`（待验证）→ `接受`（已决策）→ `已取代`（指向新 ADR）。已取代的 ADR 保留原文，不删除。
- 每个 ADR 首行给出标题与状态，状态包含日期与已验证范围；范围未验证的部分要写明，不能当作已完成。

## 执行协议与模块架构

| ADR | 主题 | 状态 |
| --- | --- | --- |
| [0001](0001-first-agent-combination.md) | 首个 Agent 组合与认证就绪探针 | 已接受（M1.1） |
| [0002](0002-codex-native-state.md) | Codex 原生会话与历史基底链恢复 | 已接受（跨设备验收待完成） |
| [0003](0003-session-execution-protocol-details.md) | 会话执行与同步协议细节 | 接受（两次修订） |
| [0004](0004-orchestration-engines.md) | Runner 与 Checkpoint 编排引擎 | 接受，Phase A 已实施 |
| [0005](0005-capability-modules.md) | 能力模块与读写分离 | 接受，分阶段实施 |
| [0006](0006-cross-agent-handoff.md) | 跨 Agent 会话交接 | 接受，首版已实施 |

## Agent 接入

| ADR | 主题 | 状态 |
| --- | --- | --- |
| [0007](0007-opencode-agent.md) | OpenCode 接入边界与原生状态策略 | 提议 |
| [0008](0008-agy-agent.md) | Antigravity CLI（`agy`） | 提议 |
| [0009](0009-pi-agent.md) | Pi（`pi`） | 提议 |
| [0010](0010-grok-agent.md) | Grok CLI（`grok`） | 提议 |

## 与其他文档的关系

| 需要了解 | 去哪 |
| --- | --- |
| 协议与功能的现行规则 | [核心设计](../design/README.md) |
| 目标模块边界与实施阶段 | [目标模块架构](../module-architecture.md) |
| 当前目录与包职责 | [目录结构](../directory-structure.md) |
| 已被取代的过程记录 | [归档](../archive/README.md) |
