package sqlite

import (
	"context"
	"testing"
	"time"

	"agentrepo/internal/sessions/lineage"
)

func TestMaintenanceTransfersOnlyOnActivationAndSurvivesExpiryAndRestart(t *testing.T) {
	f := newProtocolFixture(t)
	ctx := context.Background()
	admin := lineage.Caller{Principal: "admin", Admin: true}
	assertOwner := func(device string) lineage.State {
		t.Helper()
		s := f.state()
		if s.MaintenanceDeviceID != device {
			t.Fatalf("maintenance device = %q, want %q", s.MaintenanceDeviceID, device)
		}
		return s
	}
	stop := func(claim lineage.Claim, id string) {
		t.Helper()
		zero := uint32(0)
		q := f.q("stop.evidence", claim.Runtime)
		q.Claim, q.RunID = claim, id
		q.Evidence = &lineage.Evidence{ID: "stop-" + id, RunID: id, EpochAtStop: claim.Epoch, Supervisor: "windows-job", InputClosed: true, ActiveProcesses: &zero, FinalHistory: f.state().HistoryHead}
		s := f.apply(q).State
		if s.Lease == nil || s.Lease.Mode != "observed" || s.Lease.RunID != "" || s.Lease.Runtime != claim.Runtime {
			t.Fatalf("stop did not atomically retain observation: %+v", s.Lease)
		}
	}
	prepareB := func(id string) lineage.Request {
		t.Helper()
		if _, err := f.svc.StartInWorkspace(ctx, admin, "x0", "b", id, false, "", "C:/B/repo", false); err != nil {
			t.Fatal(err)
		}
		s := assertOwner("a")
		release := f.q("observer.release", f.a)
		release.Claim = s.Lease.Claim
		f.apply(release)
		q := f.q("start.reserve", f.b)
		q.RunID, q.ReservationID, q.ExpectedHead = id, "res-"+id, s.HistoryHead
		f.apply(q)
		if assertOwner("a").Lease != nil {
			t.Fatal("preparation granted observation to B")
		}
		return q
	}

	a := f.managed()
	stop(a, "run-a")
	assertOwner("a")
	failed := prepareB("failed-b")
	failed.Action, failed.RequestID = "start_failed", "failed-b-report"
	failed.Failure = &lineage.StartFailure{Reason: "auth_required", ProcessState: "not_created", SessionAcquired: "never"}
	f.apply(failed)
	assertOwner("a")
	f.observe(f.a)
	active := prepareB("run-b")
	active.Action, active.RequestID, active.SessionAcquired, active.ProcessHandle = "lease.activate", "activate-b", "yes", "job-b"
	b := f.apply(active).State.Lease.Claim
	assertOwner("b")
	stop(b, "run-b")
	f.clock.Add(61)
	if assertOwner("b").Lease != nil {
		t.Fatal("expired lease remained live")
	}
	claimA := f.q("observer.register", f.a)
	claimA.WantLease = true
	if got := f.apply(claimA); got.Authority != "none" || got.State.Lease != nil {
		t.Fatal("identical A history stole expired B observation")
	}

	// Reopen the actual SQLite store: the owner must not be an in-memory hint.
	path := f.store.Path()
	if err := f.store.Close(); err != nil {
		t.Fatal(err)
	}
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	f.store = st
	f.svc = lineage.New(st, lineage.Options{Now: func() time.Time { return time.Unix(f.clock.Load(), 0) }})
	assertOwner("b")
	f.apply(f.q("runtime.release", f.b))
	q := f.q("runtime.register", f.b)
	q.Runtime.ID = "b-reconnected"
	f.b = *f.apply(q).Runtime
	f.observe(f.b)
	if s := assertOwner("b"); s.Lease == nil || s.Lease.Runtime != f.b || s.Lease.Mode != "observed" {
		t.Fatal("B did not recover its observation under the new runtime")
	}
}
