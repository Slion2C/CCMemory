# Hub 对话输入

Hub 的「对话」标签读取 Runner 上传的脱敏投影，并通过当前受管运行的终端中继发送提示或中断。不会创建第二个 Agent，也不会把消息放进可迁移到下一次运行的队列。

## 投递路径

`ChatComposer → POST /api/hub/executions/{key}/chat-input → Hub 终端 relay → Runner → 当前 worker /input → PTY`

请求体为 `{id, runId, kind: "prompt" | "interrupt", text?}`。Hub 使用现有仓库授权和运行 Claim 校验，并临时占用执行输入权；另一个终端持有输入权时返回 409，需要先在终端页关闭输入。

Runner 将运行 ID 与客户端输入 ID 组合为稳定的 worker 收据 ID。worker 在输入锁下检查收据、暂停/关闭状态和已知审批状态，再清理提示中的控制字符、按终端粘贴模式编码并写入 PTY。相同 ID 的成功重试不会重复写入；更换运行或更换同一 ID 的正文会拒绝。

正文与 Enter 分两次写入，间隔 300ms，避开 Codex 的粘贴检测窗口。HTTP 成功表示 PTY 已接受输入；首次使用弹窗、工具审批等 TUI 交互仍需在终端处理。审批拦截依赖 worker 已获得的活动状态，不根据投影推测审批结果。

## 界面行为

- `running` 或 `initializing` 且 Runner 在线时可发送；后端再次验证运行和输入权限。
- 发送失败保留草稿，同一草稿复用请求 ID；运行变化时重建输入组件，禁止将旧请求自动重放到新运行。
- 支持中断；输入法确认 Enter 不发送，Shift+Enter 换行。
- 投影每 2 秒向前读取，按 seq 去重；显示回复仍受 Runner 上传间隔影响。

## 验证

- HTTP 中继集成测试：真实 Hub + hubclient.Relay + worker HTTP 替身，验证运行绑定、转发、审批冲突、输入权释放、旧运行拒绝。
- worker 测试：验证粘贴字节、Enter 分离、审批/暂停、请求重试去重及同 ID 改正文拒绝。
- Playwright：验证中文提示、失败保留和重试 ID、运行 ID、中断、离线禁用、轮询回复及去重；本地对话及投影列表测试回归。
