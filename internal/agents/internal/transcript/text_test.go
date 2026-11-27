package transcript_test

import (
	"strings"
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

// ShortTitle must not truncate a serialized harness prompt into unparseable
// JSON: the human field is surfaced first and only then bounded.
func TestShortTitleUnwrapsStructuredPrompts(t *testing.T) {
	cases := []struct{ name, input, want string }{
		{
			name:  "request field",
			input: `{"request":"这篇论文用了什么方法","correction":"","harnessBrief":"Use a model-driven Agent loop."}`,
			want:  "这篇论文用了什么方法",
		},
		{
			name:  "prompt field with whitespace",
			input: `{"prompt":"  Reply  with exactly: OK  "}`,
			want:  "Reply with exactly: OK",
		},
		{
			name:  "plain text untouched",
			input: "下载 AI 工具安装脚本",
			want:  "下载 AI 工具安装脚本",
		},
		{
			name:  "invalid json stays raw",
			input: `{not json`,
			want:  "{not json",
		},
		{
			name:  "object without a human field stays raw",
			input: `{"correction":"x"}`,
			want:  `{"correction":"x"}`,
		},
	}
	for _, tc := range cases {
		if got := transcript.ShortTitle(tc.input, 90); got != tc.want {
			t.Errorf("%s: ShortTitle(%q) = %q, want %q", tc.name, tc.input, got, tc.want)
		}
	}
	long := `{"request":"` + strings.Repeat("问", 120) + `"}`
	if got := transcript.ShortTitle(long, 90); len([]rune(got)) != 91 || !strings.HasSuffix(got, "…") {
		t.Errorf("bounded title = %q (len %d)", got, len([]rune(got)))
	}
}
