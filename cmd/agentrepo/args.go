package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"agentrepo/internal/agentcatalog"
	"agentrepo/internal/agentstate"
	app "agentrepo/internal/app"
	"agentrepo/internal/content"
	"agentrepo/internal/live"
	"agentrepo/internal/sessions/lineage"
)

func parseArgs(args []string) (app.Config, error) {
	return parseArgsOutput(args, os.Stderr)
}

func parseArgsOutput(args []string, output io.Writer) (app.Config, error) {
	// baseline-tasks is an offline operator command with an explicit data
	// directory. It is parsed before the generic parser so no home, native
	// environment, credential or server default is ever resolved for it.
	if len(args) > 0 && args[0] == string(app.BaselineTasks) {
		return parseBaselineArgs(args[1:], output)
	}
	kind := app.Local
	rest := args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		switch args[0] {
		case "local", "hub", "runner", "runner-stop", "code-reclaim", "verify", "backup", "restore":
			kind = app.Kind(args[0])
			rest = args[1:]
		default:
			return app.Config{}, fmt.Errorf("未知命令 %q（可用：local、hub、runner、runner-stop、code-reclaim、baseline-tasks、verify、backup、restore）", args[0])
		}
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return app.Config{}, err
	}
	defaultHome := func(env, fallback string) string {
		if value := os.Getenv(env); value != "" {
			return value
		}
		return filepath.Join(home, fallback)
	}

	fs := flag.NewFlagSet("agentrepo", flag.ContinueOnError)
	fs.SetOutput(output)
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "用法：agentrepo [local|hub|runner|runner-stop|code-reclaim|baseline-tasks|verify|backup|restore] [参数]\n\n")
		fmt.Fprintf(fs.Output(), "不带子命令时按 local 模式启动，并兼容原有参数。\n\n")
		fmt.Fprintf(fs.Output(), "全局版本查询：agentrepo --version [--json]（必须作为首个参数，不接受其他参数）。\n\n")
		if kind == app.Verify {
			fmt.Fprintf(fs.Output(), "verify 检查已停止的 Hub 的 SQLite 引用与内容文件是否一致，并以 JSON 输出报告。\n\n")
		}
		fs.PrintDefaults()
	}

	var cfg app.Config
	cfg.Kind = kind
	var publicOrigins originList
	fs.IntVar(&cfg.Port, "port", 7433, "HTTP(S) 端口（默认仅回环；0 表示随机端口）")
	fs.StringVar(&cfg.DataDir, "data-dir", filepath.Join(home, ".agentrepo"), "管理数据目录")
	fs.StringVar(&cfg.CodexHome, "codex-home", defaultHome("CODEX_HOME", ".codex"), "Codex 原生会话目录")
	fs.StringVar(&cfg.ClaudeHome, "claude-home", defaultHome("CLAUDE_CONFIG_DIR", ".claude"), "Claude 原生会话目录")
	fs.StringVar(&cfg.CodexBin, "codex-bin", "", "Codex 可执行文件或入口脚本")
	var agentHomes, agentBins agentPaths
	fs.Var(&agentHomes, "agent-home", "通用 Agent 原生目录，格式 name=path，可重复；优先于 --codex-home/--claude-home")
	fs.Var(&agentBins, "agent-bin", "通用 Agent 可执行文件，格式 name=path，可重复；优先于 --codex-bin/--claude-bin")
	fs.StringVar(&cfg.ClaudeBin, "claude-bin", "", "Claude 可执行文件或入口脚本")
	fs.StringVar(&cfg.WebDir, "web-dir", "", "使用外部静态资源目录（开发调试）")
	fs.BoolVar(&cfg.NativeTerminal, "native-terminal", false, "为每次启动打开可见的原生控制台窗口；默认不打开，只使用网页终端")
	var hidden bool
	fs.BoolVar(&hidden, "hidden-terminal", false, "已弃用：隐藏终端现为默认行为，该参数不再有任何作用")
	// Only modes that start Agent processes read these. hub never launches one.
	if kind == app.Local || kind == app.Runner {
		fs.StringVar(&cfg.AgentProxy, "agent-proxy", "", "Agent 子进程使用的代理，例如 http://127.0.0.1:7890；系统代理对 Agent 不可见")
		fs.StringVar(&cfg.AgentNoProxy, "agent-no-proxy", "", "额外的不走代理主机，逗号分隔；回环地址始终直连")
		// Local and Runner share native homes on one machine; one fence directory
		// lets either side see the other instance's running session.
		fs.StringVar(&cfg.SharedLockDir, "shared-lock-dir", "", "本机 Local 与 Runner 共用的会话锁目录；默认位于用户缓存目录")
	}
	if kind == app.Hub {
		fs.StringVar(&cfg.AdminPassword, "admin-password", "", "Hub 管理员口令（也可用环境变量 AGENTREPO_ADMIN_PASSWORD）")
		fs.StringVar(&cfg.ListenHost, "listen-host", "127.0.0.1", "Hub 监听地址；默认仅回环，非回环必须配置 TLS")
		fs.StringVar(&cfg.TLSCert, "tls-cert", "", "原生 HTTPS/WSS 证书 PEM 路径（与 --tls-key 同时使用）")
		fs.StringVar(&cfg.TLSKey, "tls-key", "", "原生 HTTPS/WSS 私钥 PEM 路径（与 --tls-cert 同时使用）")
		fs.Var(&publicOrigins, "public-origin", "Hub 可信的外部 Origin，可重复或用逗号分隔（也可用环境变量 AGENTREPO_PUBLIC_ORIGIN）")
		fs.BoolVar(&cfg.TrustSameHostProxy, "trust-same-host-proxy", false, "显式信任同机 HTTPS 反向代理（也可用 AGENTREPO_TRUST_SAME_HOST_PROXY）")
		fs.BoolVar(&cfg.TrustTailscaleServe, "trust-tailscale-serve", false, "已弃用：等价于 --trust-same-host-proxy")
		fs.BoolVar(&cfg.RecoveryVerificationEnabled, "recovery-verification-enabled", false, "允许 Hub 为恢复包签发验证挑战（默认关闭；管理员仍可注册信任密钥与配置）")
		fs.BoolVar(&cfg.Tailnet, "tailnet", false, "内置 Tailscale 节点，在 tailnet 内直接提供 HTTPS 入口（与 --tls-cert、--trust-same-host-proxy 互斥）")
		fs.StringVar(&cfg.TailnetHostname, "tailnet-hostname", "", "内置节点在 tailnet 中的名称；默认使用可执行文件名")
		fs.BoolVar(&cfg.AutoListen, "auto-listen", false, "启用旧版会话自动持续监听（已暂缓，默认关闭，改为按需同步）")
	}
	if kind == app.Runner {
		fs.BoolVar(&cfg.Tailnet, "tailnet", false, "内置 Tailscale 节点，经它连接 Hub；无需安装系统 Tailscale 客户端")
		fs.StringVar(&cfg.TailnetHostname, "tailnet-hostname", "", "内置节点在 tailnet 中的名称；默认使用可执行文件名")
		fs.StringVar(&cfg.HubURL, "hub", "", "Hub 地址")
		fs.StringVar(&cfg.HubURL, "hub-url", "", "Hub 地址")
		fs.StringVar(&cfg.PairToken, "pair-token", "", "一次性设备配对码")
		fs.StringVar(&cfg.DeviceName, "device-name", "", "设备名称")
		fs.DurationVar(&cfg.CheckpointInterval, "checkpoint-interval", 0, "定时保存完整原生检查点的间隔（完整上传，默认关闭）；0 表示关闭（Hub 手动保存不受影响）")
		fs.DurationVar(&cfg.DeltaInterval, "delta-interval", livesync.DefaultDeltaInterval, "事件增量的静默防抖间隔（默认 60s）；0 表示关闭整个实时同步工作协程，canonical 历史正文与投影也随之停止")
		fs.DurationVar(&cfg.CanonicalInterval, "canonical-interval", 0, "规范历史正文的静默防抖间隔；留空使用引擎默认（约 5s，且跟随更小的 --delta-interval）；显式 0 或负数会报错（Hub 对话页直接展示规范历史）")
		fs.Int64Var(&cfg.DeltaBytesPerHour, "delta-bytes-per-hour", 256<<20, "每小时实时上传的全部自动字节上限（规范历史、增量、依赖、重试，以及启用时的投影）")
		fs.BoolVar(&cfg.LiveBootstrap, "live-bootstrap", false, "允许实时上传自动建立完整基线（会整包上传原生会话，默认关闭）")
		fs.BoolVar(&cfg.LiveProjection, "live-projection", false, "启用历史投影通道（默认关闭；Hub 对话页已直接展示规范历史，仅在需要 live/projection 或投影搜索时开启）")
		fs.StringVar(&cfg.SessionPolicy, "session-policy", "sync", "新会话的传输策略：sync 正常同步；connect-only 只允许手机遥控，禁止上传历史、投影、增量与检查点")
		fs.BoolVar(&cfg.AutoListen, "auto-listen", false, "启用旧版会话自动持续监听与观察态实时同步（已暂缓，默认关闭，改为按需同步）")
	}
	if kind == app.CodeReclaim {
		fs.BoolVar(&cfg.ReclaimRetire, "retire", false, "Explicit retirement only; no archive, move or delete")
		fs.StringVar(&cfg.ReclaimExpectedLedgerHash, "expected-ledger-hash", "", "Confirm the exact ledger hash from preview")
		fs.StringVar(&cfg.ReclaimAttempt, "attempt", "", "Preview one restore attempt; default previews all (no archive/delete)")
	}
	if kind == app.Verify {
		fs.BoolVar(&cfg.PruneObjects, "prune-unreferenced", false, "在停止的 Hub 中清理没有引用、pin 或上传任务的 CAS 对象")
		fs.BoolVar(&cfg.CompactDB, "compact", false, "在停止的 Hub 中裁剪过期的瞬态心跳回执并执行 SQLite VACUUM，回收数据库文件空间")
	}
	if kind == app.Backup {
		fs.StringVar(&cfg.BackupPath, "out", "", "备份输出文件")
	}
	if kind == app.Restore {
		fs.StringVar(&cfg.RestorePath, "backup", "", "待恢复的备份文件")
	}
	// Native attachment closure v2 is opt-in. local and runner are the only
	// export-capable modes, so they are the only ones that may name source
	// roots. Hub and verify read a package without a source root: their policy
	// is forced read-only before the engine is built.
	attachmentMode := kind == app.Local || kind == app.Hub || kind == app.Runner || kind == app.Verify
	var attachments attachmentFlags
	attachmentMaxCount := agentstate.DefaultMaxAttachments
	attachmentTotalBytes := agentstate.DefaultMaxAttachmentTotalBytes
	attachmentFileBytes := agentstate.DefaultMaxAttachmentFileBytes
	attachmentDepth := agentstate.DefaultMaxAttachmentDepth
	if attachmentMode {
		fs.BoolVar(&attachments.enabled, "native-attachments-enabled", false, "启用原生附件闭包 v2（默认关闭；hub/verify 只读，不含源目录）")
		if kind == app.Local || kind == app.Runner {
			fs.Var(&attachments.roots, "attachment-root", "允许导出的本地附件根目录，必须是绝对路径，可重复")
		}
		fs.Var(decimalIntValue{&attachmentMaxCount}, "attachment-max-count", "附件声明与对象数量上限，十进制（默认 64）")
		fs.Var(decimalInt64Value{&attachmentTotalBytes}, "attachment-total-bytes", "全部附件对象总量上限，十进制字节数（默认 67108864，即 64MiB）")
		fs.Var(decimalInt64Value{&attachmentFileBytes}, "attachment-file-bytes", "单个附件对象上限，十进制字节数（默认 16777216，即 16MiB）")
		fs.Var(decimalIntValue{&attachmentDepth}, "attachment-depth", "附件相对允许根目录的最大层级（默认 16）")
	}
	// Workspace capture policy. Only runner mode captures a workspace, so the
	// flags exist there and are undefined (and therefore rejected) everywhere
	// else.
	var workspacePolicy struct {
		gitMaxBlobBytes int64
		gitLFS          bool
		supplements     bool
		supplementFile  int64
		supplementTotal int64
		supplementCount int
	}
	if kind == app.Runner {
		workspacePolicy.gitMaxBlobBytes = app.DefaultGitMaxBlobBytes
		workspacePolicy.supplementFile = app.DefaultSupplementMaxFileBytes
		workspacePolicy.supplementTotal = app.DefaultSupplementMaxTotalBytes
		workspacePolicy.supplementCount = app.DefaultSupplementMaxFiles
		fs.Var(decimalInt64Value{&workspacePolicy.gitMaxBlobBytes}, "git-max-blob-bytes", "代码快照单文件上限，十进制字节数（默认 99614720，即 95MiB）；0 表示不检查")
		fs.BoolVar(&workspacePolicy.gitLFS, "git-lfs-enabled", false, "允许代码快照包含 Git LFS 指针，并先推送 LFS 对象（默认关闭）")
		fs.BoolVar(&workspacePolicy.supplements, "workspace-supplements-enabled", false, "启用 Hub 工作区补充包：按 .agentrepo/supplements.json 将大文件存入 Hub 而非 Git（默认关闭）")
		fs.Var(decimalInt64Value{&workspacePolicy.supplementFile}, "supplement-max-file-bytes", "单个工作区补充包上限，十进制字节数（默认 536870912，即 512MiB）")
		fs.Var(decimalInt64Value{&workspacePolicy.supplementTotal}, "supplement-max-total-bytes", "全部工作区补充包总量上限，十进制字节数（默认 2147483648，即 2GiB）")
		fs.Var(decimalIntValue{&workspacePolicy.supplementCount}, "supplement-max-files", "工作区补充包条目数量上限，十进制（默认 64）")
	}
	// Upload retention flags exist only where the Hub stores uploads. Other
	// modes reject them as undefined flags, like the other mode-specific flags.
	var policy content.UploadPolicy
	uploadMode := kind == app.Hub || kind == app.Local
	if uploadMode {
		policy = content.DefaultUploadPolicy()
		fs.DurationVar(&policy.IdleTTL, "upload-idle-ttl", policy.IdleTTL, "未完成上传的闲置保留时长，超过后可被清理（默认 24h）")
		fs.DurationVar(&policy.AbsoluteTTL, "upload-absolute-ttl", policy.AbsoluteTTL, "未完成上传从创建起的最长保留时长（默认 168h，即 7 天）")
		fs.Var(decimalInt64Value{&policy.DeviceMaxBytes}, "upload-device-bytes", "单设备未完成上传的声明字节总上限，十进制字节数（默认 17179869184，即 16GiB）")
		fs.Var(decimalIntValue{&policy.DeviceMaxUploads}, "upload-device-count", "单设备未完成上传数量上限，十进制（默认 32）")
		fs.Var(decimalInt64Value{&policy.GlobalMaxBytes}, "upload-global-bytes", "全部未完成上传的声明字节总上限，十进制字节数（默认 68719476736，即 64GiB）；0 表示关闭该上限")
	}
	if err := fs.Parse(rest); err != nil {
		return app.Config{}, err
	}
	cfg.AgentCatalog = agentcatalog.NewConfig()
	for name, path := range agentHomes {
		cfg.AgentCatalog.Set(name, path, "")
	}
	for name, path := range agentBins {
		entry := cfg.AgentCatalog.Get(name)
		entry.Bin = path
		cfg.AgentCatalog.Set(name, entry.Home, entry.Bin)
	}
	applyCatalogDefaults(&cfg, agentcatalog.DefaultAgents(), agentcatalog.DefaultConfig(home), agentHomes)
	if kind == app.Hub && cfg.AdminPassword == "" {
		cfg.AdminPassword = os.Getenv("AGENTREPO_ADMIN_PASSWORD")
	}
	if kind == app.Hub {
		flagSet := map[string]bool{}
		fs.Visit(func(f *flag.Flag) { flagSet[f.Name] = true })
		if !flagSet["listen-host"] {
			if raw := strings.TrimSpace(os.Getenv("AGENTREPO_LISTEN_HOST")); raw != "" {
				cfg.ListenHost = raw
			}
		}
		if !flagSet["tls-cert"] {
			cfg.TLSCert = strings.TrimSpace(os.Getenv("AGENTREPO_TLS_CERT"))
		}
		if !flagSet["tls-key"] {
			cfg.TLSKey = strings.TrimSpace(os.Getenv("AGENTREPO_TLS_KEY"))
		}
		trustFlagSet := flagSet["trust-same-host-proxy"] || flagSet["trust-tailscale-serve"]
		if !trustFlagSet {
			raw := strings.TrimSpace(os.Getenv("AGENTREPO_TRUST_SAME_HOST_PROXY"))
			if raw != "" {
				value, err := strconv.ParseBool(raw)
				if err != nil {
					return app.Config{}, fmt.Errorf("AGENTREPO_TRUST_SAME_HOST_PROXY 必须为布尔值")
				}
				cfg.TrustSameHostProxy = value
			} else if raw := strings.TrimSpace(os.Getenv("AGENTREPO_TRUST_TAILSCALE_SERVE")); raw != "" {
				value, err := strconv.ParseBool(raw)
				if err != nil {
					return app.Config{}, fmt.Errorf("AGENTREPO_TRUST_TAILSCALE_SERVE 必须为布尔值")
				}
				cfg.TrustSameHostProxy = value
				// Preserve the old field for callers and tests that read it.
				cfg.TrustTailscaleServe = value
			}
		}
		if cfg.TrustTailscaleServe {
			cfg.TrustSameHostProxy = true
		}
		if len(publicOrigins) == 0 {
			cfg.PublicOrigins = splitOrigins(os.Getenv("AGENTREPO_PUBLIC_ORIGIN"))
		} else {
			cfg.PublicOrigins = append([]string(nil), publicOrigins...)
		}
	}
	if fs.NArg() != 0 {
		return app.Config{}, fmt.Errorf("无法识别的参数：%s", strings.Join(fs.Args(), " "))
	}
	if kind == app.Runner {
		switch lineage.NormalizeTransportPolicy(cfg.SessionPolicy) {
		case lineage.TransportPolicySync, lineage.TransportPolicyConnectOnly:
			cfg.SessionPolicy = lineage.NormalizeTransportPolicy(cfg.SessionPolicy)
		default:
			return app.Config{}, fmt.Errorf("未知会话传输策略 %q（可用：sync、connect-only）", cfg.SessionPolicy)
		}
		// Zero is a documented "off" value for both intervals, so it stays valid;
		// a negative duration would schedule timers with a nonsensical delay.
		if cfg.DeltaInterval < 0 {
			return app.Config{}, fmt.Errorf("--delta-interval 不能为负数（0 表示关闭实时同步）")
		}
		if cfg.CheckpointInterval < 0 {
			return app.Config{}, fmt.Errorf("--checkpoint-interval 不能为负数（0 表示关闭定时检查点）")
		}
		// The byte budget bounds every automatic upload. Zero or a negative value
		// would reject every transfer instead of meaning "unlimited".
		if cfg.DeltaBytesPerHour <= 0 {
			return app.Config{}, fmt.Errorf("--delta-bytes-per-hour 必须大于 0")
		}
		// Leaving the flag unset selects the engine default. An explicit zero is a
		// mistake: it must not read as "disable", because the live worker is
		// switched off with --delta-interval 0.
		canonicalSet := false
		fs.Visit(func(f *flag.Flag) {
			if f.Name == "canonical-interval" {
				canonicalSet = true
			}
		})
		if cfg.CanonicalInterval < 0 || (canonicalSet && cfg.CanonicalInterval == 0) {
			return app.Config{}, fmt.Errorf("--canonical-interval 必须大于 0（留空使用默认值；关闭实时同步请用 --delta-interval 0）")
		}
	}
	if uploadMode {
		if err := policy.Validate(); err != nil {
			return app.Config{}, err
		}
		cfg.UploadPolicy = &policy
	}
	if attachmentMode {
		seen := map[string]bool{}
		fs.Visit(func(f *flag.Flag) { seen[f.Name] = true })
		changed := seen["attachment-root"] || seen["attachment-max-count"] ||
			seen["attachment-total-bytes"] || seen["attachment-file-bytes"] || seen["attachment-depth"]
		if !attachments.enabled {
			if changed {
				return app.Config{}, fmt.Errorf("附件参数需要同时启用 --native-attachments-enabled")
			}
		} else {
			if (kind == app.Local || kind == app.Runner) && len(attachments.roots) == 0 {
				return app.Config{}, fmt.Errorf("%s 模式启用原生附件时必须显式提供至少一个 --attachment-root", kind)
			}
			for _, root := range attachments.roots {
				if !filepath.IsAbs(strings.TrimSpace(root)) {
					return app.Config{}, fmt.Errorf("--attachment-root 必须是绝对路径：%s", root)
				}
			}
			if attachmentMaxCount < 0 || attachmentTotalBytes < 0 || attachmentFileBytes < 0 || attachmentDepth < 0 {
				return app.Config{}, fmt.Errorf("附件上限不能为负数")
			}
			fileBytes := attachmentFileBytes
			if fileBytes == 0 {
				fileBytes = agentstate.DefaultMaxAttachmentFileBytes
			}
			totalBytes := attachmentTotalBytes
			if totalBytes == 0 {
				totalBytes = agentstate.DefaultMaxAttachmentTotalBytes
			}
			if fileBytes > totalBytes {
				return app.Config{}, fmt.Errorf("--attachment-file-bytes 不能超过 --attachment-total-bytes")
			}
			// Zero means "use the documented default" in the engine. Make the
			// resolved value explicit in the Config so callers never have to
			// re-interpret it.
			if attachmentMaxCount == 0 {
				attachmentMaxCount = agentstate.DefaultMaxAttachments
			}
			if attachmentTotalBytes == 0 {
				attachmentTotalBytes = agentstate.DefaultMaxAttachmentTotalBytes
			}
			if attachmentFileBytes == 0 {
				attachmentFileBytes = agentstate.DefaultMaxAttachmentFileBytes
			}
			if attachmentDepth == 0 {
				attachmentDepth = agentstate.DefaultMaxAttachmentDepth
			}
			attachmentPolicy := &agentstate.AttachmentPolicy{
				MaxCount:      attachmentMaxCount,
				MaxTotalBytes: attachmentTotalBytes,
				MaxFileBytes:  attachmentFileBytes,
				MaxDepth:      attachmentDepth,
			}
			if kind == app.Hub || kind == app.Verify {
				// A reader never receives a source root, explicit or implicit.
				attachmentPolicy.ReadOnly = true
			} else {
				attachmentPolicy.AllowedRoots = append([]string(nil), attachments.roots...)
			}
			cfg.AttachmentPolicy = attachmentPolicy
		}
	}
	cfg.HiddenTerminal = hidden
	cfg.Kind = kind
	if kind == app.Runner {
		seen := map[string]bool{}
		fs.Visit(func(f *flag.Flag) { seen[f.Name] = true })
		supplementChanged := seen["supplement-max-file-bytes"] || seen["supplement-max-total-bytes"] || seen["supplement-max-files"]
		if !workspacePolicy.supplements && supplementChanged {
			return app.Config{}, fmt.Errorf("补充包上限需要同时启用 --workspace-supplements-enabled")
		}
		if workspacePolicy.gitMaxBlobBytes < 0 || workspacePolicy.supplementFile <= 0 || workspacePolicy.supplementTotal <= 0 || workspacePolicy.supplementCount <= 0 {
			return app.Config{}, fmt.Errorf("代码快照与补充包上限必须为正数（--git-max-blob-bytes 可用 0 关闭检查）")
		}
		if workspacePolicy.supplementFile > workspacePolicy.supplementTotal {
			return app.Config{}, fmt.Errorf("--supplement-max-file-bytes 不能超过 --supplement-max-total-bytes")
		}
		cfg.WorkspacePolicy.AllowLFS = workspacePolicy.gitLFS
		cfg.WorkspacePolicy.MaxBlobBytes = workspacePolicy.gitMaxBlobBytes
		cfg.WorkspacePolicy.SupplementsEnabled = workspacePolicy.supplements
		cfg.WorkspacePolicy.SupplementMaxFileBytes = workspacePolicy.supplementFile
		cfg.WorkspacePolicy.SupplementMaxTotalBytes = workspacePolicy.supplementTotal
		cfg.WorkspacePolicy.SupplementMaxFiles = workspacePolicy.supplementCount
	}
	// Local and Runner share native homes on one machine. The default fence lives
	// here rather than in app.Run so a Config built by a test stays isolated.
	if (kind == app.Local || kind == app.Runner) && cfg.SharedLockDir == "" {
		cfg.SharedLockDir = app.DefaultSharedLockDir()
	}
	return cfg, nil
}

func applyCatalogDefaults(cfg *app.Config, agents []agentcatalog.Agent, defaults agentcatalog.Config, explicitHomes map[string]string) {
	for _, agent := range agents {
		if agent.LegacyHomeFlag() != "" {
			continue
		}
		name := agent.Name()
		if _, explicit := explicitHomes[name]; explicit {
			continue
		}
		def := defaults.Get(name)
		if def.Home == "" {
			continue
		}
		entry := cfg.AgentCatalog.Get(name)
		entry.Home = def.Home
		cfg.AgentCatalog.Set(name, entry.Home, entry.Bin)
	}
}

// agentPaths accepts repeated name=path values for generic Agent homes or bins.
type agentPaths map[string]string

func (a *agentPaths) String() string {
	if a == nil || len(*a) == 0 {
		return ""
	}
	parts := make([]string, 0, len(*a))
	for name, path := range *a {
		parts = append(parts, name+"="+path)
	}
	return strings.Join(parts, ",")
}

func (a *agentPaths) Set(value string) error {
	name, path, ok := strings.Cut(value, "=")
	name, path = strings.TrimSpace(name), strings.TrimSpace(path)
	if !ok || name == "" || path == "" {
		return fmt.Errorf("需要 name=path 格式：%s", value)
	}
	if !agentcatalog.Default().Supported(name) {
		return fmt.Errorf("不支持的 Agent：%s", name)
	}
	if *a == nil {
		*a = map[string]string{}
	}
	(*a)[name] = path
	return nil
}

// attachmentFlags groups the opt-in attachment closure switches. Roots are kept
// verbatim and never split: a path may contain a comma.
type attachmentFlags struct {
	enabled bool
	roots   repeatedStrings
}

type repeatedStrings []string

func (r *repeatedStrings) String() string { return strings.Join(*r, ",") }

func (r *repeatedStrings) Set(value string) error {
	if strings.TrimSpace(value) == "" {
		return fmt.Errorf("--attachment-root 不能为空")
	}
	*r = append(*r, value)
	return nil
}

// decimalInt64Value parses a base-10 integer. The standard integer flags also
// accept 0x and leading-zero octal, which would read "010" as 8 bytes.
type decimalInt64Value struct{ value *int64 }

func (v decimalInt64Value) String() string {
	if v.value == nil {
		return "0"
	}
	return strconv.FormatInt(*v.value, 10)
}

func (v decimalInt64Value) Set(raw string) error {
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return fmt.Errorf("需要十进制整数：%s", raw)
	}
	*v.value = n
	return nil
}

// decimalIntValue is decimalInt64Value for counts.
type decimalIntValue struct{ value *int }

func (v decimalIntValue) String() string {
	if v.value == nil {
		return "0"
	}
	return strconv.Itoa(*v.value)
}

func (v decimalIntValue) Set(raw string) error {
	n, err := strconv.Atoi(raw)
	if err != nil {
		return fmt.Errorf("需要十进制整数：%s", raw)
	}
	*v.value = n
	return nil
}

// originList accepts repeated flags and comma-separated values.
type originList []string

func (o *originList) String() string { return strings.Join(*o, ",") }

func (o *originList) Set(value string) error {
	*o = append(*o, splitOrigins(value)...)
	return nil
}

func splitOrigins(value string) []string {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	var out []string
	for _, part := range strings.Split(value, ",") {
		part = strings.TrimSpace(part)
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}
