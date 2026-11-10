package app

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"agentrepo/internal/runner"
	"agentrepo/internal/sessions"
)

func TestResumeMissingClaudeReportsLaunchErrorBeforeProcessCreation(t *testing.T) {
	item, _ := newCaptureClaude(t)
	cfg := Config{DataDir: t.TempDir(), AgentConfig: AgentConfig{ClaudeBin: filepath.Join(t.TempDir(), "missing-claude")}}
	source := fixedSource{items: []sessions.Session{item}}
	executor, err := runnerExecutor(cfg, source, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	p := runnerProtocol(cfg, source, nil, executor, nil)
	_, err = p.Acquire(context.Background(), sessions.RunView{NativeKey: item.Key, Home: item.Home})
	var acquisition *runner.AcquisitionError
	if !errors.As(err, &acquisition) {
		t.Fatalf("expected a launch failure, got %v", err)
	}
	f := acquisition.Failure
	if f.ProcessState != "not_created" || f.SessionAcquired != "never" || !strings.Contains(f.Message, "--claude-bin") {
		t.Fatalf("missing executable reported as %+v", f)
	}
}
