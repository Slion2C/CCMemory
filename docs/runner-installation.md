# Runner 用户级安装、自启与生命周期

对应 [#63](https://github.com/Slion2C/CCMemory/issues/63)，属于 [#61](https://github.com/Slion2C/CCMemory/issues/61)。这里交付的是安装工具及使用约定，**不是已完成的三平台实机验收报告**。本次没有执行构建、测试、脚本预检、安装或平台管理命令；本文命令供用户在独立环境手动操作。

## 1. 能力与边界

| 平台 | 自启方式 | 运行身份 | 能力边界 |
| --- | --- | --- | --- |
| Windows 10/11 | 当前用户登录触发的计划任务 | 交互用户、最低权限 | 支持平台现有 Windows Job 受管执行；不保证登录 CLI 和版本探针通过 |
| Linux/systemd | systemd 用户服务 | 当前用户，非 root | 受管执行需要 user/PID namespace；未通过预检不能宣称具备该能力 |
| macOS | GUI 用户 LaunchAgent | 当前用户，非 root | 仅观察和上传历史；不补齐受管进程树监督 |

每个操作系统用户管理一个自启 Runner。Hub 可以在远程云服务器，也可以与 Runner 同机，但必须使用不同数据目录。手机安装 Tailscale 后作为浏览器访问 Hub，不运行 Runner。

- 不创建 Windows SYSTEM 服务或 macOS root LaunchDaemon，不保存系统登录密码，不自动提升权限。
- 不自动登录 Codex/Claude，不复制 Agent 登录凭据，不改变审批、沙箱或运行权语义。
- 不自动登录 Tailscale、开启 Funnel、修改 ACL、密钥过期、休眠、AppArmor、sysctl 或 linger。
- 不使用移动中的分支 HEAD 混装 Hub/Runner；先准备可信且固定版本的二进制。发布构建见 [#64](https://github.com/Slion2C/CCMemory/issues/64)，协议兼容门禁见 [#66](https://github.com/Slion2C/CCMemory/issues/66)。
- 自启工具不提供 Hub + Runner 自动配对的一键个人模式，那属于 [#67](https://github.com/Slion2C/CCMemory/issues/67)。Linux Hub 部署工作见 [#62](https://github.com/Slion2C/CCMemory/issues/62)。

## 2. 配置契约

使用 UTF-8 JSON，参考 [配置示例](<../deploy/runner/runner-config.example.json>)。配置文件不是 shell，不展开 `~`、`$HOME`、`%LOCALAPPDATA%`，不执行任何命令。占位符必须替换为当前用户的真实绝对路径。

必填字段：

| 字段 | 含义 |
| --- | --- |
| `schema_version` | 整数 `1` |
| `binary` | 固定版本 AgentRepo 可执行文件的绝对路径 |
| `data_dir` | 独立、当前用户私有的 Runner 数据目录 |
| `hub_url` | Hub 根地址，HTTPS；只有严格回环地址可以 HTTP |
| `device_name` | 非空的设备显示名称 |

可选字段：`codex_home`、`claude_home`、`codex_bin`、`claude_bin`，均使用明确的绝对路径；`path` 为 PATH 条目的绝对路径数组。禁止未知字段、任意 shell 片段及秘密字段。URL 不应含账号密码、查询、片段或部署子路径。

可用 `session_policy` 为新建会话指定传输策略。省略时沿用 CLI 默认值 `sync`。填 `connect-only` 时，可通过网页遥控，但会话不会上传历史、投影、增量和检查点，后续无法凭这些未同步内容跨机接续。心跳、控制和观看时的终端流仍产生流量。已有会话保留原策略，正在运行的实例沿用启动时冻结的策略。参见[仅遥控协议](design/connect-only.md)。

手动启动 Runner 时，实时同步的有效默认是规范历史正文防抖 5 秒、事件增量防抖 60 秒，且不开启 `--live-projection`：Hub 对话页直接消费约 5 秒防抖的规范历史，投影通道是可选项，只有需要 `/live/projection` 或投影搜索时才显式开启。`--canonical-interval` 留空表示使用引擎默认（会跟随更小的 `--delta-interval`），显式 0 或负数会被拒绝；`--delta-interval` 与 `--checkpoint-interval` 必须非负（0 表示关闭对应周期），`--delta-bytes-per-hour` 必须大于 0。关闭整个实时工作协程请用 `--delta-interval 0`（会同时停止 canonical、delta、基线与投影）。`--session-policy=connect-only` 只影响新建 lineage 的备份策略，已有会话需要管理员在静止状态下切换。`--agent-bin`/`--agent-home` 会完整传入 Runner 启动 Agent 的执行器，不再硬编码 codex/claude。

需要让这台机器**不安装系统 Tailscale 客户端**也能连 Hub 时，增加 `"tailnet": true`；`"tailnet_hostname"` 给出本机在 tailnet 中的节点名，必须同时设置 `tailnet`，且是小写 DNS 标签。首次入网仍需一次性授权（交互登录或 auth key），节点状态保存在数据目录下的 `tailnet/`。Hub 侧对应的内置入口见[部署说明](deployment.md)，细节与待验证项见[内置 Tailscale 节点](design/tailnet-embedding.md)。

Agent 需要经本机代理访问自己的后端时（例如在国内访问 Codex 的 `chatgpt.com`），增加 `"agent_proxy"`，需要额外直连的主机再用 `"agent_no_proxy"`：

```json
"agent_proxy": "http://127.0.0.1:7890",
"agent_no_proxy": "10.0.0.0/8"
```

要点：

- **必须显式配置。** 客户端的「系统代理」只对浏览器这类读 WinINET 的程序生效，Codex/Claude 这类 Agent 不读它；只设系统代理时 Agent 会连不上后端并很快退出（表现为 `Agent 进程退出：exit status 1`）。
- 回环地址始终直连（`127.0.0.1`、`localhost`、`::1`），因此经本机 Hub 的回环连接不会绕进代理。
- 代理地址会随启动登记写入数据目录，所以**禁止带用户名口令**、路径、查询或空白；这类配置会被安装工具直接拒绝。
- 该配置同时用于首次配对和登录自启，重启机器后仍然生效。手动启动时对应 `--agent-proxy`、`--agent-no-proxy`。
- 只改配置不会追溯影响已在运行的 Agent；需要重新启动该会话。

安装后的自启链路（排障时按此顺序看）：

| 项 | 位置/行为 |
| --- | --- |
| 任务 | `AgentRepo Runner-<SID>`，当前用户交互登录、最低权限；运行期间任务状态一直是 `Running`（0x41301），这是守护子进程仍在工作，不是卡住 |
| 启动器 | 私有副本 `%LOCALAPPDATA%\AgentRepo\Runner\tools\runnerctl.ps1`，任务用 `-ExecutionPolicy Bypass` 运行它，不需要改系统执行策略 |
| 日志 | `%LOCALAPPDATA%\AgentRepo\Runner\logs\runner.stderr.log` 实时写入 Runner 自己的输出 |
| 归属 | `ownership.json` 与 `install-receipt.json` 必须一致；不一致时安装工具会拒绝继续，先 `-Action stop` 再处理 |

配置、数据、工具目录不得使用符号链接或 Windows reparse point。POSIX 显式 PATH 条目也要求规范化真实路径；Ubuntu 的 `/bin` 常是符号链接，可使用真实的 `/usr/bin`。只对本工具自己的私有目录设置权限，不对用户原生 Agent home 或整个磁盘递归改权限。发现 `hub/agentrepo.db` 的目录不能当作 Runner 目录。

配置文件的原始内容摘要与安装登记绑定，空白变化也可能触发变更保护。修改配置前先用当前配置执行 `stop`、`uninstall`，再编辑同一个配置路径并重新 `install`；不要先换数据目录让工具去停止另一个实例。若误改配置，停止仍基于安装收据中的旧二进制/目录快照，不用新路径冒充原实例。保留收据，配置路径变更须人工评估，工具不支持任意迁移归属。

系统服务和计划任务不会自动继承交互 shell 的 Node 版本管理器、PATH、环境激活或临时 API 密钥。`codex`/`claude` 如果通过 npm 或版本管理器安装，优先指定真实可执行入口，并配置 Node 等依赖的 PATH。工具不复制用户登录凭据，不把任意环境变量集合写入配置；必要的 Agent 环境仍由用户按平台安全配置。

## 3. 统一操作与停止证明

| 操作 | 语义 |
| --- | --- |
| `pair` | 前台首次配对；隐藏输入短期配对码，成功后正常结束前台 Runner |
| `install` | 校验已配对、路径及权限，创建归属于本工具的自启项并请求启动 |
| `start` | 启用并启动已有自启实例，不另开后台旁路进程 |
| `stop` | 先关闭未来自启触发，再执行 `runner-stop`；失败保留登记与证据 |
| `status` | 查看管理器、本地运行与停止记录的可用状态，不证明 Hub 可达 |
| `uninstall` | 停止证明成功后只撤销本工具创建的自启登记；不删除数据与配置 |

重复安装同样的配置不创建多份登记、不重启实例。已有同名但没有匹配归属收据的任务/unit/label 会被拒绝，不能通过强制覆盖“修复”。安装中断时保留现场，先确认收据、原资源和进程归属，再决定人工处理。

### 首次配对

先在 Hub 中生成短期配对码，再运行 `pair` 并在隐藏提示中输入。**不要把配对码粘到 JSON、任务参数、unit、plist 或日志中。** 工具调用现有 CLI，短期码仍会暂时存在于原生进程参数中，具有本机进程检查权限的人可能看到它；此实现没有新的 stdin/凭据通道，不能承诺消除这个限制。

配对 Runner 在前台运行，确认 Hub 中设备已接入后按 Ctrl+C 正常结束并等待退出。成功连接不等于正常停止；若退出异常，先按现有协议解决不确定运行权，不删身份文件后重新配对。

### 为什么不先强行停管理器

现有 [runner-stop](<design/runner-stop.md>) 使用私有本机控制端点及持久退出证据，最多等待约 45 秒。只有退出码为零且输出明确的 `stopped` 或 `already-stopped`，才可继续后续卸载和升级。端点缺失、目录不占用、管理器显示 inactive 均不能单独证明干净停止。

工具额外使用自己的启动屏障与实例生命周期锁，防止 Runner 刚启动、尚未发布本机控制记录时误把上次的停止记录当作本次证明。POSIX 的独立 lifetime 锁描述符刻意跨 Runner exec 保留，控制锁和启动屏障不跨 exec；它不替代核心数据锁或停止证据。启动/退出的短暂交界可能保守地返回 pending；保留配置，在确认没有其他实例接管后重试，不能用强杀绕过。

停止失败时工具保持未来触发关闭，但不以 taskkill、kill、Stop-ScheduledTask 或 launchctl bootout 兜底。不要手工删除 `server.lock`、`runner/control.json`、`runner/exit.json`、runtime 记录或设备令牌来“解除占用”。异常重启要求管理员确认 replacement 时，去 Hub 按协议确认，不能从安装工具强制接管。

## 4. Windows

### 4.1 准备

需要 Windows PowerShell 5.1 和当前用户注册计划任务的权限。不要以 SYSTEM 身份或切换另一用户执行。系统策略若禁止脚本/任务注册，按组织政策处理；工具不会设置 ExecutionPolicy Bypass 或自动申请提权。

准备可执行文件，例如 `E:\AgentRepo 工具\bin\agentrepo.exe`；准备专用配置，例如 `E:\AgentRepo 用户\runner.json`。不要选择磁盘根目录、共享资料目录或原生 `.codex`/`.claude` 目录作为配置/数据目录。工具需能将相关目录设为当前用户私有，并保留 SYSTEM/管理员管理权限。

Windows 配置示例：

```json
{
  "schema_version": 1,
  "binary": "E:\\AgentRepo 工具\\bin\\agentrepo.exe",
  "data_dir": "E:\\AgentRepo 用户\\data",
  "hub_url": "https://YOUR-HUB.YOUR-TAILNET.ts.net",
  "device_name": "我的 Windows 电脑",
  "path": ["C:\\Windows\\System32", "E:\\Node-js"]
}
```

PATH 只是例子，必须按实际安装修改。配置默认位置是 `%LOCALAPPDATA%\AgentRepo\Runner\runner.json`（由工具求值，不是在 JSON 中写这个字符串）；也可显式传入 E 盘配置路径。稳定脚本保存在 `%LOCALAPPDATA%\AgentRepo\Runner\tools`，日志在同级 `logs`；全局归属收据为该管理目录的 `ownership.json`，配置目录另有 `install-receipt.json` 镜像，二者必须一致。配置、二进制和数据可以位于 E 盘。不要删除或修改收据来绕过未确认的停止状态。

### 4.2 操作

从可信源码目录使用 [Windows 工具](<../scripts/runner/windows/runnerctl.ps1>)，随后工具会安装稳定副本供任务调用，不依赖保持源码工作区不变：

```powershell
# 每次替换为实际路径；不在命令行输入配对码。
powershell.exe -NoProfile -File .\scripts\runner\windows\runnerctl.ps1 -Action pair -Config 'E:\AgentRepo 用户\runner.json'
# 前台 Runner 正常停止后再安装。
powershell.exe -NoProfile -File .\scripts\runner\windows\runnerctl.ps1 -Action install -Config 'E:\AgentRepo 用户\runner.json'
powershell.exe -NoProfile -File .\scripts\runner\windows\runnerctl.ps1 -Action status -Config 'E:\AgentRepo 用户\runner.json'
powershell.exe -NoProfile -File .\scripts\runner\windows\runnerctl.ps1 -Action stop -Config 'E:\AgentRepo 用户\runner.json'
powershell.exe -NoProfile -File .\scripts\runner\windows\runnerctl.ps1 -Action start -Config 'E:\AgentRepo 用户\runner.json'
powershell.exe -NoProfile -File .\scripts\runner\windows\runnerctl.ps1 -Action uninstall -Config 'E:\AgentRepo 用户\runner.json'
```

Windows 前台配对时 Ctrl+C 也可能中断 PowerShell 的等待流程；若收据仍是 `pair_pending`，不要视为配对失败就删除数据。保留原配置，用 `stop` 确认当前实例正常停止，再决定安装；停不下来就保留现场处理。

任务使用当前用户 SID 区分归属，只在当前用户登录时运行；禁止同时多实例、硬终止和失败重启循环。它不保证注销后继续运行，也不伪造 Windows 登录状态。若设备/系统强制关闭进程，之后按“不确定停止”处理，不声称已保存全部状态。

## 5. Linux/systemd 用户服务

### 5.1 准备

需要 Python 3、systemd 用户会话，以及与所选 Agent 配套的用户环境。以普通用户运行，不使用 sudo 启动 Runner。Python 程序只依赖标准库，不自动安装 Python 或其他工具。

默认配置：`~/.config/agentrepo/runner.json`。将 [配置示例](<../deploy/runner/runner-config.example.json>)复制到新建的私有目录后填写；实际 JSON 路径需展开成绝对路径。二进制使用系统管理员或用户可信安装的位置，Runner 数据目录只授予当前用户。

```sh
# 仅用于首次创建新配置；不要覆盖已有配置。
install -d -m 0700 "$HOME/.config/agentrepo"
install -m 0600 deploy/runner/runner-config.example.json "$HOME/.config/agentrepo/runner.json"
# 先编辑 JSON，替换用户、地址与路径占位符，再进行配对。
python3 scripts/runner/posix/runnerctl.py pair --config "$HOME/.config/agentrepo/runner.json"
# Ctrl+C 正常结束前台配对后：
python3 scripts/runner/posix/runnerctl.py install --config "$HOME/.config/agentrepo/runner.json"
python3 scripts/runner/posix/runnerctl.py status --config "$HOME/.config/agentrepo/runner.json"
python3 scripts/runner/posix/runnerctl.py stop --config "$HOME/.config/agentrepo/runner.json"
python3 scripts/runner/posix/runnerctl.py start --config "$HOME/.config/agentrepo/runner.json"
python3 scripts/runner/posix/runnerctl.py uninstall --config "$HOME/.config/agentrepo/runner.json"
```

工具安装稳定脚本副本并生成 `~/.config/systemd/user/agentrepo-runner.service`，模板见 [用户服务模板](<../deploy/linux/agentrepo-runner.service.in>)。模板用于说明生成契约，不应直接带占位符安装。稳定工具与归属收据保存在 `~/.local/share/agentrepo/runner-tools`，其中 `ownership.json` 记录配置、旧路径快照和资源摘要。不得手工修改收据绕过校验。不覆盖已有的无归属 unit 或管理员 drop-in。前台 Runner 使用 exec，网络断开由 Runner 自己重连；`Restart=no` 避免异常退出后不停申请新 runtime。

### 5.2 namespace 与服务停止策略

提供独立的预检操作，**本次没有执行**：

```sh
python3 scripts/runner/posix/runnerctl.py preflight --config "$HOME/.config/agentrepo/runner.json"
```

Linux user/PID namespace 不足时应明确诊断。这个预检不是对真实 Worker/CLI/模型恢复能力的认证；通过也不能升级原生检查点的可信等级。Ubuntu 的 AppArmor、容器 seccomp 等可能需要管理员针对二进制放行，工具不自动全局禁用安全功能。测试容器只用 `seccomp=unconfined` 开放嵌套 user/PID namespace，不用 privileged、宿主机 PID namespace 或 Docker socket。Linux 未配置桌面原生终端（`--native-terminal` 会报错），只能用网页终端。不把 Hub 的 ProtectHome/namespace 限制复制到 Runner 单元。

用户服务通常随用户会话运行。若希望退出会话后保持用户管理器，需要由管理员评估是否启用 `loginctl enable-linger <用户>`，这不是脚本的默认动作。

停止优先通过本工具。unit 使用 `ExecStop` 请求现有 `runner-stop`，并采用 `KillMode=none`、`SendSIGKILL=no`，避免停止失败时强行终止受管进程。**`KillMode=none` 在 systemd 中存在弃用警告，这是刻意的安全取舍，需在目标发行版验收。** 若 systemd 显示作业失败/inactive 但本地停止证明不成立，仍须保留证据、人工处理，不能据此卸载或升级；不支持该停止语义的平台不得换成默认强杀策略悄悄继续。

## 6. macOS LaunchAgent

需要 Python 3 和当前登录的 GUI 用户会话，不能用 sudo/root 或 SSH-only 会话冒充 GUI 登录。Python 3 不一定由系统预装，应从可信来源准备好。二进制信任、签名和公证属于发布问题；工具不自动去除 quarantine，不关闭 Gatekeeper。

默认配置：`~/Library/Application Support/AgentRepo/runner.json`，JSON 中仍填写展开后的绝对路径。

```sh
# 仅用于首次创建新配置；不要覆盖已有配置。
install -d -m 0700 "$HOME/Library/Application Support/AgentRepo"
install -m 0600 deploy/runner/runner-config.example.json "$HOME/Library/Application Support/AgentRepo/runner.json"
# 先编辑成 macOS 的真实绝对路径，再进行配对。
python3 scripts/runner/posix/runnerctl.py pair --config "$HOME/Library/Application Support/AgentRepo/runner.json"
python3 scripts/runner/posix/runnerctl.py install --config "$HOME/Library/Application Support/AgentRepo/runner.json"
python3 scripts/runner/posix/runnerctl.py status --config "$HOME/Library/Application Support/AgentRepo/runner.json"
python3 scripts/runner/posix/runnerctl.py stop --config "$HOME/Library/Application Support/AgentRepo/runner.json"
python3 scripts/runner/posix/runnerctl.py start --config "$HOME/Library/Application Support/AgentRepo/runner.json"
python3 scripts/runner/posix/runnerctl.py uninstall --config "$HOME/Library/Application Support/AgentRepo/runner.json"
```

工具生成 `~/Library/LaunchAgents/com.agentrepo.runner.plist`，参数使用 plist 数组而非 shell 拼接，参考 [LaunchAgent 模板](<../deploy/macos/com.agentrepo.runner.plist>)。模板只是说明生成契约，不直接 bootstrap 占位符文件。稳定工具和 `ownership.json` 位于 `~/Library/Application Support/AgentRepo/runner-tools`；日志位于该工具目录下的私有 `logs`。`RunAtLoad=true`、`KeepAlive=false`，不因异常退出自动反复重启。停止时先禁用未来触发，再请求 Runner 正常停止，成功后才卸载当前 launchd 作业；失败保留登记和证据。

**当前 macOS 受管进程树监督未实现，只能观察上传历史。** 注册成功或上传历史成功均不能证明可以从网页启动或恢复 Agent。

## 7. 升级、配置变更和卸载

1. 保留当前配置和固定版本二进制的来源记录；先用现有配置执行 `stop`。
2. 必须有明确停止证明。失败则停止升级，检查本地持久证据和 Hub 的运行权状态；不要直接覆盖 exe 或“删除数据重新来”。
3. 停止确认后，若要改变配置内容或更新安装工具，先 `uninstall` 保留数据和收据，再更换经过验证且与 Hub 兼容的二进制、编辑原配置路径，重新 `install`。如果只重新启动同一配置，用 `start`。运行中的已安装脚本不应直接用另一工作区版本覆盖。
4. 异常退出后要求管理员确认 runtime replacement 的，继续使用同一设备身份完成协议处理；不得自动生成新设备规避。
5. 卸载只撤销自启项，保留数据、设备身份、配置、日志和工具收据。删除这些内容是独立的用户操作，不包含在 `uninstall` 里。

卸载 Runner 不自动撤销 Hub 设备令牌或 Tailscale 设备；需要管理员在对应系统另外撤销。管理器状态不证明业务在线，日志分享前应脱敏，尤其不要输出整个 `runner/control.json` 或 `runner/device.json`。Windows/macOS 日志可能持续增长；轮换和保留由用户明确安排，不在安装/卸载时自动截断或删除停止证据。

## 8. 人工验收清单（全部未执行）

在独立主机登记平台版本、源码 commit、二进制摘要及脱敏证据；当前实现未运行任何检查，评审不能把以下事项视为已通过：

- [ ] 三平台首次配对、正常停止、注册、登录后自启及暂时断网恢复。
- [ ] 重复安装不重复登记，未知归属资源拒绝覆盖；并发安装/停止/触发不造成双开。
- [ ] Windows E 盘、中文、空格、参数转义和用户 ACL；策略限制时明确失败，无自动提权。
- [ ] JSON 不能携带秘密或可执行片段；自启任务/unit/plist/日志不保留配对码。
- [ ] Linux namespace 被拒绝时明确提示，不自动改变 AppArmor/sysctl；停止失败后不强杀。
- [ ] macOS GUI 账户正确、历史上传可用、执行能力不被夸大。
- [ ] 停止超时、控制端点缺失、异常退出与 runtime replacement 均保留证据，不绕过协议。
- [ ] 卸载前确认停止；卸载和安装回滚不删除原生记录、持久数据、无关资源。
- [ ] 可从稳定工具副本启动，不依赖原源码目录；配置摘要变动时拒绝静默使用旧登记。

#63 在代码评审和真实三平台验收证据齐备前保持开放。Tailscale 连通、手机网页体验及原生会话可信恢复另按对应部署/协议验收，不由本工具替代。
