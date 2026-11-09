package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"agentrepo/internal/agents/codex"
	"agentrepo/internal/agents/codex/appserver"
	"agentrepo/internal/agentstate"
	"agentrepo/internal/handoff"
	"agentrepo/internal/handoffengine"
	"agentrepo/internal/platform/fileidentity"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
	"agentrepo/internal/sessions/redact"
)

// handoffTargetCodex is the app-server surface target preflight and creation
// need. Probe verifies the installed CLI version and protocol before any stop;
// Create is the irreversible target-session creation.
type handoffTargetCodex interface {
	Probe(ctx context.Context, cwd string) (appserver.Capabilities, error)
	Create(ctx context.Context, req appserver.CreateRequest) (appserver.CreateResult, error)
}

// codexTargetCreator creates a Codex target session through the app-server and
// reads its native transcript. When the handoff already recorded a thread (a
// previous bind failed), it reads that same thread instead of creating a second
// session.
type codexTargetCreator struct {
	dataDir     string
	codexBin    string
	codexHome   string
	engine      *agentstate.Engine
	token       func() (string, bool)
	summary     func(ctx context.Context, token, id string) (handoff.SummaryContent, error)
	newCodex    func() (handoffTargetCodex, error)
	probeTarget func(ctx context.Context, agent, bin, home string) (agentstate.Target, error)
}

func (c *codexTargetCreator) Agent() string { return codex.CodexAgent }

// Probe verifies the target Agent is installed and logged in, and that its
// app-server protocol supports creation. The workspace comparison stays in the
// shared target preflight.
func (c *codexTargetCreator) Probe(ctx context.Context, task handoffengine.Task) handoffengine.PreflightOutcome {
	record := task.Handoff
	probe := c.probeTarget
	if probe == nil {
		probe = c.stateEngine().ProbeTargetFor
	}
	target, err := probe(ctx, codex.CodexAgent, c.codexBin, c.codexHome)
	if err != nil {
		return failedPreflight("无法读取目标 Codex 状态：" + err.Error())
	}
	if target.AgentVersion == "" {
		return failedPreflight("目标 Agent 未安装或版本不可读")
	}
	if !target.AuthReady {
		message := strings.TrimSpace(target.AuthDetail)
		if message == "" {
			message = "目标 Agent 未登录"
		}
		return failedPreflight(message)
	}
	client, err := c.codexClient()
	if err != nil {
		return failedPreflight("无法启动 Codex app-server 能力探测：" + err.Error())
	}
	if _, err := client.Probe(ctx, record.TargetCwd); err != nil {
		return failedPreflight("目标 Codex 版本或 app-server 协议不受支持：" + err.Error())
	}
	return handoffengine.PreflightOutcome{Passed: true}
}

// Create creates the Codex target session and reads its native transcript.
func (c *codexTargetCreator) Create(ctx context.Context, task handoffengine.Task) (handoffengine.TargetCreation, error) {
	record := task.Handoff
	token, ok := c.tokenValue()
	if !ok {
		return handoffengine.TargetCreation{}, handoffengine.ErrNotReady
	}
	// The Hub only learns the thread after target_report. If a previous attempt
	// created the thread but the report was lost, resume the local receipt
	// rather than creating a second native session. Check it before any
	// download or home lookup so a later failure cannot fall through to
	// creation.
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
	home, homeErr := canonicalCodexHome(c.codexHome)
	if homeErr != nil {
		homeErr = fmt.Errorf("无法确定 Codex home：%v", homeErr)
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
		creation.Recovered = true
		return creation, nil
	}
	if record.TargetThreadID != "" {
		creation, err := c.readTargetTranscript(ctx, record.TargetThreadID, record.TargetNativePath, record.TargetCwd, message, home)
		if err != nil {
			return handoffengine.TargetCreation{}, targetBindError(record.TargetThreadID, record.TargetNativePath, err)
		}
		return creation, nil
	}
	client, err := c.codexClient()
	if err != nil {
		return handoffengine.TargetCreation{}, fmt.Errorf("%w：%v", handoffengine.ErrTargetUnavailable, err)
	}
	result, err := client.Create(ctx, appserver.CreateRequest{CWD: record.TargetCwd, Message: message})
	receiptResult := result
	if receiptResult.ThreadID == "" {
		var createErr *appserver.CreateError
		if errors.As(err, &createErr) {
			receiptResult.ThreadID = createErr.ThreadID
		}
	}
	if receiptResult.ThreadID != "" {
		// Persist before the report. If the report is lost, the next poll must
		// resume this thread, not create another one.
		if saveErr := saveTargetReceipt(c.dataDir, record, receiptResult); saveErr != nil {
			return handoffengine.TargetCreation{}, targetBindError(receiptResult.ThreadID, receiptResult.NativePath,
				fmt.Errorf("无法本地记录目标会话身份：%w", saveErr))
		}
	}
	if err != nil {
		return handoffengine.TargetCreation{}, mapTargetCreateError(result, err)
	}
	if result.ThreadID == "" || result.NativePath == "" || !result.Recovered {
		if result.ThreadID != "" {
			return handoffengine.TargetCreation{}, targetBindError(result.ThreadID, result.NativePath,
				fmt.Errorf("%w：目标会话未证明可恢复，拒绝上报绑定", handoffengine.ErrTargetBindFailed))
		}
		return handoffengine.TargetCreation{}, &handoffengine.TargetCreateError{
			Proof: handoff.TargetCreateProofUnknown,
			Err:   errors.New("目标会话未证明可恢复，且没有可复用的线程身份"),
		}
	}
	creation, err := c.readTargetTranscript(ctx, result.ThreadID, result.NativePath, record.TargetCwd, message, home)
	if err != nil {
		return handoffengine.TargetCreation{}, targetBindError(result.ThreadID, result.NativePath, err)
	}
	// Record how the read-only first turn actually ended. A timeout or failed
	// turn is still recoverable when the injected message is durable, which is
	// why Recovered and TurnStatus are evidence rather than pass/fail flags.
	creation.TurnStatus = result.TurnStatus
	creation.FirstTurnCompleted = result.FirstTurnCompleted
	creation.Recovered = result.Recovered
	return creation, nil
}

func (c *codexTargetCreator) tokenValue() (string, bool) {
	if c.token == nil {
		return "", false
	}
	return c.token()
}

func (c *codexTargetCreator) stateEngine() *agentstate.Engine {
	return c.engine
}

func (c *codexTargetCreator) summaryContent(ctx context.Context, token, id string) (handoff.SummaryContent, error) {
	if c.summary != nil {
		return c.summary(ctx, token, id)
	}
	return handoff.SummaryContent{}, errors.New("摘要下载端口未配置")
}

func (c *codexTargetCreator) codexClient() (handoffTargetCodex, error) {
	if c.newCodex != nil {
		return c.newCodex()
	}
	return appserver.New(appserver.Config{Binary: c.codexBin, Home: c.codexHome, Env: os.Environ()})
}

// readTargetTranscript parses the new native session with the Codex adapter and
// returns the redacted platform lines the Hub imports.
func (c *codexTargetCreator) readTargetTranscript(ctx context.Context, threadID, nativePath, cwd, message, home string) (handoffengine.TargetCreation, error) {
	path, err := filepath.Abs(nativePath)
	if err != nil {
		return handoffengine.TargetCreation{}, fmt.Errorf("%w：原生会话路径无效：%v", handoffengine.ErrTargetBindFailed, err)
	}
	file, err := os.Open(path)
	if err != nil {
		return handoffengine.TargetCreation{}, fmt.Errorf("%w：无法读取目标原生会话：%v", handoffengine.ErrTargetBindFailed, err)
	}
	defer file.Close()
	transcript, err := lineage.ReadTranscript(ctx, file, codex.Transcript{})
	if err != nil {
		return handoffengine.TargetCreation{}, fmt.Errorf("%w：目标会话历史无法解析：%v", handoffengine.ErrTargetBindFailed, err)
	}
	if len(transcript.Lines) == 0 || len(transcript.Heads) == 0 {
		return handoffengine.TargetCreation{}, fmt.Errorf("%w：目标会话没有历史", handoffengine.ErrTargetBindFailed)
	}
	instance, err := fileidentity.ID(path)
	if err != nil {
		return handoffengine.TargetCreation{}, fmt.Errorf("%w：无法读取目标文件实例：%v", handoffengine.ErrTargetBindFailed, err)
	}
	// Discovery keys the copy by the native session id in session_meta. Use
	// that id when it is readable so the bound copy is matched rather than
	// imported a second time.
	nativeID := threadID
	if stat, statErr := file.Stat(); statErr == nil {
		if info, _, inspectErr := (codex.Transcript{}).Inspect(path, stat.Size()); inspectErr == nil && info.ID != "" {
			nativeID = info.ID
		}
	}
	// The app-server proves this on create, but a retried bind reads an existing
	// thread without it. Derive the first user message from the same transcript
	// the Hub will import so a thread without the injection can never be bound.
	first, ok := handoff.FirstUserMessage(transcript.Lines)
	if !ok || first != redact.Text(message) {
		return handoffengine.TargetCreation{}, errors.New("目标会话首条用户消息不是注入消息")
	}
	return handoffengine.TargetCreation{
		TargetIdentity: handoff.TargetIdentity{
			ThreadID:       threadID,
			NativeKey:      sessions.Key(codex.CodexAgent, nativeID),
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

// mapTargetCreateError turns an app-server creation error into the proof the
// Hub needs. A returned thread identity always means the thread exists; only a
// failure before thread/start is telemetry-free enough to prove nothing
// started, and a thread/start error without an identity is unknown because the
// server may have created the thread before the response was lost.
func mapTargetCreateError(result appserver.CreateResult, err error) error {
	threadID := result.ThreadID
	nativePath := result.NativePath
	var createErr *appserver.CreateError
	if errors.As(err, &createErr) {
		if createErr.ThreadID != "" {
			threadID = createErr.ThreadID
		}
		if threadID != "" {
			return targetBindError(threadID, nativePath, err)
		}
		proof := handoff.TargetCreateProofUnknown
		switch createErr.Phase {
		case "validate", "start", "initialize":
			proof = handoff.TargetCreateProofNotStarted
		}
		if errors.Is(err, appserver.ErrUnsupported) || errors.Is(err, appserver.ErrStart) {
			return &handoffengine.TargetCreateError{
				Proof: proof,
				Err:   fmt.Errorf("%w：%v", handoffengine.ErrTargetUnavailable, err),
			}
		}
		return &handoffengine.TargetCreateError{Proof: proof, Err: err}
	}
	if errors.Is(err, appserver.ErrUnsupported) || errors.Is(err, appserver.ErrStart) {
		return &handoffengine.TargetCreateError{
			Proof: handoff.TargetCreateProofNotStarted,
			Err:   fmt.Errorf("%w：%v", handoffengine.ErrTargetUnavailable, err),
		}
	}
	return &handoffengine.TargetCreateError{Proof: handoff.TargetCreateProofUnknown, Err: err}
}

func targetBindError(threadID, nativePath string, err error) error {
	return &handoffengine.TargetCreateError{
		Proof:          handoff.TargetCreateProofThreadExists,
		TargetIdentity: handoff.TargetIdentity{ThreadID: threadID, NativePath: nativePath},
		Err:            err,
	}
}

// recoverableTargetError preserves a known thread identity on a failure that
// happened before the transcript could be read. It maps to target_create_failed
// with proof thread_exists, so the Hub records the identity and a retry binds
// the same session instead of creating another one. The cause must not wrap
// ErrTargetUnavailable: an unavailable report may not carry a thread identity.
func recoverableTargetError(threadID, nativePath, cwd string, err error) error {
	if threadID == "" {
		return err
	}
	return &handoffengine.TargetCreateError{
		Proof: handoff.TargetCreateProofThreadExists,
		TargetIdentity: handoff.TargetIdentity{
			ThreadID:   threadID,
			NativePath: nativePath,
			CWD:        cwd,
		},
		Err: err,
	}
}

// canonicalCodexHome resolves the device's native Codex home once, so preflight
// and creation agree on the HomeID recorded in the target identity.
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
