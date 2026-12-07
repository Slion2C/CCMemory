# 归档文档

这里存放已完成或已被取代的过程文档：批次实现记录、诊断报告、迁移说明、设计讨论和外部调研。它们只用于追溯历史决策，不作为现行规则。

现行规则以 `docs/` 根目录、`docs/design/` 和 `docs/adr/` 为准；归档文档中仍有价值的结论已提取到这些文档中。归档文档里的代码链接可能指向已删除或重命名后的文件，读时以「现行位置」列为准。

## 设计与验收过程

| 文件 | 记录内容 | 现行位置 |
| --- | --- | --- |
| [adr-0003-implementation-gap.md](adr-0003-implementation-gap.md) | 协议制定时的代码基线差距（2026-11-03） | [执行协议框架](../design/lineage-protocol.md) |
| [app-orchestration.md](app-orchestration.md) | Phase A 组合根与两个 engine 的拆分记录 | [目标模块架构](../module-architecture.md)、[ADR-0004](../adr/0004-orchestration-engines.md) |
| [cross-agent-handoff-acceptance.md](cross-agent-handoff-acceptance.md) | 跨 Agent 交接真实验收记录（2026-11-08、09） | [跨 Agent 会话交接](../design/cross-agent-handoff.md) |
| [live-sync-verification.md](live-sync-verification.md) | 实时投影与增量同步验证记录（2026-11-05～06） | [实时投影与事件增量](../design/live-sync.md) |
| [m1.1/container-e2e.md](m1.1/container-e2e.md) | 宿主机 Hub + 双容器 Runner 端到端测试的运行方式 | [目录结构](../directory-structure.md) |
| [m1.1/execution-ownership.md](m1.1/execution-ownership.md) | #24 执行权、停止证明与历史围栏 | [执行协议框架](../design/lineage-protocol.md)、[网页接力](../design/same-agent-handoff.md) |
| [m1.1/native-probe-matrix.md](m1.1/native-probe-matrix.md) | Claude / Codex 原生恢复探针矩阵 | [ADR-0001](../adr/0001-first-agent-combination.md)、[ADR-0002](../adr/0002-codex-native-state.md) |
| [m1.1/offline-verification-report.md](m1.1/offline-verification-report.md) | 离线恢复诊断器报告：切片是文件契约，不是可信恢复证明 | [实时投影与事件增量](../design/live-sync.md) |

## 协议讨论

| 文件 | 记录内容 |
| --- | --- |
| [discussions/README.md](discussions/README.md) | 讨论记录索引 |
| `discussions/execution-protocol-debate*.md` | 目标协议形成中的讨论稿与两轮答复 |

规范正文见 [会话执行与同步协议](../design/execution-protocol.md)，细节规则见 [ADR-0003](../adr/0003-session-execution-protocol-details.md)。

## 外部调研

| 文件 | 记录内容 |
| --- | --- |
| [research/agent-integration.md](research/agent-integration.md) | 外部 Agent 集成方案调研 |
| [research/hapi-implementation.md](research/hapi-implementation.md) | HAPI 实现核对 |
| [research/happier-implementation.md](research/happier-implementation.md) | Happier 总体实现核对 |
| [research/happier-checkpoint-storage.md](research/happier-checkpoint-storage.md) | Happier 恢复材料的上传、保存与生命周期 |
| [research/happier-claude-resume.md](research/happier-claude-resume.md) | Happier Claude 原生恢复核对 |
| [research/happier-codex-resume.md](research/happier-codex-resume.md) | Happier Codex 原生恢复核对 |
| [research/open-source-reference.md](research/open-source-reference.md) | 开源实现的停止边界与恢复方式核对 |

调研结论已收敛到 [技术栈与整体架构](../technology-stack.md) 与 [总体架构](../architecture.md)；未采纳的方案保留原文供追溯。
