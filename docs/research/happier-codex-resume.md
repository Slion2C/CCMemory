# Happier 的 Codex 原生会话恢复

核对日期：2026-11-04。固定上游源码：`happier-dev/happier@c1e74e521fa2e725702ae21b472afe46a9d2d6c6`。

本次重新读取该固定提交的源码与测试；未安装依赖、执行测试、运行 Happier/Codex 或读取本机认证。网络未能解析当前分支 HEAD，因此这里不声称这是最新提交或已发布版本的实测能力。它补充 [happier-implementation.md](happier-implementation.md) 中的原生恢复细节。

## 结论

Happier 的这条恢复链路是：找到原生 rollout → 收集 `history_base` 依赖前缀 → 传送文件字节 → 写入目标 Codex home → 以原线程 ID 和目标工作目录请求 Codex 恢复。托管聊天记录、原生状态与工作区是分别处理的对象。
[bundle 类型](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/session/handoff/types.ts#L10-L41)、[恢复计划](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/backends/codex/handoff/importCodexSessionBundle.ts#L131-L143)。

它为“会话专属 rollout 是传输核心”提供实现参考，但不能凭此认定任意 Codex 版本在空 home 中都不需要索引或数据库。其文档仍把 Codex handoff 标为 Experimental。
[支持范围](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/docs/content/docs/sessions/session-handoff.mdx#L79-L89)。

## 1. 实际打包哪些文件

- 搜索 `sessions/` 和 `archived_sessions/` 中的 `rollout-*.jsonl`，按原生线程身份筛选；先定向扫描日期目录，无结果时递归扫描。
  [文件发现](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/backends/codex/directSessions/collectCodexSessionRolloutFiles.ts#L114-L168)。
- 目标线程 rollout 使用当时文件全长；每个 `history_base` 按 `thread_id` 递归寻找祖先，只传 `[0, end_byte_offset)`，保留原相对路径。依赖的是历史位置，不能用逻辑 fork 父子关系代替。
  [导出实现](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/backends/codex/handoff/exportCodexSessionBundle.ts#L21-L58)、[测试中的独立 fork 身份](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/backends/codex/handoff/codexSessionBundle.test.ts#L10-L45)。
- 导出拒绝循环、非 paginated 基底、缺失或多候选基底、过短文件及不合法的字节/序号边界字段。这里检查边界字段的数值与文件长度，没有把检查等同于完整解析验证每个前缀的记录边界。
  [校验范围](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/backends/codex/handoff/exportCodexSessionBundle.ts#L24-L48)。

沿这个导出入口的文件集合看，`state*.sqlite`、`session_index.jsonl`、`history.jsonl`、`auth.json`、`config.toml` 均不在传输清单。准确结论是“这条 bundle 实现没有复制它们”；不能推导为“恢复后必然重建它们”或“所有恢复入口均不依赖它们”。
[导出入口](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/backends/codex/handoff/exportCodexSessionBundle.ts#L131-L159)、[文件筛选](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/backends/codex/directSessions/collectCodexSessionRolloutFiles.ts#L140-L165)。

## 2. 目标端怎样处理依赖冲突

导入先检查所有非目标线程的基底文件：目标已有文件必须是普通文件、长度不少于输入前缀，且该完整前缀的 SHA-256 相同；相同则复用，保留目标文件后续记录。任何基底冲突都会在写入 bundle 文件之前报错。目标线程文件被显式排除在这项冲突检查之外，因此这不是所有文件都禁止覆盖的保证。
[冲突检查与写入](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/backends/codex/handoff/importCodexSessionBundle.ts#L100-L129)。

测试源码覆盖了三代链（含 archived 祖先）、只迁移引用前缀、保留目标祖先尾部、缺失基底失败，以及基底冲突时目标原文件不变。本次没有执行这些测试。
[链与尾部保留测试](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/backends/codex/handoff/codexSessionBundle.test.ts#L10-L51)、[失败测试](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/backends/codex/handoff/codexSessionBundle.test.ts#L53-L82)。

## 3. cwd 与原生恢复分别交给谁

该 importer 直接复制字节切片或解码后的字节，没有在这里解析并改写 rollout 的 `cwd`，也没有重算 `history_base.end_byte_offset`。目标工作目录通过返回的 `resume.directory = targetPath` 传递。
[直接写入及恢复目录](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/backends/codex/handoff/importCodexSessionBundle.ts#L121-L143)。

app-server 的 `resumeThread` 构造 `thread/resume` 请求时传入 `threadId`、当前 `cwd`、`persistExtendedHistory` 等参数，响应后执行线程快照 hydration。设置 `strictNativeResumeIdentity === true` 且返回了不同线程 ID 时会报错；不能把这项条件校验说成所有恢复默认开启。
[请求参数及响应处理](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/backends/codex/appServer/runtime.ts#L3973-L4043)。

这与“先改写原生文件里的 cwd，再通过 CLI resume”是不同实现策略。源码只能说明 Happier 把目标 cwd 作为恢复参数交给 app-server；是否能在指定版本、完整历史链及跨平台路径下正确恢复，需要实际 Codex 验证。

## 4. home、认证与已有状态模式

导出移除机器专属的 `homePath`；导入将 runtime home 指向目标配置，并在恢复环境中设置目标 `CODEX_HOME` 与 `CODEX_SQLITE_HOME`。后者未设置时回落到目标 Codex home。这是在目标端选择存储位置，不是复制源端 SQLite。
[源 home 清理](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/backends/codex/handoff/exportCodexSessionBundle.ts#L60-L63)、[目标 home](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/backends/codex/handoff/importCodexSessionBundle.ts#L61-L84)、[SQLite home 解析](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/backends/codex/connectedServices/codexStateFileNames.ts#L5-L12)。

文档把 provider 登录、connected-service 凭据与会话文件迁移分开：handoff 不自动完成目标 CLI 登录；支持的 backend 可以使用 Happier 管理的凭据，但机器本地认证要求仍可能存在。
[认证边界](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/docs/content/docs/sessions/session-handoff.mdx#L70-L77)、[凭据与本地认证](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/docs/content/docs/sessions/session-handoff.mdx#L180-L208)。

另有开发态 `stateTransfer: existing`：跳过导出/传输/导入，要求目标已有原生状态；文档明确提到检查 Codex 原生索引和 rollout。这是与上述 bundle transfer 不同的入口，不能用它证明普通 transfer 也在打包索引。
[已有状态模式](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/docs/content/docs/sessions/session-handoff.mdx#L34-L58)。

## 5. 对 AgentRepo 的可用启发

以下是研究建议，不代表已修改 AgentRepo：

1. 明确区分当前 rollout、`history_base` 引用前缀、会话发现索引、机器配置与认证。验证各自需求，避免从文件存在与否直接推断必要性。
2. 对共享基底做“完整被引用前缀相同”的校验，同时保留目标端多出的合法尾部；不要把短文件头一致当成整个历史前缀一致。
3. 单独验证结构化原生 resume 的收益：请求原线程 ID、传目标 cwd、读回原生身份和历史，再判断目标恢复成功。需要确认 strict identity 的调用配置，而非仅看到 helper 中有条件分支。
4. 保留 AgentRepo 已有的历史闭包与 cwd/偏移处理，再用真实 Codex 做隔离 home 的端到端验证。Happier 的源码和 fixture 测试不能替代 AgentRepo 当前 Codex 版本的运行证据。

建议最小验证矩阵：普通 rollout、三代 paginated 链、archived 基底、目标已有同前缀且带尾部、冲突前缀、缺失基底、不同 cwd、隔离 home 无索引/SQLite，以及返回错误原生线程身份。分别记录文件恢复、历史读取和实际续聊结果，避免把“进程启动”当作“历史恢复”。
