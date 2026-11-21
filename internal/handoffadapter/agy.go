package handoffadapter

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"agentrepo/internal/agents/agy"
	"agentrepo/internal/agentstate"
	"agentrepo/internal/handoff"
	"agentrepo/internal/handoffengine"
	"agentrepo/internal/platform/agenttext"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
)

const (
	agyTargetOutputLimit = int64(4 << 20)
	agyTargetTimeout     = 5 * time.Minute
)

// AgyConfig is the Agent-specific half of the Antigravity CLI adapters.
type AgyConfig struct {
	DataDir   string
	Bin       string
	Home      string
	Environ   func() []string
	Timeout   time.Duration
	MaxOutput int64
}

// NewAgySource builds the Antigravity summary adapter around the shared pipeline.
func NewAgySource(cfg SourceConfig, native AgyConfig) *Source {
	return NewSource(cfg, &agySourceNative{agyNative{cfg: withAgyDataDir(native, cfg.DataDir)}})
}

// NewAgyTarget builds the Antigravity target adapter around the shared pipeline.
func NewAgyTarget(cfg TargetConfig, native AgyConfig) *Target {
	return NewTarget(cfg, &agyTargetNative{agyNative{cfg: withAgyDataDir(native, cfg.DataDir)}})
}

func withAgyDataDir(native AgyConfig, dataDir string) AgyConfig {
	if native.DataDir == "" {
		native.DataDir = dataDir
	}
	return native
}

type agyNative struct {
	cfg AgyConfig
}

func (n *agyNative) Agent() string { return agy.Agent }

func (n *agyNative) Home() (string, error) {
	return agy.State{}.ResolveHome(n.cfg.Home)
}

func (n *agyNative) environment() []string {
	if n.cfg.Environ == nil {
		return os.Environ()
	}
	return n.cfg.Environ()
}

func (n *agyNative) runner() agy.ExecRunner {
	return agy.ExecRunner{
		Bin:     n.cfg.Bin,
		Environ: n.environment,
	}
}

func (n *agyNative) timeout() time.Duration {
	if n.cfg.Timeout <= 0 {
		return defaultSummaryTimeout
	}
	return n.cfg.Timeout
}

func (n *agyNative) maxOutput() int64 {
	if n.cfg.MaxOutput <= 0 {
		return defaultSummaryMaxOutput
	}
	return n.cfg.MaxOutput
}

func (n *agyNative) targetTimeout() time.Duration {
	if n.cfg.Timeout > 0 {
		return n.cfg.Timeout
	}
	return agyTargetTimeout
}

func (n *agyNative) Probe(ctx context.Context, _ handoff.Record) (NativeProbe, error) {
	home, err := n.Home()
	if err != nil {
		return NativeProbe{}, err
	}
	runner := n.runner()
	vTimeout := (agy.State{}).VersionProbeTimeout()
	vCtx, vCancel := context.WithTimeout(ctx, vTimeout)
	verOut, err := runner.Version(vCtx, home)
	vCancel()
	if err != nil {
		return NativeProbe{}, err
	}
	ver, ok := (agy.State{}).ParseVersion(verOut)
	if !ok {
		return NativeProbe{}, fmt.Errorf("无法解析 Antigravity CLI 版本 %q", strings.TrimSpace(verOut))
	}
	probe := NativeProbe{AgentVersion: ver.String()}
	if !agentstate.VersionInRange(agy.State{}, ver) {
		minV, maxV := (agy.State{}).VersionRange()
		probe.CapabilityErr = nativeErrorf(NativeUnsupported,
			"Antigravity CLI 版本 %s 不在支持范围 %s ≤ 版本 < %s", ver, minV, maxV)
	}
	aTimeout := (agy.State{}).AuthProbeTimeout()
	aCtx, aCancel := context.WithTimeout(ctx, aTimeout)
	authOut, authErr := runner.Models(aCtx, home)
	aCancel()
	if authErr != nil {
		probe.AuthDetail = fmt.Sprintf("无法读取 Antigravity 登录状态：%v", authErr)
		return probe, nil
	}
	status, parseErr := (agy.State{}).ParseAuth(authOut)
	if parseErr != nil {
		probe.AuthDetail = parseErr.Error()
		return probe, nil
	}
	probe.AuthReady = status.Ready
	probe.AuthDetail = status.Detail
	return probe, nil
}

type agySourceNative struct {
	agyNative
}

// SeedHome copies non-session configuration (settings.json and, on Unix, any
// local OAuth token file) from the device's agy home into isolatedHome.
func (n *agySourceNative) SeedHome(_ context.Context, isolatedHome string) error {
	srcHome, err := n.Home()
	if err != nil {
		return err
	}
	for _, name := range []string{"settings.json", "antigravity-oauth-token"} {
		src := filepath.Join(srcHome, name)
		info, statErr := os.Lstat(src)
		if statErr != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			continue
		}
		if err := copyFile(src, filepath.Join(isolatedHome, name)); err != nil {
			return fmt.Errorf("无法复制 agy 配置 %s：%w", name, err)
		}
	}
	return nil
}

func (n *agySourceNative) UserMessages(home, sessionID string) ([]string, error) {
	trPath := agy.NativeTranscriptPath(home, sessionID)
	file, err := os.Open(trPath)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	adapter := agy.Transcript{}
	reader := bufio.NewReaderSize(file, 64<<10)
	messages := make([]string, 0, 16)
	for {
		line, readErr := reader.ReadBytes('\n')
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			wrapped, marshalErr := json.Marshal(struct {
				Kind   string          `json:"kind"`
				Record json.RawMessage `json:"record"`
			}{Kind: "record", Record: json.RawMessage(trimmed)})
			if marshalErr == nil {
				decoded, _ := adapter.Decode(wrapped)
				for _, msg := range decoded {
					if msg.Role != "user" || strings.TrimSpace(msg.Text) == "" {
						continue
					}
					if agenttext.IsPlatformPreamble(msg.Text) {
						continue
					}
					messages = append(messages, msg.Text)
				}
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

func (n *agySourceNative) RunSummaryTurn(ctx context.Context, turn SummaryTurn) (string, error) {
	if !sessions.ValidSessionID(turn.SessionID) {
		return "", nativeErrorf(NativeInvalid, "Antigravity 会话 ID 无效：%q", turn.SessionID)
	}
	// agy resolves its store from <USERPROFILE|HOME>/.gemini/antigravity-cli,
	// whereas isolatedSummaryHome creates a flat directory. Stage the restored
	// cut into a temporary user root's .gemini/antigravity-cli so ProbeEnvForHome
	// isolates USERPROFILE/HOME cleanly without touching the real home.
	userRoot, err := os.MkdirTemp("", "agy-summary-root-*")
	if err != nil {
		return "", fmt.Errorf("无法创建 agy 隔离摘要目录：%w", err)
	}
	defer func() { _ = agy.RemoveDirWithRetry(userRoot) }()

	isolatedNativeHome := filepath.Join(userRoot, ".gemini", "antigravity-cli")
	if err := copyDirContents(turn.Home, isolatedNativeHome); err != nil {
		return "", fmt.Errorf("无法准备 agy 隔离摘要环境：%w", err)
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

	// Note: never pass --disable-slash-commands with --mode plan, because agy
	// disables --mode plan when slash command expansion is disabled (ADR-0008 §8).
	prompt := summaryPrompt(turn.Skill)
	args := []string{
		"--conversation", turn.SessionID,
		"--mode", "plan",
		"--output-format", "stream-json",
		"-p", prompt,
	}
	stdout, runErr := n.runner().Run(runCtx, isolatedNativeHome, turn.CWD, limit, nil, args...)
	stream, parseErr := parseAgyStream(stdout)

	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if errors.Is(runErr, context.DeadlineExceeded) {
		return "", nativeErrorf(NativeTimeout, "%v", runErr)
	}
	if errors.Is(runErr, agy.ErrOutputLimit) {
		return "", nativeErrorf(NativeOutputLimit, "超过 %d 字节", limit)
	}
	if errors.Is(runErr, agy.ErrUnavailable) {
		return "", nativeError(NativeUnavailable, runErr)
	}
	if runErr != nil {
		return "", nativeErrorf(NativeInvalid, "agy 摘要执行失败：%v", runErr)
	}
	if parseErr != nil {
		return "", nativeErrorf(NativeInvalid, "无法解析 agy 摘要流：%v", parseErr)
	}
	if stream.streamErr != nil {
		return "", nativeErrorf(NativeInvalid, "agy 摘要回合失败：%v", stream.streamErr)
	}
	return stream.responseBody(), nil
}

type agyTargetNative struct {
	agyNative
}

func (n *agyTargetNative) CreateSession(ctx context.Context, req CreateRequest) (CreatedSession, error) {
	inPayload, err := buildAgyStreamInput(req.Message)
	if err != nil {
		return CreatedSession{}, &NativeError{
			Kind:  NativeInvalid,
			Proof: handoff.TargetCreateProofNotStarted,
			Err:   err,
		}
	}

	runCtx, cancel := context.WithTimeout(ctx, n.targetTimeout())
	defer cancel()

	args := []string{
		"--input-format", "stream-json",
		"--output-format", "stream-json",
		"--mode", "plan",
	}
	stdout, runErr := n.runner().Run(runCtx, req.Home, req.CWD, agyTargetOutputLimit, inPayload, args...)
	if ctx.Err() != nil {
		return CreatedSession{}, ctx.Err()
	}
	if errors.Is(runErr, agy.ErrUnavailable) {
		return CreatedSession{}, &NativeError{
			Kind:  NativeUnavailable,
			Proof: handoff.TargetCreateProofNotStarted,
			Err:   runErr,
		}
	}

	stream, parseErr := parseAgyStream(stdout)
	if stream.conversationID == "" {
		if errors.Is(runErr, context.DeadlineExceeded) {
			return CreatedSession{}, &NativeError{
				Kind:  NativeTimeout,
				Proof: handoff.TargetCreateProofUnknown,
				Err:   runErr,
			}
		}
		if errors.Is(runErr, agy.ErrOutputLimit) {
			return CreatedSession{}, &NativeError{
				Kind:  NativeOutputLimit,
				Proof: handoff.TargetCreateProofUnknown,
				Err:   runErr,
			}
		}
		if runErr != nil {
			return CreatedSession{}, &NativeError{
				Kind:  NativeInvalid,
				Proof: handoff.TargetCreateProofNotStarted,
				Err:   runErr,
			}
		}
		if parseErr != nil {
			return CreatedSession{}, &NativeError{
				Kind:  NativeInvalid,
				Proof: handoff.TargetCreateProofUnknown,
				Err:   parseErr,
			}
		}
		return CreatedSession{}, &NativeError{
			Kind:  NativeUnknown,
			Proof: handoff.TargetCreateProofUnknown,
			Err:   errors.New("agy 输出缺少 conversation_id"),
		}
	}

	created := CreatedSession{
		ThreadID:   stream.conversationID,
		NativePath: agy.NativeTranscriptPath(req.Home, stream.conversationID),
		CWD:        req.CWD,
		Recovered:  true,
	}
	if errors.Is(runErr, context.DeadlineExceeded) {
		created.TurnStatus = "timeout"
		return created, nativeErrorf(NativeTimeout, "agy 创建目标会话超时：%v", runErr)
	}
	if errors.Is(runErr, agy.ErrOutputLimit) {
		created.TurnStatus = "failed"
		return created, nativeErrorf(NativeOutputLimit, "agy 输出超过 %d 字节", agyTargetOutputLimit)
	}
	if runErr != nil {
		created.TurnStatus = "failed"
		return created, nativeErrorf(NativeInvalid, "agy 创建会话失败：%v", runErr)
	}
	if stream.streamErr != nil {
		created.TurnStatus = "failed"
		return created, nativeErrorf(NativeInvalid, "agy 创建会话失败：%v", stream.streamErr)
	}
	if stream.succeeded {
		created.TurnStatus = "completed"
		created.FirstTurnCompleted = true
		return created, nil
	}
	if parseErr != nil {
		created.TurnStatus = "failed"
		return created, nativeErrorf(NativeInvalid, "无法解析 agy 输出：%v", parseErr)
	}
	created.TurnStatus = "failed"
	return created, nativeErrorf(NativeUnknown, "agy 输出缺少完成信号")
}

func (n *agyTargetNative) ReadSession(ctx context.Context, req ReadRequest) (handoffengine.TargetCreation, error) {
	if !sessions.ValidSessionID(req.ThreadID) {
		return handoffengine.TargetCreation{}, fmt.Errorf("无效的 Antigravity 会话 ID：%q", req.ThreadID)
	}
	dbInfo, statErr := os.Lstat(agy.NativeConversationDBPath(req.Home, req.ThreadID))
	if statErr != nil || dbInfo.Mode()&os.ModeSymlink != 0 || !dbInfo.Mode().IsRegular() {
		return handoffengine.TargetCreation{}, fmt.Errorf("找不到目标 Antigravity 会话数据库：%s", req.ThreadID)
	}
	derivedPath, err := agy.WriteDerivedSession(n.cfg.DataDir, req.Home, req.ThreadID, req.CWD, "")
	if err != nil {
		return handoffengine.TargetCreation{}, fmt.Errorf("无法记录目标会话派生记录：%w", err)
	}
	f, err := os.Open(derivedPath)
	if err != nil {
		return handoffengine.TargetCreation{}, fmt.Errorf("无法打开目标会话派生记录：%w", err)
	}
	defer f.Close()

	transcript, err := lineage.ReadTranscript(ctx, f, agy.Transcript{})
	if err != nil {
		return handoffengine.TargetCreation{}, fmt.Errorf("目标会话历史无法解析：%v", err)
	}
	if len(transcript.Lines) == 0 || len(transcript.Heads) == 0 {
		return handoffengine.TargetCreation{}, errors.New("目标会话没有历史")
	}

	nativeKey := sessions.Key(agy.Agent, req.ThreadID)
	return handoffengine.TargetCreation{
		TargetIdentity: handoff.TargetIdentity{
			ThreadID:       req.ThreadID,
			NativeKey:      nativeKey,
			NativePath:     derivedPath,
			HomeID:         req.Home,
			FileInstanceID: nativeKey,
			CWD:            req.CWD,
		},
		Lines:     transcript.Lines,
		Head:      transcript.Heads[len(transcript.Heads)-1],
		Recovered: true,
	}, nil
}

func buildAgyStreamInput(message string) ([]byte, error) {
	var msg struct {
		Event   string `json:"event"`
		Message struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"message"`
	}
	msg.Event = "user"
	msg.Message.Role = "user"
	msg.Message.Content = message
	raw, err := json.Marshal(msg)
	if err != nil {
		return nil, err
	}
	return append(raw, '\n'), nil
}

type agyStreamResult struct {
	conversationID string
	textDeltas     []string
	finalResponse  string
	succeeded      bool
	streamErr      error
}

func (r agyStreamResult) responseBody() string {
	if strings.TrimSpace(r.finalResponse) != "" {
		return r.finalResponse
	}
	return strings.Join(r.textDeltas, "")
}

type agyStreamEvent struct {
	Event          string `json:"event"`
	ConversationID string `json:"conversation_id"`
	StepUpdate     *struct {
		ConversationID string `json:"conversation_id"`
		StepType       string `json:"step_type"`
		State          string `json:"state"`
		TextDelta      string `json:"text_delta"`
	} `json:"step_update"`
	Result *struct {
		ConversationID string `json:"conversation_id"`
		Status         string `json:"status"`
		Response       string `json:"response"`
		Error          string `json:"error"`
	} `json:"result"`
}

func parseAgyStream(raw []byte) (agyStreamResult, error) {
	var res agyStreamResult
	var firstParseErr error
	for _, line := range bytes.Split(raw, []byte("\n")) {
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			continue
		}
		var ev agyStreamEvent
		if err := json.Unmarshal(trimmed, &ev); err != nil {
			if firstParseErr == nil {
				firstParseErr = err
			}
			continue
		}
		if res.conversationID == "" && strings.TrimSpace(ev.ConversationID) != "" {
			res.conversationID = strings.TrimSpace(ev.ConversationID)
		}
		switch ev.Event {
		case "init":
			continue
		case "step_update":
			if ev.StepUpdate != nil {
				if res.conversationID == "" && strings.TrimSpace(ev.StepUpdate.ConversationID) != "" {
					res.conversationID = strings.TrimSpace(ev.StepUpdate.ConversationID)
				}
				if ev.StepUpdate.StepType == "agent_response" && ev.StepUpdate.TextDelta != "" {
					res.textDeltas = append(res.textDeltas, ev.StepUpdate.TextDelta)
				}
			}
		case "result":
			if ev.Result != nil {
				if res.conversationID == "" && strings.TrimSpace(ev.Result.ConversationID) != "" {
					res.conversationID = strings.TrimSpace(ev.Result.ConversationID)
				}
				switch strings.ToUpper(strings.TrimSpace(ev.Result.Status)) {
				case "SUCCESS":
					res.succeeded = true
					res.finalResponse = ev.Result.Response
				case "ERROR":
					msg := strings.TrimSpace(ev.Result.Error)
					if msg == "" {
						msg = "agy 回合返回错误状态"
					}
					res.streamErr = errors.New(msg)
				}
			}
		}
	}
	return res, firstParseErr
}

func copyDirContents(srcRoot, dstRoot string) error {
	if err := os.MkdirAll(dstRoot, 0o700); err != nil {
		return err
	}
	return filepath.WalkDir(srcRoot, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		rel, err := filepath.Rel(srcRoot, p)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		dst := filepath.Join(dstRoot, rel)
		if d.IsDir() {
			return os.MkdirAll(dst, 0o700)
		}
		return copyFile(p, dst)
	})
}

var (
	_ SourceNative = (*agySourceNative)(nil)
	_ TargetNative = (*agyTargetNative)(nil)
)
