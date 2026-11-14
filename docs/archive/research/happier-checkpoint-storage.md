# Happier：原生恢复材料的上传、保存与生命周期

核对日期：2026-11-04。固定源码：`happier-dev/happier@c1e74e521fa2e725702ae21b472afe46a9d2d6c6`。不声称该提交是最新默认分支或当前发行版。本次读取该提交的第一方源码，未安装依赖、运行测试、启动 Happier/Agent，未读取本机认证。链接行号来自原始文件，包含空行。

本文补充 [Codex 原生恢复](happier-codex-resume.md)、[Claude 原生恢复](happier-claude-resume.md)，重点回答“材料怎样上传、保存，源机器离线后还能否恢复”。以下“恢复点”仅作 AgentRepo 需求用语；不能把 Happier handoff 的 `progress.checkpoint` 直接解释为云端可恢复快照。

## 1. 关键结论

**本次追到的 Happier 原生 handoff 是“本地持久化交接材料 + 在线机器间传输 + 目标导入”，不是服务端长期保存原生恢复点。** 源 daemon 写 `provider-bundle.bin` 与 `source-export.json`；目标 daemon 拉取文件并导入。`server_routed_stream` 的服务端 owner 只验证/计数/向另一台机器 Socket.IO room 转发 envelope，没有在这个处理链路写原生文件、对象存储或 checkpoint 数据库记录。
[源端落盘与记录](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/api/machine/rpcHandlers.sessionHandoff.ts#L1728-L1754)、[目标拉取入口](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/api/machine/rpcHandlers.sessionHandoff.ts#L3083-L3098)、[服务端内存状态](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/server/sources/app/api/socket/machineTransferHandler.ts#L16-L20)、[服务端实际转发](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/server/sources/app/api/socket/machineTransferHandler.ts#L258-L279)。

因此，**源机器离线、目标尚未取得完整材料时，不能依靠该服务端 relay 单独补出原生恢复材料**。这是根据已追到的读写链路作出的推断，未做断网实测；目标已导入完整原生状态后的本地 resume 是另一种情况。即使托管聊天记录还在服务端，也不能据此认定它等同于可导入的 Claude/Codex 原生文件。
[relay 请求仍指定源机器](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/api/machine/rpcHandlers.sessionHandoff.ts#L1029-L1038)、[源机器从本地 export 文件供给](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/api/machine/rpcHandlers.sessionHandoff.ts#L1981-L1995)、[服务端聊天记录模型](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/server/prisma/schema.prisma#L667-L695)。

## 2. 原生 bundle 的格式与保存位置

原生导出先形成 provider bundle；文件内容可用 `(filePath, offsetBytes, sizeBytes)` 表达。打包时将文件引用替换为 entry，并将切片逐段流式写入一个**自定义、未压缩的二进制文件**：

```text
HAPPIER_SESSION_HANDOFF_BUNDLE_V2\n
8 字节 big-endian JSON manifest 长度
JSON manifest（bundle 结构 + entry sizeBytes）
entry 0 原始字节 | entry 1 原始字节 | ...
```

这条 writer 没有 ZIP/tar/gzip；也没有把所有原生文件整体 base64 后塞进 JSON。内存常驻的是结构化 manifest，文件按至多 1 MiB 的复制缓冲区写入；manifest 上限为 64 MiB。网络 envelope 的 base64 是后面的传输编码。
[格式常量与结构](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/session/handoff/sessionHandoffProviderBundleFile.ts#L14-L28)、[引用投影](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/session/handoff/sessionHandoffProviderBundleFile.ts#L56-L72)、[流式复制](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/session/handoff/sessionHandoffProviderBundleFile.ts#L95-L119)、[序列化与发布](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/session/handoff/sessionHandoffProviderBundleFile.ts#L133-L183)。

正常持久化路径都位于 **CLI 本机**。`activeServerDir` 的名字表示“按已选择服务端隔离的 CLI 目录”，不是远程服务器磁盘：其值是本机 `happyHomeDir/servers/<activeServerId>`。
[CLI 本地目录基址](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/configuration.ts#L376-L380)、[服务端选择后的本地路径](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/configuration.ts#L405-L415)。

| 本机路径（相对 activeServerDir） | 用途 |
| --- | --- |
| `session-handoff/<handoffId>/provider-bundle.bin` | 源端固化的原生 bundle |
| `session-handoff/<handoffId>/source-export.json` | handoff/session/machine 身份、导出时间、bundle 路径/大小/hash，可含 workspace manifest |
| `session-handoff/<handoffId>/received-provider-bundle.bin` | 目标接收到的原生 bundle |
| `session-handoff/prepare-target-jobs/<jobId>.json` | 目标准备工作的持久任务记录 |

[export record 字段](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/session/handoff/state/sessionHandoffSourceExportStore.ts#L20-L50)、[材料路径](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/session/handoff/state/sessionHandoffSourceExportStore.ts#L81-L99)、[任务路径及原子记录写入](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/session/handoff/prepare/sessionHandoffPrepareTargetJobStore.ts#L513-L537)。

另有 `os.tmpdir()/happier-session-handoff-provider-bundles/provider-bundle-<uuid>.bin` 的临时 payload helper，注册 `dispose` 删除自身。不能把该临时 helper 与上述按 handoff 保存的正式 source export 混为一谈。
[临时 payload helper](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/session/handoff/sessionHandoffProviderBundleFile.ts#L186-L203)。

## 3. 传输、校验与目标 staging

1. **源端冻结成文件再发布。** bundle 写到独占创建的 `.<uuid>.tmp`，以 `0600` 打开，写完关闭后 rename 到正式路径，再计算文件 SHA-256；`source-export.json` 使用共享原子 JSON writer。这里可称“通过临时文件发布完整文件”，不把它扩张为掉电级持久性保证。
   [bundle 发布](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/session/handoff/sessionHandoffProviderBundleFile.ts#L148-L183)、[source record 写入](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/session/handoff/state/sessionHandoffSourceExportStore.ts#L199-L232)。
2. **direct_peer。** 源机发布 HTTP endpoint、随机 bearer token 与到期时间；目标先 open，再按 `/chunks/<sequence>` 请求。通常直接连接源机，可配置允许 relay fallback；格式或 manifest 错误不进入普通网络 fallback。
   [发布与认证候选](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/machines/transfer/directPeerTransport.ts#L747-L803)、[分片请求](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/machines/transfer/directPeerTransport.ts#L1382-L1412)、[回退边界](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/api/machine/rpcHandlers.sessionHandoff.ts#L1113-L1145)。
3. **server_routed_stream。** 目标通过 machine channel 发 `open` 给源机，源机从持久化 export 获取文件，按 `chunk → ack → ... → finish` 回应；服务端只是把 envelope 发给相应 machine room。这里的“上传”是源到目标的在线流量，不是“先上传云端、以后任意下载”。
   [目标 open](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/machines/transfer/serverRoutedTransport.ts#L918-L926)、[源端读本地文件](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/api/machine/rpcHandlers.sessionHandoff.ts#L1981-L1995)、[chunk/ack/finish](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/machines/transfer/serverRoutedTransport.ts#L625-L681)、[服务端转发](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/server/sources/app/api/socket/machineTransferHandler.ts#L258-L264)。
4. **接收端 staging。** 使用随机 `.<uuid>.part` 文件顺序写入，增量计算完整明文 payload SHA-256；finish 的 hash 相同才 rename，失败/abort 删除 part。名为 `manifestHash` 的值在这里实际上是**整个 bundle 文件的摘要**，不是仅 JSON manifest 的摘要，也不是持久化 checkpoint ID。
   [文件源完整 hash](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/machines/transfer/transferPayloadSource.ts#L64-L85)、[接收与校验发布](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/machines/transfer/transferPayloadFileSink.ts#L17-L65)。
5. **导入前解析。** 接收文件校验后解析自定义 manifest，检查条目长度与最终文件长度，将 entry 重新映射为该接收文件内的切片，再交 provider importer。原生文件集合与 importer 的恢复语义见两份专项笔记。
   [解析与切片重建](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/session/handoff/sessionHandoffProviderBundleFile.ts#L255-L301)、[provider 分发](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/session/handoff/importSessionHandoffProviderBundle.ts#L1-L34)。

两种 transport 共用分片加密 helper：每片生成随机数据 key 与 nonce，AES-256-GCM 的 AAD 绑定 transferId/sequence，数据 key 封装给接收公钥，密文与 key envelope 编成 base64。它说明传输层的保护；本地 `provider-bundle.bin` writer 存的是 manifest 与原生明文字节，本研究未发现该 writer 的静态加密层。
[AAD](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/machines/transfer/transferChunkEncryption.ts#L32-L36)、[分片加密](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/machines/transfer/transferChunkEncryption.ts#L103-L151)、[本地写入字节](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/session/handoff/sessionHandoffProviderBundleFile.ts#L162-L175)。

## 4. 重试、TTL、cleanup 的实际边界

| 层级 | 已见实现 | 不能据此声称 |
| --- | --- | --- |
| 原生文件网络传输 | 分片序号、ACK、重复已收片 ACK、乱序拒绝；请求初始 sequence 为 0，新的接收 sink 创建随机 part | 已有持久化字节偏移，断线/重启后可从某片继续 |
| direct_peer publication | 默认 TTL 10 分钟、默认片 256 KiB，片大小硬上限 512 KiB；注册项过期/清除会 dispose payload source | bundle 文件本身的保留期是 10 分钟 |
| server relay transfer | 默认超时 10 分钟且可覆盖；按最近收到 envelope 的活动续超时，硬上限 30 分钟；超时清活跃状态 | 服务端保存 10 分钟离线下载副本 |
| 本地 source export | 文件与 JSON 可以重新读取；relay responder 重启后可从持久 export 供给 | 源机器永久离线也能继续提供文件 |
| handoff 终态 | commit/abort 释放 provider 传输文件；保留的任务/元数据用于状态与恢复判定 | 每次 handoff 完成自动积累一份长期可选恢复点 |

[ACK 与乱序](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/machines/transfer/serverRoutedTransport.ts#L794-L813)、[新传输从零开始](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/machines/transfer/serverRoutedTransport.ts#L590-L603)、[接收序号初值](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/machines/transfer/serverRoutedTransport.ts#L732-L738)、[peer 从零遍历片](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/machines/transfer/directPeerTransport.ts#L1382-L1389)、[TTL 与片默认值](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/machines/transfer/transferRuntimeConfig.ts#L9-L24)、[peer 过期清理](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/machines/transfer/directPeerTransport.ts#L700-L733)、[relay 超时配置](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/machines/transfer/transferRuntimeConfig.ts#L141-L162)、[relay 活动超时](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/machines/transfer/serverRoutedTransport.ts#L784-L787)、[超时硬上限](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/machines/transfer/serverRoutedTransport.ts#L33-L35)、[持久 export 重新供给](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/api/machine/rpcHandlers.sessionHandoff.ts#L1981-L1995)。

`releaseTransferFiles` 先从 `source-export.json` 去掉 `providerBundle` 字段，再删除正式源 bundle 和 received bundle；它不会在该函数删除整份 source record 或 workspace manifest。V1 commit/abort 均调用该函数；V2 commit 通过 target artifact cleanup 调用，另对同机 source export 保留至 source cleanup；V2 abort 也释放传输材料。因此“持久化了任务记录”与“仍保存可供以后恢复的材料”必须分开。
[释放函数的精确范围](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/session/handoff/state/sessionHandoffSourceExportStore.ts#L257-L267)、[V1 commit](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/api/machine/rpcHandlers.sessionHandoff.ts#L3630-L3634)、[V1 abort](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/api/machine/rpcHandlers.sessionHandoff.ts#L3713-L3717)、[V2 target cleanup 的同机例外](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/api/machine/rpcHandlers.sessionHandoff.ts#L1603-L1611)、[V2 commit 调用](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/api/machine/rpcHandlers.sessionHandoff.ts#L3428-L3430)、[V2 abort 调用](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/api/machine/rpcHandlers.sessionHandoff.ts#L3470-L3474)。

在已追到的 provider bundle store/cleanup 链路里，没有看到“保留最近 N 个原生恢复点”、按时间选择恢复点、服务端原生材料引用计数/GC 或跨任务内容去重。没有全仓库穷尽证明 Happier 不存在其他存储用途；这里的否定结论仅限这条原生恢复材料链路。

## 5. 三类数据不能混用

- **原生 provider bundle**：按 handoff 聚合成一个文件、整体 hash、在线 transfer、目标 importer、交接终态释放。这是本报告的研究对象。
- **工作区 replication**：独立的 manifest、digest/blob pack、目标 replication engine、`one_way_safe` 与 baseline；CLI 有独立 `WorkspaceReplicationCasStore` 和 jobs/CAS GC。它们不等于“服务端永久存了一份原生会话 bundle”。
  [handoff 接入工作区引擎](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/session/handoff/workspaceReplicationAdapter/sessionHandoffWorkspaceReplicationAdapter.ts#L301-L335)、[本地工作区 CAS](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/workspaces/replication/cas/workspaceReplicationCasStore.ts#L20-L48)、[工作区 GC 入口](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/cli/src/workspaces/replication/createWorkspaceReplicationEngine.ts#L1-L13)。
- **服务端聊天投影/状态**：数据库 `Session` 保存 metadata/agentState 等，`SessionMessage` 保存消息 content/seq 等；这些字段不证明服务器持有 Claude JSONL 或 Codex rollout/history_base 的完整原生恢复闭包。
  [Session 模型](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/server/prisma/schema.prisma#L291-L306)、[消息模型](https://github.com/happier-dev/happier/blob/c1e74e521fa2e725702ae21b472afe46a9d2d6c6/apps/server/prisma/schema.prisma#L667-L695)。

## 6. 对本任务可直接复用的经验与待验证项

可复用的是文件切片引用、流式打包、完整 payload hash、`.tmp/.part → rename` 发布、导出记录与目标任务持久化，以及“传输材料成功”和“原生 resume 成功”分别判定。若 AgentRepo 的目标是**源离线后仍能恢复**，还需自己的服务端持久材料、checkpoint 发布原子边界、保留与回收规则；Happier 此 handoff relay 不能直接提供该保证。

尚未验证：断线及 daemon 重启的实际可恢复范围；强制掉电后的持久性；端到端恢复成功及所需 CLI 版本；所有临时文件/陈旧任务是否有定时扫描兜底；真实网络下大文件的吞吐与峰值内存。以上应作为后续验证项，不能用源码存在或注释中的 durable/resumable 字样代替运行证据。

## 7. AgentRepo 当前实现：已经有持久恢复点，不必改成在线交接包

以下核对的是 2026-11-04 的本地工作区（包含未提交修改），不代表已发布版本。此次只调研并写文档，未修改实现，也未重新运行测试。

| 环节 | 当前实现与来源 |
| --- | --- |
| 原生材料采集 | `agentstate.Engine.Export` 调用 Agent adapter 收集所选物理副本及原生依赖；逐文件计算 SHA-256，导出结束重新检查整个文件集合，变化则拒绝发布混合快照。[export.go](../../internal/agentstate/export.go#L40) |
| Runner 冻结材料 | `Capture` 将文件和 manifest 固化到 `<RunnerDataDir>/runner/checkpoint-objects/<sha256>`，从固化的主文件计算 `NativeCut` 和 `CoversThrough`，后续上传这些冻结字节。[runner_protocol.go](../../internal/app/runner_protocol.go#L94) |
| 上传 | `Publish` 先上传文件对象，再上传 manifest。`BlobClient.Upload` 支持整对象去重、复用未过期上传、跳过已收分片及分片重试；HTTP 数据传输独立于控制连接。[Publish](../../internal/app/runner_protocol.go#L179)、[BlobClient](../../internal/transport/hubclient/blobs.go#L69) |
| 分片与完整性 | 默认 8 MiB 分片、未完成上传 TTL 为 24 小时；上传分片校验 SHA-256，Complete 合并后重新校验整体长度和 hash，发布到 CAS。[配置](../../internal/content/blobs.go#L36)、[完成上传](../../internal/content/blobs.go#L484) |
| Hub 材料位置 | 原生对象和 manifest 位于 `<HubDataDir>/hub/objects/<sha256[:2]>/<sha256>`；上传暂存位于 `hub/uploads`。[files.go](../../internal/storage/contentfs/files.go#L14) |
| 检查点记录 | `Checkpoint` 保存 claim、原生 cut、覆盖的云端历史头、manifest hash、文件对象集合和捕获模式；lineage 状态中的 `Checkpoints` 保存版本，`RecoverableCheckpoint` 指向候选恢复点。[types.go](../../internal/sessions/lineage/types.go#L121) |
| 提交边界 | `checkpoint.put` 校验 claim、历史前缀和原生材料；Hub verifier 重读 CAS 并校验 hash、主记录 cut/head 和对象闭包。SQLite 在同一事务内建立对象 pins 和保存协议状态。[checkpoint](../../internal/sessions/lineage/service.go#L837)、[verifier](../../internal/app/protocol_checkpoint.go#L18)、[transaction](../../internal/storage/sqlite/lineage.go#L21)、[Pin](../../internal/storage/sqlite/lineage.go#L260) |
| 来源离线恢复 | 目标从 Hub 的 lineage 授权对象接口下载 manifest 与闭包，经 Stage → PlanRestore → ApplyRestore 导入目标 home；这条准备路径不需要来源 Runner 提供文件。[hub_runner.go](../../internal/app/hub_runner.go#L232)、[对象下载授权](../../internal/transport/httpapi/hub_sessions.go#L271) |
| 保存触发 | 当前支持手动请求、默认每 15 分钟的 live 捕获，以及受管进程停止后的 quiesced 捕获；周期可配置为 0 关闭。它们读取已知、已选副本，不恢复全目录周期发现。[CLI 配置](../../cmd/agentrepo/args.go#L76)、[captureDue](../../internal/runner/protocol.go#L419)、[stopLocal](../../internal/runner/protocol.go#L755)、[扫描边界](../../design/hub-sessions.md) |

**“保存了一份检查点”与“可以恢复到云端最新历史”是两个事实。** 当前 `refreshRecoverable` 只在检查点覆盖头与当前 `HistoryHead` 完全相等时将 `Recoverable` 置为 true。旧检查点可以保留、用于显式分叉；不能用它强行续写最新 lineage。`live` 表示没有证明进程停止，不能从一个可读快照推断执行权已经转移。[refreshRecoverable](../../internal/sessions/lineage/service.go#L922)、[目标准备检查](../../internal/app/hub_runner.go#L232)。

### 已发现的具体缺口

1. **运行中保存缺少独立、持久化的待上传任务。** `captureCheckpoint` 的 live 流程在内存里串行推进；中断后虽有冻结对象及可复用的 Hub 上传分片，仍可能重新捕获，而不是恢复原任务。停止路径已经有 `ProtocolReceipt.Checkpoint/PendingCheckpoint` 和原子 JSON 回执，可作为实现参照，不能将这一能力直接推广为所有 live 保存均可重启续传。[live 流程](../../internal/runner/protocol.go#L465)、[回执结构](../../internal/runner/protocol.go#L44)、[原子回执](../../internal/runner/protocol.go#L137)、[停止补传](../../internal/runner/protocol.go#L955)。
2. **对象暂存授权与检查点发布写权不是同一个边界。** 现有 blob 入口检查设备、仓库、Lineage/Copy 归属，但这条入口没有直接校验当前 lease；`checkpoint.put` 再校验 claim，并处理过期归档、受限最终包补交。如果协议要求“上传对象本身也必须持有效租约”，应补充上传 admission，并为已冻结的停止最终包定义明确例外，不能笼统声称每个上传请求都已有租约校验。[blobCaller](../../internal/transport/httpapi/blobs.go#L21)、[checkpoint claim/归档规则](../../internal/sessions/lineage/service.go#L837)。
3. **未见完整的版本保留与对象回收策略。** 当前会清理过期上传任务和分片；本次检索未找到按最近 N 版/时间窗裁剪检查点、回收 Runner 冻结对象和 Hub 孤立 CAS 对象的完整流程。已有 pins 能表达保留关系，但不等于已经实现 GC。[上传清理](../../internal/content/blobs.go#L802)、[pins](../../internal/storage/sqlite/lineage.go#L260)。
4. **分片续传不等于跨版本增量存储。** 当前 CAS 按完整文件 hash 寻址。主 JSONL 追加后 hash 改变，会产生新对象；8 MiB 分片仅用于传输，不能据此声称每次只上传新增尾部。[Upload](../../internal/transport/hubclient/blobs.go#L69)、[uploadParts](../../internal/transport/hubclient/blobs.go#L147)。

## 8. 建议的上传、保存和恢复方案

**建议保留 AgentRepo 的“版本化原生 manifest + Hub CAS + lineage 检查点引用”，借鉴 Happier 的冻结、持久任务、完整性校验和目标导入，不照搬其在线 relay 作为云端恢复点。** Handoff 继续只是上层操作编排，不新增底层 Handoff 实体。以下是建议，尚未实现：

```text
已纳入监听的物理 Copy + 合法授权
    → 冻结原生文件闭包，确定 cut/head
    → 原子保存本地待上传任务及固定 manifest
    → 幂等上传文件对象，再上传 manifest
    → Hub 校验材料，提交 checkpoint + pins
    → 返回检查点保存 ACK
    → 目标 Runner 从 Hub 下载并校验，暂存/导入，登记新 Copy
    → 按执行协议启动并确认原生 resume
```

### 8.1 保存什么

- **恢复材料保留原生字节。** Claude 主 JSONL 及 AgentRepo 已支持的伴随文件；Codex 主 rollout 和 `history_base` 依赖闭包。按 provider 定义必要集合，不把 Happier Claude 入口只传主文件当成删除已有依赖支持的理由。认证由目标 Runner 自行配置，不把整个 home、token 或登录数据库打包。[Claude 对比](happier-claude-resume.md)、[Codex 对比](happier-codex-resume.md)。
- **沿用现有两层记录。** manifest 描述 Agent、原生 ID、CLI/格式版本、源平台/路径、文件 kind/path/hash 及 adapter 数据；Checkpoint 绑定 lineage/copy/claim、cut/head 与 manifest。必要时版本化补充文件长度、backend、导出器版本与依赖范围；不再造一套平行云端会话身份。[Manifest](../../internal/agentstate/manifest.go#L45)、[Checkpoint](../../internal/sessions/lineage/types.go#L121)。
- **待上传任务保存固定内容。** 原子记录 checkpoint ID、manifest hash、原始 claim、阶段、错误和重试信息，冻结后重试同一份材料，避免每次改时间戳、重新读取正在变化的源文件。Runner 继续使用文件持久化，不因此引入 Runner SQLite。租约过期后不能靠恢复任务获得新写权：按协议归档、受限最终包补交，或在新授权下重新捕获。

### 8.2 何时算保存成功

- “正在冻结”“正在上传”“等待 Hub 确认”“已保存”分别展示；只在 Hub 完成材料验证、提交检查点及 pins、返回 ACK 后显示“已保存”。单独收齐 blob 还不能算检查点发布。
- 另行展示 `coversThrough` 与最新历史的距离，以及“可恢复到最新历史”状态。保存 ACK 丢失重试仍使用同一个 checkpoint/request ID；新历史产生导致旧点落后时，保留旧点并继续补齐，不将它冒充最新点。
- Hub ACK 后，恢复材料的权威位置是 Hub CAS；目标从 Hub 恢复，来源 Runner 可以离线。删除源端临时任务或缓存前，先确认 Hub 已提交引用。不要将本地文件写成功称为云端保存成功，也不要将材料可导入称为真实模型续聊已经验证。

### 8.3 触发、性能与清理

- 继续区分目录发现、已选文件历史读取和恢复点保存。连接/Hub 显式请求发现目录；手动、定时和停止保存只处理已管理副本，不因保存重新扫描所有 79 个候选。启动调度与检查点上传分开排队，防止大文件上传堵住目标启动及控制消息。
- 第一阶段沿用整文件 CAS 和现有可续传上传，先补持久任务与状态；用实际 JSONL 大小、文件数量、冻结耗时、重复读取字节数、上传字节数测量代价。只有这些数据证明必要时，再设计文件切片/chunk CAS 的跨版本去重；压缩、传输分片和持久 chunk 去重应分别评价。
- 为版本保留制定明确策略。最新可恢复点、用户保留点、分叉依赖、正在恢复的 Run/Reservation 和待提交材料都须受到保护；先解除可删除检查点引用，再对无引用对象做带宽限期的回收。Runner 缓存与 Hub 上传暂存分别清理，不能套用 Happier commit/abort 后删除交接包的生命周期。
- 备份必须同时覆盖 SQLite 检查点引用和 CAS 闭包；只备份聊天投影或数据库都不足以恢复原生会话。采用一致的停机备份或可验证的快照流程，并以现有 `verify` 检查引用与文件完整性。[运行目录及 verify](../../directory-structure.md)。

## 9. 后续验证清单

以下是建议验收，**本次没有执行**：

1. A 保存收到 Hub ACK 后离线，清空 B 的测试目标 home，从 Hub 恢复并核对 native ID、原生历史及实际新一轮输入。
2. 在冻结后、传输中、对象收齐未提交、Hub 已提交但 ACK 丢失四个位置中断/重启，验证固定任务重试、内容不变、发布幂等和无重复进程。
3. 上传期间产生新历史：旧恢复点保留但不显示可恢复最新，最新点补齐前拒绝强行续写；旧 lease 补交遵守归档/最终包规则。
4. 缺文件、hash 不符、Codex 缺祖先/前缀冲突、Claude 伴随文件，以及替换/截断/持续追加，分别验证拒绝或协调结果，不覆盖源副本。
5. 回收期间存在分支、恢复中的 Run、未完成上传，验证引用对象不会丢失；来源离线后再做备份恢复验证。
6. 79 个未选候选加一个选中大文件，测量手动/定时保存与目标启动耗时，证明没有重新进行全目录发现。

双 Runner 假 Agent 用于验证上传、保存、故障和授权流程；真实 Codex/Claude 的原生历史读取、身份确认和模型续聊单独记录。Happier 的源码存在、AgentRepo 已有的假 Agent 测试，都不能代替这一步。
