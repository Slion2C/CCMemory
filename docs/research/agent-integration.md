# Agent 接入技术核对

核对日期：2026-10-28。状态：选型研究；本文记录的是当时的只读核对，不是 v2 的实施规格。

> **v2 注记（2026-10-31）**：本文保留作接入事实的参考。与 [已决事项](../decisions.md) 冲突的实施建议已被取代：主路径是托管 PTY 加 JSONL Watcher，而不是下文建议的 `codex app-server --stdio` 或 `claude -p` stream-json（[D1](../decisions.md)、[D2](../decisions.md)）。仓库身份不按 cwd 聚合（[D3](../decisions.md)）。CLI 小版本仍尝试 resume，失败时退回交接包（[D15](../decisions.md)）。检查点携带未提交现场，不再要求双方工作区预先干净（[D9](../decisions.md)）。下文原文不删。

本研究以官方文档及本机 CLI 的只读 `--version`、`--help` 为依据。未读取凭据、启动真实模型请求、安装 SDK 或修改 Agent 环境。

## 建议结论

- 结合维护者熟悉 Go 的前提，Runner 采用 Go，统一实现设备连接、事件落盘、执行权检查与 Agent 适配契约；主语言决定见[技术栈选择](../technology-stack.md)。
- 先以 **Codex app-server / stdio** 验证平台协议与运行生命周期；这是技术验证顺序，不是已具备生产稳定性或跨设备恢复保证。
- Claude 使用 Go 调用结构化 CLI 作为基础路径；只有明确需要 TS SDK 特有能力时才评估桥接，并另行核对版本、认证方式及产品用途。
- 原生跨设备恢复是每个 Agent、版本、操作系统组合的独立能力，必须通过 M1 门槛后才能启用。

> **v2 注记**：上列“先以 app-server / stdio 验证”和“Claude 以结构化 CLI 为基础路径”不作为实施路线。交互式 CLI 跑在共享 PTY 上，历史由 Watcher 读取原生 JSONL。本节之后的协议事实仍用于理解这两条备选接口；官方对 app-server 实验性的说明，也是不把它列为实施路线的理由之一。文中的 “M1 门槛” 对应现在的 M1.5，见 [里程碑](../milestones.md)。

## Codex：app-server 适合平台集成，但须接受实验性边界

OpenAI Docs 将 app-server 用于自定义客户端，覆盖认证、会话历史、审批和流式事件；任务自动化也可使用 TypeScript SDK。[Codex SDK](https://learn.chatgpt.com/docs/codex-sdk)

| 项目 | 官方支持及本项目判断 |
| --- | --- |
| 传输 | 默认 stdio，逐行 JSON；双向 JSON-RPC 2.0 风格，但线上消息省略 `jsonrpc` 字段 |
| 建连 | `initialize` 成功后发送 `initialized`，再调用其他方法 |
| 生命周期 | `thread/start`、`thread/resume`、`turn/start`；流式接收 turn/item 通知 |
| 中断 | `turn/interrupt` 是回合中断入口；中断回合与确认全部子进程停止应分别处理 |
| 类型 | CLI 可以生成对应自身版本的 TypeScript 类型或 JSON Schema |
| 成熟度 | 官方仍将 app-server 命令与 WebSocket 传输标为实验性，不支持生产工作负载；stdio 不解除命令本身的成熟度限制 |

以上协议事实来自 [app-server 文档](https://learn.chatgpt.com/docs/app-server)。建议仅本机 stdio，由 Runner 承担到控制服务器的网络连接，不将 app-server 直接暴露到外网。

`thread/resume` 证明可以恢复可访问的已持久化线程，不等于另一台机器仅凭线程 ID 就能恢复。当前核对资料未建立覆盖所有原生状态的通用跨设备导出/导入合同。[线程恢复](https://learn.chatgpt.com/docs/app-server#start-or-resume-a-thread)

设计要求：先固定 CLI 版本，验证线程存储的完整依赖、历史读取和目标路径处理。不能预先假定复制单个 JSONL 文件就覆盖分页历史、元数据及相关附件。

Codex 适配器需保留原始事件，平台会话 ID 与原生 thread ID 分开记录；CLI 升级先通过兼容性验证，再开放新版本。遇到未识别事件先持久保存并报告，不能静默丢弃后宣称完整同步。

## Claude：结构化 CLI 与 Agent SDK 两条路径

CLI 支持 `-p`、`--input-format stream-json`、`--output-format stream-json`、`--include-partial-messages`、`--resume` 和 `--continue`。适配器应按明确 session ID 恢复，避免“最近一次会话”选错目标。[CLI reference](https://code.claude.com/docs/en/cli-reference)

基础方案是运行受控的 CLI 子进程并解析结构化流，避免解析终端 ANSI 文本。CLI 参数存在不意味着所有交互审批与中断流程已经适配；这些能力仍应逐项验证。

Agent SDK 提供 TypeScript 和 Python 接口。流式输入用于长连接交互，支持追加消息、中断和权限请求；它运行 Claude Code 的 Agent 循环，不是普通 Claude API Client SDK。[SDK overview](https://code.claude.com/docs/en/agent-sdk/overview)、[Streaming Input](https://code.claude.com/docs/en/agent-sdk/streaming-vs-single-mode)

### 原生会话跨主机支持已有官方路径

官方会话文档说明：会话保存对话而非文件系统。跨主机可使用共享 `sessionStore`，或搬移原生会话文件后按 ID resume；旧 CLI 的查找范围不同，不能套用最新行为。[Work with sessions](https://code.claude.com/docs/en/agent-sdk/sessions#resume-across-hosts)

官方 `SessionStore` 合同提供 `append` / `load`；默认项目键取决于工作目录。TypeScript 新版可配置稳定项目目录名称，但有 SDK 最低版本要求，需用锁定版本确认。[外部会话存储](https://code.claude.com/docs/en/agent-sdk/session-storage)

注意：镜像写入失败可能不打断 Agent；子会话恢复还涉及 `listSubkeys`，读取消息接口可能只返回压缩后的上下文链。这些事实意味着平台仍要独立确认完整同步，不能把 Agent 正常运行等同于备份成功。[存储行为与限制](https://code.claude.com/docs/en/agent-sdk/session-storage)

项目建议：M1 先验证 Go 调用 CLI、原生会话停止后导出/恢复；若采用 SDK，优先经小型 TS 桥接实现官方 SessionStore 合同，而不是自行猜测其内部格式。SessionStore 是 SDK 能力，不能声称 Go CLI 路线天然支持它。两条路径都要验证附件、子会话、压缩后的历史和跨路径恢复。

### 认证与订阅不能混同

截至核对日，官方帮助中心的 2026-10-07 更新说明：使用 Claude 计划登录时，Agent SDK 与 `claude -p` 仍计入订阅限制；通过关联 Console 组织的 API key 使用时，按相应 API 额度路径处理。[计划与 SDK 使用](https://support.claude.com/en/articles/15036540-use-the-claude-agent-sdk-with-your-claude-plan)

同时，SDK overview 说明未经批准的第三方开发者不能为其产品提供 claude.ai 登录或套餐限额，并指向 API key 认证。[SDK 集成限制](https://code.claude.com/docs/en/agent-sdk/overview)

两份官方说明分别涉及个人计划使用与第三方产品提供认证，不能推导为任意产品都能复用个人订阅。AgentRepo 默认不提取、复制或集中托管个人 OAuth token；设备自行完成登录。对外产品化的 SDK 路径默认使用 API key 或受支持云提供方，订阅路径另行确认适用范围。

## Runner：TypeScript 与 Go 对比

| 维度 | TypeScript / Node.js | Go |
| --- | --- | --- |
| Agent 接入 | 可直接消费 Claude TS SDK、Codex 生成类型；适合快速迭代协议 | Codex JSON-RPC 可直接实现；Claude CLI 也可调用，使用 TS SDK 需额外桥接 |
| 子进程 | 标准库提供 spawn 和流式 I/O；仍需平台进程监督 | 标准库 os/exec 支持进程与管道；仍需平台进程监督 |
| 交付成本 | 需要 Node 运行时和依赖管理 | 可交付编译后的 Runner；SDK 桥接可能增加第二种运行时 |
| 推荐 | 作为确需 TS SDK 时的可选桥接，额外依赖单独验证 | 当前首选，符合维护者经验；通过结构化 CLI / JSON-RPC 接入 Agent |

Node 与 Go 都不会自动解决子进程树、停止确认或设备失联后的独占运行。[Node child_process](https://nodejs.org/api/child_process.html)、[Go os/exec](https://pkg.go.dev/os/exec)

建议把 `ProcessSupervisor` 与 Agent 协议适配器分开。Go Runner 使用 os/exec 和各系统的进程监督机制；可选 TS 桥接仍由 Runner 监督，不将生命周期和执行权交给桥接自行决定。

## Windows、WSL 与停止语义

Go 的 CommandContext 默认取消处理针对直接进程，不能单独证明所有后代停止；需要等待并核验受控进程树。若采用 Node 桥接，`subprocess.killed` 也只说明成功发送信号。Linux 进程组和 Windows 作业机制分别验证；`.cmd` / `.bat` 包装器需与原生可执行文件区分，不能把退出包装进程当作 Agent 全部退出。[Go os/exec](https://pkg.go.dev/os/exec)、[Node 子进程文档](https://nodejs.org/api/child_process.html)

Windows Job Object 可管理进程组，支持终止作业内进程及最后句柄关闭时终止；还需处理子进程脱离作业等限制。这是候选监督机制，当前尚未实现。[Microsoft Job Objects](https://learn.microsoft.com/en-us/windows/win32/procthread/job-objects)

> **v2 注记**：“当前尚未实现”描述的是 2026-10-28 的核对范围。v2 已把 Windows Job Object 与 Unix 进程组定为进程树监督方式，随 M1.5 的停止与 Force Takeover 验收，见 [架构](../architecture.md#进程监督)。

WSL 是独立执行环境。建议 Runner 与 Agent 运行在同一侧：Windows Runner 管 Windows Agent，WSL Runner 管 WSL Agent；不要把关闭 `wsl.exe` 包装进程当成 Linux 内全部任务已停止的证明。

Microsoft 建议 Linux 命令行项目保存在 WSL 文件系统，并说明跨系统路径与大小写差异；原生路径、工作目录、工具配置不能直接互换。[WSL 文件系统](https://learn.microsoft.com/en-us/windows/wsl/filesystems)

Claude 官方提供 Windows 原生及 WSL 安装路线；Codex 也有 Windows 原生沙箱文档。因此 Windows 支持不应直接等同于“必须 WSL”，每种环境单独申报能力。[Claude setup](https://code.claude.com/docs/en/setup)、[Codex Windows sandbox](https://learn.chatgpt.com/docs/windows/windows-sandbox)

停止协议建议：请求 Agent 中断 → 等待回合结束 → 停止并核验受管进程树 → 保存最终原生状态 → 服务端确认上传完成 → 标记停止确认 → 转移执行权。

强制杀进程后，原生状态可能不完整；只能将已经校验过的版本标为可恢复。心跳超时、RPC 中断成功、父进程退出均不能单独作为交接完成条件。

> **v2 注记**：停止、保存检查点和移交执行权不再绑成一次在线交接。保存可以在本机完成并继续运行；移交只在目标设备恢复时发生。失联时由用户 Force Takeover，而不是在心跳超时后自动转移到下一台设备。强制结束后只能恢复此前已经 READY 的检查点，这一点保留。

## 适配契约建议

每个适配器独立实现或明确拒绝以下能力：

- `probe`：版本、平台、可执行文件和协议能力；不返回凭据内容。
- `start` / `resume`：指定工作目录、原生会话 ID 和当前执行授权。
- `send` / `interrupt`：结构化输入、审批响应、中断及明确的回合结果。
- `readHistory` / `exportState` / `importState`：区分 UI 历史与真正可用于原生恢复的状态。
- `stopAndVerify`：返回停止证据；不能确认时保持停止未知并阻止第二执行者。

平台事件封套携带 `sessionId`、`runId`、执行权版本、来源事件 ID、序号和原始事件引用；服务端确认持久化位置后才更新同步边界。这是 AgentRepo 的设计要求，不是上述 SDK 自动提供的保证。

## M1 最小验证门槛

> **v2 注记**：下表是当时拟定的核对门槛。其中“同一干净 commit”，以及“不兼容时阻止恢复、不降级成空会话”，按 v2 改为：恢复携带检查点里的未提交现场；小版本仍尝试 resume；resume 失败在 M2 使用交接包开启新原生会话，并在界面标明，而不是显示成空会话已恢复。表中“cwd”只作为工具实际工作目录的核对项，不再是仓库聚合键。

| 验证 | 必须达到的结果 |
| --- | --- |
| 同机恢复 | 停止并重启 Runner 后，按明确原生 ID 延续历史、工具结果和后续消息 |
| 同系统双机 | A 完整上传且确认停止，B 在同一干净 commit 上恢复并续写；再返回 A |
| 路径差异 | 不同用户名、盘符、目录下恢复；失败明确报告，成功需验证实际 cwd 与工具路径 |
| 原生完整性 | 长会话、上下文压缩、附件与子会话均纳入能力矩阵；缺失时不宣称完整恢复 |
| 停止完整性 | 运行长命令和后台子进程，交接前证明旧执行不能继续修改受管工作区 |
| 并发与重试 | 两设备同时启动、重放请求、上传响应丢失，仅创建一个有效执行实例 |
| 故障 | 网络分区、Runner 崩溃、控制服务重启后不凭心跳超时自动双开 |
| 版本升级 | 同版本通过后再验兼容版本；不兼容时阻止恢复，不降级成空会话 |
| 跨系统 | Windows ↔ Linux / WSL 单独验收，未通过前不列入 M1 支持范围 |

Codex app-server 若无法接受实验性变更或原生迁移验证不通过，先用 Claude 的官方跨主机路径完成 M1；保留 Codex 协议接入实验，不将结构化新会话伪装为同 Agent 原生恢复。

## 本次核对结果与未验证项

本机只读结果：`codex --version` 为 `codex-cli 0.162.1`，`claude --version` 为 `2.1.296 (Claude Code)`，`node --version` 为 `v24.11.0`。Codex `app-server --help` 可见 stdio、生成 TS / JSON Schema 命令及 experimental 标记；Claude `--help` 可见结构化输入输出、resume 和会话持久化选项。

尚未验证：真实协议握手、模型执行、授权审批、跨设备原生恢复、SessionStore SDK 安装版本、Windows / WSL 进程树停止、附件与压缩历史完整性。CLI 帮助验证仅证明参数存在，不构成功能验收或账户可用性证明。
