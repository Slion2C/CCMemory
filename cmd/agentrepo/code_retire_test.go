package main

import (
	"agentrepo/internal/app"
	"testing"
)

func TestCodeReclaimExplicitRetireFlags(t *testing.T) {
	cfg, err := parseArgsOutput([]string{"code-reclaim", "--data-dir", t.TempDir(), "--retire", "--attempt", "fixture-attempt", "--expected-ledger-hash", "fixture-hash"}, discard())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Kind != app.CodeReclaim || !cfg.ReclaimRetire || cfg.ReclaimAttempt != "fixture-attempt" || cfg.ReclaimExpectedLedgerHash != "fixture-hash" {
		t.Fatalf("unexpected flags: %+v", cfg)
	}
}
