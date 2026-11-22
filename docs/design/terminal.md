# 网页实时终端

网页实时终端让浏览器看到并操作 Worker 持有的**同一个 PTY 与同一个 Agent 进程**。Worker 默认没有原生控制台窗口，网页终端就是操作界面；`--native-terminal` 才额外打开可见的原生窗口，两种模式共享同一 PTY。浏览器只是观察窗：断开或关闭页面都不会终止终端进程。

帧类型、尺寸上下限与重放提示由 [internal/protocol/terminal/protocol.go](../../internal/protocol/terminal/protocol.go) 定义，[web/src/protocol.ts](../../web/src/protocol.ts) 是浏览器侧的同源镜像；两侧都只从这个模块取常量与类型，改动时同步本文。

## 拓扑

```text
浏览器 ── WebSocket ──> 服务（local 或 Hub）── WebSocket ──> Worker（127.0.0.1:随机端口）
                                                              └── 唯一 PTY ── 唯一 Agent 进程
                                                                        └── 原生控制台窗口（仅 --native-terminal）
```

- 浏览器只连接服务：local 模式为 `GET /api/launches/{id}/terminal`，Hub 模式为 `/api/hub/executions/{key}/terminal`。服务按登记记录代理到 Worker，浏览器拿不到 Worker 地址与凭据，也无法指定任意代理目标。
- Worker 启动时写入 `<data-dir>/launches/<id>.endpoint`（地址与随机令牌，权限 0600），退出时删除。服务读取该文件，用 `Authorization: Bearer <token>` 连接 Worker 的 `/terminal`；Worker 只监听 `127.0.0.1`，拒绝带浏览器 `Origin` 的请求。
- 网页终端可用的前提是 `<id>.endpoint` 存在，即 Worker 仍在运行。

## 帧格式

控制帧为 UTF-8 JSON 文本帧，终端字节流为二进制帧。

Worker → 服务 → 浏览器（连接后依次发送）：

| 帧 | 含义 |
| --- | --- |
| `{"type":"mode","writable":false,"writer":false,"reason":"…"}` | 启动级可写状态，以及**本浏览器**是否持有输入权；`writer` 只在 `writable` 为 true 时有意义 |
| `{"type":"size","cols":100,"rows":30}` | 共享 PTY 当前实际尺寸 |
| `{"type":"replay","limit":1048576,"bytes":N,"dropped":M,"notice":"…"}` | 重放标记：随后二进制帧的字节数、已滑出窗口的字节数和固定提示 |
| 二进制帧 | 最近 1 MiB 原始输出重放（可能为空），之后是实时 PTY 输出 |

浏览器 → 服务 → Worker：

| 帧 | 行为 |
| --- | --- |
| 二进制帧 / `{"type":"input","data":"<base64>"}` | PTY 原始输入，两种形式走同一条字节路径与同一门禁；只有 `writable && writer` 时放行 |
| `{"type":"size","cols":80,"rows":24}` | 尺寸请求；Worker 夹取到允许范围后应用并广播实际尺寸 |
| `{"type":"mode","writable":true}` | 请求开启网页输入；Worker 是唯一权威并广播结果 |
| `{"type":"mode","writable":false}` | 切回只读；服务立即停止放行输入，不等 Worker 确认 |

## 输入权

- **默认只读**。用户点击“开启网页输入”后 Worker 才把 `writable` 置为 true；界面与服务只跟随 Worker 广播的状态。可写状态是启动级的，Worker 退出或重启后回到只读。
- **单写者**：第一个请求的浏览器获得输入权，其他窗口收到 `writer:false` 并显示“另一个窗口正在输入”，其输入在服务与 Worker 两层都被丢弃。持有者切回只读或断开时，输入权按连接顺序交给下一个浏览器。
- **两层门禁**：服务层初始关闭，收到 Worker 的权威 `mode` 帧后才放行；Worker 层即使被绕过服务直连，仍要求 `writable` 且持有输入权。
- 原生控制台始终可输入，不受网页输入权影响；两者共享输入锁，只保证单帧字节不交错。

## 输入、粘贴与尺寸

- xterm 的 `onData` 原样转成 UTF-8 字节发送，括号粘贴标记也按原字节进入 PTY。
- 网页端把一次输出切成每片 16 KiB 的帧，并按 UTF-8 码点边界切分；服务与 Worker 的单帧上限是 64 KiB，大段粘贴只会分多帧到达。
- 每次进入终端（首次打开、从其他页签切回）时，网页自动按当前可见视口发送一次 `size`，避免每次都要手动点“调整尺寸”。停留在终端期间，浏览器布局变化、移动端地址栏伸缩都**不会**再自动修改共享 PTY。远端终端只有持有输入锁的窗口会执行自动调整；其他窗口保持原尺寸。
- 「调整尺寸」仍保留，按 `.terminal-scroll` 的可见视口（扣除内边距与 xterm 滚动条预留）测量，而不是按已被共享 PTY 撑开的 xterm host；适合进入终端后拖动了窗口、需要再次贴合的场景。Worker 会把请求夹取到 20..400 列 × 5..200 行后应用。
- 当地共享 PTY 比面板大时，`.terminal-scroll` 用 `overflow:auto` 平移查看完整 cols×rows（含右侧滚动条与底部输入行），`overscroll-behavior:contain` 防止滚轮拖走外层页面；xterm 到滚动历史边界后再把滚轮交还外层。
- 输入锁请求可取消：等待 `b.inputMu` 的请求在浏览器断开/超时后放弃等待，拿到锁后二次检查请求上下文，迟到的帧不会写入 PTY。

## Ctrl+C

The browser Ctrl+C button sends the single byte `0x03` through the same
WebSocket/worker/PTY input path as a terminal key. It is not a process-kill or
out-of-band signal RPC. The Agent owns how that key is interpreted:

- A cooked Windows console with `ENABLE_PROCESSED_INPUT` may translate it into
  a console interrupt. Its signal handler and Ctrl+C-ignore state determine the
  response. A pending console read can end with EOF even when no handler runs.
- A raw/VT-input TUI receives `0x03` and handles the key itself. It may cancel an
  operation, leave input active, or exit according to its own behavior.

The worker does not override the Agent's console modes or force a signal. A
terminal screenshot alone does not establish which of these paths executed.

Windows 的 cooked 测试夹具必须自行清除继承的 Ctrl+C 忽略标志，并在报告 READY 前注册信号处理；继承行为由 `TestConPTYInterruptInheritance`（[interrupt_matrix_windows_test.go](../../internal/terminal/worker/interrupt_matrix_windows_test.go)）覆盖。这些测试只证明终端传输与合成 Agent 的行为，不证明真实 Codex/Claude 的中断行为。

## 重放与背压

- Worker 为每个会话保留最近 1 MiB 滚动输出。新连接（刷新、重开）先收到重放标记，再收到最近的原始字节。
- 重放是原始字节流，不是屏幕快照：早期输出、光标位置、备用屏幕与滚动状态都可能缺失。界面必须显示固定提示：

  > 重连后补显最近 1 MiB 输出；这只是最近输出的重放，不是完整屏幕快照。

- 每个浏览器有独立的有界队列（32 帧）与 5 秒写超时。队列满或超时的客户端被断开，不阻塞 PTY 读取、Agent 或原生窗口；重新连接会再次重放。
