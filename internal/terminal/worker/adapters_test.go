package worker

import (
	claude "agentrepo/internal/agents/claude"
	codex "agentrepo/internal/agents/codex"
	terminal "agentrepo/internal/terminal"
)

func newManagerForTest(dir string) (*terminal.Manager, error) {
	return terminal.New(dir, claude.Transcript{}, codex.Transcript{})
}

func buildForTest(agent, id, cwd, home, bin string) (terminal.Spec, error) {
	return terminal.Build(agent, id, cwd, home, bin, claude.Transcript{}, codex.Transcript{})
}
