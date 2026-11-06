---
name: AgentRepo
description: 本地 Agent 会话管理的紧凑操作界面
colors:
  primary: "#235a48"
  primary-hover: "#194333"
  ink: "#242c2a"
  muted: "#69716b"
  line: "#dddfd7"
  background: "#fafbf9"
  paper: "#fff"
  sidebar: "#f0f1ee"
  soft: "#e9efe7"
  terminal: "#17201e"
  warning-ink: "#7a5b12"
  error-ink: "#7d2f23"
typography:
  title: { fontFamily: '"Segoe UI", "Microsoft YaHei", "PingFang SC", system-ui, sans-serif', fontSize: "16px", fontWeight: 600, lineHeight: 1.5 }
  body: { fontFamily: '"Segoe UI", "Microsoft YaHei", "PingFang SC", system-ui, sans-serif', fontSize: "14px", fontWeight: 400 }
  label: { fontFamily: '"Segoe UI", "Microsoft YaHei", "PingFang SC", system-ui, sans-serif', fontSize: "12px" }
  mono: { fontFamily: '"Cascadia Mono", Consolas, "Courier New", monospace', fontSize: "12px" }
rounded: { control: "6px", row: "7px", surface: "8px" }
spacing: { compact: "6px", small: "8px", medium: "12px", large: "16px", section: "24px" }
components:
  button-primary: { backgroundColor: "{colors.primary}", textColor: "{colors.paper}", rounded: "{rounded.control}", padding: "8px 11px" }
  button-primary-hover: { backgroundColor: "{colors.primary-hover}" }
  button-ghost: { backgroundColor: "transparent", textColor: "{colors.ink}", rounded: "{rounded.control}", padding: "8px 11px" }
  search: { backgroundColor: "{colors.background}", textColor: "{colors.ink}", rounded: "{rounded.row}", padding: "0 8px" }
  agent-badge: { backgroundColor: "{colors.soft}", textColor: "#1c4a3a", rounded: "999px", padding: "2px 9px" }
---

# Design System: AgentRepo

## Overview

**Creative North Star: "本地会话工作台"**

供用户查找、查看和继续本地 Agent 会话的紧凑操作界面。低饱和灰绿目录、白色工作区与深绿操作色建立清晰层级，系统字体与 Lucide SVG 图标延续现有界面。本文件从当前代码提取规则；能力边界见 [PRODUCT.md](PRODUCT.md)。

**Key Characteristics:**

- 紧凑目录与单一工作区并列。
- 会话细节通过选项展开。
- 浅色历史阅读面与深色实时终端各司其职。

## Colors

### Primary

深绿用于主要动作、选中项文字、运行状态与键盘焦点，浅绿用于身份背景和柔和强调。

**The 状态可读 Rule.** 运行、未知、失败使用深绿、黄褐、暗红并附状态文字，不只依赖颜色传意。

### Neutral

灰绿侧栏、近白外壳和白色内容形成底色层级；墨绿灰正文、灰色辅助文字和细边线明确阅读顺序。实时终端使用独立的深绿灰背景。

## Typography

系统 UI 字体用于正文与控件，等宽字体用于路径和原生 ID。导航与会话标题（13px）、说明（12px）和次要时间/来源（10–11px）形成紧凑层级。面板标题使用 title 角色，窄屏缩至（15px）；欢迎标题为（clamp(24px, 2.3vw, 32px)）。历史正文行高（1.65）。

目录标题单行省略，完整路径保留在项目提示、筛选和选项详情中。面板的 Agent 徽标与标题同行排列；路径单行截断，完整内容保留在 title 提示中。

## Layout

视口外壳（100dvh）包含一个目录和一个工作区，两区独立滚动。桌面目录（300px），中等屏幕（761–1100px）为（280px），可手动收起。历史居中且最大宽度（900px），终端填满剩余内容区。

窄屏（≤760px）使用覆盖抽屉，宽度（min(320px, 100vw - 48px)）。打开时工作区 inert、焦点在抽屉循环；关闭按钮、遮罩或 Escape 关闭后把焦点恢复到导航开关。选择会话后显示工作区。

**The 独立工作区 Rule.** 搜索或切换目录范围保留已选会话，直到主动关闭，或无搜索的目录刷新确认该会话已移除。

## Elevation & Depth

常驻界面以底色和边线分层，会话行没有投影。阴影用于说明浮层、导航抽屉和新建对话框；遮罩表示被覆盖区域暂不可操作。准确阴影、断点与刷新动效记录在 [.impeccable/design.json](.impeccable/design.json)。

## Shapes

控件小圆角，目录行与搜索框略柔和，提示及历史消息使用表面圆角；Agent 徽标为胶囊。边线通常（1px），内容标签页使用深绿底线（2px）表示选中。

## Components

- **Buttons:** 主要按钮深绿实底白字，悬停加深；普通按钮透明底细边线，图标按钮无边线。键盘焦点为深绿轮廓（2px，偏移3px）；禁用态降低透明度。图标操作保留可访问名称。
- **Inputs / Fields:** 搜索框有浅底、前置搜索图标和清除操作；聚焦时边线和外轮廓变绿。表单沿用相同焦点色。
- **Navigation:** 新建、搜索、范围切换、可折叠项目组和本地状态依次排列。项目按完整原生路径分组、只用 basename 作显示标签；会话行保留时间、Agent 与状态，选中时浅灰绿底、标题加重。选项内保留重命名、收藏、隐藏及完整身份信息。
- **Chips / Containers:** Agent 徽标为小号半粗胶囊，Claude 使用暖米色变体；历史记录用柔和底色区分用户、普通记录与工具内容。
- **Terminal / History:** 同一面板提供终端/历史标签，切换会话默认打开终端。紧凑工具栏显示简短输入状态，原因通过提示提供，尺寸通过尺寸调整按钮的提示读取；不再单列终端模式、重放和尺寸说明，也不保留重放消息或其占位区域。关闭面板不结束进程，输入锁与进程生命周期沿用既有规则。

## Do's and Don'ts

- **Do** 保持目录、工作区和覆盖层的滚动与焦点边界。
- **Do** 为图标、选中、展开和运行状态保留可访问语义。
- **Do** 沿用系统字体、灰绿层级与深绿焦点。

- **Don't** 用短目录名合并不同原生路径。
- **Don't** 让搜索结果消失连带关闭已选会话。
- **Don't** 将关闭面板或切换视图表现为终止 Agent。

## Hub 会话工作台

Hub 模式使用以 lineage 为身份的会话列表，侧栏明确分为“会话”和“Runner 本地会话”。会话按仓库身份分组并可折叠，同一仓库在不同 Runner、不同路径上的会话和 fork 归入同组。优先使用规范化远程仓库名；旧会话可利用工作区或检查点中已识别的远程仓库标识归组，分组不改写协议与授权标识。没有远程仓库时保留本地仓库身份，显示原始会话的目录名，fork 沿用该组名称；独立的同名本地仓库不合并，以短标识区分。同名远程仓库显示包含托管站点及所属组织的名称。Hub 新建且尚未关联仓库的会话归入“Hub 新建会话”。搜索匹配项目名、标题、路径和设备并自动展开结果，搜索不会改变项目名称。沿用中性灰绿导航、白色工作区和深绿主操作。候选发现、选中导入和持续监听明确区分；运行页分别展示执行 Runner、租约和恢复材料。pending Run 显示为等待 Runner 准备，可取消启动；正常运行先停止，确认后选择下一执行位置；异常恢复使用独立的显式确认。

工作目录由 Runner 准备，主流程不显示 Git 对齐与源码迁移步骤。删除会话置于工作区底部的折叠危险操作中，需二次确认；运行中、待启动、状态未知或存在分支时不可删除，并说明这是删除 Hub 数据而非 Runner 原生文件。桌面保留列表/工作区两栏，窄屏导航与会话列表占上部受限区域，主内容独立滚动。桌面与390px窄屏检查使用本地合成会话，无页面横向溢出。

Hub 会话列表和租约详情以蓝色表示 observed 更新责任，绿色表示 managed 执行租约；标签同时给出租约名称与持有 Runner，不单靠颜色传达状态。无有效租约使用中性灰，选中行样式跟随租约类型，避免普通选择高亮被误认成执行租约。

同项目内原会话排在其分支之前。分支标题显示“分支 ·”，并标明来源会话；原会话显示直接分支数量。详情提供“查看来源会话”跳转。关系展示依据 lineage 的 parent 字段，不依赖标题是否含有“分支”，搜索只命中分支时仍保留来源说明。

自动发现的历史分歧先显示在原会话的“检查点分支”区域，侧栏仅标待处理数量，不新增会话。分支行显示来源 Runner、共同历史位置、同步记录数、检查点覆盖情况，以及是否包含工作区代码；提供创建分支会话、保存最新检查点和丢弃。丢弃使用行内确认，明确云端分支会移除、该副本暂停同步、本地文件保留。

项目标题旁提供“项目概览与工作区”入口；概览分为会话与工作区两页。工作区按 Runner 分段，显示本项目默认值、路径、目录类型、报告时间、绑定会话和所有当前使用者；离线时明确标为上次报告。默认值仅适用于该项目与该 Runner。登记已有目录先显示等待核验，核验通过才允许设为默认。共享工作区并发只提示建议使用独立 worktree，不禁止启动。

启动区域显示沿用绑定、沿用项目默认、已有工作区、手动路径和独立 worktree 选择。Git 合并结果独立于进程状态显示，标注尝试时间；冲突或 Git 拒绝时仍可运行会话，没有“解决后继续”的审批。停止后可显式安全撤销本次未完成的合并，或从本次固定来源创建独立 worktree。提示不声称持续检查冲突；工作区切换失败保留原现场。
“投影”标签展示低带宽 history-only 正文，与“历史”中的规范历史分开。常驻“仅历史投影”标签与不可恢复声明，每条保留 generation、copy、原生范围及摘要来源；超长记录显示正文省略，不把省略当成同步失败。按最早记录起顺序分页，每次最多 128 条，不自动遍历整个会话；未读完后续页时禁用增量刷新，追到尾后才每 15 秒或手动追加新记录。切换会话不得让旧请求的内容进入新会话。投影正文搜索使用独立结果区域，每次最多 32 条并标注有限命中；搜索期间不显示顺序刷新按钮、不修改顺序列表游标，清空后恢复原位置。长查询在 390px 窄屏也应可换行，不产生横向溢出。预算诊断区分“本窗口余额不足，等待重试”和“单次上传预留超过窗口容量，需要调整配置”，不把固定容量阻塞展示成等待一个小时就会恢复。
