package appserver

import (
	"errors"
	"fmt"
	"time"
)

// Errors are deliberately distinct so Hub preflight and the handoff engine can
// map a failure to target_unavailable, preflight_failed or target_create_failed
// without parsing strings.
var (
	ErrUnsupported   = errors.New("当前 Codex 版本或 app-server 协议不支持跨 Agent 交接")
	ErrStart         = errors.New("无法启动 Codex app-server")
	ErrRPC           = errors.New("Codex app-server 返回 JSON-RPC 错误")
	ErrTimeout       = errors.New("Codex app-server 操作超时")
	ErrOutputLimit   = errors.New("Codex app-server 输出超过上限")
	ErrProcessExited = errors.New("Codex app-server 进程已退出")
	ErrInvalidResult = errors.New("Codex app-server 返回的结果不符合协议")
	ErrUnsafeConfig  = errors.New("Codex app-server 未应用只读沙箱或禁止审批")

	ErrInjectionMissing = errors.New("目标会话历史中缺少注入消息")
	ErrRecovery         = errors.New("无法验证目标会话的可恢复性")
)

// UnsupportedError marks a version or protocol capability that preflight must
// treat as unsupported. Cause is kept for diagnostics and unwrapping.
type UnsupportedError struct {
	Reason  string
	Version string
	Method  string
	Code    int
	Detail  string
	Cause   error
}

func (e *UnsupportedError) Error() string {
	switch e.Reason {
	case "version":
		return fmt.Sprintf("%v：Codex %s 不在支持范围%s", ErrUnsupported, e.Version, detailSuffix(e.Detail))
	case "protocol":
		return fmt.Sprintf("%v：方法 %s 不可用%s", ErrUnsupported, e.Method, detailSuffix(e.Detail))
	default:
		return fmt.Sprintf("%v：%s", ErrUnsupported, e.Detail)
	}
}

func (e *UnsupportedError) Unwrap() []error {
	if e.Cause == nil {
		return []error{ErrUnsupported}
	}
	return []error{ErrUnsupported, e.Cause}
}

func detailSuffix(detail string) string {
	if detail == "" {
		return ""
	}
	return "（" + detail + "）"
}

type RPCError struct {
	Method  string
	Code    int
	Message string
}

func (e *RPCError) Error() string {
	return fmt.Sprintf("%v：%s（code %d）：%s", ErrRPC, e.Method, e.Code, e.Message)
}

func (e *RPCError) Unwrap() error { return ErrRPC }

type StartError struct {
	Detail string
	Cause  error
}

func (e *StartError) Error() string {
	if e.Cause != nil {
		return fmt.Sprintf("%v：%s：%v", ErrStart, e.Detail, e.Cause)
	}
	return fmt.Sprintf("%v：%s", ErrStart, e.Detail)
}

func (e *StartError) Unwrap() error { return ErrStart }

type TimeoutError struct {
	Phase   string
	Timeout time.Duration
	Detail  string
}

func (e *TimeoutError) Error() string {
	detail := e.Detail
	if detail == "" {
		detail = "等待超时"
	}
	if e.Timeout <= 0 {
		return fmt.Sprintf("%v：%s（%s）", ErrTimeout, e.Phase, detail)
	}
	return fmt.Sprintf("%v：%s（%s，上限 %s）", ErrTimeout, e.Phase, detail, e.Timeout)
}

func (e *TimeoutError) Unwrap() error { return ErrTimeout }

type OutputLimitError struct {
	Limit  int64
	Detail string
}

func (e *OutputLimitError) Error() string {
	if e.Detail != "" {
		return fmt.Sprintf("%v：%s（上限 %d 字节）", ErrOutputLimit, e.Detail, e.Limit)
	}
	return fmt.Sprintf("%v：上限 %d 字节", ErrOutputLimit, e.Limit)
}

func (e *OutputLimitError) Unwrap() error { return ErrOutputLimit }

type ProcessExitError struct {
	ExitCode int
	Stderr   string
	Cause    error
}

func (e *ProcessExitError) Error() string {
	msg := fmt.Sprintf("%v（退出码 %d）", ErrProcessExited, e.ExitCode)
	if e.Cause != nil {
		msg += "：" + e.Cause.Error()
	}
	if e.Stderr != "" {
		msg += "；stderr：" + e.Stderr
	}
	return msg
}

func (e *ProcessExitError) Unwrap() error { return ErrProcessExited }

type ProtocolError struct {
	Reason string
	Detail string
}

func (e *ProtocolError) Error() string {
	if e.Detail != "" {
		return fmt.Sprintf("%v：%s：%s", ErrInvalidResult, e.Reason, e.Detail)
	}
	return fmt.Sprintf("%v：%s", ErrInvalidResult, e.Reason)
}

func (e *ProtocolError) Unwrap() error { return ErrInvalidResult }

type SafetyError struct {
	Detail string
}

func (e *SafetyError) Error() string {
	return fmt.Sprintf("%v：%s", ErrUnsafeConfig, e.Detail)
}

func (e *SafetyError) Unwrap() error { return ErrUnsafeConfig }

type InjectionMissingError struct {
	ThreadID string
	Detail   string
}

func (e *InjectionMissingError) Error() string {
	return fmt.Sprintf("%v（线程 %s）：%s", ErrInjectionMissing, e.ThreadID, e.Detail)
}

func (e *InjectionMissingError) Unwrap() error { return ErrInjectionMissing }

type RecoveryError struct {
	ThreadID string
	Detail   string
	Cause    error
}

func (e *RecoveryError) Error() string {
	msg := fmt.Sprintf("%v（线程 %s）：%s", ErrRecovery, e.ThreadID, e.Detail)
	if e.Cause != nil {
		msg += "：" + e.Cause.Error()
	}
	return msg
}

func (e *RecoveryError) Unwrap() []error {
	out := []error{ErrRecovery}
	if e.Cause != nil {
		out = append(out, e.Cause)
	}
	return out
}

// CapabilityError adds the probe phase to a failure that preflight consumes.
type CapabilityError struct {
	Phase string
	Err   error
}

func (e *CapabilityError) Error() string {
	return fmt.Sprintf("Codex app-server 能力探测失败（%s）：%v", e.Phase, e.Err)
}

func (e *CapabilityError) Unwrap() error { return e.Err }

// CreateError adds the creation phase and the native thread ID, if one was
// already created. A caller may resume that thread instead of creating a new
// one after a verification failure.
type CreateError struct {
	Phase    string
	ThreadID string
	Err      error
}

func (e *CreateError) Error() string {
	if e.ThreadID != "" {
		return fmt.Sprintf("目标会话创建失败（%s，线程 %s）：%v", e.Phase, e.ThreadID, e.Err)
	}
	return fmt.Sprintf("目标会话创建失败（%s）：%v", e.Phase, e.Err)
}

func (e *CreateError) Unwrap() error { return e.Err }
