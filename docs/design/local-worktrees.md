# 本机 Git 工作树（Local 模式）

Local 模式在左侧「工作树」视图中管理本机普通 Git worktree，并展示只读提交图。它替代了早期仅用于布局演示的「示例拓扑」，所有数据来自本机 `git` CLI 与真实目录。

## 范围

- 列出：某一仓库当前登记的 worktree、本地分支与最近提交。
- 创建：从任意提交或当前 `HEAD` 新建 linked worktree，可新建分支或检出已有分支。
- 删除：删除非主 worktree；不删除分支、不删除主工作树。
- 启动：在任一新 worktree 中打开「新建会话」，走既有 `/api/new` 与 worker/PTY 路径。

非目标：不合并、不 rebase、不 `reset`/`clean`、不 stash、不 push、不 fetch、不删除分支，不在 Hub 暴露本机目录。仓库代码的自动准备仍由 [project-workspaces.md](project-workspaces.md) 的 Runner 路径负责；本功能只服务用户显式发起的本机操作。

## 位置与命名

- 默认父目录是仓库主工作树的同级目录：`<仓库父目录>/<仓库名>-worktrees`。
- 默认目录名由分支名或提交短 SHA 生成 slug：只保留字母、数字、`.`、`-`、`_`，其余字符合并为 `-`，去掉首尾的 `.` 与 `-`；Windows 保留名（`CON`、`PRN`、`AUX`、`NUL`、`COM1`…`LPT9`）前加 `wt-`。
- 目标目录可手动改写。表单在用户编辑前持续显示服务端将采用的路径；改写后以用户输入为准。

## 安全规则

创建前逐一检查，任一不满足即拒绝且不写磁盘：

1. 仓库路径必须是已存在的绝对路径，且位于 Git 工作树内（`rev-parse --show-toplevel` 可解析）。
2. 目标路径必须是绝对路径，且已存在的每个上级组件都不是符号链接、junction 或特殊文件。
3. 目标路径不得已存在，不得等于或位于任一已登记 worktree、`.git` 公共目录之内，也不得是它们的上级目录。
4. 分支名通过 `git check-ref-format --branch`；新建分支不得已存在，检出分支必须已存在；分支名与起始提交都不能以 `-` 开头。
5. 起始提交必须解析为真实提交；空仓库（无任何提交）拒绝创建。

删除前检查：

1. 目标必须是该仓库已登记的 worktree，否则拒绝（防止误删任意目录）。
2. 主工作树永不删除。
3. Git 已锁定登记时，需显式 `force`。
4. 目录已不存在但登记残留（prunable）时，执行 `git worktree prune --expire now` 清理登记。
5. 未 `force` 时先检查 `git status --porcelain`；有未提交内容则拒绝，由界面提供行内二次确认。
6. 该 worktree 内仍有受管终端处于 `opening`、`running` 或 `unknown` 时，即使 `force` 也拒绝；终端必须由用户先停止。该检查只覆盖本进程 `Terminal.States()` 报告的启动记录，不覆盖 Hub Runner 或其它 AgentRepo 实例启动的进程；因此删除前界面提示先停止相关会话，Runner 侧的运行由用户自行确认。

`git` 调用使用隔离环境：剥离 `GIT_DIR`、`GIT_WORK_TREE`、`GIT_INDEX_FILE`、`GIT_COMMON_DIR` 等覆盖变量，设置 `GIT_OPTIONAL_LOCKS=0`、`GIT_TERMINAL_PROMPT=0`、`GIT_NO_LAZY_FETCH=1`，Windows 下统一带 `-c core.longpaths=true`，读操作 15 秒、写操作 30 秒超时。

## 接口

仅 Local 模式注册；Hub 与 Runner 进程没有该能力，访问返回 `404`。

| 方法 | 路径 | 内容 |
| --- | --- | --- |
| `GET` | `/api/local/worktrees?repo=<path>&limit=<n>` | 返回 `repositoryRoot`、`mainRoot`、`repoName`、`defaultParent`、`currentBranch`、`worktrees`、`branches`、`commits` |
| `POST` | `/api/local/worktrees` | `{repository, path?, branch?, createBranch?, startPoint?}` → `{worktree}` |
| `POST` | `/api/local/worktrees/remove` | `{repository, path, force?}` → `{removed:true}` |

错误使用 `{"error","code"}`：`not_git_repo`、`invalid_worktree`、`worktree_conflict`、`worktree_dirty`、`worktree_locked`、`worktree_main`、`worktree_in_use`。`code` 是界面提供下一步操作的依据，界面不得解析中文消息。

`worktrees[].activeLaunchCount` 由 HTTP 层结合受管终端状态计算，不是 Git 数据。

## 界面

侧栏顶部在「工作树 / 会话列表」之间切换。工作树视图自上而下为：仓库选择（跟随当前项目与已打开会话，可另选目录）、工作树列表、行内新建表单、只读提交图。

- 工作树行显示目录名、分支或分离 HEAD、主工作树/运行中终端/登记失效徽标、路径与干净或改动状态，并提供「在此新建会话」与「删除」。
- 新建表单支持新建分支、检出已有分支、分离 HEAD，起点为当前 `HEAD` 或提交图中选中的提交；末项「创建后立即新建会话」默认勾选。
- 提交图自下而上绘制，展示 `HEAD`、本地分支与标签；远程跟踪引用不显示。选中节点显示摘要、时间、父提交数、关联工作树，并可从该提交创建工作树。
- 「新建会话」弹窗保留默认「已有目录」模式，另提供「新建工作树」模式：填写基线仓库后由服务端校验并给默认路径与分支列表，创建成功后直接启动终端；若终端启动失败，保留已创建的工作树并切回「已有目录」并填入该路径，避免重试时因目录已存在而失败。

## 实现位置

- `internal/storage/gitworktree`：Git 调用、解析、路径规则与生命周期操作。
- `internal/transport/httpapi/local_worktrees.go`：路由、错误映射与运行中终端拦截。
- `internal/app/local_worktrees.go`：把存储实现适配为传输层接口（仅 Local 模式装配）。
- `web/src/LocalWorktrees.tsx`、`web/src/localWorktreeApi.ts`、`web/src/scmGraph.ts`、`web/src/NewSessionDialog.tsx`。

## 回归入口

`go test ./internal/storage/gitworktree/ ./internal/transport/httpapi/ ./internal/app/ ./internal/architecture/`；前端 `cd web && npm test && npm run build`；真实 Git 与浏览器行为由 `web/tests/worktree-graph.spec.ts` 与 `web/tests/new-session.spec.ts` 覆盖。
