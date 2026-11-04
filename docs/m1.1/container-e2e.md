# 宿主机 Hub 与双容器 Runner 端到端测试

Hub 使用宿主机 Windows 二进制和独立 SQLite/CAS；两个 Linux Runner 容器通过 `host.docker.internal` 连接。默认页面为 <http://127.0.0.1:17433>，测试密码默认 `123456`，可通过 `AGENTREPO_ADMIN_PASSWORD` 覆盖。测试不接入用户现有 Hub、数据库或原生 home。

## 运行

需要 Go、Node、已安装的 `web/node_modules`、Chrome（或 `PLAYWRIGHT_CHANNEL` 指定的浏览器）及 Docker Desktop Linux 引擎。默认不下载 Agent 或调用模型。

本地目录只在连接确认或 Hub 请求时发现；自动测试另外创建第 80 个候选，验证它跨过定时推进周期仍不可见，只有点击 Hub 刷新后才出现。监听中的已知文件仍持续同步历史。

```powershell
$env:E2E_RUN = 'trial-01'
make e2e-containers

# 仅启动环境，手工从 Hub 页面选择导入、执行
make e2e-containers-up
make e2e-containers-logs
make e2e-containers-down
```

也可直接运行 `node scripts/container-e2e.mjs test|up|logs|down`。`E2E_PORT` 可修改默认端口 17433，`E2E_RUN` 决定隔离项目名与数据目录。自动测试要求新数据；重新测试时先停止当前测试环境，再使用新的 `E2E_RUN`。不自动删除已有数据库或卷。

成功或失败都会保留宿主机 Hub 和容器，方便观察。报告、截图、Hub 日志保存在 `work/container-e2e/<E2E_RUN>/`；失败时额外保存 Runner 日志。`stack.env` 中的一次性配对码在接入成功后清除；持久设备令牌留在各自数据卷，不进入报告。

两个 Runner 各有独立的 `/state` 与 `/native` 卷，工作目录自动分配；未挂载宿主机用户目录。A 首次生成 79 个合成 Claude 原生会话，B 初始为空。通过 `docker compose -f tests/container/compose.yaml --env-file work/container-e2e/<run>/stack.env ...` 可单独观察、重启或停止 Runner。

## 测试边界

测试通过真实 Hub HTTP API、控制连接、浏览器 WebSocket、Worker/PTY、SQLite、CAS 和原生文件恢复链路推进，不直接写数据库、不替换协议服务。假 Agent 使用支持的 Claude JSONL 格式，将终端输入追加到原生会话文件，提供版本与测试认证输出。

覆盖：候选发现与未选会话隔离、重复导入、观察租约、后台推送、Runner 重启、断网补传、停止监听保留数据、执行租约升级、重复启动幂等、终端输入、运行中禁止解除监听或直接换 Runner、正常停止与检查点、在线观察者让出责任、换 Runner 恢复、来源离线时继续执行、云端空会话首次输入和物理 Copy 绑定。另验证目标没有本地 Copy、来源已离线时，仍能从 Hub 检查点物化并继续输入。

它验证合成 Agent 下的平台端到端行为，不代表真实 Codex/Claude 登录、模型上下文续聊或原生会话占用认证已验证。原生占用仍沿用已授权的 Worker-ready 临时策略。

## Linux 进程树监督

每个 Run 在 exec Worker 前创建独立 user/PID namespace。Worker 是 namespace init（PID 1）；Linux 在 init 退出时终止该 namespace 的全部剩余进程，包括 `setsid`、双重 fork 和嵌套 namespace 后代。监督者在回收 init 后才报告零活跃进程，停止证明使用 `linux-pid-namespace`，不伪装成 Windows Job。

`Active` 对存活的 namespace 返回保守的非零值，不是进程总数。权限不足时拒绝启动，不退化成只杀父进程或进程组。非 Linux/Windows 平台仍拒绝受管执行。Linux 桌面原生终端尚未配置，使用网页终端。

测试 Compose 使用 `seccomp=unconfined` 以允许嵌套 user/PID namespace，不使用 privileged、宿主机 PID namespace 或 Docker socket。实际部署应提供允许这些 namespace 系统调用的策略；未开放时会收到明确启动错误。单独运行内核监督回归：

```powershell
docker run --rm --security-opt seccomp=unconfined `
  --mount type=bind,source=E:/project/AgentRepo,target=/src `
  --mount type=volume,source=agentrepo-e2e-gomod,target=/go/pkg/mod `
  --workdir /src --env AGENTREPO_TEST_PID_NAMESPACE=1 `
  golang:1.25.13 go test -count=1 ./internal/platform/processjob
```

该回归验证强制停止与自然退出两种路径，并故意创建脱离进程组的子进程，在外层确认后代已经消失。

## 本机执行记录（2026-11-03）

`E2E_RUN=validation` 已完成 14 个端到端检查，全部通过；79 个候选中只导入 1 个，A 受管启动单次观测为 409 ms。两个最终云端会话分别有 7 条和 2 条历史，均正常停止并恢复观察租约。环境执行 `down` 后再次 `up`，历史与监听关系保留，两个 Runner 均恢复在线。

Windows 与 Linux 的相关 Go 回归、指定源码包的 `go vet`、10 项前端 Playwright 回归通过。Linux 停止测试还覆盖双重 fork 后脱离进程组的孤儿后代。原始逐项结果、最终协议快照和蓝/绿租约截图位于 `work/container-e2e/validation/`。单次启动时间仅为本机场景观测，不是性能基准；真实 Agent 与模型续聊尚未验证。
