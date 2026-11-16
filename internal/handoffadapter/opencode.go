package handoffadapter

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"agentrepo/internal/agents/opencode"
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
	opencodeTargetOutputLimit = int64(4 << 20)
	opencodeTargetTimeout     = 5 * time.Minute
	opencodeExportTimeout     = 30 * time.Second
	opencodeDeleteTimeout     = 5 * time.Second
)

// OpenCodeConfig is the Agent-specific half of the OpenCode adapters.
type OpenCodeConfig struct {
	// DataDir is AgentRepo's data directory: the derived transcript under it is
	// the only file this device has for an OpenCode session, so target binding
	// reports that file's identity.
	DataDir   string
	Bin       string
	Home      string
	Environ   func() []string
	Timeout   time.Duration
	MaxOutput int64
}

// NewOpenCodeSource builds the OpenCode summary adapter around the shared pipeline.
func NewOpenCodeSource(cfg SourceConfig, native OpenCodeConfig) *Source {
	return NewSource(cfg, &opencodeSourceNative{opencodeNative{cfg: withDataDir(native, cfg.DataDir)}})
}

// NewOpenCodeTarget builds the OpenCode target adapter around the shared pipeline.
func NewOpenCodeTarget(cfg TargetConfig, native OpenCodeConfig) *Target {
	return NewTarget(cfg, &opencodeTargetNative{opencodeNative{cfg: withDataDir(native, cfg.DataDir)}})
}

// withDataDir lets the pipeline's device configuration supply the data
// directory, so one descriptor cannot disagree with it.
func withDataDir(native OpenCodeConfig, dataDir string) OpenCodeConfig {
	if native.DataDir == "" {
		native.DataDir = dataDir
	}
	return native
}

type opencodeNative struct {
	cfg OpenCodeConfig
}

func (n *opencodeNative) Agent() string { return opencode.Agent }

func (n *opencodeNative) Home() (string, error) {
	return opencode.State{}.ResolveHome(n.cfg.Home)
}

func (n *opencodeNative) environment() []string {
	if n.cfg.Environ == nil {
		return os.Environ()
	}
	return n.cfg.Environ()
}

func (n *opencodeNative) runner() opencode.ExecRunner {
	return opencode.ExecRunner{
		Bin:     n.cfg.Bin,
		Environ: n.environment,
	}
}

func (n *opencodeNative) timeout() time.Duration {
	if n.cfg.Timeout <= 0 {
		return defaultSummaryTimeout
	}
	return n.cfg.Timeout
}

func (n *opencodeNative) maxOutput() int64 {
	if n.cfg.MaxOutput <= 0 {
		return defaultSummaryMaxOutput
	}
	return n.cfg.MaxOutput
}

func (n *opencodeNative) targetTimeout() time.Duration {
	if n.cfg.Timeout > 0 {
		return n.cfg.Timeout
	}
	return opencodeTargetTimeout
}

func (n *opencodeNative) Probe(ctx context.Context, _ handoff.Record) (NativeProbe, error) {
	home, err := n.Home()
	if err != nil {
		return NativeProbe{}, err
	}
	runner := n.runner()
	verOut, err := runner.Version(ctx, home)
	if err != nil {
		return NativeProbe{}, err
	}
	ver, ok := (opencode.State{}).ParseVersion(verOut)
	if !ok {
		return NativeProbe{}, fmt.Errorf("无法解析 OpenCode CLI 版本 %q", strings.TrimSpace(verOut))
	}
	probe := NativeProbe{AgentVersion: ver.String()}
	if !agentstate.VersionInRange(opencode.State{}, ver) {
		minV, maxV := (opencode.State{}).VersionRange()
		probe.CapabilityErr = nativeErrorf(NativeUnsupported,
			"OpenCode CLI 版本 %s 不在支持范围 %s ≤ 版本 < %s", ver, minV, maxV)
	}
	authOut, authErr := runner.AuthList(ctx, home)
	if authErr != nil {
		probe.AuthDetail = fmt.Sprintf("无法读取 OpenCode 登录状态：%v", authErr)
		return probe, nil
	}
	status, parseErr := (opencode.State{}).ParseAuth(authOut)
	if parseErr != nil {
		probe.AuthDetail = parseErr.Error()
		return probe, nil
	}
	probe.AuthReady = status.Ready
	probe.AuthDetail = status.Detail
	return probe, nil
}

type opencodeSourceNative struct {
	opencodeNative
}

// SharedNativeStore marks OpenCode as using one device-wide store rather than
// an isolated cut restore (ADR-0007 §3, §10).
func (n *opencodeSourceNative) SharedNativeStore() bool { return true }

// SeedHome is a no-op for OpenCode because it runs against the shared store.
func (n *opencodeSourceNative) SeedHome(context.Context, string) error { return nil }

func (n *opencodeSourceNative) UserMessages(home, sessionID string) ([]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), opencodeExportTimeout)
	defer cancel()
	exported, err := opencode.ExportSession(ctx, n.runner(), home, sessionID)
	if err != nil {
		return nil, err
	}
	adapter := opencode.Transcript{}
	messages := make([]string, 0, len(exported.Messages))
	for _, rawMsg := range exported.Messages {
		line, marshalErr := json.Marshal(struct {
			Kind    string          `json:"kind"`
			Message json.RawMessage `json:"message"`
		}{Kind: "message", Message: rawMsg})
		if marshalErr != nil {
			return nil, marshalErr
		}
		decoded, _ := adapter.Decode(line)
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
	return messages, nil
}

func (n *opencodeSourceNative) RunSummaryTurn(ctx context.Context, turn SummaryTurn) (string, error) {
	if !opencode.ValidSessionID(turn.SessionID) {
		return "", nativeErrorf(NativeInvalid, "OpenCode 会话 ID 无效：%q", turn.SessionID)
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

	prompt := summaryPrompt(turn.Skill)
	args := []string{
		"run",
		opencode.CLI.DaemonOptOut,
		"--fork",
		"--archived",
		"--session", turn.SessionID,
		"--format", "json",
		prompt,
	}
	stdout, runErr := n.runner().Run(runCtx, turn.Home, turn.CWD, limit, args...)
	stream, parseErr := parseOpenCodeStream(stdout)

	// Best-effort cleanup of the archived fork; never fail the summary on delete.
	if forkID := stream.firstOtherSession(turn.SessionID); forkID != "" && opencode.ValidSessionID(forkID) {
		delCtx, delCancel := context.WithTimeout(ctx, opencodeDeleteTimeout)
		_ = n.runner().DeleteSession(delCtx, turn.Home, forkID)
		delCancel()
	}

	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if errors.Is(runErr, context.DeadlineExceeded) {
		return "", nativeErrorf(NativeTimeout, "%v", runErr)
	}
	if errors.Is(runErr, opencode.ErrOutputLimit) {
		return "", nativeErrorf(NativeOutputLimit, "超过 %d 字节", limit)
	}
	if errors.Is(runErr, opencode.ErrUnavailable) {
		return "", nativeError(NativeUnavailable, runErr)
	}
	if runErr != nil {
		return "", nativeErrorf(NativeInvalid, "opencode 摘要执行失败：%v", runErr)
	}
	if parseErr != nil {
		return "", nativeErrorf(NativeInvalid, "无法解析 opencode 摘要流：%v", parseErr)
	}
	if stream.streamErr != nil {
		return "", nativeErrorf(NativeInvalid, "opencode 摘要回合失败：%v", stream.streamErr)
	}
	return stream.assistantBody(), nil
}

type opencodeTargetNative struct {
	opencodeNative
}

// PathlessRetry reports that a receipt is reusable by its pre-assigned ID.
func (*opencodeTargetNative) PathlessRetry() bool { return true }

func (n *opencodeTargetNative) CreateSession(ctx context.Context, req CreateRequest) (CreatedSession, error) {
	sessionID, err := newOpenCodeSessionID()
	if err != nil {
		return CreatedSession{}, &NativeError{
			Kind:  NativeUnknown,
			Proof: handoff.TargetCreateProofNotStarted,
			Err:   err,
		}
	}
	runCtx, cancel := context.WithTimeout(ctx, n.targetTimeout())
	defer cancel()

	args := []string{
		"run",
		opencode.CLI.DaemonOptOut,
		"--session", sessionID,
		"--format", "json",
		req.Message,
	}
	stdout, runErr := n.runner().Run(runCtx, req.Home, req.CWD, opencodeTargetOutputLimit, args...)
	if ctx.Err() != nil {
		return CreatedSession{}, ctx.Err()
	}
	if errors.Is(runErr, opencode.ErrUnavailable) {
		return CreatedSession{}, &NativeError{
			Kind:  NativeUnavailable,
			Proof: handoff.TargetCreateProofNotStarted,
			Err:   runErr,
		}
	}

	stream, parseErr := parseOpenCodeStream(stdout)
	created := CreatedSession{
		ThreadID:  sessionID,
		CWD:       req.CWD,
		Recovered: stream.sawSession,
	}
	// The receipt stays pathless: this store has no file per session and the
	// pre-assigned ID makes a retry idempotent (PathlessRetry). Recording the
	// derived path here would cost an extra CLI export per creation.

	if errors.Is(runErr, context.DeadlineExceeded) {
		created.TurnStatus = "timeout"
		return created, nativeErrorf(NativeTimeout, "opencode 创建目标会话超时：%v", runErr)
	}
	if errors.Is(runErr, opencode.ErrOutputLimit) {
		created.TurnStatus = "failed"
		return created, nativeErrorf(NativeOutputLimit, "opencode 输出超过 %d 字节", opencodeTargetOutputLimit)
	}
	if runErr != nil {
		created.TurnStatus = "failed"
		return created, nativeErrorf(NativeInvalid, "opencode 创建会话失败：%v", runErr)
	}
	if stream.streamErr != nil {
		created.TurnStatus = "failed"
		return created, nativeErrorf(NativeInvalid, "opencode 创建会话失败：%v", stream.streamErr)
	}
	if stream.idleSucceeded || strings.TrimSpace(stream.assistantBody()) != "" {
		created.TurnStatus = "completed"
		created.FirstTurnCompleted = true
		created.Recovered = true
		return created, nil
	}
	if parseErr != nil {
		created.TurnStatus = "failed"
		return created, nativeErrorf(NativeInvalid, "无法解析 opencode 输出：%v", parseErr)
	}
	created.TurnStatus = "failed"
	return created, nativeErrorf(NativeUnknown, "opencode 输出缺少完成信号或助手回复")
}

func (n *opencodeTargetNative) ReadSession(ctx context.Context, req ReadRequest) (handoffengine.TargetCreation, error) {
	if !opencode.ValidSessionID(req.ThreadID) {
		return handoffengine.TargetCreation{}, fmt.Errorf("无效的 OpenCode 会话 ID：%q", req.ThreadID)
	}
	exported, err := opencode.ExportSession(ctx, n.runner(), req.Home, req.ThreadID)
	if err != nil {
		return handoffengine.TargetCreation{}, fmt.Errorf("无法导出目标原生会话：%w", err)
	}
	if exported.Info.ID != req.ThreadID {
		return handoffengine.TargetCreation{}, errors.New("目标原生会话身份与返回的会话 ID 不一致")
	}
	if req.CWD != "" && exported.Info.Location.Directory != "" &&
		!pathidentity.SameNative(req.CWD, exported.Info.Location.Directory) {
		return handoffengine.TargetCreation{}, errors.New("目标会话工作目录与预期不一致")
	}
	if len(exported.Messages) == 0 {
		return handoffengine.TargetCreation{}, errors.New("目标会话没有历史")
	}

	buf, err := encodeOpenCodeTranscript(exported)
	if err != nil {
		return handoffengine.TargetCreation{}, fmt.Errorf("无法编码目标会话历史：%w", err)
	}
	transcript, err := lineage.ReadTranscript(ctx, &buf, opencode.Transcript{})
	if err != nil {
		return handoffengine.TargetCreation{}, fmt.Errorf("目标会话历史无法解析：%v", err)
	}
	if len(transcript.Lines) == 0 || len(transcript.Heads) == 0 {
		return handoffengine.TargetCreation{}, errors.New("目标会话没有历史")
	}

	nativeKey := sessions.Key(opencode.Agent, req.ThreadID)
	// OpenCode has no native file. The derived transcript is the only file this
	// device has for the session, and the Runner's own scans compute the copy
	// identity from it, so the binding must report the same file identity.
	// The derived transcript is the only file this device has for the session,
	// and the Runner's scans compute the copy identity from it. Build it from
	// the export above instead of issuing a second export.
	nativePath, err := opencode.WriteDerivedFromExport(n.cfg.DataDir, req.Home, exported)
	if err != nil {
		return handoffengine.TargetCreation{}, fmt.Errorf("无法记录目标会话派生记录：%w", err)
	}
	instance, err := fileidentity.ID(nativePath)
	if err != nil || instance == "" {
		return handoffengine.TargetCreation{}, fmt.Errorf("无法读取目标会话派生记录的身份：%v", err)
	}

	return handoffengine.TargetCreation{
		TargetIdentity: handoff.TargetIdentity{
			ThreadID:       req.ThreadID,
			NativeKey:      nativeKey,
			NativePath:     nativePath,
			HomeID:         req.Home,
			FileInstanceID: instance,
			CWD:            req.CWD,
		},
		Lines:     transcript.Lines,
		Head:      transcript.Heads[len(transcript.Heads)-1],
		Recovered: true,
	}, nil
}

func encodeOpenCodeTranscript(exported opencode.ExportData) (bytes.Buffer, error) {
	var buf bytes.Buffer
	metaLine, err := json.Marshal(struct {
		Kind      string  `json:"kind"`
		ID        string  `json:"id"`
		Directory string  `json:"directory"`
		Title     string  `json:"title,omitempty"`
		ParentID  string  `json:"parentID,omitempty"`
		Created   float64 `json:"created,omitempty"`
	}{
		Kind:      "meta",
		ID:        exported.Info.ID,
		Directory: filepath.FromSlash(exported.Info.Location.Directory),
		Title:     exported.Info.Title,
		ParentID:  exported.Info.ParentID,
		Created:   exported.Info.Time.Created,
	})
	if err != nil {
		return buf, err
	}
	buf.Write(metaLine)
	buf.WriteByte('\n')

	for _, rawMsg := range exported.Messages {
		var compact bytes.Buffer
		if err := json.Compact(&compact, rawMsg); err != nil {
			return buf, err
		}
		line, err := json.Marshal(struct {
			Kind    string          `json:"kind"`
			Message json.RawMessage `json:"message"`
		}{
			Kind:    "message",
			Message: json.RawMessage(compact.Bytes()),
		})
		if err != nil {
			return buf, err
		}
		buf.Write(line)
		buf.WriteByte('\n')
	}
	return buf, nil
}

func newOpenCodeSessionID() (string, error) {
	var raw [10]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("无法生成 OpenCode 会话 ID：%w", err)
	}
	id := "ses_" + hex.EncodeToString(raw[:])
	if !opencode.ValidSessionID(id) {
		return "", fmt.Errorf("生成的 OpenCode 会话 ID 无效：%q", id)
	}
	return id, nil
}

type openCodeStreamResult struct {
	sessionIDs    []string
	sawSession    bool
	textParts     []string
	idleSucceeded bool
	streamErr     error
}

func (r openCodeStreamResult) firstOtherSession(parentID string) string {
	for _, id := range r.sessionIDs {
		if id != "" && id != parentID {
			return id
		}
	}
	return ""
}

func (r openCodeStreamResult) assistantBody() string {
	var b strings.Builder
	for _, part := range r.textParts {
		if part == "" {
			continue
		}
		if b.Len() > 0 && !strings.HasSuffix(b.String(), "\n") && !strings.HasPrefix(part, "\n") {
			b.WriteByte('\n')
		}
		b.WriteString(part)
	}
	return b.String()
}

type openCodeStreamEvent struct {
	Type      string          `json:"type"`
	SessionID string          `json:"sessionID"`
	Outcome   string          `json:"outcome"`
	Text      string          `json:"text"`
	Message   string          `json:"message"`
	Error     json.RawMessage `json:"error"`
	Part      *struct {
		Type      string `json:"type"`
		Text      string `json:"text"`
		SessionID string `json:"sessionID"`
		Outcome   string `json:"outcome"`
		Role      string `json:"role"`
	} `json:"part"`
}

func parseOpenCodeStream(raw []byte) (openCodeStreamResult, error) {
	var res openCodeStreamResult
	var firstParseErr error
	seenSession := map[string]bool{}

	for _, line := range bytes.Split(raw, []byte("\n")) {
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			continue
		}
		var ev openCodeStreamEvent
		if err := json.Unmarshal(trimmed, &ev); err != nil {
			if firstParseErr == nil {
				firstParseErr = err
			}
			continue
		}
		sid := strings.TrimSpace(ev.SessionID)
		if sid == "" && ev.Part != nil {
			sid = strings.TrimSpace(ev.Part.SessionID)
		}
		if sid != "" {
			res.sawSession = true
			if !seenSession[sid] {
				seenSession[sid] = true
				res.sessionIDs = append(res.sessionIDs, sid)
			}
		}

		switch ev.Type {
		case "tool_use", "tool", "reasoning", "step_start", "step_finish", "user":
			continue
		case "idle":
			outcome := strings.TrimSpace(ev.Outcome)
			if outcome == "" && ev.Part != nil {
				outcome = strings.TrimSpace(ev.Part.Outcome)
			}
			if outcome == "" || outcome == "succeeded" {
				res.idleSucceeded = true
			} else if res.streamErr == nil {
				res.streamErr = fmt.Errorf("回合未成功结束：%s", outcome)
			}
		case "error":
			if res.streamErr == nil {
				msg := extractStreamError(ev)
				if msg == "" {
					msg = "未知流错误"
				}
				res.streamErr = errors.New(msg)
			}
		case "text", "assistant":
			if ev.Part != nil {
				if ev.Part.Type == "tool" || ev.Part.Type == "reasoning" {
					continue
				}
				if ev.Part.Role != "" && ev.Part.Role != "assistant" {
					continue
				}
				if ev.Part.Text != "" {
					res.textParts = append(res.textParts, ev.Part.Text)
					continue
				}
			}
			if ev.Text != "" {
				res.textParts = append(res.textParts, ev.Text)
			}
		}
	}
	return res, firstParseErr
}

func extractStreamError(ev openCodeStreamEvent) string {
	if len(ev.Error) > 0 && string(ev.Error) != "null" {
		var str string
		if json.Unmarshal(ev.Error, &str) == nil && strings.TrimSpace(str) != "" {
			return strings.TrimSpace(str)
		}
		var obj struct {
			Message string `json:"message"`
			Name    string `json:"name"`
			Data    struct {
				Message string `json:"message"`
			} `json:"data"`
		}
		if json.Unmarshal(ev.Error, &obj) == nil {
			for _, candidate := range []string{obj.Message, obj.Data.Message, obj.Name} {
				if strings.TrimSpace(candidate) != "" {
					return strings.TrimSpace(candidate)
				}
			}
		}
	}
	if strings.TrimSpace(ev.Message) != "" {
		return strings.TrimSpace(ev.Message)
	}
	if ev.Part != nil && strings.TrimSpace(ev.Part.Text) != "" {
		return strings.TrimSpace(ev.Part.Text)
	}
	return ""
}

var (
	_ SourceNative           = (*opencodeSourceNative)(nil)
	_ SourceNativeWithoutCut = (*opencodeSourceNative)(nil)
	_ TargetNative           = (*opencodeTargetNative)(nil)
)
