package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"agentrepo/internal/agents/claude"
	"agentrepo/internal/agents/codex/appserver"
	"agentrepo/internal/agents/command"
	"agentrepo/internal/agentstate"
	"agentrepo/internal/handoff"
	"agentrepo/internal/handoffengine"
	"agentrepo/internal/platform/fileidentity"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
	"agentrepo/internal/sessions/redact"
)

const (
	claudeTargetTimeout     = 5 * time.Minute
	claudeTargetOutputLimit = int64(4 << 20)
)

// claudeTargetCreator creates a new Claude Code session with `claude -p` in
// plan mode with an explicit read-only tool allow-list, then binds the native
// transcript the CLI wrote.
type claudeTargetCreator struct {
	dataDir     string
	claudeBin   string
	claudeHome  string
	token       func() (string, bool)
	summary     func(ctx context.Context, token, id string) (handoff.SummaryContent, error)
	environ     func() []string
	timeout     time.Duration
	probeTarget func(ctx context.Context, agent, bin, home string) (agentstate.Target, error)
}

func (c *claudeTargetCreator) Agent() string { return claude.Agent }

// Probe verifies the target device's Claude Code CLI and login. Claude has no
// separate app-server capability to probe.
func (c *claudeTargetCreator) Probe(ctx context.Context, task handoffengine.Task) handoffengine.PreflightOutcome {
	probe := c.probeTarget
	if probe == nil {
		probe = agentstate.New(claude.State{}).ProbeTargetFor
	}
	target, err := probe(ctx, claude.Agent, c.claudeBin, c.claudeHome)
	if err != nil {
		return failedPreflight("无法读取目标 Claude Code 状态：" + err.Error())
	}
	if target.AgentVersion == "" {
		return failedPreflight("目标 Agent 未安装或版本不可读")
	}
	if !target.AuthReady {
		message := strings.TrimSpace(target.AuthDetail)
		if message == "" {
			message = "目标 Claude Code 未登录"
		}
		return failedPreflight(message)
	}
	return handoffengine.PreflightOutcome{Passed: true}
}

// Create creates a Claude target session. A previous attempt that recorded the
// native session locally or on the Hub is read again instead of creating a
// second session.
func (c *claudeTargetCreator) Create(ctx context.Context, task handoffengine.Task) (handoffengine.TargetCreation, error) {
	record := task.Handoff
	token, ok := c.tokenValue()
	if !ok {
		return handoffengine.TargetCreation{}, handoffengine.ErrNotReady
	}
	// Check the local receipt before downloading the summary or resolving the
	// home. The receipt is the only proof a target session exists when the Hub
	// report was lost, so a later failure must never fall through to creation.
	var receipt *handoffTargetReceipt
	if record.TargetThreadID == "" {
		loaded, found, receiptErr := loadTargetReceipt(c.dataDir, record)
		if receiptErr != nil {
			return handoffengine.TargetCreation{}, &handoffengine.TargetCreateError{
				Proof: handoff.TargetCreateProofUnknown,
				Err:   receiptErr,
			}
		}
		if found {
			if loaded.NativePath == "" {
				return handoffengine.TargetCreation{}, targetBindError(loaded.ThreadID, "",
					errors.New("本地目标会话记录缺少原生路径，拒绝重新创建"))
			}
			receipt = loaded
		}
	}
	home, homeErr := canonicalClaudeHome(c.claudeHome)
	if homeErr != nil {
		homeErr = fmt.Errorf("无法确定 Claude home：%v", homeErr)
	}
	content, summaryErr := c.summaryContent(ctx, token, record.ID)
	if summaryErr != nil {
		summaryErr = fmt.Errorf("无法下载摘要：%v", summaryErr)
	}
	if homeErr != nil || summaryErr != nil {
		cause := homeErr
		if cause == nil {
			cause = summaryErr
		}
		switch {
		case receipt != nil:
			return handoffengine.TargetCreation{}, recoverableTargetError(
				receipt.ThreadID, receipt.NativePath, receipt.CWD,
				fmt.Errorf("本地已有目标会话，但无法准备绑定：%w", cause))
		case record.TargetThreadID != "":
			return handoffengine.TargetCreation{}, recoverableTargetError(
				record.TargetThreadID, record.TargetNativePath, record.TargetCwd,
				fmt.Errorf("Hub 已记录目标线程，但无法准备绑定：%w", cause))
		case homeErr != nil:
			return handoffengine.TargetCreation{}, fmt.Errorf("%w：%v", handoffengine.ErrTargetUnavailable, homeErr)
		default:
			return handoffengine.TargetCreation{}, fmt.Errorf("%w：%v", handoffengine.ErrTargetUnavailable, summaryErr)
		}
	}
	message := handoff.InjectionMessage(record, content.Body)
	if receipt != nil {
		cwd := receipt.CWD
		if cwd == "" {
			cwd = record.TargetCwd
		}
		creation, readErr := c.readTargetTranscript(ctx, receipt.ThreadID, receipt.NativePath, cwd, message, home)
		if readErr != nil {
			return handoffengine.TargetCreation{}, targetBindError(receipt.ThreadID, receipt.NativePath, readErr)
		}
		creation.TurnStatus = receipt.TurnStatus
		creation.FirstTurnCompleted = receipt.FirstTurnCompleted
		return creation, nil
	}
	if record.TargetThreadID != "" {
		creation, err := c.readTargetTranscript(ctx, record.TargetThreadID, record.TargetNativePath, record.TargetCwd, message, home)
		if err != nil {
			return handoffengine.TargetCreation{}, targetBindError(record.TargetThreadID, record.TargetNativePath, err)
		}
		return creation, nil
	}

	sessionID, turnStatus, completed, runErr := c.runClaude(ctx, home, record.TargetCwd, message)
	if sessionID == "" {
		if runErr == nil {
			runErr = errors.New("claude 未返回会话 ID")
		}
		if isClaudeUnavailable(runErr) {
			return handoffengine.TargetCreation{}, fmt.Errorf("%w：%v", handoffengine.ErrTargetUnavailable, runErr)
		}
		return handoffengine.TargetCreation{}, &handoffengine.TargetCreateError{
			Proof: handoff.TargetCreateProofUnknown,
			Err:   runErr,
		}
	}
	nativePath, err := findClaudeTranscript(home, sessionID)
	if err != nil {
		return handoffengine.TargetCreation{}, targetBindError(sessionID, "",
			fmt.Errorf("%w：%v", handoffengine.ErrTargetBindFailed, err))
	}
	// Persist before the report. If the report is lost, the next poll must read
	// this session, not create another one.
	receiptErr := saveTargetReceipt(c.dataDir, record, appserver.CreateResult{
		ThreadID: sessionID, NativePath: nativePath, TurnStatus: turnStatus,
		FirstTurnCompleted: completed, Recovered: true,
	})
	if receiptErr != nil {
		return handoffengine.TargetCreation{}, targetBindError(sessionID, nativePath,
			fmt.Errorf("无法本地记录目标会话身份：%w", receiptErr))
	}
	creation, err := c.readTargetTranscript(ctx, sessionID, nativePath, record.TargetCwd, message, home)
	if err != nil {
		return handoffengine.TargetCreation{}, targetBindError(sessionID, nativePath, err)
	}
	creation.TurnStatus = turnStatus
	creation.FirstTurnCompleted = completed
	if runErr != nil && turnStatus == "" {
		creation.TurnStatus = "failed"
	}
	return creation, nil
}

func (c *claudeTargetCreator) tokenValue() (string, bool) {
	if c.token == nil {
		return "", false
	}
	return c.token()
}

func (c *claudeTargetCreator) summaryContent(ctx context.Context, token, id string) (handoff.SummaryContent, error) {
	if c.summary != nil {
		return c.summary(ctx, token, id)
	}
	return handoff.SummaryContent{}, errors.New("摘要下载端口未配置")
}

func (c *claudeTargetCreator) environment() []string {
	if c.environ == nil {
		return os.Environ()
	}
	return c.environ()
}

func (c *claudeTargetCreator) timeoutValue() time.Duration {
	if c.timeout <= 0 {
		return claudeTargetTimeout
	}
	return c.timeout
}

// runClaude creates the native session. It returns the parsed session id and
// the turn evidence. A non-zero exit is not fatal when the CLI still printed a
// session id and wrote the transcript; the caller verifies the native file.
// A timeout is also recoverable: the CLI may already have printed the id or
// written the transcript before it was killed.
func (c *claudeTargetCreator) runClaude(ctx context.Context, home, cwd, message string) (string, string, bool, error) {
	executable, err := command.Resolve(claude.Agent, c.claudeBin)
	if err != nil {
		return "", "", false, fmt.Errorf("%w：%v", handoffengine.ErrTargetUnavailable, err)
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
		return "", "", false, fmt.Errorf("%w：%v", handoffengine.ErrTargetUnavailable, err)
	}
	runCtx, cancel := context.WithTimeout(ctx, c.timeoutValue())
	defer cancel()
	cmd := exec.CommandContext(runCtx, bin, argv...)
	cmd.Dir = cwd
	cmd.Env = command.Environment(claude.Agent, home, c.environment())
	cmd.Stdin = strings.NewReader(message)
	cmd.WaitDelay = 5 * time.Second
	configureSummaryCommand(cmd)
	stdout := &cappedBuffer{limit: claudeTargetOutputLimit}
	stderr := &cappedBuffer{limit: 64 << 10}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	startedAt := time.Now()
	runErr := cmd.Run()
	if ctx.Err() != nil {
		return "", "", false, ctx.Err()
	}
	timedOut := runCtx.Err() != nil
	if timedOut && stdout.truncated {
		return "", "", false, fmt.Errorf("claude 创建目标会话超时：%v", runCtx.Err())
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
		return result.SessionID, status, completed, nil
	}
	if timedOut {
		// stdout was empty or incomplete. Claude may still have written the
		// transcript before the process was killed, so look for the session
		// this run just created.
		if sessionID, scanErr := c.findCreatedClaudeTranscript(ctx, home, cwd, message, startedAt); scanErr == nil && sessionID != "" {
			return sessionID, "timeout", false, nil
		}
		return "", "", false, fmt.Errorf("claude 创建目标会话超时：%v", runCtx.Err())
	}
	if stdout.truncated {
		return "", "", false, fmt.Errorf("claude 输出超过 %d 字节", claudeTargetOutputLimit)
	}
	if parseErr != nil {
		return "", "", false, fmt.Errorf("无法解析 claude 输出：%w", parseErr)
	}
	if runErr != nil {
		return "", "", false, fmt.Errorf("claude 创建会话失败：%v；stderr=%s", runErr, compact(stderr.String()))
	}
	return "", "", false, errors.New("claude 输出缺少 session_id")
}

// findCreatedClaudeTranscript scans the target home for a session file created
// by this run whose first real user message is the injection. It is the last
// recovery path when Claude times out without printing a session id.
func (c *claudeTargetCreator) findCreatedClaudeTranscript(ctx context.Context, home, cwd, message string, since time.Time) (string, error) {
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
		if _, readErr := c.readTargetTranscript(ctx, sessionID, path, cwd, message, home); readErr != nil {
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

// readTargetTranscript validates the native Claude session and extracts the
// redacted platform lines the Hub imports.
func (c *claudeTargetCreator) readTargetTranscript(ctx context.Context, sessionID, nativePath, cwd, message, home string) (handoffengine.TargetCreation, error) {
	path, err := c.resolveTranscript(home, sessionID, nativePath)
	if err != nil {
		return handoffengine.TargetCreation{}, err
	}
	file, err := os.Open(path)
	if err != nil {
		return handoffengine.TargetCreation{}, fmt.Errorf("%w：无法读取目标原生会话：%v", handoffengine.ErrTargetBindFailed, err)
	}
	defer file.Close()
	transcript, err := lineage.ReadTranscript(ctx, file, claude.Transcript{})
	if err != nil {
		return handoffengine.TargetCreation{}, fmt.Errorf("%w：目标会话历史无法解析：%v", handoffengine.ErrTargetBindFailed, err)
	}
	if len(transcript.Lines) == 0 || len(transcript.Heads) == 0 {
		return handoffengine.TargetCreation{}, fmt.Errorf("%w：目标会话没有历史", handoffengine.ErrTargetBindFailed)
	}
	stat, err := file.Stat()
	if err != nil {
		return handoffengine.TargetCreation{}, fmt.Errorf("%w：无法读取目标文件状态：%v", handoffengine.ErrTargetBindFailed, err)
	}
	info, _, inspectErr := (claude.Transcript{}).Inspect(path, stat.Size())
	if inspectErr != nil || info.ID != sessionID {
		return handoffengine.TargetCreation{}, fmt.Errorf("%w：目标原生会话身份与返回的会话 ID 不一致", handoffengine.ErrTargetBindFailed)
	}
	if cwd != "" && info.CWD != "" && !samePath(cwd, info.CWD) {
		return handoffengine.TargetCreation{}, fmt.Errorf("%w：目标会话工作目录与预期不一致", handoffengine.ErrTargetBindFailed)
	}
	instance, err := fileidentity.ID(path)
	if err != nil {
		return handoffengine.TargetCreation{}, fmt.Errorf("%w：无法读取目标文件实例：%v", handoffengine.ErrTargetBindFailed, err)
	}
	first, ok := handoff.FirstUserMessage(transcript.Lines)
	if !ok || first != redact.Text(message) {
		return handoffengine.TargetCreation{}, errors.New("目标会话首条用户消息不是注入消息")
	}
	return handoffengine.TargetCreation{
		TargetIdentity: handoff.TargetIdentity{
			ThreadID:       sessionID,
			NativeKey:      sessions.Key(claude.Agent, sessionID),
			NativePath:     path,
			HomeID:         home,
			FileInstanceID: instance,
			CWD:            cwd,
		},
		InjectedMessage: message,
		Lines:           transcript.Lines,
		Head:            transcript.Heads[len(transcript.Heads)-1],
		Recovered:       true,
	}, nil
}

func (c *claudeTargetCreator) resolveTranscript(home, sessionID, nativePath string) (string, error) {
	if strings.TrimSpace(nativePath) != "" {
		path, err := filepath.Abs(nativePath)
		if err != nil {
			return "", fmt.Errorf("%w：原生会话路径无效：%v", handoffengine.ErrTargetBindFailed, err)
		}
		return path, nil
	}
	path, err := findClaudeTranscript(home, sessionID)
	if err != nil {
		return "", fmt.Errorf("%w：%v", handoffengine.ErrTargetBindFailed, err)
	}
	return path, nil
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

// samePath compares native paths case-insensitively on Windows, matching the
// app-server path rules.
func samePath(a, b string) bool {
	a = filepath.Clean(a)
	b = filepath.Clean(b)
	if isWindows() {
		return strings.EqualFold(a, b)
	}
	return a == b
}

func isWindows() bool {
	return runtime.GOOS == "windows"
}

// isClaudeUnavailable reports whether the CLI could not even start. That is a
// target_unavailable preflight-style failure, not an unknown creation state.
func isClaudeUnavailable(err error) bool {
	var execErr *exec.Error
	if errors.As(err, &execErr) {
		return true
	}
	return errors.Is(err, handoffengine.ErrTargetUnavailable)
}
