package app

import (
	"context"
	"errors"
	"log"
	"sync"
	"time"

	"agentrepo/internal/catalog"
	datalock "agentrepo/internal/platform/datalock"
	terminal "agentrepo/internal/terminal"
)

// Local mode is the on-machine process: it scans native Agent homes, persists
// the session snapshot, owns the terminal manager and runs the refresh loop.
// The HTTP server assembly is shared with Hub mode (see mode_hub.go).

func runLocal(ctx context.Context, cfg Config) (runErr error) {
	// The lock must be held before SQLite is opened. Refresh replaces the
	// persisted session snapshot, so a local process that loses the race with
	// a hub must fail here instead of wiping that snapshot and only then
	// discovering the directory is busy.
	lock, err := datalock.Acquire(cfg.DataDir)
	if err != nil {
		return err
	}
	defer func() {
		_ = lock.Unlock()
		_ = lock.Close()
	}()

	svc, err := openResourcesWithCatalog(cfg.DataDir, cfg.agentCatalog().Roots(), cfg.agentCatalog().Transcripts(), true, false, cfg.UploadPolicy)
	if err != nil {
		return err
	}
	defer func() { runErr = errors.Join(runErr, svc.Close()) }()

	if problem := svc.Problem(); problem != nil {
		log.Printf("警告：%v", problem)
		log.Print("服务将以只读属性模式启动：修复或移走该文件后自动恢复保存。")
	}
	warnings, _, err := svc.Refresh()
	if err != nil {
		return err
	}
	for _, warning := range warnings {
		log.Print(warning)
	}
	items, _, err := svc.List()
	if err != nil {
		return err
	}
	log.Printf("已发现 %d 个本地会话", len(items))

	// The process owns the lease; the manager only owns launch registration.
	terminals, err := terminal.New(cfg.DataDir, cfg.commandAdapters()...)
	if err != nil {
		return err
	}
	// Agents started here get the same configured proxy as on a Runner; the
	// Windows system proxy is invisible to them.
	agentEnv, err := agentEnvironment(cfg)
	if err != nil {
		return err
	}
	terminals.AgentEnv = agentEnv
	terminals.SharedLockDir = cfg.SharedLockDir
	terminals.OwnerMode = terminal.OwnerModeLocal
	terminals.SetPreflight(localSessionPreflight(cfg.agentCatalog(), nil))
	cfg.configureTerminal(terminals)
	if cfg.NativeTerminal {
		terminals.Open = terminal.OpenNative
		log.Print("已启用可见原生终端窗口（--native-terminal）：网页终端仍共享同一 PTY 与同一 Agent 进程")
	}
	if cfg.HiddenTerminal && !cfg.NativeTerminal {
		log.Print("提示：--hidden-terminal 已弃用；隐藏终端现为默认行为，无需再传该参数")
	}

	if cfg.BeforePersist != nil {
		svc.SetBeforePersist(cfg.BeforePersist)
	}
	// The loop shares the parent context so cancellation stops further scans,
	// but an in-flight Refresh is allowed to finish. Waiting before return
	// is what keeps svc.Close from running while that snapshot is still being
	// written.
	loopCtx, cancelLoop := context.WithCancel(ctx)
	defer cancelLoop()
	var refreshDone sync.WaitGroup
	refreshDone.Add(1)
	go func() {
		defer refreshDone.Done()
		refreshLoop(loopCtx, svc.Service, cfg.RefreshInterval)
	}()
	err = serve(ctx, cfg, svc, terminals)
	cancelLoop()
	refreshDone.Wait()
	return err
}

func refreshLoop(ctx context.Context, svc *catalog.Service, every time.Duration) {
	if every <= 0 {
		every = 5 * time.Second
	}
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			// Do not select on ctx here. Refresh must run to completion so
			// the snapshot is committed before the caller closes SQLite.
			if _, _, err := svc.Refresh(); err != nil {
				log.Printf("目录刷新失败：%v", err)
			}
		}
	}
}
