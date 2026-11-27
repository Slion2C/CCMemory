# Hub 会话与 Runner 导入、监听

## 使用方式

Hub 会话就是逻辑会话本身：一条 lineage，加上它的历史、Run、Copy 和租约。没有独立的“云端会话”记录，标题、Agent 和更新时间保存在 lineage 状态里。

Hub 提供“会话”和“Runner 本地会话”两个入口。Runner 接入后仅发现本地候选；用户点击“导入并监听”后，Runner 才注册 Copy、同步完整历史并持续推送新增记录。发现不等于导入，未选候选不会上传历史。停止监听保留 Hub 历史及本地文件，受管运行尚未结束时拒绝解除监听。

会话既可由本地导入，也可先在 Hub 新建。新建时只写入空 lineage；随后选择在线、有相应权限和受管执行能力（Windows 或 Linux）的 Runner 启动。启动意图写成该 lineage 的 pending Run；Runner 认领后准备目录与原生 home，准备失败用 `run.fail` 归还结果。没有代码检查点时，工作目录由 Runner 自动创建，不克隆代码、不要求同 Git commit；有代码检查点时按[项目工作区](project-workspaces.md)恢复。运行中必须先停止，再选择另一个 Runner。历史读取不依赖来源设备在线。

删除会话只移除 Hub 保存的 lineage、历史、检查点和物理 Copy 绑定，并解除对应候选的监听选择；Runner 上的原生会话文件不受影响，之后仍可重新导入。pending Run、运行中的 Run、`stop_unknown`、仍持有租约或预留的会话，以及存在子分支的 lineage 都拒绝删除，避免静默取消任务或留下悬空分支。

Runner 在 `<data-dir>/runner/workspaces/<lineageId>` 管理新工作目录，在 `runner/homes/<lineage 目录键>/<agent>` 隔离恢复原生文件；已有匹配副本可复用原工作目录。隔离 home 仅复用目标 Runner 自身的登录与配置文件，凭据不进入 CAS，不从源设备迁移。来源原生文件不被覆盖、删除或截断。

## 状态与协议

监听、Run、Lease、Checkpoint 分别显示。pending Run 表示尚未开始的启动意图，不是进程事实；取消启动只把它转为 `not_started`，不伪造停止证据。初始化尚无 Copy 时只持有 Reservation；首次输入可以经受监督终端发送，原生文件生成后才绑定 Copy 并提交 managed lease。

旧执行视图产生的接力目标也是 pending Run，但它由接力流程准备，不带 Hub 启动标记。Runner 只为 Hub 启动意图走目录/恢复准备，避免与接力导入互相覆盖。

恢复严格要求完整检查点覆盖 Hub 历史头。`checkpoint_lag` 可等待，或显式从最新可恢复包创建带 `historyGap` 的独立 lineage；不能以旧包续写原会话。`stop_unknown` 的异常恢复确认被绑定到确切的 lineage、pending Run 和 runtime，不把设备凭据升级成通用管理员权限。界面策略：当启动目标与旧运行属于同一设备时，管理员显式点击启动即视为接受该风险，客户端自动携带一次恢复确认并提示；跨设备启动仍弹出显式确认。同一设备的运行实例替换同样自动确认；跨设备或后台发现的替换请求保留人工核对。

普通 stop 的停止事实、最终历史与冻结检查点分开推进；材料未齐备显示不可恢复，不能据租约过期宣称进程停止。协议细节见 ADR-0003。

## HTTP 接口

- `GET/POST /api/hub/sessions`：列出会话，或幂等新建一条空 lineage。
- `POST /api/hub/sessions/{id}/commands`：`start`、`stop`、`fork`；start 携带目标设备、稳定的 Run ID 和是否确认异常恢复。
- `DELETE /api/hub/sessions/{id}`：管理员删除逻辑会话及其 Hub 数据；活跃、未知、待启动或有子分支的会话返回冲突。
- `GET /api/hub/sessions/{id}/objects/{sha}`：仅下载该授权 lineage 检查点引用的恢复闭包。
- `GET/POST /api/hub/candidates`：管理员读取候选，或 Runner 以当前 runtime 上报候选并取回监听选择。
- `POST /api/hub/listening`：管理员选择导入或停止监听。
- `POST /api/hub/scan`：管理员异步请求 Runner 重新发现本地目录；`deviceId` 指定单台设备，空值请求全部在线 Runner。读取候选列表不触发扫描。

上传延用内容接口，但用 Lineage/Copy 关联头明确物理副本和授权范围，防止隔离 home 中原生 UUID 重复造成内容归属混淆。物理对象去重仍需保留每份独立授权引用。

## 持久化、调度和迁移

0011 迁移新增 `protocol_listening`，保存候选的设备、原生键、显示字段、监听选择和关联 lineage/copy；它与协议事实共用 SQLite 单写边界，但不复制历史或运行权。已有 Copy 的监听关系在首次候选同步时迁移；未选的新候选不自动导入。会话标题、Agent 和更新时间属于 lineage 状态，不另设元数据表。会话工作区直接复用监听行里已有的来源设备和原生 CWD，读取会话视图时聚合成 `sessions.RepoWorkspace`，不再向 lineage 状态写入重复的设备与路径字段；Hub 侧栏用“设备 · 路径”展示仓库分组。

Runner 本地将选中关系保存到 `runner/listening.json`，受管凭据仍在 `runner/protocol-runs/`。Hub 通过现有控制连接唤醒 Runner，周期推进用于租约、受管运行和已选文件的历史同步，不重新发现目录。准备好的目标启动先于无关历史同步；未选项不进入历史处理。已验证前缀缓存避免重复解码，追加时先重新哈希校验原前缀，再只解码新增记录；替换、截断或前缀不一致回到全量校验。

目录发现只在连接确认（`hello_ack.scanRequested`）或 Hub 显式 `scan` 消息时执行，重连也会重新请求一次。Runner 复用按 home 保存的 Catalog，并让各条调用链共享内存快照；候选及 Git 信息在扫描后更新。执行启动、停止、监听变更和检查点使用独立的 `refresh` 唤醒，不触发全目录扫描。Hub 页面手动刷新发送扫描请求，SSE、页面重新加载和自动补同步只读取已有结果。旧 `POST /api/refresh` 也为管理员保留显式扫描入口。

受管初始化或恢复已经知道具体新副本，直接登记到同一目录缓存，自动纳入监听；空会话首次绑定仅检查当前 Run 的隔离 home。定时检查点仍可读取已选副本的恢复依赖文件，既不重新发现其他原生会话，也不依赖浏览器在线。

## 验证边界

自动化使用真实 SQLite/CAS、两个 Runner、Windows Job 和假 Agent；覆盖 A 导入、正常停止、A 离线后 B 恢复，以及首次输入后生成文件并激活管理租约。另有 Hub 会话测试覆盖候选发现、显式选择、并发启动、`run.fail`、初始化过期和迟到检查点。浏览器覆盖选择导入、停止监听、指定 Runner、空闲请求和窄屏布局。

这些证据不代表真实 Codex/Claude 的模型续聊或原生占用识别认证。原生占用继续沿用已授权的临时 Worker-ready 放行策略；真实 Agent 端到端验证单独记录。

## 观察租约作为更新责任

已选监听副本在内容一致、授权有效且没有其他持有者时，持续申请并维护观察租约，不再等新增历史才申领。运行正常停止后，仍监听的副本恢复观察租约；明确选择另一 Runner 执行时先让出责任，目标保持 pending 等待释放，不通过抢占绕过协议。

前端会话列表与详情以蓝色“观察租约”显示更新责任，以绿色“执行租约”显示 managed 运行关联；两者均显示持有 Runner，无有效租约为灰色。过期或分歧副本仍需内容协调，监听选择不构成强制授权。

## 内容上传的会话授权

新式对象上传携带 `X-AgentRepo-Copy` 时按精确会话 key 授权，不物化目录。旧式分片上传没有该头，但 `blob_uploads` 行本身记录了 `session_key`：Hub 先按 uploadID 读取该绑定，确认上传归属当前设备（或管理员）后直接调用按 key 的精确授权器；只有上传记录不存在、未绑定会话或无法确认归属时才回退到旧的全量快照语义。因此 Runner 的旧式分片热路径不再触发目录 `List()`，而越权/已撤销会话仍返回 403。
