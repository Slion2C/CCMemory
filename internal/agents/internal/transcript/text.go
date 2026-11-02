package transcript

import (
	"strings"
)

// genuinePrompt filters out the synthetic context that both Agents record as
// user turns, so the catalog title comes from what the human actually typed.
func GenuinePrompt(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" {
		return false
	}
	for _, prefix := range []string{
		"<environment_context>", "<permissions", "<user_instructions>", "<system",
		"# AGENTS.md", "This session is being continued", "You are ",
		"<local-command", "<command-name>", "<command-message>", "<command-args>",
		"<task-notification>",
		"<ide_selection>", "<ide_opened_file>",
	} {
		if strings.HasPrefix(s, prefix) {
			return false
		}
	}
	return true
}

// shortTitle collapses whitespace and bounds a native prompt for list display.
func ShortTitle(s string, n int) string {
	runes := []rune(strings.Join(strings.Fields(s), " "))
	if len(runes) > n {
		return string(runes[:n]) + "…"
	}
	return string(runes)
}

func FirstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}
