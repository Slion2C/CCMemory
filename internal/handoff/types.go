package handoff

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Status is one stage of a cross-agent handoff. The lifecycle is linear until
// summary_ready, where an administrator confirms, regenerates or cancels.
type Status string

const (
	// StatusRequested is a persisted request waiting for preflight.
	StatusRequested Status = "requested"
	// StatusPreflighting checks both devices and workspaces before stopping.
	StatusPreflighting Status = "preflighting"
	// StatusStopping waits for the stop proof, final history head and snapshot.
	StatusStopping Status = "stopping"
	// StatusSummarizing runs the source agent on the fixed cut.
	StatusSummarizing Status = "summarizing"
	// StatusSummaryReady waits for the administrator to confirm the summary.
	StatusSummaryReady Status = "summary_ready"
	// StatusTargetCreating creates and verifies the target session.
	StatusTargetCreating Status = "target_creating"
	// StatusReady means the target session exists and can be resumed.
	StatusReady Status = "ready"
	// StatusFailed stopped at a stage and may be retried by failure code.
	StatusFailed Status = "failed"
	// StatusCancelled was cancelled before target creation.
	StatusCancelled Status = "cancelled"
)

// Valid reports whether s is one of the fixed states.
func (s Status) Valid() bool {
	switch s {
	case StatusRequested, StatusPreflighting, StatusStopping, StatusSummarizing,
		StatusSummaryReady, StatusTargetCreating, StatusReady, StatusFailed, StatusCancelled:
		return true
	default:
		return false
	}
}

// Active reports whether s is an in-progress state. Active handoffs are unique
// per source lineage; failed, cancelled and ready are not active.
func (s Status) Active() bool {
	switch s {
	case StatusRequested, StatusPreflighting, StatusStopping, StatusSummarizing,
		StatusSummaryReady, StatusTargetCreating:
		return true
	default:
		return false
	}
}

// FailureCode is the fixed reason a handoff failed.
type FailureCode string

const (
	FailurePreflightFailed    FailureCode = "preflight_failed"
	FailureStopFailed         FailureCode = "stop_failed"
	FailureSummarizeTimeout   FailureCode = "summarize_timeout"
	FailureSummarizeInvalid   FailureCode = "summarize_invalid"
	FailureTargetUnavailable  FailureCode = "target_unavailable"
	FailureTargetCreateFailed FailureCode = "target_create_failed"
	FailureTargetBindFailed   FailureCode = "target_bind_failed"
)

// FailureInfo is the operator-facing meaning of one failure code.
type FailureInfo struct {
	Code      FailureCode
	Message   string
	Retryable bool
}

var failureInfo = map[FailureCode]FailureInfo{
	FailurePreflightFailed: {
		Code:      FailurePreflightFailed,
		Message:   "预检未通过：源或目标设备、工作区或目标 Agent 不满足交接条件",
		Retryable: true,
	},
	FailureStopFailed: {
		Code:      FailureStopFailed,
		Message:   "停止证明不完整或源设备异常，源会话可能仍处于锁定状态",
		Retryable: true,
	},
	FailureSummarizeTimeout: {
		Code:      FailureSummarizeTimeout,
		Message:   "摘要运行超时",
		Retryable: true,
	},
	FailureSummarizeInvalid: {
		Code:      FailureSummarizeInvalid,
		Message:   "摘要无输出或不符合六段结构",
		Retryable: true,
	},
	FailureTargetUnavailable: {
		Code:      FailureTargetUnavailable,
		Message:   "创建目标会话时目标设备或目标 Agent 不可用",
		Retryable: true,
	},
	FailureTargetCreateFailed: {
		Code:      FailureTargetCreateFailed,
		Message:   "目标会话创建或可恢复性验证失败；仅在证明未启动进程时可重试",
		Retryable: true,
	},
	FailureTargetBindFailed: {
		Code:      FailureTargetBindFailed,
		Message:   "目标原生会话已创建，但副本绑定或历史导入失败",
		Retryable: true,
	},
}

// Describe returns the readable reason and retry marker for code.
func (c FailureCode) Describe() (FailureInfo, bool) {
	info, ok := failureInfo[c]
	return info, ok
}

// Retryable reports whether the code has a defined retry path.
func (c FailureCode) Retryable() bool {
	info, ok := failureInfo[c]
	return ok && info.Retryable
}

// Valid reports whether c is one of the fixed failure codes.
func (c FailureCode) Valid() bool {
	_, ok := failureInfo[c]
	return ok
}

// EffectKind is work the caller must schedule after a decision.
type EffectKind string

const (
	EffectPreflight         EffectKind = "preflight"
	EffectStopSource        EffectKind = "stop_source"
	EffectSummarize         EffectKind = "summarize"
	EffectAwaitConfirmation EffectKind = "await_confirmation"
	EffectCreateTarget      EffectKind = "create_target"
	EffectBindTarget        EffectKind = "bind_target"
)

// Effect is one piece of work produced by a decision. The core never performs
// it; an engine schedules it after committing the new record.
type Effect struct {
	Kind EffectKind
}

// SourceCut is the immutable source cut a summary describes.
type SourceCut struct {
	CutID                string
	SourceHead           string
	SourceAdapterVersion string
	SourceCopyID         string
	SourceDeviceID       string
}

// Summary is the stored summary metadata. The body lives in a content-addressed
// store keyed by SHA256.
type Summary struct {
	SHA256               string
	Bytes                int64
	TokensEstimated      int
	SkillVersion         string
	RedactionRuleVersion string
	RedactionCount       int
}

// Record is one cross-agent handoff. It carries the source cut, the target
// placement, summary provenance, attempts and failure state.
type Record struct {
	ID                     string      `json:"id"`
	RequestID              string      `json:"requestId,omitempty"`
	Status                 Status      `json:"status"`
	FailureCode            FailureCode `json:"failureCode,omitempty"`
	FailureMessage         string      `json:"failureMessage,omitempty"`
	Attempt                int         `json:"attempt"`
	SourceLineageID        string      `json:"sourceLineageId"`
	SourceAgent            string      `json:"sourceAgent"`
	SourceDeviceID         string      `json:"sourceDeviceId"`
	SourceCopyID           string      `json:"sourceCopyId,omitempty"`
	CutID                  string      `json:"cutId,omitempty"`
	SourceHead             string      `json:"sourceHead,omitempty"`
	SourceAdapterVersion   string      `json:"sourceAdapterVersion,omitempty"`
	TargetLineageID        string      `json:"targetLineageId,omitempty"`
	TargetAgent            string      `json:"targetAgent"`
	TargetDeviceID         string      `json:"targetDeviceId"`
	TargetCwd              string      `json:"targetCwd"`
	SummarySHA256          string      `json:"summarySha256,omitempty"`
	SummaryBytes           int64       `json:"summaryBytes,omitempty"`
	SummaryTokensEstimated int         `json:"summaryTokensEstimated,omitempty"`
	SkillVersion           string      `json:"skillVersion,omitempty"`
	RedactionRuleVersion   string      `json:"redactionRuleVersion,omitempty"`
	RedactionCount         int         `json:"redactionCount,omitempty"`
	CreatedAt              time.Time   `json:"createdAt"`
	UpdatedAt              time.Time   `json:"updatedAt"`
	ReadyAt                time.Time   `json:"readyAt,omitempty"`
}

var (
	// ErrInvalidTransition rejects a decision that the state machine does not allow.
	ErrInvalidTransition = errors.New("非法的交接状态转换")
	// ErrNotRetryable rejects a retry of a failure that has no retry path.
	ErrNotRetryable = errors.New("该失败不可重试")
	// ErrInvalidRequest rejects an administrator request whose fields are
	// malformed before any record is written.
	ErrInvalidRequest = errors.New("交接请求无效")
	// ErrForbidden rejects a caller who is not a Hub administrator. The HTTP
	// layer checks first; the service repeats the check so a direct caller
	// cannot bypass it.
	ErrForbidden = errors.New("需要管理员权限")
	// ErrSourceNotBound rejects a source that is not a Hub lineage, including
	// an unknown or hidden one.
	ErrSourceNotBound = errors.New("源会话未绑定交接谱系")
	// ErrConflict means the record moved between the read and the guarded write.
	ErrConflict = errors.New("交接状态已变化")
	// ErrCancelTooLate rejects cancellation from target_creating onward.
	ErrCancelTooLate = errors.New("交接已进入目标创建阶段，不能取消")
	// ErrRequestConflict rejects reusing one request id for a different request.
	ErrRequestConflict = errors.New("请求编号已用于不同的交接")
)

// Caller is the authenticated administrator acting on a handoff. The HTTP
// layer constructs it from the request context; it is never decoded from JSON.
type Caller struct {
	Principal string
	DeviceID  string
	Admin     bool
	Repos     []string
}

// CreateRequest is the administrator input for a new handoff.
type CreateRequest struct {
	SourceLineageID string `json:"sourceLineageId"`
	TargetDeviceID  string `json:"targetDeviceId"`
	TargetCwd       string `json:"targetCwd"`
	TargetAgent     string `json:"targetAgent"`
	RequestID       string `json:"requestId,omitempty"`
}

// Source is the resolved origin lineage of a handoff.
type Source struct {
	LineageID string
	Agent     string
	DeviceID  string
}

// SourceResolver is the consumer-side port for proving that a source lineage
// exists and is visible to the administrator. app implements it from lineage.
type SourceResolver interface {
	HandoffSource(ctx context.Context, caller Caller, lineageID string) (Source, error)
}

// EventAction is the audited lifecycle action.
type EventAction string

const (
	EventCreated   EventAction = "created"
	EventCancelled EventAction = "cancelled"
)

// Event is one append-only audit row for a handoff. Storage has no update or
// delete path for events; the record and its event are written in one
// transaction when they describe the same transition.
type Event struct {
	ID            string
	HandoffID     string
	Action        EventAction
	ActorID       string
	DeviceID      string
	FromStatus    Status
	ToStatus      Status
	FailureCode   FailureCode
	SummarySHA256 string
	CreatedAt     time.Time
}

// Validate checks the fields every persisted handoff must carry.
func (r Record) Validate() error {
	if r.ID == "" {
		return errors.New("交接缺少 ID")
	}
	if r.SourceLineageID == "" {
		return errors.New("交接缺少源会话")
	}
	if !r.Status.Valid() {
		return fmt.Errorf("未知交接状态 %q", r.Status)
	}
	if r.Status == StatusFailed {
		if !r.FailureCode.Valid() {
			return fmt.Errorf("失败交接缺少有效失败码 %q", r.FailureCode)
		}
	} else if r.FailureCode != "" {
		return fmt.Errorf("非失败交接携带失败码 %q", r.FailureCode)
	}
	if r.TargetAgent == "" || r.TargetDeviceID == "" || r.TargetCwd == "" {
		return errors.New("交接缺少目标 Agent、设备或工作目录")
	}
	return nil
}

func expectStatus(r Record, want Status) (Record, error) {
	if r.Status != want {
		return Record{}, fmt.Errorf("%w：需要 %q，当前 %q", ErrInvalidTransition, want, r.Status)
	}
	return r, nil
}

// DecideStartPreflight moves requested to preflighting.
func DecideStartPreflight(r Record, now time.Time) (Record, []Effect, error) {
	next, err := expectStatus(r, StatusRequested)
	if err != nil {
		return Record{}, nil, err
	}
	next.Status = StatusPreflighting
	next.UpdatedAt = now
	return next, []Effect{{Kind: EffectPreflight}}, nil
}

// DecidePreflightPassed moves preflighting to stopping.
func DecidePreflightPassed(r Record, now time.Time) (Record, []Effect, error) {
	next, err := expectStatus(r, StatusPreflighting)
	if err != nil {
		return Record{}, nil, err
	}
	next.Status = StatusStopping
	next.UpdatedAt = now
	return next, []Effect{{Kind: EffectStopSource}}, nil
}

// DecideStopped fixes the source cut and moves stopping to summarizing.
func DecideStopped(r Record, cut SourceCut, now time.Time) (Record, []Effect, error) {
	next, err := expectStatus(r, StatusStopping)
	if err != nil {
		return Record{}, nil, err
	}
	if cut.CutID == "" || cut.SourceHead == "" || cut.SourceAdapterVersion == "" {
		return Record{}, nil, fmt.Errorf("%w：源码切点不完整", ErrInvalidTransition)
	}
	next.CutID = cut.CutID
	next.SourceHead = cut.SourceHead
	next.SourceAdapterVersion = cut.SourceAdapterVersion
	next.SourceCopyID = cut.SourceCopyID
	if cut.SourceDeviceID != "" {
		next.SourceDeviceID = cut.SourceDeviceID
	}
	next.Status = StatusSummarizing
	next.UpdatedAt = now
	return next, []Effect{{Kind: EffectSummarize}}, nil
}

// DecideSummarized records a validated summary and moves to summary_ready.
func DecideSummarized(r Record, summary Summary, now time.Time) (Record, []Effect, error) {
	next, err := expectStatus(r, StatusSummarizing)
	if err != nil {
		return Record{}, nil, err
	}
	if !ValidSHA256(summary.SHA256) {
		return Record{}, nil, fmt.Errorf("%w：摘要哈希无效", ErrInvalidTransition)
	}
	if summary.Bytes <= 0 {
		return Record{}, nil, fmt.Errorf("%w：摘要字节数无效", ErrInvalidTransition)
	}
	if summary.SkillVersion == "" || summary.RedactionRuleVersion == "" {
		return Record{}, nil, fmt.Errorf("%w：摘要缺少技能或脱敏规则版本", ErrInvalidTransition)
	}
	next.SummarySHA256 = summary.SHA256
	next.SummaryBytes = summary.Bytes
	next.SummaryTokensEstimated = summary.TokensEstimated
	next.SkillVersion = summary.SkillVersion
	next.RedactionRuleVersion = summary.RedactionRuleVersion
	next.RedactionCount = summary.RedactionCount
	next.Status = StatusSummaryReady
	next.UpdatedAt = now
	return next, []Effect{{Kind: EffectAwaitConfirmation}}, nil
}

// DecideConfirmed moves summary_ready to target_creating with the target lineage.
func DecideConfirmed(r Record, targetLineageID string, now time.Time) (Record, []Effect, error) {
	next, err := expectStatus(r, StatusSummaryReady)
	if err != nil {
		return Record{}, nil, err
	}
	if targetLineageID == "" {
		return Record{}, nil, fmt.Errorf("%w：缺少目标会话", ErrInvalidTransition)
	}
	next.TargetLineageID = targetLineageID
	next.Status = StatusTargetCreating
	next.UpdatedAt = now
	return next, []Effect{{Kind: EffectCreateTarget}}, nil
}

// DecideTargetReady marks the target session resumable.
func DecideTargetReady(r Record, now time.Time) (Record, []Effect, error) {
	next, err := expectStatus(r, StatusTargetCreating)
	if err != nil {
		return Record{}, nil, err
	}
	next.Status = StatusReady
	next.ReadyAt = now
	next.UpdatedAt = now
	return next, nil, nil
}

// DecideFailed records a fixed failure code. Any active stage may fail; the
// target creation phase is included because its failure happens after the
// administrator's irreversible confirmation.
func DecideFailed(r Record, code FailureCode, message string, now time.Time) (Record, []Effect, error) {
	if !r.Status.Active() {
		return Record{}, nil, fmt.Errorf("%w：状态 %q 不可失败", ErrInvalidTransition, r.Status)
	}
	if !code.Valid() {
		return Record{}, nil, fmt.Errorf("%w：未知失败码 %q", ErrInvalidTransition, code)
	}
	next := r
	next.Status = StatusFailed
	next.FailureCode = code
	next.FailureMessage = message
	next.UpdatedAt = now
	return next, nil, nil
}

type retryRoute struct {
	status Status
	effect EffectKind
}

var retryRoutes = map[FailureCode]retryRoute{
	FailurePreflightFailed:    {status: StatusPreflighting, effect: EffectPreflight},
	FailureStopFailed:         {status: StatusStopping, effect: EffectStopSource},
	FailureSummarizeTimeout:   {status: StatusSummarizing, effect: EffectSummarize},
	FailureSummarizeInvalid:   {status: StatusSummarizing, effect: EffectSummarize},
	FailureTargetUnavailable:  {status: StatusPreflighting, effect: EffectPreflight},
	FailureTargetCreateFailed: {status: StatusTargetCreating, effect: EffectCreateTarget},
	FailureTargetBindFailed:   {status: StatusTargetCreating, effect: EffectBindTarget},
}

// DecideRetry resumes a failed handoff at the stage its failure code permits.
// The attempt counter increments so repeated runs against the same cut are
// visible; the old summary stays in the CAS until a new one replaces it.
func DecideRetry(r Record, now time.Time) (Record, []Effect, error) {
	if r.Status != StatusFailed {
		return Record{}, nil, fmt.Errorf("%w：只有 failed 可重试，当前 %q", ErrInvalidTransition, r.Status)
	}
	route, ok := retryRoutes[r.FailureCode]
	if !ok {
		return Record{}, nil, fmt.Errorf("%w：%q", ErrNotRetryable, r.FailureCode)
	}
	next := r
	next.Status = route.status
	next.FailureCode = ""
	next.FailureMessage = ""
	next.Attempt++
	next.UpdatedAt = now
	return next, []Effect{{Kind: route.effect}}, nil
}

// DecideCancelled cancels an administrator-visible handoff. Cancellation is
// allowed through summary_ready and impossible once target creation starts.
func DecideCancelled(r Record, now time.Time) (Record, []Effect, error) {
	switch r.Status {
	case StatusRequested, StatusPreflighting, StatusStopping, StatusSummarizing, StatusSummaryReady:
	default:
		return Record{}, nil, fmt.Errorf("%w：状态 %q 不可取消", ErrInvalidTransition, r.Status)
	}
	next := r
	next.Status = StatusCancelled
	next.UpdatedAt = now
	return next, nil, nil
}

// DecideRegenerate re-runs the summary at the same source cut. The previous
// summary metadata is kept until DecideSummarized replaces it.
func DecideRegenerate(r Record, now time.Time) (Record, []Effect, error) {
	next, err := expectStatus(r, StatusSummaryReady)
	if err != nil {
		return Record{}, nil, err
	}
	next.Attempt++
	next.Status = StatusSummarizing
	next.UpdatedAt = now
	return next, []Effect{{Kind: EffectSummarize}}, nil
}
