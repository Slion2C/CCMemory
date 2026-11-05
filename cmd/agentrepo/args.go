package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	app "agentrepo/internal/app"
)

func parseArgs(args []string) (app.Config, error) {
	return parseArgsOutput(args, os.Stderr)
}

func parseArgsOutput(args []string, output io.Writer) (app.Config, error) {
	kind := app.Local
	rest := args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		switch args[0] {
		case "local", "hub", "runner", "verify", "backup", "restore":
			kind = app.Kind(args[0])
			rest = args[1:]
		default:
			return app.Config{}, fmt.Errorf("未知命令 %q（可用：local、hub、runner、verify、backup、restore）", args[0])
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
		fmt.Fprintf(fs.Output(), "用法：agentrepo [local|hub|runner|verify|backup|restore] [参数]\n\n")
		fmt.Fprintf(fs.Output(), "不带子命令时按 local 模式启动，并兼容原有参数。\n\n")
		if kind == app.Verify {
			fmt.Fprintf(fs.Output(), "verify 检查已停止的 Hub 的 SQLite 引用与内容文件是否一致，并以 JSON 输出报告。\n\n")
		}
		fs.PrintDefaults()
	}

	var cfg app.Config
	cfg.Kind = kind
	var publicOrigins originList
	fs.IntVar(&cfg.Port, "port", 7433, "本地 HTTP 端口（仅监听 127.0.0.1；0 表示随机端口）")
	fs.StringVar(&cfg.DataDir, "data-dir", filepath.Join(home, ".agentrepo"), "管理数据目录")
	fs.StringVar(&cfg.CodexHome, "codex-home", defaultHome("CODEX_HOME", ".codex"), "Codex 原生会话目录")
	fs.StringVar(&cfg.ClaudeHome, "claude-home", defaultHome("CLAUDE_CONFIG_DIR", ".claude"), "Claude 原生会话目录")
	fs.StringVar(&cfg.CodexBin, "codex-bin", "", "Codex 可执行文件或入口脚本")
	fs.StringVar(&cfg.ClaudeBin, "claude-bin", "", "Claude 可执行文件或入口脚本")
	fs.StringVar(&cfg.WebDir, "web-dir", "", "使用外部静态资源目录（开发调试）")
	fs.BoolVar(&cfg.NativeTerminal, "native-terminal", false, "为每次启动打开可见的原生控制台窗口；默认不打开，只使用网页终端")
	var hidden bool
	fs.BoolVar(&hidden, "hidden-terminal", false, "已弃用：隐藏终端现为默认行为，该参数不再有任何作用")
	if kind == app.Hub {
		fs.StringVar(&cfg.AdminPassword, "admin-password", "", "Hub 管理员口令（也可用环境变量 AGENTREPO_ADMIN_PASSWORD）")
		fs.Var(&publicOrigins, "public-origin", "Hub 可信的外部 Origin，可重复或用逗号分隔（也可用环境变量 AGENTREPO_PUBLIC_ORIGIN）")
	}
	if kind == app.Runner {
		fs.Func("workspace", "本机用于检查点恢复的已有 Git 仓库路径，可重复指定", func(dir string) error {
			path, err := filepath.Abs(dir)
			if err == nil {
				cfg.WorkspaceRoots = append(cfg.WorkspaceRoots, path)
			}
			return err
		})
		fs.StringVar(&cfg.HubURL, "hub", "", "Hub 地址")
		fs.StringVar(&cfg.HubURL, "hub-url", "", "Hub 地址")
		fs.StringVar(&cfg.PairToken, "pair-token", "", "一次性设备配对码")
		fs.StringVar(&cfg.DeviceName, "device-name", "", "设备名称")
		fs.DurationVar(&cfg.CheckpointInterval, "checkpoint-interval", 15*time.Minute, "定时保存原生检查点的间隔；0 表示关闭（Hub 手动保存不受影响）")
	}
	if kind == app.Verify {
		fs.BoolVar(&cfg.PruneObjects, "prune-unreferenced", false, "在停止的 Hub 中清理没有引用、pin 或上传任务的 CAS 对象")
	}
	if kind == app.Backup {
		fs.StringVar(&cfg.BackupPath, "out", "", "备份输出文件")
	}
	if kind == app.Restore {
		fs.StringVar(&cfg.RestorePath, "backup", "", "待恢复的备份文件")
	}
	if err := fs.Parse(rest); err != nil {
		return app.Config{}, err
	}
	if kind == app.Hub && cfg.AdminPassword == "" {
		cfg.AdminPassword = os.Getenv("AGENTREPO_ADMIN_PASSWORD")
	}
	if kind == app.Hub {
		if len(publicOrigins) == 0 {
			cfg.PublicOrigins = splitOrigins(os.Getenv("AGENTREPO_PUBLIC_ORIGIN"))
		} else {
			cfg.PublicOrigins = append([]string(nil), publicOrigins...)
		}
	}
	if fs.NArg() != 0 {
		return app.Config{}, fmt.Errorf("无法识别的参数：%s", strings.Join(fs.Args(), " "))
	}
	cfg.HiddenTerminal = hidden
	cfg.Kind = kind
	return cfg, nil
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
