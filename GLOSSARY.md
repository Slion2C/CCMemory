# AgentRepo

AgentRepo 管理跨设备的原生 Agent 会话、副本、历史同步与受管运行。

## Language

**Hub session（Hub 会话）**：Hub 管理的逻辑会话，就是一条 lineage；标题、Agent、更新时间与历史都在其上，不另设会话记录。历史和执行位置不依附于最初上传的设备。

**Local candidate（本地候选会话）**：Runner 已发现、可供用户选择导入的原生会话；被发现不表示已经导入 Hub。

**Listening selection（监听选择）**：用户将某份物理副本纳入持续观察和同步的选择；Runner 据此申请并维护观察租约，标识更新责任。配置选择本身不能绕过 Hub 授权，停止监听不删除历史或终止用户自启进程。

**Lineage（会话谱系）**：跨设备稳定的逻辑会话身份，拥有独立的历史与上传授权。分叉产生新的 lineage。
_Avoid_: 把原生会话 UUID 当作跨设备唯一身份

**Copy（原生副本）**：某设备、原生 home 内的一份会话文件实例；同一时刻只能向一条 lineage 上传。
_Avoid_: 用 Run 表示文件副本

**Run（受管运行）**：Runner 监督的一次 Agent 进程生命周期，关联一个 copy；pending 状态只是启动意图，尚未产生进程。进程停止与上传租约失效是不同事实。
_Avoid_: 用 Lease 表示进程、把 pending Run 当作已启动进程

**Writer lease（写租约）**：某 runtime 对指定 lineage 的限时上传授权。observed 表示监听和推送更新的责任，managed（前端称执行租约）表示已接管的受管运行；两者都可上传。
_Avoid_: 执行唯一证明

**Handoff（接力）**：上层对停止源 Run、固定检查点、恢复目标 copy、启动目标 Run 等操作的编排，不是独立实体。底层协议只描述这些操作涉及的事实与条件。
_Avoid_: Handoff 实体、底层接力状态机、将 Transfer 与 Handoff 当成两次不同交接

**Checkpoint（检查点）**：绑定原生记录切点、平台历史覆盖位置与恢复材料的一致快照。可展示的材料不一定可用于恢复。
_Avoid_: 用最新文件代替最新可恢复检查点

**Stop evidence（停止证据）**：受管监督者对指定 Run 的输入关闭和进程树归零的证明，不证明其他 Run 或用户自启进程已停止。
_Avoid_: 将文件静默或租约过期称作停止
