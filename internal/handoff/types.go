package handoff

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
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
	return containsStatus(ActiveStatuses(), s)
}

// cancellableStatuses is the set DecideCancelled and the Hub service use.
// Cancellation is impossible once target creation starts because the native
// session may already exist.
var cancellableStatuses = []Status{
	StatusRequested, StatusPreflighting, StatusStopping, StatusSummarizing,
	StatusSummaryReady,
}

// Cancellable reports whether an administrator may cancel s.
func (s Status) Cancellable() bool {
	return containsStatus(cancellableStatuses, s)
}

func containsStatus(statuses []Status, want Status) bool {
	for _, status := range statuses {
		if status == want {
			return true
		}
	}
	return false
}

// ActiveStatuses is the single source of truth for the in-progress state set.
// Storage derives its SQL filter from it, and the HTTP projection exposes
// Record.Active so the panel never re-declares the set.
func ActiveStatuses() []Status {
	return []Status{
		StatusRequested, StatusPreflighting, StatusStopping, StatusSummarizing,
		StatusSummaryReady, StatusTargetCreating,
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

// TargetCreateProof records what a target device could prove about native
// session creation when target_create_failed occurred. Only not_started may be
// recreated; thread_exists must reuse the same thread; unknown or empty keeps
// the handoff locked.
type TargetCreateProof string

const (
	// TargetCreateProofNotStarted proves no process or thread was started, so a
	// retry may create the target session again.
	TargetCreateProofNotStarted TargetCreateProof = "not_started"
	// TargetCreateProofThreadExists proves a native thread exists, so a retry
	// must read and bind that thread instead of creating a second one.
	TargetCreateProofThreadExists TargetCreateProof = "thread_exists"
	// TargetCreateProofUnknown means the device cannot prove either outcome. A
	// retry must be refused.
	TargetCreateProofUnknown TargetCreateProof = "unknown"
)

// Valid reports whether p is one of the fixed proof values. The empty value is
// accepted only because older reports predate the field; it is treated as
// unknown by retry planning.
func (p TargetCreateProof) Valid() bool {
	switch p {
	case "", TargetCreateProofNotStarted, TargetCreateProofThreadExists, TargetCreateProofUnknown:
		return true
	default:
		return false
	}
}

// FailureInfo is the operator-facing meaning of one failure code.
type FailureInfo struct {
	Code       FailureCode
	Message    string
	Retryable  bool
	RetryLabel string
}

var failureInfo = map[FailureCode]FailureInfo{
	FailurePreflightFailed: {
		Code:       FailurePreflightFailed,
		Message:    "预检未通过：源或目标设备、工作区或目标 Agent 不满足交接条件",
		Retryable:  true,
		RetryLabel: "重新预检",
	},
	FailureStopFailed: {
		Code:       FailureStopFailed,
		Message:    "停止证明不完整或源设备异常，源会话可能仍处于锁定状态",
		Retryable:  true,
		RetryLabel: "重试停止源会话",
	},
	FailureSummarizeTimeout: {
		Code:       FailureSummarizeTimeout,
		Message:    "摘要运行超时",
		Retryable:  true,
		RetryLabel: "用同一源码切点重试摘要",
	},
	FailureSummarizeInvalid: {
		Code:       FailureSummarizeInvalid,
		Message:    "摘要无输出或不符合六段结构",
		Retryable:  true,
		RetryLabel: "用同一源码切点重试摘要",
	},
	FailureTargetUnavailable: {
		Code:       FailureTargetUnavailable,
		Message:    "创建目标会话时目标设备或目标 Agent 不可用",
		Retryable:  true,
		RetryLabel: "重新预检后重试",
	},
	FailureTargetCreateFailed: {
		Code:       FailureTargetCreateFailed,
		Message:    "目标会话创建或可恢复性验证失败；仅在证明未启动进程时可重试",
		Retryable:  true,
		RetryLabel: "重试创建目标会话",
	},
	FailureTargetBindFailed: {
		Code:       FailureTargetBindFailed,
		Message:    "目标原生会话已创建，但副本绑定或历史导入失败",
		Retryable:  true,
		RetryLabel: "用同一原生会话重试绑定",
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

// Effect is one piece of work produced by a decision. It belongs to the
// established Decide* pattern: every transition returns the new record plus the
// work that must follow, and the caller commits the record before scheduling
// the effect. The core never performs it; handoffengine (or a test) schedules
// it after committing the new record. Keeping the kind explicit makes the
// ordering rule visible even where a caller currently advances one stage per
// poll and therefore discards the value.
type Effect struct {
	Kind EffectKind
}

// HasControl reports whether value contains a C0 or DEL control character.
func HasControl(value string) bool {
	for _, r := range value {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

// ValidText accepts an identity-shaped value: non-empty, bounded, and free of
// control characters. Slashes are allowed because legacy native keys carry
// them.
func ValidText(value string, max int) bool {
	return value != "" && len(value) <= max && !HasControl(value)
}

// ValidReportText accepts report text: a non-empty bounded value that may
// contain tabs and line breaks but no other control character.
func ValidReportText(value string, max int) bool {
	if value == "" || len(value) > max {
		return false
	}
	for _, r := range value {
		if r == '\t' || r == '\n' || r == '\r' {
			continue
		}
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

// TruncateMessage trims surrounding space and caps a human-readable failure or
// preflight message at max bytes. Every persisted message uses this helper so
// the record, audit event and UI agree on the same length bound.
func TruncateMessage(value string, max int) string {
	value = strings.TrimSpace(value)
	if max <= 0 || len(value) <= max {
		return value
	}
	return value[:max]
}

// SourceCut is the immutable source cut a summary describes. It is metadata
// only: the native snapshot itself stays on the source device and never enters
// the content-addressed store.
type SourceCut struct {
	CutID                string `json:"cutId"`
	SourceHead           string `json:"sourceHead"`
	SourceAdapterVersion string `json:"sourceAdapterVersion"`
	SourceCopyID         string `json:"sourceCopyId,omitempty"`
	SourceDeviceID       string `json:"sourceDeviceId,omitempty"`
}

// Valid reports whether the cut names every part the handoff record requires.
func (c SourceCut) Valid() bool {
	return strings.TrimSpace(c.CutID) != "" &&
		ValidSHA256(c.SourceHead) &&
		strings.TrimSpace(c.SourceAdapterVersion) != ""
}

// Role is the device role a handoff task assigns. A source and target may be
// the same physical device.
type Role string

const (
	RoleSource Role = "source"
	RoleTarget Role = "target"
)

// Valid reports whether r is one of the fixed roles.
func (r Role) Valid() bool { return r == RoleSource || r == RoleTarget }

// PreflightStatus is the recorded result of one device's preflight.
type PreflightStatus string

const (
	// PreflightPending means that device has not reported yet.
	PreflightPending PreflightStatus = ""
	// PreflightPassed means the device verified its side.
	PreflightPassed PreflightStatus = "passed"
	// PreflightFailed means the device rejected its side.
	PreflightFailed PreflightStatus = "failed"
)

// Valid reports whether s is a stored preflight state.
func (s PreflightStatus) Valid() bool {
	return s == PreflightPending || s == PreflightPassed || s == PreflightFailed
}

// PreflightReport is one device's preflight result. The source supplies the
// repository and tree for content comparison, retaining Commit as provenance
// and as the compatibility fallback when an older Runner has no tree evidence.
type PreflightReport struct {
	Role    Role   `json:"role"`
	Passed  bool   `json:"passed"`
	Message string `json:"message,omitempty"`
	RepoKey string `json:"repoKey,omitempty"`
	Commit  string `json:"commit,omitempty"`
	TreeSHA string `json:"treeSha,omitempty"`
}

// Validate rejects a malformed report before any record is written.
func (r PreflightReport) Validate() error {
	if !r.Role.Valid() {
		return fmt.Errorf("%w：未知预检角色 %q", ErrInvalidRequest, r.Role)
	}
	if len(r.Message) > 1024 || len(r.RepoKey) > 1024 || len(r.Commit) > 256 || len(r.TreeSHA) > 256 {
		return fmt.Errorf("%w：预检结果超出长度限制", ErrInvalidRequest)
	}
	return nil
}

// StopEvidence is the device's proof that the source process tree ended. The
// Hub validates it structurally; the device only produces it after the
// existing same-agent stop path accepted the evidence.
type StopEvidence struct {
	Supervisor       string `json:"supervisor"`
	InputClosed      bool   `json:"inputClosed"`
	ActiveProcesses  int    `json:"activeProcesses"`
	FinalHistoryHead string `json:"finalHistoryHead"`
	ExitError        string `json:"exitError,omitempty"`
}

// Valid reports whether e proves a completed stop with a final history head.
func (e StopEvidence) Valid() bool {
	return strings.TrimSpace(e.Supervisor) != "" &&
		e.InputClosed &&
		e.ActiveProcesses == 0 &&
		ValidSHA256(e.FinalHistoryHead)
}

// StopReport is the source device's stop result. A failed report carries no
// cut and moves the handoff to failed(stop_failed) while leaving the source
// locked exactly as the stop attempt left it.
type StopReport struct {
	Role     Role         `json:"role"`
	Passed   bool         `json:"passed"`
	Message  string       `json:"message,omitempty"`
	Evidence StopEvidence `json:"evidence"`
	Cut      SourceCut    `json:"cut"`
}

// Validate rejects malformed stop input. A passing report must carry complete
// evidence and a complete cut whose head equals the proven final head.
func (r StopReport) Validate() error {
	if r.Role != RoleSource {
		return fmt.Errorf("%w：停止结果必须来自源设备", ErrInvalidRequest)
	}
	if len(r.Message) > 1024 {
		return fmt.Errorf("%w：停止结果超出长度限制", ErrInvalidRequest)
	}
	if !r.Passed {
		return nil
	}
	if !r.Evidence.Valid() {
		return fmt.Errorf("%w：停止证明不完整", ErrInvalidRequest)
	}
	if !r.Cut.Valid() {
		return fmt.Errorf("%w：源码切点不完整", ErrInvalidRequest)
	}
	if r.Cut.SourceHead != r.Evidence.FinalHistoryHead {
		return fmt.Errorf("%w：源码切点与最终历史不一致", ErrInvalidRequest)
	}
	return nil
}

// DeviceAssignment is one task returned to a Runner. Roles are the roles that
// device holds for the handoff; when the device is both, both are present.
type DeviceAssignment struct {
	Handoff Record `json:"handoff"`
	Roles   []Role `json:"roles"`
}

// HasRole reports whether roles contains want.
func HasRole(roles []Role, want Role) bool {
	for _, role := range roles {
		if role == want {
			return true
		}
	}
	return false
}

// MaxSummaryBytes bounds one summary body. The source runner uses the same
// limit while capturing the Agent's output, and the Hub re-checks it before
// storing anything.
const MaxSummaryBytes int64 = 8 << 20

// Summary is the stored summary metadata. The body lives in a content-addressed
// store keyed by SHA256.
type Summary struct {
	SHA256               string `json:"sha256"`
	Bytes                int64  `json:"bytes"`
	TokensEstimated      int    `json:"tokensEstimated"`
	SkillVersion         string `json:"skillVersion"`
	RedactionRuleVersion string `json:"redactionRuleVersion"`
	RedactionCount       int    `json:"redactionCount"`
}

// Valid reports whether every recorded metadata field is structurally usable.
// It does not prove that the body exists; only the CAS can do that.
func (s Summary) Valid() bool {
	return ValidSHA256(s.SHA256) &&
		s.Bytes > 0 && s.Bytes <= MaxSummaryBytes &&
		s.TokensEstimated >= 0 &&
		ValidSHA256(s.SkillVersion) &&
		strings.TrimSpace(s.RedactionRuleVersion) != "" &&
		s.RedactionCount >= 0
}

// SummaryReport is the source device's summary result. A passing report carries
// the metadata of a body already uploaded to the summary CAS; a failing report
// carries one of the two summary failure codes.
type SummaryReport struct {
	Role        Role        `json:"role"`
	Passed      bool        `json:"passed"`
	Message     string      `json:"message,omitempty"`
	FailureCode FailureCode `json:"failureCode,omitempty"`
	Summary     Summary     `json:"summary"`
}

// Validate rejects malformed summary reports before any record is written.
func (r SummaryReport) Validate() error {
	if r.Role != RoleSource {
		return fmt.Errorf("%w：摘要结果必须来自源设备", ErrInvalidRequest)
	}
	if len(r.Message) > 1024 {
		return fmt.Errorf("%w：摘要结果超出长度限制", ErrInvalidRequest)
	}
	if r.Passed {
		if r.FailureCode != "" {
			return fmt.Errorf("%w：成功的摘要结果不能携带失败码", ErrInvalidRequest)
		}
		if !r.Summary.Valid() {
			return fmt.Errorf("%w：摘要元数据不完整", ErrInvalidRequest)
		}
		return nil
	}
	switch r.FailureCode {
	case FailureSummarizeTimeout, FailureSummarizeInvalid:
	default:
		return fmt.Errorf("%w：摘要失败码必须是 summarize_timeout 或 summarize_invalid", ErrInvalidRequest)
	}
	return nil
}

// SummaryContent is the administrator preview: metadata plus the exact body
// read back from the CAS.
type SummaryContent struct {
	Summary Summary `json:"summary"`
	Body    string  `json:"body"`
}

// Record is one cross-agent handoff. It carries the source cut, the target
// placement, summary provenance, attempts and failure state.
type Record struct {
	ID                     string            `json:"id"`
	RequestID              string            `json:"requestId,omitempty"`
	Status                 Status            `json:"status"`
	FailureCode            FailureCode       `json:"failureCode,omitempty"`
	FailureMessage         string            `json:"failureMessage,omitempty"`
	Attempt                int               `json:"attempt"`
	SourceLineageID        string            `json:"sourceLineageId"`
	SourceTitle            string            `json:"sourceTitle,omitempty"`
	SourceAgent            string            `json:"sourceAgent"`
	SourceDeviceID         string            `json:"sourceDeviceId"`
	SourceCWD              string            `json:"sourceCwd,omitempty"`
	SourceRepoKey          string            `json:"sourceRepoKey,omitempty"`
	SourceCommit           string            `json:"sourceCommit,omitempty"`
	SourceTreeSHA          string            `json:"sourceTreeSha,omitempty"`
	SourcePreflight        PreflightStatus   `json:"sourcePreflight,omitempty"`
	SourcePreflightMessage string            `json:"sourcePreflightMessage,omitempty"`
	TargetPreflight        PreflightStatus   `json:"targetPreflight,omitempty"`
	TargetPreflightMessage string            `json:"targetPreflightMessage,omitempty"`
	SourceCopyID           string            `json:"sourceCopyId,omitempty"`
	CutID                  string            `json:"cutId,omitempty"`
	SourceHead             string            `json:"sourceHead,omitempty"`
	SourceAdapterVersion   string            `json:"sourceAdapterVersion,omitempty"`
	TargetLineageID        string            `json:"targetLineageId,omitempty"`
	TargetAgent            string            `json:"targetAgent"`
	TargetDeviceID         string            `json:"targetDeviceId"`
	TargetCwd              string            `json:"targetCwd"`
	TargetCopyID           string            `json:"targetCopyId,omitempty"`
	TargetNativeKey        string            `json:"targetNativeKey,omitempty"`
	TargetThreadID         string            `json:"targetThreadId,omitempty"`
	TargetCreateProof      TargetCreateProof `json:"targetCreateProof,omitempty"`
	TargetHomeID           string            `json:"targetHomeId,omitempty"`
	TargetFileInstanceID   string            `json:"targetFileInstanceId,omitempty"`
	TargetNativePath       string            `json:"targetNativePath,omitempty"`
	TargetTurnStatus       string            `json:"targetTurnStatus,omitempty"`
	TargetRecovered        bool              `json:"targetRecovered,omitempty"`
	SummarySHA256          string            `json:"summarySha256,omitempty"`
	SummaryBytes           int64             `json:"summaryBytes,omitempty"`
	SummaryTokensEstimated int               `json:"summaryTokensEstimated,omitempty"`
	SkillVersion           string            `json:"skillVersion,omitempty"`
	RedactionRuleVersion   string            `json:"redactionRuleVersion,omitempty"`
	RedactionCount         int               `json:"redactionCount,omitempty"`
	// HubRedactionRuleVersion and HubRedactionCount record the Hub's independent
	// re-redaction check of the stored body. They are not the source device's
	// own provenance fields above.
	HubRedactionRuleVersion string    `json:"hubRedactionRuleVersion,omitempty"`
	HubRedactionCount       int       `json:"hubRedactionCount,omitempty"`
	CreatedAt               time.Time `json:"createdAt"`
	UpdatedAt               time.Time `json:"updatedAt"`
	ReadyAt                 time.Time `json:"readyAt,omitempty"`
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
	// ErrWrongDevice rejects a device that does not hold the claimed role on a
	// handoff. A device may only report for its own source or target side.
	ErrWrongDevice = errors.New("设备与交接角色不匹配")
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

// Source is the resolved origin lineage of a handoff. CWD and CopyID are the
// starting point for source preflight; the source device re-probes them.
type Source struct {
	LineageID string
	Title     string
	Agent     string
	DeviceID  string
	CWD       string
	CopyID    string
	// ConnectOnly marks a lineage whose content never reached the Hub. Such a
	// source cannot be handed off or migrated: the target would be empty.
	ConnectOnly bool
}

// SourceResolver is the consumer-side port for proving that a source lineage
// exists and is visible to the administrator. app implements it from lineage.
type SourceResolver interface {
	HandoffSource(ctx context.Context, caller Caller, lineageID string) (Source, error)
}

// EventAction is the audited lifecycle action.
type EventAction string

const (
	EventCreated         EventAction = "created"
	EventCancelled       EventAction = "cancelled"
	EventPreflightReport EventAction = "preflight_report"
	EventStopReport      EventAction = "stop_report"
	EventSummaryReport   EventAction = "summary_report"
	EventRegenerated     EventAction = "regenerated"
	EventConfirmed       EventAction = "confirmed"
	EventTargetReport    EventAction = "target_report"
	EventRetried         EventAction = "retried"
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

// MarshalJSON projects the stored record plus the three state-derived values
// the administrator panel needs. Keeping them here means Status.Active,
// Status.Cancellable and RetryPlan stay the only definitions of those rules:
// SQL, the Hub service and the panel never re-declare a status set.
func (r Record) MarshalJSON() ([]byte, error) {
	type recordJSON Record
	label, blocked := RetryHint(r)
	return json.Marshal(struct {
		recordJSON
		Active       bool   `json:"active"`
		Cancellable  bool   `json:"cancellable"`
		RetryLabel   string `json:"retryLabel,omitempty"`
		RetryBlocked string `json:"retryBlocked,omitempty"`
	}{
		recordJSON:   recordJSON(r),
		Active:       r.Status.Active(),
		Cancellable:  r.Status.Cancellable(),
		RetryLabel:   label,
		RetryBlocked: blocked,
	})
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
	if !r.SourcePreflight.Valid() || !r.TargetPreflight.Valid() {
		return errors.New("交接携带未知预检状态")
	}
	if !r.TargetCreateProof.Valid() {
		return fmt.Errorf("交接携带未知目标创建证据 %q", r.TargetCreateProof)
	}
	return nil
}

// RecordPreflight stores one preflight result on the record without changing
// status. Callers must still use DecideStartPreflight, DecidePreflightPassed
// or DecideFailed for every status transition.
func RecordPreflight(r Record, report PreflightReport, now time.Time) Record {
	next := r
	message := TruncateMessage(report.Message, 1024)
	switch report.Role {
	case RoleSource:
		if report.Passed {
			next.SourcePreflight = PreflightPassed
			next.SourceRepoKey = strings.TrimSpace(report.RepoKey)
			next.SourceCommit = strings.TrimSpace(report.Commit)
			next.SourceTreeSHA = strings.TrimSpace(report.TreeSHA)
		} else {
			next.SourcePreflight = PreflightFailed
		}
		next.SourcePreflightMessage = message
	case RoleTarget:
		if report.Passed {
			next.TargetPreflight = PreflightPassed
		} else {
			next.TargetPreflight = PreflightFailed
		}
		next.TargetPreflightMessage = message
	}
	next.UpdatedAt = now
	return next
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

// RetryHint is the operator-facing retry label and, when retry is unsafe, the
// reason it is blocked. It mirrors RetryPlan so the panel and the Hub cannot
// disagree about which action a failure offers.
func RetryHint(r Record) (label, blocked string) {
	if r.Status != StatusFailed {
		return "", ""
	}
	info, ok := r.FailureCode.Describe()
	if !ok {
		return "", ""
	}
	// RetryPlan remains the authority for whether the action exists. The proof
	// branches render the same decision as operator-facing copy, including the
	// contradictory records RetryPlan refuses to trust.
	if r.FailureCode == FailureTargetCreateFailed {
		switch r.TargetCreateProof {
		case TargetCreateProofThreadExists:
			if r.TargetThreadID == "" {
				return "", "已证明线程存在但缺少线程 ID，交接保持锁定"
			}
			return "用同一原生会话重试绑定", ""
		case TargetCreateProofNotStarted:
			if r.TargetThreadID != "" || r.TargetNativePath != "" {
				return "", "已证明未启动却携带线程身份，保持锁定"
			}
			return "重试创建目标会话", ""
		default:
			return "", "无法证明目标会话未启动，交接保持锁定"
		}
	}
	if _, _, err := RetryPlan(r); err != nil {
		return "", err.Error()
	}
	return info.RetryLabel, ""
}

// RetryPlan returns the status and effect a retry would use, or
// ErrNotRetryable when the failure has no safe retry path. It is the single
// source of truth shared by DecideRetry, the Hub and the panel: a
// target_create_failed retry binds an existing thread, creates again only when
// the device proved nothing started, and stays locked when it cannot prove
// either.
func RetryPlan(r Record) (Status, EffectKind, error) {
	if r.Status != StatusFailed {
		return "", "", fmt.Errorf("%w：只有 failed 可重试，当前 %q", ErrInvalidTransition, r.Status)
	}
	if r.FailureCode == FailureTargetCreateFailed {
		switch r.TargetCreateProof {
		case TargetCreateProofThreadExists:
			// Without a thread id the target Runner would create a second
			// session, so a contradictory record is locked rather than trusted.
			if r.TargetThreadID == "" {
				return "", "", fmt.Errorf("%w：已证明线程存在但缺少线程 ID，保持锁定", ErrNotRetryable)
			}
			return StatusTargetCreating, EffectBindTarget, nil
		case TargetCreateProofNotStarted:
			if r.TargetThreadID != "" || r.TargetNativePath != "" {
				return "", "", fmt.Errorf("%w：已证明未启动却携带线程身份，保持锁定", ErrNotRetryable)
			}
			return StatusTargetCreating, EffectCreateTarget, nil
		default:
			return "", "", fmt.Errorf("%w：无法证明目标会话未启动，保持锁定", ErrNotRetryable)
		}
	}
	route, ok := retryRoutes[r.FailureCode]
	if !ok {
		return "", "", fmt.Errorf("%w：%q", ErrNotRetryable, r.FailureCode)
	}
	return route.status, route.effect, nil
}

// DecideRetry resumes a failed handoff at the stage its failure code permits.
// The attempt counter increments so repeated runs against the same cut are
// visible; the old summary stays in the CAS until a new one replaces it.
func DecideRetry(r Record, now time.Time) (Record, []Effect, error) {
	if r.Status != StatusFailed {
		return Record{}, nil, fmt.Errorf("%w：只有 failed 可重试，当前 %q", ErrInvalidTransition, r.Status)
	}
	status, effect, err := RetryPlan(r)
	if err != nil {
		return Record{}, nil, err
	}
	route := retryRoute{status: status, effect: effect}
	next := r
	next.Status = route.status
	next.FailureCode = ""
	next.FailureMessage = ""
	next.Attempt++
	next.UpdatedAt = now
	// A preflight retry must re-verify both sides against current state, so the
	// previous result cannot make the next report look idempotent.
	if route.status == StatusPreflighting {
		next.SourcePreflight = PreflightPending
		next.SourcePreflightMessage = ""
		next.SourceRepoKey = ""
		next.SourceCommit = ""
		next.SourceTreeSHA = ""
		next.TargetPreflight = PreflightPending
		next.TargetPreflightMessage = ""
	}
	return next, []Effect{{Kind: route.effect}}, nil
}

// DecideCancelled cancels an administrator-visible handoff. Cancellation is
// allowed through summary_ready and impossible once target creation starts.
func DecideCancelled(r Record, now time.Time) (Record, []Effect, error) {
	if !r.Status.Cancellable() {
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
