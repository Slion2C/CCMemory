# 本地会话工作台

范围：`web/src/App.tsx`、`SessionList.tsx`、`SessionPanel.tsx`、`SearchBox.tsx`、`LiveTerminal.tsx` 与 `style.css`。模式：Operate。面向在本机 Codex / Claude Code 会话间查找、查看历史和继续终端操作的用户。

## Direction contract

THESIS: Manage local Agent sessions in one persistent navigation and one working surface.

OWN-WORLD: Neutral gray-green sidebar, white workspace, deep green selection/actions, system UI type, Lucide icons.

STORY: Find a native-path project/session, inspect history or operate its terminal.

FIRST VIEWPORT: 300px left catalog, right welcome or session terminal/history; search and new-session at top left, local state at bottom.

FORM: User-directed Codex-like two-pane operational shell; no random seed/comp applies.

FINISH: unreviewed and undocumented is unfinished; this build ends with the finish review, the verdict, DESIGN.md, and every shipping raster carrying its provenance

## 已落地与完成记录

紧凑项目分组导航与剩余宽度工作区已落地，桌面可收起，窄屏采用抽屉。会话选项按需展开；搜索保留当前工作区。终端沿用现有输入锁与进程规则，本次未变更后端或 PTY 所有权。

完成评审发现的抽屉关闭焦点恢复和窄屏导航状态问题已修复；复查结论为 pass，处置为 ship。手动检测已执行一次，结果为空列表；本记录不重复检测。`DESIGN.md` 与 `.impeccable/design.json` 记录当前实现。

评审截图位于 `.impeccable/review/`：`desktop.png`、`welcome.png`、`terminal.png`（桌面1440×1000），`mobile.png`、`mobile-workspace.png`（窄屏390×844）。截图是开发证据，不随站点发布；当前界面没有随站点发布的栅格资产。

后续按用户要求压低面板头部：Agent 徽标与标题同行，标题桌面16px、窄屏15px，路径单行省略并保留完整提示。终端移除模式行、重放/尺寸说明、重放消息及占位区，工具栏保留简短输入状态与原因提示，尺寸移至调整按钮提示。对应截图为 `user-936.png`（936×871）、`desktop.png`（1440×1000）与 `mobile.png`（390×844）；本轮44项测试通过，界面复查可交付。

验证边界：本记录不代表真实 Agent 恢复、物理双设备接力或后续里程碑通过验收；产品事实以 `PRODUCT.md` 与 `README.md` 为准。

## #25 Hub 接力面板

沿用 Operate 工作台，新增 `RemoteSession.tsx`：白色操作区显示执行设备、目标选择、预检原因、阶段与排队输入，深色区域只用于共享终端。远程查看与执行迁移分别说明；默认只读、显式获取输入锁。预检失败后既可按原交接重试，也可重新选择目标。

两轮桌面 1440×1000 与窄屏 390×844 检查修复了继承终端背景导致的文字对比度问题；窄屏无页面横向溢出。隔离 Hub、双 Runner 和假 Agent 已经由浏览器完成 A→B、排队输入回显、输入锁与尺寸操作。手动检测结果为空列表。截图与脚本位于忽略的 `work/issue25-*`，不随站点发布；本次没有发布栅格资产。真实双机模型续聊及往返限制见 `docs/design/same-agent-handoff.md`。

## #26 顶部状态栏分层重设计

会话顶部状态栏改为「分层主导」：左侧保留 Agent 徽标、标题与会话 ID；右侧一条状态线（Runner · 运行状态 · 写入权限 · 下次启动目标）加一个主操作。已停止时主操作是「启动会话」拆分按钮（箭头展开 Runner 菜单），运行中是「停止运行」。同步更新、保存检查点、会话工具与启动设置收进「⋯」菜单；同步/检查点失败时触发按钮显示红点，失败原因在菜单项内展开。

浮层从容器内绝对定位改为 `createPortal` 到 body + `position: fixed`：短会话内容区不再裁切菜单，窄屏（≤700px）占满左右可用宽度。写入权限从独立胶囊合并进状态线：绿字「网页可输入」，只读时为黄字下划线「只读 · 抢占输入 / 另一窗口输入中 · 抢占」，点击确认后发送 `preempt` 模式帧。

检查：桌面 1440×900 与窄屏 390×844 两轮截图确认（`work/skill-state/status-redesign-desktop.png`、`status-redesign-more.png`、`status-redesign-runner.png`、`status-redesign-mobile.png`、`status-redesign-mobile-menu.png`，开发证据，不随站点发布）。手动检测仅报三处既有侧边色条（聊天卡片、启动提示、集成结果，均不在本次组件内），未改动。本轮相关 Hub/live 规格共 92 项通过；按用户要求未跑全量 E2E。`DESIGN.md` 已同步 Session header 与 Terminal/History 条目。
