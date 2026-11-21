package handoffadapter

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"agentrepo/internal/agents/command"
	"agentrepo/internal/agents/pi"
	"agentrepo/internal/agentstate"
	"agentrepo/internal/handoff"
	"agentrepo/internal/handoffengine"
	"agentrepo/internal/platform/agenttext"
	"agentrepo/internal/platform/fileidentity"
	"agentrepo/internal/platform/pathidentity"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
)

const (
	piTargetOutputLimit = int64(4 << 20)
	piTargetTimeout     = 5 * time.Minute
	piProbeOutputLimit  = int64(64 << 10)
)

// PiConfig is the Agent-specific half of the Pi adapters.
type PiConfig struct {
	Bin       string
	Home      string
	Environ   func() []string
	Timeout   time.Duration
	MaxOutput int64
}

// NewPiSource builds the Pi summary adapter around the shared pipeline.
func NewPiSource(cfg SourceConfig, native PiConfig) *Source {
	return NewSource(cfg, &piSourceNative{piNative{cfg: native}})
}

// NewPiTarget builds the Pi target adapter around the shared pipeline.
func NewPiTarget(cfg TargetConfig, native PiConfig) *Target {
	return NewTarget(cfg, &piTargetNative{piNative{cfg: native}})
}

type piNative struct {
	cfg PiConfig
}

func (n *piNative) Agent() string { return pi.Agent }

func (n *piNative) Home() (string, error) {
	return canonicalPiHome(n.cfg.Home)
}

func (n *piNative) environment() []string {
	if n.cfg.Environ == nil {
		return os.Environ()
	}
	return n.cfg.Environ()
}

func (n *piNative) timeout() time.Duration {
	if n.cfg.Timeout <= 0 {
		return defaultSummaryTimeout
	}
	return n.cfg.Timeout
}

func (n *piNative) maxOutput() int64 {
	if n.cfg.MaxOutput <= 0 {
		return defaultSummaryMaxOutput
	}
	return n.cfg.MaxOutput
}

func (n *piNative) targetTimeout() time.Duration {
	if n.cfg.Timeout > 0 {
		return n.cfg.Timeout
	}
	return piTargetTimeout
}

func (n *piNative) Probe(ctx context.Context, _ handoff.Record) (NativeProbe, error) {
	home, err := n.Home()
	if err != nil {
		return NativeProbe{}, err
	}
	versionText, versionErr := n.run(ctx, home, "", (pi.State{}).VersionProbeTimeout(), nil, piProbeOutputLimit, "--version")
	if versionErr != nil {
		return NativeProbe{}, versionErr
	}
	version, ok := (pi.State{}).ParseVersion(versionText)
	if !ok {
		return NativeProbe{}, nativeErrorf(NativeInvalid, "无法解析 Pi CLI 版本 %q", strings.TrimSpace(versionText))
	}
	probe := NativeProbe{AgentVersion: version.String()}
	if !agentstate.VersionInRange(pi.State{}, version) {
		minVersion, maxVersion := (pi.State{}).VersionRange()
		probe.CapabilityErr = nativeErrorf(NativeUnsupported,
			"Pi CLI 版本 %s 不在支持范围 %s ≤ 版本 < %s", version, minVersion, maxVersion)
	}

	// pi auth check exits non-zero when credentials are missing but still
	// prints the structured reason. Parse stdout before treating the exit code
	// as a probe failure.
	authText, authErr := n.run(ctx, home, "", (pi.State{}).AuthProbeTimeout(), nil, piProbeOutputLimit,
		(pi.State{}).AuthArgs()...)
	if status, ok := pi.ParseAuthStatus(authText); ok {
		probe.AuthReady = status.Ready
		probe.AuthDetail = status.Detail
		return probe, nil
	}
	if authErr != nil {
		probe.AuthDetail = fmt.Sprintf("无法读取 Pi 登录状态：%v", authErr)
		return probe, nil
	}
	probe.AuthDetail = "Pi 登录状态输出不是合法 JSON"
	return probe, nil
}

// run executes one bounded Pi command and returns stdout even when the process
// exits non-zero, so callers can parse structured failure output.
func (n *piNative) run(ctx context.Context, home, cwd string, timeout time.Duration, stdin io.Reader, limit int64, args ...string) (string, error) {
	executable, err := command.Resolve(pi.CLI, n.cfg.Bin)
	if err != nil {
		return "", nativeError(NativeUnavailable, err)
	}
	bin, argv, err := command.Program(executable, args...)
	if err != nil {
		return "", nativeError(NativeUnavailable, err)
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, bin, argv...)
	cmd.Dir = cwd
	cmd.Env = command.Environment(pi.CLI, home, n.environment())
	cmd.Stdin = stdin
	cmd.WaitDelay = 5 * time.Second
	configureAgentCommand(cmd)
	stdout := &cappedBuffer{limit: limit}
	stderr := &cappedBuffer{limit: 64 << 10}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	runErr := cmd.Run()

	if ctx.Err() != nil {
		return stdout.String(), ctx.Err()
	}
	if stdout.truncated {
		return stdout.String(), nativeErrorf(NativeOutputLimit, "Pi 输出超过 %d 字节", limit)
	}
	if runErr != nil {
		if runCtx.Err() != nil {
			return stdout.String(), nativeErrorf(NativeTimeout, "Pi 命令超时：%v", runCtx.Err())
		}
		var execErr *exec.Error
		if errors.As(runErr, &execErr) {
			return stdout.String(), nativeError(NativeUnavailable, runErr)
		}
		return stdout.String(), nativeErrorf(NativeInvalid, "pi 退出失败：%v；stderr=%s", runErr, compact(stderr.String()))
	}
	return stdout.String(), nil
}

type piSourceNative struct {
	piNative
}

// SeedHome copies the login and model configuration the isolated summary home
// needs; it never copies sessions or project trust decisions.
func (n *piSourceNative) SeedHome(_ context.Context, isolatedHome string) error {
	sourceHome, err := n.Home()
	if err != nil {
		return err
	}
	for _, name := range pi.NativeHomeFiles() {
		src := filepath.Join(sourceHome, name)
		info, statErr := os.Lstat(src)
		if statErr != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Size() > 16<<20 {
			continue
		}
		if err := copyFile(src, filepath.Join(isolatedHome, name)); err != nil {
			return fmt.Errorf("无法复制 Pi 配置 %s：%w", name, err)
		}
	}
	return nil
}

func (n *piSourceNative) UserMessages(home, sessionID string) ([]string, error) {
	path, err := pi.FindSessionFile(home, sessionID)
	if err != nil {
		return nil, err
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	adapter := pi.Transcript{}
	reader := bufio.NewReaderSize(file, 64<<10)
	messages := make([]string, 0, 16)
	for {
		line, readErr := reader.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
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
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return nil, readErr
		}
	}
	return messages, nil
}

func (n *piSourceNative) RunSummaryTurn(ctx context.Context, turn SummaryTurn) (string, error) {
	if !pi.ValidSessionID(turn.SessionID) {
		return "", nativeErrorf(NativeInvalid, "Pi 会话 ID 无效：%q", turn.SessionID)
	}
	timeout := n.timeout()
	if turn.Timeout > 0 {
		timeout = turn.Timeout
	}
	limit := n.maxOutput()
	if turn.MaxOutput > 0 {
		limit = turn.MaxOutput
	}
	// Read-only tools only: the summary turn must not execute the tasks it
	// summarizes. Extensions, MCP, skills and project context are disabled so
	// the result is deterministic and the isolated home needs no project trust.
	args := []string{
		"--session", turn.SessionID,
		"--print",
		"--tools", "read,grep,find,ls",
		"--no-extensions",
		"--no-mcp",
		"--no-skills",
		"--no-prompt-templates",
		"--no-context-files",
		summaryPrompt(turn.Skill),
	}
	body, err := n.run(ctx, turn.Home, turn.CWD, timeout, nil, limit, args...)
	if err != nil {
		return "", err
	}
	return body, nil
}

type piTargetNative struct {
	piNative
}

func (n *piTargetNative) CreateSession(ctx context.Context, req CreateRequest) (CreatedSession, error) {
	sessionID, err := pi.NewSessionID()
	if err != nil {
		return CreatedSession{}, &NativeError{
			Kind:  NativeInvalid,
			Proof: handoff.TargetCreateProofNotStarted,
			Err:   err,
		}
	}
	// --session-id creates the exact native session, so a timeout can still
	// report a stable identity. The injection is fed through stdin because the
	// summary can exceed the Windows/Linux argv limit. Tools are not restricted:
	// Pi persists the launch tool set in the session, and the injection message
	// itself instructs the Agent to acknowledge only.
	args := []string{"--print", "--session-id", sessionID}
	stdout, runErr := n.run(ctx, req.Home, req.CWD, n.targetTimeout(), strings.NewReader(req.Message), piTargetOutputLimit, args...)

	// Pi persists the user message before asking the model, so a failed or
	// timed-out turn can still leave a resumable session. Only report the ID
	// once the native file exists; otherwise a receipt would pin a thread that
	// can never be read and every retry would bind-fail forever.
	_, findErr := pi.FindSessionFile(req.Home, sessionID)
	exists := findErr == nil

	if runErr == nil {
		if !exists {
			return CreatedSession{}, &NativeError{
				Kind:  NativeUnknown,
				Proof: handoff.TargetCreateProofNotStarted,
				Err:   errors.New("Pi 首轮完成但找不到目标会话文件"),
			}
		}
		return CreatedSession{
			ThreadID: sessionID, CWD: req.CWD, Recovered: true,
			TurnStatus: "completed", FirstTurnCompleted: true,
		}, nil
	}
	kind, _ := nativeKind(runErr)
	if kind == NativeUnavailable || !exists {
		// The executable never started, or the session was never written: no
		// native identity exists, so a retry may create one.
		return CreatedSession{}, &NativeError{
			Kind:  kind,
			Proof: handoff.TargetCreateProofNotStarted,
			Err:   fmt.Errorf("Pi 首轮未创建可恢复会话：%v；stdout=%s", runErr, compact(stdout)),
		}
	}
	created := CreatedSession{ThreadID: sessionID, CWD: req.CWD, Recovered: true}
	switch kind {
	case NativeTimeout:
		created.TurnStatus = "timeout"
	default:
		created.TurnStatus = "failed"
	}
	return created, &NativeError{
		Kind:  kind,
		Proof: handoff.TargetCreateProofThreadExists,
		Err:   fmt.Errorf("Pi 首轮未完成：%v；stdout=%s", runErr, compact(stdout)),
	}
}

func (n *piTargetNative) ReadSession(ctx context.Context, req ReadRequest) (handoffengine.TargetCreation, error) {
	if !pi.ValidSessionID(req.ThreadID) {
		return handoffengine.TargetCreation{}, fmt.Errorf("无效的 Pi 会话 ID：%q", req.ThreadID)
	}
	path, err := n.resolveSession(req.Home, req.ThreadID, req.NativePath)
	if err != nil {
		return handoffengine.TargetCreation{}, err
	}
	header, err := pi.ReadHeader(path)
	if err != nil {
		return handoffengine.TargetCreation{}, fmt.Errorf("无法读取目标 Pi 会话头部：%v", err)
	}
	if header.ID != req.ThreadID {
		return handoffengine.TargetCreation{}, errors.New("目标 Pi 会话头部 ID 与预期不一致")
	}
	if req.CWD != "" && header.CWD != "" && !pathidentity.SameNative(req.CWD, header.CWD) {
		return handoffengine.TargetCreation{}, errors.New("目标 Pi 会话工作目录与预期不一致")
	}

	file, err := os.Open(path)
	if err != nil {
		return handoffengine.TargetCreation{}, fmt.Errorf("无法读取目标原生会话：%v", err)
	}
	defer file.Close()
	transcript, err := lineage.ReadTranscript(ctx, file, pi.Transcript{})
	if err != nil {
		return handoffengine.TargetCreation{}, fmt.Errorf("目标会话历史无法解析：%v", err)
	}
	if len(transcript.Lines) == 0 || len(transcript.Heads) == 0 {
		return handoffengine.TargetCreation{}, errors.New("目标会话没有历史")
	}
	instance, err := fileidentity.ID(path)
	if err != nil {
		return handoffengine.TargetCreation{}, fmt.Errorf("无法读取目标文件实例：%v", err)
	}
	return handoffengine.TargetCreation{
		TargetIdentity: handoff.TargetIdentity{
			ThreadID:       req.ThreadID,
			NativeKey:      sessions.Key(pi.Agent, req.ThreadID),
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

func (n *piTargetNative) resolveSession(home, sessionID, nativePath string) (string, error) {
	if strings.TrimSpace(nativePath) != "" {
		path, err := filepath.Abs(nativePath)
		if err != nil {
			return "", fmt.Errorf("原生会话路径无效：%v", err)
		}
		return path, nil
	}
	return pi.FindSessionFile(home, sessionID)
}

func canonicalPiHome(explicit string) (string, error) {
	home, err := pi.State{}.ResolveHome(explicit)
	if err != nil {
		return "", err
	}
	home, err = filepath.EvalSymlinks(home)
	if err != nil {
		return "", err
	}
	return filepath.Abs(home)
}

var (
	_ SourceNative = (*piSourceNative)(nil)
	_ TargetNative = (*piTargetNative)(nil)
)
