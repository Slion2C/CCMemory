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
- 不开启 bootstrap 时，增量可以采纳一个已存在的 checkpoint 作为基线。候选必须属于当前 copy，未归档，并由本机验证：清单字节的摘要与 checkpoint 的 `manifest` 相符；冻结的主会话文件与清单摘要相符；原生文件在切点之前的字节与冻结文件相同；从冻结前缀重新推导出的 `NativeCut` 与 Hub 记录的相同。所有候选都不通过时返回 `errNeedBaseline`，不写 ledger，也不上传。手动完整检查点因此可以直接建立增量 ledger；已有 ledger 因文件替换、重写、截断、history_base 或依赖闭包变化而失效时，也会先尝试采纳另一份已提交且本机验证可用的检查点，再决定是否需要显式 bootstrap。不会重新采纳当前失效基线；候选闭包仍缺失时跳过，不改写旧 ledger。新基线必须重新计算前缀与闭包并再次通过 PlanDelta，不递归重试。
- 投影不依赖这些检查，它在默认设置下即可开始。
- 自动基线在 `runner/live/baseline/` 保存版本化冻结任务，Capture 成功后先落盘再发送。候选随机 ID、原生/代码对象描述符、逐对象 ACK、旧 ledger 指纹与最终 put 请求跨 tick/重启保留，不再每次重捕获。对象均经 live store 计费与续传；完整 checkpoint.put 先持久、再按完整 JSON 计费，回执丢失/不匹配保留原请求。只有确认 Hub 精确存储的内容后才提交 ledger；另一个 ledger 不自动覆盖冻结意图。Capture 到任务首次落盘之间的本地崩溃仍可能重捕获，但该窗口尚未发送对象。永久拒绝任务保持阻断，显式处置/替代的操作界面尚待补齐。
- `live.publish` 的请求体字节计入同一个预算。
- 预算在 `runner/live/budget.json` 中持久化，重启不重置。余额不足是本窗口可重试的 `budget`；单次预留大于整个窗口容量则返回 `BudgetCapacityError`（`errors.Is(..., ErrBudgetRequestTooLarge)`），诊断为固定的 `budget_capacity`，需要调整配置，不能假称等下个小时就会恢复。后一种情况不改写预算文件，也不删除或改写任何已持久化的发送任务；增加容量后按原 requestId/batchId/清单字节重放。比较采用减法避免整数溢出，拒绝负数用量与无效参数。
- 常规 live Blob 上传的计量来自 `BlobClient.OnSend`：init、每个分块的每次发送尝试（含重试）及 complete 的 `{}` 请求体都在发送前计费；complete 被拒绝预留时不会发出该请求。CAS 去重命中不发送分块或 complete，因此只计 init。这里统计请求体发送尝试的保守预留，不包含 HTTP/TLS 头开销；预留后、实际发送前崩溃的用量不退款。自动基线已使用同一逐请求 live store，不再调用会修改候选的通用 Publish。
- 投影、增量、依赖、canonical 正文以及基线发布共用同一个预算。
- 常规 live Blob 的新 upload 显式选择分片：软目标为 `min(64 KiB, 窗口容量 / 4)`，下限为 `ceil(对象大小 / MaxParts)`；精确 init 请求体、至少一个实际分片和 complete 的 2 字节须能在空窗口内放下。长元数据时可继续缩小分片，但不越过服务端分片数上限。共享 `planMeta` 同时服务于发送和投影估算，PartSize 位数也参与真实序列化费用。
- 旧 upload 始终使用 Hub 返回的 PartSize / UploadedParts。请求级调度下 init、part、complete 分别检验单次容量；未调度的兼容上传保留 init+最大实际分片+complete 的保守检查。实际分片自身放不下时仍在 PUT 前报固定容量错误，不自动 abort 或重新切片。对于已完成的 CAS 对象，即使新分片不可行，只要 init 本身可容纳，允许使用合法 minimum part 的去重探测；dedupe 成功只计 init，非 dedupe 仍须通过实际 upload plan 校验，不能借探测绕过 payload 预算。
- 全新 canonical 批次在持久化之前，以 `min(窗口容量, 1 MiB)` 为完整 JSON 请求硬上限，在既有最多 256 条 / 512 KiB 候选中二分选择可容纳的最大完整记录前缀。调度单元再按剩余 quantum 提供软目标：单条完整记录超过软目标时只发送该条并记入欠额，不借此重新装满整窗。最大合法 512 KiB JSON 正文附带的一个换行允许作为单条批次；硬上限仍适用。单条记录连同信封仍不适配时明确报容量/请求上限错误，绝不截断或省略 canonical 行。每个单元重读 Hub head 与原 lease fence；重放计入单元次数，已保存批次不重新拟合。ACK 必须对应该 lineage 与该批 resultingHead，才更新本地状态并清任务。
- 全新投影在 identity/prefix/fence 完整盖章后拟合真实 manifest 与 base64 publish JSON。请求级调度按最大单次请求而非整个上传周期的总和检验容量，允许对象和 publish 跨窗口；未调度的兼容调用保留原整周期保守估算。必要时减半记录范围直到适配空窗口。单条正文仍过大可使用既有 Omitted 语义保留位置与哈希，最低信封也放不下时，在保存任务或上传任何对象之前报 `budget_capacity`。调整过切点的 prefix 在拟合完成后只重算一次，定长尺寸占位值不会持久化或发送。此估算不把当前窗口余额、发送重试或跨 lineage 公平保证混为一谈；旧 pending 仍保持原请求字节。

## 4. 调度

- 投影防抖 5 秒；增量防抖默认 60 秒（`--delta-interval`），增量到期时先 flush canonical 正文，再发布并提交增量。投影与增量各自独立：一方失败不阻止另一方，失败的错误合并返回。
- MaxWait 按首次未提交变化计时，使持续写入的源也进入待调度状态；它不是有限带宽竞争下的发送期限或公平下界。
- 阶段七改为请求级两级等权服务：先选累计服务量最少的就绪 lineage，再选其中服务量最少的 canonical/delta/projection 通道；bootstrap 共用 delta 份额。每个单元最多一个 HTTP 请求尝试，之后重新选择。`budget.json` v2 在一次原子写入中提交窗口用量、两级服务计数、最后计费位置及被拒绝的大请求优先权；旧 `scheduler.json` 仅作一次迁移输入，保留旧窗口用量和负欠额，不兑现正信用，且不删除原文件。损坏、未知版本、溢出失败关闭。
- 不再按 tick 或小时授予信用。空转、重启和预算拒绝不重置服务量；重新活跃的流从当前公平水位进入，不累积休眠追赶奖励。固定持续就绪集合中，每级服务量偏差由进入时偏差和最大不可分割请求决定；硬预算仍逐请求限制。所选合法请求放不下本窗余额时保留其下一窗优先权，不让小请求反复抢光余额。永久容量错误、未满足依赖、网络故障不属于可服务集合，也不提供任意墙钟发送期限。
- Blob 的 UploadStep 持久保存实际 uploadID、partSize、已确认分片与期限，每次只做 init、一个 part 或 complete；不在每拍重发 init，不重切仍有效的服务端分片。投影对象 ACK 也单独持久化，上传后暂停可直接进入 publish，待确认投影重启后立即可重放，不重新等待防抖。
- 请求级交错要求 publish 不因同一租约下 canonical 前进而失效。新 Hub 宣告 `live-prefix-fence/v1`；仅新批次使用 `prefix-v1`，在事务内校验完整 ExpectedHead 是当前 canonical 历史的真实前缀，并保持 lease/epoch/runtime/copy/run 和 manifest 锚点一致。它不推进 canonical，也不赋予可恢复性。空模式仍执行旧精确 head 规则，旧 JSON/receipt 摘要和已保存 outbox 不变；旧精确 outbox 使用本地依赖屏障避免自身 canonical 请求越过它，因此旧 Hub 不宣称具备新模式的完全交错保证。CPU/磁盘扫描公平仍需阶段八处理。
- 主 JSONL 静默时，依赖仍有独立的 30 秒元数据检查：Claude 只遍历当前会话 UUID 的伴随目录，Codex 只 stat ledger 已声明的依赖，不扫描整个日期目录或 Agent home。每次最多 4096 项、32 层，ReadDir 分批 128 项；不调用 Collect，不读取或哈希正文。变化仅唤醒 delta，实际发送仍走严格闭包/内容校验；新增和修改可产生 From == To 的仅依赖增量，删除不静默退休旧依赖。初次采样不重复置脏，超限/元数据错误只提供唤醒和诊断，不成为新的发送许可。size/mtime/mode 指纹只是调度提示，同尺寸且保留时间戳的覆写不保证及时发现，不可把它作为上传完整性证明。持续巡检错误可能反复重置 quiet 计时，此时由 MaxWait 兜底；默认 quiet=60 秒时可能等到约 5 分钟才尝试严格发送，不是 60 秒的硬时延保证。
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
- 原分支历史记录：`internal/runner/livesync`、`internal/app`（live 与检查点相关测试）、`internal/storage/sqlite`（live、pin、投影、增量相关测试）、`internal/transport/httpapi`（端到端与 live 协议测试）曾使用便携 GCC 在 `CGO_ENABLED=1` 下运行 `-race` 通过；这不是 2026-11-05 接管后的新一轮 race 结果。
- 原分支历史全量记录曾有 `internal/terminal/worker` 的 `TestWorkerCtrlCReachesAgentAsInterrupt` 失败，不能写成“全部通过”。接管后的验证结果另行记录，不沿用历史成功声明。

### 接管后的验证环境与全量复测

本轮使用工作区便携 Go 1.27.3（windows/amd64），未修改系统 PATH。浏览器完整 69 项验收与离线恢复探针 23 项单测通过；静态 `go vet ./...` 通过。尚未在本机运行新的 `-race`（没有 C 编译器）。

首次 `go test ./... -count=1 -timeout=6m` **未通过**：恢复尝试测试缺发布意图、执行迁移测试重复创建 `protocol_live_status`、Windows ConPTY 中断矩阵一个用例失败；app 包还触及 6 分钟的整个包限时（当时正在运行的仓库上报用例只有约 2 秒）。其中恢复测试已补齐生产所要求的持久发布意图（保留无意图拒绝断言），迁移夹具改为从空库构建 1～9 号迁移，而不是从最新 schema 手动 DROP；相关恢复/迁移测试由主会话重复三轮通过。不能把包总限时直接归因为当时运行用例死锁，也不能把专项测试的通过替代全量结果。随后用仅对测试 shell 生效的精简 PATH 独立运行 `TestRunnerReportsHeadAndCleanState`，其 clean/modified/untracked/restored 四个子用例全部通过，总耗时 4.10 秒；该独立结果不代替整个 app 包复测。

Windows 中断矩阵独立复现确认了测试输出收尾竞态：修复前同环境 3 轮矩阵均失败，而生产 cooked/raw Ctrl+C 各 3 轮通过；仅在夹具增加 `PROBE-DONE` 并于关闭 PTY 前有界等待（不修改生产终端、console 旗标或原断言），随后矩阵 5 轮 × 8 组全部通过，cooked/raw 各 5 轮通过。随后 `go test ./internal/terminal/worker -count=1 -v -timeout=4m` 完整包通过（23.933 秒）；最终全量复测另行确认。

后续完整快照复测仍有失败记录：12 分钟限时的联合 Go 运行中 app/codecheckpoint 被超时终止，其余包通过；完整浏览器为 75/76，通过的测试体之外 panel 的 afterAll 触及限时。系统事件未找到可佐证睡眠/恢复的记录，不能据此归因宿主挂起。分别用持久 JSONL 跟踪独立整包后，codecheckpoint 全包通过（176.673 秒），app 全包通过（265.522 秒）；这证明对应整包可独立完成，不把它写成联合命令已通过。

测试 helper 另修复了可独立验证的有界性缺口：等待 launch 完成的 HTTP headers/body 共用总 deadline，server 清理识别 signalCode 并先订阅 exit 后 kill，原生 Go build 有 120 秒超时与起止耗时日志。9 项 helper 回归通过，panel 重复两轮 6 项通过；不能将 helper 缺口未经证明地等同于先前全量失败的唯一根因。随后锁定源码，`go test ./... -p 1 -count=1 -json -timeout=12m` 串行全量命令通过，最终退出码 **0**（`go-full-round4.jsonl` 与 `go-full-round4.exit`）；`go vet ./...`、gofmt 无输出和 `git diff --check` 同时通过。Windows 平台限定/权限不支持的测试仍按各自条件跳过，不能据此宣称跨平台和真实 CLI 验收已完成。随后重新构建前端并执行完整 Playwright：**85/85 通过，2.9 分钟，退出码 0**（`browser-full-round4.log` 与 `browser-full-round4.exit`）。该已验证快照的工作树文件 SHA-256 保存在 `verified-snapshot-round4.json`；此后若继续修改实现，应重新运行受影响测试，不将该快照结果冒充未来改动的结果。完整历史与失败日志仍保存在工作区 `.verification/`。

### 接管后的回归覆盖（2026-11-05）

- `internal/app/checkpoint_rebase_test.go`：既有 ledger 在手动新检查点后重新采纳；原生元数据重写但规范历史不变时，经 `syncLease` 恢复增量；截断后允许采纳更小的有效切点；拒绝其他 copy 的检查点并保留旧 ledger。新基线仍须本机校验，不获得恢复权限。
- 小于 512 字节的基线追加时，头采样固定在 `min(512, baseline.Offset)`，而非随当前文件长度增长。`TestSmallLiveBaselineAppendsWithoutRecapture` 覆盖多次追加跨越 512 字节边界，不重新捕获整包。
- `internal/app/projection_append_test.go`：在核验文件身份与整个 ACK 前缀后保留该 generation 的初始头采样；小文件连续追加跨越 512 字节及 worker 重启不触发 rebase、不重发旧记录。真正的身份、前缀改写仍产生新 generation。
- `internal/app/checkpoint_native_boundary_test.go`：拒绝只描述冻结包前缀的切点、错误的规范历史头与其他原生会话身份；非普通文件在原生读取前拒绝。baselineLedger 与 deltaInput 使用相同的冻结切点采样边界。
- `internal/runner/stop_flush_test.go`：受管停止在提交 evidence 前强制上传精确最终规范头；上传 ACK 丢失时保留证据和租约，后续重试；手动检查点的 capture clone 不继承 DeferBodies，仍上传冻结包的精确切点。测试用的是模拟进程与明确 synthetic 的检查点证明，不代表真实 Agent 恢复认证。
- `internal/app/dependency_poll_test.go`：主 JSONL 已同步且保持不变时，仅伴随文件新增/修改会唤醒 From == To 增量；删除要求显式新基线。另覆盖 30 秒节流、只查元数据、Codex 已知依赖与其他会话隔离、深度上限及取消。
- `internal/app/live_http_integration_test.go`：直接驱动真实 liveSync 调度与生产 capture/publish 钩子，通过 HTTP Hub listener、ControlClient、BlobClient、SQLite 和磁盘 CAS 验证无基线投影、延后 canonical flush、显式 bootstrap 的 partial 基线与追加 delta。Hub 真正接受 delta 后代理丢弃回应，重建 worker 后持久任务按同一字节请求重放，Hub 不重复写 item。没有 synthetic 恢复验证器，没有模型调用；Hub 在同一测试进程，不等同于独立进程或双物理设备恢复。
- `internal/runner/canonical_capacity_test.go`：转义/中文完整 JSON 上限、最大完整记录前缀、多个批次无重复到达规范头；单行超过上限时不 Plan、不计费、不发送，0 上限保留底层旧行为。app 将底层请求上限错误转换为预算容量诊断，不修改旧重放任务。
- `internal/app/projection_capacity_test.go`：盖章后的长元数据也计入大小，减批仍完整覆盖源记录并使用真实 prefix；单条正文超过预算可明确省略正文，最低元数据也不适配时不产生待确认任务；真实 Blob init/complete 额外开销必须参与容量预检。
- `internal/app/live_blob_parts_test.go` 与 `internal/transport/hubclient/blobs_plan_test.go`：新分片的容量 / MaxParts / metadata / 空对象边界；真实 HTTP Hub/CAS 下模拟 3～4 个预算窗口续传，已存分片不重传、每窗收费不越界、摘要与原始对象一致。旧分片自身超过容量或与 init 组合超容量均在 PUT 前明确拒绝，升容量仍按原分片继续；全部已存只 complete，低容量已 CAS 大对象仅 init 去重。模拟预算时钟不推进 Hub 的真实 TTL，不证明任何小预算都能在实际 24 小时上传保留期内完成。
- `internal/app/canonical_copy_test.go`：规范历史前缀哈希在复制块之间检查取消；取消后不继续读取整个前缀，WriterTo 快路径不能绕过上下文检查，正常复制仍保留精确字节。未移除 512 MiB 校验上限，也未把未核验前缀当作有效。

### 第二阶段：检查点身份与增量依赖持久化（2026-11-05）

**检查点身份**。旧 ID 由 lineage / copy / lease / 规范头派生，同一历史头可能对应不同的原生包、代码绑定、capture mode 或 manifest。新捕获改由 `runner.NewCheckpointID` 生成一次随机快照身份，在绑定代码证据之前确定，重发沿用同一 ID；旧确定性 ID 仍可读取，也仍能原样重放旧请求。Hub 遇到已存在的同一 ID 时先按 `lineage.SameCheckpointContent` 核对全部字段（仅忽略服务端派生的 `Archived` 和 `SavedAt`，对象按集合比较），不同内容直接返回 `protocol_conflict`，且只有内容一致的非归档候选才清除手动保存意图。

客户端不再把“HTTP 成功”或“ID 相同”当成已存储。`lineage.ErrCheckpointReceipt` 是独立的确认失败，不会被当成 Hub 拒绝而丢弃待确认任务。Runner 与 app live 基线都以响应中的权威 `State.Checkpoints[id]` 为准；缺少 State 时再读一次快照确认，仍缺失则失败关闭。基线 ledger 只根据实际存储的包构造。停止路径上，普通停止在包冲突时仍可确认精确进程与最终历史证据，`CheckpointID` 留空并保留本地冻结候选；handoff 与封存材料保持阻塞。Hub 在内容一致且属于当前已停止 Run、同 copy / runtime / epoch、`FinalHistory` 与 `CoversThrough` 相符时，才会把包补链接到证据；绝不会把后来 epoch 的包挂到旧 Run 或把归档包提升为可恢复。

**增量依赖持久化**。新任务在第一次依赖上传之前先落盘，任务记录带本地版本 1、完整的 publish 请求和 `DependencyObjects`（冻结脱敏对象的内容寻址路径、摘要、大小、已上传标志）。每个依赖收到 ACK 后立即原子保存；重启跳过已确认对象，未确认对象交由 Blob 分片状态继续。依赖和 scope 的原始/脱敏准备量各有 64 MiB / 128 MiB 上限与 256 项上限，超出就分给后续任务并保留 `deltaMore`，不静默丢弃。依赖对象按脱敏摘要存放，原生文件之后变化不会覆写待确认任务；共享对象只在任务确认后不再被任务删除流程清理。

新任务在任何 CAS 调用或持久化之前，按真实 `json.Marshal` 的 publish 请求拟合依赖前缀，必要时缩到仅依赖或仅原生的 From == To 任务；单个最小信封仍放不下时明确报 `budget_capacity`。已存在的持久任务（含旧版本 0）永不重新拟合或改写字节，只能在提高容量后按原 requestId / batchId / 清单重放。`CommitDelta` 对新版本任务再次校验冻结元数据与全部依赖 ACK，旧版本任务保持原契约。

覆盖：`internal/sessions/lineage/checkpoint_content_test.go`、`internal/runner/checkpoint_identity_internal_test.go`、`internal/app/checkpoint_receipt_test.go`、`internal/app/delta_plan_test.go`、`internal/runner/livesync/dependency_objects_test.go`，以及更新后的 `TestDeltaCapacityChangeKeepsPendingPublishImmutable` 与 `TestLegacyDeltaTaskWithoutPublishIsDiscarded`。这些测试只使用合成原生记录、真实 HTTP/sqlite/CAS 或进程内替身，不证明独立 Hub 进程或真实 native resume。

**环境性失败（有基线对照）**。串行全量中 `TestRunnerStopControlAuthenticatedAndWaitsForCompletion` 偶发在 `control.finish` 的 3 秒 HTTP Shutdown 预算上超时；单独运行 5/5 通过，属高负载下的清理时序，不是本轮逻辑回归，也不因此放宽生产超时。`TestWorkerCtrlCReachesAgentAsInterrupt` 在本次机器上稳定失败；用 `git worktree` 检出未修改的基线提交 `2efc317` 后同一测试以相同输出失败，证明是本机 ConPTY/控制台环境的预存在问题，而不是本分支引入。两者都仍需在目标环境复核，不能写成全部通过。


- `internal/transport/hubclient/blobs_complete_budget_test.go` 与更新后的 budget 测试：真实 HTTP 请求体捕获覆盖 init、失败重试的 part、complete；每次 complete 尝试计 2 字节，预算拒绝时不发送 complete，CAS 去重仅计 init。
- `internal/runner/livesync/budget_capacity_test.go`：固定容量不足与余额不足跨窗口行为、提高/降低容量、负参数、损坏负用量及 MaxInt64 溢出边界；`internal/app/budget_capacity_test.go` 与 canonical 重放测试覆盖降低容量不删除/改写待确认任务，提高容量按同一请求重放。`budget_capacity` 是固定枚举，不向 Hub 上报原始错误路径或请求正文。
- `web/tests/live-view.spec.ts`：只读投影标签、免责声明、顺序分页、追尾刷新与去重、会话切换的迟到响应隔离、超长记录省略、空态和错误态；另覆盖有界文本搜索、清空与迟到响应、查询编码、失败、空命中及返回原顺序游标；不读取 delta 正文。

### 第三阶段：持久发送调度与严格缓存边界（2026-11-06）

- `live_sched_test.go`：流环按最后计费 channel 轮转、空转/预算拒绝不推进、欠额跨重启与窗口保留、不同 tick 周期不改变跨窗 sender 顺序、三源竞争测量、通道失败隔离、损坏/不可读状态失败关闭、极值算术、固定单元软额度与未知 copy 无 panic。测试是 fake flow 加真实预算/调度文件，不替代真实 Blob 路径。`live_sched_credit_test.go` 另覆盖份额缩小时旧正信用收敛到新上限，且欠额不被原谅。
- `canonical_quantum_test.go`（runner/app）：软目标选择最大完整前缀，单条超软目标仍受硬容量限制；多个 bounded unit 在旧调用快照下仍刷新 Hub head，重放占用本次发送单元。`canonical_ack_test.go` 拒绝退后、超前、错误 hash 和其他 lineage 的 ACK，不更新状态或清任务；覆盖最大合法 JSON 正文加换行。
- `canonical_strict_test.go`：同尺寸、还原 mtime 的原地覆写也不能命中未证明的空尾缓存；源超过 512 MiB 在任何 transcript parse 之前拒绝。缓存仍要完整重哈希，未将采样结果接入生产授权。
- `live_tick_integration_test.go` 直接调用生产 tick 路径，确认多轮 canonical 链接与缺基线时投影独立发送；`live_blob_quantum_test.go` 直接驱动实际 objectStore 的计费/plan 回调，确认大 init 后可尝试一个 payload 请求，但不能越过硬窗口预算。它不是额外的真实 HTTP 分片端到端证明，真实 HTTP 的既有覆盖见前节。
- `livesync/proof_test.go` 覆盖草稿摘要、损坏文件、身份与审计污染，并用显式 `TestSampledLimitation...` 证明采样 Check 的漏检边界。这是限制测试，不是完整性认证。
- 最终针对性组合回归（调度/Blob/tick/canonical/尾部/拒绝分类）通过，日志 `phase6-final-focused.log`，退出码 0。随后冻结修正后源码，`go test ./... -p 1 -count=1 -json -timeout=12m` **完整通过，退出码 0**（2026-11-06 09:32:33～09:45:56 +08:00；`go-full-phase6-final.jsonl` / `go-full-phase6-final.exit`）。摘要为 1170 个 pass 事件（含子测试）、17 个测试 skip 事件、0 fail、无未完成包；app 全包 357.343 秒，codecheckpoint 全包 236.658 秒。最终 `go vet -p 1 ./...`、gofmt 无输出、`git diff --check` 均通过，源码哈希与冻结快照一致（仅后续文档变化）。先前会失败的 Windows Ctrl+C 测试在本次完整运行中通过，不据此宣称已修复其环境原因。真实 Agent 恢复/跨平台/权限限制用例保留各自跳过，本轮没有 race 或真实模型调用。未重跑浏览器全套；85/85 是前一阶段结果。被主动取消的 pre-fix 全量命令不算通过。

### 阶段八：严格流式读取与后台 I/O（2026-11-06，已验证屏障）

生产原生对象／前缀准入上限现与 CAS 对齐为 **8 GiB**，而不是继续保留 512 MiB 门槛。每个解析窗口最多 256 条记录、512 KiB 规范内容与 16 MiB 原始区段；持久锚点最多 128 个，只跳过解码，不跳过当前 ACK 前缀的完整 SHA-256 校验。投影在同一读取句柄上续算实际解析字节的 SHA 状态，为拟合后的记录边界保留精确摘要；二进制哈希状态可能含尾部原始块，仅在本机私有状态中使用，不进入 publish 或公开响应。采样实验仍未接线为任何授权证明。

Capture、冻结历史最终提交、Hub 原生校验和代码包已改为有界流式处理。后台准备池为 2 个 worker、32 个任务；网络所有者只消费不可变准备结果，再检查当前 lease、拟合及保存请求、计费和发送。Blob init 的全文件校验也在准备池中完成；SDK 的不透明 seal 只适用于私有不可变冻结对象，绝不是可变原生文件的元数据快捷证明。任意持续写入会触发保守重试，不承诺墙钟完成时限或瞬时文件系统快照。

合法 520 条、545,411,880 字节 JSONL 的专项测试已走通完整冻结、包校验、ledger 和 deltaInput；首窗口保留 15 条／15,733,035 原始字节，累计 Go 分配约 97.9 MB（不是 OS RSS 测量）。它不等同于实际 8 GiB 全文件性能验收。控制端半开 TCP 导致的 Shutdown 超时经旧行为复现后修复，没有增加 3 秒上限或忽略活动请求错误。

修正后冻结源码的完整 Go 串行回归退出码 **0**：1513 个通过事件（含子测试）、21 个跳过、37 个包、无失败／未完成包；固定源码哈希一致。修正后浏览器 **87/87**，vet、gofmt 与 diff 检查通过。该屏障不适用于随后恢复授权、TTL 和附件开发中的新改动；真实 CLI、模型、凭据、双设备及 race 验收仍未执行。

## 6. 当前边界与剩余工作

此处描述当前实现，不再把下方独立审查之前的历史缺口当作待办。

1. **真实 native resume 与 READY**：尚未实现可信的生产恢复证明。投影与增量仍只是 history-only / partial；Hub 生产验证器检查 partial 包的对象闭包和切点，拒绝所有 `verified` 升级，而不是信任 Runner 的标签。测试注入的 synthetic 验证器不属于生产能力。
2. **原生附件**：Codex 附件尚未实现；不得用投影或 delta 完整性冒充附件闭包完整。
3. **大记录**：超过 4 MiB 的完整原生记录仍显式阻断增量，需要人工完整检查点；没有分段的大记录上传协议。canonical 对未完成尾行保持保守等待，不能据此宣称最终检查点完整。
4. **真实栈覆盖范围**：`live_http_integration_test.go` 已运行 liveSync 本身并连到真实 Hub HTTP listener、sqlite 与 CAS；仍未覆盖独立 Hub 进程、跨物理设备和真实 Agent native resume。这些边界不能从同进程合成会话测试推断为已通过。
5. **前端范围**：已提供只读“投影”标签、来源、顺序分页、追尾后的增量刷新和独立投影正文搜索。搜索每次最多 32 条命中，明确是有限结果而非全量遍历；不会改变顺序列表游标，清空后回到原列表。查询最多 256 个 UTF-8 字节，不接受换行或 NUL，清空/新查询/切换 lineage 会隔离迟到响应。不下载或解释 delta scope 正文，不把投影转换为规范历史。
6. **预算边界**：后台 canonical 批次按序列化后的整个请求计费，与投影、增量共用持久预算；停止与显式完整检查点是最终一致性路径，不等待后台防抖，强制提交精确尾部。这些显式路径不代表同一后台预算下的吞吐保证。诊断有独立的有界发送限制，见 `docs/live-channel-diagnostics.md`。
7. **恢复失败行为**：没有可用新检查点时保留旧 ledger 并报告 `baseline-required`，不会自动捕获完整基线；开启 `--live-bootstrap` 才允许自动捕获。规范历史已分歧时仍需协议协调/fork，手动换基线不会绕过 canonical 冲突校验。
8. **预算公平与自动基线边界**：阶段七已接入 §4 的单文件原子计费、请求级两级服务调度和持久基线任务；专项测试包含不同大小请求的服务偏差、加入退出、重启、窗口与失败注入，以及真实 HTTP 下 80 KiB 基线/32 KiB 预算跨窗且 Capture 一次。该结果不是任意动态依赖、故障网络或任意低预算的墙钟时限证明；旧 Hub 的精确 outbox 仍有依赖屏障，CPU/磁盘公平尚待处理。固定容量错误保留旧请求/分片，不重切有效 upload。永久拒绝基线任务的显式处置入口仍待补齐。后续开发已加入可配置的空闲 24 小时／绝对 7 天期限、逐已提交分片续期、原子配额准入和 429 持久退避；这些新改动仍需独立整体验证。配额计声明中的未完成字节，不是包含清理失败残留的实际磁盘硬上限，也不保证极小预算能在期限内完成。
9. **长会话前缀验证边界**：生产原生前缀／对象准入上限为 8 GiB，解析和发送窗口分别有界，冻结数据只通过流式读取。锚点在使用前重新核验整个 ACK 前缀；大小、mtime、身份仅作变化检测，不能证明字节未变。Hub 落后于缓存时选择不超过所需位置的已验证锚点，必要时流式重建而不保留完整 Lines/Heads。后台准备不会阻塞网络所有者，但严格核验仍有 O(prefix) 成本；固定 worker/队列容量不构成严格磁盘公平或任意活跃写入下的完成时限。换检查点不能跳过证明。采样／审计实验仍未接入生产授权，上限提高来自流式路径的实际接线与测试，而非实验常量。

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
3. **显式检查点路径的覆盖（已补）**：2026-11-05 补充 `stop_flush_test.go`，覆盖延迟正文下的停止精确尾部、失败重试、最终检查点及手动保存，见 §5。真实 native resume 的验收边界不变。
