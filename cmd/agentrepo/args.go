package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"agentrepo/internal/mode"
)

func parseArgs(args []string) (mode.Config, error) {
	return parseArgsOutput(args, os.Stderr)
}

func parseArgsOutput(args []string, output io.Writer) (mode.Config, error) {
	kind := mode.Local
	rest := args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		switch args[0] {
		case "local", "hub", "runner":
			kind = mode.Kind(args[0])
			rest = args[1:]
		default:
			return mode.Config{}, fmt.Errorf("未知命令 %q（可用：local、hub、runner）", args[0])
		}
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return mode.Config{}, err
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
		fmt.Fprintf(fs.Output(), "用法：agentrepo [local|hub|runner] [参数]\n\n")
		fmt.Fprintf(fs.Output(), "不带子命令时按 local 模式启动，并兼容原有参数。\n\n")
		fs.PrintDefaults()
	}

	var cfg mode.Config
	cfg.Kind = kind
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
	if kind == mode.Runner {
		fs.StringVar(&cfg.HubURL, "hub", "", "Hub 地址（本里程碑只校验格式，不会建立连接）")
	}
	if err := fs.Parse(rest); err != nil {
		return mode.Config{}, err
	}
	if fs.NArg() != 0 {
		return mode.Config{}, fmt.Errorf("无法识别的参数：%s", strings.Join(fs.Args(), " "))
	}
	cfg.HiddenTerminal = hidden
	cfg.Kind = kind
	return cfg, nil
}
