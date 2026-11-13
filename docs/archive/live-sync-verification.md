# 实时同步验证记录（2026-11-05～06）

本页从 [实时投影与事件增量](../design/live-sync.md) §5 移出。文中 `internal/runner/livesync` 现为 `internal/live`。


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

