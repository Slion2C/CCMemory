package grok

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"time"

	command "agentrepo/internal/agents/command"
	transcript "agentrepo/internal/agents/internal/transcript"
	sessions "agentrepo/internal/sessions"
)

// RecordTypes lists the Grok session update types recognized by Decode.
// Recognized bookkeeping records carry no conversation and are skipped
// silently; only genuinely unknown types raise an Unsupported warning. The
// xAI-specific values come from the CLI's SessionUpdate enum and are
// non-exhaustive by design, so new bookkeeping records stay quiet.
var RecordTypes = map[string]bool{
	// ACP conversation updates.
	"user_message_chunk":    true,
	"user_message":          true,
	"agent_message_chunk":   true,
	"agent_message":         true,
	"agent_thought_chunk":   true,
	"tool_call":             true,
	"tool_call_update":      true,
	"tool_call_delta_chunk": true,
	"plan":                  true,
	"plan_executing":        true,
	// ACP session bookkeeping.
	"available_commands_update": true,
	"current_mode_update":       true,
	"config_option_update":      true,
	"session_info_update":       true,
	"usage":                     true,
	"end":                       true,
	"error":                     true,
	// xAI turn, retry and response boundaries.
	"turn_completed":          true,
	"retry_state":             true,
	"response_started":        true,
	"reasoning_completed":     true,
	"response_completed":      true,
	"stop":                    true,
	"context_usage_pct":       true,
	"auto_continue_completed": true,
	// xAI compaction, memory, hooks and lifecycle bookkeeping.
	"auto_compact_started":      true,
	"auto_compact_completed":    true,
	"auto_compact_failed":       true,
	"auto_compact_cancelled":    true,
	"auto_compact_suppressed":   true,
	"compaction_checkpoint":     true,
	"compaction_recorded":       true,
	"memory_flush_started":      true,
	"memory_flush_completed":    true,
	"memory_dream_queued":       true,
	"memory_dream_started":      true,
	"memory_dream_completed":    true,
	"memory_session_saved":      true,
	"memory_browse":             true,
	"hook_execution":            true,
	"hook_annotation":           true,
	"hook_run_started":          true,
	"hooks_changed":             true,
	"plugins_changed":           true,
	"plugin_updates_installed":  true,
	"session_status":            true,
	"session_summary_generated": true,
	"session_recap_unavailable": true,
	"session_ended":             true,
	// xAI task, subagent, workflow and UI bookkeeping.
	"rewind_marker":           true,
	"task_completed":          true,
	"subagent_spawned":        true,
	"subagent_progress":       true,
	"subagent_finished":       true,
	"task_backgrounded":       true,
	"background_tasks":        true,
	"scheduled_task_created":  true,
	"scheduled_task_fired":    true,
	"scheduled_task_deleted":  true,
	"monitor_event":           true,
	"model_auto_switched":     true,
	"model_changed":           true,
	"image_compressed":        true,
	"image_dropped":           true,
	"links_left_out":          true,
	"resume_notice":           true,
	"workflow_updated":        true,
	"pending_interaction":     true,
	"interaction_resolved":    true,
	"plan_kept":               true,
	"plan_cleared":            true,
	"diff_review":             true,
	"login_refused":           true,
	"backend_responsive":      true,
	"feedback_request":        true,
	"relay_sync_status":       true,
	"auto_recovery_started":   true,
	"auto_recovery_exhausted": true,
}

// Transcript understands Grok's append-only ACP updates.jsonl session stream.
type Transcript struct{}

var (
	_ sessions.TranscriptAdapter  = Transcript{}
	_ sessions.SessionIDValidator = Transcript{}
)

func (Transcript) Name() string { return Agent }

func (Transcript) RootDir(home string) string { return SessionRoot(home) }

// Match accepts <encoded-cwd>/<session-id>/updates.jsonl.
func (Transcript) Match(rel string) bool {
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if len(parts) != 3 {
		return false
	}
	return ValidSessionID(parts[1]) && parts[2] == updatesFileName
}

func (Transcript) Titles(string) map[string]string { return nil }

func (Transcript) CLI() command.CLI { return CLI }

// ResumeArgs returns the CLI flags to resume an existing Grok session by ID.
func (Transcript) ResumeArgs(id string) []string {
	if id == "" {
		return nil
	}
	return []string{"--resume", id}
}

func (Transcript) ValidSessionID(id string) bool { return ValidSessionID(id) }

func (Transcript) DeriveTurnState(tail []byte) sessions.TurnState { return DeriveTurnState(tail) }

type updateEnvelope struct {
	Timestamp   int64           `json:"timestamp,omitempty"`
	TimestampUs int64           `json:"timestamp_us,omitempty"`
	Method      string          `json:"method,omitempty"`
	Type        string          `json:"type,omitempty"`
	Params      json.RawMessage `json:"params,omitempty"`
}

type updateParams struct {
	SessionUpdate string          `json:"sessionUpdate,omitempty"`
	Update        json.RawMessage `json:"update,omitempty"`
}

type updatePayload struct {
	SessionUpdate string          `json:"sessionUpdate,omitempty"`
	Content       json.RawMessage `json:"content,omitempty"`
	ToolCallID    string          `json:"toolCallId,omitempty"`
	ToolName      string          `json:"toolName,omitempty"`
	Title         string          `json:"title,omitempty"`
	Kind          string          `json:"kind,omitempty"`
	Status        string          `json:"status,omitempty"`
	RawInput      json.RawMessage `json:"rawInput,omitempty"`
	RawOutput     json.RawMessage `json:"rawOutput,omitempty"`
	CWD           string          `json:"cwd,omitempty"`
}

func parseUpdatePayload(raw []byte) (updateEnvelope, updatePayload, bool) {
	var env updateEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return updateEnvelope{}, updatePayload{}, false
	}
	if len(env.Params) == 0 {
		var direct updatePayload
		if err := json.Unmarshal(raw, &direct); err == nil && direct.SessionUpdate != "" {
			return env, direct, true
		}
		return env, updatePayload{}, false
	}
	var params updateParams
	if err := json.Unmarshal(env.Params, &params); err != nil {
		return env, updatePayload{}, false
	}
	target := env.Params
	if len(params.Update) > 0 {
		target = params.Update
	}
	var payload updatePayload
	if err := json.Unmarshal(target, &payload); err != nil {
		return env, updatePayload{}, false
	}
	if payload.SessionUpdate == "" {
		payload.SessionUpdate = params.SessionUpdate
	}
	return env, payload, payload.SessionUpdate != ""
}

// TurnEnded reports whether raw marks a completed Grok turn boundary.
func TurnEnded(raw []byte) bool {
	env, payload, ok := parseUpdatePayload(raw)
	if !ok {
		return env.Type == "usage" || env.Type == "end" || env.Type == "error"
	}
	switch payload.SessionUpdate {
	case "turn_completed", "response_completed", "stop", "session_ended", "usage", "end":
		return true
	case "agent_message_chunk", "agent_message":
		return true
	case "tool_call_update":
		st := strings.ToLower(strings.TrimSpace(payload.Status))
		return st == "completed" || st == "failed"
	default:
		return false
	}
}

// DeriveTurnState inspects the tail of updates.jsonl to infer live turn state.
func DeriveTurnState(tail []byte) sessions.TurnState {
	lines := bytes.Split(tail, []byte("\n"))
	for _, raw := range slices.Backward(lines) {
		line := bytes.TrimSpace(raw)
		if len(line) == 0 {
			continue
		}
		env, payload, ok := parseUpdatePayload(line)
		if !ok {
			if env.Type == "usage" || env.Type == "end" || env.Type == "error" {
				return sessions.TurnIdle
			}
			continue
		}
		switch payload.SessionUpdate {
		case "tool_call":
			st := strings.ToLower(strings.TrimSpace(payload.Status))
			if st == "completed" || st == "failed" {
				return sessions.TurnIdle
			}
			return sessions.TurnRunningTool
		case "tool_call_update":
			st := strings.ToLower(strings.TrimSpace(payload.Status))
			if st == "completed" || st == "failed" {
				return sessions.TurnIdle
			}
			return sessions.TurnRunningTool
		case "agent_thought_chunk":
			return sessions.TurnThinking
		case "retry_state", "response_started", "reasoning_completed", "plan_executing", "auto_compact_started":
			return sessions.TurnThinking
		case "turn_completed", "response_completed", "stop", "session_ended", "agent_message_chunk", "agent_message", "usage", "end":
			return sessions.TurnIdle
		case "user_message_chunk", "user_message":
			return sessions.TurnThinking
		}
	}
	return sessions.TurnIdle
}

// Inspect reads session identity, cwd and title from updates.jsonl and its
// sibling summary.json / group .cwd metadata.
func (Transcript) Inspect(path string, size int64) (sessions.TranscriptInfo, []sessions.Warning, error) {
	sessionDir := filepath.Dir(path)
	id := filepath.Base(sessionDir)
	if !ValidSessionID(id) {
		return sessions.TranscriptInfo{}, nil, sessions.ErrMissingSessionID
	}
	info := sessions.TranscriptInfo{ID: id}
	if sum, err := ReadSummary(filepath.Join(sessionDir, summaryFileName)); err == nil {
		if sid := sum.resolvedID(); ValidSessionID(sid) {
			info.ID = sid
		}
		info.CWD = sum.resolvedCWD()
		info.Title = sum.resolvedTitle()
	}
	if info.CWD == "" {
		info.CWD = readGroupCWD(filepath.Dir(sessionDir))
	}

	lines, complete, err := transcript.ReadLines(path, size)
	if err != nil {
		return info, nil, err
	}
	rec := transcript.NewRecording()
	if len(lines) == 0 && size > transcript.InspectWindow {
		rec.Oversized("256 KiB")
	}
	heuristic := ""
	for i, line := range lines {
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			continue
		}
		if !json.Valid(trimmed) {
			if i >= complete && i == len(lines)-1 {
				continue
			}
			rec.Problem(json.Unmarshal(trimmed, new(any)), i+1)
			continue
		}
		if _, payload, ok := parseUpdatePayload(trimmed); ok {
			if info.CWD == "" && payload.CWD != "" {
				info.CWD = payload.CWD
			}
			if heuristic == "" && (payload.SessionUpdate == "user_message_chunk" || payload.SessionUpdate == "user_message") {
				if text := extractUpdateText(payload.Content); transcript.GenuinePrompt(text) {
					heuristic = transcript.ShortTitle(text, 90)
				}
			}
		}
	}
	if info.Title == "" {
		info.Title = heuristic
	}
	if info.CWD == "" {
		groupName := filepath.Base(filepath.Dir(sessionDir))
		if decoded, err := url.PathUnescape(groupName); err == nil && decoded != "" && decoded != groupName {
			info.CWD = filepath.Clean(decoded)
		}
	}
	return info, rec.Warnings(), nil
}

// Decode converts one updates.jsonl line into displayable messages.
func (Transcript) Decode(line []byte) ([]sessions.Message, []sessions.Warning) {
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 {
		return nil, nil
	}
	if !json.Valid(trimmed) {
		return nil, []sessions.Warning{sessions.NewCorruptWarning()}
	}
	env, payload, ok := parseUpdatePayload(trimmed)
	if !ok {
		if env.Type != "" && RecordTypes[env.Type] {
			return nil, nil
		}
		if env.Method == "" && env.Type == "" {
			return nil, []sessions.Warning{sessions.NewUnsupportedWarning("未知 Grok 记录")}
		}
		return nil, nil
	}
	if !RecordTypes[payload.SessionUpdate] {
		return nil, []sessions.Warning{sessions.NewUnsupportedWarning(fmt.Sprintf("记录类型 %q", payload.SessionUpdate))}
	}

	var msgs []sessions.Message
	switch payload.SessionUpdate {
	case "user_message_chunk", "user_message":
		if text := extractUpdateText(payload.Content); strings.TrimSpace(text) != "" {
			msgs = append(msgs, sessions.Message{Role: "user", Text: text})
		}
	case "agent_message_chunk", "agent_message":
		if text := extractUpdateText(payload.Content); strings.TrimSpace(text) != "" {
			msgs = append(msgs, sessions.Message{Role: "assistant", Text: text})
		}
	case "agent_thought_chunk":
		return nil, nil
	case "tool_call":
		name := transcript.FirstNonEmpty(payload.ToolName, payload.Title, payload.Kind, "tool")
		msgs = append(msgs, sessions.Message{
			Role: "assistant",
			Meta: transcript.ToolCallMeta(payload.ToolCallID, name, payload.RawInput),
		})
	case "tool_call_update":
		st := strings.ToLower(strings.TrimSpace(payload.Status))
		if st == "completed" || st == "failed" {
			text := extractToolResultText(payload.RawOutput, payload.Content)
			msgs = append(msgs, sessions.Message{
				Role: "assistant",
				Text: text,
				Meta: transcript.ToolResultMeta(payload.ToolCallID, st == "failed", nil),
			})
		}
	}

	if len(msgs) > 0 {
		if stamp := formatEnvelopeTime(env); stamp != "" {
			transcript.StampTime(msgs, stamp)
		}
	}
	return msgs, nil
}

func formatEnvelopeTime(env updateEnvelope) string {
	if env.TimestampUs > 0 {
		return time.UnixMicro(env.TimestampUs).UTC().Format(time.RFC3339Nano)
	}
	if env.Timestamp > 0 {
		return time.Unix(env.Timestamp, 0).UTC().Format(time.RFC3339)
	}
	return ""
}

func extractUpdateText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var asString string
	if json.Unmarshal(raw, &asString) == nil {
		return asString
	}
	var block struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &block) == nil && block.Text != "" {
		return block.Text
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) == nil && len(blocks) > 0 {
		var b strings.Builder
		for _, item := range blocks {
			if item.Text != "" {
				b.WriteString(item.Text)
			}
		}
		return b.String()
	}
	return ""
}

func extractToolResultText(rawOutput, content json.RawMessage) string {
	if text := extractUpdateText(rawOutput); text != "" {
		return text
	}
	if len(rawOutput) > 0 && string(rawOutput) != "null" {
		return string(rawOutput)
	}
	return extractUpdateText(content)
}
