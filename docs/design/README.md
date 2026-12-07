# 核心设计

本目录是各功能的现行设计与规则。总体架构、需求、里程碑和运维文档在 [docs/](../) 根目录，决策与被否决方案在 [adr/](../adr/README.md)，过程记录在 [archive/](../archive/README.md)。

## 会话执行与同步

| 文档 | 内容 |
| --- | --- |
| [execution-protocol.md](execution-protocol.md) | 会话执行与同步协议：不变量、术语、副本与租约状态（入口，先读） |
| [lineage-protocol.md](lineage-protocol.md) | 执行协议框架的已实现部分：能力、代码边界、API、迁移、维护设备 |
| [lineage-decision.md](lineage-decision.md) | `internal/sessions/lineage` 纯决策面的模式与迁移进度 |
| [hub-sessions.md](hub-sessions.md) | Hub 会话、Runner 导入与监听、新建与删除 |
| [checkpoint-branches.md](checkpoint-branches.md) | 分歧先保留为待处理检查点分支 |
| [live-sync.md](live-sync.md) | 实时投影与事件增量、引导预算与调度 |
| [live-status-diagnostics.md](live-status-diagnostics.md) | Live 发送通道诊断与 Hub 采样视图 |
| [runner-stop.md](runner-stop.md) | Runner 隐藏停止与停止证明 |
| [connect-only.md](connect-only.md) | 仅遥控会话策略、按需终端转发与结构化审批 |

## 接力与交接

| 文档 | 内容 |
| --- | --- |
| [same-agent-handoff.md](same-agent-handoff.md) | 同 Agent 跨设备网页接力、输入锁与远程终端 |
| [cross-agent-handoff.md](cross-agent-handoff.md) | 跨 Agent 会话交接：摘要、目标创建、失败与重试 |

## 检查点、代码与工作区

| 文档 | 内容 |
| --- | --- |
| [checkpoints.md](checkpoints.md) | 代码与上下文检查点的保存、恢复、维护与灾备 |
| [workspace-supplements.md](workspace-supplements.md) | 代码环境与会话内容分离：Git LFS、Hub 工作区补充包与大文件分层 |
| [code-checkpoint.md](code-checkpoint.md) | `internal/codecheckpoint` 独立代码包的 API、纳入与排除规则 |
| [code-reclaim.md](code-reclaim.md) | 代码恢复尝试的预览与显式退役 |
| [project-workspaces.md](project-workspaces.md) | 项目工作区与会话代码合并 |
| [local-worktrees.md](local-worktrees.md) | Local 模式本机 Git 工作树：列举、创建、删除与只读提交图 |
| [repository-identity.md](repository-identity.md) | 跨设备仓库身份与授权匹配 |
| [native-recovery-evidence.md](native-recovery-evidence.md) | 原生恢复证据与上传边界 |

## 终端与前端

| 文档 | 内容 |
| --- | --- |
| [terminal.md](terminal.md) | 网页实时终端协议：帧格式、输入权、Ctrl+C、重放与背压 |
| [chat-view.md](chat-view.md) | 对话视图：结构化 Transcript 渲染与输入回写 |
| [agent-hooks.md](agent-hooks.md) | Agent 进程级 Hook 注入：活动态上报与 sessionId 绑定 |
| [frontend-refresh.md](frontend-refresh.md) | 前端数据刷新 |

## 网络接入

| 文档 | 内容 |
| --- | --- |
| [tailnet-embedding.md](tailnet-embedding.md) | `--tailnet` 内置 Tailscale 节点：能力边界与待实机验证项 |
