package sqlite

import (
	"context"
	"errors"
	"testing"

	"agentrepo/internal/sessions/lineage"
)

// adminActor is the operator identity the transport would construct after an
// authenticated administrator login. Requests cannot set it.
func adminActor() lineage.Caller {
	return lineage.Caller{Principal: "admin", Admin: true, Repos: []string{"*"}}
}

func (f *protocolFixture) applyAs(caller lineage.Caller, q lineage.Request) (lineage.Result, error) {
	return f.svc.Apply(context.Background(), caller, q)
}

func (f *protocolFixture) setPolicy(policy string) {
	f.t.Helper()
	q := f.q("session.policy", f.a)
	q.TransportPolicy = policy
	_, err := f.svc.Apply(context.Background(), adminActor(), q)
	if err != nil {
		f.t.Fatalf("session.policy %s: %v", policy, err)
	}
}

// A lineage that predates the policy field keeps uploading history. The empty
// value must never be read as connect-only.
func TestTransportPolicyDefaultsToSync(t *testing.T) {
	f := newProtocolFixture(t)
	if got := f.state().TransportPolicy; got != "" {
		t.Fatalf("new lineage carries policy %q", got)
	}
	if f.state().ConnectOnly() {
		t.Fatal("a lineage without a policy must be sync, not connect-only")
	}
	claim := f.observe(f.a)
	lines := []string{"{\"messages\":[]}\n"}
	f.apply(f.batch(claim, lineage.EmptyHead(), lines...))
	if f.state().HistoryHead.Records != 1 {
		t.Fatal("sync lineage could not upload history")
	}
}

// Only an authenticated administrator may change the policy, and the decision is
// persisted with a version so a peer can refuse an unknown contract.
func TestTransportPolicyRequiresAdminAndRecordsVersion(t *testing.T) {
	f := newProtocolFixture(t)
	q := f.q("session.policy", f.a)
	q.TransportPolicy = lineage.TransportPolicyConnectOnly
	if _, err := f.applyAs(lineage.Caller{Principal: "device:a", DeviceID: "a", Repos: []string{"git:host/org/repo"}}, q); !errors.Is(err, lineage.ErrForbidden) {
		t.Fatalf("non-admin policy change: got %v want forbidden", err)
	}
	if f.state().ConnectOnly() {
		t.Fatal("a refused change still altered the policy")
	}
	q = f.q("session.policy", f.a)
	q.TransportPolicy = "upload-everything"
	if _, err := f.applyAs(adminActor(), q); !errors.Is(err, lineage.ErrConflict) {
		t.Fatalf("unknown policy: got %v want conflict", err)
	}
	f.setPolicy(lineage.TransportPolicyConnectOnly)
	state := f.state()
	if !state.ConnectOnly() {
		t.Fatal("connect-only was not persisted")
	}
	if state.TransportPolicyVersion != lineage.TransportPolicyVersion {
		t.Fatalf("policy version = %d", state.TransportPolicyVersion)
	}
	if state.TransportPolicyUpdatedAt.IsZero() {
		t.Fatal("policy change has no timestamp")
	}
}

// A connect-only lineage refuses every content upload while still accepting the
// control actions a remote terminal needs.
func TestConnectOnlyRefusesContentUploadsButKeepsControl(t *testing.T) {
	f := newProtocolFixture(t)
	f.setPolicy(lineage.TransportPolicyConnectOnly)

	// Control stays available: observe, reserve, activate.
	claim := f.managed()

	// Content uploads are refused, and the refusal does not move the head.
	lines := []string{"{\"messages\":[]}\n"}
	f.reject(f.batch(claim, lineage.EmptyHead(), lines...), lineage.ErrTransportPolicy)
	if f.state().HistoryHead != lineage.EmptyHead() {
		t.Fatal("a refused batch advanced the canonical head")
	}

	publish := f.q("live.publish", f.a)
	publish.Claim, publish.RunID = claim, "run-a"
	publish.Live = lineage.NewLivePublish(lineage.KindProjection, "b-1", []byte("{}"), true, "")
	f.reject(publish, lineage.ErrTransportPolicy)

	checkpoint := f.q("checkpoint.put", f.a)
	checkpoint.Claim, checkpoint.RunID = claim, "run-a"
	checkpoint.Checkpoint = &lineage.Checkpoint{ID: "cp-1", Manifest: strings64(), CaptureMode: "live", Recoverability: "partial", Claim: claim}
	f.reject(checkpoint, lineage.ErrTransportPolicy)

	// An observer registration without bodies stays valid for heartbeats.
	register := f.q("observer.register", f.a)
	register.WantLease = true
	if _, err := f.applyAs(actor(f.a), register); err != nil {
		t.Fatalf("connect-only registration: %v", err)
	}
}

func strings64() string {
	return "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
} // Connect-only Runs freeze the policy at reservation. A later session change
// cannot turn a running Run back into a backup writer, and a policy change is
// refused while the lineage is not quiescent.
func TestConnectOnlyRunFreezesPolicyAndBlocksHotSwitch(t *testing.T) {
	f := newProtocolFixture(t)
	f.setPolicy(lineage.TransportPolicyConnectOnly)
	claim := f.managed()

	// The lease is live, so the session policy cannot change now.
	q := f.q("session.policy", f.a)
	q.TransportPolicy = lineage.TransportPolicySync
	if _, err := f.applyAs(adminActor(), q); !errors.Is(err, lineage.ErrTransportPolicy) {
		t.Fatalf("hot policy switch: got %v want transport policy", err)
	}
	run := f.state().Runs["run-a"]
	if lineage.NormalizeTransportPolicy(run.TransportPolicy) != lineage.TransportPolicyConnectOnly {
		t.Fatalf("Run policy = %q", run.TransportPolicy)
	}
	_ = claim
}

// A connect-only stop records the process fact without inventing a final local
// head or a checkpoint.
func TestConnectOnlyStopEvidenceRecordsUnsyncedHistory(t *testing.T) {
	f := newProtocolFixture(t)
	f.setPolicy(lineage.TransportPolicyConnectOnly)
	claim := f.managed()
	head := f.state().HistoryHead
	active := uint32(0)
	evidence := &lineage.Evidence{ID: "evidence-1", RunID: "run-a", EpochAtStop: claim.Epoch, Supervisor: "windows-job", InputClosed: true, ActiveProcesses: &active, FinalHistory: head, HistoryUnsynced: true}
	q := f.q("stop.evidence", f.a)
	q.Claim, q.RunID, q.Evidence = claim, "run-a", evidence
	f.apply(q)

	state := f.state()
	run := state.Runs["run-a"]
	if run.State != "stopped" || run.Evidence == nil || !run.Evidence.HistoryUnsynced {
		t.Fatalf("connect-only stop did not record unsynced evidence: %+v", run)
	}
	if state.HistoryHead != head {
		t.Fatal("a connect-only stop moved the canonical head")
	}
	if state.Lease == nil || state.Lease.Mode != "observed" || state.Lease.RunID != "" {
		t.Fatalf("a connect-only stop did not retain observation: %+v", state.Lease)
	}

	// The same evidence cannot name a checkpoint, because none was uploaded.
	bad := *evidence
	bad.ID = "evidence-2"
	bad.CheckpointID = "cp-1"
	q = f.q("stop.evidence", f.b)
	q.Claim, q.RunID, q.Evidence = claim, "run-a", &bad
	if _, err := f.applyAs(actor(f.b), q); err == nil {
		t.Fatal("connect-only evidence attached a checkpoint")
	}
}

func TestConnectOnlyCapabilityIsAdvertised(t *testing.T) {
	f := newProtocolFixture(t)
	snap, err := f.svc.Snapshot(context.Background(), adminActor())
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, capability := range snap.Capabilities {
		if capability == lineage.CapabilityConnectOnly {
			found = true
		}
	}
	if !found {
		t.Fatalf("connect-only capability missing from %v", snap.Capabilities)
	}
}
