# 总体架构

状态：v2 已确认。整理日期：2026-10-31。

领域对象以 [产品需求](requirements.md) 为准，检查点字节级约定以 [检查点](checkpoint.md) 为准，阶段范围见 [里程碑](milestones.md)。下面的模块是一个 Go 进程里的边界，不是分别部署的服务。

## 三种模式

同一个程序，三种启动方式，共用领域模型和网页前端。

| 模式 | 进程里有什么 | 典型用途 |
| --- | --- | --- |
| `local`（默认） | Hub + 本机 Runner + 网页。默认只监听本机 | 单机使用。需要给其他设备当中心时，改为监听使用者的 Tailscale 地址 |
| `hub` | Hub + 网页，不启动 Agent | NAS 或一台常开的自己的机器 |
| `runner` | Runner。经 WSS 连接已有 Hub | 第二、第三台设备 |

`local` 里的 Runner 通过进程内 Hub API 访问存储，这样和远程 Runner 的依赖方向相同。

`local` 把 Hub 和 Runner 放在同一进程。`hub` 只启动 Hub，`runner` 只启动 Runner，并用 WSS 连到别处的 Hub。下图按 `local` 画出两侧，远程模式下连线改为网络上的 Hub API。

```mermaid
flowchart TB
    UI["网页与原生终端窗口<br/>观看同一 PTY"]

    subgraph App["local：同一进程"]
        subgraph Hub["Hub"]
            API["HTTP / WSS / SSE"]
            Session["会话、执行权、输入锁"]
            Cp["检查点清单"]
            Mem["记忆与 FTS5"]
        end
        subgraph Run["Runner"]
            Pty["PTY 与进程树监督"]
            Watch["JSONL Watcher"]
            Ad["Agent 适配器"]
            Ws["worktree 与 Git"]
        end
    end

    DB[("SQLite")]
    Blob[("内容寻址目录")]
    Git["Git 远程<br/>refs/agentrepo/..."]

    UI <--> API
    API --> Session
    API --> Cp
    API --> Mem
    Session --> DB
    Cp --> DB
    Mem --> DB
    Cp --> Blob
    Pty --> Ad
    Watch --> Ad
    Ad --> Ws
    Run <--> API
    Ws --> Git
```

Runner 到 SQLite 和 blob 目录没有连线。适配器到记忆没有连线。记忆注入由 Runner 向 Hub 读取后写入 `.agentrepo/memory.md` 或应答 MCP，见 [需求中的记忆](requirements.md#文档与记忆)。

## 模块职责

| 模块 | 职责 | 边界 |
| --- | --- | --- |
| Hub API | 会话与设备目录、执行权、检查点登记、网页事件、blob 上传下载 | 唯一可以写 SQLite 和 blob 目录的一侧 |
| 会话与执行权 | `session_key`、`run_id`、`owner_version`、设备可达性 | 心跳超时只更新可达性 |
| 输入锁 | `client_id` 与 `input_lock_version` | 只在持有执行权的设备上发放 |
| 检查点 | READY 判定、恢复记录 | 不驱动另一台设备的在线握手 |
| 记忆 | 确认状态、FTS5、来源 | 待确认内容不注入 |
| Runner | PTY、进程树、Git 快照、调用 Hub API | 不打开 Hub 的数据库文件 |
| 适配器 | 按 Agent 启动 CLI、定位 JSONL、声明 resume 所需伴随文件 | 不读取记忆库，不解析 `history_base` 分页链 |
| Watcher | 增量读取已完成的 JSONL 行，记录偏移 | 上传前由 Runner 脱敏 |
| 网页 | 仓库、会话、检查点、看板和终端 | 终端字节流经 Hub 转发到当前 Runner |

稳定的 `device_id`、一次进程的 `runtime_id`、一次执行的 `run_id` 和一次 PTY 的 `launch_id` 分开存储。连接归属不代替会话执行权。

## 交互通道

Agent CLI 运行在 Runner 分配的 PTY 上。本机原生终端窗口附着这个 PTY。网页上的终端经 Hub 接到同一个 PTY。两条入口看到的是同一进程的屏幕，不会各自再启动一个 CLI。

Watcher 独立于终端渲染。它读取 Agent 落在磁盘上的原生 JSONL，按完整行推进偏移，供历史查看和检查点打包。终端里的 ANSI 画面不作为历史的权威记录。

控制与状态走浏览器的 REST 和 SSE。SSE 使用事件 ID，Hub 从 SQLite 的事件表补读，不把进程内存当作唯一历史。PTY 的双向字节走 WebSocket：浏览器连 Hub，Hub 转发到持有执行权的 Runner。Runner 不对公网开放 PTY 端口。

设备控制通道是 Runner 主动发起的 WSS，使用 `coder/websocket`。大文件走 [检查点文档中的 HTTP 分片](checkpoint.md#大文件通道)。Codex 或 Claude 的本机协议不暴露为 Hub 的对外入口。

## 数据权威

| 数据 | 权威 | 设备上的副本 |
| --- | --- | --- |
| 已发布的代码快照 | Git 远程上的 `refs/agentrepo/checkpoints/...` 与清单中的 SHA | 恢复出来的 worktree |
| 会话、执行权、输入锁、检查点状态 | Hub SQLite | Runner 为重连缓存的版本号 |
| 原生会话包与附件 | Hub 内容寻址目录中的哈希 | 本机原始 JSONL。上传副本经过脱敏 |
| 已确认记忆 | Hub SQLite | `.agentrepo/memory.md` 是注入结果，可随时重写 |
| 未上传的本地修改 | 源设备工作区 | 失联接管后变为 `refs/agentrepo/orphans/...` |

SQLite 使用 WAL，设置 `busy_timeout`，全文使用 FTS5。同一时刻只有 Hub 进程写这个库。Runner 数量增加不增加数据库写者。

事件和状态变更放在同一个 SQLite 事务中，事件表使用自增序号。WSS 与 SSE 从已确认序号继续。不使用独立的 Outbox 服务或消息队列。流式终端输出可以合并后再落盘；界面上未写入 Hub 的增量，不显示为已同步。

## 执行权与输入锁

执行实例：

```text
PREPARING → RUNNING → STOPPING → STOPPED

RUNNING 在设备不可达时记为 UNKNOWN。版本不变，也不自动变成 STOPPED。
用户 Force Takeover 之后，原执行记为 SUPERSEDED。
```

`UNKNOWN` 不是 `STOPPED`。`SUPERSEDED` 表示版本已经过期，原设备重连后只能收尾，不能继续发布。

输入锁是另一条短状态：空闲，或被某个 `client_id` 持有。规则如下。

M1.0 只有本机，输入锁先在本机的原生窗口和浏览器标签之间生效。M1.5 起，执行权在哪一台设备，输入锁就只发给那一台。

1. 多个客户端可以同时接收 PTY 输出。
2. 只有执行权所在设备可以获得输入锁。其他设备上的网页是观看者。M1.0 的本机就是执行所在的设备。
3. 锁空闲时，该设备上的原生窗口或任一标签页可以获取。
4. 另一客户端抢占时立即成功，`input_lock_version` 加一。原客户端变为观看者，并看到“输入已由另一窗口接管”。
5. 送入 PTY 的输入必须带当前 `input_lock_version`。Runner 丢弃过期输入。
6. 换设备继续要取得新的 `owner_version`。输入锁不能跨设备当成执行权。

`owner_version` 的更新是一条带期望版本的 SQLite 条件更新。事务只包住版本和事件，不包住 Agent 的整个运行过程。数据库里的版本不能杀死旧进程；杀进程由持有旧版本的 Runner 在重连时执行。

## 检查点的发布与订阅

跨设备不再使用一条从“请求交接”走到“目标启动完成”的在线状态机。两个操作各自完成：

| 操作 | 谁发起 | 完成标准 |
| --- | --- | --- |
| 发布 | 当前执行设备 | Git 引用可读取，原生包与偏移在 Hub 中校验通过，状态 READY |
| 订阅并恢复 | 目标设备 | 拿到新的 `owner_version`，worktree 校验通过，并已启动。M1.5 启动方式是原生 resume；M2 起，resume 失败可以改走交接包 |

发布步骤、恢复步骤、Force Takeover 和旧设备重连见 [检查点](checkpoint.md)。代码对象的生成见 [工作区一致性方案](workspace-consistency.md)。

正常换设备时，源设备在线则先停止并确认，再让出版本。源设备不可达时，只有用户明确的 Force Takeover 可以递增版本，并且只能恢复已有的 READY 检查点。

## 同 Agent 恢复

平台 `session_key` 不变。目标设备创建新的 `run_id`，resume 该 Agent 类型原生链上的最新会话，并注入离开期间的补齐说明。补齐说明的字节按交接包的方式保存。

恢复准备和允许启动分开。原生包下载并校验之后才启动 PTY。启动应答丢失时按 `run_id` 查询，不第二次 spawn。

## 跨 Agent 交接

M2 在同一次检查点之上生成 [交接包](checkpoint.md#交接包与补齐说明)。接收方建立自己的 `native_session_id`，链与源 Agent 的链并列。回到源 Agent 时按 [需求中的原生会话链](requirements.md#原生会话链) resume，并用补齐说明覆盖离开期间的检查点与交接包。

源设备可以在发布 READY 之后离线。目标设备不需要和源设备同时在线。

## 进程监督

Runner 用参数数组启动已安装的 CLI，不把用户输入拼进 shell。PTY 上的程序仍使用 Agent 自己的审批和沙箱。

Unix 将 CLI 放在独立进程组。Windows 使用 Job Object，并在关闭最后句柄时终止作业内进程。`CommandContext` 取消只说明向直接子进程发出了取消，不能单独当作整棵进程树已退出。停止证据是监督范围内的进程已经退出。强制结束后，只有在此之前已经 READY 的检查点可以恢复。

原生 Windows 与 WSL 是两种 Runner。Windows 上的 Runner 管理 Windows 上的 CLI，WSL 内的 Runner 管理 WSL 内的 CLI。关闭 `wsl.exe` 包装进程不算 Linux 侧任务已停止。

每个 Run 拥有自己的受管进程树。首版不共享一个跨 Run 的 app-server。

## 安全与隐私

使用者是同一个人，设备是自己的两三台机器，Hub 跑在自己控制的环境里。不按互相不信任的租户来划分权限。

要保护的内容是源代码、未提交修改、写进对话的秘密，以及设备上的 Git 与 Agent 登录。登录凭据和模型 API Key 不上传。

| 情况 | 处理 |
| --- | --- |
| Hub 磁盘或备份被读到 | 上传前脱敏。若开启端到端加密，对话、附件和记忆正文是密文，密钥只在配对设备上 |
| 对话里出现密钥 | 扫描私钥块、常见令牌、`.env` 式赋值和 Authorization 头，替换上传副本。本机原始 JSONL 不改 |
| 快照带上 `.env` 或依赖目录 | 排除清单生效后才生成 stash 对象 |
| 旧设备在接管后继续写 | 过期 `owner_version` 不能发布；重连后终止残留进程，改动进入孤立引用 |
| 过期标签页继续输入 | `input_lock_version` 不匹配则丢弃 |
| 仓库内容不可信 | 仍由 Agent 自己的审批与沙箱处理。平台不提供关闭这些开关的路径 |

端到端加密默认关闭，以便 Hub 上的 FTS5 索引已确认记忆。开启之后，记忆正文不再进入 FTS5，检索在持有密钥的 Runner 上完成。检查点状态、哈希、`session_key` 和偏移保持明文，否则无法列出可恢复点。加密在脱敏之后进行。

浏览器会话使用 HttpOnly cookie。设备使用短期、可撤销的配对凭据。日志使用 `log/slog`，关联 `session_key`、`run_id` 和 `checkpoint_id`。诊断日志不复制对话正文和凭据。

## 建议工程结构

M1.5 起按这个边界实现。M1.0 已交付的本机能力向同一程序收敛，而不是长期保留另一套只认 cwd 的服务。

```text
cmd/agentrepo/          local、hub、runner 三种模式的入口
internal/hub/           HTTP、WSS、SSE、执行权与检查点登记
internal/runner/        PTY、进程监督、Git、Hub API 客户端
internal/domain/        会话、Run、原生链、检查点状态
internal/protocol/      Go 消息结构；需要时生成网页端类型
internal/agent/         Claude 与 Codex 的 PTY 适配和 JSONL 定位
internal/storage/       SQLite 与内容寻址目录
web/                    React / TypeScript / Vite
docs/                   需求、设计与调研
```

协议至少携带 `protocol_version`、`message_id`、`session_key`、`run_id`、`owner_version`，输入帧再带 `input_lock_version` 和 `launch_id`。具体路由在实现时按这些字段展开。
