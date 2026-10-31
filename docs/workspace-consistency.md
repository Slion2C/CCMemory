# 工作区一致性方案

状态：v2 已确认。整理日期：2026-10-31。

已同步的代码快照以 Git 远程上的隐藏引用为准，平台清单记录 SHA 与会话的对应关系。设备上的目录是这份快照的工作副本。检查点的上传、READY 判定和 Force Takeover 见 [检查点](checkpoint.md)。

“同一工作区”指同一会话的代码现场可以在另一台设备按同一次检查点重建，不是两台机器共享一个磁盘目录。非执行设备可以落后。接手时恢复选定检查点，不自动合并默认分支。

## 仓库身份

聚合不再使用 cwd。

1. 在目录中执行 `git rev-parse --git-common-dir`。相同公共目录的 worktree 属于同一次本地克隆。
2. 读取该克隆的 `origin`。将 `git@host:path`、`ssh://git@host/path` 和 `https://host/path` 规范成 `host/path`：主机小写，去掉末尾 `.git` 和斜杠。
3. `repository_key` 就是这个规范化 URL。
4. 没有 `origin` 时，身份是 `local:` 加上 common dir 的稳定哈希，界面标明仅本机。之后补上 `origin`，再归并到 URL 身份。
5. 工作区在设备上的身份是 `device_id` 加上 worktree 相对 common dir 的路径。同一仓库下的两个 worktree 是两个工作区、可以对应两个会话。

不同盘符或不同本机路径，只要 `origin` 与 common dir 关系一致，就进入同一仓库。只是 cwd 文本相同的两个无关目录，不会并到一起。

## 快照

代码快照是一个 stash 提交，推到隐藏引用。它同时留下采集时的 HEAD、index 和工作区，并且不修改这三者。

生成方式：

- 优先 `git stash create`。该命令打印新建对象的 SHA，不写入 `refs/stash`，不改 HEAD、真实 index 和工作区。
- 需要把纳入清单中的未跟踪文件放进快照时，在临时 `GIT_INDEX_FILE` 上构造等价对象，或使用不触及用户 index 的 `--include-untracked` 等价步骤。仍然不执行 `git stash push` 或 `git stash save`。
- stash 的第一父提交是采集时的 HEAD（`head_sha`），第二父提交记录 index（`index_sha`），提交自身的树是工作区（`worktree_sha`）。

推送：

```text
git push <remote> <worktree_sha>:refs/agentrepo/checkpoints/<session_key>/<checkpoint_id>
```

不更新 `refs/heads`，不做 force push，不把检查点提交到用户的功能分支。GitHub Actions 一类只监听分支的流水线不会因这次推送运行。若托管平台被配成任意引用都触发流水线，仓库把 `refs/agentrepo/**` 排除在触发范围之外。

恢复在目标设备的新 worktree 中进行：

1. `git fetch` 该隐藏引用。
2. `git worktree add --detach <path> <head_sha>`。
3. 在该目录执行 `git stash apply --index <worktree_sha>`。

完成后 HEAD 仍是采集时的提交，暂存区与未暂存修改保持原样，`git diff` 和 `git status` 能看到未完成的工作。用户原来的目录不被覆盖。apply 冲突则恢复失败，目录保留供查看，不启动 Agent。

引用在保留期内必须能从远程读取。只在数据库里存一个 SHA、远程却没有引用时，检查点不能保持 READY。保留期见 [待决 Q1](decisions.md)，使用哪个远程见 [待决 Q2](decisions.md)。

## 不采用的做法

| 做法 | 原因 |
| --- | --- |
| 会话分支上的 WIP 提交（原方案 A） | HEAD 被快照提交替换后，恢复现场的 `git diff` 为空，Agent 看不到改到一半的内容。推到 `refs/heads` 还会触发 CI |
| 把“完整 Git 状态”继续列为实施前再选择的待定项（原方案 B） | 已由 stash 对象具体实现：原 HEAD、index 和工作区都在，且采集过程不改用户仓库 |
| 用另一套对象存储保存代码补丁（原方案 C） | 代码对象已在 Git。Hub 的 blob 只放原生会话包和附件，避免两套代码副本 |
| 为每个检查点创建 `agentrepo/session/<id>` 分支 | 检查点引用已经能按 SHA 取回。并行开发用用户自己的分支和 PR，任务看板只做关联 |

直接 `git stash push` 会改动工作区，不能用于后台采集。`git stash create` 与“把 stash 对象当作快照格式”在本方案里是同一件事：创建对象、自己保存引用、恢复时 apply。

## worktree 生命周期

| 时机 | 行为 |
| --- | --- |
| 问答、只读会话 | 不创建 worktree，不登记为可写入工作区 |
| 会话第一次需要改文件 | 从当时 HEAD 创建隔离 worktree，绑定 `session_key` 和 `device_id` |
| 问答改为改代码 | 此时创建，不事先为所有会话建空目录 |
| 会话仍持有执行权，或有未进入 READY 的修改 | 保留 worktree |
| 用户归档会话，且修改都已在 READY 检查点中，或用户确认丢弃 | `git worktree remove` |
| 归档时仍有未检查点的修改 | 拒绝自动删除，让用户先保存、导出或丢弃 |
| 设备离线 | 目录留在该设备。Hub 只记录期望状态，不远程删除磁盘 |

目标设备恢复时总是新建 worktree，不把快照 apply 进一个已有修改的目录。源设备上的旧 worktree 在执行权移交后变为只读残留，直到用户归档或它被识别为孤立备份的来源。

## 保存与执行权的关系

采集步骤：

1. 暂停该 PTY 的新输入，等待受控工具写完。外部写入若在采集期间改变工作区，本次作废并重试或失败。
2. 生成 stash 对象并推送隐藏引用。
3. 按偏移截取 JSONL，脱敏后经 Hub API 上传。
4. Hub 在引用可读、哈希相符后标记 READY。

这些步骤不要求目标设备在线，也不修改 `owner_version`。用户可以保存后继续在本机工作。换设备时的停止确认、Force Takeover 和恢复见 [检查点](checkpoint.md)。

远程引用的存在不能代替执行权。旧设备即使推送被拒绝，仍可能改本地文件，所以重连后还要终止进程树。

## 文件与环境边界

- 纳入 Git 已跟踪的修改，以及纳入清单里点名的未跟踪文件。
- 默认排除凭据、`.env`、`.agentrepo/`、依赖目录、构建缓存和运行中的数据库文件。排除项写入检查点清单。
- 未跟踪文件没有出现在清单中时，不进入快照。
- 检测到 Git LFS 或子模块依赖而本阶段尚未支持时，检查点失败并写明原因，见 [待决 Q5](decisions.md)。
- 换行、符号链接、可执行位和路径大小写按目标系统检查。同一提交在不同系统上的工作区不一定逐字节相同。统一的 `.gitattributes` 由仓库自己维护。
- 依赖按锁文件在目标设备重建。Git 与 Agent 的登录使用目标设备已有的凭据，不包含在快照里。代码恢复完成和环境就绪分开展示。

`.agentrepo/memory.md` 通过 `.git/info/exclude` 排除，避免把注入的记忆写进检查点或用户的提交。

## 孤立备份

Force Takeover 之后，源设备上相对最后 READY 检查点的未上传修改，用同一套 stash 对象写入：

```text
refs/agentrepo/orphans/<session_key>/<device_id>/<timestamp>
```

该引用不是 READY 检查点，不会被其他设备自动恢复，也不进入 `refs/heads`。界面提供导出补丁和丢弃。丢弃是删除这个引用以及本机残留 worktree 的用户动作。

## 后台保存

自动保存只发生在可观察到的空闲边界：Agent 回合结束且受控写入停止。频繁变更可以合并为一次检查点，未 READY 的中间对象不展示为可恢复。

本方案不做两台设备之间的实时目录镜像。源设备在推送完成前离线时，其他设备只能使用上一个 READY 检查点。

## 验证

- 覆盖未推送提交、已暂存修改、未暂存修改、删除、重命名、清单内的新文件和二进制文件。
- 采集前后，源目录的 HEAD、`git status` 与 index 不变。
- 恢复后的 HEAD、index 和工作区与采集时一致，目标设备上无关目录不变。
- 推送中断和登记中断可以按同一 `checkpoint_id` 继续，未完成时不是 READY。
- 采集期间的外部写入不会产生 READY 检查点。
- `refs/heads` 在保存前后不变，隐藏引用可以被 fetch。
- 原执行者处于 `UNKNOWN` 时，不出现第二个运行中的 Run。
