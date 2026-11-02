package testsupport

import (
	"agentrepo/internal/agents"
	claude "agentrepo/internal/agents/claude"
	codex "agentrepo/internal/agents/codex"
	"agentrepo/internal/sessions"
	"agentrepo/internal/storage/sessionfs"
	terminal "agentrepo/internal/terminal"
)

func NewCatalog(roots []sessions.Root) *sessionfs.Catalog {
	return sessionfs.New(roots, agents.Transcripts()...)
}

func NewTerminal(dir string) (*terminal.Manager, error) {
	return terminal.New(dir, claude.Transcript{}, codex.Transcript{})
}

func BuildTerminal(agent, id, cwd, home, bin string) (terminal.Spec, error) {
	return terminal.Build(agent, id, cwd, home, bin, claude.Transcript{}, codex.Transcript{})
}
