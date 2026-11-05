package runner_test

import (
	"context"
	"testing"

	"agentrepo/internal/runner"
	"agentrepo/internal/sessions"
)

// The same real protocol service must defer tool bodies for an owned managed
// lease, not just for external observer leases. The process handle is a test
// fixture here; this checks scheduling, not native Agent acquisition.
func TestIndependentManagedStepDefersToolBodies(t *testing.T) {
	p, rec, id, file := deferredSetup(t)
	defer p.Close()
	reserveProtocol(t, rec.inner, id, "review-managed-run")
	process := &protocolProcess{}
	p.Acquire = func(context.Context, sessions.RunView) (runner.AcquiredProcess, error) {
		return runner.AcquiredProcess{Process: process, Handle: "assumed-native-review-fixture"}, nil
	}
	if err := p.Step(context.Background(), "token"); err != nil {
		t.Fatal(err)
	}
	state := snapshotState(t, rec.inner, id)
	if state.Lease == nil || state.Lease.Mode != "managed" {
		t.Fatal("fixture needs a managed lease")
	}
	rec.actions = nil
	appendToolRecord(t, file)
	if err := p.Step(context.Background(), "token"); err != nil {
		t.Fatal(err)
	}
	if batches := rec.bodyBatches(); len(batches) != 0 {
		t.Fatalf("managed Step sent %d tool bodies before the delta interval", len(batches))
	}
}
