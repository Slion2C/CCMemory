package pi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	command "agentrepo/internal/agents/command"
	transcript "agentrepo/internal/agents/internal/transcript"
	sessions "agentrepo/internal/sessions"
)

// RecordTypes lists the Pi session entry types this release understands.
// Entries that carry no readable conversation are recognised and skipped; only
// genuinely unknown types raise an Unsupported warning.
var RecordTypes = map[string]bool{
	"session":               true,
	"message":               true,
	"model_change":          true,
	"thinking_level_change": true,
	"usage":                 true,
	"compaction":            true,
	"branch_summary":        true,
	"custom":                true,
	"custom_message":        true,
	"context_edit":          true,
	"label":                 true,
	"session_info":          true,
}

// Transcript understands Pi's append-only JSONL session tree. A session is the
// native transcript itself: no materialization or CLI export is needed.
type Transcript struct{}

var (
	_ sessions.TranscriptAdapter     = Transcript{}
	_ sessions.SessionIDValidator    = Transcript{}
	_ sessions.NewSessionIDGenerator = Transcript{}
)

func (Transcript) Name() string { return Agent }

func (Transcript) RootDir(home string) string { return SessionRoot(home) }

// Match accepts exactly <encoded-cwd>/<session>.jsonl.
func (Transcript) Match(rel string) bool {
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if len(parts) != 2 {
		return false
	}
	dir := parts[0]
	if !strings.HasPrefix(dir, "--") || !strings.HasSuffix(dir, "--") {
		return false
	}
	return strings.HasSuffix(strings.ToLower(parts[1]), ".jsonl")
}

func (Transcript) Titles(string) map[string]string { return nil }

func (Transcript) CLI() command.CLI { return CLI }

// ResumeArgs uses --session-id, which opens the exact project session or
// creates it when absent. A managed launch always pre-assigns an ID, so
// --session (open-only) would fail before the first native file exists.
func (Transcript) ResumeArgs(id string) []string {
	if id == "" {
		return nil
	}
	return []string{"--session-id", id}
}

func (Transcript) ValidSessionID(id string) bool { return ValidSessionID(id) }

// NewSessionID mints an unused identity for a managed launch. Pi accepts it via
// --session-id, so a new session can be bound without guessing.
func (Transcript) NewSessionID() (string, bool) {
	id, err := NewSessionID()
	return id, err == nil
}

func (Transcript) DeriveTurnState(tail []byte) sessions.TurnState { return DeriveTurnState(tail) }

type sessionEntry struct {
	Type       string          `json:"type"`
	Version    int             `json:"version,omitempty"`
	ID         string          `json:"id,omitempty"`
	CWD        string          `json:"cwd,omitempty"`
	Timestamp  string          `json:"timestamp,omitempty"`
	Name       string          `json:"name,omitempty"`
	Message    json.RawMessage `json:"message,omitempty"`
	Summary    string          `json:"summary,omitempty"`
	Content    json.RawMessage `json:"content,omitempty"`
	Display    *bool           `json:"display,omitempty"`
	CustomType string          `json:"customType,omitempty"`
}

const maxDerivedText = 64 << 10

type messageRecord struct {
	Role         string          `json:"role"`
	Content      json.RawMessage `json:"content,omitempty"`
	Timestamp    float64         `json:"timestamp,omitempty"`
	StopReason   string          `json:"stopReason,omitempty"`
	ToolCallID   string          `json:"toolCallId,omitempty"`
	ToolName     string          `json:"toolName,omitempty"`
	IsError      bool            `json:"isError,omitempty"`
	Command      string          `json:"command,omitempty"`
	Output       string          `json:"output,omitempty"`
	Display      *bool           `json:"display,omitempty"`
	CustomType   string          `json:"customType,omitempty"`
	ErrorMessage string          `json:"errorMessage,omitempty"`
}

// TurnEnded reports whether raw is an assistant message that finished a turn.
// toolUse and pending keep the turn open; stop, length, error and aborted are
// terminal for Pi's agent loop.
func TurnEnded(raw []byte) bool {
	var entry sessionEntry
	if json.Unmarshal(raw, &entry) != nil || entry.Type != "message" {
		return false
	}
	var message messageRecord
	if json.Unmarshal(entry.Message, &message) != nil || message.Role != "assistant" {
		return false
	}
	switch message.StopReason {
	case "stop", "length", "error", "aborted":
		return true
	default:
		return false
	}
}

// DeriveTurnState infers the coarse activity of the newest turn from the tail
// of a session file. It only reports what the records prove.
func DeriveTurnState(tail []byte) sessions.TurnState {
	lines := bytes.Split(tail, []byte("\n"))
	for i := len(lines) - 1; i >= 0; i-- {
		line := bytes.TrimSpace(lines[i])
		if len(line) == 0 {
			continue
		}
		var entry sessionEntry
		if json.Unmarshal(line, &entry) != nil {
			continue
		}
		switch entry.Type {
		case "session", "compaction", "branch_summary", "session_info":
			return sessions.TurnIdle
		case "message":
			var message messageRecord
			if json.Unmarshal(entry.Message, &message) != nil {
				continue
			}
			switch message.Role {
			case "user", "toolResult":
				return sessions.TurnThinking
			case "assistant":
				var blocks []struct {
					Type string `json:"type"`
				}
				if json.Unmarshal(message.Content, &blocks) == nil {
					for _, block := range blocks {
						if block.Type == "toolCall" {
							return sessions.TurnRunningTool
						}
					}
				}
				if message.StopReason == "pending" || message.StopReason == "toolUse" {
					return sessions.TurnThinking
				}
				return sessions.TurnIdle
			default:
				continue
			}
		default:
			continue
		}
	}
	return sessions.TurnIdle
}

func (Transcript) Inspect(path string, size int64) (sessions.TranscriptInfo, []sessions.Warning, error) {
	lines, complete, err := transcript.ReadLines(path, size)
	if err != nil {
		return sessions.TranscriptInfo{}, nil, err
	}
	var info sessions.TranscriptInfo
	rec := transcript.NewRecording()
	if len(lines) == 0 && size > transcript.InspectWindow {
		rec.Oversized("256 KiB")
	}

	explicitTitle, heuristic := "", ""
	for i, line := range lines {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var entry sessionEntry
		if err := json.Unmarshal(line, &entry); err != nil {
			if i >= complete && i == len(lines)-1 {
				continue
			}
			rec.Problem(err, i+1)
			continue
		}
		if !RecordTypes[entry.Type] {
			rec.Unknown(entry.Type, i+1)
			continue
		}
		switch entry.Type {
		case "session":
			if info.ID == "" && entry.ID != "" {
				info.ID = entry.ID
			}
			if info.CWD == "" && entry.CWD != "" {
				info.CWD = entry.CWD
			}
		case "session_info":
			// Pi uses the latest session_info, including an explicit clear.
			explicitTitle = strings.TrimSpace(entry.Name)
		case "message":
			text, ok := userText(entry.Message)
			if ok && heuristic == "" && transcript.GenuinePrompt(text) {
				heuristic = transcript.ShortTitle(text, 90)
			}
		}
	}
	info.Title = transcript.FirstNonEmpty(explicitTitle, heuristic)
	if info.ID == "" {
		return info, rec.Warnings(), sessions.ErrMissingSessionID
	}
	return info, rec.Warnings(), nil
}

// userText returns genuine user text from one message entry. Tool results and
// system messages are not prompts.
func userText(raw json.RawMessage) (string, bool) {
	var message messageRecord
	if json.Unmarshal(raw, &message) != nil || message.Role != "user" {
		return "", false
	}
	var plain string
	if json.Unmarshal(message.Content, &plain) == nil {
		return plain, plain != ""
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(message.Content, &blocks) != nil {
		return "", false
	}
	parts := make([]string, 0, len(blocks))
	for _, block := range blocks {
		if block.Type == "text" && block.Text != "" {
			parts = append(parts, block.Text)
		}
	}
	if len(parts) == 0 {
		return "", false
	}
	return strings.Join(parts, "\n"), true
}

func (Transcript) Decode(line []byte) ([]sessions.Message, []sessions.Warning) {
	var entry sessionEntry
	if err := json.Unmarshal(line, &entry); err != nil {
		return nil, []sessions.Warning{jsonDecodeWarning(err)}
	}
	switch entry.Type {
	case "session", "model_change", "thinking_level_change", "usage", "custom", "context_edit", "label", "session_info":
		return nil, nil
	case "compaction", "branch_summary":
		text := "对话已压缩"
		if entry.Type == "branch_summary" {
			text = "分支摘要"
		}
		return []sessions.Message{{
			Role: "system",
			Text: text,
			Time: entry.Timestamp,
			Meta: transcript.NoticeMeta(text),
		}}, nil
	case "custom_message":
		if entry.Display != nil && !*entry.Display {
			return nil, nil
		}
		decoded, warn := transcript.DecodeContent(entry.Content, "user")
		transcript.StampTime(decoded, entry.Timestamp)
		return decoded, warn
	case "message":
		return decodeMessage(entry)
	default:
		if !RecordTypes[entry.Type] {
			return nil, []sessions.Warning{sessions.NewUnsupportedWarning(fmt.Sprintf("记录类型 %q", entry.Type))}
		}
		return nil, nil
	}
}

func decodeMessage(entry sessionEntry) ([]sessions.Message, []sessions.Warning) {
	var message messageRecord
	if err := json.Unmarshal(entry.Message, &message); err != nil {
		return nil, []sessions.Warning{sessions.NewUnsupportedWarning("消息记录结构")}
	}
	stamp := stampFor(entry.Timestamp, message.Timestamp)

	var messages []sessions.Message
	var warnings []sessions.Warning
	switch message.Role {
	case "user":
		decoded, warn := transcript.DecodeContent(message.Content, "user")
		messages = append(messages, decoded...)
		warnings = append(warnings, warn...)
	case "assistant":
		decoded, warn := decodeAssistantContent(message.Content)
		if len(decoded) == 0 && message.StopReason == "error" && strings.TrimSpace(message.ErrorMessage) != "" {
			decoded = append(decoded, sessions.Message{Role: "assistant", Text: boundText(message.ErrorMessage)})
		}
		messages = append(messages, decoded...)
		warnings = append(warnings, warn...)
	case "toolResult":
		decoded, warn := transcript.DecodeContent(message.Content, "tool")
		for i := range decoded {
			decoded[i].Text = boundText(decoded[i].Text)
			decoded[i].Meta = transcript.ToolResultMeta(message.ToolCallID, message.IsError, message.Content)
		}
		messages = append(messages, decoded...)
		warnings = append(warnings, warn...)
	case "system":
		// Pi persists the system prompt and its patches; they are not part of
		// the readable conversation.
		return nil, nil
	case "bashExecution":
		text := bashExecutionText(message.Command, message.Output)
		if text != "" {
			messages = append(messages, sessions.Message{Role: "user", Text: text})
		}
	case "custom":
		if message.Display == nil || *message.Display {
			decoded, _ := transcript.DecodeContent(message.Content, "user")
			messages = append(messages, decoded...)
		}
	case "branchSummary":
		text := "分支摘要"
		messages = append(messages, sessions.Message{Role: "system", Text: text, Meta: transcript.NoticeMeta(text)})
	case "compactionSummary":
		text := "对话已压缩"
		messages = append(messages, sessions.Message{Role: "system", Text: text, Meta: transcript.NoticeMeta(text)})
	default:
		return nil, []sessions.Warning{sessions.NewUnsupportedWarning(fmt.Sprintf("消息角色 %q", message.Role))}
	}
	transcript.StampTime(messages, stamp)
	return messages, warnings
}

func decodeAssistantContent(raw json.RawMessage) ([]sessions.Message, []sessions.Warning) {
	var blocks []struct {
		Type      string          `json:"type"`
		Text      string          `json:"text"`
		Thinking  string          `json:"thinking"`
		ID        string          `json:"id"`
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return nil, []sessions.Warning{sessions.NewUnsupportedWarning("助手消息内容结构")}
	}
	var messages []sessions.Message
	var warnings []sessions.Warning
	for _, block := range blocks {
		switch block.Type {
		case "text":
			if block.Text != "" {
				messages = append(messages, sessions.Message{Role: "assistant", Text: block.Text})
			}
		case "thinking":
			// Internal reasoning is deliberately not part of the readable view.
		case "toolCall":
			messages = append(messages, sessions.Message{
				Role: "assistant",
				Meta: transcript.ToolCallMeta(block.ID, block.Name, block.Arguments),
			})
		case "image":
			messages = append(messages, sessions.Message{Role: "assistant", Text: "[图片附件：请在原生 Agent 中查看]"})
		default:
			warnings = append(warnings, sessions.NewUnsupportedWarning(fmt.Sprintf("助手内容块类型 %q", block.Type)))
		}
	}
	return messages, warnings
}

func bashExecutionText(command, output string) string {
	command = strings.TrimSpace(command)
	if command == "" {
		return ""
	}
	text := "! " + command
	if output = strings.TrimRight(output, "\r\n"); output != "" {
		text += "\n" + output
	}
	return boundText(text)
}

func boundText(s string) string {
	if len(s) <= maxDerivedText {
		return s
	}
	return s[:maxDerivedText]
}

func stampFor(entryStamp string, millis float64) string {
	if entryStamp != "" {
		return entryStamp
	}
	if millis > 0 {
		return time.UnixMilli(int64(millis)).UTC().Format(time.RFC3339)
	}
	return ""
}

func jsonDecodeWarning(err error) sessions.Warning {
	if sessions.JsonProblemKind(err) == sessions.Truncated {
		return sessions.NewTruncatedWarning()
	}
	return sessions.NewCorruptWarning()
}
