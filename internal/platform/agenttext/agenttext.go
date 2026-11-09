// Package agenttext holds text rules shared by native transcript adapters and
// handoff summary validation. It is deliberately pure: no Agent package and no
// storage or transport may be needed to answer what counts as a genuine user
// message.
package agenttext

import "strings"

// IsPlatformPreamble reports whether text is platform metadata injected before
// the first genuine user message. Codex app-server writes an
// <environment_context> record before the handoff injection, and Claude Code
// writes command and IDE records; none of them are the visible user message
// the handoff contract names.
func IsPlatformPreamble(text string) bool {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return false
	}
	for _, prefix := range []string{
		"<environment_context>", "<permissions", "<user_instructions>", "<system",
		"# AGENTS.md", "This session is being continued", "You are ",
		"<local-command", "<command-name>", "<command-message>", "<command-args>",
		"<task-notification>", "<ide_selection>", "<ide_opened_file>",
	} {
		if strings.HasPrefix(trimmed, prefix) {
			return true
		}
	}
	return false
}
