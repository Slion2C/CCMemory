package agentcatalog_test

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"agentrepo/internal/agentcatalog"
	command "agentrepo/internal/agents/command"
	"agentrepo/internal/sessions"
)

func TestDefaultAgentsConformance(t *testing.T) {
	const sampleUUID = "0194b4d2-8c7a-7b30-9f11-123456789abc"
	const sampleOpenCodeID = "ses_0123456789abcdef"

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

			if len(cli.HomeVars) > 0 {
				home := filepath.Join(t.TempDir(), "native-home")
				base := []string{
					"PATH=/usr/bin",
					"KEEP=1",
				}
				for _, hv := range cli.HomeVars {
					base = append(base, strings.ToLower(hv.Name)+"=/stale/home")
				}
				for _, u := range cli.Unset {
					base = append(base, strings.ToLower(u)+"=/stale/unset")
				}
				env := command.Environment(cli, home, base)
				for _, hv := range cli.HomeVars {
					wantHome := home
					if hv.Rel != "" {
						wantHome = filepath.Join(home, filepath.FromSlash(hv.Rel))
					}
					matches := 0
					for _, entry := range env {
						key, val, ok := strings.Cut(entry, "=")
						if !ok {
							continue
						}
						if strings.EqualFold(key, hv.Name) {
							matches++
							if val == "/stale/home" {
								t.Fatalf("stale %s entry was kept: %v", hv.Name, env)
							}
							if val != wantHome || key != hv.Name {
								t.Fatalf("env entry = %q, want %s=%s", entry, hv.Name, wantHome)
							}
						}
					}
					if matches != 1 {
						t.Fatalf("%s count = %d, want 1 in %v", hv.Name, matches, env)
					}
				}
				for _, u := range cli.Unset {
					for _, entry := range env {
						key, _, ok := strings.Cut(entry, "=")
						if ok && strings.EqualFold(key, u) {
							t.Fatalf("unset %s entry was kept: %v", u, env)
						}
					}
				}
				if !slices.Contains(env, "KEEP=1") {
					t.Fatalf("unrelated env entry dropped: %v", env)
				}
				if cli.SkipDefault != nil {
					userHome := t.TempDir()
					t.Setenv("HOME", userHome)
					t.Setenv("USERPROFILE", userHome)
					defRoot := filepath.Join(userHome, "xdg-data")
					defHome := filepath.Join(defRoot, cli.SkipDefault.Sub)
					defaultBase := []string{"PATH=/usr/bin", "KEEP=1"}
					if cli.SkipDefault.Env != "" {
						defaultBase = append(defaultBase, cli.SkipDefault.Env+"="+defRoot)
					}
					gotDefault := command.Environment(cli, defHome, defaultBase)
					if !slices.Equal(gotDefault, defaultBase) {
						t.Fatalf("Environment(%s, defaultHome) mutated env: got %v, want %v", name, gotDefault, defaultBase)
					}
				}
			}

			sampleID := sampleUUID
			if v, ok := agent.Transcript().(sessions.SessionIDValidator); ok && !v.ValidSessionID(sampleUUID) {
				sampleID = sampleOpenCodeID
			}
			if got := agent.Transcript().ResumeArgs(""); len(got) != 0 {
				t.Fatalf("ResumeArgs(\"\") = %v, want empty", got)
			}
			args := agent.Transcript().ResumeArgs(sampleID)
			containsID := false
			for _, arg := range args {
				if strings.Contains(arg, sampleID) {
					containsID = true
					break
				}
			}
			if !containsID {
				t.Fatalf("ResumeArgs(%q) = %v, missing session id", sampleID, args)
			}

			// Zero AgentConfig and zero HandoffDeps must not panic, and every
			// built-in Agent provides both handoff roles.
			if src := agent.HandoffSource(agentcatalog.AgentConfig{}, agentcatalog.HandoffDeps{}); src == nil {
				t.Fatalf("HandoffSource() = nil for %s", name)
			}
			if tgt := agent.HandoffTarget(agentcatalog.AgentConfig{}, agentcatalog.HandoffDeps{}); tgt == nil {
				t.Fatalf("HandoffTarget() = nil for %s", name)
			}

			isolatedRoot := filepath.Join(t.TempDir(), "isolated-home")
			mapped := agent.NativeHome(isolatedRoot)
			if mapped == "" {
				t.Fatal("NativeHome returned empty")
			}
			if !filepath.IsAbs(mapped) {
				t.Fatalf("NativeHome(%q) = %q, want absolute path", isolatedRoot, mapped)
			}
			if agent.IsolatedRunnerHome() {
				rel, err := filepath.Rel(isolatedRoot, mapped)
				if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
					t.Fatalf("NativeHome(%q) = %q escapes root (rel=%q, err=%v)", isolatedRoot, mapped, rel, err)
				}
			} else {
				// A device-wide Agent (ADR-0007 §3) ignores the runner path and
				// uses its own native home.
				wantHome, resolveErr := agent.State().ResolveHome("")
				if resolveErr == nil && mapped != wantHome {
					t.Fatalf("NativeHome(%q) = %q, want default ResolveHome %q", isolatedRoot, mapped, wantHome)
				}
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

// A configured home wins over the runner path for a device-wide Agent, so
// --agent-home opencode=<dir> is honoured by Runner restores.
func TestCatalogNativeHomeHonoursConfiguredHome(t *testing.T) {
	configured := filepath.Join(t.TempDir(), "custom-opencode")
	cfg := agentcatalog.NewConfig()
	cfg.Set("opencode", configured, "")
	catalog := agentcatalog.New(cfg, nil)
	got := catalog.NativeHome("opencode", filepath.Join(t.TempDir(), "runner-home"))
	if got != configured {
		t.Fatalf("NativeHome = %q, want configured %q", got, configured)
	}
	// Isolated Agents keep the runner path even when a home is configured.
	isolated := filepath.Join(t.TempDir(), "runner-home")
	cfg.Set("claude", filepath.Join(t.TempDir(), "claude-home"), "")
	catalog = agentcatalog.New(cfg, nil)
	if got := catalog.NativeHome("claude", isolated); got != isolated {
		t.Fatalf("claude NativeHome = %q, want runner path %q", got, isolated)
	}
}
