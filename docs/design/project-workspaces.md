# 项目、项目工作区与会话代码合并

项目是一等实体：`Project` 拥有名称、仓库身份别名、每台 Runner 的默认工作区和来源（`explicit` / 发现）。项目可以没有会话、没有工作区，显式项目不会被自动清理，并且始终拥有完整概览。工作区必须属于一个项目；一台 Runner 上可登记多个工作区，默认值只是启动面板的推荐项。

会话首次启动前可以没有项目，显示为「未归属会话」；一旦启动过就属于一个项目。启动必须显式选择工作区（已登记工作区、原会话目录或手动绝对路径），不再静默新建托管工作区。所选工作区没有项目时，Hub 按该目录自动创建项目：名称取目录名，`repoKey` 为 `local:<device>:<路径哈希>`；Runner 后续发现 Git remote 时补充 `git:<remote>` 并合并同名项目。会话启动到其他项目的工作区时移动会话归属。

项目删除总是删除项目本身，删除弹窗提供两个独立选项：删除相关会话，或删除 Runner 上的工作区目录。不删除会话时必须指定一个目标项目，会话移动到目标项目并清除指向被删项目工作区的绑定；目录文件默认保留，只有明确勾选时才由 Runner 递归删除（拒绝卷根、用户主目录和 Runner 数据目录）。项目删除与 Runner 会话/文件删除分离，Hub 记录先删除，Runner 离线时报告未删除的目录。

接口：`POST /api/hub/projects` 创建项目（名称 + 可选第一段工作区），`PATCH /api/hub/projects/{id}` 重命名，`DELETE /api/hub/projects/{id}` 携带 `deleteSessions/targetProjectId/deleteWorkspaceFiles`。旧的占位项目（`local:hub:`）在迁移中移除：未启动会话变为未归属，已启动会话按实际运行目录生成项目。

默认值以项目与 Runner 的组合为键。启动记录固定实际工作区 ID。自动 fork 只转移源原生副本的逻辑会话绑定，继承源 Runner 当前目录；在其他 Runner 首次启动时仍需显式选择目录。不合并原生对话历史。

Hub 的 `project_workspace_catalog` 保存项目身份与别名、工作区库存及默认值，lineage 保存会话绑定及每次 Run 的准备结果。升级时从 `DeviceWorkspaces` 和已监听的本地候选迁移，不移动文件。Runner 报告规范化根目录及共同 Git 仓库；路径别名合并为同一工作区，普通仓库优先作为首次迁移默认值，后续扫描不改用户默认值。数据库备份自然包含目录记录，登记目录受清理保护。

接口：`GET /api/hub/projects`；管理员通过 `POST /api/hub/projects/commands` 的 `register/default/bind/unregister` 登记、设默认、改绑或移除工作区。Runner 使用 `POST /api/hub/projects/observations` 回报本机目录状态。项目别名不改写原会话仓库授权。新增启动流程要求 Runner 能力 `workspaceIntegration`，旧 Runner 可展示但不能接收启动请求。

启动请求必须提供 `workspaceId` 或 `workspacePath`；`workspaceMode`（`bound/default/existing/worktree`）仅用于来源 worktree 等特殊流程，普通启动不再依赖隐式默认值。来源检查点在启动时固定。代码先拉取并核验来源 SHA，再按当前分支执行 Git merge；detached HEAD 保持 detached。只在无 HEAD 的新仓库初始化 checkout；普通工作区不 stash、reset、clean，也不自动推送用户分支。受 Git 忽略的本地文件仍受防覆盖保护。

合并成功、已有代码、冲突、Git 拒绝分别报告。冲突或拒绝不阻止恢复启动；目录、来源对象和原生恢复失败仍报错。已有可续跑的本地原生会话先观察最新内容，合并代码后直接续跑，不以旧远程材料覆盖它。Runner 不验收后续冲突处理或替用户提交。冲突期间的后续检查点在临时索引中记录当前文件字节（含尚未清除的冲突标记），不更改真实索引和 MERGE_HEAD。

本地 `runner/integrations/` 收据在 Git 操作前落盘，保存前置 HEAD/分支、索引、差异和来源；结果引用保存在 `refs/agentrepo/integrations/`。同一启动重试返回原尝试结果，不再次 merge。未知中断结果保留现场并提示核对。运行中的会话不允许改绑，但不同会话可同时使用同一工作区；Git 锁和本机写入竞态如实报告。

停止后可请求 `abort_merge`，Runner 只撤销本次发起、指纹未变的未完成合并；有后续写入时拒绝撤销。取消尚未启动的准备会安排同样的安全撤销。撤销报告按 Run 与撤销尝试编号去重。`retry_restore` 复用原启动及合并收据。指纹是操作前检查，不是对并发写入者的隔离锁；用户允许多个会话共享目录时，不能保证其他进程恰好在检查后写入的内容不受 Git 操作影响。

选择 `worktree` 可携带 `sourceRunId`：从原尝试实际目录安全撤销，使用原尝试代码检查点创建 detached worktree，仅改当前会话绑定。原生会话恢复材料仍按当前历史头检查，不能以较旧代码来源覆盖较新对话。创建意图独立落盘；不盲目重放不确定的创建。已有工作树及后续用户编辑不自动清理。

验证分为自动化协议/真实 Git/测试 Agent 的本机端到端测试与真实 Claude 验收。前者不能替代跨物理设备或真实模型验收。

回归入口：`go test -p 1 ./... -count=1 -timeout 15m`、`go vet ./...`，以及在 `web` 下运行 `npm run build` 和 `npm run test:e2e`。Windows 真实 Claude 验收通过 `AGENTREPO_REAL_CLAUDE` 指定可用 CLI 后运行 `TestRealClaudeWorkspaceMerge`；普通测试默认跳过此项。验收覆盖正常合并、冲突后仍启动并切换工作树、由真实会话修改冲突文件但不提交后继续受管运行。A/B 在同一台机器运行的结果不代表跨物理设备验收。
