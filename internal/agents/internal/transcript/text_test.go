package transcript_test

import (
	"testing"

	"agentrepo/internal/agents/internal/transcript"
	"agentrepo/internal/platform/agenttext"
)

func TestGenuinePromptUsesSharedPreambleRule(t *testing.T) {
	for _, text := range []string{
		"<environment_context>\n<shell>bash</shell>",
		"# AGENTS.md instructions",
		"This session is being continued from a previous conversation.",
		"You are a helpful assistant",
		"<command-name>/goal</command-name>",
	} {
		if transcript.GenuinePrompt(text) {
			t.Errorf("platform preamble treated as genuine: %q", text)
		}
		if !agenttext.IsPlatformPreamble(text) {
			t.Errorf("shared predicate disagrees on %q", text)
		}
	}
	for _, text := range []string{"", "请实现摘要", "You should write the summary"} {
		if agenttext.IsPlatformPreamble(text) {
			t.Errorf("genuine text treated as preamble: %q", text)
		}
	}
}
