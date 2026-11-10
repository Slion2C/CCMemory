package handoffadapter

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"agentrepo/internal/agents/claude"
	"agentrepo/internal/agents/command"
	"agentrepo/internal/agentstate"
	"agentrepo/internal/handoff"
	"agentrepo/internal/handoffengine"
	"agentrepo/internal/platform/agenttext"
	"agentrepo/internal/platform/fileidentity"
	"agentrepo/internal/platform/pathidentity"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
	"agentrepo/internal/sessions/redact"
)

const (
	claudeTargetOutputLimit = int64(4 << 20)
	claudeTargetTimeout     = 5 * time.Minute
)

// ClaudeConfig is the Agent-specific half of the Claude adapters. ProbeTarget
// and the timeouts are injectable so tests can measure the pipeline without a
// real CLI.
type ClaudeConfig struct {
	Bin         string
	Home        string
	Environ     func() []string
	Timeout     time.Duration
	MaxOutput   int64
	ProbeTarget func(ctx context.Context, agent, bin, home string) (agentstate.Target, error)
}

// NewClaudeSource builds the Claude summary adapter around the shared pipeline.
func NewClaudeSource(cfg SourceConfig, native ClaudeConfig) *Source {
	return NewSource(cfg, &claudeSourceNative{claudeNative{cfg: native}})
}

// NewClaudeTarget builds the Claude target adapter around the shared pipeline.
func NewClaudeTarget(cfg TargetConfig, native ClaudeConfig) *Target {
	return NewTarget(cfg, &claudeTargetNative{claudeNative{cfg: native}})
}

type claudeNative struct {
	cfg ClaudeConfig
}

func (n *claudeNative) Agent() string { return claude.Agent }

func (n *claudeNative) Home() (string, error) {
	return canonicalClaudeHome(n.cfg.Home)
}

func (n *claudeNative) Probe(ctx context.Context, _ handoff.Record) (NativeProbe, error) {
	probe := n.cfg.ProbeTarget
	if probe == nil {
		probe = agentstate.New(claude.State{}).ProbeTargetFor
	}
	target, err := probe(ctx, claude.Agent, n.cfg.Bin, n.cfg.Home)
	if err != nil {
		return NativeProbe{}, err
	}
	return NativeProbe{
		AgentVersion: target.AgentVersion,
		AuthReady:    target.AuthReady,
		AuthDetail:   target.AuthDetail,
	}, nil
}

func (n *claudeNative) environment() []string {
	if n.cfg.Environ == nil {
		return os.Environ()
	}
	return n.cfg.Environ()
}

func (n *claudeNative) timeout() time.Duration {
	if n.cfg.Timeout <= 0 {
		return defaultSummaryTimeout
	}
	return n.cfg.Timeout
}

func (n *claudeNative) maxOutput() int64 {
	if n.cfg.MaxOutput <= 0 {
		return defaultSummaryMaxOutput
	}
	return n.cfg.MaxOutput
}

func (n *claudeNative) targetTimeout() time.Duration {
	if n.cfg.Timeout > 0 {
		return n.cfg.Timeout
	}
	return claudeTargetTimeout
}

type claudeSourceNative struct {
	claudeNative
}

// SeedHome is a no-op for Claude: the restored cut already carries the state
// and the isolated home is selected through CLAUDE_CONFIG_DIR.
func (n *claudeSourceNative) SeedHome(context.Context, string) error { return nil }

func (n *claudeSourceNative) RunSummaryTurn(ctx context.Context, turn SummaryTurn) (string, error) {
	executable, err := command.Resolve(claude.Agent, n.cfg.Bin)
	if err != nil {
		return "", err
	}
	// Claude Code ignores --append-system-prompt when --resume is used, so the
	// skill contract must travel in the user prompt.
	prompt := summaryPrompt(turn.Skill)
	args := []string{
		"--resume", turn.SessionID,
		"--print",
		"--output-format", "text",
		"--permission-mode", "plan",
		"--allowedTools=Read,Grep,Glob,LS",
		"--disallowedTools=Bash,Edit,Write,NotebookEdit",
		prompt,
	}
	bin, argv, err := command.Program(executable, args...)
	if err != nil {
		return "", err
	}
	timeout := n.timeout()
	if turn.Timeout > 0 {
		timeout = turn.Timeout
	}
	limit := n.maxOutput()
	if turn.MaxOutput > 0 {
		limit = turn.MaxOutput
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(runCtx, bin, argv...)
	cmd.Dir = turn.CWD
	cmd.Env = command.Environment(claude.Agent, turn.Home, n.environment())
	cmd.Stdin = nil
	cmd.WaitDelay = 5 * time.Second
	configureAgentCommand(cmd)
	stdout := &cappedBuffer{limit: limit}
	stderr := &cappedBuffer{limit: 64 << 10}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	runErr := cmd.Run()
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if runCtx.Err() != nil {
		return "", nativeErrorf(NativeTimeout, "%v", runCtx.Err())
	}
	if stdout.truncated {
		return "", nativeErrorf(NativeOutputLimit, "超过 %d 字节", limit)
	}
	body := stdout.String()
	if runErr != nil {
		if strings.TrimSpace(body) == "" {
			return "", nil
		}
		return "", nativeErrorf(NativeInvalid, "claude 退出失败：%v；stderr=%s", runErr, compact(stderr.String()))
	}
	return body, nil
}

func (n *claudeSourceNative) UserMessages(home, sessionID string) ([]string, error) {
	path, err := findClaudeTranscript(home, sessionID)
	if err != nil {
		return nil, err
	}
	return readUserMessages(path, claude.Transcript{})
}

type claudeTargetNative struct {
	claudeNative
}

func (n *claudeTargetNative) CreateSession(ctx context.Context, req CreateRequest) (CreatedSession, error) {
	executable, err := command.Resolve(claude.Agent, n.cfg.Bin)
	if err != nil {
		return CreatedSession{}, nativeError(NativeUnavailable, err)
	}
	// The injected message can be up to the summary cap (8 MiB), which exceeds
	// the Windows and Linux argv limits. The prompt goes through stdin instead.
	args := []string{
		"-p",
		"--output-format", "json",
		"--permission-mode", "plan",
		"--allowedTools=Read,Grep,Glob,LS",
		"--disallowedTools=Bash,Edit,Write,NotebookEdit",
	}
	bin, argv, err := command.Program(executable, args...)
	if err != nil {
		return CreatedSession{}, nativeError(NativeUnavailable, err)
	}
	runCtx, cancel := context.WithTimeout(ctx, n.targetTimeout())
	defer cancel()
	cmd := exec.CommandContext(runCtx, bin, argv...)
	cmd.Dir = req.CWD
	cmd.Env = command.Environment(claude.Agent, req.Home, n.environment())
	cmd.Stdin = strings.NewReader(req.Message)
	cmd.WaitDelay = 5 * time.Second
	configureAgentCommand(cmd)
	stdout := &cappedBuffer{limit: claudeTargetOutputLimit}
	stderr := &cappedBuffer{limit: 64 << 10}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	startedAt := time.Now()
	runErr := cmd.Run()
	if ctx.Err() != nil {
		return CreatedSession{}, ctx.Err()
	}
	timedOut := runCtx.Err() != nil
	if timedOut && stdout.truncated {
		return CreatedSession{}, nativeErrorf(NativeTimeout, "claude 创建目标会话超时：%v", runCtx.Err())
	}
	// Parse stdout even after a timeout. A session id printed before the kill
	// is enough to resume the native transcript instead of locking the handoff.
	result, parseErr := parseClaudeResult(stdout.String())
	if result.SessionID != "" {
		status := "completed"
		completed := runErr == nil && !result.IsError && !timedOut
		switch {
		case timedOut:
			status = "timeout"
		case result.IsError || runErr != nil:
			status = "failed"
		}
		return CreatedSession{
			ThreadID: result.SessionID, CWD: req.CWD,
			TurnStatus: status, FirstTurnCompleted: completed, Recovered: true,
		}, nil
	}
	if timedOut {
		// stdout was empty or incomplete. Claude may still have written the
		// transcript before the process was killed, so look for the session
		// this run just created.
		if sessionID, scanErr := n.findCreatedTranscript(ctx, req.Home, req.CWD, req.Message, startedAt); scanErr == nil && sessionID != "" {
			return CreatedSession{ThreadID: sessionID, CWD: req.CWD, TurnStatus: "timeout", Recovered: true}, nil
		}
		return CreatedSession{}, nativeErrorf(NativeTimeout, "claude 创建目标会话超时：%v", runCtx.Err())
	}
	if stdout.truncated {
		return CreatedSession{}, nativeErrorf(NativeOutputLimit, "claude 输出超过 %d 字节", claudeTargetOutputLimit)
	}
	if parseErr != nil {
		return CreatedSession{}, nativeErrorf(NativeInvalid, "无法解析 claude 输出：%w", parseErr)
	}
	if runErr != nil {
		var execErr *exec.Error
		if errors.As(runErr, &execErr) {
			return CreatedSession{}, nativeError(NativeUnavailable, runErr)
		}
		return CreatedSession{}, nativeErrorf(NativeInvalid, "claude 创建会话失败：%v；stderr=%s", runErr, compact(stderr.String()))
	}
	return CreatedSession{}, nativeErrorf(NativeUnknown, "claude 输出缺少 session_id")
}

func (n *claudeTargetNative) ReadSession(ctx context.Context, req ReadRequest) (handoffengine.TargetCreation, error) {
	path, err := n.resolveTranscript(req.Home, req.ThreadID, req.NativePath)
	if err != nil {
		return handoffengine.TargetCreation{}, err
	}
	file, err := os.Open(path)
	if err != nil {
		return handoffengine.TargetCreation{}, fmt.Errorf("无法读取目标原生会话：%v", err)
	}
	defer file.Close()
	transcript, err := lineage.ReadTranscript(ctx, file, claude.Transcript{})
	if err != nil {
		return handoffengine.TargetCreation{}, fmt.Errorf("目标会话历史无法解析：%v", err)
	}
	if len(transcript.Lines) == 0 || len(transcript.Heads) == 0 {
		return handoffengine.TargetCreation{}, errors.New("目标会话没有历史")
	}
	stat, err := file.Stat()
	if err != nil {
		return handoffengine.TargetCreation{}, fmt.Errorf("无法读取目标文件状态：%v", err)
	}
	info, _, inspectErr := (claude.Transcript{}).Inspect(path, stat.Size())
	if inspectErr != nil || info.ID != req.ThreadID {
		return handoffengine.TargetCreation{}, errors.New("目标原生会话身份与返回的会话 ID 不一致")
	}
	if req.CWD != "" && info.CWD != "" && !pathidentity.SameNative(req.CWD, info.CWD) {
		return handoffengine.TargetCreation{}, errors.New("目标会话工作目录与预期不一致")
	}
	instance, err := fileidentity.ID(path)
	if err != nil {
		return handoffengine.TargetCreation{}, fmt.Errorf("无法读取目标文件实例：%v", err)
	}
	return handoffengine.TargetCreation{
		TargetIdentity: handoff.TargetIdentity{
			ThreadID:       req.ThreadID,
			NativeKey:      sessions.Key(claude.Agent, req.ThreadID),
			NativePath:     path,
			HomeID:         req.Home,
			FileInstanceID: instance,
			CWD:            req.CWD,
		},
		Lines:     transcript.Lines,
		Head:      transcript.Heads[len(transcript.Heads)-1],
		Recovered: true,
	}, nil
}

// findCreatedTranscript scans the target home for a session file created by
// this run whose first real user message is the injection.
func (n *claudeTargetNative) findCreatedTranscript(ctx context.Context, home, cwd, message string, since time.Time) (string, error) {
	root := filepath.Join(home, "projects")
	var matches []string
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if entry.Name() == "subagents" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(strings.ToLower(entry.Name()), ".jsonl") {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		// File timestamps can be coarse; allow a small window around the start.
		if info.ModTime().Before(since.Add(-2 * time.Second)) {
			return nil
		}
		sessionID := strings.TrimSuffix(entry.Name(), filepath.Ext(entry.Name()))
		if sessionID == "" {
			return nil
		}
		creation, readErr := n.ReadSession(ctx, ReadRequest{
			ThreadID: sessionID, NativePath: path, CWD: cwd,
			InjectedMessage: message, Home: home,
		})
		if readErr != nil {
			return nil
		}
		if first, ok := handoff.FirstUserMessage(creation.Lines); !ok || first != redact.Text(message) {
			return nil
		}
		matches = append(matches, sessionID)
		return nil
	})
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	switch len(matches) {
	case 0:
		return "", nil
	case 1:
		return matches[0], nil
	default:
		return "", errors.New("找到多个与注入消息匹配的新目标会话，拒绝猜测")
	}
}

func (n *claudeTargetNative) resolveTranscript(home, sessionID, nativePath string) (string, error) {
	if strings.TrimSpace(nativePath) != "" {
		path, err := filepath.Abs(nativePath)
		if err != nil {
			return "", fmt.Errorf("原生会话路径无效：%v", err)
		}
		return path, nil
	}
	return findClaudeTranscript(home, sessionID)
}

type claudeJSONResult struct {
	SessionID string `json:"session_id"`
	IsError   bool   `json:"is_error"`
	Subtype   string `json:"subtype"`
	Result    string `json:"result"`
}

// parseClaudeResult accepts the single JSON object `--output-format json`
// prints. A wrapper that prints diagnostics before it is tolerated by trying
// the last non-empty line as JSON.
func parseClaudeResult(output string) (claudeJSONResult, error) {
	trimmed := strings.TrimSpace(output)
	if trimmed == "" {
		return claudeJSONResult{}, errors.New("claude 没有输出")
	}
	var result claudeJSONResult
	if err := json.Unmarshal([]byte(trimmed), &result); err == nil {
		return result, nil
	}
	lines := strings.Split(trimmed, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		if err := json.Unmarshal([]byte(line), &result); err == nil {
			return result, nil
		}
	}
	return claudeJSONResult{}, errors.New("输出不是 JSON")
}

// findClaudeTranscript locates the native file by session id instead of
// assuming the encoded project directory, so a cwd path alias cannot hide the
// session the CLI just wrote.
func findClaudeTranscript(home, sessionID string) (string, error) {
	root := filepath.Join(home, "projects")
	found := ""
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if entry.Name() == "subagents" {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.EqualFold(filepath.Base(path), sessionID+".jsonl") {
			found = path
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if found == "" {
		return "", fmt.Errorf("找不到 Claude 会话 %s 的原生文件", sessionID)
	}
	return found, nil
}

func canonicalClaudeHome(explicit string) (string, error) {
	home, err := claude.State{}.ResolveHome(explicit)
	if err != nil {
		return "", err
	}
	home, err = filepath.EvalSymlinks(home)
	if err != nil {
		return "", err
	}
	return filepath.Abs(home)
}

func readUserMessages(path string, adapter sessions.TranscriptAdapter) ([]string, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	reader := bufio.NewReaderSize(file, 64<<10)
	messages := make([]string, 0, 16)
	for {
		line, readErr := reader.ReadBytes('\n')
		if len(line) > 0 {
			decoded, _ := adapter.Decode(line)
			for _, message := range decoded {
				if message.Role != "user" || strings.TrimSpace(message.Text) == "" {
					continue
				}
				if agenttext.IsPlatformPreamble(message.Text) {
					continue
				}
				messages = append(messages, message.Text)
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return nil, readErr
		}
	}
	return messages, nil
}
