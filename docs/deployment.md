# 部署：自托管 Hub（原生 HTTPS、同机反代或 Tailscale）

本说明对应 [#62](https://github.com/Slion2C/CCMemory/issues/62)，属于 [#61 部署方案](https://github.com/Slion2C/CCMemory/issues/61)。提供 Ubuntu 24.04/systemd Hub 配置、维护窗口备份与恢复流程；不是已经完成的生产验收报告。

**本文命令均为人工操作示例，本次未执行安装、构建、测试或部署检查。真实 Linux 重启、WebSocket/SSE/分片传输、手机访问和灾难恢复均待验收。没有真实证据前，#62 保持打开。** 部署可用不等于原生 Agent 跨设备恢复已经可信，后者见 [#42](https://github.com/Slion2C/CCMemory/issues/42)、[#55](https://github.com/Slion2C/CCMemory/issues/55)。

## 1. 选择拓扑

| | A：共享 Hub | B：个人自托管 |
| --- | --- | --- |
| Hub 在哪里 | 维护者的一台 Linux 云服务器 | 用户自己的电脑 |
| Runner 在哪里 | 每台实际运行 Agent 的电脑 | 与 Hub 同机，使用不同数据目录 |
| Tailscale 账号 | 云服务器加入维护者的 tailnet；成员用自己的账号接受节点共享，或加入团队 tailnet | 电脑与手机使用用户自己的账号 |
| 手机需要什么 | Tailscale App + 浏览器 + Hub 登录凭据 | 同左，不需要云服务器或公网 IP |
| 电脑离线后 | 手机可查看已同步到 Hub 的内容，不能在离线电脑执行任务 | Hub 也离线，手机无法访问 |
| 管理边界 | 维护者管理配对与仓库授权，不是多租户 SaaS | 用户管理自己的设备 |

```text
A：手机浏览器 ── Tailscale HTTPS ── 云服务器 Serve ── 127.0.0.1:7433 Hub
                                              ↑
                       各电脑 Runner ── HTTPS/WSS ┘

B：手机浏览器 ── Tailscale HTTPS ── 电脑 Serve ── 127.0.0.1:7433 Hub
                                                              ↑
                                     同机 Runner ── 回环 HTTP ┘
```

手机不运行 Runner 或 Agent CLI。网页终端操作的是支持受管执行的电脑上的 Agent，不是在手机恢复或执行会话。

第三种拓扑是 **C：Hub 原生 HTTPS**：

```text
浏览器 / Runner ── HTTPS/WSS ── 服务器 Hub:443（原生 TLS）
```

它不需要 Tailscale、SSH 隧道或额外反向代理，但必须显式配置证书、监听地址和精确的 `public-origin`。默认仍是回环 HTTP，不能把未加密的 Hub 直接暴露到网络。

### 为什么不需要电脑有公网 IP

Tailscale 设备主动联系协调服务，交换连接信息，尝试 NAT 穿透后的 WireGuard 直连；不能直连时由中继转发端到端加密流量。电脑和手机均无公网 IP 也可能连接，**但不能保证每种防火墙/NAT 环境都能直连或达到指定延迟**。排查时人工使用 `tailscale status`、`tailscale ping <设备名>`、`tailscale netcheck`，区分直连与中继；手机流量网络也要实测。

云服务器只是一种可选的 Hub 承载方式，不是每位用户的前提。中继节点位置、Peer Relay、自建 DERP 与跨 tailnet 共享的限制可能变化，请参照 [Tailscale 连通性文档](https://tailscale.com/docs/reference/connection-types)、[Peer Relay](https://tailscale.com/docs/features/peer-relay)、[自建 DERP](https://tailscale.com/docs/reference/derp-servers/custom-derp-servers)。不要把自建中继当作共享场景下已验证的通用解决办法。

费用、成员计数和商业使用条件以 [Tailscale 当前定价](https://tailscale.com/pricing)及账号套餐为准，本文不承诺免费人数或跨团队免费使用。团队成员与节点共享接收者不是同一种归属关系。

## 2. 安全边界与工作范围

- 只暴露 **`hub` 模式**；`local` 无登录认证，禁止通过 Serve、Funnel、端口转发或反向代理暴露。
- Hub 默认只监听 `127.0.0.1`。使用 Tailscale Serve/同机反代时，配置精确的 `AGENTREPO_PUBLIC_ORIGIN=https://<域名>` 并显式启用 `AGENTREPO_TRUST_SAME_HOST_PROXY=true`（旧名 `AGENTREPO_TRUST_TAILSCALE_SERVE` 仍兼容）；外部 Origin 不含路径、查询或通配符。
- 使用原生 HTTPS 时，非回环监听必须同时提供 `--tls-cert`、`--tls-key` 和精确的 HTTPS `public-origin`；禁止明文公网监听。
- 不启用 Funnel；Tailscale 网络认证或反向代理都不能代替 Hub 登录、设备令牌和仓库授权。
- 不把管理员口令、配对码、访问令牌、设备令牌或 Agent 登录凭据提交到仓库或写进日志。Hub 数据和备份包含敏感历史及认证状态，应限制访问并加密异地副本。
- Tailscale 登录、共享、ACL、HTTPS、密钥过期设置均由管理员手动处理；不自动关闭密钥过期，不自动改系统休眠、AppArmor 或现有 tailnet 策略。
- [#65](https://github.com/Slion2C/CCMemory/issues/65)负责 Cookie/限流/令牌管理等加固；[#66](https://github.com/Slion2C/CCMemory/issues/66)负责协议兼容门禁。未完成前按受控试用处理，不能据此开放公网或宣称多团队隔离已经完成。

## 3. 从固定源码构建

先选定并记录一个经过评审的完整 commit，使用干净的专用源码目录。Hub 和 Runner 从同一源码版本构建；目前不要依赖混用版本的兼容性。以下仅是构建示例，不是执行记录，也不引入发布 CI：

```sh
# 在已获取的专用克隆中，用实际完整 commit 替换占位符。
git checkout --detach <PINNED_FULL_COMMIT>
# 使用该提交锁定的前端依赖，重新构建，避免内嵌旧 web/dist。
(cd web && npm ci && npm run build)
go mod download
mkdir -p bin
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
  go build -trimpath -o bin/agentrepo ./cmd/agentrepo
sha256sum bin/agentrepo
```

使用满足该提交模块要求的 Go 和前端工具版本，并记录版本、commit、产物 SHA-256；arm64 服务器改用 `GOARCH=arm64`。交叉编译成功不等于原生平台启动或真实 Agent 恢复成功。多平台发布、`--version` 与正式产物校验由 [#64](https://github.com/Slion2C/CCMemory/issues/64)推进。

## 4. Ubuntu 24.04 Hub 安装约定

本节只针对 Linux/systemd Hub。先备份现有安装，人工确认无同名用户/配置冲突。下面的复制命令用于**首次安装**，不要原样重跑覆盖已修改配置或运行中的二进制。

| 项目 | 约定 |
| --- | --- |
| Hub 系统用户/组 | `agentrepo`，不可登录，不使用 root 运行 Hub |
| 二进制 | `/usr/local/bin/agentrepo`，root 持有 |
| Hub 数据目录 | `/var/lib/agentrepo`，`agentrepo` 私有 |
| 配置目录 | `/etc/agentrepo`，root 管理 |
| Hub 环境配置 | `/etc/agentrepo/hub.env` |
| 备份环境配置 | `/etc/agentrepo/backup.env` |
| 备份脚本 | `/usr/local/libexec/agentrepo/backup-hub.sh` |
| 备份根目录 | `/var/backups/agentrepo`，root 持有，权限 `0700` |

数据、备份、临时恢复工作区必须互不包含，均为本地 POSIX 文件系统上的真实目录，路径及目录树不使用符号链接。不支持把 SQLite/CAS 放在网络共享上。备份配置中的二进制与目录须为已存在的规范化绝对路径，不能含符号链接路径组件；源数据目录及其 `hub` 子目录由 `agentrepo` 持有、权限 `0700`，备份根目录由 root 持有、权限 `0700`，这些配置路径的祖先也必须受信且不可被 group/world 写入。检查挂载和磁盘容量时尤其注意数据盘是否确实挂载，避免误写系统盘。

### 4.1 创建目录并安装文件（人工）

依实际主机准备 Bash、systemd、util-linux（`flock`、`runuser`）、GNU coreutils、Python 3（解析并判断 JSON 报告），以及备份脚本声明的工具。下列命令在专用源码目录运行：

```sh
sudo useradd --system --user-group --home-dir /var/lib/agentrepo \
  --shell /usr/sbin/nologin agentrepo
sudo install -d -o agentrepo -g agentrepo -m 0700 /var/lib/agentrepo
sudo install -d -o root -g root -m 0700 /etc/agentrepo /var/backups/agentrepo
sudo install -d -o root -g root -m 0755 /usr/local/libexec/agentrepo
sudo install -o root -g root -m 0755 bin/agentrepo /usr/local/bin/agentrepo
sudo install -o root -g root -m 0755 scripts/deployment/backup-hub.sh \
  /usr/local/libexec/agentrepo/backup-hub.sh
sudo install -o root -g root -m 0600 deploy/linux/hub.env.example /etc/agentrepo/hub.env
sudo install -o root -g root -m 0600 deploy/linux/backup.env.example /etc/agentrepo/backup.env
sudo install -o root -g root -m 0644 deploy/linux/agentrepo-hub.service \
  deploy/linux/agentrepo-backup.service deploy/linux/agentrepo-backup.timer \
  /etc/systemd/system/
```

源码配套文件：[Hub 单元](<../deploy/linux/agentrepo-hub.service>)、[Hub 环境模板](<../deploy/linux/hub.env.example>)、[备份脚本](<../scripts/deployment/backup-hub.sh>)、[备份单元](<../deploy/linux/agentrepo-backup.service>)、[备份 timer](<../deploy/linux/agentrepo-backup.timer>)、[备份环境模板](<../deploy/linux/backup.env.example>)。

### 4.2 配置与启用（人工）

编辑 root 私有的环境配置，不把真实口令直接写进终端命令历史。Hub 配置字段：

```sh
AGENTREPO_ADMIN_PASSWORD=<独立的长随机管理员口令>
AGENTREPO_PUBLIC_ORIGIN=https://<Hub域名>
# 使用同机 Caddy/nginx/Tailscale Serve 时：
AGENTREPO_TRUST_SAME_HOST_PROXY=true
# 或使用原生 TLS 时改为：
# AGENTREPO_LISTEN_HOST=0.0.0.0
# AGENTREPO_TLS_CERT=/etc/agentrepo/tls/fullchain.pem
# AGENTREPO_TLS_KEY=/etc/agentrepo/tls/privkey.pem
```

备份配置字段如下，值与安装路径一致：

```sh
AGENTREPO_BIN=/usr/local/bin/agentrepo
AGENTREPO_DATA_DIR=/var/lib/agentrepo
AGENTREPO_BACKUP_DIR=/var/backups/agentrepo
AGENTREPO_USER=agentrepo
AGENTREPO_HUB_SERVICE=agentrepo-hub.service
# 可选：只有存在可靠的二进制源码元数据时才填写实际 commit。
AGENTREPO_SOURCE_COMMIT=unknown
```

可选 `AGENTREPO_SOURCE_COMMIT` 只接受可靠的完整 40/64 位十六进制 commit 标识，否则保留 `unknown`；不要把构建源码目录的 HEAD 当成已安装二进制来源。备份配置由 systemd 注入环境，脚本不会自行 source 环境文件，人工备份也应通过 `systemctl start agentrepo-backup.service` 触发。

模板占位符必须先填写。Hub 单元以 `agentrepo` 启动 `agentrepo hub --port 7433 --data-dir /var/lib/agentrepo`；备份单元以 root 做维护协调，实际数据库/CAS 操作以 `runuser` 切换到 `agentrepo`。这两个单元不能交换运行身份。

```sh
sudo systemctl daemon-reload
sudo systemctl enable --now agentrepo-hub.service
# 第一次手工备份成功并完成恢复演练后，才启用自动备份。
sudo systemctl start agentrepo-backup.service
sudo systemctl enable --now agentrepo-backup.timer
```

不要在未填写凭据、未检查维护窗口与异地存储前启用 timer。timer 按 UTC 每天 03:00 触发、随机延迟最多 15 分钟，并启用 Persistent（停机期间错过的任务可能在恢复后补跑）；不要误认为按本地时间触发或重启后一定不会立即备份。首次启动失败应阅读本机 journal 并保留证据；分享日志前脱敏。未配置原生 TLS 或反代时，Hub 仍只在回环可用，不应为排查直接放开监听地址。

### 4.3 原生 HTTPS 直连（可选）

如果服务器有可用的证书，可以让 Hub 自己终止 TLS，不再依赖 Caddy/nginx/Tailscale：

```sh
agentrepo hub \
  --listen-host 0.0.0.0 \
  --port 7443 \
  --data-dir /var/lib/agentrepo \
  --tls-cert /etc/agentrepo/tls/fullchain.pem \
  --tls-key /etc/agentrepo/tls/privkey.pem \
  --public-origin https://hub.example.com:7443
```

要点：

- 非回环监听缺少 TLS 或 `public-origin` 会在打开数据库前失败；
- 证书必须包含 `public-origin` 的主机名，且必须在有效期内；
- 证书更新后需要重启 Hub；
- 防火墙只开放实际 HTTPS 端口，不能同时开放明文 HTTP 端口；
- Runner 使用 `--hub-url https://hub.example.com:7443`，控制、终端和 Blob 会自动走 HTTPS/WSS；
- 此时不要同时启用 `--trust-same-host-proxy`，直接 TLS 与同机代理信任互斥。

如果坚持用同机 Caddy/nginx/Tailscale Serve 终止 TLS，则 Hub 保持回环监听，并启用 `AGENTREPO_TRUST_SAME_HOST_PROXY=true`。

## 5. Tailscale 接入（全部手动）

**本任务不为当前主机登录 Tailscale，也不执行 Serve 或修改策略。**

1. 安装并登录官方 Tailscale 客户端。个人模式电脑/手机使用自己的账号；共享 Hub 使用维护者账号，成员各自登录后接受共享。按 [节点共享文档](https://tailscale.com/docs/features/sharing)确认用户身份、设备 tag 和接收资格等限制，不假设所有跨 tailnet 组合均可用。
2. 查看机器的完整 `*.ts.net` 名称，开启所需 MagicDNS/HTTPS 功能；证书透明日志会公开证书域名，机器命名不要包含敏感信息。参考 [Serve 文档](https://tailscale.com/docs/features/tailscale-serve)。
3. 将 Hub 的 `AGENTREPO_PUBLIC_ORIGIN` 填成这个 HTTPS Origin，显式配置 `AGENTREPO_TRUST_SAME_HOST_PROXY=true`（旧名 `AGENTREPO_TRUST_TAILSCALE_SERVE` 仍有效），再人工重启 Hub。HTTPS 外部来源缺少该同机代理信任配置会在打开数据库前拒绝启动；此设置不信任任意转发头，也不自动登录 Tailscale 用户。
4. 在 Hub 主机执行以下示例，只代理已确认是 `hub` 的回环端口：

```sh
sudo tailscale serve --bg 7433
sudo tailscale serve status
```

5. 不执行 `tailscale funnel`。确认没有此前遗留的公网 Funnel 映射。重启后是否保持 Serve 配置列入人工验收，不把命令返回成功等同于手机可访问。
6. 密钥到期可能影响无人值守访问，由管理员选择保留到期和轮换，或经风险评估在后台调整单台设备设置；脚本不自动关闭到期。

### 5.1 最小权限 ACL/Grants 示例

先确认当前策略和 Hub 的**实际 Tailscale IP**。下例只表示需要添加的精确授权片段，`100.101.102.103` 必须替换成实际 Hub IP，不是完整策略：

```json
{
  "src": ["autogroup:shared"],
  "dst": ["100.101.102.103"],
  "ip": ["tcp:443"]
}
```

把片段人工合并进已有 `grants` 数组，并按实际成员身份补充团队内部授权；不复制空白策略替换整个 tailnet，不给共享用户写 `dst: ["*"]`。授权规则是**累加**而不是“更具体的规则覆盖旧规则”：必须同时移除/缩小任何已允许这些用户访问 Hub 其他端口的旧 permissive `acls`/`grants` 路径，否则新片段不能限制它们。不要因此删除无关业务策略；管理 SSH 与业务访问分开授权。

云安全组不开放 7433；SSH 限制管理员来源。若为了改善直连单独开放 Tailscale UDP 端口，按所用客户端和网络文档确认，既不保证穿透成功，也不开放应用 HTTP 端口。

### 5.2 Hub 业务登录与设备配对

- 管理员口令不分给普通成员。成员使用管理员签发的限定仓库令牌；Tailscale 用户能连上 HTTPS 不代表自动登录。
- 配对码只用于首次接入，后续自启使用本机持久设备令牌；不要把一次性码写进长期 unit、计划任务或日志。
- 访问令牌与设备配对必须显式选择稳定仓库范围，全部仓库需要额外确认。管理员访问令牌页面可以签发、列出元数据和撤销；明文只显示一次。撤销访问令牌同时使派生网页登录失效，不自动撤销独立设备令牌。迁移与代理边界详见 [认证安全与升级](<authentication-security.md>)，仍须完成 #65 的实际验收，不能据此向不信任团队授予全局权限。
- 不自动信任请求中的 Tailscale 身份头以绕过登录；可信代理身份映射需要单独设计和验证。

### 5.3 代理与 tailnet 分流

Tailscale 控制面和 tailnet 数据必须分开处理：

- **控制面**可以经本机 HTTP(S) 代理，例如 `http://127.0.0.1:7899`；
- **tailnet 数据**必须直连，不能交给普通代理。

服务代理环境示例：

```text
HTTP_PROXY=http://127.0.0.1:7899
HTTPS_PROXY=http://127.0.0.1:7899
NO_PROXY=100.64.0.0/10,fd7a:115c:a1e0::/48,localhost,127.0.0.1,::1
```

控制面代理应只监听回环地址，并限制目标为 Tailscale 域名；不要把普通互联网流量交给它。代理进程应随用户登录自动启动并守护重启，否则 Hub 所在电脑重启后 Tailscale 控制面可能离线，表现为 `fetch control key ... context deadline exceeded`。

另一台电脑的 Clash/FlClash 规则必须把 tailnet 放到直连之前，例如：

```yaml
rules:
  - DOMAIN-SUFFIX,ts.net,DIRECT
  - IP-CIDR,100.64.0.0/10,DIRECT,no-resolve
  - IP-CIDR6,fd7a:115c:a1e0::/48,DIRECT,no-resolve
  - PROCESS-NAME,Tailscale.exe,DIRECT
```

同时把 `.ts.net` 从 fake-IP 中排除：

```yaml
dns:
  fake-ip-filter:
    - "+.ts.net"
```

如果启用了 TUN，需把 `100.64.0.0/10` 和 `fd7a:115c:a1e0::/48` 加入路由排除；否则浏览器即使能 `tailscale ping`，仍可能被代理接管而打不开 `*.ts.net`。不要用 hub 的 Tailscale IP 直接访问，必须使用精确的 MagicDNS HTTPS Origin。

诊断脚本：

```powershell
pwsh -File scripts/deployment/check-tailscale-serve.ps1 -Origin https://<机器名>.<tailnet>.ts.net
```

脚本只读检查 Tailscale、Serve、MagicDNS、控制面代理端口、Hub loopback 和 HTTPS 入口，不修改系统。手工用 PowerShell/curl 验证时必须绕过系统代理，否则会走代理并误报失败：

```powershell
Invoke-WebRequest https://<origin>/api/auth/status -NoProxy
curl.exe --noproxy "*" https://<origin>/api/auth/status
```

## 6. Runner、个人电脑与手机

Runner 配对、自启与停止按 [Runner 安装](runner-installation.md) 使用 `runnerctl pair` / `install`；不要在命令行输入配对码，以免进入 shell 历史。

运行账号必须拥有正确的用户 home、工作区权限和本机 Agent 登录状态。必要时通过 `--codex-bin` / `--claude-bin` 指定实际入口。令牌保存在 Runner 数据目录中，目录不得共享给其他用户。

个人模式在电脑上分别启动 Hub 和 Runner，二者**必须使用不同数据目录**；Runner 可连 `http://127.0.0.1:7433`，手机仍经 Serve 的 HTTPS 入口。不能用默认 `local` 代替 Hub 暴露。Local 页面顶栏的「启动 Hub」可以一键启动同机 Hub（独立端口/数据目录、需输入管理员口令），但它只负责启动 Hub 与打开登录页，不会自动启动 Runner 或完成配对；自动配对仍由 [#67](https://github.com/Slion2C/CCMemory/issues/67) 后续实现。

各平台自启、停止与升级见 [Runner 安装](runner-installation.md)。Linux 受管执行还需要 user/PID namespace；AppArmor 的 per-binary 放行方案由后续任务审查，本文不自动执行全局 sysctl 或禁用 AppArmor。macOS 不具备现有可证明的受管进程树监督时，只承诺观察上传边界，不承诺网页受管执行。正常停止 Runner 见 [runner-stop](<design/runner-stop.md>)。

手机安装 Tailscale 并保持连接，然后在浏览器打开完整 Hub HTTPS 地址并用 Hub 凭据登录；共享接收者使用完整域名。手机 VPN 与其他 VPN 应用可能冲突，需依系统实际配置处理。电脑断电、网络中断或休眠时，不能指望浏览器继续执行任务；不自动修改用户电源策略。手机端输入法、软键盘、窗口尺寸及终端输入必须在 iOS/Android 真机验收。

## 7. 一致性备份协议

### 7.1 维护窗口与锁

[备份脚本](<../scripts/deployment/backup-hub.sh>)由 root 编排：记录 Hub 是否最初 active；若 active 则停止，随后在源数据的 `server.lock` 上持有 **Linux `flock`**，覆盖数据库备份和 CAS 复制的整个维护窗口。当前二进制的 `backup` 命令本身不持有数据目录锁，因此不能去掉外层锁或以单独运行 `backup` 冒充一致性备份。

数据库和 CAS 操作通过清理环境的 `runuser` 以 `agentrepo` 身份执行。因为 root `0700` 备份根目录不可由该用户遍历，采集与恢复校验使用 `/var/tmp/agentrepo-backup.XXXXXXXX` 形式的私有临时工作区（初始由 `agentrepo` 持有、权限 `0700`），不要求放宽备份根目录。

数据/CAS 复制结束、释放源锁后，只恢复脚本开始时 active 的 Hub；原本 inactive 的服务不能被脚本擅自启动。脚本继续在临时工作区用当前二进制执行 `restore` 和离线 `verify`，解析报告的 `integrityCheck`、`foreignKeyCheck` 与 `ok`，不能只相信 CLI 退出码。恢复校验 scratch 不发布。通过后 root 冻结工作区所有权，将白名单文件和对象复制进备份根目录下 root 持有的 `.incomplete.*`，最后才原子发布成品目录。任何重启失败、验证失败或发布失败都应当保留错误并报告，不能把“已重启”当作“备份成功”。

预留临时恢复数据、工作副本与最终 CAS 副本的磁盘空间，发布复制期间会有多份内容对象，不仅是单份数据库大小。成功时脚本仅在校验路径前缀、所有权和精确 realpath 后清理自己创建的私有 scratch；失败 scratch 保留为 root `0700` 并在错误中报告路径。

**维护期间禁止任何绕过同一个 `server.lock` 的 GC、内容删除、数据库改写、迁移或手动复制覆盖。** `flock` 是协作式保护，不会阻止无视该锁的 root/外部工具。不得替换/删除锁文件以绕过正在运行的维护。自动 timer、人工维护和升级必须避免相互竞争；若锁忙，按脚本错误处理，不强制接管。

源数据、备份根目录均不得有符号链接，必须在本地 POSIX 文件系统且互不嵌套。备份原子目录发布要求暂存目录和最终目录位于同一备份文件系统。不要把这个流程改写为“在线导出数据库后随意 rsync CAS”；那无法保证没有清理窗口造成对象缺失。

### 7.2 成品目录契约

备份根目录为 root `0700`。成品使用唯一 UTC 名称，以实际脚本输出为准，不硬编码时间后缀解析。成品至少包含：

```text
/var/backups/agentrepo/<UTC唯一名称>/
├── database.sqlite
├── objects/
├── SHA256SUMS
├── manifest.txt
├── backup-report.json
├── restore-report.json
├── verify-report.json
└── COMPLETE
```

- `manifest.txt` 使用 `format_version=1`，记录 UTC 时间、`binary_sha256`；若没有可靠源码元数据则 `created_from_commit=unknown`，不能从操作目录猜测二进制源码提交。
- `SHA256SUMS` 覆盖数据库、对象文件、manifest、三份报告及 `COMPLETE`；`COMPLETE` 只在临时恢复验证通过后、生成校验和与最终 rename 前生成。因此**只有最终成品目录且含标记**才是候选备份；存在标记也不能跳过报告与校验和。
- `.incomplete.*` 为失败/进行中的发布暂存目录，**即使含 COMPLETE 也永远不是有效恢复来源**，不会自动清理，不要当作成品同步或恢复。管理员确认无活动操作、调查失败证据后再决定保留与清理，本说明不提供自动删除命令。
- 检查脚本退出状态与报告后，将成品连同清单/标记复制到异地加密存储。仅本机同盘副本不能抵御主机丢失。保留策略和异地传输由运维明确配置，不自动删除旧快照。
- 哈希校验用于发现损坏，不是来源认证；备份必须来自可信受控存储，不能把攻击者提供的清单当成签名。

### 7.3 验证不等于原生可恢复

`restore`/`verify` 的成功只支持对应的 SQLite/CAS 结构、引用和对象完整性结论。备份不包含用户的原生 Agent 认证凭据，也不保证真实 CLI 版本能续聊、跨路径恢复或取得独占运行权。外部 Git 仓库、隐藏 checkpoint 引用、LFS/子模块等不是这些文件的组成部分，必须单独保全与巡检。不得把 DB/CAS 校验报告标为原生检查点已验证可恢复。

## 8. 人工恢复演练与切换

**只恢复到新目录，保留旧生产数据。** 以下步骤由管理员在维护计划中手动执行；不在脚本中自动切换或破坏性覆盖。先停止备份 timer，并确认没有正在运行的备份；若要切换生产，再正常停止 Hub 和相关 Runner，保留停止证据。

1. 选取来自可信存储、含 `COMPLETE` 的快照。以 root 读取私有备份，核对 manifest、当前二进制 SHA-256 和全部报告。**使用数据库和对象前先校验存储副本**：

```sh
# 替换为实际成品目录；只能使用可信脚本生成的清单。
sudo sh -c 'cd /var/backups/agentrepo/REPLACE_WITH_COMPLETE_SNAPSHOT && sha256sum -c SHA256SUMS'
```

   任一校验失败立刻停止恢复，保留原件调查。不要用缺失对象“先启动试试”。
2. 只读存储不必放宽权限或就地修改。先以 root 将整个快照复制到**新的**用户私有恢复工作区，再把该副本所有权交给 `agentrepo`。工作区在 `/var/backups/agentrepo` 与 `/var/lib/agentrepo` 之外，不能是二者的子目录，也不能存在符号链接。示例路径首次使用且必须为空/不存在：

```sh
sudo install -d -o agentrepo -g agentrepo -m 0700 /var/lib/agentrepo-recovery-UNIQUE
sudo cp -a -- /var/backups/agentrepo/REPLACE_WITH_COMPLETE_SNAPSHOT \
  /var/lib/agentrepo-recovery-UNIQUE/stored
sudo chown -R agentrepo:agentrepo /var/lib/agentrepo-recovery-UNIQUE/stored
sudo runuser -u agentrepo -- sh -c \
  'cd /var/lib/agentrepo-recovery-UNIQUE/stored && sha256sum -c SHA256SUMS'
```

   这里的复制和所有权修改仅针对新副本。若存储保留了只读权限，人工给新工作副本设置必要的 owner 读/遍历权限，不修改原备份；不要对未知路径递归操作。报告重定向也要发生在 `runuser` 的用户 shell 内，避免 root 生成不可写文件。
3. 在新工作区内选择独立的新数据目录，使用与备份兼容、摘要已核对的二进制。先恢复 DB，再复制对象，最后离线验证；这些命令不可对生产源目录执行：

```sh
sudo runuser -u agentrepo -- sh -c '
  umask 077
  /usr/local/bin/agentrepo restore \
    --data-dir /var/lib/agentrepo-recovery-UNIQUE/data \
    --backup /var/lib/agentrepo-recovery-UNIQUE/stored/database.sqlite \
    > /var/lib/agentrepo-recovery-UNIQUE/manual-restore-report.json
'
# 仅在上一条成功后执行。
sudo runuser -u agentrepo -- cp -a -- \
  /var/lib/agentrepo-recovery-UNIQUE/stored/objects \
  /var/lib/agentrepo-recovery-UNIQUE/data/hub/objects
# 仅在对象复制成功后执行。
sudo runuser -u agentrepo -- sh -c '
  /usr/local/bin/agentrepo verify \
    --data-dir /var/lib/agentrepo-recovery-UNIQUE/data \
    > /var/lib/agentrepo-recovery-UNIQUE/manual-verify-report.json
'
```

   数据目标须全新，不能预先有 `hub/objects`，避免 `cp` 嵌套成 `objects/objects`。每一步退出失败均停止；另外人工确认 restore 报告的 `integrityCheck`、`foreignKeyCheck` 为成功，verify 报告的 `ok` 为 `true`，不能只依赖进程退出码。保留全部证据后再继续。
4. 只有离线验证通过才能规划生产切换：人工使用 systemd drop-in 替换 Hub 的 `ExecStart` 数据目录（先清空旧 `ExecStart` 再设置新值），并将 unit 的可写路径/目录硬化配置对齐新数据目录。不把生产目录改成指向快照的符号链接，也不执行删除、移动覆盖旧数据的自动命令。
5. 同时把 `/etc/agentrepo/backup.env` 中 `AGENTREPO_DATA_DIR` 调整为新目录；重新载入 unit，人工启动 Hub 做业务烟测，确认登录/历史和设备状态后再启用 timer。旧生产目录与恢复来源保持原样以便调查/回退。回退前确认数据库迁移和运行权副作用，不假设旧二进制可以直接打开升级后的数据库。

## 9. 升级与失败处理

认证加固迁移会统一作废旧网页登录和旧 `ars_` 访问令牌，需管理员用口令重新登录并重发 `art_` 成员令牌；设备令牌不因此失效。升级前保留旧二进制对应的数据库 + CAS 成套备份，并补充新的 Serve 信任配置；不得只换回旧二进制打开新 schema。详见 [认证迁移说明](<authentication-security.md>)。

- 固定发布源码和二进制摘要，备份并完成恢复演练后安排窗口；协议兼容尚未定义时 Hub/Runner 统一版本，不进行无计划滚动升级。
- 暂停 timer，正常停止 Runner（使用 `runner-stop`，未确认停止不得强行接管），停止 Hub，替换经过核对的二进制，再启动 Hub/Runner，最后恢复备份调度。
- 安装脚本失败、unit 无法启动、锁占用、备份失败或 runtime replacement 提示均保留证据，不能为“恢复在线”删除数据库/令牌/锁文件或伪造停止状态。
- 重启恢复服务并不等于旧 Agent 继续运行或可信接力；业务状态与原生恢复证据需要另外验证。

## 10. 人工验收清单（全部未执行）

以下事项需要后续在独立环境执行并把时间、源码 commit、二进制哈希、平台与脱敏证据登记到 #62。不要仅因文档/配置合并而关闭 issue。

- [ ] Ubuntu 24.04 首次安装、缺配置失败提示及 Hub 非 root 身份正确。
- [ ] Linux 真实重启后 Hub 与 Serve 可访问；未开放 7433 公网，未开启 Funnel。
- [ ] 精确 Origin/Host 检查保留；未登录/越权请求被拒绝。
- [ ] 共享接收者只可访问授权 Hub IP 的 TCP 443，旧通配规则已人工排除。
- [ ] WebSocket 终端、SSE 历史更新、分片上传/下载均通过 Serve；网络断开后行为正确。
- [ ] 备份前 active/inactive 两种服务状态均正确处理；源锁冲突、权限不足、磁盘满及重启失败不能误报成功。
- [ ] 一致性窗口内无绕锁 GC；备份报告、哈希、manifest 和 COMPLETE 契约满足。
- [ ] 恢复到全新目录并离线 verify 成功；篡改/缺失对象、校验失败和 `.incomplete.*` 均被阻断，不破坏旧生产数据。
- [ ] 备份定时触发和异地取回恢复演练完成，无明文凭据泄露。
- [ ] 电脑+手机没有公网 IP 时可连接；iOS/Android 流量网络下登录、历史阅读、软键盘终端输入可用，并记录直连/中继与实际限制。
- [ ] 个人模式不同数据目录，无 `local` 暴露；电脑休眠/离线边界说明与实际一致。

剩余功能归属：[#63 Runner 自启](https://github.com/Slion2C/CCMemory/issues/63)、[#64 发布构建](https://github.com/Slion2C/CCMemory/issues/64)、[#65 认证加固](https://github.com/Slion2C/CCMemory/issues/65)、[#66 协议门禁](https://github.com/Slion2C/CCMemory/issues/66)、[#67 一键个人模式](https://github.com/Slion2C/CCMemory/issues/67)。这些工作及原生恢复可信性不能由本说明替代。
