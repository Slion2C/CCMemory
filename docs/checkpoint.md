# 检查点

状态：v2 已确认。整理日期：2026-10-31。

检查点是最小可恢复单元。它把同一次采集得到的代码现场、原生会话包和 JSONL 读到的位置绑在一起。保存和恢复是两个操作：发布方不必等订阅方在线，订阅方只消费已经 READY 的检查点。这里的发布和订阅是“写成可获取的检查点”和“另一台设备来取”，不是消息中间件。

Git 对象如何生成、worktree 如何回收，见 [工作区一致性方案](workspace-consistency.md)。执行权与运行模式见 [总体架构](architecture.md)。

## 组成

一次 READY 检查点同时具备三样东西：

| 部分 | 内容 | 存放 |
| --- | --- | --- |
| Git 快照 | 原 HEAD、index 树、工作区树，含纳入清单中的未跟踪文件 | `refs/agentrepo/checkpoints/<session_key>/<checkpoint_id>` |
| 原生会话包 | 脱敏后的 JSONL、适配器声明的伴随文件、清单 | Hub 内容寻址目录 |
| JSONL 偏移 | 纳入本次检查点的最后一条完整记录的字节偏移 | 检查点元数据 |

偏移之后的尾部属于下一次检查点，或在源设备失联时进入孤立备份。恢复使用的 JSONL 截止到该偏移，从而和 Git 快照是同一边界。

不把 Codex 的 `history_base` 分页链解析作为打包前提。Watcher 跟踪到的 JSONL，加上适配器明确列出的少量伴随文件，就构成原生包。伴随文件缺失时，包标记为不完整，resume 失败后走交接包，不把残缺包标成可原生恢复。

## 清单字段

| 字段 | 含义 |
| --- | --- |
| `checkpoint_id` / `format_version` | 检查点标识与格式版本 |
| `repository_key` / `session_key` | 仓库与平台会话 |
| `run_id` / `device_id` / `owner_version` | 发布者。只有当时的执行权版本可以发布 |
| `agent_type` / `cli_version` / `native_session_id` | 原生链上的节点。小版本差异仍可尝试 resume |
| `head_sha` | stash 的第一父提交，即采集时的 HEAD |
| `index_sha` | 第二父提交，即采集时的 index |
| `worktree_sha` | stash 提交本身，树是工作区 |
| `ref` | `refs/agentrepo/checkpoints/<session_key>/<checkpoint_id>` |
| `jsonl_blob_id` / `jsonl_offset` | 脱敏副本与纳入的字节偏移 |
| `native_manifest_blob_id` | 原生包文件清单与各自 SHA-256 |
| `included_paths` / `excluded_paths` | 纳入与排除范围 |
| `redaction_count` | 上传副本中被替换的敏感片段数量 |
| `created_at` / `status` / `failure_reason` | 时间与完整性 |

`status` 只描述这一次保存：`LOCAL_CAPTURED`、`UPLOADING`、`READY`、`FAILED`。恢复另记在恢复记录里，不把“目标设备已经跑起来”写回检查点状态。

恢复记录：

| 字段 | 含义 |
| --- | --- |
| `restore_id` / `checkpoint_id` | 某设备对某检查点的一次恢复 |
| `target_device_id` / `target_run_id` | 恢复后的执行 |
| `owner_version` | 这次恢复拿到的执行权版本 |
| `mode` | `native_resume` 或 `handoff_package` |
| `status` | `RESTORING`、`VERIFIED`、`RUNNING`、`FAILED` |

同一 `checkpoint_id` 的上传重试复用已完成的分片和已推送的 Git 对象。同一 `run_id` 的启动重试先查询，不额外拉起进程。

## 保存

保存由用户手动触发，或在 Agent 回合结束、工具写入停止后的空闲边界自动触发。另一台设备是否在线与这次保存无关。保存也不自动把执行权交出去。

```mermaid
sequenceDiagram
    autonumber
    actor U as 用户
    participant R as 源设备 Runner
    participant G as Git 远程
    participant H as Hub

    U->>R: 保存检查点，或进入空闲边界
    R->>R: 停收新输入，等待受控写入结束
    R->>R: git stash create，不改 HEAD、index 与工作区
    R->>G: 推送 SHA 到 refs/agentrepo/checkpoints/...
    G-->>R: 引用可读取
    R->>R: 取 JSONL 完整行的偏移，脱敏上传副本
    R->>H: 分片上传原生包与清单
    H-->>R: 校验哈希与必填项
    H->>H: 标记 READY
    R-->>U: 显示可恢复点；本机可以继续运行或停止
```

采集中若发现工作区或 JSONL 又发生了未包括的写入，本次结果作废并重新采集，不把撕裂的快照标成 READY。Git 推送成功而 Hub 登记失败时，用同一个 `checkpoint_id` 继续登记。只有引用可获取、原生包哈希匹配、偏移落在完整记录边界上，状态才是 READY。

本地已经生成、尚未上传完成时，界面显示仅本机持有。源设备在上传完成前关闭后，其他设备看不到这次未完成的检查点。

## 大文件通道

Runner 不打开 Hub 的 SQLite，也不写 Hub 的 blob 目录。`local` 模式下 Runner 仍调用进程内的 Hub API，依赖方向保持一致。

上传与下载使用 HTTPS，不把大文件塞进 WSS 控制帧。

1. `POST /api/sessions/{session_key}/blobs:begin`：声明用途、大小与整体 SHA-256。Hub 用设备凭据确认该会话授权。
2. `PUT /api/blobs/{upload_id}/chunks/{index}`：上传一块，附带该块 SHA-256。块大小 4 MiB。已确认的块可以跳过，便于续传。
3. `POST /api/blobs/{upload_id}:complete`：提交块列表。Hub 复核整体哈希后，把文件放入内容寻址目录。
4. 下载支持按范围读取，同样校验哈希。

控制消息里的 `session_key`、`run_id`、`owner_version` 和 `checkpoint_id` 用来拒绝过期执行权的发布。鉴权失败或哈希不一致时检查点停留在 `FAILED`，不进入 READY。

## 恢复

目标设备从 Hub 列出 READY 检查点，默认使用最近一次，用户也可以指定更早的一次。恢复不追随分支头，只使用清单里的 SHA。

源设备仍在线并持有执行权时，先请求它停止并确认进程树已退出，Hub 再递增 `owner_version`。源设备失联时不能走这条确认路径，只能 Force Takeover。

```mermaid
sequenceDiagram
    autonumber
    actor U as 用户
    participant H as Hub
    participant B as 目标设备 Runner
    participant G as Git 远程

    U->>H: 从选定检查点恢复
    H->>H: 源执行已停止，或本次为 Force Takeover
    H->>H: owner_version 加一，绑定 B 的 run_id
    B->>G: fetch refs/agentrepo/checkpoints/...
    B->>B: 新建 worktree，停在 head_sha
    B->>B: git stash apply --index
    B->>H: 下载原生包，核对偏移与哈希
    alt 同 Agent 且 resume 成功
        B->>B: 导入原生会话并 resume
    else resume 失败且交接包已可用
        B->>B: 用交接包新开原生会话，记下 break_reason
    end
    B->>H: 恢复记录变为 RUNNING
    B-->>U: 同一 PTY 可从原生窗口和网页进入
```

`git stash apply --index` 在新的 worktree 里进行。目标设备上用户原有的目录不被覆盖。apply 产生冲突时，恢复记录为 `FAILED`，临时 worktree 留下来供查看，Agent 不启动。

M1.5 验收同 Agent 的 resume。交接包退路在 M2 交付；M2 之前若 resume 失败，恢复停在失败并说明原因，不创建空会话。

CLI 小版本不同仍尝试 resume，检查点里的 `cli_version` 用于提示。大版本不兼容或 CLI 明确拒绝该会话时，按 resume 失败处理。

## 源设备失联与 Force Takeover

心跳超时把源设备标为不可达，执行状态记为未知。`owner_version` 保持不变，其他设备不能自动开始新的 Run。

用户在目标设备确认 Force Takeover 后：

1. Hub 在一个 SQLite 事务里把 `owner_version` 加一，将会话执行权交给目标设备的新 `run_id`，原因记为 `force_takeover`，原执行标为被取代。
2. 若不存在 READY 检查点，拒绝接管并说明只能等待源设备回来，或在源设备上先保存。
3. 目标设备按上一节从最近的 READY 检查点恢复。未进入该检查点的修改不在目标设备上。

源设备之后重连，发现 Hub 上的 `owner_version` 高于本地：

1. 用进程组或 Windows Job Object 终止该会话残留的 Agent 进程树。
2. 比较工作区与最后一次 READY 检查点。有未上传的改动时，用同样的 stash 方式生成对象，推到 `refs/agentrepo/orphans/<session_key>/<device_id>/<timestamp>`。这个引用不进入 `refs/heads`。
3. 界面说明执行权已经在另一台设备，并提供导出补丁或丢弃孤立引用。
4. 该设备拒绝旧 `owner_version` 的检查点发布、执行状态更新和 PTY 输入。

孤立引用只用于抢救未上传的工作。它不是新的 READY 检查点，目标设备不会自动把它合并进当前会话。

## 交接包与补齐说明

M2 的交接包和“回到原 Agent 时的补齐说明”使用同一套持久化：保存实际发送的字节与内容哈希，并关联来源 `checkpoint_id`。

交接包字段：

| 字段 | 含义 |
| --- | --- |
| `format_version` | 包格式 |
| `source_checkpoint_id` | 代码与历史边界 |
| `task_description` | 会话或任务上的目标 |
| `recent_turns` | 最近 N 轮纯文本，默认 30 轮 |
| `git_status` / `diff_stat` | 检查点现场的状态与统计，不含整份补丁 |
| `history_blob_id` | 完整原生包指针 |
| `agent_summary` | 可选。源 Agent 在线且用户要求自总结时才有 |
| `content_sha256` | 实际发送字节的哈希 |

生成在持有材料的 Runner 上完成。Hub 负责保存，不调用模型。源 Agent 自总结也是用户发起的一轮对话，其输出写入 `agent_summary` 后随包冻结。

回到原 Agent 时，补齐说明列出：该原生链节点之后的检查点、期间其他 Agent 的交接包哈希，以及当前相对链节点的 diff 统计。先 resume，再把这份说明交给恢复后的会话。resume 失败则整包改为新会话的起始输入，`mode` 记为 `handoff_package`。

## 敏感信息

脱敏发生在上传副本上，步骤位于分片之前：

- 私钥块替换为占位符。
- 常见令牌前缀、Authorization 头、以及形如密钥赋值的行替换为占位符。
- 替换次数写入 `redaction_count`。

本机 JSONL 保持 Agent 写下的内容，避免破坏正在运行的会话。因此另一台设备 resume 到的是脱敏副本，已识别的秘密不会随着原生包到新设备。可选的端到端加密在脱敏之后进行，Hub 保存密文；密钥留在配对设备上。

Git 快照的排除清单见 [工作区一致性方案](workspace-consistency.md#文件与环境边界)。对话脱敏不代替快照排除：`.env` 文件本身不应进入 `refs/agentrepo/`。
