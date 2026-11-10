package app

import (
	"agentrepo/internal/agentstate"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"agentrepo/internal/agents"
	"agentrepo/internal/agents/claude"
	"agentrepo/internal/agents/codex"
	"agentrepo/internal/auth"
	"agentrepo/internal/content"
	datalock "agentrepo/internal/platform/datalock"
	runner "agentrepo/internal/runner"
	sessions "agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
	"agentrepo/internal/sessions/redact"
	"agentrepo/internal/storage/contentfs"
	"agentrepo/internal/storage/sessionfs"
	"agentrepo/internal/storage/sqlite"
	terminal "agentrepo/internal/terminal"
	httpapi "agentrepo/internal/transport/httpapi"
	"agentrepo/internal/transport/hubclient"
	web "agentrepo/web"
)

// Kind selects one process mode.
type Kind string

const (
	Local       Kind = "local"
	Hub         Kind = "hub"
	Runner      Kind = "runner"
	RunnerStop  Kind = "runner-stop"
	CodeReclaim Kind = "code-reclaim"
	// Verify checks a stopped hub's SQLite references against its CAS files.
	// It opens the database, so it takes the same data-directory lock.
	Verify  Kind = "verify"
	Backup  Kind = "backup"
	Restore Kind = "restore"
	// BaselineTasks is the offline operator command for the private live
	// baseline task surface. It owns no server, engine or directory.
	BaselineTasks Kind = "baseline-tasks"
)

// Info is reported once the process is ready to serve, or ready to wait.
type Info struct {
	Kind Kind
	Addr string
}

// Config is the resolved command line. Paths may be relative; Run makes them absolute.
type Config struct {
	// resumeProbe runs native resume in an isolated home. Production leaves it
	// nil, which keeps every checkpoint partial. Only tests may inject one.
	resumeProbe agentstate.ResumeProbe
	// stateEngine replaces the production recovery engine. Only tests set it,
	// to validate protocol flow with explicitly labelled fixtures.
	stateEngine *agentstate.Engine
	// engine is the validated recovery engine built once by Run. It caches the
	// v1 default or the opt-in v2 attachment engine so every production path
	// shares one policy. Tests that skip Run may set stateEngine instead.
	engine *agentstate.Engine
	// AttachmentPolicy opts this process into the v2 native attachment closure.
	// Nil keeps the existing v1 default-deny engine. local and runner use the
	// explicit roots and limits; hub and verify force a read-only policy with no
	// source roots.
	AttachmentPolicy *agentstate.AttachmentPolicy
	// WorkerExecutable injects a real worker binary for process integration tests.
	WorkerExecutable string
	PruneObjects     bool
	// SessionAcquisition overrides the temporary default of accepting worker
	// readiness as native acquisition. A configured verifier must still succeed.
	SessionAcquisition func(context.Context, sessions.RunView, runner.ManagedProcess) (string, error)
	Kind               Kind
	Port               int
	DataDir            string
	CodexHome          string
	ClaudeHome         string
	CodexBin           string
	ClaudeBin          string
	WebDir             string
	NativeTerminal     bool
	HiddenTerminal     bool
	// HubURL is the runner's hub. It is dialed only when a pairing code or a
	// saved device token is present.
	HubURL string
	// AdminPassword is the hub administrator password. Empty disables password
	// login; AGENTREPO_ADMIN_PASSWORD is read by the command line parser.
	AdminPassword string
	// PublicOrigins are trusted browser origins for hub mode behind a TLS
	// proxy, for example https://hub.example.com. Local mode ignores them.
	PublicOrigins []string
	// TrustTailscaleServe opts into the explicitly configured same-host HTTPS proxy.
	TrustTailscaleServe bool
	// PairToken is a one-time arp_ code. DeviceName is the label stored for it.
	PairToken  string
	DeviceName string
	// CheckpointInterval is how often the runner freezes and uploads a native
	// checkpoint for a session it observes or manages. Zero disables periodic
	// capture; explicit Hub save requests still apply.
	CheckpointInterval time.Duration
	// DeltaInterval is the quiet period before a changed live session is
	// uploaded as a delta. Zero disables live projection and deltas.
	DeltaInterval time.Duration
	// DeltaBytesPerHour caps uploaded delta scope bytes per hour.
	DeltaBytesPerHour int64
	// LiveBootstrap permits live capture to create the first full baseline, and a
	// new one after a rewrite, automatically. Off by default: without it the
	// operator must save a full checkpoint, and live capture waits for it.
	LiveBootstrap bool
	// SessionPolicy is the transport policy stamped on lineages this Runner
	// creates. "connect-only" keeps the session to live remote control: no
	// history, projection, delta or checkpoint ever leaves the machine. Empty
	// means the historical sync policy.
	SessionPolicy string
	// RecoveryVerificationEnabled lets hub mode issue recovery verification
	// challenges. It is false by default and only hub mode reads it. Admin key
	// and profile management does not depend on this switch.
	RecoveryVerificationEnabled bool
	Assets                      fs.FS
	Ready                       func(Info)
	// RefreshInterval is how often local mode rescans native homes. Zero
	// keeps the five-second default. Tests set a shorter interval.
	// Runner uses it for known-session protocol progress, never discovery.
	RefreshInterval time.Duration
	// BeforePersist, if set, runs inside each Refresh after the scan and
	// before the snapshot is written. The service lock is held, so the hook
	// must not call back into the Service. Tests use it to hold a refresh
	// open across shutdown.
	BeforePersist func([]sessions.Session)
	// Output receives the verify report. Nil means stdout.
	Output                    io.Writer
	BackupPath                string
	RestorePath               string
	ReclaimRetire             bool
	ReclaimExpectedLedgerHash string
	ReclaimAttempt            string
	// BaselineAdmin selects the offline baseline task command. Only Kind
	// BaselineTasks reads it, and Run dispatches that kind before any server
	// resource is created. It carries expected identifiers, never a path.
	BaselineAdmin *BaselineAdminRequest
	// UploadPolicy bounds pending resumable uploads in hub and local mode. Nil
	// selects content.DefaultUploadPolicy.
	UploadPolicy *content.UploadPolicy
}

// Run blocks until ctx is cancelled or the server fails. It closes the SQLite
// file before returning so a caller can remove the data directory, including
// on Windows where an open database cannot be deleted.
func Run(ctx context.Context, cfg Config) error {
	if cfg.Kind == "" {
		cfg.Kind = Local
	}
	switch cfg.Kind {
	case Local, Hub, Runner, RunnerStop, CodeReclaim, Verify, Backup, Restore, BaselineTasks:
	default:
		return fmt.Errorf("未知运行模式：%s", cfg.Kind)
	}
	// Offline baseline administration is a local operator command. Dispatch it
	// before the port check, recovery-engine construction, path resolution,
	// directory creation and every lock: it must leave a missing data directory
	// missing, and the offline API takes the only lock itself for its action.
	if cfg.Kind == BaselineTasks {
		return runBaselineAdmin(ctx, cfg)
	}
	if cfg.Port < 0 || cfg.Port > 65535 {
		return fmt.Errorf("无效端口：%d", cfg.Port)
	}
	// Build and validate the native state engine before any lock is taken, any
	// directory is created or any goroutine starts. An invalid attachment policy
	// must stop startup; it must never silently fall back to the v1 engine.
	engine, err := cfg.buildRecoveryEngine()
	if err != nil {
		return err
	}
	cfg.engine = engine
	for _, dir := range []*string{&cfg.DataDir, &cfg.CodexHome, &cfg.ClaudeHome, &cfg.BackupPath, &cfg.RestorePath} {
		if *dir == "" {
			continue
		}
		abs, err := filepath.Abs(*dir)
		if err != nil {
			return err
		}
		*dir = abs
	}
	if cfg.DataDir == "" {
		return errors.New("缺少数据目录")
	}
	switch cfg.Kind {
	case Local:
		return runLocal(ctx, cfg)
	case Hub:
		return runHub(ctx, cfg)
	case RunnerStop:
		return stopRunner(ctx, cfg)
	case CodeReclaim:
		return runCodeReclaim(ctx, cfg)
	case Verify:
		return runVerify(ctx, cfg)
	case Backup:
		return runBackup(ctx, cfg)
	case Restore:
		return runRestore(ctx, cfg)
	default:
		return runRunner(ctx, cfg)
	}
}

// NotifyContext stops the process on Ctrl+C and on SIGTERM. SIGTERM is what
// the end-to-end tests send; handling it lets SQLite close its WAL files
// before exit.
func NotifyContext(parent context.Context) (context.Context, context.CancelFunc) {
	return signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
}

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

	svc, err := openResourcesWithUploadPolicy(cfg.DataDir, []sessions.Root{
		{Agent: "codex", Home: cfg.CodexHome},
		{Agent: "claude", Home: cfg.ClaudeHome},
	}, true, false, cfg.UploadPolicy)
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
	terminals, err := terminal.New(cfg.DataDir, claude.Transcript{}, codex.Transcript{})
	if err != nil {
		return err
	}
	terminals.SetPreflight(localSessionPreflight(nil))
	terminals.Executables["codex"] = cfg.CodexBin
	terminals.Executables["claude"] = cfg.ClaudeBin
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

func runHub(ctx context.Context, cfg Config) (runErr error) {
	// ValidateServeTrust also checks the origins, and it must run before the database opens.
	if err := httpapi.ValidateServeTrust(cfg.PublicOrigins, cfg.TrustTailscaleServe); err != nil {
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

	svc, err := openResourcesWithUploadPolicy(cfg.DataDir, nil, false, false, cfg.UploadPolicy)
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
// it cannot race a live hub writing the same SQLite file and WAL.
func runVerify(ctx context.Context, cfg Config) error {
	db := databasePath(cfg.DataDir)
	info, err := os.Stat(db)
	if err != nil {
		return fmt.Errorf("找不到 Hub 数据库 %s：%w", db, err)
	}
	if info.IsDir() {
		return fmt.Errorf("Hub 数据库路径是目录：%s", db)
	}
	lock, err := datalock.Acquire(cfg.DataDir)
	if err != nil {
		return err
	}
	defer func() {
		_ = lock.Unlock()
		_ = lock.Close()
	}()

	if cfg.PruneObjects {
		st, err := sqlite.Open(db)
		if err != nil {
			return err
		}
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
		closeErr := st.Close()
		if err = errors.Join(err, closeErr); err != nil {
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
	report, err := restoreCheckpointBundle(ctx, cfg)
	if err != nil {
		return err
	}
	return writeReport(cfg.Output, report)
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

func runRunner(ctx context.Context, cfg Config) (runErr error) {
	if err := validateHubURL(cfg.HubURL); err != nil {
		return err
	}
	if cfg.CheckpointInterval < 0 {
		cfg.CheckpointInterval = 0
	}
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return fmt.Errorf("无法创建数据目录：%w", err)
	}
	lock, err := datalock.Acquire(cfg.DataDir)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Unlock(); _ = lock.Close() }()
	ctx, cancelRunner := context.WithCancel(ctx)
	defer cancelRunner()
	control, err := startRunnerControl(cfg.DataDir, cancelRunner)
	if err != nil {
		return err
	}
	defer func() { runErr = errors.Join(runErr, control.finish(runErr)) }()
	if cfg.PairToken == "" && !runner.HasToken(cfg.DataDir) {
		log.Print("Runner 未配置配对码或设备令牌，不会连接 Hub。")
		if cfg.Ready != nil {
			cfg.Ready(Info{Kind: Runner})
		}
		<-ctx.Done()
		log.Print("Runner 已停止")
		return nil
	}
	if cfg.HubURL == "" {
		return errors.New("缺少 Hub 地址")
	}
	roots := []sessions.Root{}
	if cfg.CodexHome != "" {
		roots = append(roots, sessions.Root{Agent: "codex", Home: cfg.CodexHome})
	}
	if cfg.ClaudeHome != "" {
		roots = append(roots, sessions.Root{Agent: "claude", Home: cfg.ClaudeHome})
	}
	adapterMap := map[string]sessions.TranscriptAdapter{}
	for _, adapter := range agents.Transcripts() {
		adapterMap[adapter.Name()] = adapter
	}
	client := &runner.Client{
		Source:          &runnerSource{roots: roots, dir: cfg.DataDir},
		RefreshInterval: cfg.RefreshInterval,
		Transport:       &hubclient.ControlClient{HubURL: cfg.HubURL},
		DataDir:         cfg.DataDir,
		PairToken:       cfg.PairToken,
		DeviceName:      cfg.DeviceName,
		CodexBin:        cfg.CodexBin,
		ClaudeBin:       cfg.ClaudeBin,
		HistoryAdapters: adapterMap,
		ReadIncremental: func(path string, offset int64) (runner.IncrementalRead, error) {
			r, err := sessionfs.ReadIncrementalLines(path, offset)
			if err != nil {
				return runner.IncrementalRead{}, err
			}
			out := runner.IncrementalRead{NextOffset: r.NextOffset, FileHeadHash: r.FileHeadHash, Reset: r.Reset, Warnings: r.Warnings}
			for _, line := range r.Lines {
				out.Lines = append(out.Lines, runner.IncrementalLine{Offset: line.Offset, EndOffset: line.EndOffset, Data: line.Data})
			}
			return out, nil
		},
		DecodeIncremental: func(adapter sessions.TranscriptAdapter, lines []runner.IncrementalLine) ([]sessions.SyncedMessage, []sessions.WarningDetail) {
			converted := make([]sessionfs.IncrementalLine, len(lines))
			for i, line := range lines {
				converted[i] = sessionfs.IncrementalLine{Offset: line.Offset, EndOffset: line.EndOffset, Data: line.Data}
			}
			return sessionfs.DecodeIncremental(adapter, converted)
		},
		RedactText: redact.Text,
	}
	executor, err := runnerExecutor(cfg, client.Source, client.Transport.(*hubclient.ControlClient), cfg.WorkerExecutable)
	if err != nil {
		return err
	}
	client.Executor = executor
	protocolSource := &runnerSource{roots: roots, dir: cfg.DataDir, all: true, fast: true, discovery: client.Source.(*runnerSource).scanCache()}
	client.Protocol = runnerProtocol(cfg, protocolSource, client.Transport.(*hubclient.ControlClient), executor, adapterMap)
	client.Protocol.CheckpointInterval = cfg.CheckpointInterval
	schedule, closeJobs := configureCheckpointJobs(ctx, client.Protocol)
	defer closeJobs()
	configureHubRunner(cfg, client.Protocol, protocolSource, client.Transport.(*hubclient.ControlClient), executor, schedule)
	// Bodies wait for the live worker's delta schedule only when that worker runs.
	// Otherwise canonical history would never advance.
	client.Protocol.DeferBodies = cfg.DeltaInterval > 0
	var live *liveSync
	liveCtx, cancelLive := context.WithCancel(ctx)
	defer cancelLive()
	if cfg.DeltaInterval > 0 {
		live = newLiveSync(cfg, client.Protocol, protocolSource, client.Transport.(*hubclient.ControlClient), adapterMap)
		client.Protocol.Live = live.Offer
		go live.Run(liveCtx)
	}
	var joinOnce sync.Once
	var joinErr error
	client.BeforeClose = func() error {
		joinOnce.Do(func() {
			cancelLive()
			if live != nil {
				select {
				case <-live.Done():
					joinErr = live.preparationShutdownError()
				case <-time.After(5 * time.Second):
					joinErr = errors.New("live worker did not join before shutdown")
				}
			}
		})
		return joinErr
	}
	log.Print("Runner 正在连接 Hub")
	err = client.Run(ctx, func() {
		if cfg.Ready != nil {
			cfg.Ready(Info{Kind: Runner})
		}
	})
	if workerErr := client.BeforeClose(); workerErr != nil {
		return errors.Join(err, workerErr)
	}
	if !client.Protocol.LocalStopped {
		return errors.Join(err, client.ShutdownError, errors.New("runner local shutdown remains unconfirmed"))
	}
	// Hub failures leave durable local evidence for replay, not an invented failure to stop.
	return err
}

func refreshLoop(ctx context.Context, svc *sessions.Service, every time.Duration) {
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

func serve(ctx context.Context, cfg Config, svc *resources, terminals *terminal.Manager) error {
	assets, err := webAssets(cfg)
	if err != nil {
		return err
	}
	listener, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", cfg.Port))
	if err != nil {
		return fmt.Errorf("无法监听回环端口：%w", err)
	}
	_, port, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		_ = listener.Close()
		return err
	}
	app := &httpapi.Server{
		Sessions:     svc.Service,
		Streams:      sessionfs.Streamer{Adapters: agents.Transcripts()},
		Activity:     sessionfs.Streamer{Adapters: agents.Transcripts()},
		Blobs:        svc.blobs,
		Assets:       assets,
		AllowedHosts: httpapi.Hosts(port),
		Events:       svc.Service,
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
		app.TrustTailscaleServe = cfg.TrustTailscaleServe
		app.Auth = auth.NewAuthenticator(svc.db, cfg.AdminPassword)
		app.Devices = svc.devices
		app.Executions = sessions.NewExecutions(svc.db)
		// Structured approvals relay a bounded prompt and exactly one human
		// decision. The store is the only owner of that state; the Runner confirms
		// separately whether the Agent consumed the answer.
		app.Approvals = svc.db
		// The store resolves accepted recovery evidence only while this switch
		// is on. Set it before the first protocol read in Hub mode, and set it
		// explicitly even when false so a future default cannot turn it on.
		svc.db.SetRecoveryVerificationEnabled(cfg.RecoveryVerificationEnabled)
		engine := cfg.recoveryEngine()
		app.Protocol = lineage.New(svc.db, lineage.Options{VerifyCheckpoint: hubCheckpointVerifierWithEngine(cfg.DataDir, engine), ExtraCapabilities: nativeStateCapabilities(engine), RemoteControl: app.RemoteControlActive})
		app.StateEngine = engine
		app.NativeStateCapabilities = nativeStateCapabilities(engine)
		// Recovery verification is wired only for the Hub. local, runner and
		// verify never construct a RecoveryService, and only the hub command
		// accepts the enabling flag. The service is always present so an
		// administrator can register trust keys and profiles; Enabled is the
		// separate switch that lets it issue or submit.
		app.Recovery = lineage.NewRecoveryService(svc.db, lineage.RecoveryOptions{
			Enabled:       cfg.RecoveryVerificationEnabled,
			VerifyPackage: recoveryPackageVerifier(cfg.DataDir),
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
		})
	}
	serveDone := make(chan struct{})
	defer close(serveDone)
	go func() {
		select {
		case <-ctx.Done():
			shutdown()
		case <-serveDone:
		}
	}()

	addr := listener.Addr().String()
	if cfg.Kind == Local {
		log.Printf("AgentRepo: http://%s（Ctrl+C 停止服务；已打开的终端独立运行）", addr)
	} else {
		log.Printf("AgentRepo %s: http://%s", cfg.Kind, addr)
	}
	if cfg.Ready != nil {
		cfg.Ready(Info{Kind: cfg.Kind, Addr: addr})
	}
	err = httpServer.Serve(listener)
	// Join Shutdown and the runner wait before returning. runLocal and runHub
	// close SQLite as soon as serve returns.
	shutdown()
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func validateHubURL(raw string) error {
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("无效的 Hub 地址：%s", raw)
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
