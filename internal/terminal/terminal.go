// Package terminal opens one native Agent CLI per launch in its own console
// window.
//
// The server writes a launch spec, starts this same binary's internal worker
// subcommand, and the worker owns exactly one PTY plus exactly one Agent
// process. Native transcripts stay read-only: the worker never reads or writes
// them, it only inherits the native home through CODEX_HOME / CLAUDE_CONFIG_DIR.
//
// Ticket #9 (browser terminal) adds bridge.go: the worker keeps a 1 MiB replay
// window and a loopback WebSocket channel that the service proxies to browsers,
// read-only by default. Tickets #11 (new session), #12 (locks/unknown state)
// and #13 (process tree) extend the Manager and the spec/state registry without
// changing this seam.
package terminal

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gofrs/flock"

	"agentrepo/internal/agents"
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

// Launch is the public shape returned by POST /api/sessions/{key}/open and
// GET /api/status. It never contains the worker token or any path to a spec.
type Launch struct {
	ID      string    `json:"id"`
	Key     string    `json:"key"`
	Agent   string    `json:"agent"`
	CWD     string    `json:"cwd"`
	Status  string    `json:"status"`
	Error   string    `json:"error,omitempty"`
	Created time.Time `json:"created"`
}

// Spec is the launch registry record written by the service at
// <data-dir>/launches/<id>.json and read by the worker.
type Spec struct {
	ID         string   `json:"id"`
	Key        string   `json:"key"`
	Agent      string   `json:"agent"`
	SessionID  string   `json:"sessionId"`
	CWD        string   `json:"cwd"`
	Home       string   `json:"home"`
	Executable string   `json:"executable"`
	Args       []string `json:"args"`
	// Token is the future loopback terminal-channel credential (ticket #9).
	// It is generated now so the spec format does not change when the bridge
	// lands; it is never returned by the HTTP API.
	Token string `json:"token"`
	// Writable is the protocol-level browser-input switch. It is false unless a
	// future ticket explicitly enables it (#10); both the service proxy and the
	// worker drop browser input while it stays false.
	Writable bool      `json:"writable"`
	Created  time.Time `json:"created"`
}

// State is the status record written by the worker at
// <data-dir>/launches/<id>.state. The service overlays it on the spec.
type State struct {
	ID      string    `json:"id"`
	Key     string    `json:"key"`
	Agent   string    `json:"agent"`
	CWD     string    `json:"cwd"`
	Status  string    `json:"status"`
	Error   string    `json:"error,omitempty"`
	Created time.Time `json:"created"`
	Updated time.Time `json:"updated"`
}

// LaunchError marks a launch failure with a message that is safe and useful to
// show the user; the server renders these as HTTP 409. A blocking launch also
// fills LaunchID/Status so the UI can offer the live terminal instead of a bare
// error. NotFound marks a record that does not exist (HTTP 404).
type LaunchError struct {
	Message  string
	LaunchID string
	Status   string
	NotFound bool
}

func (e *LaunchError) Error() string { return e.Message }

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

// IsNotFound reports whether err names a missing launch record.
func IsNotFound(err error) bool {
	var target *LaunchError
	return errors.As(err, &target) && target.NotFound
}

func launchf(format string, args ...any) error {
	return &LaunchError{Message: fmt.Sprintf(format, args...)}
}

// conflictFor describes an existing launch that blocks a new open.
func conflictFor(launch Launch, message string) error {
	return &LaunchError{Message: message, LaunchID: launch.ID, Status: launch.Status}
}

// Manager owns the launch registry under one data directory.
type Manager struct {
	mu          sync.Mutex
	Dir         string
	Self        string
	Executables map[string]string
	// Open starts the worker in a native console window. Injectable so tests
	// (and platform variants) never open a real window.
	Open func(self, specPath string) error
	// dataLock is the ticket #12 data-directory lock. It is held for the whole
	// service lifetime so a second service cannot share one data directory.
	dataLock *flock.Flock
}

// New prepares <dir>/launches, claims the data-directory lock and locates this
// binary, which is also the worker executable. One data directory admits one
// service: a second New fails with a readable message until the first Manager
// is closed or its process exits.
func New(dir string) (*Manager, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("无法创建数据目录：%w", err)
	}
	dataLock := flock.New(filepath.Join(dir, "server.lock"))
	held, err := dataLock.TryLock()
	if err != nil {
		return nil, fmt.Errorf("无法锁定数据目录 %s：%w", dir, err)
	}
	if !held {
		return nil, fmt.Errorf("数据目录 %s 已被另一个 AgentRepo 服务占用；同一数据目录同时只能运行一个服务，请先退出那个实例或改用不同的 --data-dir", dir)
	}
	self, err := os.Executable()
	if err != nil {
		_ = dataLock.Unlock()
		_ = dataLock.Close()
		return nil, fmt.Errorf("无法定位 AgentRepo 可执行文件：%w", err)
	}
	if err := os.MkdirAll(launchesDir(dir), 0o700); err != nil {
		_ = dataLock.Unlock()
		_ = dataLock.Close()
		return nil, fmt.Errorf("无法创建终端启动目录：%w", err)
	}
	return &Manager{
		Dir:         dir,
		Self:        self,
		Executables: map[string]string{},
		Open:        openTerminal,
		dataLock:    dataLock,
	}, nil
}

// Close releases the data-directory lock. The service usually relies on process
// exit; tests and restarts call it explicitly.
func (m *Manager) Close() error {
	if m == nil || m.dataLock == nil {
		return nil
	}
	unlockErr := m.dataLock.Unlock()
	_ = m.dataLock.Close()
	m.dataLock = nil
	return unlockErr
}

// Launch validates the session, atomically reserves its key, writes the spec
// and opens the native worker. It returns the launch immediately in the opening
// state; progress is read from States / the worker-written state file.
//
// Concurrent calls for one key are serialised by m.mu here and by the O_EXCL
// reservation across processes; the data-directory lock already excludes a
// second service. Only the first caller starts a worker; the others get a
// LaunchError carrying the existing launch ID.
func (m *Manager) Launch(key, agent, id, cwd, home string) (Launch, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	spec, err := Build(agent, id, cwd, home, m.Executables[agent])
	if err != nil {
		return Launch{}, err
	}
	spec.Key = key
	if id == "" {
		// A new session has no native session ID yet, so its stable identity
		// for this launch's lifetime is (agent, normalized cwd). Deriving it
		// here keeps every new-session caller on the same key, including a
		// retry with a trailing separator or another path spelling.
		spec.Key = newSessionKey(agent, spec.CWD)
	}
	spec.ID = randomHex(16)
	spec.Token = randomHex(32)
	spec.Created = time.Now().UTC()
	if spec.ID == "" || spec.Token == "" {
		return Launch{}, errors.New("无法生成终端启动凭据")
	}

	if err := m.claimSession(spec.Key, spec.ID, spec.Created); err != nil {
		return Launch{}, err
	}
	// From here on, every failure must release the reservation; otherwise the
	// session would stay blocked by a launch that never existed.
	claimed := true
	defer func() {
		if claimed {
			m.releaseReservation(spec.Key, spec.ID)
		}
	}()

	path := filepath.Join(launchesDir(m.Dir), spec.ID+".json")
	data, err := json.Marshal(spec)
	if err != nil {
		return Launch{}, err
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return Launch{}, fmt.Errorf("无法写入终端启动登记：%w", err)
	}
	if m.Open == nil {
		m.Open = openTerminal
	}
	if err := m.Open(m.Self, path); err != nil {
		_ = os.Remove(path)
		return Launch{}, fmt.Errorf("无法打开原生终端窗口：%w", err)
	}
	claimed = false
	return launchFromSpec(spec, State{}), nil
}

// States lists launches and overlays the worker-written status plus the
// unknown-state judgement: a recorded opening/running launch whose worker lock
// is free is unknown until the user acknowledges it. The result is the newest
// maxListedLaunches records, oldest first, so the UI's "last match is newest"
// rule keeps working while the response stays bounded.
func (m *Manager) States() []Launch {
	m.mu.Lock()
	defer m.mu.Unlock()

	entries, err := os.ReadDir(launchesDir(m.Dir))
	if err != nil {
		return []Launch{}
	}
	out := make([]Launch, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !hasJSONSuffix(entry.Name()) {
			continue
		}
		path := filepath.Join(launchesDir(m.Dir), entry.Name())
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var spec Spec
		if err := json.Unmarshal(data, &spec); err != nil {
			continue
		}
		if spec.ID == "" {
			spec.ID = trimJSONSuffix(entry.Name())
		}
		state, stateExists := readState(statePathFor(path))
		out = append(out, m.observedLaunch(spec, state, stateExists))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Created.Equal(out[j].Created) {
			return out[i].ID < out[j].ID
		}
		return out[i].Created.Before(out[j].Created)
	})
	if len(out) > maxListedLaunches {
		out = out[len(out)-maxListedLaunches:]
	}
	return out
}

func launchFromSpec(spec Spec, state State) Launch {
	launch := Launch{
		ID:      spec.ID,
		Key:     spec.Key,
		Agent:   spec.Agent,
		CWD:     spec.CWD,
		Status:  StatusOpening,
		Created: spec.Created,
	}
	if state.Status != "" {
		launch.Status = state.Status
	}
	launch.Error = state.Error
	if !state.Created.IsZero() {
		launch.Created = state.Created
	}
	return launch
}

// Build derives the resume command for one session. It is the only place that
// knows an Agent needs resume arguments; those come from Adapter.ResumeArgs so
// the catalog and terminal share one format decision.
func Build(agent, id, cwd, home, executable string) (Spec, error) {
	spec := Spec{Agent: agent, SessionID: id, CWD: cwd, Home: home}
	adapter, ok := agents.For(agent)
	if !ok {
		return spec, launchf("不支持的 Agent：%s", agent)
	}
	if cwd == "" || !filepath.IsAbs(cwd) {
		return spec, launchf("会话的工作目录必须是绝对路径：%s", cwd)
	}
	cwd = filepath.Clean(cwd)
	spec.CWD = cwd
	st, err := os.Stat(cwd)
	if err != nil || !st.IsDir() {
		return spec, launchf("会话的工作目录不存在：%s（请先恢复该目录后再继续会话）", cwd)
	}
	if id != "" && !validSessionID(id) {
		return spec, launchf("原生会话 ID 不是有效的 UUID，无法恢复：%s", id)
	}
	resolved, err := Resolve(agent, executable)
	if err != nil {
		return spec, err
	}
	spec.Executable = resolved
	spec.Args = append([]string{}, adapter.ResumeArgs(id)...)
	return spec, nil
}

// Resolve finds the real entry point for an Agent CLI. empty override means
// "look on PATH"; a non-empty override is --codex-bin / --claude-bin.
//
// On Windows, PATH hits npm's .cmd / .ps1 shims, which cannot carry a PTY.
// Looking only at exec.LookPath would pass unit tests and fail against a real
// Codex install, so wrapper contents and the standard vendor layout are both
// consulted.
func Resolve(agent, override string) (string, error) {
	if _, ok := agents.For(agent); !ok {
		return "", launchf("不支持的 Agent：%s", agent)
	}
	if override != "" {
		absolute, err := filepath.Abs(override)
		if err != nil {
			return "", launchf("无法解析 --%s-bin 指定的路径：%v", agent, err)
		}
		st, err := os.Stat(absolute)
		if err != nil || st.IsDir() {
			return "", launchf("--%s-bin 指定的可执行文件不存在：%s", agent, override)
		}
		return realEntry(agent, absolute)
	}
	found, err := exec.LookPath(agent)
	if err != nil {
		return "", launchf("未找到 %s；请先安装并加入 PATH，或用 --%s-bin 指定可执行文件", agent, agent)
	}
	return realEntry(agent, found)
}

var nodeModulesEntry = regexp.MustCompile(`node_modules[\\/][^"'\s)]+`)

// knownEntries is the standard npm global layout, used when a wrapper's
// contents cannot be understood. Keep in sync with the wrapper scan above.
var knownEntries = map[string][]string{
	"codex":  {"node_modules/@openai/codex/bin/codex.js"},
	"claude": {"node_modules/@anthropic-ai/claude-code/bin/claude.exe"},
}

// realEntry turns a PATH hit or an override into something a PTY can start.
func realEntry(agent, path string) (string, error) {
	ext := strings.ToLower(filepath.Ext(path))
	switch ext {
	case ".cmd", ".bat", ".ps1":
		entry, err := wrapperEntry(agent, path)
		if err != nil {
			return "", err
		}
		path = entry
		ext = strings.ToLower(filepath.Ext(path))
	case "":
		if runtime.GOOS == "windows" {
			return "", launchf("%s 是 shell 包装器，不能直接作为终端入口；请用 --%s-bin 指定真实可执行文件", agent, agent)
		}
	}
	if ext == ".js" || ext == ".cjs" || ext == ".mjs" {
		if _, err := nodeRuntime(path); err != nil {
			return "", err
		}
	}
	return path, nil
}

// wrapperEntry reads an npm shim and resolves the package entry it references.
// Falling back to the known vendor layout keeps hand-written shims working.
func wrapperEntry(agent, wrapper string) (string, error) {
	dir := filepath.Dir(wrapper)
	if data, err := os.ReadFile(wrapper); err == nil {
		for _, match := range nodeModulesEntry.FindAllString(string(data), -1) {
			candidate := filepath.Join(dir, filepath.FromSlash(match))
			if supportedEntry(candidate) {
				return candidate, nil
			}
		}
	}
	for _, rel := range knownEntries[agent] {
		candidate := filepath.Join(dir, filepath.FromSlash(rel))
		if supportedEntry(candidate) {
			return candidate, nil
		}
	}
	return "", launchf("%s 通过 shell 包装器启动，未找到可直接执行的入口；请用 --%s-bin 指定真实可执行文件或 .js 入口", agent, agent)
}

func supportedEntry(path string) bool {
	st, err := os.Stat(path)
	if err != nil || st.IsDir() {
		return false
	}
	switch strings.ToLower(filepath.Ext(path)) {
	case ".exe", ".com", ".js", ".cjs", ".mjs":
		return true
	}
	return false
}

// nodeRuntime finds Node.js for a .js entry: first beside the npm prefix, then
// on PATH. The worker must never accept a .js entry without a runtime.
func nodeRuntime(entry string) (string, error) {
	for dir := filepath.Dir(entry); ; {
		for _, name := range []string{"node.exe", "node"} {
			candidate := filepath.Join(dir, name)
			if st, err := os.Stat(candidate); err == nil && !st.IsDir() && st.Mode().IsRegular() {
				return candidate, nil
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	if node, err := exec.LookPath("node"); err == nil {
		return node, nil
	}
	return "", launchf("已找到 JavaScript 入口 %s，但未找到 Node.js 运行时；请安装 Node.js 或改用 --codex-bin/--claude-bin 指定可执行文件", filepath.Base(entry))
}

// Command builds the native Agent command for one spec: native cwd, native
// home, resume arguments only. It adds no flag that could bypass login,
// approval or sandbox.
func Command(spec Spec) (*exec.Cmd, error) {
	if _, ok := agents.For(spec.Agent); !ok {
		return nil, launchf("不支持的 Agent：%s", spec.Agent)
	}
	if spec.CWD == "" || !filepath.IsAbs(spec.CWD) {
		return nil, launchf("会话的工作目录必须是绝对路径：%s", spec.CWD)
	}
	st, err := os.Stat(spec.CWD)
	if err != nil || !st.IsDir() {
		return nil, launchf("会话的工作目录不存在：%s（请先恢复该目录后再继续会话）", spec.CWD)
	}
	if spec.Executable == "" {
		return nil, launchf("终端启动登记缺少可执行文件")
	}
	st, err = os.Stat(spec.Executable)
	if err != nil || st.IsDir() {
		return nil, launchf("Agent 可执行文件不存在：%s（请重新安装或用 --%s-bin 指定）", spec.Executable, spec.Agent)
	}

	ext := strings.ToLower(filepath.Ext(spec.Executable))
	args := append([]string{}, spec.Args...)
	var cmd *exec.Cmd
	switch ext {
	case ".cmd", ".bat", ".ps1":
		return nil, launchf("%s 是 shell 包装器，不能承载 PTY；请指定真实可执行文件（或 .js 入口）", spec.Executable)
	case ".js", ".cjs", ".mjs":
		node, err := nodeRuntime(spec.Executable)
		if err != nil {
			return nil, err
		}
		cmd = exec.Command(node, append([]string{spec.Executable}, args...)...)
	default:
		cmd = exec.Command(spec.Executable, args...)
	}
	cmd.Dir = spec.CWD
	cmd.Env = environment(spec.Agent, spec.Home, os.Environ())
	return cmd, nil
}

// environment replaces (never duplicates) the Agent's native home variable.
func environment(agent, home string, base []string) []string {
	if home == "" {
		return base
	}
	name := "CODEX_HOME"
	if agent == "claude" {
		name = "CLAUDE_CONFIG_DIR"
	}
	out := make([]string, 0, len(base)+1)
	for _, value := range base {
		key := value
		if index := strings.IndexByte(value, '='); index >= 0 {
			key = value[:index]
		}
		if strings.EqualFold(key, name) {
			continue
		}
		out = append(out, value)
	}
	return append(out, name+"="+home)
}

// validSessionID enforces the native-UUID identity required by the spec. It
// also keeps path separators and leading dashes out of Agent arguments.
func validSessionID(id string) bool {
	if len(id) != 36 {
		return false
	}
	for i, r := range id {
		switch i {
		case 8, 13, 18, 23:
			if r != '-' {
				return false
			}
		default:
			if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f' || r >= 'A' && r <= 'F') {
				return false
			}
		}
	}
	return true
}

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

// statePathFor maps <id>.json to <id>.state, the worker-owned status file.
func statePathFor(specPath string) string {
	return strings.TrimSuffix(specPath, filepath.Ext(specPath)) + ".state"
}
