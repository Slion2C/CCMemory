# 发布构建、校验和与版本信息

对应 [#64](https://github.com/Slion2C/CCMemory/issues/64)，属于 [#61](https://github.com/Slion2C/CCMemory/issues/61)。本任务交付发布工具、版本入口和**仅手动触发**的工作流。

尚未创建 tag/Release，也没有可下载的六平台二进制；以下命令是人工操作步骤。代码合并不等于平台验收通过，#64 在具备实际证据前保持开放。

## 1. 范围

一个官方 Linux 构建宿主交叉编译六个目标：

| 系统 | 架构 | 归档 | 程序名 |
| --- | --- | --- | --- |
| linux | amd64 / arm64 | tar.gz | agentrepo |
| windows | amd64 / arm64 | zip | agentrepo.exe |
| darwin | amd64 / arm64 | tar.gz | agentrepo |

这不是“构建脚本能在六个平台原生运行”的承诺。正式 builder 需要 Linux（默认 Ubuntu 24.04）、Python 3.12+、Git，以及[工具链策略](<../scripts/release/toolchain.json>)规定的 Go `1.27.3`、Node `24.22.2`。Node 版本来源可查[官方发行清单](https://nodejs.org/dist/latest-v24.x/SHASUMS256.txt)。npm 与 Python 实际版本记入清单，不能据此承诺跨不同宿主的位级可复现性。

软件版本不等于协议版本，也不证明 Agent CLI 兼容、执行独占或原生恢复可信。协议门禁见 [#66](https://github.com/Slion2C/CCMemory/issues/66)；部署/Runner 自启见 [#62](https://github.com/Slion2C/CCMemory/issues/62)、[#63](https://github.com/Slion2C/CCMemory/issues/63)。发行归档只含程序、`BUILDINFO.json`、`INSTALL.txt`；`deploy/` 与 `scripts/runner/` 需从同一源码 commit 取得。

## 2. 版本命令

```sh
agentrepo --version
agentrepo --version --json
```

版本查询在普通参数解析、home 查询、信号注册、Worker/Hub/Runner 启动及数据库操作之前处理。只支持全局首参数形式；`hub --version` 不是同义命令。`--version` 后只允许可选的 `--json`，不支持其他业务参数，非法组合返回非零。

JSON 稳定字段：

| 字段 | 说明 |
| --- | --- |
| `version` | tag 去掉 v 前缀，如 1.2.3；commit 构建为 dev-加短 commit；普通开发构建为 dev |
| `commit` | 完整源码 commit；普通开发构建为 unknown |
| `build_time` | 发布构建使用该 commit 的 UTC 时间，不是流水线实际开始时间 |
| `source_state` | 发布前来源工作区为 clean；普通开发构建为 unknown |
| `go_version` | 当前程序由 Go runtime 报告的工具版本 |
| `os` / `arch` | 程序的目标系统和架构 |
| `frontend_sha256` | 同次重新构建的内嵌前端摘要，普通开发构建为 unknown |

人类可读输出是一条物理行，元数据用带转义的引号表示，避免换行或终端控制字符伪造输出。JSON 不包含口令、数据目录、用户路径或环境变量。普通 `go build` 的 unknown 不应被解释为正式发行；本任务不改变日常开发构建。

## 3. 来源与环境隔离

使用[发布构建工具](<../scripts/release/build.py>)，入口为 Makefile 的 `release` 或直接 Python：

```sh
# 仅示例：选择包含本任务实现且经过评审的完整提交。
make release RELEASE_REF=<FULL_COMMIT> RELEASE_OUT=dist/candidate-1
# 正式版本需维护者事先创建好合法 tag；本工具不会创建/移动/强推 tag。
python3 scripts/release/build.py --ref v1.2.3 --out dist/v1.2.3
```

接受完整的小写 40/64 位 commit 或 `vMAJOR.MINOR.PATCH[-预发布]` tag，拒绝移动分支、Git revision 表达式、前导零数值和加号构建元数据。commit 构建标为 `dev-<12位commit>`，不能进入正式 draft 上传流程。指定源码必须已经包含版本字段及相同发布工具链策略；不对历史旧程序注入不存在的字段后冒充新版。

开始前拒绝 tracked/untracked 脏状态；忽略文件不会通过 git archive 导出。`dist/` 是忽略的输出区，但目标目录必须不存在。临时构建目录和完成目录在同一文件系统，通过 Linux 的无覆盖原子 rename 发布；不自动覆盖或清空已有发行目录。

构建顺序：

1. 精确解析 ref 为 commit，并记录 tag、源码状态和 commit 时间。
2. 使用 git archive 导出至私有临时树，安全解包；不在工作区修改前端产物、依赖或数据库。拒绝会改变归档来源的本地 info/attributes。
3. 清理临时导出树中的旧前端 dist；执行 `npm ci` 再执行前端 build，锁文件变化则失败。
4. 在受控的临时 HOME/cache/npm 配置中运行，固定 Go/Node；不继承调用者的 VITE_*、NODE_OPTIONS、token、Go flags 或用户 npm 认证配置。拒绝源码中的项目 npmrc 和实际前端 .env 文件，仅允许说明用途的 .example/.sample。
5. 计算重建前端摘要，再以 CGO_ENABLED=0、trimpath、关闭自动 VCS 探测和显式 ldflags 编译六目标。所有包共享同一来源和前端摘要。
6. 只打包白名单文件、写入完整清单和 SHA256SUMS，最后创建 COMPLETE 并原子发布目录。

**这里的隔离是文件与环境隔离，不是操作系统安全沙箱。** npm/Go/前端构建会执行工具和被锁定源码/依赖的构建逻辑，并需要下载公共依赖。不要用带秘密的宿主构建不可信 ref；不自动安装或提权准备工具链。构建失败只输出脱敏错误，不把子进程环境或诊断打入归档。

### 前端摘要算法

前端目录必须包含 index.html，拒绝链接或特殊文件。将常规文件的 POSIX 相对路径按 UTF-8 字节排序，每个文件依次向 SHA-256 输入：

```text
b"file\0" + 路径UTF8 + b"\0" + 文件长度的十进制ASCII + b"\0" + 原始内容 + b"\0"
```

锁文件另外记录自身 SHA-256。目录时间不进入前端摘要；摘要只能证明构建输出关联，不能代替对前端逻辑的安全审查。

## 4. 发行目录与归档契约

```text
dist/v1.2.3/
├── agentrepo_1.2.3_linux_amd64.tar.gz
├── agentrepo_1.2.3_linux_arm64.tar.gz
├── agentrepo_1.2.3_windows_amd64.zip
├── agentrepo_1.2.3_windows_arm64.zip
├── agentrepo_1.2.3_darwin_amd64.tar.gz
├── agentrepo_1.2.3_darwin_arm64.tar.gz
├── release-manifest.json
├── SHA256SUMS
└── COMPLETE
```

每个归档根目录**恰好三个文件**：目标程序、BUILDINFO.json、INSTALL.txt，不含外层包装目录。BUILDINFO 包含版本命令的八个元数据字段及 `format_version=1`，不包含本机路径。没有整仓库打包、原生 home、口令、token、数据库或日志，也不会虚构项目许可文件。

- tar 使用稳定文件排序、固定时间、uid/gid=0；Unix 二进制模式为 0755，说明/元数据为 0644。
- ZIP 使用稳定排序和格式可表示的 UTC 时间（最早为 1980 年），文件为普通文件，Windows 程序带 exe 后缀。
- gzip 时间使用 commit 时间，构建时间和元数据不使用执行时的随机时间。Python、npm、压缩库和宿主变化仍可能影响字节，未实测前不承诺位级可复现。
- 外部清单记录来源 ref/commit/tag、实际 Go/Node/npm/Python 版本、前端与锁文件摘要、六目标归档/二进制摘要和验收状态。
- `SHA256SUMS` 覆盖六归档和 release-manifest.json，不自引用，也不覆盖 COMPLETE。COMPLETE 精确为一行 `format_version=1`，只是完成标记，不是来源认证。
- 隐藏临时目录不是发行目录。任意目标失败不产生完成目录，旧输出不被覆盖；工具只清理自己创建的临时树。

## 5. 下载后校验

SHA-256 只能发现内容损坏，**不能证明清单与文件来自可信维护者**。从可信 GitHub Release/Artifacts 获取；如需要来源签名，需维护者另行建设签名体系，不能把校验和包装成签名。

完整下载九个文件后，在下载目录中复核清单：

```sh
# Linux
sha256sum -c SHA256SUMS
# macOS
shasum -a 256 -c SHA256SUMS
```

若仅下载一个归档，单独计算该归档的摘要，并逐字比对可信 SHA256SUMS 中唯一同名条目；完整清单检查会对未下载的其他平台文件报告缺失。

```powershell
# Windows：将名称换成实际下载的文件，再与可信清单比较。
Get-FileHash .\agentrepo_1.2.3_windows_amd64.zip -Algorithm SHA256
```

先验证归档再解包。解包后可以对程序计算摘要，与可信清单中对应 `binary_sha256` 比较，并读取版本：

```powershell
& .\agentrepo.exe --version --json
```

Linux/macOS 使用 `./agentrepo --version --json`。版本命令成功只证明该平台可以执行这个查询，不能证明 Hub 可启动、Agent 登录成功或恢复可信。不要在运行中的 Runner 上覆盖程序，升级应先完成正常停止证明。

## 6. 手动 CI 与 draft Release

[工作流](<../.github/workflows/release.yml>)只包含 workflow_dispatch，**没有 push、tag、PR 自动触发器**。把文件合并到默认分支不等于已经执行。

### 仅构建（默认）

维护者在 Actions 页面选工作流，填写 source_ref，并保持 publish=false。build job 用 contents:read、非持久化 checkout 凭据，读取固定工具链策略，然后调用同一个 Python builder。六归档与清单保存为当前 run/attempt 的 Actions artifact，保留 14 天；不是公开 Release。

Action 依赖固定到官方标签已解析的完整提交，更新时需要重新核对来源。CI 的 Linux 构建 job 不执行下载后的目标程序，不自动把任何平台/真实 Agent 验收标记为通过。

### 受控 draft 上传（显式选择）

1. 先在仓库配置名为 release 的 environment，设置 required reviewers 与主分支部署限制，并为版本 tag 配置保护策略。**只在 YAML 中写 environment 名称不会自动配置审批保护。** 私有仓库的套餐/保护能力以 GitHub 实际支持为准。
2. 从 main 版本的工作流手动触发，source_ref 必须为版本 tag，publish=true。其他分支或 commit 构建不能进入该路径。
3. 独立 publish job 才具有 contents:write；GH_TOKEN 仅注入该 job 的上传步骤。构建过程不获得这个写权限 token。
4. [上传工具](<../scripts/release/publish.py>)在使用凭据前验证目录白名单、九个文件、校验和、六目标、归档三文件内容及 BUILDINFO 与清单一致性；不解包到磁盘、不执行归档程序、不 source 清单。
5. 再经 GitHub API核对远端 tag 指向与构建 commit 一致，拒绝已有同 tag Release（包括 draft）。创建新的 draft 后上传白名单资产，期间再次检查 tag 和已验证文件摘要。
6. 保持 draft，不自动公开、不覆盖已有资产、不移动 tag。上传失败留下部分 draft 供人工调查；重试发现已有 draft 会拒绝，先人工决定如何处理，不能带覆盖参数绕过。

workflow 输入只通过环境变量/参数传递，不拼成 shell 代码；publish job 使用同一 run/attempt 的 artifact，而不是任意下载链接。人工审核 draft 时应核对 commit、摘要和验收说明，缺签名和原生平台证据不能隐藏。

macOS 产物未签名、未公证，Windows 产物没有代码签名；本任务不提供自动取消 quarantine、关闭 Gatekeeper 或全局执行策略的命令。应使用可信来源并按系统正常批准流程处理，签名发布另行设计。

## 7. 测试与验收

Go 测试由 CI `go-test` 覆盖；Python 发布测试未纳入 CI，需手动运行：

```sh
go test ./cmd/agentrepo
python3 -m unittest discover -s scripts/release -p 'test_*.py'
```

版本测试涵盖默认/注入元数据、JSON、错误参数、写出错误和不会进入应用启动；发布/上传测试使用假二进制与临时目录，不调用真实模型，不使用生产凭据。它们也不代替六平台实测。

- [ ] 固定 tag/commit 成功生成六归档，来源和内嵌前端确实对应同次构建。
- [ ] 清单/归档/二进制摘要一致，损坏、重复目标、路径穿越及额外文件被拒绝。
- [ ] 脏源码、无效 ref、工具链不符、失败目标及已存在输出均阻止完整发布。
- [ ] 版本命令无需可用 home、数据库或服务端口；只输出正确元数据。
- [ ] Actions 默认只读、仅手动触发；environment 审批和 tag 保护实际生效。
- [ ] draft 上传拒绝错误 tag、既有 Release 和修改过的资产，失败不自动公开。
- [ ] 各平台原生启动验证单独记录；没有测试的平台保持 not-run。
- [ ] 真实 Agent/双设备恢复验收另有证据，不由编译或版本查询替代。
