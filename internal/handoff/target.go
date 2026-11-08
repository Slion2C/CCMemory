package handoff

import (
	"fmt"
	"strings"

	history "agentrepo/internal/kernel/history"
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
	b.WriteString("---\n\n")
	b.WriteString(InjectionInstruction)
	return b.String()
}

// TargetReport is the target device's creation and binding report. A passed
// report carries the native identity, the exact injected message and the first
// history window; the Hub binds the copy and imports the lines. A failed
// report carries one of the target failure codes.
type TargetReport struct {
	Role               Role              `json:"role"`
	Passed             bool              `json:"passed"`
	Message            string            `json:"message,omitempty"`
	FailureCode        FailureCode       `json:"failureCode,omitempty"`
	CreateProof        TargetCreateProof `json:"createProof,omitempty"`
	ThreadID           string            `json:"threadId,omitempty"`
	NativeKey          string            `json:"nativeKey,omitempty"`
	NativePath         string            `json:"nativePath,omitempty"`
	HomeID             string            `json:"homeId,omitempty"`
	FileInstanceID     string            `json:"fileInstanceId,omitempty"`
	CWD                string            `json:"cwd,omitempty"`
	InjectedMessage    string            `json:"injectedMessage,omitempty"`
	Lines              []string          `json:"lines,omitempty"`
	Head               HistoryHead       `json:"head"`
	FirstTurnCompleted bool              `json:"firstTurnCompleted,omitempty"`
	TurnStatus         string            `json:"turnStatus,omitempty"`
	Recovered          bool              `json:"recovered,omitempty"`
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
	for _, field := range []struct {
		name  string
		value string
		max   int
	}{
		{"线程 ID", r.ThreadID, 4096},
		{"native key", r.NativeKey, 4096},
		{"原生路径", r.NativePath, 4096},
		{"home", r.HomeID, 4096},
		{"文件实例", r.FileInstanceID, 4096},
		{"工作目录", r.CWD, 4096},
		// The injected message contains the whole summary body, so it uses the
		// summary cap plus the provenance trailer and instruction.
		{"注入消息", r.InjectedMessage, int(MaxSummaryBytes) + 64<<10},
	} {
		if !validReportText(field.value, field.max) {
			return fmt.Errorf("%w：目标会话缺少有效的%s", ErrInvalidRequest, field.name)
		}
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

// validateFailure checks the identity and proof a failed target report may
// carry. A device must not claim a thread exists without naming it, and must
// not claim nothing started while also naming a thread.
func (r TargetReport) validateFailure() error {
	if !r.CreateProof.Valid() {
		return fmt.Errorf("%w：未知的目标创建证据 %q", ErrInvalidRequest, r.CreateProof)
	}
	for _, field := range []struct {
		name  string
		value string
		max   int
	}{
		{"线程 ID", r.ThreadID, 4096},
		{"native key", r.NativeKey, 4096},
		{"原生路径", r.NativePath, 4096},
		{"home", r.HomeID, 4096},
		{"文件实例", r.FileInstanceID, 4096},
		{"工作目录", r.CWD, 4096},
	} {
		if field.value != "" && !validReportText(field.value, field.max) {
			return fmt.Errorf("%w：目标会话缺少有效的%s", ErrInvalidRequest, field.name)
		}
	}
	switch r.FailureCode {
	case FailureTargetCreateFailed:
		switch r.CreateProof {
		case TargetCreateProofNotStarted:
			if r.ThreadID != "" || r.NativeKey != "" || r.NativePath != "" {
				return fmt.Errorf("%w：已证明未启动时不能携带线程身份", ErrInvalidRequest)
			}
		case TargetCreateProofThreadExists:
			if r.ThreadID == "" {
				return fmt.Errorf("%w：已存在线程时必须携带线程 ID", ErrInvalidRequest)
			}
		case "", TargetCreateProofUnknown:
			if r.ThreadID != "" {
				return fmt.Errorf("%w：无法证明未启动时不能声称线程已存在", ErrInvalidRequest)
			}
		}
	case FailureTargetUnavailable:
		if r.ThreadID != "" || r.NativeKey != "" || r.NativePath != "" {
			return fmt.Errorf("%w：目标不可用时不能携带线程身份", ErrInvalidRequest)
		}
	case FailureTargetBindFailed:
		if r.ThreadID == "" {
			return fmt.Errorf("%w：绑定失败必须携带已创建的线程 ID", ErrInvalidRequest)
		}
	}
	return nil
}

func validReportText(value string, max int) bool {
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
