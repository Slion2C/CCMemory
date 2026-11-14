# ADR-0002：Codex 原生会话与历史基底链恢复

状态：已接受（实现边界；跨设备验收待完成）。日期：2026-11-01。

在 ADR-0001 的 Claude 组合之外，通过已有 `Adapter` 接入 Codex，支持独立 legacy/paginated rollout 和带 `history_base` 的分页历史基底链。从 `sessions/` 与 `archived_sessions/` 按物理 rollout ID 递归采集依赖闭包；撤回后的文件名可包含 `<sessionId>_<rolloutId>`，多个文件可以共享稳定会话 ID，循环检测不能使用稳定会话 ID。SQLite 索引、`session_index.jsonl`、全局历史、配置与认证文件不打包，目标登录和配置由目标设备提供。

**完整保留**：每个物理文件的全部原始字节进入 CAS，包括未被后继引用的尾部、工具结果、压缩状态和内部记录，不只导出继承前缀。恢复仅替换 `session_meta.payload.cwd`、`turn_context.payload.cwd` 及 `history_base.end_byte_offset` 的值，其余字节、键序、数值格式、换行和原生 ID 保持原样。一个文件内多次切换过 cwd 时，采集全部目录并逐条迁移。原始完整内容仍可通过清单的源哈希取得。

清单 `agentData` 使用 `codex-history/1`，记录每个文件的逻辑路径、物理/稳定 ID、完整写入版本、源目录集合和基底位置；节点按最深基底到主记录排列。原来无 `agentData` 的独立会话包仍可恢复。缺失、歧义、循环、清单不完整、哈希错误、越界偏移、偏移与 ordinal 不一致、不连续 ordinal 均阻断；链最多 256 个文件，超限明确失败。

恢复先验证所有暂存对象，再自底向上流式计算每个前缀在新目录下的精确字节边界。即使父文件头的偏移字段位数发生变化，也会计入子文件引用的新边界；`end_ordinal_exclusive` 保持不变。基底完整文件先原子写入 `archived_sessions/`，主记录最后进入 `sessions/`，避免部分基底被列成活动会话；失败可校验并重试。所有源文件在上传结束后统一复查，不发布混合快照。

依赖父执行环境的子代理/附着会话、本地附件和未知格式仍明确阻断；压缩为非 JSONL 的物理依赖尚未支持，缺失时不会降级成空会话。本决策补齐历史基底链，不扩展运行权或代码迁移职责。

版本数值范围为 `>= 0.163.0` 且 `< 0.167.0`；预发布版本仅接受明确观察到的 `0.163.0-alpha.11` 和 `0.166.0-alpha.5.1`。清单记录规范化数值版本，原生文件中的完整版本保留。此范围是格式预检边界，不代表每个版本、OS 组合都完成真实验收。

认证只读执行 `codex login status`，识别 ChatGPT/API key 就绪状态；不读取或传输凭据，报告不回显可能含掩码密钥的原始输出。版本和认证沿用有界探针。目标闭包之外的文件占用同一稳定/物理 ID，或目标已有不同内容时，计划与应用均阻断。

本地验证：Windows 上真实 `0.163.0-alpha.11` 的三层、三个文件基底链，经完整服务流程恢复，由 `0.166.0` app-server 读回原 ID 和 7 轮历史。对原始文件隔离副本与恢复副本分别恢复、分页读取全部 full items，逐项比较轮次 ID 和所有条目内容完全一致，规范化历史 SHA-256 为 `d163a6838ae8ce29c771bd293b9eaf556cdb43129ebb549400e864ba2519ef0d`。源链每个文件的哈希及 mtime 不变。离线探针明确模拟认证门禁，不发送模型请求；尚未证明登录后续聊、物理双机接力或 Linux/macOS 的 Codex 恢复，不得据此关闭 #28 的全部验收项。

受管 Codex 在本机 CLI `--help` 列出 `--no-daemon` 时，新建与恢复都加该参数，使用 Worker 下的前台进程，避免连接共享后台服务，也避免深层 home 下 Unix socket 路径超长；旧 CLI 保持原调用。

原生校验边界（0.164.0 探针，[记录](../archive/m1.1/native-probe-matrix.md)）：app-server 拒绝越界基底偏移、缺失基底、循环、空主文件、无 `session_meta` 以及位于 `archived_sessions` 的主会话，但接受 ordinal 与偏移不一致、ordinal 断档和非分页模式下的 `history_base`，因此本地结构校验必须保留。该版本 `thread/turns/list` 对链只返回物理 rollout 自身的轮次；上文 0.166.0 的结果读回了全部轮次，行为随版本不同。

**备选方案**：Happier 不改写 rollout、不重算 `history_base` 偏移，而把目标 cwd 作为 `thread/resume` 参数交给 app-server，并校验返回的 thread ID；目标已有共享基底时，被引用前缀的 SHA-256 一致即复用并保留目标尾部。本项目改写 cwd 与偏移、目标已有不同内容即阻断，选择理由尚未记录。
