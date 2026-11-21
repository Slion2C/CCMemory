package app

import (
	"agentrepo/internal/agentcatalog"
	"agentrepo/internal/agentstate"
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
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"agentrepo/internal/auth"
	"agentrepo/internal/catalog"
	"agentrepo/internal/checkpointengine"
	"agentrepo/internal/content"
	"agentrepo/internal/handoffengine"
	"agentrepo/internal/handoffhub"
	"agentrepo/internal/hubctl"
	datalock "agentrepo/internal/platform/datalock"
	"agentrepo/internal/platform/dirpicker"
	"agentrepo/internal/promptattachments"
	runner "agentrepo/internal/runner"
	"agentrepo/internal/runnerengine"
	sessions "agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
	"agentrepo/internal/storage/contentfs"
	"agentrepo/internal/storage/gitcheckpoint"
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
// AgentConfig is shared by local and runner modes: native homes and binaries.
type AgentConfig struct {
	// Legacy per-Agent fields. New Agents use AgentCatalog; these remain as a
	// compatibility input for existing scripts and tests.
	CodexHome  string
	ClaudeHome string
	CodexBin   string
	ClaudeBin  string
}

// AgentCatalog is the generic Agent configuration. Entries here take
// precedence over the legacy AgentConfig fields.
type AgentCatalog = agentcatalog.Config

// LocalConfig is local-mode-only configuration.
type LocalConfig struct {
	NativeTerminal bool
	HiddenTerminal bool
	// BeforePersist, if set, runs inside each Refresh after the scan and
	// before the snapshot is written. The service lock is held, so the hook
	// must not call back into the Service. Tests use it to hold a refresh
	// open across shutdown.
	BeforePersist func([]sessions.Session)
}

// HubConfig is hub-mode-only configuration.
type HubConfig struct {
	// AdminPassword is the hub administrator password. Empty disables password
	// login; AGENTREPO_ADMIN_PASSWORD is read by the command line parser.
	AdminPassword string
	// ListenHost is the Hub bind address. The default remains loopback; a
	// non-loopback address requires TLS and an explicit public origin.
	ListenHost string
	// TLSCert and TLSKey enable native HTTPS/WSS termination at Hub. Both must
	// be set together; an empty pair keeps the loopback HTTP default.
	TLSCert string
	TLSKey  string
	// PublicOrigins are trusted browser origins for hub mode behind a TLS
	// proxy or a native TLS endpoint, for example https://hub.example.com.
	// Local mode ignores them.
	PublicOrigins []string
	// TrustSameHostProxy opts into an explicitly configured same-host HTTPS
	// reverse proxy. TrustTailscaleServe is the deprecated compatibility flag.
	TrustSameHostProxy bool
	// TrustTailscaleServe is kept for existing callers; it is ORed with
	// TrustSameHostProxy by the command line parser and Hub startup.
	TrustTailscaleServe bool
	// RecoveryVerificationEnabled lets hub mode issue recovery verification
	// challenges. It is false by default and only hub mode reads it. Admin key
	// and profile management does not depend on this switch.
	RecoveryVerificationEnabled bool
}

// RunnerConfig is runner-mode-only configuration.
type RunnerConfig struct {
	// resumeProbe runs native resume in an isolated home. Production leaves it
	// nil, which keeps every checkpoint partial. Only tests may inject one.
	resumeProbe agentstate.ResumeProbe
	// stateEngine replaces the production recovery engine. Only tests set it,
	// to validate protocol flow with explicitly labelled fixtures.
	stateEngine *agentstate.Engine
	// WorkerExecutable injects a real worker binary for process integration tests.
	WorkerExecutable string
	// SessionAcquisition overrides the temporary default of accepting worker
	// readiness as native acquisition. A configured verifier must still succeed.
	SessionAcquisition func(context.Context, sessions.RunView, runner.ManagedProcess) (string, error)
	// HubURL is the runner's hub. It is dialed only when a pairing code or a
	// saved device token is present.
	HubURL string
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
	// SessionPolicy is stamped into new lineages created by this Runner.
	SessionPolicy string
}

// Config is the command-line input. Mode-specific fields are embedded so the
// parser and existing call sites keep direct field access.
type Config struct {
	AgentConfig
	LocalConfig
	HubConfig
	RunnerConfig
	AgentCatalog AgentCatalog

	// catalog is the validated Agent catalogue built once by Run.
	catalog *agentcatalog.Catalog

	// engine is the validated recovery engine built once by Run. It caches the
	// v1 default or the opt-in v2 attachment engine so every production path
	// shares one policy. Tests that skip Run may set stateEngine instead.
	engine *agentstate.Engine
	// AttachmentPolicy opts this process into the v2 native attachment closure.
	// Nil keeps the existing v1 default-deny engine. local and runner use the
	// explicit roots and limits; hub and verify force a read-only policy with no
	// source roots.
	AttachmentPolicy *agentstate.AttachmentPolicy

	// PruneObjects is only used by verify.
	PruneObjects bool
	Kind         Kind
	Port         int
	DataDir      string
	WebDir       string
	// RefreshInterval is how often local mode rescans native homes. Zero
	// keeps the five-second default. Tests set a shorter interval.
	// Runner uses it for known-session protocol progress, never discovery.
	RefreshInterval time.Duration
	Assets          fs.FS
	Ready           func(Info)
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
// recoveryEngine is the validated engine built by Run. A test-injected engine
// still wins, so protocol-flow tests keep their explicitly labelled fixtures.
// A Config that never went through Run falls back to the v1 engine.
func (c Config) recoveryEngine() *agentstate.Engine {
	if c.stateEngine != nil {
		return c.stateEngine
	}
	if c.engine != nil {
		return c.engine
	}
	return c.agentCatalog().StateEngine()
}

// buildRecoveryEngine validates the configured attachment policy and constructs
// the one engine every production path shares. Nil policy keeps the v1 engine.
// Hub and verify are read-only readers: they apply v2 manifests and CAS objects
// but never receive source roots, and Export is rejected before a source path is
// read. An invalid policy is an error, never a v1 fallback.
func (c Config) buildRecoveryEngine() (*agentstate.Engine, error) {
	if c.stateEngine != nil {
		return c.stateEngine, nil
	}
	if c.engine != nil {
		return c.engine, nil
	}
	if c.AttachmentPolicy == nil {
		return c.agentCatalog().StateEngine(), nil
	}
	switch c.Kind {
	case Local, Hub, Runner, Verify:
	default:
		return nil, fmt.Errorf("附件策略不支持此运行模式：%s", c.Kind)
	}
	policy := *c.AttachmentPolicy
	// Validate every declared root before a reader discards it, so an invalid
	// configuration never passes silently merely because that mode does not
	// export.
	for _, root := range policy.AllowedRoots {
		if root == "" || !filepath.IsAbs(root) {
			return nil, fmt.Errorf("附件根目录必须是绝对路径：%q", root)
		}
	}
	if c.Kind == Hub || c.Kind == Verify {
		// The Hub and verify only read a package. They never receive a source
		// root, implicit or explicit, so a source path can never be opened.
		policy.ReadOnly = true
		policy.AllowedRoots = nil
	}
	if policy.MaxFileBytes > 0 && policy.MaxTotalBytes > 0 && policy.MaxFileBytes > policy.MaxTotalBytes {
		return nil, errors.New("单文件附件上限不能超过总量上限")
	}
	return c.agentCatalog().StateEngineWithAttachments(policy)
}

// nativeStateCapabilities names the native-state behavior this process actually
// implements. Only a real opt-in v2 engine advertises the attachment closure; a
// v1 engine advertises nothing.
func nativeStateCapabilities(engine *agentstate.Engine) []string {
	if engine != nil && engine.AttachmentsEnabled() {
		return []string{httpapi.CapabilityNativeAttachmentsV2}
	}
	return nil
}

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
	if err := cfg.absolutizeAgentPaths(); err != nil {
		return err
	}
	for _, dir := range []*string{&cfg.DataDir, &cfg.BackupPath, &cfg.RestorePath} {
		if *dir == "" {
			continue
		}
		abs, err := filepath.Abs(*dir)
		if err != nil {
			return err
		}
		*dir = abs
	}
	catalog, err := cfg.buildAgentCatalog()
	if err != nil {
		return err
	}
	cfg.catalog = catalog
	if cfg.DataDir == "" {
		return errors.New("缺少数据目录")
	}
	// Build and validate the native state engine before any lock is taken, any
	// directory is created or any goroutine starts. An invalid attachment policy
	// must stop startup; it must never silently fall back to the v1 engine.
	engine, err := cfg.buildRecoveryEngine()
	if err != nil {
		return err
	}
	cfg.engine = engine
	switch cfg.Kind {
	case Local:
		return runLocal(ctx, cfg)
	case Hub:
		return runHub(ctx, cfg)
	case RunnerStop:
		return runnerengine.StopRunner(ctx, cfg.DataDir, cfg.Output)
	case CodeReclaim:
		return checkpointengine.Reclaim(ctx, checkpointengine.ReclaimOptions{
			DataDir:            cfg.DataDir,
			Retire:             cfg.ReclaimRetire,
			Attempt:            cfg.ReclaimAttempt,
			ExpectedLedgerHash: cfg.ReclaimExpectedLedgerHash,
			Output:             cfg.Output,
		})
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

func runRunner(ctx context.Context, cfg Config) error {
	if err := validateHubURL(cfg.HubURL); err != nil {
		return err
	}
	catalog := cfg.agentCatalog()
	roots := catalog.Roots()
	adapterMap := map[string]sessions.TranscriptAdapter{}
	for _, adapter := range catalog.Transcripts() {
		adapterMap[adapter.Name()] = adapter
	}
	source := &runnerengine.Source{Roots: roots, Transcripts: catalog.Transcripts(), Dir: cfg.DataDir, NativeHome: catalog.NativeHome}
	transport := &hubclient.ControlClient{HubURL: cfg.HubURL}
	executor, err := runnerExecutor(cfg, source, transport, cfg.WorkerExecutable)
	if err != nil {
		return err
	}
	protocolSource := source.ProtocolView()
	checkpoints := checkpointengine.New(checkpointengine.Options{
		DataDir:          cfg.DataDir,
		HubURL:           cfg.HubURL,
		State:            cfg.recoveryEngine(),
		TurnEnded:        catalog.TurnEnded,
		Source:           protocolSource,
		Adapters:         adapterMap,
		Workspaces:       workspaceSnapshotAdapter{},
		Bundles:          codeBundleAdapter{},
		ResumeProbe:      cfg.resumeProbe,
		Transport:        transport,
		Snapshots:        transport,
		WorkspaceRef:     runnerengine.WorkspaceRef,
		PublishWorkspace: gitcheckpoint.Publish,
		TestUpload:       testCheckpointUploadHook,
	})
	handoffStop := &runnerengine.HandoffBridge{}
	runnerReady := make(chan struct{})
	var runnerReadyOnce sync.Once
	markReady := func() {
		runnerReadyOnce.Do(func() { close(runnerReady) })
		if cfg.Ready != nil {
			cfg.Ready(Info{Kind: Runner})
		}
	}
	engine := runnerengine.New(runnerengine.Options{
		DataDir: cfg.DataDir, HubURL: cfg.HubURL,
		PairToken: cfg.PairToken, DeviceName: cfg.DeviceName,
		RefreshInterval: cfg.RefreshInterval, CheckpointInterval: cfg.CheckpointInterval,
		Source: source, Transport: transport, Executor: executor, Adapters: adapterMap,
		Agents:             catalog,
		Ready:              markReady,
		Checkpoints:        checkpointService{engine: checkpoints},
		CheckpointRestorer: checkpointRestorer{},
		Quiescence: func(r runner.ProtocolReceipt) runnerengine.Quiescence {
			if process, _ := r.CaptureProcess.(*runnerengine.Process); process != nil {
				return captureQuiescence{receipt: r, turnEnded: cfg.agentCatalog().TurnEnded}
			}
			return nil
		},
		SessionAcquisition: cfg.SessionAcquisition,
		State:              cfg.recoveryEngine(),
		ResumeProbe:        cfg.resumeProbe,
		DeltaInterval:      cfg.DeltaInterval,
		DeltaBytesPerHour:  cfg.DeltaBytesPerHour,
		LiveBootstrap:      cfg.LiveBootstrap,
		Handoff:            handoffStop,
	})

	device := &handoffRunner{
		dataDir: cfg.DataDir, client: transport,
		engine: cfg.recoveryEngine(),
		source: source,
		stop:   handoffStop, ready: runnerReady,
	}
	device.adapters = cfg.agentCatalog().Handoff(agentcatalog.HandoffDeps{
		DataDir:  cfg.DataDir,
		Token:    device.token,
		Upload:   transport,
		Download: device.summaryContent,
		Engine:   cfg.recoveryEngine(),
		Environ:  os.Environ,
	})
	handoffEngine := handoffengine.New(handoffengine.Options{
		Tasks:     device,
		Preflight: device,
		Stop:      device,
		Snapshot:  &handoffSnapshotter{dataDir: cfg.DataDir, engine: cfg.recoveryEngine()},
		Summarize: device,
		Target:    device,
		Report:    device,
	})
	handoffCtx, cancelHandoff := context.WithCancel(ctx)
	defer cancelHandoff()
	handoffDone := make(chan struct{})
	go func() {
		defer close(handoffDone)
		if err := handoffEngine.Run(handoffCtx); err != nil {
			log.Printf("交接引擎停止：%v", err)
		}
	}()
	runErr := engine.Run(ctx)
	cancelHandoff()
	<-handoffDone
	return runErr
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
		Streams:      sessionfs.Streamer{Adapters: transcripts, DerivedDir: derivedDir},
		Activity:     sessionfs.Streamer{Adapters: transcripts, DerivedDir: derivedDir},
		Blobs:        svc.blobs,
		Assets:       assets,
		AllowedHosts: httpapi.Hosts(port),
		Events:       svc.Service,
	}
	if cfg.Kind == Hub {
		app.PromptAttachments = promptattachments.New(filepath.Join(cfg.DataDir, "hub", "prompt-attachments"))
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
			ExtraCapabilities: nativeStateCapabilities(engine),
			RemoteControl:     app.RemoteControlActive,
			SummaryCleanup:    handoffSummaryCleaner{store: svc.db, cas: summaries}.DeleteSummaries,
			HandoffAgents:     agentCatalog,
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
		app.NativeStateCapabilities = nativeStateCapabilities(engine)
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
	err = serve()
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
