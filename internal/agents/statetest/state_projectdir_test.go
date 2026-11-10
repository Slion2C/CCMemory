package statetest

import (
	"testing"

	claude "agentrepo/internal/agents/claude"
)

func TestEncodeProjectDirMatchesRealClaudeDirectories(t *testing.T) {
	cases := []struct{ in, want string }{
		{`e:\project\AgentRepo`, `e--project-AgentRepo`},
		{`E:\project\AgentRepo`, `E--project-AgentRepo`},
		{`e:\project\learn_nlp`, `e--project-learn-nlp`},
		{`e:\project\智能客服`, `e--project-----`},
		{`智能客服`, `----`},
		{`/home/lin/x`, `-home-lin-x`},
		{`/Users/alice/My Project`, `-Users-alice-My-Project`},
		{`C:\`, `C--`},
		{`e:\project\AgentRepo\`, `e--project-AgentRepo-`},
		{``, ``},
	}
	for _, tc := range cases {
		if got := claude.EncodeProjectDir(tc.in); got != tc.want {
			t.Errorf("EncodeProjectDir(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestEncodeProjectDirKeepsOnlyASCIIAlphanumerics(t *testing.T) {
	got := claude.EncodeProjectDir("aZ09_-./\\: 中")
	for _, r := range got {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' {
			continue
		}
		t.Fatalf("unexpected rune %q in %q", r, got)
	}
}
