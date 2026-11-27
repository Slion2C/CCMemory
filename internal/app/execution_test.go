package app

import (
	"testing"

	"agentrepo/internal/agentcatalog"
)

// P1-11: the Runner launch registry must carry every generic --agent-bin
// mapping, not only the legacy codex/claude fields. runnerExecutor used to
// hard-code the two legacy fields, so an operator's --agent-bin codex=... was
// silently dropped on the Runner process-launch path.
func TestRunnerTerminalManagerPropagatesAgentBins(t *testing.T) {
	cases := []struct {
		name string
		cfg  Config
		want map[string]string
	}{
		{
			name: "generic agent-bin wins",
			cfg: func() Config {
				cfg := Config{DataDir: t.TempDir()}
				cfg.AgentCatalog = agentcatalog.NewConfig()
				cfg.AgentCatalog.Set("codex", "", `/custom/codex`)
				cfg.AgentCatalog.Set("claude", "", `/custom/claude`)
				cfg.CodexBin, cfg.ClaudeBin = `/legacy/codex`, `/legacy/claude`
				return cfg
			}(),
			want: map[string]string{"codex": `/custom/codex`, "claude": `/custom/claude`},
		},
		{
			name: "legacy flags still fill the gap",
			cfg: Config{
				DataDir:     t.TempDir(),
				AgentConfig: AgentConfig{CodexBin: `/legacy/codex`, ClaudeBin: `/legacy/claude`},
			},
			want: map[string]string{"codex": `/legacy/codex`, "claude": `/legacy/claude`},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			manager, err := runnerTerminalManager(tc.cfg)
			if err != nil {
				t.Fatal(err)
			}
			for agent, want := range tc.want {
				if got := manager.Executables[agent]; got != want {
					t.Fatalf("%s executable = %q, want %q", agent, got, want)
				}
			}
		})
	}
}
