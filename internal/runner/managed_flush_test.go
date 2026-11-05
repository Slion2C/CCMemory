package runner_test

import (
	"context"
	"testing"

	"agentrepo/internal/runner"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
)

// A managed run's tool body is held back by Step, then delivered by the same budgeted
// FlushCanonical that observed leases use. The head reaches the local tail, and the
// lease stays the managed lease the run holds.
func TestManagedTailFlushesThroughFlushCanonical(t *testing.T) {
	p, rec, id, file := deferredSetup(t)
	defer p.Close()
	reserveProtocol(t, rec.inner, id, "managed-flush-run")
	process := &protocolProcess{}
	p.Acquire = func(context.Context, sessions.RunView) (runner.AcquiredProcess, error) {
		return runner.AcquiredProcess{Process: process, Handle: "assumed-native-managed-flush"}, nil
	}
	if err := p.Step(context.Background(), "token"); err != nil {
		t.Fatal(err)
	}
	rec.actions = nil
	appendToolRecord(t, file)
	if err := p.Step(context.Background(), "token"); err != nil {
		t.Fatal(err)
	}
	if n := len(rec.bodyBatches()); n != 0 {
		t.Fatalf("managed Step sent %d tool bodies", n)
	}

	s := snapshotState(t, rec.inner, id)
	if s.Lease == nil || s.Lease.Mode != "managed" {
		t.Fatal("fixture needs a managed lease")
	}
	scan := readScan(t, file)
	if err := p.FlushCanonical(context.Background(), "token", s.Lease.Runtime, &s, lineage.Copy{ID: s.Lease.CopyID}, scan, nil, nil); err != nil {
		t.Fatalf("managed tail flush: %v", err)
	}
	if local := scan.Heads[len(scan.Heads)-1]; s.HistoryHead != local {
		t.Fatalf("managed flush head %+v != local %+v", s.HistoryHead, local)
	}
	if n := len(rec.bodyBatches()); n == 0 {
		t.Fatal("the deferred managed tail must be delivered by the flush")
	}
}
