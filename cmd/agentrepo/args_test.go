package main

import (
	"strings"
	"testing"

	"agentrepo/internal/mode"
)

func TestLegacyFlagsSelectLocalMode(t *testing.T) {
	cfg, err := parseArgsOutput([]string{"--port", "0", "--data-dir", t.TempDir(), "--codex-home", t.TempDir()}, discard())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Kind != mode.Local || cfg.Port != 0 {
		t.Fatalf("cfg = %+v", cfg)
	}
}

func TestExplicitModes(t *testing.T) {
	for _, kind := range []mode.Kind{mode.Local, mode.Hub, mode.Runner} {
		args := []string{string(kind), "--data-dir", t.TempDir(), "--port", "0"}
		if kind == mode.Runner {
			args = append(args, "--hub", "http://127.0.0.1:9")
		}
		cfg, err := parseArgsOutput(args, discard())
		if err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
		if cfg.Kind != kind {
			t.Fatalf("kind = %s", cfg.Kind)
		}
		if kind == mode.Runner && cfg.HubURL != "http://127.0.0.1:9" {
			t.Fatalf("hub url = %s", cfg.HubURL)
		}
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

func discard() *strings.Builder { return &strings.Builder{} }
