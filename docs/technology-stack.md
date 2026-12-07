# 技术栈与整体架构

采用轻量基线：**Go 单二进制、React 网页、SQLite、内容寻址文件目录和系统 Git**。面向单用户、少量设备，由一个 Hub 集中管理数据。

## 整体架构

```mermaid
flowchart LR
    Web["网页：React + xterm.js"] <-->|REST / SSE / WebSocket| Hub["Hub：目录、执行权、输入锁、检查点、记忆"]
    Native["本机原生终端窗口"] <-->|输入与输出| Runner["Runner：PTY、进程监督、Git、上传与恢复"]
    Runner <-->|WSS 控制 / HTTP 文件传输| Hub
    Runner <-->|共享 PTY| Agent["Codex / Claude CLI"]
    Agent -->|原生 JSONL| Watcher["Watcher：增量读取完整行"]
    Watcher --> Runner
    Hub --> DB[("SQLite：元数据与索引")]
    Hub --> Blob[("内容目录：原生包与附件")]
    Runner <-->|Git 快照与隐藏引用| Remote["Git 远程仓库"]
```

网页与原生窗口连接同一个 Agent 进程。Watcher 读取原生历史，终端画面不作为持久历史来源。Runner 通过 Hub API 访问中心数据。

## 核心技术

| 部分 | 选择 | 职责 |
| --- | --- | --- |
| 主语言 | Go 1.27（`go.mod` 声明 1.27.4；发布构建的固定工具链见 `scripts/release/toolchain.json`）、Go Modules | 同一程序提供 Hub 与 Runner |
| 网页 | React 19、TypeScript strict、Vite | 仓库、会话、检查点与交接入口；构建产物内嵌到二进制 |
| 网页终端 | xterm.js | 渲染终端画面、接收键盘输入 |
| Hub 服务 | net/http（Go 1.22+ 路由模式）、coder/websocket | HTTP API、SSE 事件、设备连接与终端代理 |
| 设备执行 | PTY、Agent 适配器、JSONL Watcher | 调用原生 CLI、定位历史、打包与恢复 |
| 进程监督 | aymanbagabas/go-pty；Windows：ConPTY + Job Object；Linux：user/PID namespace | 按系统管理终端与受管进程树 |
| 数据库 | SQLite WAL、modernc.org/sqlite（纯 Go） | 事务元数据与事件序号；嵌入 SQL 迁移 |
| 内容存储 | Hub 本地目录、SHA-256 内容寻址 | 原生会话包和附件，支持分片传输与校验 |
| 代码状态 | 系统 Git CLI、临时索引影子提交、隐藏引用、worktree | 保存代码现场，在独立工作区恢复 |
| 协议契约 | Go 结构体，手工同步到 TypeScript（如 `web/src/protocol.ts`） | 统一消息定义，并在入口做严格解析 |
| 测试与日志 | go test、httptest、race detector、`node --test`、Playwright、log/slog | 契约、状态、真实 SQLite 集成与网页验证 |
| 网页构建 | npm、Vite | Node.js 只用于网页构建；Agent 自身的运行依赖另行满足 |

## 运行方式

同一个二进制提供以下运行模式，共用领域模型和协议；另有 `verify`、`backup`、`restore`、`migrate`、`runner-stop`、`code-reclaim` 维护命令。

| 模式 | 包含内容 | 使用场景 |
| --- | --- | --- |
| local | Hub + 本机 Runner + 网页 | 单机使用，默认只监听本机回环地址 |
| hub | Hub + 网页 | 一台常开设备作为数据中心 |
| runner | 本机执行与同步 | 其他设备主动连接 Hub |

WSL 是独立执行环境：Windows Runner 只监督 Windows 侧 Agent，WSL 内的 Agent 由 WSL 内的 Runner 监督；关闭 `wsl.exe` 或 `.cmd`/`.bat` 包装进程不能证明内部进程树已停止。Windows 原生与 WSL 能力分别申报。

local 内部通过进程内 Hub API 调用；跨设备时使用网络 API。多设备访问由 Hub 汇总，SQLite 文件仅由 Hub 在本机打开。对外连接通过用户已有的 HTTPS / WSS 反代或 Tailscale 环境接入。

## 通信与数据归属

| 通道 | 用途 |
| --- | --- |
| 浏览器 REST / SSE | 提交操作、查询状态、按事件序号补读 |
| 浏览器 WebSocket → Hub → Runner | 双向转发 PTY 字节 |
| Runner 主动 WSS → Hub | 控制命令、状态与历史增量 |
| Runner HTTP → Hub | 原生包、附件的分片上传与下载 |

| 数据 | 保存位置 |
| --- | --- |
| 会话、执行权、输入锁、事件、检查点清单 | Hub SQLite |
| 原生会话包、附件、实际交接包 | Hub 内容寻址目录 |
| 代码检查点 | Git 远程的 refs/agentrepo/checkpoints/ 隐藏引用 |
| 未上传修改、原始 JSONL、Agent / Git 凭据 | 执行设备本机 |

状态和事件在同一数据库事务中提交，消费端按消息标识去重。执行权与输入权分别管理；备份同时覆盖数据库、内容目录和保留期内的 Git 引用。上传副本脱敏，原生文件保留在设备侧。

具体任务与验收见[需求待办](requirements.md)，发布顺序见[里程碑](milestones.md)。外部方案调研已[归档](archive/research/agent-integration.md)。
