package runner_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"agentrepo/internal/runner"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
)

func TestProtocolRunnerAbnormalRestartWaitsForAdminWithoutStopProof(t *testing.T) {
	old, transport, id := protocolSetup(t)
	process := &protocolProcess{}
	old.Acquire = func(context.Context, sessions.RunView) (runner.AcquiredProcess, error) {
		return runner.AcquiredProcess{Process: process, Handle: "fixture-native"}, nil
	}
	reserveProtocol(t, transport, id, "crashed-run")
	if err := old.Step(context.Background(), "token"); err != nil {
		t.Fatal(err)
	}
	runner.ReleaseCrashFixtureLocks(old)
	// Simulate loss of the old supervisor, not a trusted normal shutdown.
	next := &runner.ProtocolRunner{Dir: old.Dir, Transport: transport, Source: old.Source, Adapters: old.Adapters}
	if err := next.Bind("a", "replacement-runtime"); err != nil {
		t.Fatal(err)
	}
	if err := next.Step(context.Background(), "token"); !errors.Is(err, runner.ErrReplacementPending) {
		t.Fatalf("expected waiting: %v", err)
	}
	pending := next.WaitingReplacement
	if pending == nil || pending.NewRuntime.ID != "replacement-runtime" {
		t.Fatal("missing waiting contract")
	}
	if _, err := os.Stat(filepath.Join(old.Dir, "runner", "stopped-runtime.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("invented old proof")
	}
	if err := next.Step(context.Background(), "token"); !errors.Is(err, runner.ErrReplacementPending) || next.WaitingReplacement.ID != pending.ID {
		t.Fatal("pending retry not stable")
	}
	tuple := lineage.RuntimeReplacement{ID: pending.ID, OldRuntime: pending.OldRuntime, NewRuntime: pending.NewRuntime}
	admin := lineage.Caller{Principal: "admin", Admin: true, Repos: []string{"*"}}
	if _, err := transport.service.Apply(context.Background(), admin, lineage.Request{Version: 1, Action: "runtime.replacement.confirm", RequestID: "confirm", Replacement: &tuple}); err != nil {
		t.Fatal(err)
	}
	if err := next.Step(context.Background(), "token"); err != nil {
		t.Fatal(err)
	}
	if next.WaitingReplacement != nil {
		t.Fatal("replacement still waiting")
	}
	state, err := transport.service.Get(context.Background(), protocolActor(), id)
	if err != nil {
		t.Fatal(err)
	}
	if state.Runs["crashed-run"].State != "stop_unknown" || state.Runs["crashed-run"].Evidence != nil {
		t.Fatal("replacement invented stop")
	}
	if process.stops != 0 {
		t.Fatal("replacement claimed control of lost supervisor")
	}
	if err = next.Close(); err != nil {
		t.Fatal(err)
	}
}
