# AgentRepo

AgentRepo 管理跨设备的原生 Agent 会话、副本、历史同步与受管运行。

## Language

**Project（项目）**：由同一个仓库身份及其别名归组的一组逻辑会话；同项目在不同 Runner 上的会话和分支仍属于同一项目。
_Avoid_: 用 Runner、目录名称或本地路径代替项目身份

**Workspace（工作区）**：某 Runner 上供项目会话使用的本地代码目录，可以是普通仓库、Git worktree 或本地目录；不等于原生会话文件目录。

**Project default workspace（项目默认工作区）**：一个项目在一个 Runner 上默认选用的工作区。不同项目、不同 Runner 分别拥有自己的默认值。
_Avoid_: Runner 全局默认目录

**Session workspace binding（会话工作区绑定）**：一个会话在某 Runner 上对工作区的选择，可以沿用该项目默认值，也可以显式指定工作区；绑定本身不表示会话正在运行。

**Code integration attempt（代码合并尝试）**：一次启动对会话携带代码进行合并的尝试及其当时结果；冲突或 Git 拒绝不等于会话不能启动，也不代表后续冲突处理状态。

**Hub session（Hub 会话）**：Hub 管理的逻辑会话，对应一条已创建为会话的 lineage；标题、Agent、更新时间与历史都在其上，不另设会话记录。历史和执行位置不依附于最初上传的设备。

**Local candidate（本地候选会话）**：Runner 已发现、可供用户选择导入的原生会话；被发现不表示已经导入 Hub。

**Listening selection（监听选择）**：用户将某份物理副本纳入持续观察和同步的选择；Runner 据此申请并维护观察租约，标识更新责任。配置选择本身不能绕过 Hub 授权，停止监听不删除历史或终止用户自启进程。

**Lineage（会话谱系）**：跨设备稳定的历史流身份，拥有独立的历史与上传授权。可以承载逻辑会话，也可承载尚未创建为会话的待处理分歧。
_Avoid_: 把原生会话 UUID 当作跨设备唯一身份

**Copy（原生副本）**：某设备、原生 home 内的一份会话文件实例；同一时刻只能向一条 lineage 上传。
_Avoid_: 用 Run 表示文件副本

**Run（受管运行）**：Runner 监督的一次 Agent 进程生命周期，关联一个 copy；pending 状态只是启动意图，尚未产生进程。进程停止与上传租约失效是不同事实。
_Avoid_: 用 Lease 表示进程、把 pending Run 当作已启动进程

**Writer lease（写租约）**：某 runtime 对指定 lineage 的限时上传授权。observed 表示监听和推送更新的责任，managed（前端称执行租约）表示已接管的受管运行；两者都可上传。
_Avoid_: 执行唯一证明

**Maintaining device（维护设备）**：负责持续观察并推进会话历史的设备。首次导入建立归属，此后随成功的受管执行转移；停止执行或暂时离线不改变归属。
_Avoid_: 将临时租约过期等同于维护责任转移

**Handoff（同 Agent 接力）**：上层对停止源 Run、固定检查点、恢复目标 copy、启动目标 Run 等操作的编排，不是独立实体。底层协议只描述这些操作涉及的事实与条件。跨 Agent 的场景见 Cross-agent handoff，它不是同一流程的参数化。
_Avoid_: Handoff 实体、底层接力状态机、将 Transfer 与 Handoff 当成两次不同交接

**Checkpoint（检查点）**：绑定原生记录切点、平台历史覆盖位置与恢复材料的一致快照。可展示的材料不一定可用于恢复。
_Avoid_: 用最新文件代替最新可恢复检查点

**Checkpoint branch（检查点分支）**：原会话的某份副本产生分歧后，单独保留、等待用户处理的历史与检查点。它不计入会话数量；用户可将其创建为分支会话，或丢弃云端内容并暂停该副本同步，保留本地文件。
_Avoid_: 把待处理检查点分支称为已创建的会话

**Stop evidence（停止证据）**：受管监督者对指定 Run 的输入关闭和进程树归零的证明，不证明其他 Run 或用户自启进程已停止。
_Avoid_: 将文件静默或租约过期称作停止

**Cross-agent handoff（跨 Agent 交接）**：把一个已停止的受管会话交给另一种 Agent 接续的应用层流程。它不迁移原生状态，而是由源 Agent 产出交接摘要，在目标 Agent 上创建可恢复的新会话，并把摘要作为第一条可见用户消息。产生新的 Lineage，不属于同 Agent Handoff。
_Avoid_: 把跨 Agent 交接当成换设备 Handoff、把目标会话当作源会话的副本

**Handoff summary（交接摘要）**：源 Agent 在源码切点上按固定六段结构产出的自述，是跨 Agent 交接唯一传递的会话内容。正文存 CAS，不进入源会话历史。
_Avoid_: 用历史消息截断或平台生成的概述代替交接摘要

**Source cut（源码切点）**：跨 Agent 交接固定的源事实，由停止证明的最终历史 head 与停止后源设备上的原生文件快照组成；摘要重试与重新生成都使用同一源码切点。
_Avoid_: 用“最新文件”或再次停止后的新切点重跑摘要

**Summary skill（摘要技能）**：随二进制内嵌、按内容哈希版本化的指令文档，约束摘要运行的输出结构与行为：只总结、不执行任务、不修改文件。
_Avoid_: 设备本地可编辑的摘要模板

**Handoff target（交接目标）**：跨 Agent 交接创建的新 Lineage 及其目标设备、工作区与 Agent；通过 `Parent.Kind = handoff` 指向源码切点。
_Avoid_: 把交接目标显示为检查点分支

**Agent handoff adapter（Agent 交接适配器）**：按源/目标 Agent 实现摘要运行与目标会话创建的设备侧适配器。共享管线（回执先行、切点恢复、注入校验、错误分级）由 `handoffadapter` 拥有，对 `handoffengine` 暴露 `Summarizer` / `TargetCreator`；每个 Agent 只实现 `SourceNative` / `TargetNative` seam，`app` 按记录中的 Agent 组装与分发。新增 Agent 只增加适配器，不改状态机、Hub 资源或 lineage 关系模型。

**Agent catalogue（Agent 目录）**：Agent 身份、显示名、默认 home/env、可执行文件、transcript/state adapter、探测与 handoff 工厂的唯一编译期目录。新增 Agent 只增加一个 descriptor 文件与一条登记；app、CLI、engine 不再各自维护 Agent 名称列表。
_Avoid_: 在 Hub 或 lineage 中写死 Agent 名称、把适配器做成全局注册表
