package runner

import (
	"errors"
	"strings"

	"agentrepo/internal/agentstate"
	"agentrepo/internal/content"
	"agentrepo/internal/sessions/lineage"
)

// checkpointFailureUnknown is the answer for every failure this file does not
// classify. A raw Git, network or filesystem error can carry a
// credential-bearing remote URL or a private absolute path, so it must never
// reach the browser.
const checkpointFailureUnknown = "本机保存未完成，等待安全采集边界或连接恢复。"

const (
	checkpointFailureConflict  = "检查点保存发生协议冲突，请重试；持续出现时请检查 Runner 日志。"
	checkpointFailureBusy      = "本机记录仍在写入，等待安全采集边界后会自动重试。"
	checkpointFailureFenced    = "检查点请求已被新的运行替换，请刷新页面后重试。"
	checkpointFailureScope     = "当前设备无权为该会话保存检查点。"
	checkpointFailureAuth      = "Runner 设备凭据已失效，请在 Hub 重新配对后重试。"
	checkpointFailureQuota     = "Hub 存储或上传配额不足，请清理 Hub 对象或调整上传策略后重试。"
	checkpointFailureUnsupport = "当前 Hub 或 Runner 版本不支持该检查点能力，请同时升级两端。"
	checkpointFailureNative    = "本机原生记录依赖缺失或不完整，检查点未保存；请检查 Runner 日志确认缺失项。"

	// checkpointAttachmentHint turns a default-deny refusal into an actionable
	// one: the operator usually needs both flags before a native image or
	// audio reference can be archived at all.
	checkpointAttachmentHint = "如需保存本机图片或音频，请为 Hub 与 Runner 启用 --native-attachments-enabled，并在 Runner 配置 --attachment-root。"

	// externalAttachmentClause and nativeDependencyClause are owned by the
	// Agent adapters, which the core runner layer may not import. Both Codex
	// and Claude end an external-attachment refusal with the same clause, and
	// that clause is what makes the failure actionable.
	externalAttachmentClause = "引用外部本地附件"
	nativeDependencyClause   = "原生依赖缺失、不完整或尚未支持"
)

// checkpointPhasePrefixes are the wrapper prefixes the checkpoint pipeline adds
// around a leaf error. They are stripped so the shown text starts with the
// cause, and they are also why a plain prefix match on err.Error() never
// matched a preflight diagnostic.
var checkpointPhasePrefixes = []string{
	"采集阶段：",
	"上传历史阶段：",
	"检查点上传阶段：",
	"代码采集阶段：",
}

// checkpointPreflightPrefixes are the locally defined preflight diagnostics.
// Each is a fixed Chinese sentence plus, at most, a repository-relative path;
// none carries a credential or a private absolute location. They are matched by
// walking the wrapped error chain, because the pipeline wraps them.
var checkpointPreflightPrefixes = []string{
	"检查点暂不支持",
	"等待受管",
	"等待 Agent",
	"原生文件编码",
	"未配置检查点",
	"原生记录脱敏",
}

// checkpointFailureDetail maps one checkpoint pipeline failure to the bounded,
// path-free message the Hub UI may show. Typed sentinels win over text, and the
// text rules only accept the locally defined preflight diagnostics.
func checkpointFailureDetail(err error) string {
	if err == nil {
		return checkpointFailureUnknown
	}
	if detail, ok := typedCheckpointFailure(err); ok {
		return boundCheckpointDetail(detail)
	}
	if detail, ok := preflightCheckpointFailure(err); ok {
		return boundCheckpointDetail(detail)
	}
	return checkpointFailureUnknown
}

// typedCheckpointFailure classifies by sentinel. The agentstate attachment and
// CLI-version errors are documented as path-free (the package never echoes a
// source path), so their own message is safe and names the exact rule that
// refused.
func typedCheckpointFailure(err error) (string, bool) {
	switch {
	case errors.Is(err, agentstate.ErrCLIVersionUnsupported):
		return stripCheckpointPhase(err.Error()), true
	case errors.Is(err, agentstate.ErrAttachmentReadOnly):
		return withCheckpointHint(stripCheckpointPhase(err.Error()), checkpointAttachmentHint), true
	case errors.Is(err, agentstate.ErrAttachmentPolicy),
		errors.Is(err, agentstate.ErrAttachmentMissing),
		errors.Is(err, agentstate.ErrAttachmentChanged),
		errors.Is(err, agentstate.ErrAttachmentTooLarge),
		errors.Is(err, agentstate.ErrAttachmentUnsupported),
		errors.Is(err, agentstate.ErrAttachmentRefMismatch),
		errors.Is(err, agentstate.ErrUnsupportedManifestFormat):
		return withCheckpointHint(stripCheckpointPhase(err.Error()), checkpointAttachmentHint), true
	case errors.Is(err, lineage.ErrUnsupported):
		// The Hub advertises this capability in its protocol snapshot. A v2
		// package is refused before any object is uploaded when it is absent.
		if strings.Contains(err.Error(), "native-attachments/v2") {
			return withCheckpointHint("Hub 未启用原生附件 v2 能力，无法上传含本地附件的检查点。", checkpointAttachmentHint), true
		}
		return checkpointFailureUnsupport, true
	case errors.Is(err, agentstate.ErrSourceChanged),
		errors.Is(err, agentstate.ErrIncompleteTranscript),
		errors.Is(err, lineage.ErrCheckpointLag):
		return checkpointFailureBusy, true
	case errors.Is(err, ErrUnauthorized):
		return checkpointFailureAuth, true
	case errors.Is(err, lineage.ErrFenced):
		return checkpointFailureFenced, true
	case errors.Is(err, lineage.ErrForbidden):
		return checkpointFailureScope, true
	case errors.Is(err, content.ErrBlobQuotaExceeded), errors.Is(err, content.ErrBlobTooLarge):
		return checkpointFailureQuota, true
	case errors.Is(err, lineage.ErrConflict):
		return checkpointFailureConflict, true
	}
	// The Agent adapters and the Hub blob boundary both report through text, not
	// sentinels: a native-dependency refusal is owned by the adapter, and a
	// quota refusal crosses the blob HTTP boundary as a Chinese body.
	message := stripCheckpointPhase(err.Error())
	if strings.Contains(message, externalAttachmentClause) {
		return withCheckpointHint(stripCheckpointPhase(message), checkpointAttachmentHint), true
	}
	if strings.Contains(message, nativeDependencyClause) {
		return checkpointFailureNative, true
	}
	if strings.Contains(message, content.ErrBlobQuotaExceeded.Error()) || strings.Contains(message, content.ErrBlobTooLarge.Error()) {
		return checkpointFailureQuota, true
	}
	return "", false
}

// preflightCheckpointFailure walks the wrapped chain and returns the first
// locally defined preflight diagnostic. Walking is what makes the check
// independent of how many phase prefixes were added on the way out.
func preflightCheckpointFailure(err error) (string, bool) {
	for current := err; current != nil; current = errors.Unwrap(current) {
		message := stripCheckpointPhase(current.Error())
		for _, prefix := range checkpointPreflightPrefixes {
			if strings.HasPrefix(message, prefix) {
				return message, true
			}
		}
	}
	return "", false
}

// stripCheckpointPhase removes the pipeline wrapper prefixes from a message.
func stripCheckpointPhase(message string) string {
	for changed := true; changed; {
		changed = false
		for _, prefix := range checkpointPhasePrefixes {
			if rest, ok := strings.CutPrefix(message, prefix); ok {
				message = rest
				changed = true
			}
		}
	}
	return message
}

// withCheckpointHint appends an actionable hint without doubling punctuation.
func withCheckpointHint(detail, hint string) string {
	detail = strings.TrimSpace(detail)
	if detail == "" {
		return hint
	}
	if !strings.HasSuffix(detail, "。") && !strings.HasSuffix(detail, "；") {
		detail += "。"
	}
	return detail + hint
}

// boundCheckpointDetail keeps the stored progress detail single-line and
// bounded. The Hub does not bound it, and a native file name is user data.
func boundCheckpointDetail(detail string) string {
	detail = strings.Join(strings.Fields(detail), " ")
	if detail == "" {
		return checkpointFailureUnknown
	}
	if len(detail) > 1024 {
		return "文件未通过检查点预检。"
	}
	return detail
}
