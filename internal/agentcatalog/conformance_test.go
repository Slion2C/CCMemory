package agentcatalog_test

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"agentrepo/internal/agentcatalog"
	command "agentrepo/internal/agents/command"
)

func TestDefaultAgentsConformance(t *testing.T) {
	const sampleUUID = "0194b4d2-8c7a-7b30-9f11-123456789abc"

	agents := agentcatalog.DefaultAgents()
	if len(agents) == 0 {
		t.Fatal("DefaultAgents returned no entries")
	}

	seen := make(map[string]bool, len(agents))
	for _, agent := range agents {
		name := agent.Name()
		if name == "" {
			t.Fatal("descriptor has empty Name()")
		}
		if seen[name] {
			t.Fatalf("duplicate Agent name %q", name)
		}
		seen[name] = true

		t.Run(name, func(t *testing.T) {
			if agent.Transcript() == nil {
				t.Fatal("Transcript() is nil")
			}
			if got := agent.Transcript().Name(); got != name {
				t.Fatalf("Transcript().Name() = %q, want %q", got, name)
			}
			if agent.State() == nil {
				t.Fatal("State() is nil")
			}
			if got := agent.State().Name(); got != name {
				t.Fatalf("State().Name() = %q, want %q", got, name)
			}

			cli := agent.State().CLI()
			if cli.Name != name {
				t.Fatalf("State().CLI().Name = %q, want %q", cli.Name, name)
			}
			if cli.HomeEnv != agent.HomeEnv() {
				t.Fatalf("State().CLI().HomeEnv = %q, want %q", cli.HomeEnv, agent.HomeEnv())
			}

			if homeEnv := agent.HomeEnv(); homeEnv != "" {
				home := filepath.Join(t.TempDir(), "native-home")
				wantHome := home
				if cli.HomeParent {
					wantHome = filepath.Dir(home)
				}
				base := []string{
					"PATH=/usr/bin",
					strings.ToLower(homeEnv) + "=/stale/home",
					"KEEP=1",
				}
				env := command.Environment(cli, home, base)
				matches := 0
				for _, entry := range env {
					key, val, ok := strings.Cut(entry, "=")
					if !ok {
						continue
					}
					if strings.EqualFold(key, homeEnv) {
						matches++
						if val == "/stale/home" {
							t.Fatalf("stale %s entry was kept: %v", homeEnv, env)
						}
						if val != wantHome || key != homeEnv {
							t.Fatalf("env entry = %q, want %s=%s", entry, homeEnv, wantHome)
						}
					}
				}
				if matches != 1 {
					t.Fatalf("%s count = %d, want 1 in %v", homeEnv, matches, env)
				}
				if !slices.Contains(env, "KEEP=1") {
					t.Fatalf("unrelated env entry dropped: %v", env)
				}
			}

			if got := agent.Transcript().ResumeArgs(""); len(got) != 0 {
				t.Fatalf("ResumeArgs(\"\") = %v, want empty", got)
			}
			args := agent.Transcript().ResumeArgs(sampleUUID)
			containsUUID := false
			for _, arg := range args {
				if strings.Contains(arg, sampleUUID) {
					containsUUID = true
					break
				}
			}
			if !containsUUID {
				t.Fatalf("ResumeArgs(%q) = %v, missing uuid", sampleUUID, args)
			}

			// Zero AgentConfig and zero HandoffDeps must not panic.
			_ = agent.HandoffSource(agentcatalog.AgentConfig{}, agentcatalog.HandoffDeps{})
			_ = agent.HandoffTarget(agentcatalog.AgentConfig{}, agentcatalog.HandoffDeps{})

			isolatedRoot := filepath.Join(t.TempDir(), "isolated-home")
			mapped := agent.NativeHome(isolatedRoot)
			if mapped == "" {
				t.Fatal("NativeHome returned empty")
			}
			if !filepath.IsAbs(mapped) {
				t.Fatalf("NativeHome(%q) = %q, want absolute path", isolatedRoot, mapped)
			}
			rel, err := filepath.Rel(isolatedRoot, mapped)
			if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
				t.Fatalf("NativeHome(%q) = %q escapes root (rel=%q, err=%v)", isolatedRoot, mapped, rel, err)
			}
		})
	}

	if got := agentcatalog.Default().WriterLockPath("unknown-agent", t.TempDir(), sampleUUID); got != "" {
		t.Fatalf("WriterLockPath for unknown agent = %q, want empty", got)
	}
	unknownRoot := filepath.Join(t.TempDir(), "unknown-home")
	if got := agentcatalog.Default().NativeHome("unknown-agent", unknownRoot); got != unknownRoot {
		t.Fatalf("NativeHome for unknown agent = %q, want %q", got, unknownRoot)
	}
}
