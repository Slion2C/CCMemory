// Package hook defines the launch-scoped hook protocol between an Agent CLI and
// the worker that owns its PTY.
//
// The worker injects a small reporter command into the Agent process it starts.
// The Agent invokes that command for its hook events; the command posts one
// normalized payload to the worker's loopback channel. Nothing here touches a
// global Agent configuration, and an unreachable worker must never fail a hook.
package hook

import (
	"encoding/json"
	"strings"
)

// Event is the normalized event kind both Agent formats collapse to.
type Event string

const (
	EventSessionStart Event = "session_start"
	EventPromptSubmit Event = "prompt_submit"
	EventToolStart    Event = "tool_start"
	EventToolEnd      Event = "tool_end"
	EventApproval     Event = "approval"
	EventCompact      Event = "compact"
	EventStop         Event = "stop"
	EventSessionEnd   Event = "session_end"
)

// Payload is one normalized hook event. Every field is optional except Event:
// an Agent build that reports less must still produce a usable signal.
type Payload struct {
	Event          Event  `json:"event"`
	SessionID      string `json:"sessionId,omitempty"`
	TranscriptPath string `json:"transcriptPath,omitempty"`
	CWD            string `json:"cwd,omitempty"`
	ToolName       string `json:"toolName,omitempty"`
	Message        string `json:"message,omitempty"`
}

// Activity maps an event to the worker's coarse activity vocabulary
// (idle / thinking / running_tool / awaiting_approval). An event with no
// activity keeps the previous state.
func (p Payload) Activity() string {
	switch p.Event {
	case EventSessionStart, EventStop, EventSessionEnd:
		return "idle"
	case EventPromptSubmit, EventToolEnd:
		return "thinking"
	case EventToolStart:
		return "running_tool"
	case EventApproval:
		return "awaiting_approval"
	case EventCompact:
		return "thinking"
	}
	return ""
}

// nativePayload is the union of the fields the two CLIs send. Unknown fields
// are ignored, so a newer Agent build cannot break the reporter.
type nativePayload struct {
	HookEventName    string `json:"hook_event_name"`
	Event            string `json:"event"`
	Type             string `json:"type"`
	SessionID        string `json:"session_id"`
	TranscriptPath   string `json:"transcript_path"`
	CWD              string `json:"cwd"`
	ToolName         string `json:"tool_name"`
	Message          string `json:"message"`
	NotificationType string `json:"notification_type"`
}

// FromAgentPayload decodes one native hook payload. ok is false for a payload
// that carries no recognizable event, which the caller drops silently.
func FromAgentPayload(raw []byte) (Payload, bool) {
	var native nativePayload
	if len(raw) == 0 || json.Unmarshal(raw, &native) != nil {
		return Payload{}, false
	}
	name := firstNonEmpty(native.HookEventName, native.Event, native.Type)
	event, ok := EventForName(name)
	if !ok {
		return Payload{}, false
	}
	if event == EventApproval && compact(name) == "notification" && !looksLikeApproval(native) {
		// Claude also emits a Notification for "waiting for input" and for
		// plain notices; only a permission prompt may block GUI input. An
		// explicit PermissionRequest is never ambiguous.
		return Payload{}, false
	}
	return Payload{
		Event:          event,
		SessionID:      strings.TrimSpace(native.SessionID),
		TranscriptPath: strings.TrimSpace(native.TranscriptPath),
		CWD:            strings.TrimSpace(native.CWD),
		ToolName:       strings.TrimSpace(native.ToolName),
		Message:        strings.TrimSpace(native.Message),
	}, true
}

// EventForName maps a native event name to the normalized event. Names are
// compared with separators removed, so "PreToolUse", "pre-tool-use" and
// "pre_tool_use" are one event.
func EventForName(name string) (Event, bool) {
	switch compact(name) {
	case "sessionstart":
		return EventSessionStart, true
	case "userpromptsubmit", "promptsubmit":
		return EventPromptSubmit, true
	case "pretooluse", "toolstart", "preexec":
		return EventToolStart, true
	case "posttooluse", "toolend":
		return EventToolEnd, true
	case "permissionrequest", "approvalrequest", "notification":
		return EventApproval, true
	case "precompact", "postcompact", "compact":
		return EventCompact, true
	case "stop", "turncomplete", "taskcomplete":
		return EventStop, true
	case "sessionend":
		return EventSessionEnd, true
	}
	return "", false
}

// looksLikeApproval keeps Notification usable for permission prompts without
// treating every notice as a blocked turn.
func looksLikeApproval(native nativePayload) bool {
	text := strings.ToLower(native.Message + " " + native.NotificationType)
	for _, hint := range []string{"permission", "approval", "approve", "confirm", "allow"} {
		if strings.Contains(text, hint) {
			return true
		}
	}
	return false
}

func compact(name string) string {
	var builder strings.Builder
	for _, r := range strings.ToLower(name) {
		if r == '-' || r == '_' || r == ' ' || r == '.' || r == ':' {
			continue
		}
		builder.WriteRune(r)
	}
	return builder.String()
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}
