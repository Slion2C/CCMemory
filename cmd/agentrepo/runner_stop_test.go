package main

import (
	"agentrepo/internal/app"
	"testing"
)

func TestRunnerStopArgs(t *testing.T) {
	dir := t.TempDir()
	cfg, err := parseArgsOutput([]string{"runner-stop", "--data-dir", dir}, discard())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Kind != app.RunnerStop || cfg.DataDir != dir {
		t.Fatalf("unexpected config: %+v", cfg)
	}
}
