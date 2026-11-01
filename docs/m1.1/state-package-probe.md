# M1.1 原生状态包跨机恢复探针（工单 #23）

状态：自动化测试与真实 Windows → WSL 导出/恢复已通过；原生 `--resume` 人工确认待执行。更新日期：2026-11-01。

本文说明如何验证“源设备导出 Claude Code 原生状态包 → 目标设备校验并导入 → 原生 CLI 能按同一 session ID 恢复”。自动化测试只证明包格式、哈希与文件落位；**只有真实探针能证明目标 CLI 确实读得懂导入后的原生记录**。

## 1. 前置条件

| 项目 | 要求 |
| --- | --- |
| 源设备 | Windows 11，已原生安装 Claude Code `>= 2.1.296 < 2.2.0` 并登录 |
| 目标设备 | WSL Ubuntu，已**原生**安装同区间 Claude Code 并完成一次交互登录 |
| Go | 仅在 Windows 侧需要（用于编译 Linux 测试二进制） |
| Hub（可选） | 本地模式 Hub，或直接共享文件系统对象目录 |

目标侧验证登录：

```bash
claude --version
claude auth status   # 输出中 loggedIn 必须为 true
```

WSL 中不要通过 Windows 的 `claude.exe` 运行目标侧命令；必须是 WSL 内安装的 Linux CLI，否则测到的是 Windows 的配置目录与认证。

## 2. 编译可在 WSL 运行的测试二进制

```bash
# 在 Windows 仓库根目录执行
mkdir -p "$(pwd)/work/probe"
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go test -c ./internal/service/agentstate -o "$(pwd)/work/probe/agentstate.test"
```

把 `agentstate.test` 复制到 WSL 的 Linux 文件系统（不要直接在 `/mnt/*` 上执行，执行位不可靠），然后 `chmod +x`。

## 3. 源设备导出

在 Windows 设置环境变量后运行：

```bash
AGENTREPO_REAL_STATE_PROBE=1 \
AGENTREPO_PROBE_CLAUDE_HOME="$USERPROFILE/.claude" \
AGENTREPO_PROBE_SESSION_ID="<要导出的 session UUID>" \
AGENTREPO_PROBE_PACKAGE_DIR="$(pwd)/work/probe/package" \
AGENTREPO_PROBE_OBJECTS_DIR="$(pwd)/work/probe/objects" \
go test ./internal/service/agentstate -run TestRealStateProbeExport -v -count=1
```

`go test` 以**包目录**（`internal/service/agentstate/`）为工作目录运行测试二进制，相对路径会把真实会话副本写进源码树。上面统一使用 `$(pwd)` 绝对路径；探针产物只能出现在仓库根目录的 `work/`（已被 `.gitignore` 忽略）。

两种传输任选其一：

- **共享文件系统 CAS**：设置 `AGENTREPO_PROBE_OBJECTS_DIR`，对象写入 `<objects>/<sha 前两位>/<sha>`。WSL 通过 `/mnt/e/...` 读取。
- **本地 Hub**：设置 `AGENTREPO_PROBE_HUB_URL`、`AGENTREPO_PROBE_HUB_TOKEN` 与 `AGENTREPO_PROBE_PROJECT`（设备已获授权的仓库路径）。Hub 默认只监听 `127.0.0.1`，WSL 需启用镜像网络或改用共享文件系统。

上传使用**空 `SessionKey`**：当前 Hub 只接受已知会话的键（依赖 #21），本切片不改授权。导出完成后 `work/probe/package/` 中有：

| 文件 | 内容 |
| --- | --- |
| `manifest.json` | 规范化清单（逻辑路径、kind、SHA-256） |
| `manifest.sha256` | 清单内容的 SHA-256，供 #24 绑定检查点 |
| `evidence.json` | 会话 ID、源 cwd、项目目录、CLI 版本、文件数、告警；**不含对话内容** |

## 4. 目标设备恢复（WSL）

先准备目标工作目录（与源工作区同一确定 commit、状态干净），然后：

```bash
AGENTREPO_REAL_STATE_PROBE=1 \
AGENTREPO_PROBE_MANIFEST="./package/manifest.json" \
AGENTREPO_PROBE_TARGET_HOME="$HOME/.claude" \
AGENTREPO_PROBE_TARGET_CWD="$HOME/projects/agentrepo" \
AGENTREPO_PROBE_CLAUDE_BIN="$(command -v claude)" \
AGENTREPO_PROBE_OBJECTS_DIR="/mnt/e/project/AgentRepo/work/probe/objects" \
./agentstate.test -test.run TestRealStateProbeRestore -test.v
```

或使用 Hub：把 `AGENTREPO_PROBE_OBJECTS_DIR` 换成 `AGENTREPO_PROBE_HUB_URL` / `_HUB_TOKEN`。

测试依次执行 `Stage → ProbeTarget → PlanRestore → ApplyRestore`，并断言：

- 每个清单文件都落位在 `<target home>/projects/<encoded(target cwd)>/<sessionId>/...`；
- 主记录与子代理记录中每条顶层 `cwd` 都是目标 cwd；
- 伴随文件字节与清单哈希一致；
- **不启动任何 Agent 进程**；`restore-evidence.json` 记录版本、认证状态、目标路径与文件数。

## 5. 人工确认原生恢复

自动化只能证明文件就位。恢复出的会话是否可用，需要真实 CLI 确认：

```bash
cd <target cwd>
claude --resume <sessionId>
```

确认能看到先前的对话并继续输入。如需自动化确认，可在**目标副本**上运行 `--print` 加一个哨兵词；不要修改源设备上的原始会话。

## 6. 记录与清理

把以下内容写入探针记录（对话内容脱敏）：

- 两端 `claude --version`、`auth status` 的 `loggedIn` / `authMethod`；
- `manifest.sha256`、文件数与各文件哈希；
- 目标项目目录与 `--resume` 输出摘要；
- 任何告警（例如导出时最后一行未以换行结尾）。

完成后删除 `work/probe/` 下的对象与恢复出的目标会话，避免把探针内容留在设备上。

## 7. 探针记录（2026-11-01，Windows 11 → WSL Ubuntu）

| 项目 | 结果 |
| --- | --- |
| 源 CLI | Windows `2.1.316 (Claude Code)`；被导出会话的记录版本为 `2.1.314` |
| 目标 CLI | WSL Ubuntu 内原生 Linux ELF `2.1.316`（npm 安装到 `/tmp/agentrepo-claude-probe`，不是 Windows shim） |
| 会话 ID | `f89f49a8-c34f-4957-b6c7-140728808a5c` |
| 源 cwd / 项目目录 | `E:\project\AgentRepo` / `e--project-AgentRepo`（记录中 `E:\` 与 `e:\` 混用） |
| 目标 cwd / 项目目录 | `/home/lin/agentrepo-probe-target` / `-home-lin-agentrepo-probe-target` |
| 清单 SHA-256 | `6f108accc27895d0223d2506e93d51fc287d117b592deb79cfe09dd993897393` |
| 文件 | 1 个（主记录，65 行，无伴随文件） |
| cwd 重写 | 33/33 条含 cwd 的记录均为目标路径；其余字节由 Apply 的哈希校验保证未变 |
| 目标认证 | `loggedIn=true`，`authMethod=oauth_token` |
| Agent 进程 | 未启动；测试只执行 `--version` 与 `auth status` 两个有界探测 |
| `--resume` | **待人工确认**（见第 5 节） |

清理探针现场：

```bash
# WSL
rm -rf /tmp/agentrepo-claude-probe /tmp/agentrepo-agentstate.test \
  /home/lin/agentrepo-probe-target \
  /home/lin/.claude/projects/-home-lin-agentrepo-probe-target
```

Windows 侧删除 `$(pwd)/work/probe/`。`work/` 已被 `.gitignore` 忽略；提交前仍应运行 `git status`，确认没有探针产物混入源码树（真实会话副本不能进入仓库）。

## 8. 已知局限

- macOS 与 Linux 使用同一 POSIX 路径规则，但本轮没有 macOS 机器，因此不宣称已支持。
- 只重写每条记录的顶层 `cwd`；历史记录里的嵌套绝对路径原样保留。若真实恢复失败，只对 CLI 实际读取的字段做窄范围补充。
- 跨设备下载授权属于 #24/#25。本探针使用本地文件系统或管理员/上传设备本人可读的本地 Hub。
- WSL 上原生 CLI 的冷启动实测约 1.4 秒，偶发接近 3 秒探测上限；超时会被判为“未就绪”并阻断，重试即可。不要为通过探针而放宽 3 秒上限。
