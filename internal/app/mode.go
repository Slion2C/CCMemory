package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"agentrepo/internal/agentcatalog"
	"agentrepo/internal/agentstate"
	"agentrepo/internal/checkpointengine"
	"agentrepo/internal/content"
	runner "agentrepo/internal/runner"
	"agentrepo/internal/runnerengine"
	"agentrepo/internal/sessions"
	"agentrepo/internal/transport/httpapi"
)

// Workspace capture defaults exposed to the CLI, which may not import the
// orchestration engine that owns the canonical values.
const (
	DefaultGitMaxBlobBytes         = checkpointengine.DefaultGitMaxBlobBytes
	DefaultSupplementMaxFileBytes  = checkpointengine.DefaultSupplementMaxFileBytes
	DefaultSupplementMaxTotalBytes = checkpointengine.DefaultSupplementMaxTotalBytes
	DefaultSupplementMaxFiles      = checkpointengine.DefaultSupplementMaxFiles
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
	// Tailnet embeds a Tailscale node in this process instead of requiring a
	// system client: the Hub serves its tailnet HTTPS entry point from it and a
	// Runner reaches the Hub through it. Only hub and runner read it.
	Tailnet bool
	// TailnetHostname names the embedded node on the tailnet. Empty uses the
	// binary name.
	TailnetHostname string
	// SharedLockDir is the cross-instance native-session fence shared with the
	// other AgentRepo mode on this machine (Local versus Hub Runner).
	SharedLockDir string
	// AgentProxy is the proxy given to every Agent process this service starts.
	// Agents do not read the Windows system proxy, so without it an Agent behind
	// a local proxy cannot reach its own backend.
	AgentProxy string
	// AgentNoProxy adds bypass entries to the loopback defaults.
	AgentNoProxy string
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
	// uploaded as a delta. Zero disables the live worker (canonical, delta and
	// projection). CanonicalInterval is the separate, shorter quiet period for
	// canonical history bodies; the Hub conversation view renders that history.
	DeltaInterval     time.Duration
	CanonicalInterval time.Duration
	// DeltaBytesPerHour caps uploaded delta scope bytes per hour. It covers
	// canonical bodies too, and projection when that channel is enabled.
	DeltaBytesPerHour int64
	// LiveBootstrap permits live capture to create the first full baseline, and a
	// new one after a rewrite, automatically. Off by default: without it the
	// operator must save a full checkpoint, and live capture waits for it.
	LiveBootstrap bool
	// LiveProjection enables the opt-in history-projection channel. The Hub
	// conversation view reads canonical history, so projection is off by default.
	LiveProjection bool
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

	// WorkspacePolicy bounds the code-side checkpoint capture. The zero value
	// keeps the historical behaviour: no Git LFS, no blob ceiling and no Hub
	// workspace supplements. Only runner mode captures a workspace.
	WorkspacePolicy checkpointengine.WorkspacePolicy

	// PruneObjects and CompactDB are only used by verify. CompactDB bounds the
	// transient receipt rows and rewrites the SQLite file, so it needs the same
	// stopped-Hub data lock that verify already takes.
	PruneObjects bool
	CompactDB    bool
	Kind         Kind
	Port         int
	DataDir      string
	WebDir       string
	// RefreshInterval is how often local mode rescans native homes. Zero
	// keeps the five-second default. Tests set a shorter interval.
	// Runner uses it for known-session protocol progress, never discovery.
	RefreshInterval time.Duration
	// AutoListen enables continuous observed-lease listening on Hub and Runner.
	// Default is false (temporarily deprecated in favor of on-demand sync).
	AutoListen      bool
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

// hubCapabilities is the optional capability list a Hub advertises. Workspace
// supplements need only the existing content store and verifier, so every Hub
// advertises them; the native attachment closure depends on the built engine.
func hubCapabilities(engine *agentstate.Engine) []string {
	return append([]string{httpapi.CapabilityWorkspaceSupplementsV1}, nativeStateCapabilities(engine)...)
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

// tailnetLogf prefixes embedded-node diagnostics so they are distinguishable
// from Hub and Runner logs.
func tailnetLogf(format string, args ...any) {
	log.Printf("tailnet: "+format, args...)
}
