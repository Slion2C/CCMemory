# 执行权与停止证明（#24）

本页记录 #24 的 Hub 持久状态机、Runner 幂等执行、Windows Job 停止证明与历史围栏。#25 已接入目标预检、恢复导入、网页接力、持久输入队列和远程终端桥接，见 [网页接力与远程终端](../../design/same-agent-handoff.md)。真实双机、真实 Agent 的验收仍属于 #26。

## 身份与持久化

平台 `Execution.Key` 在交接中不变。每个 `Run` 绑定 `deviceId / runtimeId / nativeKey / ownerVersion`，每个 `Handoff` 保存源 Run、固定目标 Run、停止证明和状态。`ownerVersion` 只在已有完整停止证明后激活目标时递增。输入锁的 `inputLockVersion / inputHolder` 独立管理，停止或转移执行权会撤销输入锁。

SQLite migration 0008 保存执行聚合、原生会话绑定以及全局 `run_id / handoff_id` 去重键。绑定不随设备目录快照消失；同一原生会话不能注册为另一个平台会话来绕过独占。状态迁移和历史写入使用同一个 SQLite 单写事务边界：历史在写消息、游标、事件前核验当前 RunClaim，不能先校验、转移运行权后再落盘旧批次。

| 当前状态 | 事件 | 结果 |
| --- | --- | --- |
| 无 Run | start | 唯一 starting Run，版本 1 |
| starting | permit / running | 校验许可 / 确认 running；重试不新建进程 |
| running | handoff | 源 stopping，固定目标，撤销输入锁 |
| stopping / stop_unknown | 完整 stopped 证明 | 源 stopped，交接 ready；尚未递增执行权版本 |
| stopped + ready | activate | 版本 +1，唯一目标 starting；重复 activate 返回原结果 |
| 未确认停止的 Run | 断连、Runner 实例变化、Hub 重启 | stop_unknown，禁止新启动与自动接管 |

已持久化的 ready 证明可跨 Hub 重启保留。未知停止状态没有人工强制夺权入口，也没有租约过期接管；只有持有原监督句柄的同一 Runner 实例能继续完成已有交接的停止证明。运行权、历史和终端控制请求中的旧 Claim 返回 409；HTTP 带 `X-AgentRepo-Fenced: stop`，WSS 返回 `fenced`，Runner 停止对应受控操作。

## Runner 执行与停止顺序

Runner 持有 `server.lock`，在启动前将许可写入 `runner/runs/<sha256(run_id)>.json` 并刷盘。相同 run_id 只允许查询或重发运行确认；崩溃遗留 starting 凭据不再次启动。运行确认丢包也不创建第二个 Worker。

受管 Codex 终端在本机 CLI 的 `--help` 明确支持时添加 `--no-daemon`，包括新建与恢复会话。这样使用当前 Worker 下的前台进程，而不连接共享后台服务；也避免深层恢复 home 导致后台 Unix socket 路径超过长度限制。不修改原生目录、登录信息或权限设置；不支持该参数的旧 CLI 保持原有调用方式。

Windows 先以挂起、隐藏方式创建 Worker，再加入禁止逃逸、关闭即杀死的 Job，最后恢复线程。Job 覆盖 Worker、PTY Agent 及其后代。停止顺序：

1. 认证调用 Worker 的 `/pause`，不可逆关闭键盘和尺寸输入。
2. 终止 Job，等待 Worker 根进程退出，并查询整个 Job 的 `ActiveProcesses == 0`。
3. 清理有系统停止证据的本地启动登记，允许以后交接回此原生会话。
4. 刷完所有完整 JSONL 行，等待 Hub durable ACK；游标未到文件末尾或末行未闭合则阻断。
5. 使用现有原生状态引擎上传完整文件闭包与 manifest，再持久保存并提交停止证明。

Hub 再次验证源设备、运行实例、清单身份、CAS 中全部文件的哈希及会话引用，主文件大小必须等于最终历史偏移，事务内核对最终历史头哈希与游标。任一阶段失败均不进入 ready。原生包保真与凭据文件排除沿用 ADR-0001/0002；已解析历史上传副本继续使用 #21 的脱敏规则。

非 Windows 平台明确拒绝受管执行；不把无监督的普通进程组视作已验证实现。Job 之外由用户自行启动的进程不在证明范围内。

## #25 接入接口

`GET /api/hub/executions`：管理员读取全部执行聚合；设备令牌只读取与该设备有关的聚合。Runner 在扫描周期读取命令状态。

`POST /api/hub/executions/{platform-key}` 接收 `ExecutionRequest`：

- 管理员：`start`（Run）、`handoff`（handoffId + 固定目标 Run）、`activate`（handoffId）、`input`（inputHolder + 旧 inputLockVersion）。
- 当前在线 Runner：`permit`、`running`、`stopped`、`control`，均附带完整 Claim；`stopped` 还需要 handoffId 和 StopEvidence。

调用方在 start 前准备已有原生会话，在 handoff 前完成目标预检，在 activate 前完成目标恢复导入。Runner 找不到指定原生会话会拒绝启动，绝不降级成新会话。这里的 `control` 是输入路由的围栏检查接口，不发送 PTY 字节；网页接力已通过事务内的 `Executions.Control` 将检查与有超时限制的远程写入串行化，完整流程和新增接口见 [handoff.md](../../design/same-agent-handoff.md)。

## 本地验证

- 真实临时 SQLite、CAS、双模拟 Runner 经 HTTP/WSS 验证并发交接、历史与快照门禁、停止和激活重放、旧权围栏、重启保守阻断、输入锁独立性。
- 实际 HTTP 客户端模拟运行确认丢失，多路重试只创建一个假进程。
- Windows 真实 Job 与子进程测试，以及真实隐藏 Worker + 假 Agent 的停止、重复停止、同一原生会话重新启动测试。

上述测试不调用模型，不代表真实双物理设备或登录后原生续聊已验收。
