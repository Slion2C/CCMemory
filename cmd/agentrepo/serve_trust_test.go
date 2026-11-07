package main

import (
	"strings"
	"testing"
)

// Authored only. No CLI/build/test command was executed for this change.
func TestHubServeTrustEnvironmentAndExplicitFlag(t *testing.T) {
	t.Setenv("AGENTREPO_TRUST_TAILSCALE_SERVE", "true")
	cfg, err := parseArgsOutput([]string{"hub", "--data-dir", t.TempDir()}, discard())
	if err != nil || !cfg.TrustTailscaleServe {
		t.Fatal("Hub did not read explicit Serve trust environment")
	}
	cfg, err = parseArgsOutput([]string{"hub", "--trust-tailscale-serve=false", "--data-dir", t.TempDir()}, discard())
	if err != nil || cfg.TrustTailscaleServe {
		t.Fatal("explicit false flag did not override environment")
	}
	t.Setenv("AGENTREPO_TRUST_TAILSCALE_SERVE", "false")
	cfg, err = parseArgsOutput([]string{"hub", "--trust-tailscale-serve", "--data-dir", t.TempDir()}, discard())
	if err != nil || !cfg.TrustTailscaleServe {
		t.Fatal("explicit true flag was ignored")
	}
}

func TestServeTrustInvalidEnvironmentDoesNotExposeInput(t *testing.T) {
	const invalid = "unrelated-private-input"
	t.Setenv("AGENTREPO_TRUST_TAILSCALE_SERVE", invalid)
	_, err := parseArgsOutput([]string{"hub", "--data-dir", t.TempDir()}, discard())
	if err == nil || strings.Contains(err.Error(), invalid) {
		t.Fatal("invalid Serve trust setting was accepted or echoed")
	}
	cfg, err := parseArgsOutput([]string{"local", "--data-dir", t.TempDir()}, discard())
	if err != nil || cfg.TrustTailscaleServe {
		t.Fatal("Hub-only proxy environment affected local mode")
	}
}
