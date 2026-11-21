package main

import (
	"strings"
	"testing"
	"time"

	"agentrepo/internal/agentcatalog"
	app "agentrepo/internal/app"
	"agentrepo/internal/live"
)

func TestLegacyFlagsSelectLocalMode(t *testing.T) {
	cfg, err := parseArgsOutput([]string{"--port", "0", "--data-dir", t.TempDir(), "--codex-home", t.TempDir()}, discard())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Kind != app.Local || cfg.Port != 0 {
		t.Fatalf("cfg = %+v", cfg)
	}
}

func TestExplicitModes(t *testing.T) {
	t.Setenv("AGENTREPO_ADMIN_PASSWORD", "")
	for _, kind := range []app.Kind{app.Local, app.Hub, app.Runner} {
		args := []string{string(kind), "--data-dir", t.TempDir(), "--port", "0"}
		if kind == app.Runner {
			args = append(args, "--hub", "http://127.0.0.1:9")
		}
		cfg, err := parseArgsOutput(args, discard())
		if err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
		if cfg.Kind != kind {
			t.Fatalf("kind = %s", cfg.Kind)
		}
		if kind == app.Runner && cfg.HubURL != "http://127.0.0.1:9" {
			t.Fatalf("hub url = %s", cfg.HubURL)
		}
	}
}

func TestHubPasswordAndRunnerPairFlags(t *testing.T) {
	t.Setenv("AGENTREPO_ADMIN_PASSWORD", "from-env")
	fromEnv, err := parseArgsOutput([]string{"hub", "--data-dir", t.TempDir()}, discard())
	if err != nil {
		t.Fatal(err)
	}
	if fromEnv.AdminPassword != "from-env" {
		t.Fatal("hub did not read AGENTREPO_ADMIN_PASSWORD")
	}
	fromFlag, err := parseArgsOutput([]string{"hub", "--data-dir", t.TempDir(), "--admin-password", "from-flag"}, discard())
	if err != nil {
		t.Fatal(err)
	}
	if fromFlag.AdminPassword != "from-flag" {
		t.Fatal("flag did not override the environment password")
	}
	output := discard()
	cfg, err := parseArgsOutput([]string{
		"runner", "--data-dir", t.TempDir(),
		"--hub-url", "http://127.0.0.1:9",
		"--pair-token", "arp_once",
		"--device-name", "笔记本",
		"--checkpoint-interval", "0",
	}, output)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.HubURL != "http://127.0.0.1:9" || cfg.PairToken != "arp_once" || cfg.DeviceName != "笔记本" || cfg.CheckpointInterval != 0 {
		t.Fatalf("runner flags = %+v", cfg)
	}
	if strings.Contains(output.String(), "from-env") || strings.Contains(output.String(), "from-flag") || strings.Contains(output.String(), "arp_once") {
		t.Fatal("parser wrote a secret to its output")
	}
}

func TestRunnerLiveDefaults(t *testing.T) {
	cfg, err := parseArgsOutput([]string{"runner", "--data-dir", t.TempDir(), "--hub-url", "http://127.0.0.1:9"}, discard())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.CheckpointInterval != 0 {
		t.Fatalf("full checkpoints must be off by default, got %s", cfg.CheckpointInterval)
	}
	if cfg.DeltaInterval != livesync.DefaultDeltaInterval || cfg.DeltaBytesPerHour != 256<<20 {
		t.Fatalf("delta defaults = %s / %d", cfg.DeltaInterval, cfg.DeltaBytesPerHour)
	}
	if cfg.CanonicalInterval != 0 {
		t.Fatalf("canonical interval must stay unset so the engine resolves the default, got %s", cfg.CanonicalInterval)
	}
	if cfg.LiveProjection {
		t.Fatal("projection must be off by default")
	}
}

func TestRunnerLiveIntervalFlags(t *testing.T) {
	cfg, err := parseArgsOutput([]string{
		"runner", "--data-dir", t.TempDir(), "--hub-url", "http://127.0.0.1:9",
		"--canonical-interval", "8s", "--live-projection",
	}, discard())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.CanonicalInterval != 8*time.Second || !cfg.LiveProjection {
		t.Fatalf("explicit live flags = %s / %t", cfg.CanonicalInterval, cfg.LiveProjection)
	}
	// A faster delta interval alone stays valid: the engine follows it with a
	// shorter canonical quiet period instead of the CLI pinning five seconds.
	fast, err := parseArgsOutput([]string{
		"runner", "--data-dir", t.TempDir(), "--hub-url", "http://127.0.0.1:9",
		"--delta-interval", "2s",
	}, discard())
	if err != nil {
		t.Fatal(err)
	}
	if fast.CanonicalInterval != 0 || fast.DeltaInterval != 2*time.Second {
		t.Fatalf("fast delta without canonical flag = %s / %s", fast.CanonicalInterval, fast.DeltaInterval)
	}
	for _, bad := range []string{"0", "-1s"} {
		if _, err := parseArgsOutput([]string{
			"runner", "--data-dir", t.TempDir(), "--hub-url", "http://127.0.0.1:9",
			"--canonical-interval", bad,
		}, discard()); err == nil {
			t.Fatalf("explicit --canonical-interval %s must be rejected; leave it unset for the default, or use --delta-interval 0 to stop live sync", bad)
		}
	}
}

// TestRunnerIntervalAndBudgetValidation is table-driven because every one of
// these flags has a documented boundary: both intervals use zero as "off",
// while the byte budget has no "unlimited" value.
func TestRunnerIntervalAndBudgetValidation(t *testing.T) {
	base := []string{"runner", "--data-dir", t.TempDir(), "--hub-url", "http://127.0.0.1:9"}
	cases := []struct {
		name    string
		flags   []string
		wantErr string
		check   func(*testing.T, app.Config)
	}{
		{
			name:  "checkpoint interval zero disables",
			flags: []string{"--checkpoint-interval", "0"},
			check: func(t *testing.T, cfg app.Config) {
				if cfg.CheckpointInterval != 0 {
					t.Fatalf("checkpoint interval = %s", cfg.CheckpointInterval)
				}
			},
		},
		{
			name:  "checkpoint interval positive",
			flags: []string{"--checkpoint-interval", "6h"},
			check: func(t *testing.T, cfg app.Config) {
				if cfg.CheckpointInterval != 6*time.Hour {
					t.Fatalf("checkpoint interval = %s", cfg.CheckpointInterval)
				}
			},
		},
		{
			name:    "checkpoint interval negative",
			flags:   []string{"--checkpoint-interval", "-1h"},
			wantErr: "--checkpoint-interval",
		},
		{
			name:  "delta interval zero disables live sync",
			flags: []string{"--delta-interval", "0"},
			check: func(t *testing.T, cfg app.Config) {
				if cfg.DeltaInterval != 0 || cfg.CanonicalInterval != 0 {
					t.Fatalf("delta/canonical = %s / %s", cfg.DeltaInterval, cfg.CanonicalInterval)
				}
			},
		},
		{
			name:  "delta interval positive",
			flags: []string{"--delta-interval", "2s"},
			check: func(t *testing.T, cfg app.Config) {
				if cfg.DeltaInterval != 2*time.Second {
					t.Fatalf("delta interval = %s", cfg.DeltaInterval)
				}
			},
		},
		{
			name:    "delta interval negative",
			flags:   []string{"--delta-interval", "-1s"},
			wantErr: "--delta-interval",
		},
		{
			name:  "byte budget positive",
			flags: []string{"--delta-bytes-per-hour", "1024"},
			check: func(t *testing.T, cfg app.Config) {
				if cfg.DeltaBytesPerHour != 1024 {
					t.Fatalf("byte budget = %d", cfg.DeltaBytesPerHour)
				}
			},
		},
		{
			name:  "byte budget upper range",
			flags: []string{"--delta-bytes-per-hour", "1099511627776"},
			check: func(t *testing.T, cfg app.Config) {
				if cfg.DeltaBytesPerHour != 1<<40 {
					t.Fatalf("byte budget = %d", cfg.DeltaBytesPerHour)
				}
			},
		},
		{
			name:    "byte budget zero",
			flags:   []string{"--delta-bytes-per-hour", "0"},
			wantErr: "--delta-bytes-per-hour",
		},
		{
			name:    "byte budget negative",
			flags:   []string{"--delta-bytes-per-hour", "-1"},
			wantErr: "--delta-bytes-per-hour",
		},
		{
			name:  "canonical interval explicit positive",
			flags: []string{"--canonical-interval", "8s"},
			check: func(t *testing.T, cfg app.Config) {
				if cfg.CanonicalInterval != 8*time.Second {
					t.Fatalf("canonical interval = %s", cfg.CanonicalInterval)
				}
			},
		},
		{
			name:    "canonical interval explicit zero stays rejected",
			flags:   []string{"--canonical-interval", "0"},
			wantErr: "--canonical-interval",
		},
		{
			name:    "canonical interval negative stays rejected",
			flags:   []string{"--canonical-interval", "-1s"},
			wantErr: "--canonical-interval",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			args := append(append([]string{}, base...), tc.flags...)
			cfg, err := parseArgsOutput(args, discard())
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error = %v, want it to name %s", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			tc.check(t, cfg)
		})
	}
}

func TestHubPublicOriginFlagAndEnv(t *testing.T) {
	t.Setenv("AGENTREPO_PUBLIC_ORIGIN", "https://env.example, https://env2.example:8443")
	t.Setenv("AGENTREPO_ADMIN_PASSWORD", "")
	fromEnv, err := parseArgsOutput([]string{"hub", "--data-dir", t.TempDir()}, discard())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(fromEnv.PublicOrigins, ",") != "https://env.example,https://env2.example:8443" {
		t.Fatalf("env origins = %#v", fromEnv.PublicOrigins)
	}
	fromFlag, err := parseArgsOutput([]string{
		"hub", "--data-dir", t.TempDir(),
		"--public-origin", "https://hub.example.com",
		"--public-origin", "https://a.example,https://b.example:8443",
	}, discard())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(fromFlag.PublicOrigins, ",") != "https://hub.example.com,https://a.example,https://b.example:8443" {
		t.Fatalf("flag origins = %#v", fromFlag.PublicOrigins)
	}
	local, err := parseArgsOutput([]string{"local", "--data-dir", t.TempDir()}, discard())
	if err != nil {
		t.Fatal(err)
	}
	if len(local.PublicOrigins) != 0 {
		t.Fatalf("local mode stored origins %#v", local.PublicOrigins)
	}
}

func TestHubTransportFlagsAndEnvironment(t *testing.T) {
	t.Setenv("AGENTREPO_LISTEN_HOST", "0.0.0.0")
	t.Setenv("AGENTREPO_TLS_CERT", "/env/cert.pem")
	t.Setenv("AGENTREPO_TLS_KEY", "/env/key.pem")
	t.Setenv("AGENTREPO_TRUST_SAME_HOST_PROXY", "true")
	t.Setenv("AGENTREPO_ADMIN_PASSWORD", "")

	fromEnv, err := parseArgsOutput([]string{"hub", "--data-dir", t.TempDir()}, discard())
	if err != nil {
		t.Fatal(err)
	}
	if fromEnv.ListenHost != "0.0.0.0" || fromEnv.TLSCert != "/env/cert.pem" ||
		fromEnv.TLSKey != "/env/key.pem" || !fromEnv.TrustSameHostProxy {
		t.Fatalf("env transport = %+v", fromEnv)
	}

	fromFlag, err := parseArgsOutput([]string{
		"hub", "--data-dir", t.TempDir(),
		"--listen-host", "127.0.0.1",
		"--tls-cert", "/flag/cert.pem",
		"--tls-key", "/flag/key.pem",
		"--trust-same-host-proxy=false",
	}, discard())
	if err != nil {
		t.Fatal(err)
	}
	if fromFlag.ListenHost != "127.0.0.1" || fromFlag.TLSCert != "/flag/cert.pem" ||
		fromFlag.TLSKey != "/flag/key.pem" || fromFlag.TrustSameHostProxy {
		t.Fatalf("flag transport = %+v", fromFlag)
	}

	legacy, err := parseArgsOutput([]string{
		"hub", "--data-dir", t.TempDir(), "--trust-tailscale-serve",
	}, discard())
	if err != nil {
		t.Fatal(err)
	}
	if !legacy.TrustSameHostProxy || !legacy.TrustTailscaleServe {
		t.Fatalf("legacy trust alias = %+v", legacy)
	}
}

func TestVerifyCommand(t *testing.T) {
	dir := t.TempDir()
	cfg, err := parseArgsOutput([]string{"verify", "--data-dir", dir}, discard())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Kind != app.Verify || cfg.DataDir != dir {
		t.Fatalf("cfg = %+v", cfg)
	}
	if _, err := parseArgsOutput([]string{"verify", "--data-dir"}, discard()); err == nil {
		t.Fatal("missing data-dir value must fail")
	}
}

func TestBackupRestoreCommands(t *testing.T) {
	dir := t.TempDir()
	backup, err := parseArgsOutput([]string{"backup", "--data-dir", dir, "--out", "snapshot.db"}, discard())
	if err != nil || backup.Kind != app.Backup || backup.BackupPath != "snapshot.db" {
		t.Fatalf("backup = %+v err=%v", backup, err)
	}
	restore, err := parseArgsOutput([]string{"restore", "--data-dir", dir, "--backup", "snapshot.db"}, discard())
	if err != nil || restore.Kind != app.Restore || restore.RestorePath != "snapshot.db" {
		t.Fatalf("restore = %+v err=%v", restore, err)
	}
}

func TestUnknownCommandAndFlag(t *testing.T) {
	if _, err := parseArgsOutput([]string{"sync"}, discard()); err == nil || !strings.Contains(err.Error(), "未知命令") {
		t.Fatalf("unknown command error = %v", err)
	}
	if _, err := parseArgsOutput([]string{"--not-a-flag"}, discard()); err == nil {
		t.Fatal("unknown flag must fail")
	}
}

type fakeCatalogAgent struct {
	agentcatalog.Agent
	name       string
	legacyFlag string
}

func (f fakeCatalogAgent) Name() string           { return f.name }
func (f fakeCatalogAgent) LegacyHomeFlag() string { return f.legacyFlag }

func TestApplyCatalogDefaultsFillsNonLegacyAgentsWithoutOverridingExplicit(t *testing.T) {
	cfg := app.Config{AgentCatalog: agentcatalog.NewConfig()}
	cfg.AgentCatalog.Set("explicit", "/explicit-home", "/explicit-bin")
	cfg.AgentCatalog.Set("extra-with-bin", "", "/extra-bin")

	defaults := agentcatalog.NewConfig()
	defaults.Set("legacy", "/default-legacy", "")
	defaults.Set("explicit", "/default-explicit", "")
	defaults.Set("extra", "/default-extra", "")
	defaults.Set("extra-with-bin", "/default-extra-bin", "")

	agents := []agentcatalog.Agent{
		fakeCatalogAgent{name: "legacy", legacyFlag: "legacy-home"},
		fakeCatalogAgent{name: "explicit"},
		fakeCatalogAgent{name: "extra"},
		fakeCatalogAgent{name: "extra-with-bin"},
		fakeCatalogAgent{name: "unconfigured"},
	}

	applyCatalogDefaults(&cfg, agents, defaults, map[string]string{"explicit": "/explicit-home"})

	if got := cfg.AgentCatalog.Get("legacy").Home; got != "" {
		t.Fatalf("legacy agent should not be populated in generic config: got %q", got)
	}
	if got := cfg.AgentCatalog.Get("explicit"); got.Home != "/explicit-home" || got.Bin != "/explicit-bin" {
		t.Fatalf("explicit agent overwritten: %+v", got)
	}
	if got := cfg.AgentCatalog.Get("extra").Home; got != "/default-extra" {
		t.Fatalf("extra agent home = %q, want /default-extra", got)
	}
	if got := cfg.AgentCatalog.Get("extra-with-bin"); got.Home != "/default-extra-bin" || got.Bin != "/extra-bin" {
		t.Fatalf("extra-with-bin = %+v", got)
	}
	if got := cfg.AgentCatalog.Get("unconfigured").Home; got != "" {
		t.Fatalf("unconfigured agent home = %q, want empty", got)
	}
}

func discard() *strings.Builder { return &strings.Builder{} }
