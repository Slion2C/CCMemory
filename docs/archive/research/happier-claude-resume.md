# Happier 的 Claude 原生会话恢复

核对日期：2026-11-04；固定源码：`happier-dev/happier@c1e74e521fa2e725702ae21b472afe46a9d2d6c6`。本次仅读取源码，未执行上游程序或测试，未读取本机认证；不代表最新发布版本的运行验证。

## 恢复链路

这条 handoff 实现迁移 Claude 主 transcript，然后在目标目录用同一个原生 session ID 恢复。它没有 Codex 的 `history_base` 递归链处理。
[Claude bundle 类型](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/session/handoff/types.ts#L25-L30)、[恢复计划](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/backends/claude/handoff/importClaudeSessionBundle.ts#L37-L51)。

1. **找到源 transcript。** 优先尝试 direct-session 元数据中的 `configDir/projects/projectId/<sessionId>.jsonl`，再尝试显式 `claudeTranscriptPath`；普通回落按会话工作目录计算项目目录。另有专供 E2E 的 fake-log 分支，不能算真实恢复证据。
   [路径选择](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/backends/claude/handoff/exportClaudeSessionBundle.ts#L7-L88)。
2. **导出一个文件。** bundle 只记录 provider、原生 session ID 和主 JSONL 的完整字节范围 `[0, stat.size)`。这个入口没有收集 `<sessionId>/subagents/`、`tool-results/` 等伴随文件，因此不能说它完成了这些文件的迁移。
   [导出实现](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/backends/claude/handoff/exportClaudeSessionBundle.ts#L90-L105)。
3. **放入目标项目目录。** 路径为 `<目标Claude配置目录>/projects/<目标cwd编码>/<sessionId>.jsonl`。原 session ID 保留，包含路径分隔符的 ID 被拒绝。写入使用临时文件加原子替换，注释明确要求替换物理文件身份，让增量读取器辨别“整个文件替换”和“追加”。
   [导入与替换](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/backends/claude/handoff/importClaudeSessionBundle.ts#L10-L36)。
4. **启动原生恢复。** 导入返回 `directory: targetPath`、`agent: 'claude'`、`resume: 原sessionId`。已核对的 local launcher 为已有会话构造 `--resume <id>`，spawn 使用目标 `cwd`；不能将这一入口推广为所有 SDK/unified 模式的完整启动链。
   [恢复计划](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/backends/claude/handoff/importClaudeSessionBundle.ts#L44-L50)、[local resume 参数](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/backends/claude/claudeLocal.ts#L287-L303)、[spawn cwd](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/backends/claude/claudeLocal.ts#L448-L453)。

## 路径、cwd 与认证边界

目标 project ID 从绝对路径计算，存在时尝试 realpath；非字母、数字、连字符替换为 `-`。编码长度超过 120 时，改用截短的目录名和路径 SHA-256 的前 16 个十六进制字符。因此不能简单概括成“永远把路径斜杠改成横线”。
[project ID 算法](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/backends/claude/utils/path.ts#L9-L42)。

importer 没有解析或改写 JSONL 内的 `cwd`：文件切片路径直接复制字节；兼容的内联 Base64 路径则按 UTF-8 解码后写入。目标 cwd 由目录位置和启动参数传递。这是源码策略，不是“所有 Claude 版本忽略历史 cwd”的证明。
[文件内容处理](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/backends/claude/handoff/importClaudeSessionBundle.ts#L22-L35)。

配置目录优先取 `CLAUDE_CONFIG_DIR`，其次 `HAPPIER_CLAUDE_CONFIG_DIR`，否则取目标 home 下 `.claude`；恢复环境只在有 override 时投影为 `CLAUDE_CONFIG_DIR`。这些函数选择目标运行配置目录，没有把源认证打包进去。目标 Claude 登录仍是独立前提。
[override 优先级](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/backends/claude/utils/resolveClaudeConfigDirOverride.ts#L2-L7)、[默认目录](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/backends/claude/utils/resolveConfiguredClaudeConfigDir.ts#L7-L9)、[环境投影](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/backends/claude/utils/resolveClaudeConfigDirEnvOverlay.ts#L3-L11)、[认证边界](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/docs/content/docs/sessions/session-handoff.mdx#L70-L77)。

## 与 AgentRepo 当前实现的区别

本次只读核对的 AgentRepo 工作区中，`State.Collect` 收集主 transcript 和会话目录伴随文件；分类包含 subagent transcript、metadata、tool-results，且过滤凭据名、拒绝符号链接。恢复 transcript 时只改顶层 cwd 字符串，其他字节保持原样。这比上述 Happier bundle 的单文件范围更广，不应因为参考 Happier 而退掉现有伴随文件处理。
[收集入口](../../internal/agents/claude/state.go#L108-L136)、[伴随文件处理](../../internal/agents/claude/layout.go#L48-L106)、[cwd 改写](../../internal/agents/claude/rewrite.go#L14-L22)。

可借鉴的是“原生 ID、目标项目目录、目标配置目录、原生 resume”四者一致，以及原子替换时让观察器识别整文件更新。仍需分别验证普通 transcript、含 subagent/tool-results 的会话、不同 cwd、目标已有同 ID 文件和隔离配置目录；主会话能续聊不等同于所有伴随历史均完整。
