package main

import (
	"context"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"time"

	"agentrepo/internal/server"
	"agentrepo/internal/sessions"
	"agentrepo/internal/terminal"
	"agentrepo/web"
)

// config mirrors the shared flag contract: the HTTP port, data directory, both
// native homes, both Agent executable overrides and an optional external web
// directory. Nothing here is stored for a later ticket; every field is used by
// run below.
type config struct {
	port       int
	dataDir    string
	codexHome  string
	claudeHome string
	codexBin   string
	claudeBin  string
	webDir     string
	// hiddenTerminal is the test-only automation seam: workers run without a
	// visible native console. Manual launches leave it false.
	hiddenTerminal bool
}

func main() {
	// Internal worker entry: `agentrepo __terminal <launch-spec>`. The service
	// starts this in its own native console; it is not a user-facing command.
	if len(os.Args) >= 2 && os.Args[1] == "__terminal" {
		if len(os.Args) != 3 {
			fmt.Fprintln(os.Stderr, "内部终端 Worker 参数错误")
			os.Exit(1)
		}
		if err := terminal.Run(os.Args[2]); err != nil {
			log.Print(err)
			os.Exit(1)
		}
		return
	}
	if err := run(parseFlags()); err != nil {
		log.Fatal(err)
	}
}

func parseFlags() config {
	home, err := os.UserHomeDir()
	if err != nil {
		log.Fatal(err)
	}
	defaultHome := func(env, fallback string) string {
		if value := os.Getenv(env); value != "" {
			return value
		}
		return filepath.Join(home, fallback)
	}

	var cfg config
	flag.IntVar(&cfg.port, "port", 7433, "本地 HTTP 端口（仅监听 127.0.0.1；0 表示随机端口）")
	flag.StringVar(&cfg.dataDir, "data-dir", filepath.Join(home, ".agentrepo"), "管理数据目录")
	flag.StringVar(&cfg.codexHome, "codex-home", defaultHome("CODEX_HOME", ".codex"), "Codex 原生会话目录")
	flag.StringVar(&cfg.claudeHome, "claude-home", defaultHome("CLAUDE_CONFIG_DIR", ".claude"), "Claude 原生会话目录")
	flag.StringVar(&cfg.codexBin, "codex-bin", "", "Codex 可执行文件或入口脚本")
	flag.StringVar(&cfg.claudeBin, "claude-bin", "", "Claude 可执行文件或入口脚本")
	flag.StringVar(&cfg.webDir, "web-dir", "", "使用外部静态资源目录（开发调试）")
	flag.BoolVar(&cfg.hiddenTerminal, "hidden-terminal", false, "仅用于自动化测试：不显示原生终端窗口")
	flag.Parse()
	return cfg
}

func run(cfg config) error {
	if cfg.port < 0 || cfg.port > 65535 {
		return fmt.Errorf("无效端口：%d", cfg.port)
	}
	for _, dir := range []*string{&cfg.dataDir, &cfg.codexHome, &cfg.claudeHome} {
		abs, err := filepath.Abs(*dir)
		if err != nil {
			return err
		}
		*dir = abs
	}
	if err := os.MkdirAll(cfg.dataDir, 0o700); err != nil {
		return fmt.Errorf("无法创建数据目录：%w", err)
	}

	// Management attributes live in the data directory, independent of the
	// native transcripts. A corrupt file must not stop the read-only catalog:
	// the server warns, refuses metadata writes, and the UI shows a banner.
	metadata, err := sessions.OpenMetadata(cfg.dataDir)
	if err != nil {
		return fmt.Errorf("无法打开管理属性目录：%w", err)
	}
	if problem := metadata.Problem(); problem != nil {
		log.Printf("警告：%v", problem)
		log.Print("服务将以只读属性模式启动：修复或移走该文件后自动恢复保存。")
	}

	// Both native homes are scanned read-only; format differences live behind
	// the adapters in internal/agents.
	catalog := sessions.New([]sessions.Root{
		{Agent: "codex", Home: cfg.codexHome},
		{Agent: "claude", Home: cfg.claudeHome},
	})
	items, warnings := catalog.Refresh()
	for _, warning := range warnings {
		log.Print(warning)
	}
	log.Printf("已发现 %d 个本地会话", len(items))

	assets, err := webAssets(cfg.webDir)
	if err != nil {
		return err
	}

	// The launch registry lives beside the metadata under --data-dir. Each
	// launch owns one worker in its own console and never stops with the
	// service.
	terminals, err := terminal.New(cfg.dataDir)
	if err != nil {
		return err
	}
	terminals.Executables["codex"] = cfg.codexBin
	terminals.Executables["claude"] = cfg.claudeBin
	if cfg.hiddenTerminal {
		// Test-only: keep every worker off the desktop. A normal manual launch
		// still opens the native console so the user can see and operate it.
		terminals.Open = terminal.OpenHidden
		log.Print("测试模式：原生终端窗口已隐藏（--hidden-terminal）")
	}

	listener, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", cfg.port))
	if err != nil {
		return fmt.Errorf("无法监听回环端口：%w", err)
	}
	_, port, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		return err
	}

	app := &server.Server{
		Catalog:      catalog,
		Metadata:     metadata,
		Terminal:     terminals,
		Assets:       assets,
		AllowedHosts: server.Hosts(port),
	}
	httpServer := &http.Server{
		Handler:           app.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	// Native directories are rescanned every five seconds; POST /api/refresh
	// forces an immediate scan.
	go func() {
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				catalog.Refresh()
			}
		}
	}()
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpServer.Shutdown(shutdown)
	}()

	log.Printf("AgentRepo: http://127.0.0.1:%s（Ctrl+C 停止服务；已打开的原生终端独立运行）", port)
	if err := httpServer.Serve(listener); err != nil && err != http.ErrServerClosed {
		return err
	}
	return nil
}

func webAssets(webDir string) (fs.FS, error) {
	if webDir != "" {
		return os.DirFS(webDir), nil
	}
	sub, err := fs.Sub(web.Assets, "dist")
	if err != nil {
		return nil, fmt.Errorf("无法读取内嵌网页资源：%w", err)
	}
	return sub, nil
}
