# AgentRepo

以仓库为中心，统一管理多设备上的代码工作区、Agent 和会话，让开发工作能够跨设备、跨 Agent 持续推进。

当前可运行的是本地会话管理：读取本机 Codex / Claude Code 会话，在网页中搜索、查看历史，并继续或新建会话（网页终端与 Agent 共享同一个 PTY）。Hub / Runner 多设备连接、内容存储与原生状态导出恢复已有实现，完整跨设备交接仍在推进。产品边界见 [PRODUCT.md](PRODUCT.md)，界面约定见 [DESIGN.md](DESIGN.md)。

## 产品模型

以下为目标产品模型；当前已实现本机执行互斥，跨设备运行权与交接协调仍在规划和实现中。

会话属于仓库，机器和 Agent 是可以更换的执行者。用户关注任务进展与下一位执行者，平台负责恢复对应代码和上下文。

```text
仓库 Repository
├── 任务 Task → Issue / PR
├── 会话 Session → 关联任务、协作消息、历史
│   ├── 执行 Run 1：电脑 A / Claude Code
│   ├── 执行 Run 2：电脑 B / Codex
│   └── 检查点 Checkpoint → 代码版本 + 会话同步位置
├── 各设备上的工作区 Workspace
└── 项目文档与共享记忆 Memory
```

同一会话可以被多个客户端查看，但同一时间只有一个有效执行者。更换 Agent 时延续平台会话，分别建立各 Agent 的原生会话。

## 架构

单个 Go 二进制，内嵌 React 前端，按子命令运行：

| 模式 | 职责 |
| --- | --- |
| `local`（默认） | 扫描本机原生会话目录，提供网页、HTTP API 与网页终端；只监听 `127.0.0.1` |
| `hub` | 多设备控制服务：管理员登录、设备配对、仓库身份、内容寻址存储 |
| `runner` | 设备端，主动连接 Hub，上报会话与工作区 |
| `verify` | 离线校验已停止 Hub 的数据库引用与内容文件 |

每次启动会话由独立 Worker 进程驱动一个 PTY 和一个 Agent 进程，关闭网页不会结束 Agent。当前包职责与文件布局见[目录结构](docs/directory-structure.md)，目标架构（交接协调、协作、知识记忆等）见[总体架构](docs/architecture.md)。

跨设备 Runner 的用户级安装、自启与安全停止说明见 [Runner 安装与生命周期](docs/runner-installation.md)。三平台配套工具尚待实机验收，不会自动修改本机自启或 Tailscale 设置。

使用过 PR #72 候选版本的 Hub 数据库，升级前请执行 [PR #72 候选库离线迁移](docs/pr72-offline-migration.md)。

## 快速开始

需安装 Go、Node.js/npm 和 GNU Make；Windows 下 Makefile 还需 Bash 环境（如 Git Bash）。首次构建先安装依赖：

```powershell
make deps                      # 安装 Go 与前端依赖
make build                     # 构建前端与 bin/agentrepo.exe
.\bin\agentrepo.exe --port 7433
make check                     # go vet + go test + Playwright（默认使用本机 Chrome）
```

Local 页面顶栏提供「启动 Hub」：在本机启动一个使用独立数据目录和端口的 Hub 子进程（默认使用 Local 端口之后的空闲端口和相邻目录），输入管理员口令后即可打开 Hub 登录页。启动器会记住上次成功使用的端口与数据目录（只记录位置，不保存口令），之后通常只需输入管理员口令；需要换位置时点「更改」。该 Hub 与 Local 同生命周期，Local 正常退出时会停止；本机访问不需要 TLS，手机/远程访问按[部署说明](docs/deployment.md)配置原生 HTTPS、同机反代或 Tailscale。它只启动 Hub，不会自动启动 Runner 或完成配对。

[CI](.github/workflows/ci.yml) 在 PR、推送到 `main` / `integration/cross-agent-handoff`、合并队列及手动触发时运行：Linux 静态检查（Go 格式、vet、架构依赖、测试入口文件）、前端逻辑单测与构建、Linux / Windows 全量 Go 测试，以及 Linux race 检查。Go / Node 版本共用 `scripts/release/toolchain.json`；前端在 `web/` 下运行 `npm ci`、`npm test` 和 `npm run build`。此工作流不包含 Playwright、真实 Agent 验收或发布。

双 Runner 集成测试独立运行 `make test-runner-integration`，也可直接运行 `go test -tags=runnerintegration -count=1 -timeout=15m -v ./internal/app -run '^TestRunnerIntegration$'`。CI 的 `runner-integration (Windows)` 检查执行这套测试并保存 JSON 测试日志。需要 Git 和 Go，无须安装或登录 Codex/Claude；Linux 还需要允许创建 user/PID namespace，缺失能力会失败而不是跳过。

测试的入口、场景分组和辅助代码位置见[双 Runner 测试结构](docs/directory-structure.md#双-runner-集成测试)。子场景使用行为名称，例如 `TestRunnerIntegration/input_crash/before_pty_write`，可直接用 `-run` 单独运行。

这套测试使用真实 Hub/Runner 组装入口、HTTP/WebSocket、SQLite/CAS 和 Worker/PTY 子进程，各 Runner 的身份、home、工作区及数据目录独立，Git 远端也是临时本地仓库。仅 Agent 可执行文件为 fake，不注入恢复验证器或直接写 Hub 数据库。覆盖配对重连、导入监听、启动输入停止、自然结束后执行租约转观察租约再由 B 恢复、A 持有两种租约时 B 的分歧上传与创建分支会话，以及 A Codex → B Claude 摘要确认和续跑。测试不调用模型，不代表真实 CLI 兼容性、浏览器 UI 或跨物理设备验收。

维护归属回归保持 A、B 历史完全一致，验证最后执行设备停止后继续观察、另一端仅重连不能接管、启动失败不转移归属，以及双方轮流执行后的离线重连。协议测试另覆盖租约过期、Hub 数据库重新打开和旧停止证据；规则见[维护设备与租约](docs/design/lineage-protocol.md#维护设备与租约)。

故障场景按 `1 → 2 → 4 → 6 → 7 → 3 → 8 → 5 → 9` 建立：维护归属与 Hub 重启；工作区/下载/进程创建失败；停止尾部、历史 ACK 丢失和检查点延迟；原维护端自用增量分叉；H120/C100 与采集期间 head 推进；激活提交后 ACK 丢失；离线停止与证据重放；Hub 断连期间本地继续运行；输入预约/PTY 写入后 Runner 崩溃。网络故障由测试代理在真实请求提交前后注入，崩溃场景直接终止独立 Runner 进程，其他场景在测试进程内运行 Hub/Runner。fake 的启动和输入日志独立验证进程数及投递次数；未确认输入保持绑定原 Run，不表示任务完成。

`local` 模式没有登录认证，**不得通过反向代理或任何方式暴露到网络**。PATH 中的 `codex` / `claude` 是 npm 包装器时，用 `--codex-bin` / `--claude-bin` 指定可执行入口；完整参数见 `agentrepo --help`。

多设备或手机访问见[部署说明](docs/deployment.md)：Hub 在服务器上可使用原生 HTTPS（`--listen-host` + `--tls-cert/--tls-key` + `--public-origin`），也可用同机 Caddy/nginx/Tailscale Serve 反代；Hub 在自己电脑时需通过局域网 HTTPS、SSH 隧道或 Tailscale 等私有入口。配套 Linux 服务和一致性备份流程尚待真实主机验收；不得暴露 `local` 模式，部署完成不等于跨设备原生恢复已验证。

认证升级、同机反代信任（`AGENTREPO_TRUST_SAME_HOST_PROXY`，旧 Tailscale 参数兼容）、访问令牌撤销与显式仓库授权见 [Hub 认证安全](docs/authentication-security.md)。升级会作废旧网页登录与旧访问令牌，需重新登录和签发；设备令牌不受影响。当前安全改动及管理界面仍待构建和实际回归，不代表已完成安全验收。

## 计划历程

| 里程碑 | 用户获得的能力 | 进展 |
| --- | --- | --- |
| M1.0 本地会话管理 | 一个入口查找本机会话，网页与原生终端操作同一进程 | 已实现，自动化验收通过；真实 Agent 验收待执行 |
| M1.1 多设备统一管理 | 查看不同设备的会话，停止源执行后换设备继续 | 进行中：Hub 认证与设备配对、仓库身份、内容存储、Claude 原生状态导出恢复已实现；运行权与跨设备接力未完成 |
| M1.2 第二种 Agent | Codex、Claude 分别完成同 Agent 跨设备接力 | 进行中：Codex 原生状态适配已实现，跨设备验收待完成 |
| M2 工作区一致 | 携带代码和上下文换设备，知道最后同步到哪里 | 规划 |
| M3 跨 Agent 交接 | 同一任务切换 Agent，并能回查交接依据 | 规划 |
| M4a 任务协作 | 分派、跟踪、验收多个会话的工作 | 规划 |
| M4b 知识记忆 | 新会话中查到有来源的项目知识和已确认结论 | 规划 |

发布切片（R01–R13）、依赖与顺序见[里程碑](docs/milestones.md)，任务与验收说明见[需求待办](docs/requirements.md)。

## 发布与版本信息

六平台发布构建、SHA-256 校验和、手动 draft Release 及版本查询见 [发布说明](docs/releasing.md)。全局版本入口为 `agentrepo --version` 或 `agentrepo --version --json`，不会启动 Hub/Runner。发布工具和 CI 本次尚未执行验收，不代表已有可下载发行包。

## 文档目录

```text
docs/
├── requirements.md            需求待办：切片任务、约束与验收
├── milestones.md              里程碑与发布切片：总览、依赖与交付顺序
├── architecture.md            总体架构：控制层、设备执行层、持久化与交接流程
├── module-architecture.md     目标模块架构：能力模块与读写分离
├── directory-structure.md     目录结构：Go 包职责与运行时数据目录
├── technology-stack.md        技术栈选择与运行方式
├── deployment.md              Hub 传输（原生 TLS/反代/Tailscale）、Linux 与备份恢复
├── runner-installation.md     Runner 用户级安装、自启、安全停止与卸载
├── authentication-security.md Hub 认证、令牌撤销、仓库授权与升级迁移
├── releasing.md               六平台发布、版本信息与校验和
├── pr72-offline-migration.md  PR #72 候选库离线迁移
├── design/                    核心设计：各功能的现行规则（索引见 design/README.md）
├── adr/                       架构决策记录 0001–0006
├── agents/                    供 AI Agent 使用的协作约定
└── archive/                   已完成或被取代的过程文档，仅供追溯
```
