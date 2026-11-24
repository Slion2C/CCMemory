# 代码环境与会话内容分离：Git LFS 与工作区补充包

一次检查点跨两个数据面保存，二者互不替代：

| 数据面 | 内容 | 存储 | 传输 |
| --- | --- | --- | --- |
| 代码环境 | 工作区文件树、提交、**显式声明的** LFS 对象 | 用户自己的 Git 远端（GitHub 等） | 系统 `git` / `git-lfs`，沿用本机已有凭据 |
| 会话内容 | 原生记录、原生清单、附件闭包、工作区补充包 | Hub 内容寻址存储（CAS） | Hub 分片上传（8 MiB 分片、SHA-256 去重、断点续传） |

因此本仓库**不接入 GitHub MCP，也不内置 `gh` CLI**：代码方向只需要一个已配置好凭据的 `git`，而会话方向只有 Hub 能保存。GitHub 的 API 权限、Issues 与 PR 工作流都不属于检查点链路。

## 大文件四类处置

| 类别 | 例子 | 处置 |
| --- | --- | --- |
| A 已追踪、应由 LFS 管理 | 权重文件、媒体素材（已在 `.gitattributes` 命中 `filter=lfs`） | 开启 `--git-lfs-enabled`：先推送 LFS 对象，再推送检查点引用 |
| B 未追踪/被忽略、无法进 GitHub | 数据集、样本、本机构建产物 | 在 `.agentrepo/supplements.json` 显式声明：**不进 Git 提交**，经 Hub CAS 保存，恢复时回填工作区 |
| C 构建缓存与依赖 | `node_modules`、`.venv`、`dist` | 由 `.gitignore` 与内置规则排除；出现在 `workspace.excluded` 供用户确认，两端都不上传 |
| D 永久拒绝 | 凭据、私钥、符号链接、越界路径、超配额文件、未声明且超过 Git 单文件上限的普通文件 | 采集预检直接失败并给出可操作的分类原因，绝不进入任一数据面 |

D 类的存在是刻意的：静默丢弃一个 2 GiB 未声明文件，比明确拒绝更糟。

## `.agentrepo/supplements.json`

```json
{
  "version": 1,
  "include": ["data/train.parquet", "models/base.bin"]
}
```

规则（缺一即拒绝，且在读取任何字节之前判定）：

- 路径必须是工作区内的相对路径，斜杠分隔，无 `..`、无盘符、无反斜杠、无 NUL；
- 判定时应用与 Git 侧相同的内置规则（`codecheckpoint.ExcludedReason`）：`.env*`、私钥/凭据、`node_modules` 等缓存目录、`.git`、`.agentrepo` 一律不可声明；
- 必须是普通文件，路径上不得出现符号链接或重解析点；
- **不得是 Git 已跟踪的文件**：已跟踪文件属于代码环境，应走 Git LFS，而不是复制两份；
- 条目去重，声明文件本身上限 64 KiB，未知字段与不支持的 `version` 一律拒绝。

上限由 Runner 参数设定，并在引擎内再次夹紧到硬上限：

| 参数 | 默认 | 硬上限 |
| --- | --- | --- |
| `--supplement-max-file-bytes` | 512 MiB | 4 GiB |
| `--supplement-max-total-bytes` | 2 GiB | 8 GiB |
| `--supplement-max-files` | 64 | 512 |

## 采集、上传与恢复

1. **计划**：`checkpointengine.planSupplements` 读取并校验声明，返回待排除的相对路径。
2. **采集**：`gitcheckpoint.CaptureWithOptions` 在一次性索引上 `git rm --cached` 这些路径，因此它们不会进入快照提交；同时检查最大 blob 是否超过 `--git-max-blob-bytes`（默认 95 MiB）。
3. **冻结**：`freezeSupplements` 在同一个空闲窗口内把每个文件复制到 `runner/checkpoint-objects/<sha256>`，随后 `recheckSupplements` 用大小 + mtime 证明源在同一窗口内没有变化。
4. **发布**：`Engine.Publish` 先校验 Hub 快照声明了 `workspace-supplements/v1`，再上传补充包对象；失败会降级为部分证据，而不是丢掉原生包。
5. **校验**：Hub 的 `verifyWorkspaceSupplements` 重新流式哈希每个对象，拒绝大小不符、重复路径、越界路径与受保护路径，然后由 `Pin` 与其它闭包对象一起钉住。
6. **恢复**：Runner 在代码合并之后、上报 `worktree.report` 之前调用 `materializeSupplements`：校验摘要与大小、拒绝覆盖已跟踪文件、保持可执行位，最后原子改名写入。

## Git LFS

`--git-lfs-enabled` 关闭时（默认），含 LFS 指针的工作区仍然被拒绝，行为与历史一致。

开启后：

- 采集阶段检测 `filter=lfs` 属性与已提交的指针文本，记录 `workspace.lfsUsed`，并预检 `git lfs version`；
- 发布阶段由 `gitcheckpoint.PushLFS` 在推送检查点引用之前，用 `git lfs push --object-id` 推送快照指针点名的对象（检查点提交不是引用，不能用分支名推送）；
- 恢复阶段由 `gitcheckpoint.FetchLFS` 在私有 scratch 仓库里 `git lfs install --local` 并按提交拉取对象，随后 checkout 才能得到真实字节。

## 诊断

`internal/runner` 通过 `checkpointFailureDetail` 把检查点失败映射成有界、去路径化的中文原因。它按类型哨兵优先（`errors.Is`）、本地预检文本其次（遍历 `errors.Unwrap` 链）的顺序判定，因此 `采集阶段：` / `上传历史阶段：` 的包装不再把具体原因吞成通用文案。Git 的 stderr、本机绝对路径与凭据 URL 永远不会进入浏览器。
