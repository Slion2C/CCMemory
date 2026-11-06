package claude

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	transcript "agentrepo/internal/agents/internal/transcript"
	sessions "agentrepo/internal/sessions"
)

// claudeAdapter understands the Claude Code transcript tree: one JSONL
// conversation per project directory below <home>/projects, named after the
// native session UUID. Sub-agent transcripts live in a deeper <session>/subagents
// directory and are never matched.
type Transcript struct{}

func TurnEnded(raw []byte) bool {
	var r struct {
		Type    string
		Message struct {
			Reason string `json:"stop_reason"`
		}
	}
	return json.Unmarshal(raw, &r) == nil && r.Type == "assistant" && r.Message.Reason == "end_turn"
}

func (Transcript) Name() string { return "claude" }

func (Transcript) RootDir(home string) string { return filepath.Join(home, "projects") }

// Match accepts exactly <project>/<session>.jsonl. Anything deeper (notably
// <session>/subagents/agent-*.jsonl) is a sub-agent transcript, not a session.
func (Transcript) Match(rel string) bool {
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if len(parts) != 2 || parts[0] == "" || parts[0] == "." {
		return false
	}
	return strings.HasSuffix(strings.ToLower(parts[1]), ".jsonl")
}

func (Transcript) ResumeArgs(id string) []string {
	if id == "" {
		return nil
	}
	return []string{"--resume", id}
}

// Titles returns no index: Claude keeps user-visible names in custom-title
// records inside the transcript itself.
func (Transcript) Titles(string) map[string]string { return nil }

// claudeRecordTypes lists the record types this release knows about. Records
// that carry no list/history information (queue bookkeeping, attachments,
// title bookkeeping, agent metadata, ...) are recognised and skipped silently;
// only genuinely unknown types raise an Unsupported warning.
var ClaudeRecordTypes = map[string]bool{
	"user":                  true,
	"assistant":             true,
	"system":                true,
	"summary":               true,
	"custom-title":          true,
	"ai-title":              true,
	"agent-name":            true,
	"agent-color":           true,
	"agent-setting":         true,
	"queue-operation":       true,
	"attachment":            true,
	"api-request":           true,
	"api-request-blob":      true,
	"api-request-shape":     true,
	"atis-latch":            true,
	"isolation-latch":       true,
	"last-prompt":           true,
	"mode":                  true,
	"memory-mode":           true,
	"isSidechain":           true,
	"file-history-snapshot": true,
	"file-history-delta":    true,
	"attribution-snapshot":  true,
	"history-suppression":   true,
	"pr-link":               true,
	"tools-used":            true,
	"cost-state":            true,
	"worktree-state":        true,
	"started":               true,
	"result":                true,
	"launched":              true,
	"compact_boundary":      true,
	"content-replacement":   true,
	"fork-context-ref":      true,
	"observer-ref":          true,
}

type claudeRecord struct {
	Type        string          `json:"type"`
	Timestamp   string          `json:"timestamp"`
	SessionID   string          `json:"sessionId"`
	CWD         string          `json:"cwd"`
	IsSidechain bool            `json:"isSidechain"`
	CustomTitle string          `json:"customTitle"`
	AITitle     string          `json:"aiTitle"`
	Message     json.RawMessage `json:"message"`
}

func (Transcript) Inspect(path string, size int64) (sessions.TranscriptInfo, []sessions.Warning, error) {
	lines, complete, err := transcript.ReadLines(path, size)
	if err != nil {
		return sessions.TranscriptInfo{}, nil, err
	}
	var info sessions.TranscriptInfo
	rec := transcript.NewRecording()
	if len(lines) == 0 && size > transcript.InspectWindow {
		// The first record is larger than the inspection window, so the
		// identity cannot be found. Warn about the oversized record rather
		// than pretending the file simply has no ID.
		rec.Oversized("256 KiB")
	}
	var customTitle, aiTitle, heuristic string
	sawConversation, sawMain := false, false

	for i, line := range lines {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var r claudeRecord
		if err := json.Unmarshal(line, &r); err != nil {
			// An unterminated final record is normally still being written.
			if i >= complete && i == len(lines)-1 {
				continue
			}
			rec.Problem(err, i+1)
			continue
		}
		if !ClaudeRecordTypes[r.Type] {
			rec.Unknown(r.Type, i+1)
			continue
		}
		if info.ID == "" && r.SessionID != "" {
			info.ID = r.SessionID
		}
		if info.CWD == "" && r.CWD != "" {
			info.CWD = r.CWD
		}
		switch r.Type {
		case "custom-title":
			if r.CustomTitle != "" {
				customTitle = r.CustomTitle
			}
		case "ai-title":
			if r.AITitle != "" && aiTitle == "" {
				aiTitle = r.AITitle
			}
		case "user", "assistant":
			sawConversation = true
			if r.IsSidechain {
				// Sidechain turns belong to a sub-agent conversation.
				continue
			}
			sawMain = true
			text, ok, err := claudeUserText(r.Message)
			if err != nil {
				rec.Corrupt(i + 1)
				continue
			}
			if r.Type == "user" && heuristic == "" && ok && transcript.GenuinePrompt(text) {
				heuristic = transcript.ShortTitle(text, 90)
			}
		}
	}
	if sawConversation && !sawMain {
		// A transcript made only of sidechain turns is a sub-agent one.
		return sessions.TranscriptInfo{Excluded: true}, nil, nil
	}
	info.Title = transcript.FirstNonEmpty(customTitle, aiTitle, heuristic)
	if info.ID == "" {
		return info, rec.Warnings(), sessions.ErrMissingSessionID
	}
	return info, rec.Warnings(), nil
}

// claudeUserText extracts the text of a genuine user message from a Claude
// message payload. A nil error with ok=false means the record simply carries
// no readable user text; a non-nil error means the payload shape is corrupt.
func claudeUserText(raw json.RawMessage) (string, bool, error) {
	var message struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	}
	if len(raw) == 0 {
		return "", false, nil
	}
	if err := json.Unmarshal(raw, &message); err != nil {
		return "", false, err
	}
	if message.Role != "" && message.Role != "user" {
		return "", false, nil
	}
	messages, _ := transcript.DecodeContent(message.Content, "user")
	parts := make([]string, 0, len(messages))
	for _, item := range messages {
		if item.Role == "user" && item.Text != "" {
			parts = append(parts, item.Text)
		}
	}
	if len(parts) == 0 {
		return "", false, nil
	}
	return strings.Join(parts, "\n"), true, nil
}

func (Transcript) Decode(line []byte) ([]sessions.Message, []sessions.Warning) {
	var r claudeRecord
	if err := json.Unmarshal(line, &r); err != nil {
		if sessions.JsonProblemKind(err) == sessions.Truncated {
			return nil, []sessions.Warning{sessions.NewTruncatedWarning()}
		}
		return nil, []sessions.Warning{sessions.NewCorruptWarning()}
	}
	if !ClaudeRecordTypes[r.Type] {
		return nil, []sessions.Warning{sessions.NewUnsupportedWarning(fmt.Sprintf("记录类型 %q", r.Type))}
	}
	if r.Type != "user" && r.Type != "assistant" {
		return nil, nil
	}
	if r.IsSidechain {
		// Sub-agent turns are excluded from the readable conversation.
		return nil, nil
	}

	var message struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(r.Message, &message); err != nil {
		return nil, []sessions.Warning{sessions.NewUnsupportedWarning("消息记录结构")}
	}
	role := message.Role
	if role != "user" && role != "assistant" {
		role = r.Type
	}
	messages, warnings := transcript.DecodeContent(message.Content, role)
	transcript.StampTime(messages, r.Timestamp)
	return messages, warnings
}
