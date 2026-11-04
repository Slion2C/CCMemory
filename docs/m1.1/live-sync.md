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
- 投影 rebase 不需要任何 native checkpoint。投影是 history-only 文本，首次启动或文件替换时只建立新的 projection generation，不上传 native JSONL，也不需要 `--live-bootstrap`。Hub 对投影 rebase 不要求 `baselineCheckpointId`。
- 增量 rebase 需要本源基线的 checkpoint。没有 checkpoint 时不上传任何对象，返回 `errNeedBaseline`。增量的 rebase 由 ledger 中记录的 `livePublished` 与基线 checkpoint 比较得出。Hub 拒绝没有 checkpoint 的增量 rebase。
- 发布接受后，Hub 把请求涉及的对象写入 `protocol_live_pins`（迁移 0013，外键 `ON DELETE RESTRICT`）。被钉住的对象不能从 `blob_objects` 删除。删除 lineage 时会清理其 pin。live pin 与 checkpoint pin 使用不同的表，批次 ID 与 checkpoint ID 不会冲突。
- 发布前重新读取 Hub 的 lineage 状态，因为同一拍中的 canonical flush 可能已经移动头。请求的 `expectedHead` 与 fence 取自这次读取。
- 增量（partial-live）：从已确认游标起算的原生字节范围，上传前脱敏（`SanitizeScope`，`redact.Text`）。游标与前缀哈希仍按原始字节推进，提交时从原生文件重读并校验 `RawSHA256`。
- 依赖：每轮由 adapter 的 `Collect` 枚举当前伴随文件闭包，按原始摘要比较。只上传新增或变化的文件的脱敏副本（kind `event-delta-dep`）。清单的 `RawSHA256` 是原始摘要，`Size` 是实际上传的脱敏对象字节数，Hub 会按此校验对象。上传前若原始文件已变化（摘要或长度与计划不符），则失败关闭，不上传。
- 单个增量最多携带 256 个依赖更新。更多的变化分拍发送，每拍一个仅依赖的增量（`From == To`），剩余变化在后续拍发送。
- 投影信封有界：序列化后的清单不超过 640 KiB（base64 后约 853 KiB，留出请求其余字段的空间，低于 Hub 读取请求的 1 MiB 上限）。超出时对记录范围减半；单条记录仍超出时保留 offset 与哈希、省略文本（`Omitted`），游标照常前进，不会因单条长记录永远卡住。

## 3. 引导与预算

- 没有已提交基线时不会自动整包上传。`--live-bootstrap` 才允许 Runner 自己捕获新的基线（包括改写后的新基线），默认关闭。
- 不开启 bootstrap 时，增量可以采纳一个已存在的 checkpoint 作为基线。候选必须属于当前 copy，未归档，并由本机验证：清单字节的摘要与 checkpoint 的 `manifest` 相符；冻结的主会话文件与清单摘要相符；原生文件在切点之前的字节与冻结文件相同；从冻结前缀重新推导出的 `NativeCut` 与 Hub 记录的相同。所有候选都不通过时返回 `errNeedBaseline`，不写 ledger，也不上传。手动完整检查点因此可以直接建立增量 ledger。
- 投影不依赖这些检查，它在默认设置下即可开始。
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
- 无基线（`TestLiveProjectionStartsWithoutNativeBaseline`）：投影在没有 checkpoint 时即可发布，只上传投影对象，不创建 checkpoint；增量仍报告 `errNeedBaseline`。
- 手动 checkpoint 采纳（`TestManualCheckpointStartsLiveLedgerWithoutBootstrap`）：不开启 bootstrap 时，已存储且本机验证通过的 checkpoint 建立 ledger，随后的增量是指向该 checkpoint 的 rebase。前缀不一致（`TestCheckpointWithChangedNativePrefixIsNotAdopted`）与其他 copy 的 checkpoint（`TestCheckpointOfAnotherCopyIsNotAdopted`）都不会被采纳。
- 依赖改变（`TestDependencyChangedAfterPlanIsRefused`）：计划之后原始文件变化，上传失败关闭，不上传任何对象。
- 独立审查的测试（`internal/app/independent_live_review_test.go`、`internal/storage/sqlite/independent_live_review_test.go`）：截断后从 0 重读并进入新 generation；脱敏依赖的 Size 等于 CAS 字节数；投影 wire 大小低于 1 MiB；被接受的 live 清单有 GC 屏障。
- 真实栈端到端（`internal/transport/httpapi/live_e2e_test.go`，`TestLivePublishEndToEndOverHTTP`）：真实 `httpapi.Server`、sqlite、`BlobClient` 上传、`ControlClient` 发布。覆盖 `checkpoint.put`，投影 rebase（无 checkpoint），增量 rebase（指向该 checkpoint），CAS 对象的 hash 与 size，依赖 size 不符被拒绝，丢 receipt 后用同一请求重放得到相同 receipt，分页读取和搜索，以及每次发布后规范头不变。这证明 Hub 的 live 头与 receipt 经过真实 HTTP 与 sqlite 得到，但不证明真实 native resume。
- Hub pin（sqlite）：`TestAcceptedDeltaObjectsCannotBeDeleted`、`TestLineageDeleteReleasesLivePins`、`TestProjectionRebaseNeedsNoNativeCheckpoint`、`TestDeltaRebaseWithoutCheckpointIsRefused`。
- 上述测试使用的 Hub 替身会检查 rebase 引用的 checkpoint 是否由 `checkpoint.put` 存过，并拒绝携带 lines 或改变规范头的发布。规范头不前进这一点，在 sqlite 测试 `TestLivePublishProjectionChainsWithoutMovingCanonicalHead` 中由真实 Hub 实现验证。
- 返工测试：回执 authority 与 canonical/recoverable 不符时保留待确认状态并以同一请求重放（`TestLiveReceiptMismatchKeepsPendingAndReplays`）；HTTP 200 无回执是瞬时错误（`TestMissingReceiptIsNotAHubRefusal`）；增量重放失败不阻塞投影（`TestReplayFailureDoesNotBlockProjection`）；旧的无发布请求增量任务被丢弃且源能继续前进（`TestLegacyDeltaTaskWithoutPublishIsDiscarded`）；只有 Hub 明确拒绝才丢弃（`TestRefusedClassification`）。
- `-race`：`internal/runner/livesync`、`internal/app`（live 与检查点相关测试）、`internal/storage/sqlite`（live、pin、投影、增量相关测试）、`internal/transport/httpapi`（端到端与 live 协议测试）已使用便携 GCC 在 `CGO_ENABLED=1` 下运行通过。
- 全量：`gofmt -l internal cmd` 无输出。`go test ./...` 全部通过，但 `internal/terminal/worker` 的 `TestWorkerCtrlCReachesAgentAsInterrupt` 失败，该失败在 HEAD 上同样存在，与本变更无关。

## 6. 仍未完成

1. **停止与手动完整检查点的 flush 切点**：停止时 managed run 的 stop evidence、以及手动完整检查点，还没有先 flush canonical 尾部。目前 canonical 只在增量到期时 flush。
2. **托管运行（managed run）**：`DeferBodies` 只对 `Lease.Mode == "observed"` 生效。Runner 自己启动的托管运行仍然实时发送正文，这一旁路尚未关闭。
3. **live 基线依赖规范尾部**：`checkpoint.put` 要求 checkpoint 的 `coversThrough` 是 Hub 规范历史的前缀。如果规范尾部落后于本地原生切点，基线会得到 `ErrCheckpointLag` 并重试，直到 flush 追上。尚未主动先 flush 到切点。
4. **远程读取与前端**：Hub 已提供按 lineage 分页读取和搜索 live 头的端点（`GET /api/hub/protocol/lineages/{id}/live/{kind}` 与 `GET /api/hub/protocol/lineages/{id}/live/search`，客户端方法 `ProtocolLiveItems` 与 `ProtocolLiveSearch`，实现于 33cb41c）。Runner 不读取这些端点。前端仍没有 history-only 视图。
5. **Hub 侧 checkpoint 验证**：Hub 仍信任 Runner 上报的 `recoverability` 字符串。
6. **Codex 附件**：未实现。
7. **真实栈覆盖范围**：`TestLivePublishEndToEndOverHTTP` 经过真实 httpapi 与 sqlite，但 Runner 的 `liveSync` 仍用替身 Hub 驱动。端到端测试没有运行 liveSync 本身，也没有经过独立的 Hub 进程。
9. **真实 native resume 与 READY**：没有实现。投影与增量都只是 history-only / partial 证据，不证明可恢复，不产生 READY。
8. **canonical 规范化行的计量**：`ReadTranscript` 产出的行是规范化后的记录，不一定等于原生文件字节；预算按这些行计费。

## 7. 第二组独立审查修复（仍只为 history-only / partial）

- **计量**：canonical 批次按 `json.Marshal(Request)` 的字节计费，不再只计 line 字节。canonical 重放前也计费，且预算不足时任务保留。live.publish 按整个请求体计费，不再只计 manifest 长度。预算持久化在数据目录，重启不重置（`TestLiveBudgetSurvivesRestart`）。重试只有一层持久重试：`ControlClient` 对每次 HTTP 请求只发送一次，没有内部自动重试，因此每次发送恰好计量一次。
- **增量绑定切点**：Hub 接受 rebase 时，`FromOffset` 与 `BaseOffset` 必须等于所引用 checkpoint 的 `NativeCut.Offset`。后续增量必须保持头上的 `BaseOffset`（LiveHead 新增 `baseOffset`）。负偏移，以及非法或空的 `FromPrefix`、`FileHeadHash`（投影的 `FileHead`）都会被拒绝。Hub 仍无法证明原始字节的祖先关系，因此增量只标 `partial`。
- **来源关联**：每个 live item 记录 `generation`、`manifestSha256`、`baselineCheckpointId` 与 `baseOffset`，分页和搜索返回这些字段。两次 rebase 的历史由 generation 区分（`TestLiveRebasesKeepGenerationProvenance`）。
- **托管租约**：`Step` 在 `DeferBodies` 开启时也延迟托管租约的工具正文。`FlushCanonical` 允许 `managed` 租约，并且只在 runtime 与 copy 一致时发送。正文由定时 flush 补齐（`TestManagedTailFlushesThroughFlushCanonical`）。显式手动检查点和停止时的 final checkpoint 仍通过 `captureCheckpoint` 的 `upload` 先发送冻结包的精确切点，然后才提交 checkpoint，这条路径没有改变。
- **验证器**：生产的 checkpoint 验证器拒绝所有 `verified` 检查点。验证器从不把请求体中的布尔值、模型输出或回显的绑定当作证明。`hubCheckpointVerifier` 只有未导出的测试钩子 `testVerifierFactory`，生产不设置它，默认使用生产验证器。两个真实 runner 的 Windows 测试通过 `installSyntheticVerifier` 注入明确标注为 synthetic 的验证器，该验证器只接受 `verified`，其余交给生产验证器。
- **捕获不阻塞 Step**：`captureDue` 在一个后台 worker 上运行。`Step` 只排入一个不阻塞的 job，队列满时保留最新的 job。每个 job 使用 runner 的 clone，token 与 runtime 在调度时固定，worker 不读取 `Step` 的可变字段。clone 的 map 是新的。`lastCapture` 只由 worker 写入。`Close` 先停止 worker。`TestStepDoesNotWaitForCheckpointUpload` 证明上传被阻塞时 `Step` 仍能返回。
- **超大记录**：完整记录超过 4 MiB 上限时，`ReadScope` 返回 `ErrRecordTooLarge`，增量显式阻断，不会静默返回成功。尾部未完成的记录仍会等待换行。此路径没有实现有界大记录上传，它只是明确阻断，需要人工完整检查点（`scope_limit_test.go`）。

### 仍未完成

1. **真实 native resume 与 READY**：仍未实现。本组的所有证据都只是 history-only / partial。
2. **capture clone 的共享字段**：clone 与 `Step` 共享 `Transport`、`Selection`，以及只由 worker 写入的 `lastCapture`。如果 Transport 或测试替身不是并发安全的，需要在有竞争检测的环境中继续验证。
3. **显式检查点路径的覆盖**：精确切点的 flush 依赖既有的 `captureCheckpoint` 上传路径，本组没有为停止路径新增专门测试。
