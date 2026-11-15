package agentcatalog_test

import (
	"context"
	"path/filepath"
	"testing"

	"agentrepo/internal/agentcatalog"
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
	if len(catalog.Transcripts()) != 2 {
		t.Fatalf("transcripts = %d", len(catalog.Transcripts()))
	}
	if catalog.StateEngine() == nil {
		t.Fatal("state engine missing")
	}
	if catalog.HomeFiles("codex") == nil || catalog.HomeFiles("claude") == nil {
		t.Fatal("home files missing")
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
	if registry.Display("claude") != "Claude" {
		t.Fatal("handoff display drifted")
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
