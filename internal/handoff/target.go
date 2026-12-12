package handoff

import (
	"encoding/json"
	"fmt"
	"strings"

	history "agentrepo/internal/kernel/history"
	"agentrepo/internal/platform/agenttext"
	"agentrepo/internal/platform/pathidentity"
)

// HistoryHead is the protocol history chain value used by the target report.
// The implementation lives in kernel/history so the wire shape stays identical
// to the lineage protocol.
type HistoryHead = history.Head

// EmptyHistoryHead is the genesis head every target lineage starts from.
func EmptyHistoryHead() HistoryHead { return history.EmptyHead() }

// HeadFromLines computes the chain head for a complete sequence of platform
// history records starting at the genesis head.
func HeadFromLines(lines []string) (HistoryHead, error) {
	head, err := history.Advance(history.EmptyHead(), lines)
	if err != nil {
		return HistoryHead{}, fmt.Errorf("%w：目标历史链无效", ErrInvalidRequest)
	}
	return head, nil
}

const (
	// InjectionTrailer marks the platform provenance block appended to the
	// summary body. It is part of the visible user message.
	InjectionTrailer = "---\n交接来源\n"
	// InjectionInstruction is the behaviour contract at the end of the message.
	InjectionInstruction = "这是从另一个 Agent 会话交接来的摘要。请仅回复“已收到”，不要执行任何任务、不要修改任何文件，等待用户后续指令。"
	// MaxTargetHistoryLines matches the protocol append limit.
	MaxTargetHistoryLines = 4096
	// MaxTargetHistoryBytes bounds one reported target history window.
	MaxTargetHistoryBytes = 4 << 20
	// shortHashLength is the visible prefix used in provenance.
	shortHashLength = 12
)

// ShortHash returns the visible prefix of a digest. Short values are returned
// unchanged so a malformed record never panics while rendering a message.
func ShortHash(value string) string {
	if len(value) <= shortHashLength {
		return value
	}
	return value[:shortHashLength]
}

// InjectionMessage builds the first visible user message of a handoff target
// session: the summary body, a provenance trailer and the behaviour
// instruction. Both the target device and the Hub build it through this
// function so they can compare the exact bytes.
func InjectionMessage(record Record, summaryBody string) string {
	body := strings.TrimRight(summaryBody, "\r\n")
	var b strings.Builder
	b.WriteString(body)
	b.WriteString("\n\n")
	b.WriteString(InjectionTrailer)
	b.WriteString("源会话：")
	b.WriteString(record.SourceTitle)
	b.WriteString("（")
	b.WriteString(record.SourceLineageID)
	b.WriteString("）\n")
	b.WriteString("源 Agent：")
	b.WriteString(record.SourceAgent)
	b.WriteString("\n")
	b.WriteString("源设备：")
	b.WriteString(record.SourceDeviceID)
	b.WriteString("\n")
	b.WriteString("源码切点：")
	b.WriteString(ShortHash(record.SourceHead))
	b.WriteString(" / ")
	b.WriteString(record.CutID)
	b.WriteString("\n")
	b.WriteString("交接 ID：")
	b.WriteString(record.ID)
	b.WriteString("\n")
	b.WriteString("摘要技能：")
	b.WriteString(SummarySkillName)
	b.WriteString("@")
	b.WriteString(ShortHash(record.SkillVersion))
	b.WriteString("\n")
	b.WriteString(fmt.Sprintf("脱敏：%d 处\n", record.RedactionCount))
	// The summary is written against the source workspace. When the target
	// Agent runs somewhere else, the target must be told that the absolute
	// paths in the summary/history describe the old location. Without this the
	// model reads Runner-managed paths as if they were the current tree.
	sourceCWD := strings.TrimSpace(record.SourceCWD)
	targetCWD := strings.TrimSpace(record.TargetCwd)
	if sourceCWD != "" {
		b.WriteString("源工作目录：")
		b.WriteString(sourceCWD)
		b.WriteString("\n")
	}
	if targetCWD != "" {
		b.WriteString("目标工作目录：")
		b.WriteString(targetCWD)
		b.WriteString("\n")
	}
	if sourceCWD != "" && targetCWD != "" &&
		!pathidentity.SameNative(sourceCWD, targetCWD) {
		b.WriteString("路径说明：摘要中的源绝对路径可能已不存在，请以目标工作目录为准。\n")
	}
	b.WriteString("---\n\n")
	b.WriteString(InjectionInstruction)
	return b.String()
}

// TargetIdentity is the native target-session identity one device proves about
// a created or resumed session. Reports, Hub bindings and engine creation
// results embed it, so the six-tuple is declared and validated once.
type TargetIdentity struct {
	ThreadID       string `json:"threadId,omitempty"`
	NativeKey      string `json:"nativeKey,omitempty"`
	NativePath     string `json:"nativePath,omitempty"`
	HomeID         string `json:"homeId,omitempty"`
	FileInstanceID string `json:"fileInstanceId,omitempty"`
	CWD            string `json:"cwd,omitempty"`
}

// Validate checks the identity fields. required reports whether every field
// must be present (a successful binding) or only every non-empty field must be
// well formed (a failure report that may carry partial identity).
func (t TargetIdentity) Validate(required bool) error {
	for _, field := range []struct {
		name  string
		value string
	}{
		{"线程 ID", t.ThreadID},
		{"native key", t.NativeKey},
		{"原生路径", t.NativePath},
		{"home", t.HomeID},
		{"文件实例", t.FileInstanceID},
		{"工作目录", t.CWD},
	} {
		if !required && field.value == "" {
			continue
		}
		if !ValidReportText(field.value, 4096) {
			return fmt.Errorf("%w：目标会话缺少有效的%s", ErrInvalidRequest, field.name)
		}
	}
	return nil
}

// TargetReport is the target device's creation and binding report. A passed
// report carries the native identity, the exact injected message and the first
// history window; the Hub binds the copy and imports the lines. A failed
// report carries one of the target failure codes.
type TargetReport struct {
	Role        Role              `json:"role"`
	Passed      bool              `json:"passed"`
	Message     string            `json:"message,omitempty"`
	FailureCode FailureCode       `json:"failureCode,omitempty"`
	CreateProof TargetCreateProof `json:"createProof,omitempty"`
	TargetIdentity
	InjectedMessage    string      `json:"injectedMessage,omitempty"`
	Lines              []string    `json:"lines,omitempty"`
	Head               HistoryHead `json:"head"`
	FirstTurnCompleted bool        `json:"firstTurnCompleted,omitempty"`
	TurnStatus         string      `json:"turnStatus,omitempty"`
	Recovered          bool        `json:"recovered,omitempty"`
}

// Validate rejects a malformed target report before any record or lineage
// write. A passed report must prove the same head its lines produce.
func (r TargetReport) Validate() error {
	if r.Role != RoleTarget {
		return fmt.Errorf("%w：目标会话结果必须来自目标设备", ErrInvalidRequest)
	}
	if len(r.Message) > 1024 {
		return fmt.Errorf("%w：目标会话结果超出长度限制", ErrInvalidRequest)
	}
	if !r.Passed {
		switch r.FailureCode {
		case FailureTargetUnavailable, FailureTargetCreateFailed, FailureTargetBindFailed:
			return r.validateFailure()
		default:
			return fmt.Errorf("%w：目标失败码必须是 target_unavailable、target_create_failed 或 target_bind_failed", ErrInvalidRequest)
		}
	}
	if r.FailureCode != "" {
		return fmt.Errorf("%w：成功的目标会话结果不能携带失败码", ErrInvalidRequest)
	}
	if r.CreateProof != "" {
		return fmt.Errorf("%w：成功的目标会话结果不能携带创建证据", ErrInvalidRequest)
	}
	if !r.Recovered {
		return fmt.Errorf("%w：目标会话未证明可恢复", ErrInvalidRequest)
	}
	if err := r.TargetIdentity.Validate(true); err != nil {
		return err
	}
	// The injected message contains the whole summary body, so it uses the
	// summary cap plus the provenance trailer and instruction.
	if !ValidReportText(r.InjectedMessage, int(MaxSummaryBytes)+64<<10) {
		return fmt.Errorf("%w：目标会话缺少有效的注入消息", ErrInvalidRequest)
	}
	if len(r.Lines) == 0 {
		return fmt.Errorf("%w：目标会话没有首批历史", ErrInvalidRequest)
	}
	if len(r.Lines) > MaxTargetHistoryLines {
		return fmt.Errorf("%w：目标历史超过 %d 条", ErrInvalidRequest, MaxTargetHistoryLines)
	}
	total := 0
	for _, line := range r.Lines {
		total += len(line)
	}
	if total > MaxTargetHistoryBytes {
		return fmt.Errorf("%w：目标历史超过 %d 字节", ErrInvalidRequest, MaxTargetHistoryBytes)
	}
	head, err := HeadFromLines(r.Lines)
	if err != nil {
		return err
	}
	if head != r.Head || !r.Head.Valid() {
		return fmt.Errorf("%w：目标历史头与上报的原始行不一致", ErrInvalidRequest)
	}
	return nil
}

// NormalizeTargetProof returns the failure code and creation proof a target
// report should carry. It repairs the two conservative cases the device path
// can produce: a bind failure without a thread becomes a locked creation
// failure, and a target-unavailable failure without a proof becomes
// not_started. The engine and the Hub both call it, so retry planning sees one
// table rather than four partial ones.
func NormalizeTargetProof(code FailureCode, proof TargetCreateProof, identity TargetIdentity) (FailureCode, TargetCreateProof, error) {
	return normalizeTargetProof(code, proof, identity, true)
}

// validateFailure checks the identity and proof a failed target report may
// carry. A device must not claim a thread exists without naming it, and must
// not claim nothing started while also naming a thread. Validation uses the
// same table as NormalizeTargetProof but refuses to repair a contradiction.
func (r TargetReport) validateFailure() error {
	if !r.CreateProof.Valid() {
		return fmt.Errorf("%w：未知的目标创建证据 %q", ErrInvalidRequest, r.CreateProof)
	}
	if err := r.TargetIdentity.Validate(false); err != nil {
		return err
	}
	_, _, err := normalizeTargetProof(r.FailureCode, r.CreateProof, r.TargetIdentity, false)
	return err
}

// normalizeTargetProof is the shared proof table. repair decides whether a bind
// failure without a thread is rewritten to the conservative locked state or
// rejected as contradictory.
func normalizeTargetProof(code FailureCode, proof TargetCreateProof, identity TargetIdentity, repair bool) (FailureCode, TargetCreateProof, error) {
	if !proof.Valid() {
		return "", "", fmt.Errorf("%w：未知的目标创建证据 %q", ErrInvalidRequest, proof)
	}
	hasThread := identity.ThreadID != ""
	hasIdentity := hasThread || identity.NativeKey != "" || identity.NativePath != ""
	switch code {
	case FailureTargetUnavailable:
		if hasIdentity {
			return "", "", fmt.Errorf("%w：目标不可用时不能携带线程身份", ErrInvalidRequest)
		}
		switch proof {
		case "", TargetCreateProofUnknown:
			return code, TargetCreateProofNotStarted, nil
		case TargetCreateProofNotStarted:
			return code, proof, nil
		default:
			return "", "", fmt.Errorf("%w：目标不可用不能声称线程已存在", ErrInvalidRequest)
		}
	case FailureTargetBindFailed:
		if !hasThread {
			if repair {
				// A bind failure without identity cannot be reused. Record the
				// locked creation state instead of pretending a thread exists.
				return FailureTargetCreateFailed, TargetCreateProofUnknown, nil
			}
			return "", "", fmt.Errorf("%w：绑定失败必须携带已创建的线程 ID", ErrInvalidRequest)
		}
		if proof == TargetCreateProofNotStarted {
			return "", "", fmt.Errorf("%w：绑定失败与未启动证明矛盾", ErrInvalidRequest)
		}
		return code, TargetCreateProofThreadExists, nil
	case FailureTargetCreateFailed:
		if hasThread {
			if proof == TargetCreateProofNotStarted {
				return "", "", fmt.Errorf("%w：已证明未启动时不能携带线程身份", ErrInvalidRequest)
			}
			if !repair && (proof == "" || proof == TargetCreateProofUnknown) {
				return "", "", fmt.Errorf("%w：无法证明未启动时不能声称线程已存在", ErrInvalidRequest)
			}
			return code, TargetCreateProofThreadExists, nil
		}
		switch proof {
		case TargetCreateProofNotStarted:
			if hasIdentity {
				return "", "", fmt.Errorf("%w：已证明未启动时不能携带线程身份", ErrInvalidRequest)
			}
			return code, proof, nil
		case TargetCreateProofThreadExists:
			return "", "", fmt.Errorf("%w：已存在线程时必须携带线程 ID", ErrInvalidRequest)
		case "", TargetCreateProofUnknown:
			return code, TargetCreateProofUnknown, nil
		}
	}
	return "", "", fmt.Errorf("%w：目标失败码必须是 target_unavailable、target_create_failed 或 target_bind_failed", ErrInvalidRequest)
}

// FirstUserMessage decodes platform history lines (the redacted
// agentrepo-display-v1 records the target reports) and returns the first user
// message text. A record carries a list of decoded messages; empty records are
// ordinary metadata. The Hub uses this to prove the injection message really is
// the first user turn, not merely the text the device claims it sent.
func FirstUserMessage(lines []string) (string, bool) {
	for _, line := range lines {
		var record struct {
			Messages []struct {
				Role string `json:"role"`
				Text string `json:"text"`
			} `json:"messages"`
		}
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			continue
		}
		for _, message := range record.Messages {
			if message.Role == "user" && !IsPlatformPreamble(message.Text) {
				return message.Text, true
			}
		}
	}
	return "", false
}

// IsPlatformPreamble reports whether text is platform metadata rather than a
// genuine user message. Source summary validation uses it to exclude synthetic
// environment and command records from the "all user messages" check. The
// canonical list lives in platform/agenttext so overview titles, summary input
// and target injection all share one answer.
func IsPlatformPreamble(text string) bool { return agenttext.IsPlatformPreamble(text) }
