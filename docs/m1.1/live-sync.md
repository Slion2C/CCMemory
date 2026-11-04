# 实时投影与事件增量（批次 B）

本文件描述 `internal/runner/livesync`、`internal/runner/canonical.go` 与 `internal/app/runner_live.go` 的实际行为，以及仍未完成的部分。它不改变 lineage 的 chain、expectedHead 或完整行语义，也不推进规范历史头。

## 1. canonical 正文不再走 Step 旁路

- `ProtocolRunner.DeferBodies` 开启时（由 `--delta-interval > 0` 决定），观察者路径只发元数据：无租约时以 Hub 头注册租约（不带 `Lines`），已持有的租约只心跳。Step 不再发送任何 `history.batch`。
- 历史尾部由 `FlushCanonical` 发送。它运行在实时 worker 的 goroutine 上，只用调用方传入的 token 与 runtime，不读写 Step 会修改的字段。
- 每批 `history.batch` 保持原有语义：`ExpectedHead`、`ResultingHead`、完整行、`BatchID = digest(leaseId, expectedHead, resultingHead)`。Hub 的 expectedHead 比较和 lease 校验仍然生效，过期视图只会得到冲突，不会重复写入。
- 每批发送前先按字节计入持久预算，预算不足则不发送。发送前写出计划记录（batchId、leaseId、epoch、runtime 代际、copy、两端头、行数）。
- 丢 ACK 后重试会重建同一批次（同 expectedHead、同 batchId），Hub 的 receipt 保证幂等。

## 2. 投影与增量

- 历史投影（history-only）只含 user/assistant 文本，工具输出与参数不进入投影。CAS kind `history-projection`，信封固定 `canonical=false`、`recoverable=false`。待确认信封保存规划时的 fence，权限变化后丢弃，不在新权限下重放。
- 增量（partial-live）：从已确认游标起算的原生字节范围，上传前脱敏（`SanitizeScope`，`redact.Text`）。游标与前缀哈希仍按原始字节推进，提交时从原生文件重读并校验 `RawSHA256`。
- 依赖：每轮由 adapter 的 `Collect` 枚举当前伴随文件闭包，按原始摘要比较。只上传新增或变化的文件的脱敏副本（kind `event-delta-dep`），清单记录逻辑路径与摘要。

## 3. 引导与预算

- 没有已提交基线时不会自动整包上传。`--live-bootstrap` 才允许自动建立基线（包括改写后的新基线），默认关闭。
- 基线发布前按字节预留预算。
- 预算在 `runner/live/budget.json` 中持久化，重启不重置。
- 计量来自 `BlobClient.OnSend`：每个分块的每次发送尝试（含重试）都按实际字节计费；init 请求体也计费；CAS 去重命中不发送分块，因此只计 init。
- 投影、增量、依赖、canonical 正文以及基线发布共用同一个预算。

## 4. 调度

- 投影防抖 5 秒；增量防抖默认 60 秒（`--delta-interval`），增量到期时先 flush canonical 正文，再提交增量。
- MaxWait 按首次未提交变化计时，持续写入的源仍会按时上传。
- 后台 worker 与 `client.Run` 共用取消信号，停止时最多等待 5 秒。Step 只把快照交给 worker，不等待网络。

## 5. 已验证

- 进程内真实协议（`protocolSetup` 驱动的真实 `lineage.Service` 与 sqlite）：
  - `TestDeferredStepNeverSendsToolBodies`：写入工具输出后，Step 不发送任何包含该输出的 `history.batch`，且所有元数据动作都不带 `Lines`。
  - `TestControlStepSendsBodiesWithoutDeferral`：对照组，关闭延迟时同一 Step 确实发送了工具输出，证明前一个测试不是空测。
  - `TestFlushCanonicalSendsTailChargedAndInChain`、`TestFlushCanonicalLostAckRetriesSameBatch`、`TestFlushCanonicalRefusedBudgetSendsNothing`、`TestFlushCanonicalRejectsOldRuntime`。
- app 增长测试：三轮追加后，canonical 字节每轮只增加追加的记录（约 132 字节），没有整文件重发；CAS 上传每轮约 2.7 KB。
- hubclient：重试计量和去重不计分块字节的测试。
- livesync：脱敏 scope、依赖提交、超过 8 MiB 的覆盖无重叠、提交幂等、重放、预算持久化、防抖。
- 上述包在 `-race` 下通过。

## 6. 仍未完成

1. **停止与手动完整检查点的 flush 切点**：停止时 managed run 的 stop evidence、以及手动完整检查点，还没有先 flush canonical 尾部。目前 canonical 只在增量到期时 flush。
2. **托管运行（managed run）**：`DeferBodies` 只对 `Lease.Mode == "observed"` 生效。Runner 自己启动的托管运行仍然实时发送正文，这一旁路尚未关闭。
3. **Hub 原子发布动作**：Hub 不在事务内校验 lease、epoch、runtime 代际、copy 与 expectedHead 来发布 projection/delta/baseline 元数据。CAS 上传只是 staging，不是 ACK。
4. **远程读取与前端**：没有按 lineage 分页读取 projection/delta 的端点，前端也没有 history-only 视图。
5. **Hub 侧 checkpoint 验证**：Hub 仍信任 Runner 上报的 `recoverability` 字符串。
6. **Codex 附件**：未实现。
7. **真实 HTTP 集成**：上述测试使用进程内的真实 lineage 服务，没有经过 HTTP 与真实 Hub 进程。
8. **canonical 规范化行的计量**：`ReadTranscript` 产出的行是规范化后的记录，不一定等于原生文件字节；预算按这些行计费。
