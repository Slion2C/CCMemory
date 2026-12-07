# 目录结构

说明仓库各目录和 Go 包的职责，以及运行时数据目录的布局。包之间允许和禁止的依赖由 `internal/architecture/tests_test.go` 强制检查，新增 import 前先看该测试。

本文描述**当前**目录。目标模块结构（能力模块与读写分离）见 [module-architecture.md](module-architecture.md)；Phase A 的 app 拆分记录见[归档](archive/app-orchestration.md)。

## 顶层

```text
AgentRepo/
├── cmd/agentrepo/      程序入口：解析子命令与参数，或进入内部终端 Worker
├── internal/           全部后端代码（见下文）
├── web/                React 前端；构建产物 web/dist 随仓库提交并嵌入二进制
├── docs/               产品、架构、ADR 与调研文档
├── deploy/             部署样例：Linux systemd 单元、macOS launchd、Runner 配置示例
├── scripts/            开发与运维脚本（见下文）
├── tests/              跨进程测试夹具：容器 E2E 与 Runner 集成的 fake Agent
├── Makefile            构建、测试、格式化入口，`make` 列出全部目标
├── AGENTS.md           AI Agent 工作约定（CLAUDE.md 引用它）
├── PRODUCT.md          当前产品边界
├── DESIGN.md           界面设计规则与色彩、字体、间距
├── bin/                本地构建产物（不提交）
└── work/               测试与探针的临时产物，如 e2e 二进制、Playwright 结果（不提交）
```

`scripts/` 按用途分组：`ensure-tests-entry.sh` 补齐或检查 `tests_test.go`；`container-e2e.mjs` 驱动宿主机 Hub + 双容器 Runner；`deployment/` 放 `backup-hub.sh`、Tailscale 控制面代理（`tsproxy`）与本地安装脚本；`release/` 是隔离发布构建；`runner/` 是 Windows/POSIX 的 `runnerctl`；`recovery-probes/` 保存原生恢复探针脚本与证据。

## 后端 `internal/`

按分层组织。核心业务层只定义接口和规则，不接触数据库、网络或具体 Agent；外层实现这些接口，由 `app` 统一组装。

```text
internal/
├── app/                  唯一的组装根：按 local / hub / runner / verify 模式装配存储、适配器与传输层
├── hubctl/               Local 模式启动并监管 Hub 子进程（本机「启动 Hub」入口）
├── kernel/               共享值类型：Session、Root、仓库/历史/警告类型
├── kernel/history/       协议历史链原语：Head、EmptyHead、ValidHash、Advance
│
├── sessions/             会话目录、历史、管理属性、仓库身份与授权别名匹配、归组与告警；平台会话执行权状态机
│   ├── lineage/          ADR-0003 协议框架：lineage/copy、runtime、写租约、历史链、启动/停止/分叉；统一执行事实；不含 Handoff 实体，旧 API 通过投影兼容；纯决策见 [lineage-decision.md](design/lineage-decision.md)
│   └── redact/           Runner 上传历史前对内存中的消息和标题做凭据脱敏
├── workspace/            项目与工作区目录类型、稳定身份与纯规则；事务仍由 lineage 持有
├── catalog/              会话目录、历史分页、属性与遗留注释导入；类型仍由 sessions 提供
├── access/               仓库、项目、会话的授权决策；content/devices/httpapi 直接调用
├── execution/            legacy execution/handoff 状态机与读写适配；兼容窗口内的独立模块
│   └── projection/       ExecutionView 读投影：只读 lineage 事实与操作 journal
├── auth/                 管理员口令、浏览器会话与访问令牌、仓库访问范围
├── devices/              设备配对码（arp_）、设备令牌（ard_）、撤销与设备工作区快照
├── content/              内容寻址对象：分片上传、哈希校验、发布与引用
├── agentstate/           原生状态引擎：导出 → 计划 → 暂存 → 应用，清单与版本、认证探针
├── terminal/             启动登记、会话互斥锁、启动状态；按平台打开 Worker
│   ├── worker/           内部 Worker 进程：单一 PTY、输出回放与输入权裁决；网页代理在 httpapi
│   └── internal/records/ Manager / Worker 共用的落盘记录、原子占位与会话锁
├── runner/               设备端客户端：配对、控制连接、能力上报、工作区同步
│
├── runnerengine/         设备侧编排：Source、Process、ProtocolRunner、Hub start、live sync、恢复与 runner-stop
├── codecheckpoint/       代码检查点包：Git worktree 的纳入/排除规则、提交、清单与按收据合并；纯逻辑，不含 HTTP
├── checkpointengine/     设备端 Checkpoint 生命周期：采集、发布、恢复、退役、回收
├── live/                 投影/增量/基线/预算规划、依赖闭包与诊断；不持有 Runner 生命周期
├── handoff/              跨 Agent 交接纯状态机、失败码/重试计划、摘要结构与注入消息；不接触存储与 Agent
├── handoffhub/           Hub 侧交接用例：管理员动作、设备阶段上报、摘要 CAS 与目标谱系/绑定端口
├── handoffengine/        设备侧交接编排：预检、停止、本地切点、摘要运行与目标创建；能力全部由 app 注入
├── handoffadapter/       设备侧 Agent 适配：共享摘要/目标创建管线、per-Agent native seam、cut/receipt 与 registry
├── agentcatalog/         Agent 身份、配置、adapter、probe 与 handoff 工厂的唯一目录
├── promptattachments/    Hub 网页上传的提示图片存储（随会话消息投递，不进入历史正文）
│
├── agents/               显式适配器工厂（Transcripts、StateEngine），由 app 选择并注入
│   ├── claude/           Claude Code 原生记录解析、目录布局、状态导出与 cwd 重写
│   ├── codex/            Codex rollout 解析、history_base 链、状态导出与偏移重写
│   │   └── appserver/    app-server 客户端：能力探测、目标 thread 创建与 resume 可恢复性验证
│   ├── opencode/         OpenCode 只读发现与派生日志（不写原生文件）
│   ├── agy/              Antigravity CLI 的不透明原生包与流式协议
│   ├── pi/               Pi 原生目录、会话格式与状态导出
│   ├── grok/             Grok CLI 的原生记录、重写与状态导出
│   ├── command/          定位 Agent 真实可执行入口（处理 Windows 上的 npm 包装器）
│   ├── internal/transcript/ 各适配器共用的 JSONL 扫描与文本提取
│   └── statetest/        仅含测试：多个 Agent 共用的原生状态导出/恢复集成回归
│
├── storage/
│   ├── sqlite/           SQLite 持久化：会话快照、属性、认证、设备、内容对象元数据与引用、历史游标/消息和 Hub 事件；migrations/ 内嵌且只向前（历史同步为 0007）
│   ├── sessionfs/        从本机原生目录读取会话与历史；只读导入旧版 metadata.json
│   ├── contentfs/        数据目录下的对象、上传分片与临时文件
│   ├── gitmeta/          只读探测 Git 元数据与本地路径，调用 sessions 的仓库身份规则
│   ├── gitworktree/      Local 模式本机 Git 工作树：列举、提交图、创建与删除
│   └── gitcheckpoint/    采集代码、推送和校验隐藏引用、按收据合并代码、安全撤销与创建 worktree
│
├── transport/
│   ├── httpapi/          HTTP / WebSocket 服务：会话、认证、设备、内容与终端接口；/api/events 提供授权后的历史 SSE
│   └── hubclient/        Runner 调用 Hub 的 HTTP / WebSocket 客户端
│
├── protocol/
│   ├── hub/              Hub 与 Runner 之间的控制帧和配对消息
│   ├── live/             Hub 与 Runner 共用的 live kind, schema, fence, cursor 与 dependency
│   ├── hook/             Agent 进程级 Hook 的上报帧（launch 作用域，对应 claude hook）
│   └── terminal/         网页终端 WebSocket 帧协议（前端 web/src/protocol.ts 与之对应）
│
├── platform/
│   ├── agenttext/        Agent 原生文本规则（行切分、消息文本归一），供适配器共用
│   ├── atomicfile/       原子写文件
│   ├── datalock/         数据目录进程锁（server.lock）
│   ├── dirpicker/        调用宿主原生目录选择器（Local/Hub 的「选择目录」）
│   ├── fileidentity/     文件身份（设备号/inode 等价物），用于「同一文件」判定
│   ├── pathidentity/     路径比较与规范化规则（大小写、分隔符、UNC）
│   ├── processjob/       受管进程树（Windows Job / Linux PID namespace）创建、终止与归零核验
│   ├── proxysplit/       把 Windows 代理客户端配置为仅对 Tailscale 目标生效
│   ├── safefs/           文件冻结、有界读取、哈希、路径包含与明文路径规则
│   └── tailnet/          进程内嵌 Tailscale 节点（`--tailnet`），见 design/tailnet-embedding.md
│
├── architecture/         只有测试：检查包依赖规则与循环依赖
└── testsupport/          测试夹具；生产代码不得引用
    └── legacyjson/       旧版 metadata.json 格式，用于兼容性测试
```

`internal/sessions` 现在保留兼容别名与仓库身份规则；目标模块划分见 [module-architecture.md](module-architecture.md)。

依赖规则要点：

- 核心层（`sessions`、`auth`、`devices`、`content`、`agentstate`、`terminal`、`runner`）不得引用 `app`、`transport`、`storage`、`terminal/worker`、`agents`（`agents/command` 除外），也不得直接使用 `database/sql`、`net/http`、WebSocket 或 SQLite。
- Orchestration（`runnerengine`、`checkpointengine`）是设备侧工作流，可以引用 core、agents、storage 与 transport；只有 `app` 可以引用它们，且它们不得互相 import。规则由 `architecture/tests_test.go` 强制，目标职责见 [module-architecture.md](module-architecture.md)。
- `storage` 不引用 `transport` 和 `agents`；`transport` 不引用 `storage`，所需能力由 `app` 注入。
- `protocol`、`platform` 只放通信格式和底层工具，不引用 `app`、`transport`、`storage`。
- 平台差异代码使用 `*_windows.go` / `*_other.go` 成对文件。
- 每个含测试的包都保留 `tests_test.go`，用 `make tests-entry` 补齐，`make tests-entry-check` 检查是否存在。脚本生成的是 `package` 骨架；`architecture/tests_test.go` 同时承载依赖检查。

### 双 Runner 集成测试

这套测试留在 `internal/app`，通过真实组装入口运行 Hub/Runner，只替换 Agent 可执行文件。文件使用 `runnerintegration` build tag；入口只登记场景和执行顺序，场景不承担公共环境搭建。

| 文件（`internal/app/` 下） | 职责 |
| --- | --- |
| `runner_integration_test.go` | 唯一入口、场景名称和顺序；Worker/fake 二进制只编译一次 |
| `runner_integration_lifecycle_test.go` | 配对、监听、启动停止、恢复、跨 Agent 交接 |
| `runner_integration_ownership_test.go` | 维护归属、重连、原维护端分叉、两种租约下的分歧 |
| `runner_integration_recovery_test.go` | 准备失败、停止尾部、检查点覆盖、激活 ACK 丢失 |
| `runner_integration_resilience_test.go` | 离线停止、迟到证据、Hub 断连、输入期间崩溃 |
| `runner_integration_fixture_test.go` | 隔离环境、进程生命周期、API/终端操作与公共断言 |
| `runner_integration_faults_test.go` | HTTP 故障代理：提交前阻塞、提交后丢 ACK、断网 |

fake CLI 位于 `tests/runner-integration/fake-agent/`。新增行为放入相应场景文件并在唯一入口登记，子场景按行为命名，不使用递增编号；仅一个场景使用的步骤留在场景内。细粒度协议规则仍放在 `sessions/lineage`，SQLite 持久化行为放在 `storage/sqlite`。

运行全套使用 `make test-runner-integration`。例如只检查崩溃后的输入归属：

```sh
go test -tags=runnerintegration -count=1 -timeout=5m ./internal/app -run '^TestRunnerIntegration$/^input_crash$'
```

### 宿主机 Hub 与双容器 Runner 测试

`make e2e-containers`（或 `node scripts/container-e2e.mjs test|up|logs|down`）在宿主机运行 Hub、在两个 Linux 容器运行 Runner，端口 17433（`E2E_PORT`）；`E2E_RUN` 决定隔离的项目与数据目录，每次需要新值。需要 Go、Node、`web/node_modules`、Chrome（`PLAYWRIGHT_CHANNEL`）与 Docker Desktop 的 Linux 引擎。结果保留在 `work/container-e2e/<E2E_RUN>/`，不自动删除数据库或卷。

它走真实的 Hub HTTP、控制连接、浏览器 WebSocket、Worker/PTY、SQLite、CAS 与原生恢复链路，Agent 是写 Claude JSONL 的假程序，不代表真实 Codex/Claude 登录、续聊或原生占用识别已验证。

Linux 进程树监督回归：在允许 namespace 的容器里设 `AGENTREPO_TEST_PID_NAMESPACE=1` 运行 `go test ./internal/platform/processjob`，覆盖强制停止、自然退出与脱离进程组的后代。

## 前端 `web/`

```text
web/
├── src/
│   ├── main.tsx / App.tsx       入口与顶层布局：Local 与 Hub 两套界面在同一外壳内切换
│   ├── Hub*.tsx                 Hub 工作区：侧栏、会话详情/列表/历史、对话、检查点、项目看板、启动面板
│   ├── Hub*.ts / usePendingHubMessages.ts  Hub 状态模型：草稿、待发消息、失败、附件、工作区、导航
│   ├── Session*.tsx / SearchBox.tsx  Local 会话目录：按仓库身份分组、搜索与单项操作
│   ├── ChatView.tsx / ChatComposer.tsx  结构化对话渲染与输入回写
│   ├── LiveTerminal.tsx / terminalSizing.ts  xterm.js 网页终端与尺寸协商（默认只读，显式开启输入）
│   ├── HistoryView.tsx / FoldableText.tsx   分页历史阅读
│   ├── *Dialog.tsx / DeviceDrawer.tsx / TokenDrawer.tsx  登录、新建会话、设备与访问令牌管理
│   ├── CheckpointBranches.tsx / ProjectWorkspaces.tsx / LocalWorktrees.tsx  检查点分支与工作区
│   ├── HandoffPanel.tsx / RuntimeReplacement*.tsx  跨 Agent 交接与运行替换
│   ├── api.ts / privateRequests.ts   HTTP 客户端与需要鉴权的请求封装
│   ├── protocol.ts                   终端帧协议（对应 internal/protocol/terminal）
│   ├── localSessionGroups.ts / liveRefresh.ts / launches.ts / authView.ts  与组件无关的状态与刷新逻辑
│   ├── *.test.ts                     与同目录模块配对的单元测试（`npm test`，node --test）
│   └── styles/                       样式表：tokens、base、local、hub、dialogs、terminal
├── tests/                            Playwright 端到端测试；helpers.ts 负责编译、隔离工作区与启动服务
├── dist/                             构建产物，随仓库提交，由 embed.go 嵌入二进制
└── embed.go                          Go 包 agentrepo/web
```

e2e 测试使用合成的原生记录和 PTY 回显程序，不调用真实 Agent 或模型。

## 文档 `docs/`

文档目录见 [README](../README.md#文档目录)；功能设计索引见 [design/README.md](design/README.md)，决策记录索引见 [adr/README.md](adr/README.md)，已被取代的过程记录见 [archive/README.md](archive/README.md)。

## 运行时数据目录

`--data-dir` 默认为 `~/.agentrepo`，各模式按需使用以下布局。`local`、`hub`、`verify` 先获取 `server.lock` 再打开 SQLite，退出前先结束接入与后台任务，再关闭数据库、释放锁；Runner 同样获取该锁，保存设备身份与持久启动凭据，不打开 SQLite。

```text
<data-dir>/
├── server.lock             local / hub / verify 共用的数据目录进程锁
├── hub/
│   ├── agentrepo.db        SQLite 元数据（local 模式也使用）
│   ├── objects/<sha256 前两位>/<sha256>   内容寻址对象
│   ├── handoff-summaries/<sha256 前两位>/<sha256>  跨 Agent 交接摘要正文 CAS（与 blob CAS 分离）
│   └── uploads/            进行中的分片上传
├── handoff-cuts/<handoffId>-<attempt>/   源设备本地原生快照：cut.json、manifest.json 与 objects/；不上传 Hub
├── handoff-summary/home-*/               隔离摘要运行的临时 Agent home（Claude/Codex），每次运行结束删除
├── handoff-targets/<handoffId>-<attempt>.json  目标创建不可逆操作的本地回执，防止上报丢失后重复创建原生会话
├── derived/<agent>/<home-hash>/            非 JSONL 原生存储（如共享数据库）的派生只读 JSONL 日志缓存，可由原生存储重建
├── launches/
│   ├── <id>.json           启动登记与 Worker 启动参数
│   ├── <id>.state          Worker 写入的运行状态
│   ├── <id>.endpoint       Worker 的本机通信端点
│   ├── <session-key>.reserve  Manager 的原子启动占位
│   └── <session-key>.lock     Worker 持有的会话锁
├── logs/<id>.log           Worker 日志
├── runner/device.json      Runner 的设备身份与令牌
├── runner/runs/<sha256(run_id)>.json   旧版启动凭据，保留用于兼容
├── runner/protocol-runs/<digest>.json 新协议启动消费与停止证据；重启不重放启动
├── runner/listening.json             候选监听选择
├── runner/workspaces/<lineageId>/    Hub 会话自动创建的工作目录
├── runner/stopped-runtime.json        正常退出记录，用于先重放旧证据再更换 generation
├── runner/checkpoint-objects/<sha256> 原生检查点采集与补传使用的本地对象
├── runner/checkpoint-uploads/         等待 Hub 确认的冻结检查点收据
├── runner/repositories/<lineageId>/   自动创建并持续复用的会话 Git 工作区
├── runner/worktrees/<run-hash>/       旧版本保留的隔离 Git worktree
├── runner/project-worktrees/<lineage>/<run>/ 用户显式创建并绑定的 Git worktree（不自动删除）
├── runner/project-worktrees/<lineage>/<run>.agentrepo-create.json worktree 创建意图收据
├── runner/integrations/<run>.json     合并前信息、尝试结果、撤销归属指纹；重试不重复合并
├── runner/homes/<lineageId>/<agent>/  会话固定原生 home，后续恢复覆盖对应文件
└── metadata.json           旧版管理属性文件，只读导入，不会被改写
```

用户原生会话留在 `--codex-home` / `--claude-home` 指定的目录；Runner 另在每个规范化 home 的 `.agentrepo-runner/server.lock` 持有观察互斥锁。恢复引擎在调用方指定目录（默认系统临时目录）创建 `agentstate-stage-*` 暂存区，再按计划写入目标 Agent home。这些临时暂存区不属于上述固定数据目录布局；Runner 的最终恢复目标则位于 `runner/homes/`。

## Hub 会话补充

Hub 会话就是 lineage，不另存元数据、历史或运行权。`internal/sessions/lineage/sessions.go` 在协议事务里完成会话列表、候选选择、pending Run 启动意图、停止与分叉；`storage/sqlite/listening.go` 用 `protocol_listening` 保存候选与监听关系。`internal/transport/httpapi/hub_sessions.go` 提供 Hub 会话接口，`internal/runnerengine/hub_runner.go` 负责 Runner 侧的候选上报与启动准备。Runner 运行目录新增 `runner/listening.json`、`runner/workspaces/<lineageId>` 和 `runner/homes/<lineageId>/<agent>`；本地登录配置只由目标 Runner 复用，不进入恢复包。接口和验证边界见 `docs/design/hub-sessions.md`。
