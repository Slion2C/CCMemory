package agenttext_test

import (
	"testing"

	"agentrepo/internal/platform/agenttext"
)

func TestIsPlatformPreamble(t *testing.T) {
	for _, text := range []string{
		"<environment_context>\n<shell>bash</shell>",
		"# AGENTS.md instructions",
		"This session is being continued from a previous conversation.",
		"You are a helpful assistant",
		"<command-name>/goal</command-name>",
		"  <ide_selection>foo</ide_selection>",
	} {
		if !agenttext.IsPlatformPreamble(text) {
			t.Errorf("preamble not recognized: %q", text)
		}
	}
	for _, text := range []string{
		"",
		"请实现摘要",
		"You should write the summary",
		"# 主要请求和意图",
	} {
		if agenttext.IsPlatformPreamble(text) {
			t.Errorf("genuine message treated as preamble: %q", text)
		}
	}
}
