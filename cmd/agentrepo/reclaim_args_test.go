package main

import (
	"agentrepo/internal/app"
	"testing"
)

func TestCodeReclaimDefaultsToPreviewAndRejectsArchiveDelete(t *testing.T) {
	cfg, err := parseArgsOutput([]string{"code-reclaim", "--data-dir", t.TempDir(), "--attempt", "attempt-path"}, discard())
	if err != nil || cfg.Kind != app.CodeReclaim || cfg.ReclaimAttempt != "attempt-path" {
		t.Fatalf("preview args: %+v %v", cfg, err)
	}
	for _, flag := range []string{"--archive", "--delete"} {
		if _, err := parseArgsOutput([]string{"code-reclaim", flag}, discard()); err == nil {
			t.Fatalf("unexpected destructive flag: %s", flag)
		}
	}
}
