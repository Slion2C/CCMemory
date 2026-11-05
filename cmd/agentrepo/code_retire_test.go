package main

import (
	"agentrepo/internal/app"
	"testing"
)

func TestCodeReclaimExplicitRetireFlags(t *testing.T) {
	cfg, err := parseArgsOutput([]string{"code-reclaim", "--data-dir", t.TempDir(), "--archive", "--attempt", "fixture-attempt", "--expected-ledger-hash", "fixture-hash"}, discard())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Kind != app.CodeReclaim || !cfg.ReclaimArchive || cfg.ReclaimAttempt != "fixture-attempt" || cfg.ReclaimExpectedLedgerHash != "fixture-hash" {
		t.Fatalf("unexpected flags: %+v", cfg)
	}
}
