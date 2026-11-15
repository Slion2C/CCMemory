package opencode

import (
	"path/filepath"

	command "agentrepo/internal/agents/command"
)

// Agent is the canonical identifier for the OpenCode CLI adapter.
const Agent = "opencode"

// CLI is OpenCode's launch-time descriptor. Isolated homes derive all four XDG
// variables from <root>/data/opencode while the user's default home is left
// untouched via SkipDefault.
var CLI = command.CLI{
	Name: Agent,
	// Native home is <root>/data/opencode for an AgentRepo-created root; see NativeHome.
	HomeVars: []command.HomeVar{
		{Name: "XDG_DATA_HOME", Rel: ".."},
		{Name: "XDG_CONFIG_HOME", Rel: "../../config"},
		{Name: "XDG_STATE_HOME", Rel: "../../state"},
		{Name: "XDG_CACHE_HOME", Rel: "../../cache"},
	},
	Unset:        []string{"OPENCODE_DB", "OPENCODE_CONFIG_DIR"},
	SkipDefault:  &command.DefaultHome{Env: "XDG_DATA_HOME", Fallback: ".local/share", Sub: "opencode"},
	Entries:      []string{"node_modules/opencode-ai/bin/opencode.cjs", "node_modules/@opencode/cli/bin/opencode.cjs"}, // 待探针
	DaemonOptOut: "--standalone",
}

// NativeHome returns OpenCode's native data home inside an AgentRepo-managed root.
func NativeHome(root string) string {
	return filepath.Join(root, "data", "opencode")
}
