package agents

import (
	"encoding/json"
	"fmt"
	"strings"
)

// contentBlock is the shared shape of rich message content in both native
// formats. Fields that are absent stay empty.
type contentBlock struct {
	Type    string          `json:"type"`
	Text    string          `json:"text"`
	Name    string          `json:"name"`
	Input   json.RawMessage `json:"input"`
	Content json.RawMessage `json:"content"`
}

// decodeContent turns a native message content value into displayable
// messages. Both formats either store a plain string or an array of blocks.
// Unknown block types become an Unsupported warning instead of breaking the
// surrounding history.
func decodeContent(content json.RawMessage, defaultRole string) ([]Message, []Warning) {
	var plain string
	if err := json.Unmarshal(content, &plain); err == nil {
		if plain == "" {
			return nil, nil
		}
		return []Message{{Role: defaultRole, Text: plain}}, nil
	}
	var blocks []contentBlock
	if err := json.Unmarshal(content, &blocks); err != nil {
		return nil, []Warning{{Kind: Unsupported, Detail: "消息内容既不是字符串也不是文本块数组，已跳过"}}
	}
	var messages []Message
	var warnings []Warning
	for _, block := range blocks {
		switch block.Type {
		case "input_text", "output_text", "text":
			if block.Text != "" {
				messages = append(messages, Message{Role: defaultRole, Text: block.Text})
			}
		case "tool_use", "custom_tool_call":
			text := strings.TrimSpace(block.Name)
			if raw := rawText(block.Input); raw != "" {
				if text != "" {
					text += "\n"
				}
				text += raw
			}
			if text != "" {
				messages = append(messages, Message{Role: "tool", Text: text})
			}
		case "tool_result", "custom_tool_call_output":
			if text := rawText(block.Content); text != "" {
				messages = append(messages, Message{Role: "tool", Text: text})
			}
		case "thinking", "reasoning", "redacted_thinking":
			// Internal reasoning is deliberately not part of the readable view.
		case "image", "input_image":
			messages = append(messages, Message{Role: defaultRole, Text: "[图片附件：请在原生 Agent 中查看]"})
		default:
			warnings = append(warnings, Warning{
				Kind:   Unsupported,
				Detail: fmt.Sprintf("消息内容块类型 %q 暂不支持，已跳过", block.Type),
			})
		}
	}
	return messages, warnings
}

// rawText renders a value that may be a string, an array of text blocks or a
// bare JSON value into plain text.
func rawText(raw json.RawMessage) string {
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
func stampTime(messages []Message, stamp string) {
	for i := range messages {
		messages[i].Time = stamp
	}
}
