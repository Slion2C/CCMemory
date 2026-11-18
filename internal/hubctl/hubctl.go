// Package hubctl starts and supervises a Hub child process from Local mode.
// It is deliberately independent of the web layer: HTTP handlers receive a
// narrow interface, and tests can replace process spawning and readiness
// probing without starting a real Hub.
package hubctl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

type State string

const (
	StateStopped  State = "stopped"
	StateStarting State = "starting"
	StateRunning  State = "running"
	StateStopping State = "stopping"
	StateFailed   State = "failed"
)

var (
	ErrInvalid   = errors.New("启动参数无效")
	ErrBusy      = errors.New("已有 Hub 在运行或启动中")
	ErrPortInUse = errors.New("端口已被占用")
)

type Spec struct {
	Port     int
	DataDir  string
	Password string
}

type Status struct {
	State     State     `json:"state"`
	Port      int       `json:"port"`
	URL       string    `json:"url"`
	DataDir   string    `json:"dataDir"`
	StartedAt time.Time `json:"startedAt"`
	Error     string    `json:"error"`
	// External means a Hub is already listening on the remembered port but was
	// not spawned by this manager (for example after a Local restart). It can be
	// opened, but Local must not pretend it can stop it.
	External bool `json:"external"`
}

// Child is the subset of a spawned Hub process the manager needs.
type Child interface {
	Wait() error
	Done() <-chan struct{}
	Terminate(ctx context.Context) error
}

type Spawner func(spec Spec, logFile *os.File) (Child, error)

type Prober func(ctx context.Context, port int) error

// PortTerminator stops a Hub that was not spawned by this Local process.
// Implementations must verify that the listening process is AgentRepo, not an
// arbitrary process that happened to reuse the port.
type PortTerminator func(ctx context.Context, port int) error

type Options struct {
	Self              string
	LocalPort         int
	LocalDataDir      string
	LogDir            string
	ReadyTimeout      time.Duration
	Spawn             Spawner
	Probe             Prober
	TerminateExternal PortTerminator
}

type Manager struct {
	mu sync.Mutex

	opts      Options
	state     State
	port      int
	dataDir   string
	url       string
	startedAt time.Time
	lastErr   string
	child     Child
	logFile   *os.File
	gen       uint64

	// lastPort/lastDataDir are the last successful launch, persisted without
	// the administrator password so the next start only asks for that secret.
	lastPort    int
	lastDataDir string
	external    bool
}

func New(opts Options) (*Manager, error) {
	if strings.TrimSpace(opts.Self) == "" {
		return nil, errors.New("无法定位 AgentRepo 可执行文件")
	}
	if opts.LocalDataDir == "" || !filepath.IsAbs(opts.LocalDataDir) {
		return nil, errors.New("Local 数据目录必须是绝对路径")
	}
	if opts.LocalPort <= 0 || opts.LocalPort > 65535 {
		return nil, errors.New("Local 端口无效")
	}
	if opts.LogDir == "" {
		opts.LogDir = filepath.Join(opts.LocalDataDir, "logs")
	}
	if opts.ReadyTimeout <= 0 {
		opts.ReadyTimeout = 20 * time.Second
	}
	if opts.Spawn == nil {
		opts.Spawn = defaultSpawn(opts)
	}
	if opts.Probe == nil {
		opts.Probe = ProbeAuthStatus
	}
	if opts.TerminateExternal == nil {
		opts.TerminateExternal = terminatePortOwner
	}
	port, dir := loadRemembered(rememberedPath(opts.LocalDataDir), opts.LocalPort, opts.LocalDataDir)
	return &Manager{
		opts:        opts,
		state:       StateStopped,
		lastPort:    port,
		lastDataDir: dir,
	}, nil
}

// Validate checks user input before any process is created.
func Validate(spec Spec, localPort int, localDataDir string) error {
	if spec.Port < 1024 || spec.Port > 65535 {
		return errors.New("端口必须在 1024–65535 之间")
	}
	if spec.Port == localPort {
		return errors.New("不能使用 Local 正在使用的端口")
	}
	if strings.TrimSpace(spec.DataDir) == "" || !filepath.IsAbs(spec.DataDir) {
		return errors.New("数据目录必须是绝对路径")
	}
	dir := filepath.Clean(spec.DataDir)
	local := filepath.Clean(localDataDir)
	if dir == local {
		return errors.New("数据目录不能与 Local 数据目录相同")
	}
	if rel, err := filepath.Rel(local, dir); err == nil && rel != "." &&
		!strings.HasPrefix(rel, ".."+string(os.PathSeparator)) && rel != ".." {
		return errors.New("数据目录不能位于 Local 数据目录内部")
	}
	if strings.TrimSpace(spec.Password) == "" {
		return errors.New("请填写 Hub 管理员口令")
	}
	if utf8.RuneCountInString(spec.Password) < 8 {
		return errors.New("管理员口令至少 8 个字符")
	}
	if utf8.RuneCountInString(spec.Password) > 200 {
		return errors.New("管理员口令不能超过 200 个字符")
	}
	return nil
}

// Defaults returns the remembered successful launch when one exists, otherwise
// a free port next to the Local port and a sibling data dir.
func (m *Manager) Defaults() (int, string) {
	m.mu.Lock()
	rememberedPort, rememberedDir := m.lastPort, m.lastDataDir
	m.mu.Unlock()
	if rememberedPort > 0 && rememberedDir != "" {
		return rememberedPort, rememberedDir
	}
	port := m.opts.LocalPort + 1
	if port > 65535 {
		port = 7434
	}
	for candidate := m.opts.LocalPort + 1; candidate <= m.opts.LocalPort+10 && candidate <= 65535; candidate++ {
		if portFree(candidate) {
			port = candidate
			break
		}
	}
	dir := filepath.Join(filepath.Dir(m.opts.LocalDataDir), "agentrepo-hub")
	return port, dir
}

type rememberedConfig struct {
	Port    int    `json:"port"`
	DataDir string `json:"dataDir"`
}

func rememberedPath(localDataDir string) string {
	return filepath.Join(localDataDir, "hub-launcher.json")
}

func loadRemembered(path string, localPort int, localDataDir string) (int, string) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, ""
	}
	var config rememberedConfig
	if json.Unmarshal(data, &config) != nil {
		return 0, ""
	}
	if config.Port < 1024 || config.Port > 65535 || config.Port == localPort {
		return 0, ""
	}
	if strings.TrimSpace(config.DataDir) == "" || !filepath.IsAbs(config.DataDir) {
		return 0, ""
	}
	dir := filepath.Clean(config.DataDir)
	local := filepath.Clean(localDataDir)
	if dir == local {
		return 0, ""
	}
	if rel, err := filepath.Rel(local, dir); err == nil && rel != "." &&
		!strings.HasPrefix(rel, ".."+string(os.PathSeparator)) && rel != ".." {
		return 0, ""
	}
	return config.Port, dir
}

// saveRemembered records only the location, never the administrator password.
func (m *Manager) saveRemembered(port int, dir string) {
	data, err := json.Marshal(rememberedConfig{Port: port, DataDir: dir})
	if err != nil {
		return
	}
	path := rememberedPath(m.opts.LocalDataDir)
	tmp := path + ".tmp"
	if os.WriteFile(tmp, data, 0o600) != nil {
		return
	}
	if os.Rename(tmp, path) != nil {
		_ = os.Remove(tmp)
	}
}

func (m *Manager) Status() Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.statusLocked()
}

func (m *Manager) statusLocked() Status {
	return Status{
		State:     m.state,
		Port:      m.port,
		URL:       m.url,
		DataDir:   m.dataDir,
		StartedAt: m.startedAt,
		Error:     m.lastErr,
		External:  m.external,
	}
}

// Refresh detects a Hub that is already running on the remembered port but was
// not spawned by this manager (for example after Local restarted). It also
// clears an adopted status once that Hub disappears.
func (m *Manager) Refresh(ctx context.Context) {
	m.mu.Lock()
	if m.state == StateStarting || m.state == StateStopping {
		m.mu.Unlock()
		return
	}
	if m.state == StateRunning && !m.external {
		m.mu.Unlock()
		return
	}
	port := m.port
	if port <= 0 {
		port = m.lastPort
	}
	dir := m.dataDir
	if dir == "" {
		dir = m.lastDataDir
	}
	wasExternal := m.external
	m.mu.Unlock()
	if port < 1024 {
		return
	}
	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	err := m.opts.Probe(probeCtx, port)
	cancel()

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.state == StateStarting || m.state == StateStopping ||
		(m.state == StateRunning && !m.external) {
		return
	}
	if err == nil {
		m.state = StateRunning
		m.external = true
		m.port = port
		m.url = fmt.Sprintf("http://127.0.0.1:%d", port)
		if dir != "" {
			m.dataDir = dir
		}
		m.lastErr = ""
		return
	}
	if wasExternal {
		m.state = StateStopped
		m.external = false
		m.port = 0
		m.url = ""
		m.dataDir = ""
		m.startedAt = time.Time{}
		m.lastErr = ""
	}
}

func (m *Manager) Start(ctx context.Context, spec Spec) (Status, error) {
	if err := Validate(spec, m.opts.LocalPort, m.opts.LocalDataDir); err != nil {
		return m.Status(), fmt.Errorf("%w：%v", ErrInvalid, err)
	}
	m.mu.Lock()
	if m.state == StateStarting || m.state == StateRunning || m.state == StateStopping {
		status := m.statusLocked()
		m.mu.Unlock()
		return status, ErrBusy
	}
	m.gen++
	gen := m.gen
	m.state = StateStarting
	m.port = spec.Port
	m.dataDir = filepath.Clean(spec.DataDir)
	m.url = fmt.Sprintf("http://127.0.0.1:%d", spec.Port)
	m.startedAt = time.Time{}
	m.lastErr = ""
	m.external = false
	m.mu.Unlock()

	fail := func(cause error) (Status, error) {
		m.mu.Lock()
		if m.gen == gen {
			m.state = StateFailed
			m.lastErr = cause.Error()
			m.child = nil
			m.external = false
			m.closeLogLocked()
		}
		status := m.statusLocked()
		m.mu.Unlock()
		return status, cause
	}

	if err := portFreeCheck(spec.Port); err != nil {
		// The port may already serve an AgentRepo Hub (for example one started
		// by the previous Local process or manually). Adopt its running state
		// instead of reporting a misleading "not started" failure.
		probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		probeErr := m.opts.Probe(probeCtx, spec.Port)
		cancel()
		if probeErr == nil {
			dir := filepath.Clean(spec.DataDir)
			m.mu.Lock()
			if m.gen == gen {
				m.state = StateRunning
				m.external = true
				m.lastPort = spec.Port
				m.lastDataDir = dir
				m.lastErr = ""
			}
			status := m.statusLocked()
			m.mu.Unlock()
			m.saveRemembered(spec.Port, dir)
			return status, nil
		}
		return fail(fmt.Errorf("%w：%v", ErrPortInUse, err))
	}
	if err := os.MkdirAll(spec.DataDir, 0o700); err != nil {
		return fail(fmt.Errorf("无法创建 Hub 数据目录：%w", err))
	}
	if err := os.MkdirAll(m.opts.LogDir, 0o700); err != nil {
		return fail(fmt.Errorf("无法创建日志目录：%w", err))
	}
	logPath := filepath.Join(m.opts.LogDir, "hub-launcher.log")
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fail(fmt.Errorf("无法打开 Hub 日志：%w", err))
	}
	child, err := m.opts.Spawn(spec, logFile)
	if err != nil {
		_ = logFile.Close()
		return fail(fmt.Errorf("无法启动 Hub 进程：%w", err))
	}
	m.mu.Lock()
	m.child = child
	m.logFile = logFile
	m.mu.Unlock()

	go m.watch(gen, child)

	deadline := time.Now().Add(m.opts.ReadyTimeout)
	for {
		if time.Now().After(deadline) {
			_ = child.Terminate(context.Background())
			return fail(errors.New("Hub 启动超时：请检查端口、数据目录和日志"))
		}
		status := m.Status()
		if status.State == StateFailed {
			return status, errors.New(status.Error)
		}
		probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		err := m.opts.Probe(probeCtx, spec.Port)
		cancel()
		if err == nil {
			saved := false
			m.mu.Lock()
			if m.gen == gen && m.state == StateStarting {
				m.state = StateRunning
				m.external = false
				m.startedAt = time.Now().UTC()
				m.lastPort = spec.Port
				m.lastDataDir = filepath.Clean(spec.DataDir)
				saved = true
			}
			status = m.statusLocked()
			m.mu.Unlock()
			if saved {
				m.saveRemembered(spec.Port, filepath.Clean(spec.DataDir))
			}
			return status, nil
		}
		if ctx.Err() != nil {
			_ = child.Terminate(context.Background())
			return fail(ctx.Err())
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func (m *Manager) watch(gen uint64, child Child) {
	err := child.Wait()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.gen != gen || m.state == StateStopping {
		return
	}
	if m.state == StateStarting || m.state == StateRunning {
		m.state = StateFailed
		m.external = false
		if err != nil {
			m.lastErr = "Hub 进程已退出：" + err.Error()
		} else {
			m.lastErr = "Hub 进程已退出"
		}
		m.child = nil
		m.closeLogLocked()
	}
}

func (m *Manager) Stop(ctx context.Context) (Status, error) {
	m.mu.Lock()
	switch m.state {
	case StateStopped:
		status := m.statusLocked()
		m.mu.Unlock()
		return status, nil
	case StateStarting:
		status := m.statusLocked()
		m.mu.Unlock()
		return status, errors.New("Hub 正在启动，请稍后再停止")
	}
	if m.external {
		port := m.port
		gen := m.gen
		m.state = StateStopping
		m.mu.Unlock()

		err := m.opts.TerminateExternal(ctx, port)
		if err == nil {
			// The OS kill is asynchronous. Confirm the probe goes down before
			// claiming success, otherwise a reused/restarted process is hidden.
			deadline := time.Now().Add(5 * time.Second)
			for {
				probeCtx, cancel := context.WithTimeout(ctx, 350*time.Millisecond)
				probeErr := m.opts.Probe(probeCtx, port)
				cancel()
				if probeErr != nil || ctx.Err() != nil {
					break
				}
				if time.Now().After(deadline) {
					err = errors.New("Hub 进程仍在监听，未能确认关闭")
					break
				}
				select {
				case <-ctx.Done():
					err = ctx.Err()
				case <-time.After(100 * time.Millisecond):
				}
				if err != nil {
					break
				}
			}
		}
		m.mu.Lock()
		if m.gen == gen {
			if err != nil {
				m.state = StateFailed
				m.lastErr = "关闭外部 Hub 失败：" + err.Error()
			} else {
				m.state = StateStopped
				m.external = false
				m.port = 0
				m.url = ""
				m.dataDir = ""
				m.startedAt = time.Time{}
				m.lastErr = ""
			}
		}
		status := m.statusLocked()
		m.mu.Unlock()
		return status, err
	}
	if m.state == StateFailed {
		m.state = StateStopped
		m.port = 0
		m.url = ""
		m.dataDir = ""
		m.startedAt = time.Time{}
		m.lastErr = ""
		m.external = false
		status := m.statusLocked()
		m.mu.Unlock()
		return status, nil
	}
	child := m.child
	gen := m.gen
	m.state = StateStopping
	m.mu.Unlock()

	var err error
	if child != nil {
		err = child.Terminate(ctx)
	}
	m.mu.Lock()
	if m.gen == gen {
		if err != nil {
			m.state = StateFailed
			m.lastErr = "停止 Hub 失败：" + err.Error()
		} else {
			m.state = StateStopped
			m.external = false
			m.port = 0
			m.url = ""
			m.dataDir = ""
			m.startedAt = time.Time{}
			m.lastErr = ""
			m.child = nil
			m.closeLogLocked()
		}
	}
	status := m.statusLocked()
	m.mu.Unlock()
	return status, err
}

// Close stops a managed Hub during Local shutdown. It waits briefly for an
// in-flight start instead of killing a process whose login page was not ready.
func (m *Manager) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	for {
		if m.Status().State != StateStarting {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	_, err := m.Stop(ctx)
	return err
}

func (m *Manager) closeLogLocked() {
	if m.logFile != nil {
		_ = m.logFile.Close()
		m.logFile = nil
	}
}

func portFree(port int) bool {
	listener, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return false
	}
	_ = listener.Close()
	return true
}

func portFreeCheck(port int) error {
	if !portFree(port) {
		return fmt.Errorf("127.0.0.1:%d 已被占用", port)
	}
	return nil
}

// ProbeAuthStatus waits for the Hub public auth route, which does not require a
// login and proves the HTTP server is accepting requests.
func ProbeAuthStatus(ctx context.Context, port int) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet,
		fmt.Sprintf("http://127.0.0.1:%d/api/auth/status", port), nil)
	if err != nil {
		return err
	}
	request.Host = fmt.Sprintf("127.0.0.1:%d", port)
	client := &http.Client{Timeout: 2 * time.Second}
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("Hub 状态码 %d", response.StatusCode)
	}
	var payload struct {
		Mode string `json:"mode"`
	}
	if err := json.NewDecoder(response.Body).Decode(&payload); err != nil {
		return fmt.Errorf("无法识别 Hub 状态：%w", err)
	}
	if payload.Mode != "hub" {
		return fmt.Errorf("端口上不是 AgentRepo Hub")
	}
	return nil
}

func defaultSpawn(opts Options) Spawner {
	return func(spec Spec, logFile *os.File) (Child, error) {
		cmd := exec.Command(opts.Self, "hub",
			"--port", strconv.Itoa(spec.Port),
			"--data-dir", spec.DataDir)
		cmd.Stdout = logFile
		cmd.Stderr = logFile
		cmd.Env = hubEnvironment(spec.Password)
		prepareCommand(cmd)
		if err := cmd.Start(); err != nil {
			return nil, err
		}
		return newExecChild(cmd), nil
	}
}

// hubEnvironment keeps the child's PATH etc. but replaces Hub credentials and
// removes Hub-only environment settings inherited from the Local shell.
func hubEnvironment(password string) []string {
	blocked := map[string]bool{
		"AGENTREPO_ADMIN_PASSWORD":        true,
		"AGENTREPO_PUBLIC_ORIGIN":         true,
		"AGENTREPO_LISTEN_HOST":           true,
		"AGENTREPO_TLS_CERT":              true,
		"AGENTREPO_TLS_KEY":               true,
		"AGENTREPO_TRUST_SAME_HOST_PROXY": true,
		"AGENTREPO_TRUST_TAILSCALE_SERVE": true,
		"AGENTREPO_WORKER_STDIO":          true,
	}
	out := make([]string, 0, len(os.Environ())+1)
	for _, pair := range os.Environ() {
		name, _, ok := strings.Cut(pair, "=")
		if ok && blocked[strings.ToUpper(name)] {
			continue
		}
		out = append(out, pair)
	}
	return append(out, "AGENTREPO_ADMIN_PASSWORD="+password)
}
