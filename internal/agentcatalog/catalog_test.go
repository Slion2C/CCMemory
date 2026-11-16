package agentcatalog_test

import (
	"context"
	"path/filepath"
	"testing"

	"agentrepo/internal/agentcatalog"
	"agentrepo/internal/agents/opencode"
	"agentrepo/internal/handoff"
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
	if len(catalog.Transcripts()) != 3 {
		t.Fatalf("transcripts = %d, want 3", len(catalog.Transcripts()))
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
	if !registry.Supported("claude") || !registry.Supported("codex") {
		t.Fatal("handoff registry lost an Agent")
	}
	if registry.Supported("opencode") {
		t.Fatal("handoff registry unexpectedly marked opencode as supported")
	}
	if registry.Display("claude") != "Claude" {
		t.Fatal("handoff display drifted")
	}
	hubAgents := catalog.HandoffAgents()
	if !hubAgents.Supported("claude") || !hubAgents.Supported("codex") || hubAgents.Supported("opencode") {
		t.Fatalf("HandoffAgents supported flags unexpected: claude=%v codex=%v opencode=%v",
			hubAgents.Supported("claude"), hubAgents.Supported("codex"), hubAgents.Supported("opencode"))
	}
	if hubAgents.Display("opencode") != "OpenCode" {
		t.Fatalf("HandoffAgents display = %q, want OpenCode", hubAgents.Display("opencode"))
	}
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
