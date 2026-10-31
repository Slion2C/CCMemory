# M1.0 端到端验收包（工单 #15）

本文是 M1.0「本地会话管理」的可重复验收说明，包含两部分：

1. **自动化验收**：用合成原生目录和 PTY 回显假 Agent 驱动真实 Go 服务，覆盖目录、历史、终端共享、输入开关、断线重连、互斥/未知状态与健壮性。**不调用任何模型，不依赖真实 Codex / Claude 安装或登录。**
2. **真实 Agent 验收清单**：Codex 与 Claude 各完成一次「保存 → 退出 → 恢复 → 继续」，并核对网页终端确实操作的是同一个 Agent 进程（默认隐藏终端；需要可见窗口时用 `--native-terminal`）。**这一部分无法由模拟测试替代。**

> 结论先行：自动化验收证明的是**服务契约、进程/PTY 拓扑、页面路由与错误处理**；它不能证明原生登录/审批/沙箱仍被保留、原生恢复的上下文完整、真实 JSONL 的格式与增长行为，以及真实 CLI 的 TUI 在共享 PTY 下的表现。发布前必须完成第 4 节的真实 Agent 验收。

## 1. 前置条件

| 项目 | 要求 |
| --- | --- |
| 操作系统 | Windows 10/11（M1.0 首验平台；ConPTY、Job Object、原生控制台路径均按 Windows 实现） |
| Go | 1.25.x（仓库 `go.mod` 要求 1.25） |
| Node / npm | Node 24.x、npm 11.x（仅 Web 构建与 Playwright 需要） |
| 浏览器 | 本机 Chrome（Playwright 配置默认 `channel: chrome`），或设置 `PLAYWRIGHT_CHANNEL=chromium` |
| 端口 | 自动化测试使用 `--port 0` 随机端口；真实验收默认 `7433`，只需回环可达 |
| 网络 | 不需要外网；npm 依赖已缓存时可用 `--prefer-offline` |

自动化测试**不需要**安装 Codex/Claude、不需要登录、不会产生模型费用。它只使用：

- 临时目录中的合成 `codex/sessions/**.jsonl` 与 `claude/projects/**.jsonl`；
- 一个 Node 回显程序作为假 Agent（真实 ConPTY + 真实 Worker 进程）；
- 临时 `--data-dir` 中的启动登记、状态文件与会话锁。

## 2. 自动化验收

### 2.1 运行全部检查

在仓库根目录执行（PowerShell）：

```powershell
go test ./...
go vet ./...
go build ./...
```

Web 构建（首次或 `web/node_modules` 缺失时）：

```powershell
cd web
npm install --prefer-offline --no-audit --no-fund
npm run build
cd ..
```

端到端测试（会先由测试自身构建 `work/agentrepo-e2e.exe`）：

```powershell
cd web
npx playwright test
```

只跑端到端验收包：

```powershell
cd web
npx playwright test tests/acceptance.spec.ts
```

运行前注意：

- 端到端测试会各自启动真实服务（`--port 0`）、使用独立临时 `--data-dir`，不会互相占用端口或数据目录；不要为了“清理”而按进程名批量结束 `agentrepo-e2e`，那会打断并行 worktree 的其他测试。只在确认某个 PID 是本轮遗留时按 PID 结束。
- 自动化测试统一使用服务的默认终端模式（隐藏 Worker，无原生控制台窗口）：Worker 以 `CREATE_NO_WINDOW` 加 `AGENTREPO_WORKER_STDIO=1` 运行，**不会在桌面上弹出窗口**。网页终端是默认界面；`--native-terminal` 是唯一的可见窗口开关。诊断在 `<data-dir>/logs/<id>.log`。
- 若前一轮异常退出遗留了 `work/agentrepo-e2e.exe` 进程并锁住输出文件，先按 PID 结束该遗留进程再构建。
- `web/dist` 是提交进仓库的构建产物；修改 `web/src` 后必须重新 `npm run build` 并提交，否则 `go build` 会嵌入旧页面。

### 2.2 场景清单与每个场景证明什么

`tests/acceptance.spec.ts` 的 9 个用例对应 7 个验收场景。测试进程启动**真实服务**与**真实 Worker**，浏览器通过真实 HTTP/WebSocket 访问；只有“Agent”本身是回显程序。

| # | 场景 | 用例（`npx playwright test` 名称） | 证明了什么 | 不证明什么 |
| --- | --- | --- | --- | --- |
| 1 | 目录：项目分组、路径/ID、Agent 标签 | `目录：按完整路径分组，原样显示路径与原生 ID，并标注 Agent` | 三个同名 `app` 目录被分成三个项目；路径、原生 UUID 原样显示；Codex / Claude Code 标签正确 | 真实 JSONL 的字段完整性；目录扫描性能 |
| 2 | 目录：搜索命中与未命中 | `目录：搜索按标题、工作路径与原生 ID 命中，未命中给出空状态` | 标题（CJK）、工作路径（大小写不敏感）、原生 ID 均可命中；未命中是空状态而非错误；清空恢复全部 | 全文搜索（M1.0 Out of Scope） |
| 3 | 历史：最新页、向前翻页、不重不漏、思考不显示 | `历史：先开最新一页，再向前翻页，跨页不重复不丢失，思考内容不显示` | 超过 2 MiB 的会话先显示最新页；点击“加载更早”后两页记录**恰好各出现一次**；Codex reasoning 与 Claude thinking 不出现在可读历史 | 真实长对话的语义完整性；工具调用细节 |
| 4 | 终端共享：同一 PTY、默认只读 | `终端共享：浏览器与原生 Worker 看到同一个 PTY 的输出，默认只读` | 在“原生”侧写入的字节同时出现在浏览器与原生日志；默认只读；关闭网页视图后 Worker 仍 `running` | 真实 CLI 的 TUI 渲染、颜色与键盘协议 |
| 5 | 输入开关：开启、Ctrl+C、尺寸、只读阻断 | `输入开关：开启后键盘进入 PTY，Ctrl+C 中断，尺寸生效，切回只读立即阻断` | 显式开启后键盘输入到达 PTY；Ctrl+C 发送 `0x03` 并中断；显式 resize 应用到共享 PTY 且假 Agent 读回实际尺寸；切回只读立即阻断 | 真实 Agent 对 SIGINT/审批中断的反应 |
| 6 | 断线重连：页面关闭不终止、重开补显 | `断线重连：关闭页面后启动保持运行，重开补显最近输出并声明不是完整屏幕快照` | `page.close()` 后启动仍 `running`；关闭期间的原生输出在重开时从 1 MiB 滚动缓冲补显；界面明确声明“不是完整屏幕快照” | 网络抖动/代理断线；完整屏幕恢复（本来就不承诺） |
| 7 | 互斥：重复打开被阻止 | `互斥：运行中的会话重复打开被阻止，且不会产生第二个启动记录` | 运行中的会话再次 `POST /open` 返回 `409`，响应带原 `launchId/status`；状态列表仍只有一条活动启动 | 外部终端（不在保护范围） |
| 8 | 未知：无锁的 running 记录与确认解除 | `未知：无存活锁的 running 记录显示 unknown，确认后解除且不扰动运行中的终端` | 手工种下 `launches/<id>.json` + `.state`（`running`）且无锁时显示 `unknown`；确认后状态变 `exited`、可再次打开；确认不会影响另一个运行中的终端 | 真实 Worker 崩溃原因诊断 |
| 9 | 健壮性：损坏/不支持记录告警 | `健壮性：损坏与不支持的原生文件给出扫描提示，且不隐藏有效会话` | 损坏 JSON 与未来记录类型只产生扫描提示；有效会话（含不支持文件中可读的会话）仍显示；移除坏文件后提示消失 | 所有未来格式；真实版本升级兼容性 |

除此之外，现有 31 个 Playwright 用例（`local.spec.ts`、`search.spec.ts`、`new-session.spec.ts`、`terminal-input.spec.ts`、`locks.spec.ts`、`input-chunk.spec.ts`、`panel.spec.ts`）继续保持通过；加上本验收包的 9 个用例共 40 个。它们是本验收包的回归基础，不得跳过或弱化。`panel.spec.ts` 覆盖右侧内嵌终端面板：点击会话不启动进程、显式继续后启动隐藏 Worker、历史分页、关闭面板不影响运行中的终端，以及新建会话在面板中打开。

### 2.3 只读与隔离断言

验收包在每个读取/管理场景后校验主原生 JSONL 的 SHA-256 未变化：

- 目录扫描、搜索、历史分页、终端连接/输入/重连都不会写原生文件；
- 管理属性写入 `<data-dir>`，不产生原生 sidecar；
- 互斥/未知状态只改 `<data-dir>/launches/**.state`；
- 每个 spec 使用独立的临时根目录；测试结束按记录的子进程 PID 清理，不按进程名批量杀进程。

## 3. 自动化验收的边界（必须明确）

**模拟回显程序不能替代真实 Agent 验收。** 自动化测试中的“Agent”只做三件事：回显输入、响应 Ctrl+C、报告 PTY 尺寸。它没有登录、审批、沙箱、模型、工具调用、真实 TUI，也没有原生 JSONL 写入。因此以下内容只能由第 4 节证明：

- **登录与账号状态**：真实 Agent 可能要求登录/选择账号；AgentRepo 不检测、不代办，登录必须发生在终端自己的交互流程中（默认在网页面板里完成；用 `--native-terminal` 时也可以在原生窗口完成）。
- **审批与沙箱**：命令审批、文件权限、网络/沙箱策略仍是原生 Agent 的职责；共享 PTY 不能改变这些流程。
- **原生恢复保真度**：`resume`/`--resume` 后上下文、工具状态、工作区状态是否与原生一致。
- **真实 JSONL 增长**：Agent 自己的追加写、会话 ID 稳定性、格式与轮转行为。
- **真实 CLI 的终端行为**：TUI 重绘、颜色、鼠标、括号粘贴、Ctrl+C 在真实 SIGINT 处理下的语义。
- **真实进程树与 Job Object**：真实 Agent 子进程（工具、shell）在 Worker 退出时是否被回收。
- **版本与安装差异**：npm 包装器、`.cmd`/`.ps1` 入口、不同 Agent 版本的兼容性。

## 4. 真实 Agent 验收清单（Codex 与 Claude 各一次）

本节每一步都要留下**可复核的证据**。建议新建 `<验收目录>\evidence\` 保存截图、JSON 与命令输出，并按 Agent 分目录。

### 4.0 准备与基线

1. 构建并启动服务（使用**独立**验收数据目录，避免污染日常数据）：

   ```powershell
   go build -o bin\agentrepo.exe .\cmd\agentrepo
   .\bin\agentrepo.exe --port 7433 `
     --data-dir "$env:USERPROFILE\.agentrepo-acceptance" `
     --codex-home "$env:USERPROFILE\.codex" `
     --claude-home "$env:USERPROFILE\.claude"
   ```

   如果 PATH 中的 `codex` / `claude` 是 `.cmd`/`.ps1` 包装器，按提示补充真实入口（示例路径以本机为准）：

   ```powershell
   --codex-bin "D:\InstallPath\nodejs\node_modules\@openai\codex\bin\codex.js"
   --claude-bin "D:\InstallPath\nodejs\node_modules\@anthropic-ai\claude-code\bin\claude.exe"
   ```

   打开终端打印的 `http://127.0.0.1:7433`，确认页面标题为「本地会话」。**默认不会有原生控制台窗口**；
   所有终端操作都在右侧内嵌面板中完成。如果验收需要同时看到原生控制台（例如首次登录/审批的交互），
   在启动命令后加 `--native-terminal`：每个会话会额外打开一个可见窗口，网页与它共享同一个 PTY 与
   同一个 Agent 进程。`--hidden-terminal` 已弃用（隐藏是默认行为），不要再使用。

2. 记录基线：

   ```powershell
   Invoke-RestMethod http://127.0.0.1:7433/api/status | ConvertTo-Json -Depth 5
   Get-ChildItem "$env:USERPROFILE\.agentrepo-acceptance\launches" -ErrorAction SilentlyContinue
   ```

   **证据**：`status-baseline.json`；确认 `roots` 指向真实原生目录，`launches` 为空或只有历史记录。

3. 确认本次验收的 Agent 已在本机原生终端登录，并记下版本：

   ```powershell
   codex --version
   claude --version
   ```

   **证据**：`versions.txt`。

### 4.1 Codex：保存一次真实对话

1. 在 AgentRepo 中点击「新建会话」，Agent 选 `Codex`，工作目录填一个**已存在**的测试目录（例如 `D:\acceptance\codex-demo`），提交。
2. 点击「在面板中查看终端」，在右侧**网页终端**中发送一条带唯一标记的消息，例如：

   ```text
   请记住验收标记 ACCEPT-CODEX-2026，并回复“已保存”。
   ```

   如果没有开启网页输入，先点「开启网页输入」。等待 Codex 完成回复。使用 `--native-terminal`
   启动时，同一个进程也出现在原生窗口里；两边看到的是同一段输出。
3. 找到该会话的原生 JSONL（通常在 `%USERPROFILE%\.codex\sessions\<年>\<月>\<日>\rollout-*.jsonl`），记录：

   ```powershell
   $jsonl = Get-ChildItem "$env:USERPROFILE\.codex\sessions" -Recurse -Filter *.jsonl |
     Sort-Object LastWriteTime -Descending | Select-Object -First 1
   $jsonl.FullName
   Get-FileHash $jsonl.FullName -Algorithm SHA256
   (Get-Item $jsonl.FullName).Length
   (Get-Item $jsonl.FullName).LastWriteTimeUtc
   Get-Content $jsonl.FullName -TotalCount 1
   ```

   第一行 `session_meta.payload.id` 就是**原生会话 ID**（UUID）。

   **证据**：`codex-jsonl-before.txt`（路径、SHA-256、字节数、mtime、首行）；网页会话卡片截图（显示同一 UUID 与工作路径）。

4. 在网页点击「刷新」，确认卡片出现且标题、路径、原生 ID 正确。

   **证据**：`codex-catalog.png`；`GET /api/sessions` 响应中该会话的 `id/cwd/project`。

### 4.2 Codex：退出

1. 在**网页终端**中正常退出（输入 `/exit` 或 Ctrl+D，按该版本支持的方式）；使用
   `--native-terminal` 时也可以在原生窗口退出。
2. 确认 AgentRepo 中该会话的启动状态变为 `exited`；`GET /api/status` 中对应 launch 不是 `running`。
3. 确认没有遗留的 Codex 进程：

   ```powershell
   Get-CimInstance Win32_Process |
     Where-Object { $_.Name -match 'codex' } |
     Select-Object ProcessId, ParentProcessId, Name, CommandLine
   ```

   **证据**：`codex-after-exit-status.json`、`codex-after-exit-processes.txt`。

4. 再次计算 JSONL 的 SHA-256 与字节数。**退出不应改变文件**（最后一次写入由 Codex 自己完成）。

   **证据**：`codex-jsonl-after-exit.txt`。

### 4.3 Codex：按原生 ID 恢复

1. 点击该会话卡片，在右侧面板的「终端」标签点「在网页终端中继续」。
2. 终端在面板中启动后，检查启动登记只包含恢复参数：

   ```powershell
   $id = "<原生会话 ID>"
   $spec = Get-ChildItem "$env:USERPROFILE\.agentrepo-acceptance\launches\*.json" |
     Where-Object { (Get-Content $_ -Raw | ConvertFrom-Json).sessionId -eq $id } |
     Select-Object -First 1
   Get-Content $spec.FullName -Raw | ConvertFrom-Json | Select-Object id,key,agent,sessionId,cwd,home,executable,args
   ```

   期望 `args` **恰好**是 `["resume", "<UUID>"]`，没有 `--dangerously-*`、审批绕过、沙箱关闭或额外提示词参数。

3. 确认面板终端恢复了**上一轮上下文**（能看到 4.1 的消息与 ACCEPT-CODEX-2026 标记），网页卡片显示 `running`。
   同时可确认 `<data-dir>/logs/<launch-id>.log` 记录了 Worker PID、Agent 命令与工作目录。
4. 记录进程与状态：

   ```powershell
   Get-CimInstance Win32_Process |
     Where-Object { $_.CommandLine -match [regex]::Escape($id) } |
     Select-Object ProcessId, ParentProcessId, Name, CommandLine | Format-List
   Invoke-RestMethod http://127.0.0.1:7433/api/status | ConvertTo-Json -Depth 5
   ```

   期望只出现**一个** Codex 进程，且命令行包含该 UUID。

   **证据**：`codex-resume-spec.json`、`codex-resume-process.txt`、`codex-resume-status.json`、原生窗口与网页并排截图 `codex-resume.png`。

   **证据**：`codex-resume-spec.json`、`codex-resume-process.txt`、`codex-resume-status.json`、`codex-resume-worker.log`、网页面板截图 `codex-resume.png`。

### 4.4 Codex：继续并确认网页终端与 Agent 是同一进程

1. 在**网页终端**（开启网页输入后）输入唯一标记：

   ```text
   网页标记 WEB-CODEX-TWO
   ```

   确认输出里出现同一行；使用 `--native-terminal` 时原生窗口也会显示同一行。

2. 在 `--native-terminal` 模式下，还可以从**原生窗口**输入 `NATIVE-CODEX-ONE`，确认网页终端出现同一行。
   默认隐藏模式没有原生窗口，可跳过这一步，改由 4.3 的进程列表证明只有一个 Agent 进程。

3. 在网页点击一次「Ctrl+C」，确认终端看到中断/取消；随后仍可继续输入。

4. 再让 Codex 生成一条回复，确认 JSONL **由 Codex 自己增长**，且其中的 `sessionId` 仍是原 UUID：

   ```powershell
   (Get-Item $jsonl.FullName).Length
   Get-FileHash $jsonl.FullName -Algorithm SHA256
   Select-String -Path $jsonl.FullName -Pattern $id -SimpleMatch | Select-Object -First 3
   ```

   **证据**：`codex-shared-native.png`（`--native-terminal` 时）或 `codex-shared-web.png`、`codex-shared-process.txt`（同一 PID）、`codex-jsonl-after-continue.txt`。截图的时间戳/标记必须能互相对应。

### 4.5 Claude：保存 → 退出 → 恢复 → 继续

Claude 的步骤与 4.1–4.4 相同，替换为：

- 新建时 Agent 选 `Claude Code`，工作目录例如 `D:\acceptance\claude-demo`；
- 原生记录在 `%USERPROFILE%\.claude\projects\<项目目录>\<UUID>.jsonl`，会话 ID 取记录中的 `sessionId`；
- 恢复参数期望为 `["--resume", "<UUID>"]`；
- 原生环境变量为 `CLAUDE_CONFIG_DIR`，不是 `CODEX_HOME`；
- 标记改为 `ACCEPT-CLAUDE-2026`、`NATIVE-CLAUDE-ONE`、`WEB-CLAUDE-TWO`。

**证据**：与 Codex 对应的 `claude-*` 文件：JSONL 前后快照、目录卡片、退出状态、恢复参数、单一进程、双方标记截图（使用 `--native-terminal` 时）或网页终端截图、继续后的 JSONL 增长。

### 4.6 失败场景检查（Codex 与 Claude 至少各做一次，或共用同一套服务）

| 检查 | 操作 | 期望与证据 |
| --- | --- | --- |
| 工作目录缺失 | 在网页终端退出后，把会话的原工作目录改名/移走，再点「在网页终端中继续」 | `409` + 中文「会话的工作目录不存在：…（请先恢复该目录后再继续会话）」；**不启动** Worker；`GET /api/status` 无新 launch。证据：`missing-cwd.json`，恢复目录后重试成功 |
| 可执行文件缺失 | 用 `--codex-bin C:\does-not-exist.exe`（或 `--claude-bin`）启动服务，打开会话 | `409`，提示 `--codex-bin 指定的可执行文件不存在`；无 Agent 进程。证据：`missing-bin.json` + 进程列表 |
| 重复打开 | 在一个终端 `running` 时，双击「在网页终端中继续」/直接 `POST /api/sessions/{key}/open` | 按钮禁用；API 返回 `409` 且 `launchId/status` 指向已有启动；`launches` 中活动记录仍为 1；进程列表只有 1 个 Agent。证据：`duplicate-open.json`、`duplicate-open-process.txt` |
| 未知状态 | 找到服务的 Worker 子进程（命令行包含 `__terminal`），按 PID 结束它，保留 `.state` 仍为 `running` | 约一个状态轮询周期后显示 `unknown`；不会自动重开；点「确认原终端已关闭并解除」后变 `exited` 并可再次打开；确认动作**不杀进程**（对仍持有锁的 Worker 执行确认应返回 `409`）。证据：`unknown-before.json`、`unknown-after.json`、`unknown-acknowledge.json`、进程列表前后对比 |

补充：验证「确认不杀进程」时，先在另一个仍 `running` 的会话上调用确认接口，期望 `409` 且该会话进程仍然存活；这比在已死 Worker 上确认更能证明语义。

## 5. 证据清单（真实验收归档）

每个 Agent 至少归档：

- [ ] 原生 JSONL 的路径、SHA-256、字节数、mtime（保存后 / 退出后 / 继续后）
- [ ] 首行 `session_meta`（Codex）或首条含 `sessionId` 的记录（Claude），证明原生 UUID 未变
- [ ] 目录卡片截图（标题、完整工作路径、原生 ID）
- [ ] `launches/<id>.json` 的 `agent/sessionId/cwd/home/executable/args`
- [ ] `GET /api/status` 在启动、退出、恢复后的 JSON
- [ ] 同一个 Markdown/文本文件记录：网页终端（以及 `--native-terminal` 时的原生窗口）互相看到的唯一标记、截图时间、Agent 进程 PID 与父 PID、`logs/<id>.log` 中的 Worker PID
- [ ] 失败场景的 HTTP 状态码、中文错误、进程列表（证明没有偷偷启动第二个进程）
- [ ] Agent 版本、Windows 版本、验收日期、执行人

## 6. 验收判定

自动化验收全部通过（`go test ./...`、`go vet ./...`、`go build ./...`、`npm run build`、`npx playwright test`）且真实 Codex、Claude 的保存/退出/恢复/继续各完成一次、证据齐全，才可判定 M1.0 端到端验收通过。任何一项真实 Agent 步骤失败，都不能用模拟测试的通过来抵消。

## 7. 相关文档

- [本地会话管理使用说明](local-session-management.md)：继续/新建、状态、互斥与未知状态
- [网页实时终端协议](local-terminal-protocol.md)：通道、帧格式、只读、输入、尺寸、重放与背压
- [原生记录告警分类](native-warnings.md)：损坏、截断、不支持、超大与无效 ID
- [产品需求](../requirements.md)、[里程碑](../milestones.md)：M1.0 范围与边界
