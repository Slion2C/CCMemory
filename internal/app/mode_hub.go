package app

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"agentrepo/internal/auth"
	"agentrepo/internal/handoffhub"
	"agentrepo/internal/hubctl"
	"agentrepo/internal/platform/datalock"
	"agentrepo/internal/platform/dirpicker"
	"agentrepo/internal/platform/tailnet"
	"agentrepo/internal/promptattachments"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
	"agentrepo/internal/storage/contentfs"
	"agentrepo/internal/storage/sessionfs"
	"agentrepo/internal/storage/sqlite"
	"agentrepo/internal/terminal"
	"agentrepo/internal/transport/httpapi"
	web "agentrepo/web"
)

// Hub mode is the network-facing process: it validates transport, takes the
// data-directory lock before opening SQLite, assembles the Hub-specific
// protocol/handoff/recovery capabilities and serves them. This file also owns
// the HTTP server assembly shared with Local mode and the offline maintenance
// commands that inspect or restore a stopped Hub's database.

func runHub(ctx context.Context, cfg Config) (runErr error) {
	// Transport validation also checks TLS and origins, and it must run before
	// the database opens. The old Tailscale flag is a compatibility alias for
	// the generic same-host proxy trust.
	if err := httpapi.ValidateTransportConfig(
		cfg.ListenHost,
		cfg.TLSCert,
		cfg.TLSKey,
		cfg.TrustSameHostProxy || cfg.TrustTailscaleServe,
		cfg.PublicOrigins,
		httpapi.TailnetTransport{Enabled: cfg.Tailnet},
	); err != nil {
		return err
	}
	// Same server.lock as local mode, taken before the database is opened.
	lock, err := datalock.Acquire(cfg.DataDir)
	if err != nil {
		return err
	}
	defer func() {
		_ = lock.Unlock()
		_ = lock.Close()
	}()
	// A crash during restore leaves hub/.restore-pending.json. Resolve it before
	// SQLite can observe a database whose asset trees were already swapped.
	if err := recoverPendingRestore(cfg.DataDir); err != nil {
		return err
	}

	svc, err := openResourcesWithCatalog(cfg.DataDir, nil, cfg.agentCatalog().Transcripts(), false, false, cfg.UploadPolicy)
	if err != nil {
		return err
	}
	defer func() { runErr = errors.Join(runErr, svc.Close()) }()
	if problem := svc.Problem(); problem != nil {
		log.Printf("警告：%v", problem)
		log.Print("服务将以只读属性模式启动：修复或移走该文件后自动恢复保存。")
	}
	log.Printf("Hub 模式：SQLite 目录 %s（无本机扫描，无终端，需要登录）", filepath.Dir(databasePath(cfg.DataDir)))
	return serve(ctx, cfg, svc, nil)
}

// runVerify is an offline check for a stopped hub. It takes the data lock so
// it cannot race a live hub writing the same SQLite file and WAL. A pending
// restore marker is resolved before the database is required, because a crash
// between the asset swap and the database swap can leave the database parked.
func runVerify(ctx context.Context, cfg Config) error {
	db := databasePath(cfg.DataDir)
	pending, err := pendingRestoreExists(cfg.DataDir)
	if err != nil {
		return err
	}
	if !pending {
		// Preserve the historical error path: no data directory and no database
		// is not an initialization trigger for verify.
		if err := requireHubDatabase(db); err != nil {
			return err
		}
	}
	lock, err := datalock.Acquire(cfg.DataDir)
	if err != nil {
		return err
	}
	defer func() {
		_ = lock.Unlock()
		_ = lock.Close()
	}()
	if err := recoverPendingRestore(cfg.DataDir); err != nil {
		return err
	}
	if pending {
		if err := requireHubDatabase(db); err != nil {
			return err
		}
	}

	if cfg.PruneObjects || cfg.CompactDB {
		st, err := sqlite.Open(db)
		if err != nil {
			return err
		}
		if cfg.PruneObjects {
			err = st.PruneUnreferenced(ctx, func(digest string) error {
				if !lineage.ValidHash(digest) {
					return fmt.Errorf("无效的 CAS 摘要")
				}
				err := os.Remove(filepath.Join(contentfs.ObjectsDir(cfg.DataDir), digest[:2], digest))
				if os.IsNotExist(err) {
					return nil
				}
				return err
			})
		}
		var compactErr error
		if err == nil && cfg.CompactDB {
			compactErr = st.Compact(ctx)
		}
		closeErr := st.Close()
		if err = errors.Join(err, compactErr, closeErr); err != nil {
			return err
		}
	}
	svc, err := openResources(cfg.DataDir, nil, false, true)
	if err != nil {
		return err
	}
	defer func() { _ = svc.Close() }()
	report, err := svc.blobs.VerifyAll(ctx)
	if err != nil {
		return err
	}
	body, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return err
	}
	out := cfg.Output
	if out == nil {
		out = os.Stdout
	}
	if _, err := fmt.Fprintln(out, string(body)); err != nil {
		return err
	}
	if !report.OK {
		return fmt.Errorf("内容校验未通过：缺失 %d 个对象，损坏 %d 个对象，失效引用 %d 条",
			report.Missing, report.Corrupt, report.BrokenRefs)
	}
	return nil
}

func runBackup(ctx context.Context, cfg Config) (runErr error) {
	if cfg.BackupPath == "" {
		return errors.New("backup 缺少 --out")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Backup is not initialization. A typo must never create an empty source
	// database and produce a successful-looking empty backup.
	path := databasePath(cfg.DataDir)
	before, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("备份源数据库不可用：%w", err)
	}
	if !before.Mode().IsRegular() {
		return errors.New("备份源数据库必须为普通文件")
	}
	lock, err := datalock.Acquire(cfg.DataDir)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Unlock(); _ = lock.Close() }()
	after, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !after.Mode().IsRegular() || !os.SameFile(before, after) {
		return errors.New("备份源数据库在加锁前发生变化")
	}
	st, err := sqlite.Open(path)
	if err != nil {
		return err
	}
	defer func() { runErr = errors.Join(runErr, st.Close()) }()
	if err := backupCheckpointBundle(ctx, st, cfg); err != nil {
		return err
	}
	report, err := sqlite.VerifyBackup(ctx, cfg.BackupPath)
	if err != nil {
		return err
	}
	return writeReport(cfg.Output, report)
}

func runRestore(ctx context.Context, cfg Config) error {
	if cfg.RestorePath == "" {
		return errors.New("restore 缺少 --backup")
	}
	lock, err := datalock.Acquire(cfg.DataDir)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Unlock(); _ = lock.Close() }()
	// Finish or roll back any restore that crashed before this one starts, so a
	// new restore never layers a second transaction over an inconsistent state.
	if err := recoverPendingRestore(cfg.DataDir); err != nil {
		return err
	}
	report, err := restoreCheckpointBundle(ctx, cfg)
	if err != nil {
		return err
	}
	return writeReport(cfg.Output, report)
}

func pendingRestoreExists(dataDir string) (bool, error) {
	_, err := os.Lstat(restorePendingPath(dataDir))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func requireHubDatabase(db string) error {
	info, err := os.Stat(db)
	if err != nil {
		return fmt.Errorf("找不到 Hub 数据库 %s：%w", db, err)
	}
	if info.IsDir() {
		return fmt.Errorf("Hub 数据库路径是目录：%s", db)
	}
	return nil
}

func writeReport(out io.Writer, report sqlite.BackupReport) error {
	if out == nil {
		out = os.Stdout
	}
	body, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, string(body))
	return err
}

func serve(ctx context.Context, cfg Config, svc *resources, terminals *terminal.Manager) error {
	assets, err := webAssets(cfg)
	if err != nil {
		return err
	}
	listenHost := "127.0.0.1"
	if cfg.Kind == Hub && strings.TrimSpace(cfg.ListenHost) != "" {
		listenHost = strings.TrimSpace(cfg.ListenHost)
	}
	listener, err := net.Listen("tcp", net.JoinHostPort(listenHost, strconv.Itoa(cfg.Port)))
	if err != nil {
		return fmt.Errorf("无法监听端口 %s:%d：%w", listenHost, cfg.Port, err)
	}
	_, port, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		_ = listener.Close()
		return err
	}
	derivedDir := sessionfs.DerivedBase(cfg.DataDir)
	catalog := cfg.agentCatalog()
	transcripts := catalog.Transcripts()
	handoffAgents := catalog.HandoffAgents()
	agents := make([]httpapi.AgentInfo, 0, len(catalog.Agents()))
	for _, agent := range catalog.Agents() {
		agents = append(agents, httpapi.AgentInfo{
			Name:    agent.Name(),
			Display: agent.Display(),
			Handoff: handoffAgents.Supported(agent.Name()),
		})
	}
	boundPort, err := strconv.Atoi(port)
	if err != nil {
		_ = listener.Close()
		return fmt.Errorf("无法解析监听端口：%w", err)
	}
	app := &httpapi.Server{
		Agents:       agents,
		Sessions:     svc.Service,
		SessionKeys:  hubSessionKeyAuthorizer(cfg, svc),
		Streams:      sessionfs.Streamer{Adapters: transcripts, DerivedDir: derivedDir},
		Activity:     sessionfs.Streamer{Adapters: transcripts, DerivedDir: derivedDir},
		Blobs:        svc.blobs,
		Assets:       assets,
		AllowedHosts: httpapi.Hosts(port),
		Events:       svc.Service,
	}
	var attachmentStore *promptattachments.Store
	if cfg.Kind == Hub {
		attachmentStore = promptattachments.New(filepath.Join(cfg.DataDir, "hub", "prompt-attachments"))
		app.PromptAttachments = attachmentStore
		go runAttachmentCleanup(ctx, attachmentStore)
	}
	var hubLauncher *hubctl.Manager
	if cfg.Kind == Local {
		self, err := os.Executable()
		if err != nil {
			_ = listener.Close()
			return fmt.Errorf("无法定位 AgentRepo 可执行文件：%w", err)
		}
		hubLauncher, err = hubctl.New(hubctl.Options{
			Self:         self,
			LocalPort:    boundPort,
			LocalDataDir: cfg.DataDir,
		})
		if err != nil {
			_ = listener.Close()
			return fmt.Errorf("无法准备 Hub 启动器：%w", err)
		}
		app.HubLauncher = hubLauncher
	}
	if cfg.Kind == Local {
		// The native chooser belongs to this machine. Hub mode leaves it nil so
		// the picker routes stay unavailable to remote browsers.
		app.DirectoryPicker = dirpicker.Pick
		// The proxy split edits files under this Windows user's own config
		// directories, so it is assembled only for Local mode.
		app.TailscaleProxy = newTailscaleProxy()
		// Ordinary Git worktrees are a Local-mode capability: the Hub owns no
		// repository on this machine and a remote browser must never be able to
		// create or delete host directories.
		app.LocalWorktrees = newLocalWorktrees()
	}
	if terminals != nil {
		terminals.SnapshotNative = func() ([]sessions.Session, error) {
			if _, _, err := svc.Service.Refresh(); err != nil {
				return nil, err
			}
			items, _, err := svc.Service.List()
			return items, err
		}
		app.Terminal = terminals
	}
	if cfg.Kind == Hub {
		origins, hosts, err := httpapi.ParsePublicOrigins(cfg.PublicOrigins)
		if err != nil {
			_ = listener.Close()
			return err
		}
		for host := range hosts {
			app.AllowedHosts[host] = true
		}
		app.PublicOrigins = origins
		app.TrustTailscaleServe = cfg.TrustSameHostProxy || cfg.TrustTailscaleServe
		app.Auth = auth.NewAuthenticator(svc.db, cfg.AdminPassword)
		app.Devices = svc.devices
		app.Executions = sessions.NewExecutions(svc.db)
		app.Approvals = svc.db
		// The store resolves accepted recovery evidence only while this switch
		// is on. Set it before the first protocol read in Hub mode, and set it
		// explicitly even when false so a future default cannot turn it on.
		svc.db.SetRecoveryVerificationEnabled(cfg.RecoveryVerificationEnabled)
		engine := cfg.recoveryEngine()
		summaries := contentfs.NewSummaryStore(cfg.DataDir)
		// The Hub has no device adapters, but it validates handoff Agents
		// through the same composition-root catalogue a Runner uses.
		agentCatalog := cfg.agentCatalog()
		app.Protocol = lineage.New(svc.db, lineage.Options{
			VerifyCheckpoint:  hubCheckpointVerifierWithEngine(cfg.DataDir, engine),
			ExtraCapabilities: hubCapabilities(engine),
			RemoteControl:     app.RemoteControlActive,
			SummaryCleanup:    handoffSummaryCleaner{store: svc.db, cas: summaries}.DeleteSummaries,
			HandoffAgents:     agentCatalog,
			AutoListen:        cfg.AutoListen,
		})
		app.Handoffs = handoffhub.New(svc.db, handoffSource{protocol: app.Protocol}, handoffhub.Options{
			Summaries: summaries,
			Targets:   handoffTargetLineage{protocol: app.Protocol},
			Redactor:  handoffRedactor{},
			Agents:    agentCatalog.HandoffAgents(),
		})
		app.HandoffDevices = handoffhub.NewDevice(svc.db, handoffhub.Options{
			Summaries: summaries,
			Binder:    handoffTargetBinder{protocol: app.Protocol},
			Redactor:  handoffRedactor{},
		})
		app.StateEngine = engine
		app.NativeStateCapabilities = hubCapabilities(engine)
		// Recovery verification is wired only for the Hub. local, runner and
		// verify never construct a RecoveryService, and only the hub command
		// accepts the enabling flag. The service is always present so an
		// administrator can register trust keys and profiles; Enabled is the
		// separate switch that lets it issue or submit.
		app.Recovery = lineage.NewRecoveryService(svc.db, lineage.RecoveryOptions{
			Enabled:       cfg.RecoveryVerificationEnabled,
			VerifyPackage: recoveryPackageVerifier(cfg.DataDir, agentCatalog),
		})
		if err := app.Executions.Recover(ctx, "", ""); err != nil {
			_ = listener.Close()
			return err
		}
	}
	// Hub control sockets are hijacked. Cancelling this context ends their
	// reads, and CloseAll drops the TCP connection. Shutdown alone leaves
	// both the goroutine and the database in use. Serve returns when the
	// listener closes, which is before Shutdown waits out in-flight handlers,
	// so both the signal path and the Serve caller join shutdown before the
	// caller closes SQLite.
	baseCtx, cancelBase := context.WithCancel(context.Background())
	defer cancelBase()
	httpServer := &http.Server{
		Handler:           app.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
		TLSConfig:         &tls.Config{MinVersion: tls.VersionTLS12},
	}
	httpServer.BaseContext = func(net.Listener) context.Context { return baseCtx }
	var once sync.Once
	shutdown := func() {
		once.Do(func() {
			cancelBase()
			// An accepted connection can enter its handler after the listener
			// has closed. Refuse registration before Shutdown, then wait for
			// every non-hijacked handler. Hijacked runners are waited below.
			app.BeginShutdown()
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := httpServer.Shutdown(shutdownCtx); err != nil {
				_ = httpServer.Close()
			}
			app.WaitRunners()
			app.WaitHandlers()
			if hubLauncher != nil {
				if err := hubLauncher.Close(); err != nil {
					log.Printf("停止 Hub 失败：%v", err)
				}
			}
		})
	}
	serveDone := make(chan struct{})
	defer close(serveDone)
	// Serve the loopback listener first. Enrolling an embedded node can wait for
	// an interactive login, and that must never make the local entry point
	// unreachable.
	serveErr := make(chan error, 1)
	go func() {
		select {
		case <-ctx.Done():
			shutdown()
		case <-serveDone:
		}
	}()

	addr := listener.Addr().String()
	certFile, keyFile := strings.TrimSpace(cfg.TLSCert), strings.TrimSpace(cfg.TLSKey)
	scheme := "http"
	serve := func() error { return httpServer.Serve(listener) }
	if cfg.Kind == Hub && certFile != "" && keyFile != "" {
		scheme = "https"
		serve = func() error { return httpServer.ServeTLS(listener, certFile, keyFile) }
	}
	if cfg.Kind == Local {
		log.Printf("AgentRepo: http://%s（Ctrl+C 停止服务；已打开的终端独立运行）", addr)
	} else {
		log.Printf("AgentRepo %s: %s://%s", cfg.Kind, scheme, addr)
	}
	if cfg.Ready != nil {
		cfg.Ready(Info{Kind: cfg.Kind, Addr: addr})
	}
	// The loopback listener runs in the background so a slow tailnet enrolment
	// cannot delay it; the tailnet listener is started above, before this point.
	go func() { serveErr <- serve() }()

	// The embedded node is started after the loopback listener is serving, so a
	// tailnet problem never takes the local entry point down with it.
	var tailnetNode *tailnet.Node
	if cfg.Kind == Hub && cfg.Tailnet {
		node, nodeErr := tailnet.Open(ctx, tailnet.Options{
			Dir:      tailnet.StateDir(cfg.DataDir),
			Hostname: cfg.TailnetHostname,
			Logf:     tailnetLogf,
		})
		if nodeErr != nil {
			log.Printf("警告：%v", nodeErr)
			log.Print("Hub 只提供回环入口；修复后可用 --tailnet 重新启动")
		} else {
			domain := node.Domain()
			if domain == "" {
				log.Print("警告：tailnet 未启用 HTTPS 证书，内置节点无法提供远程入口")
				_ = node.Close()
			} else {
				tailnetNode = node
				defer func() { _ = tailnetNode.Close() }()
				// The loopback listener is already serving, so the host whitelist
				// is read concurrently. AddTailnetDomain takes the server's lock
				// and normalizes the certificate domain atomically.
				app.AddTailnetDomain(domain)
				remote, listenErr := node.ListenTLS()
				if listenErr != nil {
					log.Printf("警告：tailnet 入口无法监听：%v", listenErr)
				} else {
					log.Printf("AgentRepo hub（tailnet）: https://%s", domain)
					go func() {
						if err := httpServer.Serve(remote); err != nil && !errors.Is(err, http.ErrServerClosed) {
							log.Printf("tailnet 入口停止：%v", err)
						}
					}()
				}
			}
		}
	}
	err = <-serveErr
	// Join Shutdown and the runner wait before returning. runLocal and runHub
	// close SQLite as soon as serve returns.
	shutdown()
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func webAssets(cfg Config) (fs.FS, error) {
	if cfg.Assets != nil {
		return cfg.Assets, nil
	}
	if cfg.WebDir != "" {
		return os.DirFS(cfg.WebDir), nil
	}
	sub, err := fs.Sub(web.Assets, "dist")
	if err != nil {
		return nil, fmt.Errorf("无法读取内嵌网页资源：%w", err)
	}
	return sub, nil
}

const (
	// promptAttachmentCleanupInterval is deliberately much longer than an Agent
	// turn: prompt images are only useful until their message has been sent, and
	// the default TTL is days. A scan every few hours is enough to reclaim space.
	promptAttachmentCleanupInterval = 6 * time.Hour
	// The first pass runs soon after start so an upgrade with a long-stale store
	// does not wait a full interval, without competing with startup work.
	promptAttachmentCleanupInitialDelay = time.Minute
)

// runAttachmentCleanup applies the prompt-attachment TTL while the Hub serves.
// It is a maintenance task, not a correctness path: failures are logged and
// retried on the next cadence, and it stops with the process context.
func runAttachmentCleanup(ctx context.Context, store *promptattachments.Store) {
	if store == nil {
		return
	}
	clean := func() {
		result, err := store.CleanupExpired(time.Now())
		if err != nil {
			log.Printf("提示词附件过期清理失败：%v", err)
			return
		}
		if result.Attachments > 0 || result.Objects > 0 {
			log.Printf("提示词附件过期清理：%d 个附件、%d 个对象", result.Attachments, result.Objects)
		}
	}
	timer := time.NewTimer(promptAttachmentCleanupInitialDelay)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			clean()
			timer.Reset(promptAttachmentCleanupInterval)
		}
	}
}
