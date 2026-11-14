package handoffadapter

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"agentrepo/internal/agents/codex"
	"agentrepo/internal/agents/codex/appserver"
	"agentrepo/internal/agentstate"
	"agentrepo/internal/handoff"
	"agentrepo/internal/handoffengine"
	"agentrepo/internal/platform/fileidentity"
	"agentrepo/internal/platform/pathidentity"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
)

// CodexSummaryClient is the app-server surface the source summarizer needs.
type CodexSummaryClient interface {
	Probe(ctx context.Context, cwd string) (appserver.Capabilities, error)
	ResumeTurn(ctx context.Context, req appserver.ResumeTurnRequest) (appserver.ResumeTurnResult, error)
}

// CodexTargetClient is the app-server surface target creation needs.
type CodexTargetClient interface {
	Probe(ctx context.Context, cwd string) (appserver.Capabilities, error)
	Create(ctx context.Context, req appserver.CreateRequest) (appserver.CreateResult, error)
}

// CodexConfig is the Agent-specific half of the Codex adapters. The client
// constructors are injectable so tests can measure the pipeline without a real
// app-server.
type CodexConfig struct {
	Bin              string
	Home             string
	Environ          func() []string
	Timeout          time.Duration
	MaxOutput        int64
	ProbeTarget      func(ctx context.Context, agent, bin, home string) (agentstate.Target, error)
	NewSummaryClient func(home string) (CodexSummaryClient, error)
	NewTargetClient  func(home string) (CodexTargetClient, error)
}

// NewCodexSource builds the Codex summary adapter around the shared pipeline.
func NewCodexSource(cfg SourceConfig, native CodexConfig) *Source {
	return NewSource(cfg, &codexSourceNative{codexNative{cfg: native}})
}

// NewCodexTarget builds the Codex target adapter around the shared pipeline.
func NewCodexTarget(cfg TargetConfig, native CodexConfig) *Target {
	return NewTarget(cfg, &codexTargetNative{codexNative{cfg: native}})
}

type codexNative struct {
	cfg CodexConfig
}

func (n *codexNative) Agent() string { return codex.CodexAgent }

func (n *codexNative) Home() (string, error) {
	return canonicalCodexHome(n.cfg.Home)
}

func (n *codexNative) environment() []string {
	if n.cfg.Environ == nil {
		return os.Environ()
	}
	return n.cfg.Environ()
}

func (n *codexNative) timeout() time.Duration {
	if n.cfg.Timeout <= 0 {
		return defaultSummaryTimeout
	}
	return n.cfg.Timeout
}

func (n *codexNative) probeAgent(ctx context.Context) (NativeProbe, error) {
	probe := n.cfg.ProbeTarget
	if probe == nil {
		probe = agentstate.New(codex.State{}).ProbeTargetFor
	}
	target, err := probe(ctx, codex.CodexAgent, n.cfg.Bin, n.cfg.Home)
	if err != nil {
		return NativeProbe{}, err
	}
	return NativeProbe{
		AgentVersion: target.AgentVersion,
		AuthReady:    target.AuthReady,
		AuthDetail:   target.AuthDetail,
	}, nil
}

func (n *codexNative) summaryClient(home string) (CodexSummaryClient, error) {
	if n.cfg.NewSummaryClient != nil {
		return n.cfg.NewSummaryClient(home)
	}
	return appserver.New(appserver.Config{Binary: n.cfg.Bin, Home: home, Env: n.environment()})
}

func (n *codexNative) targetClient(home string) (CodexTargetClient, error) {
	if n.cfg.NewTargetClient != nil {
		return n.cfg.NewTargetClient(home)
	}
	return appserver.New(appserver.Config{Binary: n.cfg.Bin, Home: home, Env: n.environment()})
}

type codexSourceNative struct {
	codexNative
}

// SeedHome copies the local auth and provider configuration into the isolated
// CODEX_HOME. The native-state export deliberately excludes them, but the
// resumed turn cannot run without them.
func (n *codexSourceNative) SeedHome(ctx context.Context, isolatedHome string) error {
	return seedCodexSummaryHome(n.cfg.Home, isolatedHome)
}

func (n *codexSourceNative) Probe(ctx context.Context, record handoff.Record) (NativeProbe, error) {
	probe, err := n.probeAgent(ctx)
	if err != nil {
		return NativeProbe{}, err
	}
	cwd := strings.TrimSpace(record.SourceCWD)
	if cwd == "" {
		return NativeProbe{}, errors.New("源会话缺少工作目录，无法检查 Codex app-server")
	}
	client, err := n.summaryClient(n.cfg.Home)
	if err != nil {
		return NativeProbe{}, fmt.Errorf("无法启动 Codex app-server 能力探测：%w", err)
	}
	if _, err := client.Probe(ctx, cwd); err != nil {
		return NativeProbe{}, fmt.Errorf("Codex 版本或 app-server 协议不受支持：%w", err)
	}
	return probe, nil
}

func (n *codexSourceNative) RunSummaryTurn(ctx context.Context, turn SummaryTurn) (string, error) {
	client, err := n.summaryClient(turn.Home)
	if err != nil {
		return "", fmt.Errorf("无法启动摘要用 Codex app-server：%w", err)
	}
	timeout := n.timeout()
	if turn.Timeout > 0 {
		timeout = turn.Timeout
	}
	result, err := client.ResumeTurn(ctx, appserver.ResumeTurnRequest{
		ThreadID:    turn.SessionID,
		CWD:         turn.CWD,
		Message:     summaryPrompt(turn.Skill),
		TurnTimeout: timeout,
	})
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if err != nil {
		return "", mapCodexSummaryError(err)
	}
	return result.Text, nil
}

func (n *codexSourceNative) UserMessages(home, sessionID string) ([]string, error) {
	path, err := findCodexTranscript(home, sessionID)
	if err != nil {
		return nil, err
	}
	return readUserMessages(path, codex.Transcript{})
}

type codexTargetNative struct {
	codexNative
}

func (n *codexTargetNative) Probe(ctx context.Context, record handoff.Record) (NativeProbe, error) {
	probe, err := n.probeAgent(ctx)
	if err != nil {
		return NativeProbe{}, err
	}
	client, err := n.targetClient(n.cfg.Home)
	if err != nil {
		return NativeProbe{}, fmt.Errorf("无法启动 Codex app-server 能力探测：%w", err)
	}
	if _, err := client.Probe(ctx, record.TargetCwd); err != nil {
		return NativeProbe{}, fmt.Errorf("Codex 版本或 app-server 协议不受支持：%w", err)
	}
	return probe, nil
}

func (n *codexTargetNative) CreateSession(ctx context.Context, req CreateRequest) (CreatedSession, error) {
	client, err := n.targetClient(req.Home)
	if err != nil {
		return CreatedSession{}, nativeError(NativeUnavailable, err)
	}
	result, err := client.Create(ctx, appserver.CreateRequest{CWD: req.CWD, Message: req.Message})
	created := CreatedSession{
		ThreadID:           result.ThreadID,
		NativePath:         result.NativePath,
		CWD:                req.CWD,
		TurnStatus:         result.TurnStatus,
		FirstTurnCompleted: result.FirstTurnCompleted,
		Recovered:          result.Recovered,
	}
	if result.ThreadID != "" {
		// A thread identity is proof the native session exists, even when the
		// turn itself failed. The pipeline records it before reporting.
		return created, err
	}
	if err != nil {
		return CreatedSession{}, mapCodexCreateError(err)
	}
	return created, nil
}

func (n *codexTargetNative) ReadSession(ctx context.Context, req ReadRequest) (handoffengine.TargetCreation, error) {
	if strings.TrimSpace(req.NativePath) == "" {
		return handoffengine.TargetCreation{}, errors.New("缺少目标原生会话路径")
	}
	path, err := filepath.Abs(req.NativePath)
	if err != nil {
		return handoffengine.TargetCreation{}, fmt.Errorf("原生会话路径无效：%v", err)
	}
	file, err := os.Open(path)
	if err != nil {
		return handoffengine.TargetCreation{}, fmt.Errorf("无法读取目标原生会话：%v", err)
	}
	defer file.Close()
	transcript, err := lineage.ReadTranscript(ctx, file, codex.Transcript{})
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
	// Discovery keys the copy by the native session id in session_meta. Use
	// that id when it is readable so the bound copy is matched rather than
	// imported a second time.
	nativeID := req.ThreadID
	if stat, statErr := file.Stat(); statErr == nil {
		if info, _, inspectErr := (codex.Transcript{}).Inspect(path, stat.Size()); inspectErr == nil && info.ID != "" {
			nativeID = info.ID
		}
	}
	return handoffengine.TargetCreation{
		TargetIdentity: handoff.TargetIdentity{
			ThreadID:       req.ThreadID,
			NativeKey:      sessions.Key(codex.CodexAgent, nativeID),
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

func mapCodexSummaryError(err error) error {
	switch {
	case errors.Is(err, appserver.ErrTimeout):
		return nativeError(NativeTimeout, err)
	case errors.Is(err, appserver.ErrOutputLimit):
		return nativeError(NativeOutputLimit, err)
	case errors.Is(err, appserver.ErrStart):
		return nativeError(NativeUnavailable, err)
	default:
		return nativeError(NativeInvalid, err)
	}
}

// mapCodexCreateError turns an app-server creation error into the proof the Hub
// needs. A returned thread identity is handled before this path; only a failure
// without one is classified here.
func mapCodexCreateError(err error) error {
	var createErr *appserver.CreateError
	proof := handoff.TargetCreateProofUnknown
	if errors.As(err, &createErr) {
		switch createErr.Phase {
		case "validate", "start", "initialize":
			proof = handoff.TargetCreateProofNotStarted
		}
	}
	if errors.Is(err, appserver.ErrUnsupported) || errors.Is(err, appserver.ErrStart) {
		return &NativeError{Kind: NativeUnavailable, Proof: proof, Err: err}
	}
	return &NativeError{Kind: NativeUnknown, Proof: proof, Err: err}
}

// seedCodexSummaryHome copies the local auth and provider configuration into
// the isolated CODEX_HOME. A missing file is not an error: API-key-only
// environments may have no auth file.
func seedCodexSummaryHome(explicit, isolated string) error {
	source, err := codex.State{}.ResolveHome(explicit)
	if err != nil {
		return fmt.Errorf("无法确定本机 Codex home：%w", err)
	}
	source, err = filepath.Abs(source)
	if err != nil {
		return err
	}
	isolated, err = filepath.Abs(isolated)
	if err != nil {
		return err
	}
	if pathidentity.SameNative(source, isolated) {
		return nil
	}
	for _, name := range []string{"auth.json", "config.toml"} {
		from := filepath.Join(source, name)
		info, statErr := os.Lstat(from)
		if errors.Is(statErr, os.ErrNotExist) {
			continue
		}
		if statErr != nil {
			return fmt.Errorf("无法读取本机 Codex %s：%w", name, statErr)
		}
		if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		data, readErr := os.ReadFile(from)
		if readErr != nil {
			return fmt.Errorf("无法读取本机 Codex %s：%w", name, readErr)
		}
		if writeErr := os.WriteFile(filepath.Join(isolated, name), data, 0o600); writeErr != nil {
			return fmt.Errorf("无法写入隔离 Codex home：%w", writeErr)
		}
	}
	return nil
}

func findCodexTranscript(home, sessionID string) (string, error) {
	root := filepath.Join(home, "sessions")
	transcriptPath := ""
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || !strings.HasSuffix(strings.ToLower(entry.Name()), ".jsonl") {
			return nil
		}
		info, statErr := entry.Info()
		if statErr != nil {
			return statErr
		}
		inspected, _, inspectErr := (codex.Transcript{}).Inspect(path, info.Size())
		if inspectErr == nil && inspected.ID == sessionID {
			transcriptPath = path
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if transcriptPath == "" {
		return "", errors.New("找不到源原生会话文件")
	}
	return transcriptPath, nil
}

func canonicalCodexHome(explicit string) (string, error) {
	home, err := codex.State{}.ResolveHome(explicit)
	if err != nil {
		return "", err
	}
	home, err = filepath.EvalSymlinks(home)
	if err != nil {
		return "", err
	}
	return filepath.Abs(home)
}
