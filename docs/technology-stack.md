# 技术栈选择

状态：推荐技术基线，尚未实施。资料核对日期：2026-10-28。

本次只进行选型和文档更新，没有安装项目依赖、调用模型或验证跨设备恢复。产品约束以[需求](requirements.md)为准，实施顺序以[里程碑](milestones.md)为准。

## 选型结论

结合维护者熟悉 Go 的前提，建议采用 **Go 控制服务与 Runner、React / TypeScript 网页端、PostgreSQL 元数据、服务器持久磁盘保存会话内容、Git CLI 管理代码检查点**。维护主语言优先于前后端使用同一种语言，Agent 接入通过语言无关协议完成。

首版部署为一个控制服务、一个数据库和各设备上的 Runner。优先交付个人使用、两台设备的完整接力链路；服务端模块先共同部署，不拆微服务。

| 层次 | 推荐选择 | 使用阶段 | 选择原因 |
| --- | --- | --- | --- |
| 语言与运行时 | Go 1.27 系列；网页端 TypeScript strict | M1 | 控制服务和 Runner 采用熟悉的主语言，前端独立构建 |
| 工程管理 | Go Modules；web 内使用 pnpm | M1 | 单仓管理 Go 后端与前端，协议通过生成和契约测试共享 |
| 网页端 | React 19、Vite、React Router、TanStack Query | M1 | 浏览器访问多设备会话；首版无需独立桌面壳 |
| 控制服务 | net/http + chi v5、模块化单体 | M1 | 保留标准 HTTP handler、中间件和流式响应模型 |
| 协议模型 | REST 使用 OpenAPI 3.0；设备事件使用版本化 JSON Schema | M1 | Go 与 TypeScript 分别生成或验证类型，契约独立于实现语言 |
| 元数据库 | PostgreSQL 18 | M1 | 会话运行权、执行记录、消息和检查点关联采用事务存储 |
| 数据访问 | pgx v5、sqlc、goose SQL 迁移 | M1 | 手写 SQL 与事务，生成类型安全查询接口 |
| 会话文件 | 本地持久目录、不可变内容块、SHA-256、BlobStore 接口 | M1 | 原生快照、对话和附件先存服务器磁盘，后续可替换对象存储 |
| 设备通信 | Runner 主动建立 WSS；使用 coder/websocket | M1 | 设备无需开放入站端口，双向传递控制命令和事件 |
| 浏览器通信 | REST 命令 + SSE 事件流 | M1 | 输入与状态订阅分离，支持基于事件游标的补读 |
| 本机执行 | os/exec、独立 ProcessSupervisor 契约 | M1 | 调用已安装 Agent，按操作系统实现进程树监督 |
| Agent 接入 | Codex app-server stdio 技术验证；Claude 结构化 CLI 候选 | M1 验证 | 使用原生协议，接入稳定性与认证边界单独设门槛 |
| Git 操作 | 系统 Git CLI、独立 worktree、会话分支 | M1 检查，M2 扩展 | 与原生 Git 行为一致，复用现有凭据和托管平台 |
| 协作任务 | PostgreSQL 命令表、Outbox、幂等执行 | M1 基础，M4a 扩展 | 状态与待发送命令共同提交，先不增加消息中间件 |
| 文档与知识 | Markdown 解析、来源索引；M4b 评估 pgvector | M4b | 延后向量模型选择，先验证检索质量与来源追踪 |
| 测试与日志 | go test、httptest、log/slog；前端 Vitest / Playwright | M1 | Go 业务与协议测试、前端和端到端测试分别验证 |
| 部署 | Linux 控制服务器、Docker Compose、Caddy、持久卷 | M1 | 明确服务边界、HTTPS 入口与备份对象 |

表中是推荐而非已通过的兼容矩阵。具体包版本、镜像 digest、Agent 版本在初始化时锁定；不在文档阶段假设任意最新版本可以组合使用。

## 版本与依据

Go 官方发布记录包含 1.27 系列；建议初始化时锁定该系列经验证的维护版本，并随官方支持周期更新。本机只读 `go version` 为 `go1.25.7 windows/amd64`，不代表已具备推荐工具链；本次没有升级环境或执行应用构建。[Go 发布记录与支持政策](https://go.dev/doc/devel/release)

Node.js 24 LTS 只作为网页构建及可选 SDK 桥接的基线，不再作为控制服务或 Go Runner 的运行前提。Agent 工具自身可能有其他依赖，需要独立探测。[Node.js 发布状态](https://nodejs.org/en/about/previous-releases)、[Vite 环境要求](https://vite.dev/guide/)

PostgreSQL 18 在官方支持范围内，部署时采用该主版本经验证的维护版本。只确定主版本方向，具体小版本和备份工具在部署前复核。[PostgreSQL 版本政策](https://www.postgresql.org/support/versioning/)

chi 兼容 net/http，适合组织路由和中间件。REST 以 OpenAPI 3.0 为源，评估 oapi-codegen 生成 Go 类型与接口、openapi-typescript 生成网页类型；输入验证中间件和错误模型仍需实现。设备事件独立使用 JSON Schema，校验两端是否接受相同协议样本，不能把静态类型当作运行时校验。[net/http](https://pkg.go.dev/net/http)、[chi](https://github.com/go-chi/chi)、[oapi-codegen](https://github.com/oapi-codegen/oapi-codegen)、[openapi-typescript](https://openapi-ts.dev/introduction)

## 主要取舍

### 主语言与 Agent SDK

| 路线 | 优点 | 代价与适用条件 | 本次结论 |
| --- | --- | --- | --- |
| Go 控制服务 + Go Runner | 符合维护者经验，设备端可交付编译后的程序，协议与监督集中在 Go | 需要实现 Agent JSON 协议，前后端契约用生成和测试维护 | 本次首选 |
| Go 主体 + 可选 TS SDK 桥接 | 仅对确需官方 TS SDK 的能力增加小型子进程 | 增加桥接协议、Node 依赖和子进程监督 | 验证 CLI 路线确实不足后再引入 |
| 全 TypeScript | 可直接复用 TS SDK 和共享类型 | 主体业务与维护语言偏好不符，设备端增加 Node 前提 | 保留为对比，不再作为主方案 |

这不是语言性能排名。当前首要复杂度是原生会话可恢复、跨设备独占和命令幂等，不预设服务端吞吐量不足。Codex JSON-RPC / JSONL 与 Claude 结构化 CLI 均可由 Go 读写，不要求把整套 Runner 改成 TypeScript。官方 TS SDK 特有能力单独评估，保持 AgentAdapter / ProcessSupervisor 边界。

### PostgreSQL 与 SQLite

SQLite 可以满足单进程、低写入负载的 M1，并不是两台设备就必须使用 PostgreSQL。本次仍推荐 PostgreSQL，是因为平台计划长期承载执行权事务、协作消息、后台任务与知识记录，愿意承担一个常驻数据库服务的部署成本，减少后续迁移。

SQLite 的定位与客户端/服务器数据库不同，选择需要结合实际写入和部署形态，而非只按设备数判断。[SQLite 官方适用场景](https://sqlite.org/whentouse.html)

pgx 提供 PostgreSQL 驱动与事务，sqlc 从 SQL 生成 Go 查询接口，goose 负责 SQL 迁移。关键执行权更新使用明确 SQL、预期版本和短事务；迁移独立执行，不让多个服务副本在启动时同时修改 schema。生成代码不替代 SQL 审查和集成测试。[pgx](https://pkg.go.dev/github.com/jackc/pgx/v5)、[sqlc](https://sqlc.dev/)、[goose](https://github.com/pressly/goose)

### 网页端与桌面端

首版使用 React SPA，由控制服务或同源反向代理提供静态资源；路由和服务端状态缓存分别交给 React Router、TanStack Query。SSR、应用商店分发和原生桌面壳不属于 M1 必需能力。

React 官方允许在约束适合时从构建工具搭建应用，但路由和数据层需要自行选择；Vite 提供 React TypeScript 模板。本项目明确补齐路由、缓存、加载状态和重连处理，而不是将 Vite 当成完整应用框架。[React 应用构建说明](https://react.dev/learn/build-a-react-app-from-scratch)、[Vite](https://vite.dev/guide/)、[TanStack Query](https://tanstack.com/query/latest/docs/framework/react/overview)

## Agent 接入是前置验证项

Codex 官方 app-server 提供 stdio JSONL、thread / turn 与审批事件，适合作为首个技术验证对象。但当前官方页面将 app-server command 和 WebSocket transport 标为 experimental / 不支持生产工作负载；选择 stdio 不能据此宣称整个 app-server 已具备生产稳定性。先固定版本验证，不直接承诺生产交付。[OpenAI 官方 app-server 文档](https://learn.chatgpt.com/docs/app-server)

Claude Code 优先由 Go 调用本机 CLI 的结构化输入输出与 resume。官方 SessionStore 属于 SDK 路径；若原生文件恢复不能满足要求，再评估 TS SDK 桥接，而不是假设 Go CLI 适配器天然具备该接口。个人在自己的设备使用现有认证，与向第三方用户提供产品化登录是两种场景；不能默认 SDK 或包装器可以向所有用户复用个人订阅。详细官方依据、认证差异和本机只读核对结果见[Agent 接入研究](research/agent-integration.md)。

所有适配器至少需要声明 start、resume、interrupt、stop、stream events、approval、snapshot、restore 的支持状态。参数和文件格式以固定 Agent 版本为准；协议支持 resume 不等于跨设备恢复已经通过测试。

首接建议：开发验证先接 Codex stdio，Claude 作为另一条原生恢复候选。M1 实施门槛是至少一个 Agent 在选定系统组合上通过完整恢复及停止验证；如果实验接口或认证条件不能接受，应重选接入路径或明确收窄预览版范围。

## Runner 与跨平台边界

Runner 作为用户设备上的常驻进程运行。首版先验证 Windows → Windows；控制服务建议部署 Linux。Linux Runner、Windows 与 Linux 互迁分别建立兼容矩阵，macOS 在有设备验证后再声明支持。

平台内启动的进程采用明确 executable 与参数数组，不通过拼接用户输入构造 shell 命令。交互终端和 PTY 延后，优先使用结构化协议；不能为了简化交互而关闭 Agent 自身的审批或沙箱。

ProcessSupervisor 基于 os/exec 管理启动、管道、退出与停止证据。CommandContext 取消或父进程退出不能单独证明整个进程树停止；Windows Job Object 与 Linux 进程组分别实现、专项验证。原生 Windows 与 WSL 是两种执行环境，不静默切换。若引入 TS SDK 桥接，其子进程也在同一监督范围内。[os/exec](https://pkg.go.dev/os/exec)

Runner 的本地状态先用按 Run 隔离的原子元数据文件和追加事件日志，记录 Run ID、启动状态、执行权版本、命令序号和上传游标。需处理不完整日志尾部及崩溃恢复。启动是否成功未知时先核查，不依据丢失 ACK 重新 spawn；无法确认旧进程停止则阻止新执行。具体实现证据见[接入研究](research/agent-integration.md)。

## 通信与可靠消息

设备到平台采用主动 WSS，Go 两端使用 coder/websocket，明确心跳、读写大小限制、超时与重连策略。平台自定义的设备协议独立于 Codex app-server；后者仅作为 Runner 的本机子进程协议，不直接作为公网设备通信入口。[coder/websocket](https://github.com/coder/websocket)

浏览器通过 REST 发送操作，通过 SSE 接收持久事件。SSE 标准包含事件 ID 与重连时的 Last-Event-ID，但服务端仍需实现事件保留与补读；不能把浏览器自动重连当成消息已可靠保存。[WHATWG SSE](https://html.spec.whatwg.org/multipage/server-sent-events.html)

设备协议采用至少一次投递与幂等消费，包含 protocol_version、message_id、session_id、run_id、owner_version 和序号。业务接受 ACK 仅在命令持久保存后返回，另行报告已执行、失败或结果未知。

数据库内采用状态更新 + Outbox 同事务；连接层负责发送，重连从已确认游标继续。流式文本允许批量持久化，显示流与持久游标分开；界面不能将未落盘增量显示成已同步。首版不增加 Redis、RabbitMQ 或 Kafka，也不以进程内队列作为唯一任务存储。

## 执行权的一致性实现

会话记录保存 owner_device、active_run、owner_version 和交接状态。启动或交接的关键变更使用短事务、行锁或带预期版本的条件更新；不跨网络等待或 Agent 整个运行周期长期持有数据库事务。

PostgreSQL 行锁保护数据库事务中的冲突更新，事务结束后会释放。它不能终止设备上的旧进程。因此仍需停止确认、Runner 去重、旧版本校验以及失联时禁止自动接管。[PostgreSQL 显式锁](https://www.postgresql.org/docs/18/explicit-locking.html)

启动请求、数据库事务、网络投递和进程创建没有一个共同的原子提交点；实现必须保留 PREPARING / STARTING / RUNNING / UNKNOWN 等可核查状态，不能用“数据库只有一个 owner”代替实际进程独占测试。

## 会话文件与代码检查点

元数据进入 PostgreSQL；原始对话、原生快照和附件进入控制服务器持久目录。通过 BlobStore 接口读写，以内容哈希校验不可变文件，采用临时写入、完成确认、发布清单的顺序。文件持久化成功后再把检查点标记 READY；文件与数据库之间的失败通过幂等登记及孤立对象回收处理。

首版只承诺单控制实例与本机内容盘。后续多实例部署需要共享对象存储或明确内容路由，不能简单复制服务后继续假设各实例看见相同本地目录。备份覆盖数据库、内容文件、清单及其对应关系，并定期做恢复验证。

Git 通过原生 CLI 管理；使用 worktree、会话分支和确定 SHA。M1 仅检查预备工作区，M2 再实现 WIP 或完整快照。保留期内的代码对象需有远程可达引用，Git 推送与平台登记采用可重试协议。[git-worktree](https://git-scm.com/docs/git-worktree)、[git-push](https://git-scm.com/docs/git-push)、[工作区方案](workspace-consistency.md)

## 文档与记忆的后续选择

M4b 先保存文档版本、来源片段、仓库范围和知识有效性，提供标题、路径、标识符及文本查询。PostgreSQL 自带全文检索；中文分词、代码符号和中英混合查询不能只凭英文示例判定效果。[PostgreSQL 全文检索](https://www.postgresql.org/docs/18/textsearch.html)

需要语义检索时优先评估 pgvector，继续复用数据库；具体 embedding 模型、分块、维度和重建策略以项目样本测评决定。pgvector 提供向量存储与相似度检索，不自动产生可靠记忆或确认项目决策。[pgvector 项目](https://github.com/pgvector/pgvector)

暂不将 MCP Memory Service 设为核心事实存储。后续若接入，其数据归属、来源和故障边界需要与平台知识模型对齐；MCP 可以作为 Agent 访问平台知识的协议出口。

## 开源实现参考后的补充决定

Happier、HAPI、Agent Sessions Sync 和 MCP Memory Service 的固定提交核对见[开源实现参考](research/open-source-reference.md)。这是源码证据，不是运行或性能验证。

- 保持 Go 主语言及当前存储选择，借鉴上游的生命周期、消息序号、幂等键、原生能力适配与分阶段恢复，不照搬其实现语言。
- 分开记录 device_id、runtime_id、run_id 和 owner_version；设备连接归属不等于会话执行独占。
- M1 每个 Run 使用独立受管进程或 app-server，先不引入跨 Run 的共享执行引擎。
- 将恢复计划计算和文件应用分离，以原生状态 manifest 定义恢复单元；修改时间不能替代停止确认。
- 设备协议、事件 schema 和原生快照格式分别校验；M4b 再扩展模型与索引版本。
- 明确 SSE 断流补读范围和 gap 处理；内存重放缓冲不作为平台持久事件的替代。
- 跨 Agent 交接持久保存实际输入，原生状态与工作区传输分别校验。

## 部署、认证与可观测性

控制服务、PostgreSQL 和反向代理使用 Docker Compose 编排，应用与数据库分别配置持久卷。Caddy 负责 HTTPS / WSS 和同源路由；证书是否自动签发取决于域名、网络与验证条件。Runner 直接安装在用户设备，首版不强制容器化本机开发环境。[Compose](https://docs.docker.com/compose/intro/compose-application-model/)、[Caddy HTTPS](https://caddyserver.com/docs/automatic-https)

首版按单用户管理设计，浏览器使用服务端会话和 HttpOnly cookie，设备通过短期配对流程领取可撤销凭据。检查 WebSocket 来源、请求身份、仓库路径范围和输入大小；Agent / Git 凭据留在设备侧。具体认证库在接口设计时确定，不在此阶段引入完整团队身份系统。

日志使用 Go 标准库 log/slog，关联 request_id、session_id、run_id 和 handoff_id；业务状态、诊断日志和原始对话分别保存。默认诊断日志不复制完整对话或认证内容。[log/slog](https://pkg.go.dev/log/slog)

## 建议工程结构

以下是后续实现目录建议，本次未创建应用骨架。

```text
cmd/
  control/              控制服务入口
  runner/               设备 Runner 入口
internal/
  control/              HTTP、设备连接与后台投递
  runner/               本地恢复、进程监督与事件落盘
  domain/               会话、执行与交接状态转换
  protocol/             Go 事件封套与版本验证
  database/             sqlc 查询及事务封装
  agent/                Codex、Claude 独立适配
  storage/              BlobStore 契约与磁盘实现
api/                    OpenAPI 与设备事件 JSON Schema
db/                     SQL migrations、查询和 sqlc 配置
web/                    React / TypeScript / Vite
docs/                   当前需求、设计与研究
```

## 验证计划与退出门槛

| 门槛 | 需要取得的证据 | 失败后的处理 |
| --- | --- | --- |
| 工具链 | 固定 Go、pgx、sqlc、路由与协议依赖，前端工具链可以安装、构建和运行 | 调整兼容版本，不将文档版本当成已通过组合 |
| Agent 接入 | 流式输出、审批、停止、原生恢复及跨设备状态完整性 | 更换适配路径或收窄支持范围 |
| 实际独占 | 两设备争用、旧执行重连、ACK 丢失和进程残留 | 阻止 M1 宣布完成，补齐进程监督 |
| 持久消息 | 服务重启、设备断线和重复投递不丢命令、不重复启动 | 修复 Outbox、游标和状态核查 |
| 恢复完整性 | Git SHA、会话快照和附件引用可以共同恢复 | 检查点不能进入 READY |
| 发布 | 数据库与文件备份可恢复，目标系统安装与卸载行为明确 | 保持开发预览，不扩大支持声明 |

Go 使用 go test、httptest 和支持平台上的 race detector 验证状态机、协议及适配器；数据库集成测试使用真实 PostgreSQL，不用 SQLite 代替其锁和事务语义。Vitest 验证前端逻辑，Playwright 覆盖网页操作；真实双设备与真实 Agent 测试单独记录，假适配器测试不能代替。[Go race detector](https://go.dev/doc/articles/race_detector)、[Vitest](https://vitest.dev/guide/)、[Playwright](https://playwright.dev/docs/intro)

当前已完成的证据限于官方资料核对与部分本机只读版本/帮助检查，详见[接入研究](research/agent-integration.md)。没有应用构建、真实模型调用、跨设备恢复、性能数据或生产可用性结论。
