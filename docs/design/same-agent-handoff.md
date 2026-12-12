# 同 Agent 网页接力与远程终端

本文描述同一 Agent 在不同设备间的接力。跨 Agent 交接是另一条流程，见 [跨 Agent 会话交接](cross-agent-handoff.md)。

Hub 的会话面板现在可以在原设备启动受管会话、查看远程终端并显式获取输入锁，也可以选择目标设备和绝对工作目录发起接力。远程查看不会迁移执行；面板始终显示当前执行设备。受管进程由 Windows Job 或 Linux PID namespace 监督；代码与 Git 分支由用户预先同步。

## 流程

`source → target → stopping → importing → starting → complete`，错误保存在 `failed`。

1. 源 Runner 只读检查实际工作区，必须有可归一的 Git 远程、确定 HEAD、干净状态；导出用于预检的完整原生文件包。此时不暂停 Agent。
2. 目标 Runner 下载此会话清单内的文件，校验哈希，执行版本与认证探针，检查同仓库同 commit 干净工作区，再计算恢复计划。预检不写目标原生目录。
3. 完整预检通过后才进入 #24 停止流程。停止前再次检查源工作区；停止证明、历史 ACK 和最终文件包均就绪后继续。
4. 目标针对最终包重新检查与计划，再按已有原生状态引擎导入；成功才激活新的 Run。
5. 源端已停止且快照上传完成后可以离线，导入失败按同一交接 ID 重试，不需要重新联系源端。

目标启动失败只有在证明没有启动进程或 Windows Job 整棵进程树已退出时才允许重试；同一交接下分配新的 Run ID 和运行权版本。无法证明停止的失败继续锁定为 `stop_unknown`。Runner 持久记录失败报告，响应丢失时重发报告，不重放启动。

目标已有不同内容的原生会话文件仍由恢复引擎明确阻断，不能用网页覆盖未知文件。因此 A→B 产生新历史后再回到保留旧文件的 A，目前会被阻断；安全替换和真实往返验收仍需后续处理。目标登录凭据不传输，必要附件缺失、版本不兼容和登录未就绪均会显示具体原因。

## 跨 Runner 的路径说明

原生恢复只重写顶层 `cwd`，历史里的工具参数、工具输出和摘要文本仍保留源 Runner 的绝对路径。为了让恢复后的模型知道这些路径指向哪里：

1. 恢复把原生会话写到不同的绝对路径时，Runner 在该 lineage 的托管 home（`runner/homes/<key>/<agent>`）写入 `.agentrepo-path-note`，内容为源工作目录、当前工作目录和「历史中的源绝对路径可能已不存在，请以当前工作目录为准」。
2. 终端 worker 启动 Agent 时读取该文件，经 `AGENTREPO_PATH_NOTE` 传给注入的 hook 命令；支持进程级 hook 的 Agent（当前为 Claude）在 `SessionStart` 时把它作为 `hookSpecificOutput.additionalContext` 返回，`--resume` 会把该上下文并入会话。历史字节不做任何改写。
3. 直接回到原目录启动、或恢复后源与目标路径相同时，删除旧说明，避免过期映射。
4. 说明只写托管 home；导入会话可能共享用户真实 home，真实 home 永不写入。没有进程级 hook 注入的 Agent（如 Codex）暂不获得该说明。

## 输入与远程终端

Runner 主动连接 Hub 的受认证 WebSocket，同时连接本机 Worker；Worker 的回环地址和访问凭据不发给浏览器。Hub 将流绑定到完整 RunClaim，并持续验证执行权和浏览器权限。

终端连接被拒绝不会终止进程监督器；接力停止仍由执行流程收集完整证明。执行 HTTP 响应丢失时，Runner 保留健康的控制连接，下次扫描重新查询已提交状态；不会将一次响应失败当成设备离线或重放进程启动。

浏览器默认只读；“获取输入锁”显式接管输入，切换输入者不改变运行权。键盘、Ctrl+C 和尺寸调整都经过 Hub 运行权及输入锁检查。最近 1 MiB 输出可重放；每个浏览器输出队列有界，慢客户端被断开，不阻塞 Agent。

交接期间“接力后发送”的文本存入 SQLite，并按顺序等待目标运行就绪。Hub 在投递前持久绑定 Run ID，Worker 按输入 ID 去重，确认后标记 delivered。若进程退出导致投递结果不明，不能把已投递但未确认的输入重发给另一个 Run。队列最多保留 1024 条记录，单条 64 KiB，未确认输入总量不超过 1 MiB。它确认的是 PTY 接收字节，不是模型已完成任务。

## 身份与输入锁

`Execution.Key` 在接力中不变；`ownerVersion` 只在已有完整停止证明后激活目标时递增。输入锁（`inputLockVersion` / `inputHolder`）独立管理，停止或转移执行权会撤销输入锁。旧 Claim 的运行权、历史和终端控制请求返回 409：HTTP 带 `X-AgentRepo-Fenced: stop`，WebSocket 返回 `fenced` 帧。

## 接口

沿用 `POST /api/hub/executions/{key}`，新增管理员操作 `prepare`（handoffId、固定目标 Run、targetCwd）、`retry`、`queue_input`。Runner 报告 `transfer_report`、`start_failed`、`stop_blocked`、`reserve_input`、`ack_input`。

管理员 `start/handoff/activate/input` 与 Runner `permit/running/stopped/control` 都附带完整 Claim。Runner 找不到指定原生会话时拒绝启动，绝不降级为新会话。

`GET /api/hub/executions/{key}/package/{sha256}` 只允许本次目标 Runner 下载所选清单闭包；不授予整个 CAS 访问权。

`GET /api/hub/executions/{key}/relay` 是执行 Runner 的输出/输入通道；`.../terminal` 是授权浏览器入口。浏览器复用现有终端帧协议，Hub 裁决输入锁。

## 手动验收

启动独立 Hub 和两台已配对的 Runner（Windows 或 Linux）。两端准备同一远程仓库、同一提交且干净的工作区；分别完成 Agent 原生登录。在源端准备一个已正常退出的测试会话。

1. Hub 中打开该会话，点击“在设备启动”，确认远程终端可只读查看；获取输入锁后发送测试消息。
2. 点击“接力到其他设备”，选择目标和目录。先故意让目标工作区有改动，确认预检失败且源仍运行。
3. 恢复干净状态，按原交接重试。观察阶段进度，期间向输入队列保存一条消息。
4. 确认执行设备变为目标，输入只在目标就绪后出现，源不会自动重启。用第二个浏览器窗口检查输入锁转移。

自动化测试使用隔离 Git 工作区、SQLite/CAS、真实 Hub/Runner/Worker 与假 Agent；不调用模型。实际双物理设备、登录后模型续聊验收仍属于 #26。

## 非 Git 工作区

托管工作区可能不是 Git 仓库（例如 `repoKey` 为 `local:` 的会话）。检查点会附加**目录快照**（`CodeBinding.kind=directory`），跨 Runner 恢复时解包到目标空目录，不要求 Git。用户可随时从会话状态行的「初始化 Git」向导把该工作区升级为 Git 仓库：向导先预览纳入/排除的文件，再执行 `git init` + 初始提交，并立即在初始化那台 Runner 上保存检查点。初始化后新的检查点走 Git 独立代码包路径；目标仍是普通目录时按目录解包。
