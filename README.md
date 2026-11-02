# AgentRepo

以仓库为中心，统一管理多设备上的代码工作区、Agent 和会话，让开发工作能够跨设备、跨 Agent 持续推进。

**当前状态：本地会话管理可运行，Hub / Runner 控制连接、内容存储与原生状态引擎已有实现。** 完整跨设备交接仍在推进，普通测试不代表真实跨机探针通过。当前代码职责见[后端目录与职责](docs/backend-structure.md)，产品总体规划见下方导航。

界面采用「左侧会话管理 + 右侧工作区」：按项目折叠会话，支持搜索、收藏、隐藏和会话选项；右侧切换终端与历史。侧栏可收起，窄屏使用导航抽屉。产品边界见 [PRODUCT.md](PRODUCT.md)，界面约定见 [DESIGN.md](DESIGN.md)。

## 产品模型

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

## 快速开始（M1.0 本地会话管理）

构建并启动本地服务（只监听 `127.0.0.1`）：

```powershell
go build -o bin\agentrepo.exe .\cmd\agentrepo

.\bin\agentrepo.exe --port 7433 `
  --data-dir "$env:USERPROFILE\.agentrepo" `
  --codex-home "$env:USERPROFILE\.codex" `
  --claude-home "$env:USERPROFILE\.claude"
```

启动后打开终端打印的地址（如 `http://127.0.0.1:7433`）。`--port 0` 随机端口；`--data-dir` 默认 `~/.agentrepo`，保存管理属性、启动登记与 Worker 日志（`<data-dir>/logs/<id>.log`）。PATH 中的 `codex` / `claude` 若是 npm 的 `.cmd` / `.ps1` 包装器，需用 `--codex-bin` / `--claude-bin` 指定可执行入口（路径以本机安装位置为准）：

```powershell
.\bin\agentrepo.exe --port 7433 `
  --data-dir "$env:USERPROFILE\.agentrepo" `
  --codex-home "$env:USERPROFILE\.codex" --claude-home "$env:USERPROFILE\.claude" `
  --codex-bin "D:\InstallPath\nodejs\node_modules\@openai\codex\bin\codex.js" `
  --claude-bin "D:\InstallPath\nodejs\node_modules\@anthropic-ai\claude-code\bin\claude.exe"
```

**终端默认嵌入网页右侧面板**，继续或新建会话不会弹出原生窗口，网页与原生共享同一个 PTY。需要可见窗口时（如首次登录）加 `--native-terminal`；`--hidden-terminal` 已弃用。

**本地模式安全边界**：默认 `local` 模式无登录认证，仅供本机单用户使用，**不得通过反向代理或任何方式暴露到网络**——能连上该端口的人即可读取本机会话历史、启动 Agent 并操作终端。M1.0 不支持远程访问。

修改 `web/src` 后重新构建前端（`web/dist` 已随仓库提交）：

```powershell
cd web && npm install --prefer-offline --no-audit --no-fund && npm run build && cd ..
```

测试与验收：

```powershell
go test ./... && go vet ./... && go build ./...
cd web && npx playwright test && cd ..
```

## 文档导航

| 文档 | 阅读目的 |
| --- | --- |
| [产品需求](docs/requirements.md) | 目标、领域对象、功能范围、约束与验收场景 |
| [后端目录与职责](docs/backend-structure.md) | 当前包职责、依赖、运行模式与生命周期 |
| [总体架构](docs/architecture.md) | 控制层、设备执行层、持久化及交接流程 |
| [技术栈选择](docs/technology-stack.md) | 推荐组件、替代方案、版本边界和实施前验证门槛 |
| [后端重构验证](docs/backend-refactor-validation.md) | 自动化回归、旧数据兼容性与未验证边界 |
