# 实时投影与事件增量

本文件描述 `internal/live`、`internal/runner/canonical.go` 与 `internal/runnerengine/runner_live.go` 的实际行为，以及仍未完成的部分。它不改变 lineage 的 chain、expectedHead 或完整行语义，也不推进规范历史头。

默认配置（P1）：**规范历史正文静默防抖 5 秒**（`--canonical-interval`，`MaxWait` 25 秒），**事件增量静默防抖 60 秒**（`--delta-interval`），**历史投影默认停发**（`--live-projection` 才启用）。Hub 对话页消费的是规范历史，所以实时性由 canonical 通道提供，投影不再承担界面渲染职责。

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
- 派生 Agent（`agy`、`opencode`）的投影与增量源是物化 JSONL。实时 worker 在每轮观察前按 lineage 最多每 2 秒刷新一次派生文件；否则观察到的始终是上一次目录扫描的快照，新原生回合不会进入投影。刷新失败保留上一份有效派生文件，并按错误内容去重记录一次。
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
- 投影不依赖这些检查；它是显式开启的可选通道（`--live-projection`），默认关闭时既不读取原生文件，也不产生投影位置或 CAS 对象。
- 自动基线在 `runner/live/baseline/` 保存版本化冻结任务，Capture 成功后先落盘再发送。候选随机 ID、原生/代码对象描述符、逐对象 ACK、旧 ledger 指纹与最终 put 请求跨 tick/重启保留，不再每次重捕获。对象均经 live store 计费与续传；完整 checkpoint.put 先持久、再按完整 JSON 计费，回执丢失/不匹配保留原请求。只有确认 Hub 精确存储的内容后才提交 ledger；另一个 ledger 不自动覆盖冻结意图。Capture 到任务首次落盘之间的本地崩溃仍可能重捕获，但该窗口尚未发送对象。永久拒绝任务保持阻断，显式处置/替代的操作界面尚待补齐；离线处置入口是 `agentrepo baseline-tasks`（服务已停止时运行，必须显式给 `--data-dir`，默认只列出，`--discard` 还须同时提供操作者观察到的 lineage、checkpoint、ledger 摘要与任务 SHA-256，避免仅凭 ID 删除）。
- `live.publish` 的请求体字节计入同一个预算。
- 预算在 `runner/live/budget.json` 中持久化，重启不重置。余额不足是本窗口可重试的 `budget`；单次预留大于整个窗口容量则返回 `BudgetCapacityError`（`errors.Is(..., ErrBudgetRequestTooLarge)`），诊断为固定的 `budget_capacity`，需要调整配置，不能假称等下个小时就会恢复。后一种情况不改写预算文件，也不删除或改写任何已持久化的发送任务；增加容量后按原 requestId/batchId/清单字节重放。比较采用减法避免整数溢出，拒绝负数用量与无效参数。
- 常规 live Blob 上传的计量来自 `BlobClient.OnSend`：init、每个分块的每次发送尝试（含重试）及 complete 的 `{}` 请求体都在发送前计费；complete 被拒绝预留时不会发出该请求。CAS 去重命中不发送分块或 complete，因此只计 init。这里统计请求体发送尝试的保守预留，不包含 HTTP/TLS 头开销；预留后、实际发送前崩溃的用量不退款。自动基线已使用同一逐请求 live store，不再调用会修改候选的通用 Publish。
- 投影、增量、依赖、canonical 正文以及基线发布共用同一个预算。
- 常规 live Blob 的新 upload 显式选择分片：软目标为 `min(64 KiB, 窗口容量 / 4)`，下限为 `ceil(对象大小 / MaxParts)`；精确 init 请求体、至少一个实际分片和 complete 的 2 字节须能在空窗口内放下。长元数据时可继续缩小分片，但不越过服务端分片数上限。共享 `planMeta` 同时服务于发送和投影估算，PartSize 位数也参与真实序列化费用。
- 旧 upload 始终使用 Hub 返回的 PartSize / UploadedParts。请求级调度下 init、part、complete 分别检验单次容量；未调度的兼容上传保留 init+最大实际分片+complete 的保守检查。实际分片自身放不下时仍在 PUT 前报固定容量错误，不自动 abort 或重新切片。对于已完成的 CAS 对象，即使新分片不可行，只要 init 本身可容纳，允许使用合法 minimum part 的去重探测；dedupe 成功只计 init，非 dedupe 仍须通过实际 upload plan 校验，不能借探测绕过 payload 预算。
- 全新 canonical 批次在持久化之前，以 `min(窗口容量, 1 MiB)` 为完整 JSON 请求硬上限，在既有最多 256 条 / 512 KiB 候选中二分选择可容纳的最大完整记录前缀。调度单元再按剩余 quantum 提供软目标：单条完整记录超过软目标时只发送该条并记入欠额，不借此重新装满整窗。最大合法 512 KiB JSON 正文附带的一个换行允许作为单条批次；硬上限仍适用。单条记录连同信封仍不适配时明确报容量/请求上限错误，绝不截断或省略 canonical 行。每个单元重读 Hub head 与原 lease fence；重放计入单元次数，已保存批次不重新拟合。ACK 必须对应该 lineage 与该批 resultingHead，才更新本地状态并清任务。
- 全新投影在 identity/prefix/fence 完整盖章后拟合真实 manifest 与 base64 publish JSON。请求级调度按最大单次请求而非整个上传周期的总和检验容量，允许对象和 publish 跨窗口；未调度的兼容调用保留原整周期保守估算。必要时减半记录范围直到适配空窗口。单条正文仍过大可使用既有 Omitted 语义保留位置与哈希，最低信封也放不下时，在保存任务或上传任何对象之前报 `budget_capacity`。调整过切点的 prefix 在拟合完成后只重算一次，定长尺寸占位值不会持久化或发送。此估算不把当前窗口余额、发送重试或跨 lineage 公平保证混为一谈；旧 pending 仍保持原请求字节。

## 4. 调度

- 投影默认停发：Hub 对话页直接渲染规范历史，投影只在显式设置 `--live-projection` 时运行。开启后投影防抖 5 秒。增量防抖默认 60 秒（`--delta-interval`）。
- 规范历史正文有独立的短防抖，默认有效值 5 秒（`--canonical-interval`；CLI 留空表示使用引擎默认，显式 0 会被拒绝；`MaxWait` 为 quiet 的 5 倍），与 60 秒的 delta 解耦：用户停笔后 Hub 对话页在约 10 秒内拿到新记录，不再等满分钟级 delta 周期。
- 通道之间仍有顺序约束：delta 到期时若 canonical 正文尚未发出，先 flush canonical，再发布并提交增量；反过来，canonical 已刷完、且没有 `--live-projection` 遗留的旧精确头 outbox 时，delta 不被 canonical 的静默计时阻塞。
- 投影与增量、canonical 各自独立：一方失败不阻止另一方，失败的错误合并返回。
- MaxWait 按首次未提交变化计时，使持续写入的源也进入待调度状态；它不是有限带宽竞争下的发送期限或公平下界。
- canonical 的短防抖有 O(已确认前缀) 的严格核验成本：每次真正 flush 都会重新哈希原生文件已确认前缀（缓存只避免重复解码，不作为命中依据）。空闲源不会触发（`canonChanged` 为零时 `Due` 为假），但持续写入的会话会更频繁地做整前缀核验；需要更低磁盘开销时可显式调大 `--canonical-interval`，代价是 Hub 对话页刷新变慢。
- 阶段七改为请求级两级等权服务：先选累计服务量最少的就绪 lineage，再选其中服务量最少的 canonical/delta/projection 通道；bootstrap 共用 delta 份额。每个单元最多一个 HTTP 请求尝试，之后重新选择。`budget.json` v2 在一次原子写入中提交窗口用量、两级服务计数、最后计费位置及被拒绝的大请求优先权；旧 `scheduler.json` 仅作一次迁移输入，保留旧窗口用量和负欠额，不兑现正信用，且不删除原文件。损坏、未知版本、溢出失败关闭。
- 不再按 tick 或小时授予信用。空转、重启和预算拒绝不重置服务量；重新活跃的流从当前公平水位进入，不累积休眠追赶奖励。固定持续就绪集合中，每级服务量偏差由进入时偏差和最大不可分割请求决定；硬预算仍逐请求限制。所选合法请求放不下本窗余额时保留其下一窗优先权，不让小请求反复抢光余额。永久容量错误、未满足依赖、网络故障不属于可服务集合，也不提供任意墙钟发送期限。
- Blob 的 UploadStep 持久保存实际 uploadID、partSize、已确认分片与期限，每次只做 init、一个 part 或 complete；不在每拍重发 init，不重切仍有效的服务端分片。投影对象 ACK 也单独持久化，上传后暂停可直接进入 publish，待确认投影重启后立即可重放，不重新等待防抖。
- 请求级交错要求 publish 不因同一租约下 canonical 前进而失效。新 Hub 宣告 `live-prefix-fence/v1`；仅新批次使用 `prefix-v1`，在事务内校验完整 ExpectedHead 是当前 canonical 历史的真实前缀，并保持 lease/epoch/runtime/copy/run 和 manifest 锚点一致。它不推进 canonical，也不赋予可恢复性。空模式仍执行旧精确 head 规则，旧 JSON/receipt 摘要和已保存 outbox 不变；旧精确 outbox 使用本地依赖屏障避免自身 canonical 请求越过它，因此旧 Hub 不宣称具备新模式的完全交错保证。CPU/磁盘扫描公平仍需阶段八处理。
- 主 JSONL 静默时，依赖仍有独立的 30 秒元数据检查：Claude 只遍历当前会话 UUID 的伴随目录，Codex 只 stat ledger 已声明的依赖，不扫描整个日期目录或 Agent home。每次最多 4096 项、32 层，ReadDir 分批 128 项；不调用 Collect，不读取或哈希正文。变化仅唤醒 delta，实际发送仍走严格闭包/内容校验；新增和修改可产生 From == To 的仅依赖增量，删除不静默退休旧依赖。初次采样不重复置脏，超限/元数据错误只提供唤醒和诊断，不成为新的发送许可。size/mtime/mode 指纹只是调度提示，同尺寸且保留时间戳的覆写不保证及时发现，不可把它作为上传完整性证明。持续巡检错误可能反复重置 quiet 计时，此时由 MaxWait 兜底；默认 quiet=60 秒时可能等到约 5 分钟才尝试严格发送，不是 60 秒的硬时延保证。
- 后台 worker 以 1 秒 tick 观察租约：空闲 pass 只读内存快照并对每个持有租约的会话做一次 `os.Stat`，不解析正文、不扫描目录、不发网络请求，也不读投影/ledger/任务游标、不重写 `status-*.json`（诊断只在观测到变化或真正执行单元时落盘）；依赖巡检与诊断上报仍各自保持 30 秒节奏，规范历史与增量防抖不变。异步准备池完成一次成功的本地读取后会非阻塞唤醒 worker（`prepReady`），已准备好的结果在下一拍立即被消费，不再空等一个完整 tick；失败的准备不唤醒，避免持续报错的源形成热循环。
- 单轮 tick 只调用一次 `source.Snapshot`，按 `NativeKey` 建索引交给每个会话；原生 home 匹配先比 `Key`，再用文件身份比较（兼容 Windows 盘符大小写与符号链接），不再逐会话 `EvalSymlinks`。
- 前缀摘要按 `(路径, 文件身份, size, mtime)` 共享缓存：追加/截断/重写都会失效，只在读取前后校验源未变时写回；同一 tick 内 canonical、依赖闭包、投影切点复用已验证前缀，避免重复全量重哈希。`deltas/` 任务清单与 baseline 存在性也按 tick 缓存，任务 Save/Remove 时精确失效。
- 本地 GC 每 5 分钟低频执行（1s tick 不扫盘）：`deltas/dependency-objects/*.staged` 仅删除超过 1 小时且未被任何 pending delta task 引用的文件（任务集损坏时 fail-closed），`blob-cursors/*.json` 只删 `done` 或已过期的游标。
- 停止/交接前，周期维护任务先收敛，最终检查点在 runtime.release 之前同步上传并经 Hub 确认；周期/手动采集仍异步。
- 后台 worker 与 `client.Run` 共用取消信号，停止时最多等待 5 秒。Step 只把快照交给 worker，不等待网络。

## 5. 验证记录

2026-11-05～06 各阶段的测试与复测记录已归档到 [实时同步验证记录](../archive/live-sync-verification.md)。

## 6. 当前边界与剩余工作

此处描述当前实现，不再把下方独立审查之前的历史缺口当作待办。

1. **真实 native resume 与 READY**：尚未实现可信的生产恢复证明。投影与增量仍只是 history-only / partial；Hub 生产验证器检查 partial 包的对象闭包和切点，拒绝所有 `verified` 升级，而不是信任 Runner 的标签。测试注入的 synthetic 验证器不属于生产能力。
2. **原生附件**：Codex 附件尚未实现；不得用投影或 delta 完整性冒充附件闭包完整。
3. **大记录**：超过 4 MiB 的完整原生记录仍显式阻断增量，需要人工完整检查点；没有分段的大记录上传协议。canonical 对未完成尾行保持保守等待，不能据此宣称最终检查点完整。
4. **真实栈覆盖范围**：`live_http_integration_test.go` 已运行 liveSync 本身并连到真实 Hub HTTP listener、sqlite 与 CAS；仍未覆盖独立 Hub 进程、跨物理设备和真实 Agent native resume。这些边界不能从同进程合成会话测试推断为已通过。
5. **前端范围**：Hub 界面不再展示实时投影视图，也不再提供投影正文搜索；投影通道默认停发（`--live-projection` 才启用），事件增量按默认配置上传并存储，`/live/{kind}` 分页与 `/live/search` 接口照常可读。搜索接口每次最多返回 32 条命中，是有限结果而非全量遍历；查询最多 256 个 UTF-8 字节，不接受换行或 NUL。客户端不下载或解释 delta scope 正文，不把投影转换为规范历史。
6. **预算边界**：后台 canonical 批次按序列化后的整个请求计费，与投影、增量共用持久预算；停止与显式完整检查点是最终一致性路径，不等待后台防抖，强制提交精确尾部。这些显式路径不代表同一后台预算下的吞吐保证。诊断有独立的有界发送限制，见 [live-status-diagnostics](live-status-diagnostics.md)。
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
