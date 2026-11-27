package terminal

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	command "agentrepo/internal/agents/command"
	sessions "agentrepo/internal/sessions"
	records "agentrepo/internal/terminal/internal/records"
)

// Launch states. opening/running/exited/failed are produced here; unknown is
// reserved for ticket #12 (a worker that disappeared without exit evidence).
const (
	StatusOpening = "opening"
	StatusRunning = "running"
	StatusExited  = "exited"
	StatusFailed  = "failed"
	StatusUnknown = "unknown"
)

// UserMessage reports whether err is a user-facing launch error.
func UserMessage(err error) (string, bool) {
	var target *LaunchError
	if errors.As(err, &target) {
		return target.Message, true
	}
	return "", false
}

// ConflictDetails reports the launch that blocked a request, if any. The server
// copies these fields into the 409 body so the UI can link to that terminal.
func ConflictDetails(err error) (launchID, status string, ok bool) {
	var target *LaunchError
	if errors.As(err, &target) && (target.LaunchID != "" || target.Status != "") {
		return target.LaunchID, target.Status, true
	}
	return "", "", false
}

// FailureReason returns a stable machine-readable launch failure reason.
func FailureReason(err error) string {
	var target *LaunchError
	if errors.As(err, &target) {
		return target.Reason
	}
	return ""
}

// IsNotFound reports whether err names a missing launch record.
func IsNotFound(err error) bool {
	var target *LaunchError
	return errors.As(err, &target) && target.NotFound
}

func Launchf(format string, args ...any) error {
	return &LaunchError{Message: fmt.Sprintf(format, args...)}
}

// conflictFor describes an existing launch that blocks a new open.
func conflictFor(launch Launch, message string) error {
	return &LaunchError{Message: message, LaunchID: launch.ID, Status: launch.Status}
}

// CommandAdapter supplies Agent-specific resume arguments and the executable
// descriptor (home variable, npm entries, hook style).
type CommandAdapter interface {
	Name() string
	ResumeArgs(string) []string
	CLI() command.CLI
}

// Manager owns the launch registry under one data directory.
type Manager struct {
	adapters  []CommandAdapter
	preflight func(Spec) error
	// SnapshotNative is injected by local app wiring. A new launch captures
	// all existing IDs before starting its child, so discovery cannot attach an
	// older session just because it was recently modified.
	SnapshotNative func() ([]sessions.Session, error)
	mu             sync.Mutex
	// openMu guards openLocks, the per-session-key single-flight entries that
	// keep one native copy from being driven by two workers even when the Open
	// hook blocks or a caller opens outside the registry mutex.
	openMu      sync.Mutex
	openLocks   map[string]*sessionOpenEntry
	Dir         string
	Self        string
	Executables map[string]string
	// SharedLockDir is the cross-instance native-session fence shared by Local
	// mode and a Hub Runner on the same machine. Empty keeps this manager
	// isolated, which is what tests and single-mode runs want.
	SharedLockDir string
	// OwnerMode names this manager in shared lock records: local or runner.
	OwnerMode string
	// AgentEnv is applied to every Agent process this manager starts, on top of
	// the worker's environment. The composition root sets it from configuration
	// so an Agent keeps its proxy settings across a Runner restart.
	AgentEnv []string
	// Open starts the worker. The default (OpenHidden) creates no console
	// window; --native-terminal injects OpenNative instead. Injectable so tests
	// never open a real window.
	Open func(self, specPath string) error
}

// New prepares the launch registry. App must hold the data-directory lease
// before constructing a Manager and release it only after the server stops.
func New(dir string, adapters ...CommandAdapter) (*Manager, error) {
	self, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("无法定位 AgentRepo 可执行文件：%w", err)
	}
	if err := os.MkdirAll(records.LaunchesDir(dir), 0o700); err != nil {
		return nil, fmt.Errorf("无法创建终端启动目录：%w", err)
	}
	return &Manager{
		Dir:         dir,
		adapters:    adapters,
		Self:        self,
		Executables: map[string]string{},
		// Hidden is the default: a launch must never pop a native console. The
		// service switches to OpenNative only when --native-terminal is passed.
		Open: OpenHidden,
	}, nil
}

// SetPreflight injects an existing-session check from the composition root.
// It runs under the launch mutex before any reservation or worker is created.
// A successful probe is only a snapshot, not proof of native session ownership:
// an external client can acquire its native lock before the worker resumes.
func (m *Manager) SetPreflight(check func(Spec) error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.preflight = check
}

// Launch validates the session, atomically reserves its native copy, writes the spec
// and opens the native worker. It returns the launch immediately in the opening
// state; progress is read from States / the worker-written state file.
//
// Concurrent calls for one native copy are serialised by m.mu here and by the O_EXCL
// reservation across processes; the data-directory lock already excludes a
// second service. Only the first caller starts a worker; the others get a
// LaunchError carrying the existing launch ID.
func (m *Manager) Launch(key, agent, id, cwd, home string) (Launch, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	spec, err := Build(agent, id, cwd, home, m.Executables[agent], m.adapters...)
	if err != nil {
		return Launch{}, err
	}
	spec.Key = key
	if key == "" {
		// A new session has no catalog identity yet, so its stable identity for
		// this launch's lifetime is (agent, normalized cwd). Deriving it here
		// keeps every new-session caller on the same key, including a retry
		// with a trailing separator or another path spelling, and also covers a
		// managed launch that minted its native ID before starting.
		spec.Key = newSessionKey(agent, spec.CWD)
	}
	if id == "" {
		if m.SnapshotNative != nil {
			known, err := m.SnapshotNative()
			if err != nil {
				return Launch{}, fmt.Errorf("无法取得新会话的启动前快照：%w", err)
			}
			spec.DiscoveryReady = true
			for _, item := range known {
				if item.Agent == spec.Agent {
					spec.KnownSessionIDs = append(spec.KnownSessionIDs, item.ID)
				}
			}
		}
	}
	// The native-copy identity is needed both by the shared fence and by the
	// worker lock, so it is derived before any check that names the copy.
	spec.LockKey = nativeCopyLockKey(spec)
	// The shared fence runs before the native probe: when another AgentRepo
	// instance on this machine already runs the session, the refusal must name
	// that instance instead of an unnamed native client.
	if err := m.sharedConflict(spec); err != nil {
		return Launch{}, err
	}
	// Only a resumed session has a native copy to probe; a managed new session
	// with a pre-assigned ID has no session yet.
	if id != "" && key != "" && m.preflight != nil {
		if err := m.preflight(spec); err != nil {
			return Launch{}, err
		}
	}
	spec.ID = randomHex(16)
	spec.Created = time.Now().UTC()
	if spec.ID == "" {
		return Launch{}, errors.New("无法生成终端启动凭据")
	}
	if len(m.AgentEnv) > 0 {
		env, err := NormalizeAgentEnv(m.AgentEnv)
		if err != nil {
			return Launch{}, err
		}
		spec.Env = env
	}
	spec.SharedLockDir = m.SharedLockDir
	spec.OwnerMode = m.OwnerMode

	if err := m.claimSession(spec); err != nil {
		return Launch{}, err
	}
	// From here on, every failure must release the reservation; otherwise the
	// session would stay blocked by a launch that never existed.
	claimed := true
	defer func() {
		if claimed {
			m.releaseReservation(spec.SessionLockKey(), spec.ID)
		}
	}()

	path := filepath.Join(records.LaunchesDir(m.Dir), spec.ID+".json")
	if err := records.Write(path, spec); err != nil {
		return Launch{}, fmt.Errorf("无法写入终端启动登记：%w", err)
	}
	// One worker per native copy: the reservation below already refuses a second
	// live launch, and this per-session lock keeps the Open hook itself
	// single-flight while it spawns the process.
	unlockOpen := m.lockSessionOpen(spec.SessionLockKey())
	defer unlockOpen()
	if m.Open == nil {
		m.Open = OpenHidden
	}
	if err := m.Open(m.Self, path); err != nil {
		_ = os.Remove(path)
		return Launch{}, fmt.Errorf("无法启动终端 Worker：%w", err)
	}
	claimed = false
	return launchFromSpec(spec, State{}), nil
}

// States lists launches and overlays the worker-written status plus the
// unknown-state judgement: a recorded opening/running launch whose worker lock
// is free is unknown until the user acknowledges it. The result is ordered
// oldest first so the UI's "last match is newest" rule keeps working. History
// is bounded by maxListedLaunches, but live records (opening/running/unknown)
// are never dropped: losing one would hide its terminal and make a 409
// launchId unresolvable.
func (m *Manager) States() []Launch {
	m.mu.Lock()
	defer m.mu.Unlock()

	records := m.launchRecords()
	out := make([]Launch, 0, len(records))
	for _, record := range records {
		launch := record.launch
		if binding, err := m.readBinding(launch.ID); err == nil && binding.Agent == launch.Agent {
			launch.Key = binding.Key
			launch.NativeSessionID = binding.ID
			launch.TranscriptPath = binding.File
		}
		out = append(out, launch)
	}
	return capLaunchHistory(out)
}

// normalizeRecordedStatus maps a worker-written status to one of the five
// protocol states. Any unrecognized or empty value is unknown, never opening:
// a status this build cannot interpret must stay acknowledgeable instead of
// blocking the session forever.
func normalizeRecordedStatus(status string) string {
	switch status {
	case StatusOpening, StatusRunning, StatusExited, StatusFailed, StatusUnknown:
		return status
	default:
		return StatusUnknown
	}
}

func launchFromSpec(spec Spec, state State) Launch {
	launch := Launch{
		ID:              spec.ID,
		Key:             spec.Key,
		Agent:           spec.Agent,
		CWD:             spec.CWD,
		Status:          StatusOpening,
		Created:         spec.Created,
		NativeSessionID: spec.SessionID,
		Home:            spec.Home,
		DiscoveryReady:  spec.DiscoveryReady,
		KnownSessionIDs: spec.KnownSessionIDs,
	}
	if state.Status != "" {
		launch.Status = normalizeRecordedStatus(state.Status)
	}
	launch.Error = state.Error
	// Hook-reported values are authoritative but never erase a resumed spec's
	// own identity when the Agent has not reported yet.
	launch.Activity = state.Activity
	launch.ActivityUpdatedAt = state.ActivityUpdatedAt
	if state.NativeSessionID != "" {
		launch.NativeSessionID = state.NativeSessionID
	}
	if state.TranscriptPath != "" {
		launch.TranscriptPath = state.TranscriptPath
	}
	if !state.Created.IsZero() {
		launch.Created = state.Created
	}
	return launch
}

// Build derives the resume command for one session. It is the only place that
// knows an Agent needs resume arguments; those come from Adapter.ResumeArgs so
// the catalog and terminal share one format decision.
func Build(agent, id, cwd, home, executable string, adapters ...CommandAdapter) (Spec, error) {
	spec := Spec{Agent: agent, SessionID: id, CWD: cwd, Home: home}
	var adapter CommandAdapter
	for _, a := range adapters {
		if a.Name() == agent {
			adapter = a
			break
		}
	}
	ok := adapter != nil
	if !ok {
		return spec, Launchf("不支持的 Agent：%s", agent)
	}
	cwd, err := PrepareCWD(cwd)
	if err != nil {
		return spec, Launchf("%s", err)
	}
	spec.CWD = cwd
	if id != "" && !sessions.ValidSessionIDFor(adapter, id) {
		return spec, Launchf("原生会话 ID 格式无效，无法恢复：%s", id)
	}
	cli := adapter.CLI()
	if cli.Name == "" {
		cli.Name = agent
	}
	resolved, err := command.Resolve(cli, executable)
	if err != nil {
		return spec, Launchf("%s", err)
	}
	spec.Executable = resolved
	spec.CLI = cli
	spec.Args = append([]string{}, adapter.ResumeArgs(id)...)
	spec.Args = command.ManagedArgs(cli, resolved, spec.Args)
	return spec, nil
}

// randomHex returns n random bytes as lowercase hex, or "" on entropy failure.
func randomHex(size int) string {
	b := make([]byte, size)
	if _, err := rand.Read(b); err != nil {
		return ""
	}
	return hex.EncodeToString(b)
}

// newSessionKey is the stable identity of a new session before the Agent has
// written a native transcript: (agent, normalized cwd). Windows paths are
// case-insensitive, so the hash ignores case there while the displayed cwd
// keeps the user's spelling.
func newSessionKey(agent, cwd string) string {
	if runtime.GOOS == "windows" {
		cwd = strings.ToLower(cwd)
	}
	return "new-" + agent + "-" + hashPath(cwd)
}

// hashPath derives a deterministic key for ticket #11's new-session launches
// without putting a path into a file name.
func hashPath(path string) string {
	var hash uint64 = 14695981039346656037
	for _, b := range []byte(path) {
		hash ^= uint64(b)
		hash *= 1099511628211
	}
	return fmt.Sprintf("%016x", hash)
}

func (m *Manager) Supports(agent string) bool {
	for _, a := range m.adapters {
		if a.Name() == agent {
			return true
		}
	}
	return false
}
