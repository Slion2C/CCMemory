# M1.0 本地会话管理文档

本目录集中存放 M1.0（R01 本地目录、R02 本地交互）的实现说明与验收材料。产品范围、里程碑和总体架构仍由上级目录的文档维护。

| 文档 | 内容 |
| --- | --- |
| [本地会话管理使用说明](local-session-management.md) | 继续/新建会话、启动参数、启动状态、互斥与 `unknown` 确认 |
| [网页实时终端协议](local-terminal-protocol.md) | 浏览器与 Worker 共享同一 PTY 的通道、帧格式、输入开关、Ctrl+C、尺寸与背压 |
| [原生记录告警分类](native-warnings.md) | 扫描与历史读取中 `corrupt`、`truncated`、`unsupported`、`oversized`、`invalid_id` 等告警 |
| [端到端验收包](acceptance-m1.0.md) | 自动化验收场景，以及真实 Codex / Claude 的保存 → 退出 → 恢复 → 继续清单 |

## 边界与上游文档

- [产品需求](../requirements.md)：R01、R02 的待办、边界与验收要点。
- [里程碑](../milestones.md)：M1—M4 的发布切片、依赖与退出条件。
- [总体架构](../architecture.md)：长期组件边界。
- [技术栈选择](../technology-stack.md)：技术选型与验证门槛。
- [产品边界](../../PRODUCT.md)、[界面约定](../../DESIGN.md)：当前可运行范围与两栏界面。

## 状态

M1.0 已在集成分支 `feat/m1.0-local-sessions` 实现并通过自动化验收；真实 Agent 验收清单（[验收包第 4 节](acceptance-m1.0.md)）尚未执行。更新日期：2026-10-31。
