package agentcatalog_test

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"agentrepo/internal/agentcatalog"
	"agentrepo/internal/agents/opencode"
	"agentrepo/internal/agentstate"
	"agentrepo/internal/handoff"
	"agentrepo/internal/handoffadapter"
	"agentrepo/internal/sessions"
)

func TestDefaultCatalogSupportsDisplaysAndInfersLegacyIDs(t *testing.T) {
	catalog := agentcatalog.Default()
	if !catalog.Supported("claude") || !catalog.Supported("codex") || catalog.Supported("other") {
		t.Fatal("supported set drifted")
	}
	if catalog.Display("claude") != "Claude" || catalog.Display("codex") != "Codex" {
		t.Fatal("display names drifted")
	}
	if got := catalog.InferAgent("platform-claude-123"); got != "claude" {
		t.Fatalf("inferred %q for Claude id", got)
	}
	if got := catalog.InferAgent("unknown"); got != "codex" {
		t.Fatalf("fallback = %q", got)
	}
}

func TestConfigControlsRootsAndExecutables(t *testing.T) {
	cfg := agentcatalog.NewConfig()
	cfg.Set("codex", "/codex-home", "/codex-bin")
	catalog := agentcatalog.New(cfg, nil)
	roots := catalog.Roots()
	if len(roots) != 1 || roots[0].Agent != "codex" || roots[0].Home != "/codex-home" {
		t.Fatalf("roots = %+v", roots)
	}
	if catalog.Executable("codex") != "/codex-bin" || catalog.Executable("claude") != "" {
		t.Fatal("executables drifted")
	}
	if len(catalog.Transcripts()) != len(agentcatalog.DefaultAgents()) {
		t.Fatalf("transcripts = %d, want %d", len(catalog.Transcripts()), len(agentcatalog.DefaultAgents()))
	}
	if catalog.StateEngine() == nil {
		t.Fatal("state engine missing")
	}
	if catalog.HomeFiles("codex") == nil || catalog.HomeFiles("claude") == nil {
		t.Fatal("home files missing")
	}
	if catalog.HomeFiles("opencode") != nil {
		t.Fatalf("opencode HomeFiles = %v, want nil", catalog.HomeFiles("opencode"))
	}
}

func TestConfigurablePassesBinToOpenCodeTranscript(t *testing.T) {
	cfg := agentcatalog.NewConfig()
	customBin := filepath.Join(t.TempDir(), "custom-opencode")
	cfg.Set("opencode", t.TempDir(), customBin)
	catalog := agentcatalog.New(cfg, nil)

	var found bool
	for _, tr := range catalog.Transcripts() {
		if tr.Name() != "opencode" {
			continue
		}
		found = true
		ot, ok := tr.(opencode.Transcript)
		if !ok {
			t.Fatalf("transcript type = %T, want opencode.Transcript", tr)
		}
		runner, ok := ot.Runner.(opencode.ExecRunner)
		if !ok {
			t.Fatalf("runner type = %T, want opencode.ExecRunner", ot.Runner)
		}
		if runner.Bin != customBin {
			t.Fatalf("ExecRunner.Bin = %q, want %q", runner.Bin, customBin)
		}
	}
	if !found {
		t.Fatal("opencode transcript missing from catalog")
	}

	adapter, ok := catalog.StateEngine().For("opencode")
	if !ok {
		t.Fatal("opencode state adapter missing from catalog")
	}
	st, ok := adapter.(opencode.State)
	if !ok {
		t.Fatalf("state adapter type = %T, want opencode.State", adapter)
	}
	stateRunner, ok := st.Runner.(opencode.ExecRunner)
	if !ok {
		t.Fatalf("state runner type = %T, want opencode.ExecRunner", st.Runner)
	}
	if stateRunner.Bin != customBin {
		t.Fatalf("state ExecRunner.Bin = %q, want %q", stateRunner.Bin, customBin)
	}
}

func TestHandoffBuildsOneRegistryForEveryDescriptor(t *testing.T) {
	catalog := agentcatalog.Default()
	registry := catalog.Handoff(agentcatalog.HandoffDeps{
		DataDir: t.TempDir(),
		Token:   func() (string, bool) { return "token", true },
		Environ: func() []string { return nil },
		Download: func(context.Context, string, string) (handoff.SummaryContent, error) {
			return handoff.SummaryContent{}, nil
		},
	})
	if !registry.Supported("claude") || !registry.Supported("codex") || !registry.Supported("opencode") || !registry.Supported("pi") || !registry.Supported("grok") {
		t.Fatal("handoff registry lost an Agent")
	}
	if registry.Display("claude") != "Claude" || registry.Display("opencode") != "OpenCode" || registry.Display("pi") != "Pi" || registry.Display("grok") != "Grok" {
		t.Fatal("handoff display drifted")
	}
	hubAgents := catalog.HandoffAgents()
	if !hubAgents.Supported("claude") || !hubAgents.Supported("codex") || !hubAgents.Supported("opencode") || !hubAgents.Supported("pi") || !hubAgents.Supported("grok") {
		t.Fatalf("HandoffAgents supported flags unexpected: claude=%v codex=%v opencode=%v pi=%v grok=%v",
			hubAgents.Supported("claude"), hubAgents.Supported("codex"), hubAgents.Supported("opencode"), hubAgents.Supported("pi"), hubAgents.Supported("grok"))
	}
	if hubAgents.Display("opencode") != "OpenCode" || hubAgents.Display("pi") != "Pi" || hubAgents.Display("grok") != "Grok" {
		t.Fatalf("HandoffAgents display = %q / %q / %q, want OpenCode / Pi / Grok", hubAgents.Display("opencode"), hubAgents.Display("pi"), hubAgents.Display("grok"))
	}

	// An Agent descriptor returning nil for both handoff roles remains excluded.
	withNilAgent := append(agentcatalog.DefaultAgents(), nilHandoffAgent{})
	customCatalog := agentcatalog.New(agentcatalog.NewConfig(), withNilAgent)
	customRegistry := customCatalog.Handoff(agentcatalog.HandoffDeps{DataDir: t.TempDir()})
	if !customRegistry.Supported("opencode") || customRegistry.Supported("nil-handoff") {
		t.Fatalf("registry supported unexpected: opencode=%v nil-handoff=%v",
			customRegistry.Supported("opencode"), customRegistry.Supported("nil-handoff"))
	}
	customHubAgents := customCatalog.HandoffAgents()
	if !customHubAgents.Supported("opencode") || customHubAgents.Supported("nil-handoff") {
		t.Fatalf("HandoffAgents unexpected: opencode=%v nil-handoff=%v",
			customHubAgents.Supported("opencode"), customHubAgents.Supported("nil-handoff"))
	}
}

type nilStateAdapter struct{ opencode.State }

func (nilStateAdapter) Name() string { return "nil-handoff" }

type nilHandoffAgent struct{}

func (nilHandoffAgent) Name() string                           { return "nil-handoff" }
func (nilHandoffAgent) Display() string                        { return "NilHandoff" }
func (nilHandoffAgent) DefaultHomeDir() string                 { return ".nil" }
func (nilHandoffAgent) LegacyHomeFlag() string                 { return "" }
func (nilHandoffAgent) LegacyBinFlag() string                  { return "" }
func (nilHandoffAgent) MatchTokens() []string                  { return nil }
func (nilHandoffAgent) Fallback() bool                         { return false }
func (nilHandoffAgent) Transcript() sessions.TranscriptAdapter { return nil }
func (nilHandoffAgent) State() agentstate.Adapter              { return nilStateAdapter{} }
func (nilHandoffAgent) NativeHome(root string) string          { return root }
func (nilHandoffAgent) IsolatedRunnerHome() bool               { return true }
func (nilHandoffAgent) TurnEnded([]byte) bool                  { return false }
func (nilHandoffAgent) HistoryBase(string) (string, error)     { return "", nil }
func (nilHandoffAgent) Occupied(string, sessions.Session) bool { return false }
func (nilHandoffAgent) WriterLockPath(string, string) string   { return "" }
func (nilHandoffAgent) WriterHeld(string) (bool, error)        { return false, nil }
func (nilHandoffAgent) RecoveryRewriteData(agentstate.Manifest) (json.RawMessage, error) {
	return nil, nil
}
func (nilHandoffAgent) TextOnlyRecordType(string) bool { return false }
func (nilHandoffAgent) HomeFiles() []string            { return nil }
func (nilHandoffAgent) HandoffSource(agentcatalog.AgentConfig, agentcatalog.HandoffDeps) handoffadapter.SourceRole {
	return nil
}
func (nilHandoffAgent) HandoffTarget(agentcatalog.AgentConfig, agentcatalog.HandoffDeps) handoffadapter.TargetRole {
	return nil
}

func TestDefaultConfigUsesEnvironmentAndUserHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, "claude-env"))
	t.Setenv("CODEX_HOME", "")
	cfg := agentcatalog.DefaultConfig(home)
	if cfg.Get("claude").Home != filepath.Join(home, "claude-env") {
		t.Fatalf("Claude home = %q", cfg.Get("claude").Home)
	}
	if cfg.Get("codex").Home != filepath.Join(home, ".codex") {
		t.Fatalf("Codex home = %q", cfg.Get("codex").Home)
	}
}
