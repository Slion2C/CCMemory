# 跨设备仓库身份（Issue #20）

Runner 和 local 模式从会话 CWD 探测 Git 元数据。Hub 持久化每个设备的完整目录快照，网页按 `repoKey` 归组；原 `project` 字段保持不变。

- 网络远程规范化为 `git:<host>/<path>`：支持 HTTP(S)、SSH、Git 协议与 SCP 形式，统一大小写、重复斜杠、尾随 `.git/` 和各协议默认端口。优先使用 origin，否则使用名称排序首个远程。保留非默认端口；文件/本地远程不建立跨设备身份。URL 入库和响应前去除 userinfo、query、fragment。
- `rev-parse --git-common-dir` 识别同一克隆的公共目录，包括 linked worktree。无远程时，以设备 ID 加公共目录摘要生成 `local:` 键；非 Git 目录使用设备 ID 加 CWD 摘要。网页标为“仅限本机”。补齐远程后，下一次快照替换旧映射并归入对应网络仓库。
- 所有 Git 子命令都使用临时、无 include 的隔离元数据目录；远程与危险状态配置由 AgentRepo 直接解析 `.git/config`，因此仓库 `[include]`/`[includeIf]` 永远不会打开目标文件。命令带 `--no-optional-locks`，环境强制 `GIT_OPTIONAL_LOCKS=0`、`GIT_TERMINAL_PROMPT=0`，忽略继承的 Git 路径/配置覆盖及全局和系统配置，禁用 fsmonitor。不读取凭据文件，不访问网络，不修改工作树、索引或引用。每个目录总超时 2 秒，最多 4 并发，单命令输出上限 64 KiB。失败时保留设备范围身份；状态失败使用 `statusKnown: false`，不误报干净。无提交的仓库 `headSha` 为空，已提交仓库使用确定的 commit 对象 SHA。
- Runner 在 hello 确认后首次同步，默认每 5 秒重扫；会话或工作区内容改变时推送 `workspaces` 完整快照。Hub 的 `POST /api/refresh` 广播即时重扫请求（异步完成）。观察时间不参与变更摘要，工作区状态不做缓存，以免遗漏外部文件修改。控制帧上限 4 MiB。
- SQLite 0004 新增会话身份列和设备工作区表，工作区观察使用 JSON 整体存储，并以设备/CWD 为主键、repoKey 建索引。会话与映射在同一事务内替换；离线设备保留最后观察值，撤销设备不再参与查询。升级时从原配对记录恢复设备仓库授权范围。
- Hub 从已认证设备身份和脱敏远程重新推导仓库键、短名和本机标记，不信任上报的这些字段。受限令牌对稳定 `repoKey` 精确匹配；旧短名只有在可见数据中唯一对应一个稳定身份时放行，旧 `project` 还绑定设备范围，歧义时拒绝。浏览器读取及设备上报均应用该规则。重新配对会使旧连接代次失效并清除旧目录快照，避免授权缩小时残留。未知/越权仓库查询对受限令牌返回同样的 403。
- Hub 的远程会话键增加 `device:<id>:` 前缀，防止克隆原生会话 ID 碰撞；local 会话键保持不变。local 模式只展示本机目录。远程历史和终端 RPC 属于后续切片，本切片明确拒绝从 Hub 本地路径执行远程会话。

`GET /api/sessions` 附带 `repositories`；`GET /api/repos` 提供相同的仓库聚合。`?repo=` 可使用稳定键、短名或旧 `project`。映射包含设备 ID/名称/在线状态、CWD、工作树根、公共目录、脱敏远程、完整 HEAD SHA、干净状态及观察时间。网页展示短 SHA，悬停查看完整值。

验收对应的 Go 测试：

| 验收 | 测试 |
| --- | --- |
| 1. 远程规范化、公共目录与稳定键 | `TestNormalizeRemoteURL`、`TestNormalizeRemoteAndCommonDir` |
| 2. 多设备异路径同远程归并 | `TestMultiRunnerSameRemoteMergesRepo` |
| 3. 无共同身份绝不误并 | `TestSameDirNameWithoutSharedRemoteNeverMerges`、`TestLocalOnlyDeviceIsolationAndPromotion` |
| 4. 本机标记及补远程归并 | `TestLocalOnlyRepoPromotesAfterAddingRemote`、`TestLocalOnlyDeviceIsolationAndPromotion` |
| 5. HEAD 与工作区状态同步 | `TestProbeHeadSHAAndCleanStatus`、`TestRunnerReportsHeadAndCleanState` |

权限与持久化回归：`TestRepositoryScopesMatchKeyNameAndLegacyProject`、`TestDeviceSnapshotEnforcesPairingScopesAndSanitizes`、`TestRePairNarrowingGrantClearsOldSnapshot`、`TestWorkspaceSnapshotPersistsAndRollsBackAtomically`、`TestUpgradeV2PreservesPairedRepositoryScopes`。Git 写命令仅用于测试的临时仓库准备；缺少 Git 时真实仓库测试跳过。

网页渲染由 `web/tests/repositories.spec.ts` 验证多设备路径、HEAD、干净/改动状态、本机徽标与身份升级。该浏览器测试使用固定 API 数据；真实 Runner → Hub 同步由上述 Go 集成测试验证。原有 `local.spec.ts` 和 `search.spec.ts` 验证本地模式回归。

实现归属：`sessions` 定义仓库身份与授权匹配规则，`storage/gitmeta` 执行只读 Git 探测，`devices` 校验并接收工作区快照，`storage/sqlite` 原子替换快照，`runner` 调度同步，`transport` 负责 HTTP/WS 编解码；由 `app` 注入扫描、探测与通信实现。迁移 0005 保存内容引用的创建时仓库身份，0006 记录设备是否已经提供快照。

2026-11-02 合并验证：Windows 的 `go test ./...`、`go test -race -p 1 ./...`、`go vet ./...`、`go build ./...` 和测试入口检查通过；前端构建及 Playwright 全量 45 项通过。Linux（WSL Ubuntu，隔离源码目录）的适用 Go 测试、静态检查、构建与测试入口检查通过。竞态检测发现并修复了 Git 路径解析结果覆盖后台清理键的问题，新增回归测试在两种环境通过。真实 Agent 跨机交接未执行，以上结果不代表该验收完成。
