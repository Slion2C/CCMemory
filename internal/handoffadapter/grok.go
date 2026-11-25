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
	"agentrepo/internal/agents/grok"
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
	grokTargetOutputLimit = int64(4 << 20)
	grokTargetTimeout     = 5 * time.Minute
	grokProbeOutputLimit  = int64(64 << 10)
)

// GrokConfig configures the Grok CLI handoff adapters.
type GrokConfig struct {
	Bin       string
	Home      string
	Environ   func() []string
	Timeout   time.Duration
	MaxOutput int64
}

// NewGrokSource builds the Grok summary adapter around the shared pipeline.
func NewGrokSource(cfg SourceConfig, native GrokConfig) *Source {
	return NewSource(cfg, &grokSourceNative{grokNative{cfg: native}})
}

// NewGrokTarget builds the Grok target adapter around the shared pipeline.
func NewGrokTarget(cfg TargetConfig, native GrokConfig) *Target {
	return NewTarget(cfg, &grokTargetNative{grokNative{cfg: native}})
}

type grokNative struct {
	cfg GrokConfig
}

func (n *grokNative) Agent() string { return grok.Agent }

func (n *grokNative) Home() (string, error) {
	return canonicalGrokHome(n.cfg.Home)
}

func (n *grokNative) environment() []string {
	if n.cfg.Environ == nil {
		return os.Environ()
	}
	return n.cfg.Environ()
}

func (n *grokNative) timeout() time.Duration {
	if n.cfg.Timeout <= 0 {
		return defaultSummaryTimeout
	}
	return n.cfg.Timeout
}

func (n *grokNative) maxOutput() int64 {
	if n.cfg.MaxOutput <= 0 {
		return defaultSummaryMaxOutput
	}
	return n.cfg.MaxOutput
}

func (n *grokNative) targetTimeout() time.Duration {
	if n.cfg.Timeout > 0 {
		return n.cfg.Timeout
	}
	return grokTargetTimeout
}

func (n *grokNative) Probe(ctx context.Context, _ handoff.Record) (NativeProbe, error) {
	home, err := n.Home()
	if err != nil {
		return NativeProbe{}, err
	}
	versionText, versionErr := n.run(ctx, home, "", (grok.State{}).VersionProbeTimeout(), grokProbeOutputLimit,
		(grok.State{}).VersionArgs()...)
	if versionErr != nil {
		return NativeProbe{}, versionErr
	}
	version, ok := (grok.State{}).ParseVersion(versionText)
	if !ok {
		return NativeProbe{}, nativeErrorf(NativeInvalid, "无法解析 Grok CLI 版本 %q", strings.TrimSpace(versionText))
	}
	probe := NativeProbe{AgentVersion: version.String()}
	if !agentstate.VersionInRange(grok.State{}, version) {
		minVersion, maxVersion := (grok.State{}).VersionRange()
		probe.CapabilityErr = nativeErrorf(NativeUnsupported,
			"Grok CLI 版本 %s 不在支持范围 %s ≤ 版本 < %s", version, minVersion, maxVersion)
	}

	authText, authErr := n.run(ctx, home, "", (grok.State{}).AuthProbeTimeout(), grokProbeOutputLimit,
		(grok.State{}).AuthArgs()...)
	status := grok.ParseAuthStatus(authText)
	if status.Ready || status.Detail != "" {
		probe.AuthReady = status.Ready
		probe.AuthDetail = status.Detail
		return probe, nil
	}
	if authErr != nil {
		probe.AuthDetail = fmt.Sprintf("无法读取 Grok 登录状态：%v", authErr)
		return probe, nil
	}
	probe.AuthDetail = "无法确认 Grok CLI 登录状态"
	return probe, nil
}

func (n *grokNative) run(ctx context.Context, home, cwd string, timeout time.Duration, limit int64, args ...string) (string, error) {
	executable, err := command.Resolve(grok.CLI, n.cfg.Bin)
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
	cmd.Env = command.Environment(grok.CLI, home, n.environment())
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
		return stdout.String(), nativeErrorf(NativeOutputLimit, "Grok 输出超过 %d 字节", limit)
	}
	if runErr != nil {
		if runCtx.Err() != nil {
			return stdout.String(), nativeErrorf(NativeTimeout, "Grok 命令超时：%v", runCtx.Err())
		}
		var execErr *exec.Error
		if errors.As(runErr, &execErr) {
			return stdout.String(), nativeError(NativeUnavailable, runErr)
		}
		return stdout.String(), nativeErrorf(NativeInvalid, "grok 退出失败：%v；stderr=%s", runErr, compact(stderr.String()))
	}
	return stdout.String(), nil
}

type grokSourceNative struct {
	grokNative
}

func (n *grokSourceNative) SeedHome(_ context.Context, isolatedHome string) error {
	sourceHome, err := n.Home()
	if err != nil {
		return err
	}
	for _, name := range grok.NativeHomeFiles() {
		src := filepath.Join(sourceHome, name)
		info, statErr := os.Lstat(src)
		if statErr != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Size() > 16<<20 {
			continue
		}
		if err := copyFile(src, filepath.Join(isolatedHome, name)); err != nil {
			return fmt.Errorf("无法复制 Grok 配置 %s：%w", name, err)
		}
	}
	return nil
}

func (n *grokSourceNative) UserMessages(home, sessionID string) ([]string, error) {
	path, err := grok.FindSessionFile(home, sessionID)
	if err != nil {
		return nil, err
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	adapter := grok.Transcript{}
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

func (n *grokSourceNative) RunSummaryTurn(ctx context.Context, turn SummaryTurn) (string, error) {
	if !grok.ValidSessionID(turn.SessionID) {
		return "", nativeErrorf(NativeInvalid, "Grok 会话 ID 无效：%q", turn.SessionID)
	}
	timeout := n.timeout()
	if turn.Timeout > 0 {
		timeout = turn.Timeout
	}
	limit := n.maxOutput()
	if turn.MaxOutput > 0 {
		limit = turn.MaxOutput
	}
	args := []string{
		"--resume", turn.SessionID,
		"-p", summaryPrompt(turn.Skill),
		"--output-format", "plain",
		"--tools", "read_file,grep,list_dir",
		"--no-subagents",
	}
	return n.run(ctx, turn.Home, turn.CWD, timeout, limit, args...)
}

type grokTargetNative struct {
	grokNative
}

func (n *grokTargetNative) CreateSession(ctx context.Context, req CreateRequest) (CreatedSession, error) {
	sessionID, err := grok.NewSessionID()
	if err != nil {
		return CreatedSession{}, &NativeError{
			Kind:  NativeInvalid,
			Proof: handoff.TargetCreateProofNotStarted,
			Err:   err,
		}
	}
	promptFile, err := os.CreateTemp("", "grok-handoff-prompt-*.txt")
	if err != nil {
		return CreatedSession{}, &NativeError{
			Kind:  NativeUnknown,
			Proof: handoff.TargetCreateProofNotStarted,
			Err:   err,
		}
	}
	promptPath := promptFile.Name()
	_, writeErr := promptFile.WriteString(req.Message)
	closeErr := promptFile.Close()
	defer func() { _ = os.Remove(promptPath) }()
	if writeErr != nil || closeErr != nil {
		return CreatedSession{}, &NativeError{
			Kind:  NativeUnknown,
			Proof: handoff.TargetCreateProofNotStarted,
			Err:   errors.Join(writeErr, closeErr),
		}
	}

	args := []string{
		"--session-id", sessionID,
		"--prompt-file", promptPath,
		"--output-format", "plain",
	}
	stdout, runErr := n.run(ctx, req.Home, req.CWD, n.targetTimeout(), grokTargetOutputLimit, args...)

	_, findErr := grok.FindSessionFile(req.Home, sessionID)
	exists := findErr == nil

	if runErr == nil {
		if !exists {
			return CreatedSession{}, &NativeError{
				Kind:  NativeUnknown,
				Proof: handoff.TargetCreateProofNotStarted,
				Err:   errors.New("Grok 首轮完成但找不到目标会话文件"),
			}
		}
		return CreatedSession{
			ThreadID: sessionID, CWD: req.CWD, Recovered: true,
			TurnStatus: "completed", FirstTurnCompleted: true,
		}, nil
	}
	kind, _ := nativeKind(runErr)
	if kind == NativeUnavailable || !exists {
		return CreatedSession{}, &NativeError{
			Kind:  kind,
			Proof: handoff.TargetCreateProofNotStarted,
			Err:   fmt.Errorf("Grok 首轮未创建可恢复会话：%v；stdout=%s", runErr, compact(stdout)),
		}
	}
	created := CreatedSession{ThreadID: sessionID, CWD: req.CWD, Recovered: true}
	if kind == NativeTimeout {
		created.TurnStatus = "timeout"
	} else {
		created.TurnStatus = "failed"
	}
	return created, &NativeError{
		Kind:  kind,
		Proof: handoff.TargetCreateProofThreadExists,
		Err:   fmt.Errorf("Grok 首轮未完成：%v；stdout=%s", runErr, compact(stdout)),
	}
}

func (n *grokTargetNative) ReadSession(ctx context.Context, req ReadRequest) (handoffengine.TargetCreation, error) {
	if !grok.ValidSessionID(req.ThreadID) {
		return handoffengine.TargetCreation{}, fmt.Errorf("无效的 Grok 会话 ID：%q", req.ThreadID)
	}
	path, err := n.resolveSession(req.Home, req.ThreadID, req.NativePath)
	if err != nil {
		return handoffengine.TargetCreation{}, err
	}
	info, _, err := (grok.Transcript{}).Inspect(path, 0)
	if err != nil {
		return handoffengine.TargetCreation{}, fmt.Errorf("无法读取目标 Grok 会话元数据：%v", err)
	}
	if req.CWD != "" && info.CWD != "" && !pathidentity.SameNative(req.CWD, info.CWD) {
		return handoffengine.TargetCreation{}, errors.New("目标 Grok 会话工作目录与预期不一致")
	}

	file, err := os.Open(path)
	if err != nil {
		return handoffengine.TargetCreation{}, fmt.Errorf("无法读取目标原生会话：%v", err)
	}
	defer file.Close()
	transcript, err := lineage.ReadTranscript(ctx, file, grok.Transcript{})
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
			NativeKey:      sessions.Key(grok.Agent, req.ThreadID),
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

func (n *grokTargetNative) resolveSession(home, sessionID, nativePath string) (string, error) {
	if strings.TrimSpace(nativePath) != "" {
		path, err := filepath.Abs(nativePath)
		if err != nil {
			return "", fmt.Errorf("原生会话路径无效：%v", err)
		}
		return path, nil
	}
	return grok.FindSessionFile(home, sessionID)
}

func canonicalGrokHome(explicit string) (string, error) {
	home, err := grok.State{}.ResolveHome(explicit)
	if err != nil {
		return "", err
	}
	if resolved, evalErr := filepath.EvalSymlinks(home); evalErr == nil {
		home = resolved
	}
	return filepath.Abs(home)
}

var (
	_ SourceNative = (*grokSourceNative)(nil)
	_ TargetNative = (*grokTargetNative)(nil)
)
