# 内置 Tailscale 节点

本文件记录 `--tailnet` 的接入事实、边界与待验证项。实现位于 `internal/platform/tailnet`，由 `internal/app` 装配；Hub 侧复用同一套 HTTP 处理器，Runner 侧只替换 Hub 拨号通道。

## 1. 为什么仍然需要协调服务

`tsnet` 把设备端的 Tailscale 网络栈编进进程，省掉系统守护进程与系统级配置，但没有省掉协调服务（官方托管或自建 Headscale）：

- 协调服务登记节点身份、分配 tailnet 地址，并向节点分发它获准访问的对端公钥与地址；
- 它负责访问策略的生成与下发，节点据此决定能否连接；
- 它协助打洞；打洞失败时由 Peer Relay 或 DERP 转发已加密的流量；
- 协调服务短时不可用时，已入网节点可凭缓存继续通信，但首次入网、换钥与策略更新需要它。

因此“内置”改变的是**不需要单独安装 Tailscale 客户端**，不是“不需要 Tailscale 网络”。若要完全自托管协调面，可以指向自建 Headscale，但那是一套独立部署，且托管 `.ts.net` 名称与自动签发不随之迁移。

## 2. 已实现的行为

| 位置 | 行为 |
| --- | --- |
| Hub | 回环监听先开始服务，再启动内置节点；节点在 tailnet 内提供 443 HTTPS，与回环入口共用数据库、处理器、管理员登录与设备令牌 |
| Hub 校验 | `--tailnet` 与文件证书、同机代理信任互斥；Hub 监听必须保持回环 |
| Host/Origin | 只接受节点实际证书域名上的 HTTPS Origin（默认 443）；该域名的明文 HTTP Origin 不被同源规则放行；其他域名仍需显式 `--public-origin` |
| Runner | `--tailnet` 让控制、配对、对象传输、远程终端与交接等 Hub 请求统一走内置节点；本机 worker 与回环路径不变 |
| 失败处理 | Hub 内置节点起不来时只降级为回环入口并打印原因；Runner 因 `--hub-url` 通常只在 tailnet 内可达，启动期失败直接报错 |
| 安装工具 | Windows 与 POSIX `runnerctl` 支持可选 `tailnet`、`tailnet_hostname`，配对与自启共用参数；`tailnet_hostname` 需要 `tailnet: true` |

## 3. 已核对的官方依据

- 节点可编进 Go 程序，使用用户态网络栈，无需 root 或系统守护进程：<https://tailscale.com/docs/features/tsnet>
- `ListenTLS` 返回 tailnet 内的 TLS listener，握手时按 SNI 取证书；只能以 `<machine>.<tailnet>.ts.net` 访问：<https://tailscale.com/docs/reference/tsnet-server-api>
- HTTPS 证书需启用 MagicDNS 与 HTTPS Certificates，签发会把完整域名写入证书透明度公开日志：<https://tailscale.com/docs/how-to/set-up-https-certificates>
- 协调服务与数据面分工、故障时的行为边界：<https://tailscale.com/docs/concepts/control-data-planes>

## 4. 待实机验证

以下项目尚未在真实 tailnet 上验证，不能当作已完成验收：

1. Windows 普通用户运行内置 Hub，完成首次登录后重启并复用同一节点身份。
2. 手机经 `<hostname>.<tailnet>.ts.net` 登录 Hub、使用终端 WSS 与 SSE。
3. 第二台机器在没有系统 Tailscale 客户端参与的情况下完成 Runner 配对、实时同步与检查点分片上传/恢复。
4. 与现有系统节点同时存在时的表现，以及去掉外部 Serve 后的部署简化程度。
5. 构建产物体积与内存开销、BSD-3-Clause 许可声明随分发材料提供。

本轮已实测：内置节点能完成协调服务注册并打印一次性登录链接；回环入口在同一进程中保持可用且可登录。
