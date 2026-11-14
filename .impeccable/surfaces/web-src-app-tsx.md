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
