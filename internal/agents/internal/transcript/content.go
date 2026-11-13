package transcript

import (
	"encoding/json"
	"fmt"
	"strings"

	sessions "agentrepo/internal/sessions"
)

// contentBlock is the shared shape of rich message content in both native
// formats. Fields that are absent stay empty. ID/ToolUseID/IsError carry the
// tool correlation a structured view pairs on.
type contentBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Name      string          `json:"name"`
	ID        string          `json:"id"`
	ToolUseID string          `json:"tool_use_id"`
	Input     json.RawMessage `json:"input"`
	Content   json.RawMessage `json:"content"`
	IsError   bool            `json:"is_error"`
}

// decodeContent turns a native message content value into displayable
// messages. Both formats either store a plain string or an array of blocks.
// Unknown block types become an Unsupported warning instead of breaking the
// surrounding history.
func DecodeContent(content json.RawMessage, defaultRole string) ([]sessions.Message, []sessions.Warning) {
	var plain string
	if err := json.Unmarshal(content, &plain); err == nil {
		if plain == "" {
			return nil, nil
		}
		return []sessions.Message{{Role: defaultRole, Text: plain}}, nil
	}
	var blocks []contentBlock
	if err := json.Unmarshal(content, &blocks); err != nil {
		return nil, []sessions.Warning{sessions.NewUnsupportedWarning("消息内容结构")}
	}
	var messages []sessions.Message
	var warnings []sessions.Warning
	for _, block := range blocks {
		switch block.Type {
		case "input_text", "output_text", "text":
			if block.Text != "" {
				messages = append(messages, sessions.Message{Role: defaultRole, Text: block.Text})
			}
		case "tool_use", "custom_tool_call":
			text := strings.TrimSpace(block.Name)
			if raw := RawText(block.Input); raw != "" {
				if text != "" {
					text += "\n"
				}
				text += raw
			}
			if text != "" {
				messages = append(messages, sessions.Message{
					Role: "tool",
					Text: text,
					Meta: ToolCallMeta(block.ID, block.Name, block.Input),
				})
			}
		case "tool_result", "custom_tool_call_output":
			if text := RawText(block.Content); text != "" {
				messages = append(messages, sessions.Message{
					Role: "tool",
					Text: text,
					Meta: ToolResultMeta(block.ToolUseID, block.IsError, block.Content),
				})
			}
		case "thinking", "reasoning", "redacted_thinking":
			// Internal reasoning is deliberately not part of the readable view.
		case "image", "input_image":
			messages = append(messages, sessions.Message{Role: defaultRole, Text: "[图片附件：请在原生 Agent 中查看]"})
		default:
			warnings = append(warnings, sessions.NewUnsupportedWarning(fmt.Sprintf("消息内容块类型 %q", block.Type)))
		}
	}
	return messages, warnings
}

// rawText renders a value that may be a string, an array of text blocks or a
// bare JSON value into plain text.
func RawText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var plain string
	if json.Unmarshal(raw, &plain) == nil {
		return plain
	}
	var blocks []contentBlock
	if json.Unmarshal(raw, &blocks) == nil {
		var parts []string
		for _, block := range blocks {
			if block.Text != "" {
				parts = append(parts, block.Text)
			}
		}
		return strings.Join(parts, "\n")
	}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "null" {
		return ""
	}
	return trimmed
}

// stampTime attaches a native timestamp to decoded messages.
func StampTime(messages []sessions.Message, stamp string) {
	for i := range messages {
		messages[i].Time = stamp
	}
}
