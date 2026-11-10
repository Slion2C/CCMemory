package app

import (
	"context"
	"errors"
	"testing"

	"agentrepo/internal/runner"
	"agentrepo/internal/sessions"
)

type acquisitionProcess struct{ stopped bool }

func (p *acquisitionProcess) Pause(context.Context) error { return nil }
func (p *acquisitionProcess) Stop(context.Context) error  { p.stopped = true; return nil }
func (p *acquisitionProcess) Close() error                { return nil }

func TestRunnerDefaultsToAssumedNativeAcquisition(t *testing.T) {
	process := &acquisitionProcess{}
	x := &runner.Executor{Start: func(context.Context, sessions.RunView) (runner.ManagedProcess, error) { return process, nil }}
	p := runnerProtocol(Config{}, nil, nil, x, nil)
	got, err := p.Acquire(context.Background(), sessions.RunView{ID: "default-run"})
	if err != nil || got.Process != process || got.Handle != "assumed-native-default-run" || process.stopped {
		t.Fatalf("default acquisition: %+v %v", got, err)
	}
}

func TestRunnerConfiguredAcquisitionStillRejectsAndStops(t *testing.T) {
	process := &acquisitionProcess{}
	x := &runner.Executor{Start: func(context.Context, sessions.RunView) (runner.ManagedProcess, error) { return process, nil }}
	want := errors.New("native verification failed")
	cfg := Config{RunnerConfig: RunnerConfig{SessionAcquisition: func(context.Context, sessions.RunView, runner.ManagedProcess) (string, error) { return "", want }}}
	p := runnerProtocol(cfg, nil, nil, x, nil)
	if _, err := p.Acquire(context.Background(), sessions.RunView{ID: "checked-run"}); !errors.Is(err, want) || !process.stopped {
		t.Fatalf("verifier bypassed or process left alive: %v", err)
	}
}
