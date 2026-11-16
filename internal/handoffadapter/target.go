package handoffadapter

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"agentrepo/internal/handoff"
	"agentrepo/internal/handoffengine"
	"agentrepo/internal/sessions/redact"
)

// TargetConfig supplies the target-creation pipeline's capabilities.
type TargetConfig struct {
	DeviceConfig
	Download func(ctx context.Context, token, id string) (handoff.SummaryContent, error)
}

// Target is the shared target-creation pipeline for one Agent.
type Target struct {
	cfg      TargetConfig
	native   TargetNative
	receipts ReceiptStore
}

// NewTarget builds the target pipeline around one native adapter.
func NewTarget(cfg TargetConfig, native TargetNative) *Target {
	return &Target{cfg: cfg, native: native, receipts: ReceiptStore{DataDir: cfg.DataDir}}
}

// Agent names the target Agent this pipeline creates.
func (t *Target) Agent() string { return t.native.Agent() }

// Probe verifies the target device's native capability before the source is
// stopped. The native adapter reports facts; this pipeline owns the decision.
func (t *Target) Probe(ctx context.Context, task handoffengine.Task) handoffengine.PreflightOutcome {
	probe, err := t.native.Probe(ctx, task.Handoff)
	if err != nil {
		return failedPreflight("无法读取目标设备 " + t.cfg.Display + " 状态：" + err.Error())
	}
	if probe.AgentVersion == "" {
		return failedPreflight("目标设备未安装 " + t.cfg.Display + " 或版本不可读")
	}
	if !probe.AuthReady {
		message := strings.TrimSpace(probe.AuthDetail)
		if message == "" {
			message = "目标设备 " + t.cfg.Display + " 未登录"
		}
		return failedPreflight(message)
	}
	if probe.CapabilityErr != nil {
		return failedPreflight("目标设备 " + t.cfg.Display + " 版本或协议不受支持：" + probe.CapabilityErr.Error())
	}
	return handoffengine.PreflightOutcome{Passed: true}
}

// CreateTarget creates or resumes the target Agent's native session. The local
// receipt is checked before any download or home lookup: it is the only proof
// that a previous attempt already created a session when the Hub report was
// lost, so a later failure must never fall through to creation.
func (t *Target) CreateTarget(ctx context.Context, task handoffengine.Task) (handoffengine.TargetCreation, error) {
	record := task.Handoff
	token, ok := t.tokenValue()
	if !ok {
		return handoffengine.TargetCreation{}, handoffengine.ErrNotReady
	}
	var receipt *Receipt
	if record.TargetThreadID == "" {
		loaded, found, err := t.receipts.Load(record)
		if err != nil {
			return handoffengine.TargetCreation{}, &handoffengine.TargetCreateError{
				Proof: handoff.TargetCreateProofUnknown,
				Err:   err,
			}
		}
		if found {
			pathless, _ := t.native.(TargetNativePathlessRetry)
			if loaded.NativePath == "" && (pathless == nil || !pathless.PathlessRetry()) {
				return handoffengine.TargetCreation{}, targetBindError(loaded.ThreadID, "",
					errors.New("本地目标会话记录缺少原生路径，拒绝重新创建"))
			}
			receipt = loaded
		}
	}
	home, homeErr := t.native.Home()
	if homeErr != nil {
		homeErr = fmt.Errorf("无法确定 %s home：%v", t.cfg.Display, homeErr)
	}
	content, summaryErr := t.summaryContent(ctx, token, record.ID)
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
		creation, readErr := t.readTarget(ctx, ReadRequest{
			ThreadID: receipt.ThreadID, NativePath: receipt.NativePath,
			CWD: cwd, InjectedMessage: message, Home: home,
		})
		if readErr != nil {
			return handoffengine.TargetCreation{}, targetBindError(receipt.ThreadID, receipt.NativePath, readErr)
		}
		creation.TurnStatus = receipt.TurnStatus
		creation.FirstTurnCompleted = receipt.FirstTurnCompleted
		creation.Recovered = true
		return creation, nil
	}
	if record.TargetThreadID != "" {
		creation, err := t.readTarget(ctx, ReadRequest{
			ThreadID: record.TargetThreadID, NativePath: record.TargetNativePath,
			CWD: record.TargetCwd, InjectedMessage: message, Home: home,
		})
		if err != nil {
			return handoffengine.TargetCreation{}, targetBindError(record.TargetThreadID, record.TargetNativePath, err)
		}
		return creation, nil
	}

	created, createErr := t.native.CreateSession(ctx, CreateRequest{Home: home, CWD: record.TargetCwd, Message: message})
	if created.ThreadID != "" {
		// Persist before the report. If the report is lost, the next poll must
		// resume this session, not create another one.
		if saveErr := t.receipts.Save(record, created); saveErr != nil {
			return handoffengine.TargetCreation{}, targetBindError(created.ThreadID, created.NativePath,
				fmt.Errorf("无法本地记录目标会话身份：%w", saveErr))
		}
		if !created.Recovered {
			return handoffengine.TargetCreation{}, targetBindError(created.ThreadID, created.NativePath,
				fmt.Errorf("%w：目标会话未证明可恢复，拒绝上报绑定", handoffengine.ErrTargetBindFailed))
		}
		creation, readErr := t.readTarget(ctx, ReadRequest{
			ThreadID: created.ThreadID, NativePath: created.NativePath,
			CWD: record.TargetCwd, InjectedMessage: message, Home: home,
		})
		if readErr != nil {
			return handoffengine.TargetCreation{}, targetBindError(created.ThreadID, created.NativePath, readErr)
		}
		creation.TurnStatus = created.TurnStatus
		creation.FirstTurnCompleted = created.FirstTurnCompleted
		creation.Recovered = true
		if createErr != nil && creation.TurnStatus == "" {
			creation.TurnStatus = "failed"
		}
		return creation, nil
	}
	if createErr != nil {
		return handoffengine.TargetCreation{}, mapNativeTargetError(createErr)
	}
	return handoffengine.TargetCreation{}, &handoffengine.TargetCreateError{
		Proof: handoff.TargetCreateProofUnknown,
		Err:   errors.New("目标会话未证明可恢复，且没有可复用的线程身份"),
	}
}

func (t *Target) tokenValue() (string, bool) {
	if t.cfg.Token == nil {
		return "", false
	}
	return t.cfg.Token()
}

func (t *Target) summaryContent(ctx context.Context, token, id string) (handoff.SummaryContent, error) {
	if t.cfg.Download == nil {
		return handoff.SummaryContent{}, errors.New("摘要下载端口未配置")
	}
	return t.cfg.Download(ctx, token, id)
}

// readTarget reads one existing session and proves the injection really is the
// first genuine user message, using the same redacted lines the Hub imports.
func (t *Target) readTarget(ctx context.Context, req ReadRequest) (handoffengine.TargetCreation, error) {
	creation, err := t.native.ReadSession(ctx, req)
	if err != nil {
		return handoffengine.TargetCreation{}, fmt.Errorf("%w：%v", handoffengine.ErrTargetBindFailed, err)
	}
	if len(creation.Lines) == 0 || !creation.Head.Valid() {
		return handoffengine.TargetCreation{}, fmt.Errorf("%w：目标会话没有历史", handoffengine.ErrTargetBindFailed)
	}
	first, ok := handoff.FirstUserMessage(creation.Lines)
	if !ok || first != redact.Text(req.InjectedMessage) {
		return handoffengine.TargetCreation{}, errors.New("目标会话首条用户消息不是注入消息")
	}
	creation.InjectedMessage = req.InjectedMessage
	creation.Recovered = true
	return creation, nil
}

// mapNativeTargetError turns a classified native failure into the proof the
// Hub needs. A native adapter that already has a thread returns it through
// CreatedSession instead of this path.
func mapNativeTargetError(err error) error {
	proof := handoff.TargetCreateProofUnknown
	var native *NativeError
	if errors.As(err, &native) && native.Proof != "" {
		proof = native.Proof
	}
	kind, _ := nativeKind(err)
	switch kind {
	case NativeUnavailable, NativeUnsupported:
		return &handoffengine.TargetCreateError{
			Proof: proof,
			Err:   fmt.Errorf("%w：%v", handoffengine.ErrTargetUnavailable, err),
		}
	default:
		return &handoffengine.TargetCreateError{Proof: proof, Err: err}
	}
}

func targetBindError(threadID, nativePath string, err error) error {
	return &handoffengine.TargetCreateError{
		Proof:          handoff.TargetCreateProofThreadExists,
		TargetIdentity: handoff.TargetIdentity{ThreadID: threadID, NativePath: nativePath},
		Err:            err,
	}
}

// recoverableTargetError preserves a known thread identity on a failure that
// happened before the transcript could be read. It maps to
// target_create_failed with proof thread_exists, so the Hub records the
// identity and a retry binds the same session instead of creating another one.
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
