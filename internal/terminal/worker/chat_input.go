package worker

import "strings"

// Structured prompts are text, never a way to inject terminal control codes.
func cleanChatPrompt(text string) string {
	text = strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
	var b strings.Builder
	for _, r := range text {
		if r == '\n' || r == '\t' || (r >= 32 && r != 127) {
			b.WriteRune(r)
		}
	}
	return strings.TrimRight(b.String(), "\n")
}
