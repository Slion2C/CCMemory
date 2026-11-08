package appserver

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	codex "agentrepo/internal/agents/codex"
	"agentrepo/internal/agents/command"
)

const (
	defaultOutputLimit  = int64(64 << 20)
	defaultTurnTimeout  = 90 * time.Second
	defaultCloseTimeout = 5 * time.Second
	maxMessageLine      = 16 << 20
	stderrTailLimit     = 8 << 10
)

// Config configures one Codex app-server client. Zero values select defaults;
// Home is the only field New may need to resolve before a launch.
type Config struct {
	Binary        string
	Home          string
	Env           []string
	OutputLimit   int64
	TurnTimeout   time.Duration
	CloseTimeout  time.Duration
	ClientVersion string
}

// Client starts a Codex app-server per operation. Creation uses a second
// process for the thread/resume verification so that verification proves the
// native rollout is durable, not just cached in memory.
type Client struct {
	cfg    Config
	home   string
	launch func(ctx context.Context, args ...string) (*exec.Cmd, error)
}

func New(cfg Config) (*Client, error) {
	if cfg.Env == nil {
		cfg.Env = os.Environ()
	}
	if cfg.OutputLimit <= 0 {
		cfg.OutputLimit = defaultOutputLimit
	}
	if cfg.TurnTimeout <= 0 {
		cfg.TurnTimeout = defaultTurnTimeout
	}
	if cfg.CloseTimeout <= 0 {
		cfg.CloseTimeout = defaultCloseTimeout
	}
	if cfg.ClientVersion == "" {
		cfg.ClientVersion = "1.0.0"
	}
	home, err := resolveHome(cfg)
	if err != nil {
		return nil, err
	}
	client := &Client{cfg: cfg, home: home}
	client.launch = client.defaultLaunch
	return client, nil
}

func resolveHome(cfg Config) (string, error) {
	if cfg.Home != "" {
		return cfg.Home, nil
	}
	for _, entry := range cfg.Env {
		key, value, _ := strings.Cut(entry, "=")
		if strings.EqualFold(key, "CODEX_HOME") && value != "" {
			return value, nil
		}
	}
	return codex.State{}.ResolveHome("")
}

func (c *Client) defaultLaunch(ctx context.Context, args ...string) (*exec.Cmd, error) {
	program, err := command.Resolve(codex.CodexAgent, c.cfg.Binary)
	if err != nil {
		return nil, err
	}
	executable, fullArgs, err := command.Program(program, args...)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, executable, fullArgs...)
	cmd.Env = codex.State{}.ProbeEnv(c.cfg.Env, c.home)
	if cmd.WaitDelay == 0 {
		cmd.WaitDelay = c.cfg.CloseTimeout
	}
	return cmd, nil
}

func (c *Client) startProcess(ctx context.Context) (*process, error) {
	cmd, err := c.launch(ctx, "app-server")
	if err != nil {
		return nil, &StartError{Detail: "准备 app-server 命令失败", Cause: err}
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, &StartError{Detail: "无法打开 app-server 标准输入", Cause: err}
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, &StartError{Detail: "无法打开 app-server 标准输出", Cause: err}
	}
	stderr := newTailBuffer(stderrTailLimit)
	cmd.Stderr = stderr
	if cmd.WaitDelay == 0 {
		cmd.WaitDelay = c.cfg.CloseTimeout
	}
	if err := cmd.Start(); err != nil {
		return nil, &StartError{Detail: "启动 app-server 进程失败", Cause: err}
	}
	p := &process{
		cmd:          cmd,
		stdin:        stdin,
		encoder:      json.NewEncoder(stdin),
		stderr:       stderr,
		outputLimit:  c.cfg.OutputLimit,
		closeTimeout: c.cfg.CloseTimeout,
		pending:      map[int64]*pendingCall{},
		terminated:   make(chan struct{}),
		watchers:     map[*threadWatcher]struct{}{},
	}
	go p.readLoop(stdout)
	return p, nil
}

type pendingCall struct {
	method string
	ch     chan rpcResponse
}

type rpcResponse struct {
	result json.RawMessage
	err    error
}

type rpcMessage struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
	Error  *rpcErrorBody   `json:"error"`
}

type rpcErrorBody struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type process struct {
	cmd          *exec.Cmd
	stdin        io.WriteCloser
	encoder      *json.Encoder
	stderr       *tailBuffer
	outputLimit  int64
	closeTimeout time.Duration

	writeMu sync.Mutex

	mu         sync.Mutex
	nextID     int64
	pending    map[int64]*pendingCall
	terminated chan struct{}
	termErr    error
	watchers   map[*threadWatcher]struct{}
	closeOnce  sync.Once
}

func (p *process) readLoop(stdout io.Reader) {
	limited := &limitReader{r: stdout, remaining: p.outputLimit}
	scanner := bufio.NewScanner(limited)
	scanner.Buffer(make([]byte, 64<<10), maxMessageLine)

	var readerErr error
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		if err := p.handleMessage(line); err != nil {
			readerErr = err
			break
		}
	}
	if readerErr == nil {
		if err := scanner.Err(); err != nil {
			readerErr = classifyReadError(err, p.outputLimit)
		}
	}
	// bufio.Scanner treats a non-EOF read error as end-of-input and may hand the
	// partial final line to the split function. The reader's terminal error is
	// authoritative, so an output-limit breach is never reported as malformed
	// JSON.
	if limited.err != nil && errors.Is(limited.err, ErrOutputLimit) {
		readerErr = classifyReadError(limited.err, p.outputLimit)
	}
	if readerErr != nil {
		// A malformed or oversized stream cannot be recovered in place. Kill the
		// child so Wait returns and every waiter receives the same diagnostic.
		if p.cmd.Process != nil {
			_ = p.cmd.Process.Kill()
		}
	}
	waitErr := p.cmd.Wait()
	p.finish(readerErr, waitErr)
}

func (p *process) handleMessage(line []byte) error {
	var msg rpcMessage
	if err := json.Unmarshal(line, &msg); err != nil {
		return &ProtocolError{Reason: "无法解析 app-server 输出", Detail: err.Error()}
	}
	if msg.Method != "" {
		if len(msg.ID) == 0 || string(msg.ID) == "null" {
			p.handleNotification(msg)
			return nil
		}
		// The app-server may send server-initiated requests (for example an
		// approval prompt). This client never grants them; decline so the turn
		// cannot hang waiting for a response.
		_ = p.write(map[string]any{
			"id":    json.RawMessage(msg.ID),
			"error": map[string]any{"code": -32601, "message": "AgentRepo 只读创建运行拒绝所有服务端请求"},
		})
		return nil
	}
	if len(msg.ID) == 0 || string(msg.ID) == "null" {
		return nil
	}
	var id int64
	if err := json.Unmarshal(msg.ID, &id); err != nil {
		return nil // responses are correlated by our numeric request IDs only
	}
	p.mu.Lock()
	call := p.pending[id]
	if call != nil {
		delete(p.pending, id)
	}
	p.mu.Unlock()
	if call == nil {
		return nil
	}
	if msg.Error != nil {
		call.ch <- rpcResponse{err: &RPCError{Method: call.method, Code: msg.Error.Code, Message: msg.Error.Message}}
		return nil
	}
	call.ch <- rpcResponse{result: msg.Result}
	return nil
}

func (p *process) handleNotification(msg rpcMessage) {
	switch msg.Method {
	case "turn/started", "turn/completed":
	default:
		return
	}
	var params struct {
		ThreadID string `json:"threadId"`
		Turn     struct {
			ID     string          `json:"id"`
			Status string          `json:"status"`
			Error  json.RawMessage `json:"error"`
		} `json:"turn"`
	}
	if err := json.Unmarshal(msg.Params, &params); err != nil {
		return
	}
	if params.Turn.Status == "inProgress" {
		return
	}
	p.publish(turnEvent{
		ThreadID: params.ThreadID,
		TurnID:   params.Turn.ID,
		Status:   params.Turn.Status,
		Error:    params.Turn.Error,
	})
}

func (p *process) finish(readerErr, waitErr error) {
	err := readerErr
	if err == nil {
		exitCode := -1
		if p.cmd.ProcessState != nil {
			exitCode = p.cmd.ProcessState.ExitCode()
		}
		err = &ProcessExitError{ExitCode: exitCode, Stderr: p.stderr.String(), Cause: waitErr}
	}
	p.mu.Lock()
	p.termErr = err
	close(p.terminated)
	for id, call := range p.pending {
		delete(p.pending, id)
		select {
		case call.ch <- rpcResponse{err: err}:
		default:
		}
	}
	p.mu.Unlock()
}

func (p *process) termError() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.termErr != nil {
		return p.termErr
	}
	return &ProcessExitError{ExitCode: -1}
}

func (p *process) write(value any) error {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	select {
	case <-p.terminated:
		return p.termError()
	default:
	}
	if err := p.encoder.Encode(value); err != nil {
		return &ProtocolError{Reason: "写入 app-server 失败", Detail: err.Error()}
	}
	return nil
}

func (p *process) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	start := time.Now()
	p.mu.Lock()
	select {
	case <-p.terminated:
		err := p.termErr
		p.mu.Unlock()
		return nil, err
	default:
	}
	p.nextID++
	id := p.nextID
	call := &pendingCall{method: method, ch: make(chan rpcResponse, 1)}
	p.pending[id] = call
	p.mu.Unlock()

	if err := p.write(map[string]any{"id": id, "method": method, "params": params}); err != nil {
		p.removePending(id)
		return nil, err
	}
	select {
	case resp := <-call.ch:
		if resp.err != nil {
			return nil, resp.err
		}
		return resp.result, nil
	case <-ctx.Done():
		p.removePending(id)
		timeout := time.Duration(0)
		if deadline, ok := ctx.Deadline(); ok {
			timeout = deadline.Sub(start)
			if timeout < 0 {
				timeout = 0
			}
		}
		return nil, &TimeoutError{Phase: method, Timeout: timeout, Detail: ctx.Err().Error()}
	}
}

func (p *process) removePending(id int64) {
	p.mu.Lock()
	delete(p.pending, id)
	p.mu.Unlock()
}

func (p *process) notify(method string, params any) error {
	msg := map[string]any{"method": method}
	if params != nil {
		msg["params"] = params
	}
	return p.write(msg)
}

type initializeResult struct {
	UserAgent      string `json:"userAgent"`
	CodexHome      string `json:"codexHome"`
	PlatformFamily string `json:"platformFamily"`
	PlatformOS     string `json:"platformOs"`
}

func (p *process) initialize(ctx context.Context, clientVersion string) (initializeResult, error) {
	params := map[string]any{
		"clientInfo": map[string]string{
			"name":    "agentrepo_handoff",
			"version": clientVersion,
		},
	}
	raw, err := p.call(ctx, "initialize", params)
	if err != nil {
		return initializeResult{}, err
	}
	var result initializeResult
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &result); err != nil {
			return initializeResult{}, &ProtocolError{Reason: "无法解析 initialize 响应", Detail: err.Error()}
		}
	}
	if err := p.notify("initialized", nil); err != nil {
		return initializeResult{}, err
	}
	return result, nil
}

func (p *process) Close() error {
	var err error
	p.closeOnce.Do(func() {
		p.writeMu.Lock()
		_ = p.stdin.Close()
		p.writeMu.Unlock()
		select {
		case <-p.terminated:
			return
		case <-time.After(p.closeTimeout):
		}
		if p.cmd.Process != nil {
			_ = p.cmd.Process.Kill()
		}
		select {
		case <-p.terminated:
		case <-time.After(p.closeTimeout):
			err = &TimeoutError{Phase: "关闭 app-server", Timeout: p.closeTimeout, Detail: "进程未在期限内退出"}
		}
	})
	return err
}

type turnEvent struct {
	ThreadID string
	TurnID   string
	Status   string
	Error    json.RawMessage
}

type threadWatcher struct {
	threadID string
	ch       chan turnEvent

	mu       sync.Mutex
	overflow bool
}

func (w *threadWatcher) publish(event turnEvent) {
	w.mu.Lock()
	if w.overflow {
		w.mu.Unlock()
		return
	}
	w.mu.Unlock()
	select {
	case w.ch <- event:
	default:
		w.mu.Lock()
		w.overflow = true
		w.mu.Unlock()
	}
}

func (w *threadWatcher) overflowed() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.overflow
}

func (p *process) watchThread(threadID string) *threadWatcher {
	watcher := &threadWatcher{threadID: threadID, ch: make(chan turnEvent, 64)}
	p.mu.Lock()
	p.watchers[watcher] = struct{}{}
	p.mu.Unlock()
	return watcher
}

func (p *process) unwatch(watcher *threadWatcher) {
	p.mu.Lock()
	delete(p.watchers, watcher)
	p.mu.Unlock()
}

func (p *process) publish(event turnEvent) {
	p.mu.Lock()
	watchers := make([]*threadWatcher, 0, len(p.watchers))
	for watcher := range p.watchers {
		if watcher.threadID == event.ThreadID {
			watchers = append(watchers, watcher)
		}
	}
	p.mu.Unlock()
	for _, watcher := range watchers {
		watcher.publish(event)
	}
}

func (w *threadWatcher) wait(ctx context.Context, p *process, turnID string) (turnEvent, error) {
	started := time.Now()
	for {
		if w.overflowed() {
			return turnEvent{}, &ProtocolError{Reason: "app-server 通知缓冲区溢出"}
		}
		select {
		case event := <-w.ch:
			if event.TurnID == turnID {
				return event, nil
			}
		case <-ctx.Done():
			timeout := time.Duration(0)
			if deadline, ok := ctx.Deadline(); ok {
				timeout = deadline.Sub(started)
				if timeout < 0 {
					timeout = 0
				}
			}
			return turnEvent{}, &TimeoutError{Phase: "turn/completed", Timeout: timeout, Detail: ctx.Err().Error()}
		case <-p.terminated:
			return turnEvent{}, p.termError()
		}
	}
}

type limitReader struct {
	r         io.Reader
	remaining int64
	err       error
}

func (l *limitReader) Read(p []byte) (int, error) {
	if l.err != nil {
		return 0, l.err
	}
	if l.remaining <= 0 {
		l.err = ErrOutputLimit
		return 0, l.err
	}
	if int64(len(p)) > l.remaining {
		p = p[:l.remaining]
	}
	n, err := l.r.Read(p)
	l.remaining -= int64(n)
	if err != nil && !errors.Is(err, io.EOF) {
		l.err = err
	}
	return n, err
}

func classifyReadError(err error, limit int64) error {
	switch {
	case errors.Is(err, ErrOutputLimit):
		return &OutputLimitError{Limit: limit, Detail: "stdout 总量超过上限"}
	case errors.Is(err, bufio.ErrTooLong):
		return &OutputLimitError{Limit: limit, Detail: "单条消息超过行上限"}
	default:
		return &ProtocolError{Reason: "读取 app-server 输出失败", Detail: err.Error()}
	}
}

type tailBuffer struct {
	mu   sync.Mutex
	max  int
	data []byte
}

func newTailBuffer(max int) *tailBuffer {
	return &tailBuffer{max: max}
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.data = append(b.data, p...)
	if len(b.data) > b.max {
		b.data = append([]byte(nil), b.data[len(b.data)-b.max:]...)
	}
	return len(p), nil
}

func (b *tailBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.TrimSpace(string(b.data))
}

func unsupportedFromRPC(err error) error {
	var rpc *RPCError
	if !errors.As(err, &rpc) {
		return err
	}
	message := strings.ToLower(rpc.Message)
	if rpc.Code == -32601 ||
		strings.Contains(message, "unknown variant") ||
		strings.Contains(message, "method not found") ||
		strings.Contains(message, "unknown method") {
		return &UnsupportedError{
			Reason: "protocol",
			Method: rpc.Method,
			Code:   rpc.Code,
			Detail: rpc.Message,
			Cause:  rpc,
		}
	}
	return err
}
