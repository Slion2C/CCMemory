package claude

import command "agentrepo/internal/agents/command"

// CLI is Claude Code's launch-time descriptor. Hooks are injected per process
// with --settings, so no global configuration is edited.
var CLI = command.CLI{
	Name:     Agent,
	HomeVars: []command.HomeVar{{Name: "CLAUDE_CONFIG_DIR"}},
	Entries:  []string{"node_modules/@anthropic-ai/claude-code/bin/claude.exe"},
	Hooks:    command.HookSettingsJSON,
}
