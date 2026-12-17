# 代码检查点（internal/codecheckpoint）

本包负责代码内容检查点的采集、校验、隔离恢复和显式推送。它只依赖标准库与系统 `git`，不依赖 app、transport、storage 或 agents。现由 `checkpointengine` 接入原生检查点的代码证据采集；本机回归测试不等于真实双机验收。

## 产品保存入口与代码快照复用

原生检查点记录会话历史切点；代码快照记录工作文件。只增加聊天记录时，可以新增原生检查点，但不应因此生成新的代码提交。

| 保存入口 | 代码采集路径 |
| --- | --- |
| 受管运行的手动保存、后台空闲保存 | `runner.ProtocolRunner` → `runnerengine` → `checkpointengine.Capture`；满足工作区采集条件时调用 `gitcheckpoint.Capture` |
| 停止后的保存、停止后再次手动保存 | 同一 `checkpointengine.Capture`，使用 `quiesced` 模式 |
| 分歧副本的检查点分支 | 复用同一采集回调，仅改变所属 lineage；不另建代码提交逻辑 |
| 用户自启会话的观察者手动保存、本地无远程仓库、旧迁移兼容路径、原生实时基线 | 无 Workspace 绑定时，通过 `CaptureEvidence` → `codecheckpoint.Capture` 附加代码包；不满足采集条件时保留原有失败/部分证据语义 |
| 跨 Agent 交接摘要切点 | `handoffSnapshotter` 只导出原生文件，不创建 Git 代码提交 |
| 上传重试、检查点分支提升、灾备校验 | 复用已冻结材料/引用，不重新生成代码提交 |

两种代码格式分别保持以下规则：

- **Git 工作区快照**：临时 index 按 Git 规则纳入文件后，比较文件树与采集开始时 HEAD 的文件树。相同则直接返回该 HEAD；有实际差异才创建以该 HEAD 为父节点的确定性快照提交。恢复到快照后再保存、仅更改忽略文件、仅改变未生效于工作文件的暂存内容，都不会生成空提交。真实源 HEAD、index、工作文件和合并状态不变。
- **独立代码包**：仍使用无父提交格式；提交身份只取决于纳入的文件树及固定元数据，不包含检查点 ID、时间或来源 HEAD。相同文件树生成同一 SnapshotSHA，包括恢复后再次采集；manifest/ref 可因新的原生检查点而变化。

工作区快照保留 Git 合并历史，独立代码包不带源历史，所以两种格式不要求 commit SHA 相同；判断代码内容是否相同应比较 tree SHA。已有检查点和历史空提交不被改写或删除。

启动时，如果工作区 HEAD 与来源提交的文件树相同，代码集成直接返回 `unchanged`，不执行无意义的合并；即使来源于无共同祖先的代码包也适用。本地暂存、未暂存修改保持原样。已有未完成的合并仍保留原来的提示，文件树不同且历史不相关时仍由 Git 拒绝，不自动强行合并。

## API

- `Capture(ctx, CaptureRequest) (Package, error)`：从源 worktree 采集到 `OutputDir`，写出 `<id>.bundle` 与 `<id>.manifest.json`。
- `Restore(ctx, RestoreRequest) (RestoreResult, error)`：校验 manifest 与 bundle 后，把快照导入目标仓库的隐藏 ref，在全新隔离目录中建立 detached worktree，并确认其状态干净。
- `Verify(ctx, Package) error`：检查 manifest 文件与内存副本一致、bundle SHA-256、bundle 的 ref，以及 git 对象与 manifest 的逐文件一致性。
- `Push(ctx, PushRequest) error`：把一个检查点 ref 推送到显式 `Remote`。
- `LoadManifest(path) (Manifest, error)`：有界读取并校验 manifest。

字段变化（相对上一版，均为新增可选字段）：

- `RestoreRequest.Limits`：本地恢复策略。零值取 `DefaultLimits`。manifest 声明的限制不得超过它。
- `Manifest.GlobalExcludesSHA256`：采集时读取的用户全局 excludes 文件内容哈希。路径本身不记录。
- 常量 `MaxAllowedFileBytes`（1 GiB）、`MaxAllowedTotalBytes`（4 GiB）、`MaxAllowedFiles`（200000）：所有 manifest 的绝对上限。

`Package`、`CaptureRequest`、`PushRequest` 的字段与上一版一致。

## 内容模式语义（code-content）

- 快照是一个无父提交（orphan）的 commit，树由私有 index 从空树构建。它不包含源 HEAD 的历史。
- manifest 的 `source_head` 只记录来源 HEAD 的 SHA，用于溯源，不作为恢复依据。
- 恢复得到的是确定的快照提交和干净工作区。它不保留原 HEAD、分支、暂存与未暂存划分，也不保留历史。
- 不支持完整 Git 状态或历史模式。

## 纳入范围

- tracked 文件的当前工作区内容（包括已修改、已暂存但工作区又改过的内容）。
- tracked 且工作区已删除的文件只出现在 `deleted` 清单中，不在快照中。
- 未忽略的未跟踪文件。忽略规则包括仓库的 `.gitignore`、`.git/info/exclude` 和用户全局 excludes 文件。

重命名在 index 中表现为旧路径消失、新路径出现。旧路径不进入 `deleted`，新路径作为文件纳入快照。

## 排除规则

内置规则始终生效，用户只能通过 `ExcludePolicy.Extra` 追加规则：

| 原因 | 规则 |
| --- | --- |
| `sensitive-env` | 文件名以 `.env` 开头（包括 `.env.local`、`.env.example`） |
| `sensitive-credential` | 私钥与凭据文件名，以及 `.pem .key .p8 .p12 .pfx .jks .keystore .kdbx .ppk` 扩展名 |
| `agentrepo-state` | 任一路径段为 `.agentrepo` |
| `cache` | `node_modules`、`__pycache__`、`.pytest_cache`、`.mypy_cache`、`.ruff_cache`、`.venv`、`.cache`、`.next`、`.turbo`、`.gradle`、`.tox`、`.DS_Store`、`Thumbs.db` |
| `vcs-metadata` | 任一路径段为 `.git`（任意大小写） |
| `gitignored` | 被忽略规则命中的路径，按顶层目录折叠记录 |
| `user-pattern` | `ExcludePolicy.Extra` 中的 glob；以 `/` 结尾表示目录前缀 |

每个被排除的路径和原因都写入 manifest 的 `excluded`。`exclude_rules` 记录所用的内置规则集名称。已跟踪的敏感文件被排除时，快照不会带入它在 HEAD 历史中的旧内容，因为快照由空 index 构建，不读取 HEAD 树。

### 全局 excludes

采集读取用户的 `core.excludesFile`（未设置时读 git 的默认位置 `$XDG_CONFIG_HOME/git/ignore` 或 `~/.config/git/ignore`，文件存在才读取）。读取方式是只读的 `git config` 查询，之后列举命令显式使用同一个文件。文件内容哈希写入 manifest。

用户配置只对列举命令和属性查询生效。全局 hooks、fsmonitor、filter 驱动和系统配置不会被执行或读取，见下文"执行边界"。

## 路径与名称规则

所有平台都检查，因为检查点可能在 Linux 采集、在 Windows 恢复。拒绝以下路径（`ErrUnsafePath`）：

- 绝对路径、盘符、`..`、`.`、空段、反斜杠、NUL。
- 任一段是 `.git`（任意大小写）或 8.3 短名 `GIT~N`。
- 含 `<>:"|?*` 或控制字符（包括 NTFS 备用数据流的冒号）。
- 段以空格或点结尾。
- 段为保留设备名 `CON PRN AUX NUL COM0-9 LPT0-9`（有无扩展名均拒绝）。

同一集合中，只有大小写不同的两个路径，或一个文件路径同时是另一个路径的目录前缀（大小写不敏感），返回 `ErrUnsupported`。这种集合在 Windows 上无法同时恢复。

## 文件模式

- **Unix**：快照模式取工作区文件当前的执行位（`100755` 或 `100644`），不取 index。未暂存的 chmod 会被采集。采集前后都会核对执行位，变化则 `ErrSourceChanged`。
- **Windows**：没有执行位。tracked 文件的模式取 index 中的执行语义，untracked 文件为 `100644`。

## 失败与阻断

以下情况都在写入发布文件之前失败：

| 情况 | 错误 |
| --- | --- |
| LFS pointer 内容，或 `filter=lfs` 属性 | `ErrUnsupported` |
| 任何自定义 filter 属性（clean/smudge/process），不执行该 filter | `ErrUnsupported` |
| `working-tree-encoding` 属性 | `ErrUnsupported` |
| submodule（gitlink）、未合并 index、嵌套仓库 | `ErrUnsupported` |
| 超过限制的单文件、总大小、文件数，或 manifest 超过 16 MiB | `ErrTooLarge` |
| 符号链接、junction 或 reparse point，包括 OutputDir 的任一段 | `ErrUnsafePath` |
| 路径或名称不安全 | `ErrUnsafePath` |
| 采集期间 HEAD、index、文件列表、文件内容、执行位或 excludes 文件变化 | `ErrSourceChanged` |
| guard 回调返回错误 | `ErrSourceChanged` |

### 属性与行尾（为什么不能只存原始字节）

快照保存经过 Git clean 规则处理后的代码对象，与工作区检查点保持一致。采集在临时索引中执行 `git add`，继承源仓库的 Git 配置及属性，真实 HEAD、暂存区和工作文件不变。

- `core.autocrlf`、`text`、`eol`、`crlf`、`ident` 由 Git 处理，不自行替换换行符。二进制、`-text` 以及索引里已有的 CRLF 内容同样遵循 Git 规则。
- 自定义 filter（包括 LFS）和 `working-tree-encoding` 仍拒绝采集。
- 原始文件 SHA-256 用于检测采集期间的修改；manifest 的文件大小和 SHA-256 对应规范化后的 Git blob。二者分开，避免规范化掩盖源文件变化。
- 快照提交使用固定说明和身份时间，检查点 ID 只保存在 manifest 和隐藏 ref 中；相同代码树的重复保存复用同一个快照提交。
- 快照仍是无父提交，不等同于源 HEAD。比较代码内容使用 `TreeSHA`，不能用快照提交 ID 是否等于源 HEAD 判断用户是否改过代码。

旧包仍按原 manifest 校验和恢复，不重写已有检查点。新采集采用上述规则。

## 采集流程与变化检测

1. 检查 OutputDir（见下）、读取源状态（HEAD、index 文件哈希、tracked、deleted、untracked、ignored 清单及其指纹）、读取全局 excludes，并调用 guard（第 1 次）。
2. 构建计划：路径、排除、大小、属性判断。
3. 第一遍：读取每个文件并记录原始摘要；在临时索引中按 Git 规则采集，再把选中的规范化 blob 写入私有对象库。
4. 第二遍：重新核对每个文件的哈希与执行位，再读取源状态并比较指纹，然后调用 guard（第 2 次）。
5. 构建快照、bundle，并自检 bundle 与 manifest。
6. 发布前最终检查：再次比较源状态、excludes 文件哈希，并重新核对每个文件的哈希与执行位，然后调用 guard（第 3 次）。
7. 先发布 bundle，最后发布 manifest。manifest 是提交点。

任何差异都返回 `ErrSourceChanged`，且不发布 bundle 或 manifest。mtime 不作为证据，内容哈希与执行位才是依据。

### OutputDir 检查

创建目录前，逐层 `Lstat` 已存在的组件，任一是 symlink、junction 或 reparse point 即拒绝。创建后再次检查，并解析真实路径。若真实路径位于源 worktree、`git-dir` 或 `git-common-dir` 之内，返回 `ErrUnsafePath`。Windows 用 `mklink /J` 创建的 junction 同样被拒绝。

## 执行边界

所有 git 调用都：

- 使用 `CommandContext`、有界 stdout（512 MiB）和有界 stderr（4 KiB）。错误信息中的远程 URL 替换为 `<remote>`。
- 设置 `core.hooksPath` 为空目录，因此不运行任何 hook。
- 设置 `core.fsmonitor=false`，并使用 `GIT_OPTIONAL_LOCKS=0`，因此只读命令不刷新 index。
- 设置 `gc.auto=0` 与 `maintenance.auto=false`，因此不启动后台进程。
- 丢弃所有 `GIT_*` 环境变量，并禁止系统级配置（`GIT_CONFIG_NOSYSTEM=1`）。

用户全局配置只在两处读取：excludes 文件的解析，以及 `check-attr` 查询。全局 filter 驱动不会执行（`check-attr` 只读属性）。私有仓库的写操作与恢复时的 `worktree`、`read-tree`、`status` 都使用隔离的全局配置。

## 恢复

`Restore` 的顺序：

1. 校验 manifest，包括限制、路径和文件集合。
2. 检查 manifest 声明的限制未超过 `RestoreRequest.Limits`（零值取默认值）。
3. 校验目标仓库、目标路径，并检查 bundle SHA-256。
4. 在临时仓库中导入并验证 bundle，然后导入目标的隐藏 ref。已存在且指向不同快照时返回 `ErrRefConflict`。
5. 创建调用方给定的全新目录（必须不存在，且位于目标工作树与 git 目录之外），然后 `git worktree add --no-checkout --detach`。
6. 用 `read-tree` 设置 worktree 的 index，并把已验证 blob 的字节写入文件（不额外经过 filter 或换行转换），再核对文件集合与哈希。
7. 检查属性：任何 filter 或会改写内容的 text/eol 规则返回 `ErrUnsupported`。
8. 用隔离配置之外的目标仓库配置，执行 `git status`。输出非空则返回 `ErrVerify`。

步骤 7 和 8 失败时，隔离目录保留，用于检查。目标仓库的 HEAD、真实 index、工作文件和 mtime 都不会被修改。目标仓库只增加一个隐藏 ref，以及一个 `.git/worktrees` 条目。

`Restore` 不覆盖已有文件：目录用 `os.Mkdir` 创建，文件用 `O_EXCL` 打开。在 worktree 建立之前失败时，只删除本次创建的 ref 与空目录。

注意：目标仓库的 `core.autocrlf=true` 不会让原样写入的 CRLF 文件变为未干净状态，因为 git 对该文件报告干净。状态检查依然执行，若 git 报告未干净，恢复失败。

## 推送

`Push` 只推送显式的 ref，不会推送到默认远程：

- `Remote` 必须是显式的本地路径或 URL。命名远程不会被解析，也不会回退到 `origin`。
- 拒绝空值、以 `-` 开头、含空白或控制字符的值，拒绝 `ext::` 远程 helper，拒绝 URL 中含有凭据的值。
- `RemoteRef` 必须等于 manifest 中的 ref，并以 `refs/agentrepo/checkpoints/` 开头。
- 推送前后分别记录远程的 `refs/heads` 与 `refs/tags`。二者不同则返回 `ErrRemoteMutated`。
- 推送不带 `+`，不会强制覆盖远程已有的不同快照。

## 外部写入协调

本包只能检测边界上的变化。采集窗口内若有写入者修改文件后又改回原样（内容、大小、mtime 与执行位都相同），并且没有 guard 协调，本地检测不到。完整原子性仍需要外部协调：调用方应通过 `Guard` 在三个检查点之前与受管写入者协调（暂停写入或确认没有写入者）。

## 未来接入原生检查点的接口说明

后续 app 绑定原生检查点时：

- 把 `Manifest.CheckpointID`、`SnapshotSHA`、`BundleSHA256` 写入检查点清单，作为恢复依据。
- 在采集前后用 `Guard` 与受管 PTY 写入协调，并把 `ErrSourceChanged` 视为本次结果作废。
- 原生会话状态的字节偏移与 `Manifest` 绑定，由 app 层负责，不放入本包。
- 只有 `Restore` 成功返回后，才能启动 Agent。

本包不知道会话、Hub、owner_version 或 CAS，这些都属于上层职责。

## 剩余限制

- 测试仅在本机 Windows 与 git 2.55 上运行。Unix 的执行位与 symlink 测试只在 Unix 上运行，在 Windows 上标注跳过。
- 采集窗口内的"改回原样"竞态无法被本地检测（见"外部写入协调"）。
- `core.autocrlf` 等用户配置在用户自己的 `git status` 中仍会生效。本包只保证隔离环境中的恢复状态干净。
- 不支持 SHA-256 对象格式的仓库。
- 大量文件时清单与内存占用随文件数线性增长。manifest 上限 16 MiB，约 6 万条文件记录。
- 文件内容较大时，属性相关的文件会整体读入内存（上限为单文件限制，默认 32 MiB）。

## 目录快照（非 Git 工作区）

`Capture` 发现 `SourceRoot` 不是 Git worktree 时走目录快照路径，但产物保持同一套 manifest + bundle 语义：

- **采集**：在临时私有仓库中按内置排除规则（`.env*`、凭据扩展名、缓存目录、`.git`）与 Agent 运行时目录（`.agentrepo`、`.claude`、`.codex`、`.gemini`、`.grok`）遍历目录。每份文件按原始字节写入 blob，不运行 Git clean/smudge 或用户属性。符号链接、特殊文件、越界路径、超限（默认单文件 32 MiB / 总计 256 MiB / 20,000 文件）直接失败。源目录不会被写入，也不会创建 `.git`。
- **清单**：`kind: "directory"`，`source_head`、`deleted` 与全局 excludes 哈希为空。文件记录、树哈希、bundle 摘要和校验方式与 Git 快照相同。
- **恢复**：`RestoreDirectory` 只接受新建或空目录，拒绝覆盖已有文件；从校验过的 bundle 解包树，保持可执行位，逐文件复核 SHA-256，不创建 `.git`。
- **Git 快照回退**：目标不是 Git 仓库时，`RestoreBound` 对 `kind: git` 的独立代码包也走目录解包，避免跨 Runner 恢复时要求目标先初始化 Git。
- **初始化 Git**：向导在 Runner 上执行 `git init` + 初始提交，`.git/info/exclude` 写入与目录快照相同的排除规则；`.gitignore` 仅在用户勾选且文件不存在时创建。初始化成功后立即在初始化那台 Runner 上保存检查点。
