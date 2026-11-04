# 实时投影与事件增量（批次 B）

本文件描述 `internal/runner/livesync`、`internal/runner/canonical.go` 与 `internal/app/runner_live.go` 的实际行为，以及仍未完成的部分。它不改变 lineage 的 chain、expectedHead 或完整行语义，也不推进规范历史头。

## 1. canonical 正文不再走 Step 旁路

- `ProtocolRunner.DeferBodies` 开启时（由 `--delta-interval > 0` 决定），观察者路径只发元数据：无租约时以 Hub 头注册租约（不带 `Lines`），已持有的租约只心跳。Step 不再发送任何 `history.batch`。
- 历史尾部由 `FlushCanonical` 发送。它运行在实时 worker 的 goroutine 上，只用调用方传入的 token 与 runtime，不读写 Step 会修改的字段。
- 每批 `history.batch` 保持原有语义：`ExpectedHead`、`ResultingHead`、完整行、`BatchID = digest(leaseId, expectedHead, resultingHead)`。Hub 的 expectedHead 比较和 lease 校验仍然生效，过期视图只会得到冲突，不会重复写入。
- 每批发送前先按字节计入持久预算，预算不足则不发送。发送前写出计划记录（batchId、leaseId、epoch、runtime 代际、copy、两端头、行数）。
- 丢 ACK 后重试会重建同一批次（同 expectedHead、同 batchId），Hub 的 receipt 保证幂等。

## 2. 投影与增量

- 状态：history-only / partial。实时投影和增量只写入 live 头，不推进规范 `HistoryHead`，不证明可恢复性，不产生 READY。真实 native resume 尚未完成。
- 历史投影（history-only）只含 user/assistant 文本，工具输出与参数不进入投影。CAS kind `history-projection`，信封固定 `canonical=false`、`recoverable=false`。待确认信封保存规划时的 fence，权限变化后丢弃，不在新权限下重放。
- 发布（`live.publish`）：CAS 对象上传之后，Runner 用同一批次的清单字节调用 `ControlClient.ProtocolLivePublish`。请求携带 lease claim、runtime、copy、run、`expectedHead` 与清单的 `object` 摘要和大小。Hub 据此在事务内校验 fence 与依赖所有权。
- 请求在第一次上传前与待确认信封（投影）或增量任务（增量）一起持久化。重放时发送字节完全相同的请求，batchId 不变。
- 投影：收到 receipt 且 batchId、kind 与批次一致后，才保存投影位置并删除待确认信封。丢 ACK 时保留信封与请求，下一拍重放。
- 增量：任务状态 `planned → scope-uploaded → manifest-uploaded → published`。只有 `published` 之后 `CommitDelta` 才移动游标。
- 回执校验：投影回执必须是 `authority=history-only`、`canonical=false`、`recoverable=false`；增量回执必须是 `authority=partial`、同样的 `canonical=false`、`recoverable=false`，且 batchId 与 kind 相符。不符时返回 `lineage.ErrLiveReceipt`，属于瞬时错误：保留待确认信封或增量任务，下一拍用同 RequestID、batchId 与清单字节重放。HTTP 200 但没有回执也同样处理。
- 只有 Hub 明确返回 `lineage.ErrConflict` 或 `lineage.ErrFenced`，或者本地 fence 失效（`ErrFenceChanged`、`ErrHeadRegressed`），才丢弃待确认状态，下一拍从本地游标重新规划。网络错误、预算不足同样保留状态。
- 没有发布请求的旧增量任务（在请求随任务持久化之前写入的）会被安全丢弃。Hub 从未见过该批次，游标没有移动，下一次规划会重建增量。这样旧任务不会永久阻塞该源。
- 投影与增量重放相互独立：增量重放失败时，本拍仍然执行投影。新的增量规划在重放未完成时等待，因为它会从同一游标开始。
- 规划基线相关的发布（投影 rebase、增量 rebase）需要本源基线的 checkpoint。没有 checkpoint 时不上传任何对象，返回 `errNeedBaseline`。增量的 rebase 由 ledger 中记录的 `livePublished` 与基线 checkpoint 比较得出。
- 发布前重新读取 Hub 的 lineage 状态，因为同一拍中的 canonical flush 可能已经移动头。请求的 `expectedHead` 与 fence 取自这次读取。
- 增量（partial-live）：从已确认游标起算的原生字节范围，上传前脱敏（`SanitizeScope`，`redact.Text`）。游标与前缀哈希仍按原始字节推进，提交时从原生文件重读并校验 `RawSHA256`。
- 依赖：每轮由 adapter 的 `Collect` 枚举当前伴随文件闭包，按原始摘要比较。只上传新增或变化的文件的脱敏副本（kind `event-delta-dep`），清单记录逻辑路径与摘要。

## 3. 引导与预算

- 没有已提交基线时不会自动整包上传。`--live-bootstrap` 才允许自动建立基线（包括改写后的新基线），默认关闭。
- 基线发布前按字节预留预算。基线发布的顺序是：生成 checkpoint（ID 与手动保存使用同一派生规则）、上传 blob、`checkpoint.put`、写入 ledger。Hub 只通过 `checkpoint.put` 学习 checkpoint。`checkpoint.put` 失败（例如 `ErrCheckpointLag`）时不写 ledger，下一拍重试。
- `live.publish` 的请求体字节计入同一个预算。
- 预算在 `runner/live/budget.json` 中持久化，重启不重置。
- 计量来自 `BlobClient.OnSend`：每个分块的每次发送尝试（含重试）都按实际字节计费；init 请求体也计费；CAS 去重命中不发送分块，因此只计 init。
- 投影、增量、依赖、canonical 正文以及基线发布共用同一个预算。

## 4. 调度

- 投影防抖 5 秒；增量防抖默认 60 秒（`--delta-interval`），增量到期时先 flush canonical 正文，再发布并提交增量。投影与增量各自独立：一方失败不阻止另一方，失败的错误合并返回。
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
- 发布接线（`TestLivePublishWiresClientToHubEndpoint`）：经 httptest 服务器走真实 `ControlClient`，检查路由、Bearer token、请求体与清单字节；receipt 与批次不符时返回冲突。
- 投影与增量的 publish 语义（`livesync/publish_test.go`）：投影与增量在 receipt 之前都不移动游标；丢 receipt 后重放同一 batchId 与同一字节；清单与请求不一致时在上传前拒绝；rebase 增量提交后记录 `livePublished`。
- 进程内增长（`TestLivePublishAdvancesCursorsOnlyAfterReceipt`）：每轮的投影与增量发布后游标到达文件末尾；发布请求不含规范行，不移动规范头，清单声明 `canonical=false`。
- 丢 receipt 重放（`TestLivePublishLostReceiptReplaysSameBatch`）：增量 receipt 丢失后游标不动，下一拍以相同 batchId 与字节重放，然后提交。
- 无基线（`TestLiveProjectionWaitsForBaselineBeforeUpload`）：没有 checkpoint 时不上传、不发布。
- 上述测试使用的 Hub 替身会检查 rebase 引用的 checkpoint 是否由 `checkpoint.put` 存过，并拒绝携带 lines 或改变规范头的发布。规范头不前进这一点，在 sqlite 测试 `TestLivePublishProjectionChainsWithoutMovingCanonicalHead` 中由真实 Hub 实现验证。
- 返工测试：回执 authority 与 canonical/recoverable 不符时保留待确认状态并以同一请求重放（`TestLiveReceiptMismatchKeepsPendingAndReplays`）；HTTP 200 无回执是瞬时错误（`TestMissingReceiptIsNotAHubRefusal`）；增量重放失败不阻塞投影（`TestReplayFailureDoesNotBlockProjection`）；旧的无发布请求增量任务被丢弃且源能继续前进（`TestLegacyDeltaTaskWithoutPublishIsDiscarded`）；只有 Hub 明确拒绝才丢弃（`TestRefusedClassification`）。
- 本批次没有运行 `-race`。在具备 cgo 的环境中可执行 `CGO_ENABLED=1 go test -race ./internal/runner/livesync/ ./internal/app/`，以获得并发检查证据。

## 6. 仍未完成

1. **停止与手动完整检查点的 flush 切点**：停止时 managed run 的 stop evidence、以及手动完整检查点，还没有先 flush canonical 尾部。目前 canonical 只在增量到期时 flush。
2. **托管运行（managed run）**：`DeferBodies` 只对 `Lease.Mode == "observed"` 生效。Runner 自己启动的托管运行仍然实时发送正文，这一旁路尚未关闭。
3. **live 基线依赖规范尾部**：`checkpoint.put` 要求 checkpoint 的 `coversThrough` 是 Hub 规范历史的前缀。如果规范尾部落后于本地原生切点，基线会得到 `ErrCheckpointLag` 并重试，直到 flush 追上。尚未主动先 flush 到切点。
4. **远程读取与前端**：Hub 已提供按 lineage 分页读取和搜索 live 头的端点（`GET /api/hub/protocol/lineages/{id}/live/{kind}` 与 `GET /api/hub/protocol/lineages/{id}/live/search`，客户端方法 `ProtocolLiveItems` 与 `ProtocolLiveSearch`，实现于 33cb41c）。Runner 不读取这些端点。前端仍没有 history-only 视图。
5. **Hub 侧 checkpoint 验证**：Hub 仍信任 Runner 上报的 `recoverability` 字符串。
6. **Codex 附件**：未实现。
7. **真实 HTTP 集成**：发布接线只在 httptest 中经过 HTTP。增长与重放测试使用替身 Hub，没有经过真实 Hub 进程，因此没有端到端地证明 Hub 的 live 头与 receipt。
8. **canonical 规范化行的计量**：`ReadTranscript` 产出的行是规范化后的记录，不一定等于原生文件字节；预算按这些行计费。
