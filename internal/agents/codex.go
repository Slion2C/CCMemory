package agents

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// codexAdapter understands the Codex CLI transcript tree: one JSONL file per
// conversation below <home>/sessions, optionally indexed by
// <home>/session_index.jsonl for user-visible names.
type codexAdapter struct{}

func (codexAdapter) Name() string { return "codex" }

func (codexAdapter) RootDir(home string) string { return filepath.Join(home, "sessions") }

func (codexAdapter) Match(rel string) bool {
	return strings.HasSuffix(strings.ToLower(filepath.ToSlash(rel)), ".jsonl")
}

func (codexAdapter) ResumeArgs(id string) []string {
	if id == "" {
		return nil
	}
	return []string{"resume", id}
}

// codexRecordTypes lists the record types this release knows about. Recognised
// records that carry no list/history information are skipped silently; only
// genuinely unknown types raise an Unsupported warning. The extra entries were
// taken from the rollout enum of current Codex builds and observed sessions, so
// new bookkeeping records do not look like broken files.
var codexRecordTypes = map[string]bool{
	"session_meta":                       true,
	"response_item":                      true,
	"event_msg":                          true,
	"turn_context":                       true,
	"compacted":                          true,
	"token_usage_record":                 true,
	"world_state":                        true,
	"inter_agent_communication_metadata": true,
	"retained_context":                   true,
	"security_risk_score":                true,
	"realtime_item":                      true,
	"replacement_history":                true,
	"replacement_history_metadata":       true,
	"guardian_history":                   true,
	"guardian_metadata":                  true,
	"mcp_resource_origins":               true,
	"resume_metadata":                    true,
	"trigger_turn":                       true,
	"user_instructions":                  true,
	"assistant_context":                  true,
}

type codexRecord struct {
	Type      string          `json:"type"`
	Timestamp string          `json:"timestamp"`
	Payload   json.RawMessage `json:"payload"`
}

// Titles reads the optional user-visible names from session_index.jsonl. It is
// best-effort: a missing or broken index must never hide real sessions.
func (codexAdapter) Titles(home string) map[string]string {
	out := map[string]string{}
	path := filepath.Join(home, "session_index.jsonl")
	st, err := os.Lstat(path)
	if err != nil || st.Mode()&os.ModeSymlink != 0 || !st.Mode().IsRegular() {
		return out
	}
	f, err := os.Open(path)
	if err != nil {
		return out
	}
	defer f.Close()

	scan := bufio.NewScanner(io.LimitReader(f, maxLine))
	scan.Buffer(make([]byte, 4096), maxLine)
	for scan.Scan() {
		var title struct {
			ID   string `json:"id"`
			Name string `json:"thread_name"`
		}
		if json.Unmarshal(scan.Bytes(), &title) == nil && title.ID != "" && title.Name != "" {
			out[title.ID] = title.Name
		}
	}
	return out
}

func (codexAdapter) Inspect(path string, size int64) (Info, []Warning, error) {
	lines, complete, err := readLines(path, size)
	if err != nil {
		return Info{}, nil, err
	}
	var info Info
	rec := newRecording()
	if len(lines) == 0 && size > inspectWindow {
		// The very first record is larger than the inspection window, so even
		// the identity is unreachable. Report the real cause instead of only a
		// generic missing-ID error; the file itself stays untouched.
		rec.oversized("256 KiB")
	}
	for i, line := range lines {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var r codexRecord
		if err := json.Unmarshal(line, &r); err != nil {
			// An unterminated final record is normally still being written.
			if i >= complete && i == len(lines)-1 {
				continue
			}
			rec.problem(err, i+1)
			continue
		}
		if !codexRecordTypes[r.Type] {
			rec.unknown(r.Type, i+1)
			continue
		}
		switch r.Type {
		case "session_meta":
			var meta struct {
				ID     string          `json:"id"`
				CWD    string          `json:"cwd"`
				Source json.RawMessage `json:"source"`
			}
			if err := json.Unmarshal(r.Payload, &meta); err != nil {
				rec.corrupt(i + 1)
				continue
			}
			if strings.Contains(strings.ToLower(string(meta.Source)), "subagent") {
				// Sub-agent transcripts are internal and never listed.
				return Info{Excluded: true}, nil, nil
			}
			if meta.ID != "" {
				info.ID = meta.ID
			}
			if meta.CWD != "" {
				info.CWD = meta.CWD
			}
		case "response_item":
			var item struct {
				Type string `json:"type"`
			}
			if err := json.Unmarshal(r.Payload, &item); err != nil {
				rec.corrupt(i + 1)
				continue
			}
			if info.Title == "" {
				if text, ok := codexUserText(r.Payload); ok && genuinePrompt(text) {
					info.Title = shortTitle(text, 90)
				}
			}
		}
	}
	if info.ID == "" {
		return info, rec.warnings(), ErrMissingSessionID
	}
	return info, rec.warnings(), nil
}

// codexUserText extracts the text of a genuine user message from a Codex
// response_item payload.
func codexUserText(payload json.RawMessage) (string, bool) {
	var item struct {
		Type    string          `json:"type"`
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(payload, &item) != nil || item.Type != "message" || item.Role != "user" {
		return "", false
	}
	messages, _ := decodeContent(item.Content, "user")
	parts := make([]string, 0, len(messages))
	for _, message := range messages {
		if message.Role == "user" && message.Text != "" {
			parts = append(parts, message.Text)
		}
	}
	if len(parts) == 0 {
		return "", false
	}
	return strings.Join(parts, "\n"), true
}

func (codexAdapter) Decode(line []byte) ([]Message, []Warning) {
	var r codexRecord
	if err := json.Unmarshal(line, &r); err != nil {
		if jsonProblemKind(err) == Truncated {
			return nil, []Warning{NewTruncatedWarning()}
		}
		return nil, []Warning{NewCorruptWarning()}
	}
	if !codexRecordTypes[r.Type] {
		return nil, []Warning{NewUnsupportedWarning(fmt.Sprintf("记录类型 %q", r.Type))}
	}
	if r.Type != "response_item" {
		return nil, nil
	}

	var item struct {
		Type      string          `json:"type"`
		Role      string          `json:"role"`
		Content   json.RawMessage `json:"content"`
		Name      string          `json:"name"`
		Arguments string          `json:"arguments"`
		Input     json.RawMessage `json:"input"`
		Output    json.RawMessage `json:"output"`
	}
	if err := json.Unmarshal(r.Payload, &item); err != nil {
		return nil, []Warning{NewCorruptWarning()}
	}

	var messages []Message
	var warnings []Warning
	switch item.Type {
	case "message":
		if item.Role != "user" && item.Role != "assistant" {
			return nil, nil
		}
		messages, warnings = decodeContent(item.Content, item.Role)
	case "function_call":
		if text := toolText(item.Name, item.Arguments); text != "" {
			messages = []Message{{Role: "tool", Text: text}}
		}
	case "function_call_output":
		if text := rawText(item.Output); text != "" {
			messages = []Message{{Role: "tool", Text: text}}
		}
	case "custom_tool_call":
		if text := toolText(item.Name, rawText(item.Input)); text != "" {
			messages = []Message{{Role: "tool", Text: text}}
		}
	case "custom_tool_call_output":
		if text := rawText(item.Output); text != "" {
			messages = []Message{{Role: "tool", Text: text}}
		}
	case "reasoning":
		// Internal reasoning is deliberately not part of the readable view.
	default:
		warnings = append(warnings, NewUnsupportedWarning(fmt.Sprintf("response_item 类型 %q", item.Type)))
	}
	stampTime(messages, r.Timestamp)
	return messages, warnings
}

// toolText renders a tool call as "name\narguments" for the transcript view.
func toolText(name, arguments string) string {
	name = strings.TrimSpace(name)
	arguments = strings.TrimSpace(arguments)
	switch {
	case name == "":
		return arguments
	case arguments == "":
		return name
	default:
		return name + "\n" + arguments
	}
}
