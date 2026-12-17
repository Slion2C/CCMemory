package sqlite

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agentrepo/internal/sessions/lineage"
)

type protocolFixture struct {
	t      *testing.T
	store  *Store
	svc    *lineage.Service
	clock  atomic.Int64
	seq    atomic.Int64
	a, b   lineage.Runtime
	ca, cb lineage.Copy
}

func newProtocolFixture(t *testing.T) *protocolFixture {
	t.Helper()
	st, err := Open(filepath.Join(t.TempDir(), "protocol.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	f := &protocolFixture{t: t, store: st}
	f.clock.Store(time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC).Unix())
	f.svc = lineage.New(st, lineage.Options{
		Now:           func() time.Time { return time.Unix(f.clock.Load(), 0) },
		HandoffAgents: testLineageHandoffAgents{},
	})
	f.a = lineage.Runtime{DeviceID: "a", ID: "a-runtime", MachineID: "machine-a"}
	f.b = lineage.Runtime{DeviceID: "b", ID: "b-runtime", MachineID: "machine-b"}
	f.a = *f.apply(f.q("runtime.register", f.a)).Runtime
	f.b = *f.apply(f.q("runtime.register", f.b)).Runtime
	q := f.q("lineage.create", f.a)
	q.RepoKey = "git:host/org/repo"
	f.apply(q)
	f.ca = lineage.Copy{ID: "copy-a", DeviceID: "a", HomeID: "home-a", FileInstanceID: "file-a", NativeKey: "codex:session", LineageID: "x0"}
	f.cb = lineage.Copy{ID: "copy-b", DeviceID: "b", HomeID: "home-b", FileInstanceID: "file-b", NativeKey: "codex:session", LineageID: "x0"}
	q = f.q("copy.register", f.a)
	q.Copy = f.ca
	f.apply(q)
	q = f.q("copy.register", f.b)
	q.Copy = f.cb
	f.apply(q)
	return f
}

func (f *protocolFixture) q(action string, runtime lineage.Runtime) lineage.Request {
	copy := f.ca
	if runtime.DeviceID == "b" {
		copy = f.cb
	}
	return lineage.Request{Version: lineage.Version, Action: action, RequestID: fmt.Sprintf("q-%d", f.seq.Add(1)), LineageID: "x0", Runtime: runtime, Copy: copy, Base: lineage.EmptyHead(), LocalHead: lineage.EmptyHead()}
}
func actor(r lineage.Runtime) lineage.Caller {
	return lineage.Caller{Principal: "device:" + r.DeviceID, DeviceID: r.DeviceID, Repos: []string{"git:host/org/repo"}}
}
func (f *protocolFixture) apply(q lineage.Request) lineage.Result {
	f.t.Helper()
	r, err := f.svc.Apply(context.Background(), actor(q.Runtime), q)
	if err != nil {
		f.t.Fatalf("%s: %v", q.Action, err)
	}
	return r
}
func (f *protocolFixture) reject(q lineage.Request, want error) {
	f.t.Helper()
	_, err := f.svc.Apply(context.Background(), actor(q.Runtime), q)
	if !errors.Is(err, want) {
		f.t.Fatalf("%s: got %v want %v", q.Action, err, want)
	}
}
func (f *protocolFixture) state() lineage.State {
	f.t.Helper()
	s, err := f.svc.Get(context.Background(), actor(f.a), "x0")
	if err != nil {
		f.t.Fatal(err)
	}
	return s
}
func (f *protocolFixture) observe(r lineage.Runtime) lineage.Claim {
	q := f.q("observer.register", r)
	q.WantLease = true
	return f.apply(q).State.Lease.Claim
}
func (f *protocolFixture) reserve(claim lineage.Claim, run string) lineage.Request {
	q := f.q("start.reserve", claim.Runtime)
	q.RunID, q.ReservationID, q.Claim, q.ExpectedHead = run, "reservation-"+run, claim, f.state().HistoryHead
	f.apply(q)
	return q
}
func (f *protocolFixture) managed() lineage.Claim {
	claim := f.observe(f.a)
	q := f.reserve(claim, "run-a")
	q.Action, q.RequestID, q.SessionAcquired, q.ProcessHandle = "lease.upgrade", "upgrade-a", "yes", "job-a"
	return f.apply(q).State.Lease.Claim
}
func (f *protocolFixture) batch(claim lineage.Claim, base lineage.Head, lines ...string) lineage.Request {
	q := f.q("history.batch", claim.Runtime)
	q.Claim, q.ExpectedHead, q.Lines, q.BatchID = claim, base, lines, q.RequestID
	q.ResultingHead, _ = lineage.Advance(base, lines)
	return q
}

func TestProtocolConcurrentObserversAndUploadFencing(t *testing.T) {
	f := newProtocolFixture(t)
	var wg sync.WaitGroup
	results := make(chan lineage.Result, 2)
	errs := make(chan error, 2)
	for _, runtime := range []lineage.Runtime{f.a, f.b} {
		q := f.q("observer.register", runtime)
		q.WantLease = true
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, err := f.svc.Apply(context.Background(), actor(q.Runtime), q)
			results <- r
			errs <- err
		}()
	}
	wg.Wait()
	close(results)
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	winners := 0
	for result := range results {
		if result.Authority == "claim" {
			winners++
		}
	}
	if winners != 1 {
		t.Fatalf("got %d holders", winners)
	}
	claim := f.state().Lease.Claim
	f.apply(f.batch(claim, lineage.EmptyHead(), "{\"owner\":true}\n"))
	forged := claim
	forged.Runtime, forged.CopyID = f.b, f.cb.ID
	if claim.Runtime == f.b {
		forged.Runtime, forged.CopyID = f.a, f.ca.ID
	}
	f.reject(f.batch(forged, f.state().HistoryHead, "{}\n"), lineage.ErrFenced)
	if f.state().HistoryHead.Records != 1 {
		t.Fatal("nonholder advanced head")
	}
}

func TestProtocolBatchRetryAndBodyCollision(t *testing.T) {
	f := newProtocolFixture(t)
	claim := f.observe(f.a)
	q := f.batch(claim, lineage.EmptyHead(), "{}\n")
	first := f.apply(q)
	if retry := f.apply(q); retry.State.HistoryHead != first.State.HistoryHead {
		t.Fatal("retry changed result")
	}
	q.RequestID = "lost-ack-new-request"
	f.apply(q)
	if f.state().HistoryHead.Records != 1 {
		t.Fatal("batch duplicated")
	}
	q.Lines = []string{"[]\n"}
	q.ResultingHead, _ = lineage.Advance(q.ExpectedHead, q.Lines)
	f.reject(q, lineage.ErrConflict)
	q = f.batch(claim, f.state().HistoryHead, "{}\n")
	q.ResultingHead.Hash = strings.Repeat("0", 64)
	f.reject(q, lineage.ErrConflict)
	if f.state().HistoryHead.Records != 1 {
		t.Fatal("failed batch partially committed")
	}
}

func TestProtocolObservedUpgradeAndStartFailure(t *testing.T) {
	f := newProtocolFixture(t)
	claim := f.observe(f.a)
	q := f.reserve(claim, "busy-run")
	q.Action, q.RequestID = "start_failed", "busy-report"
	q.Failure = &lineage.StartFailure{Reason: "native_busy", ProcessState: "not_created", SessionAcquired: "never"}
	r := f.apply(q).State
	if r.Lease.Claim != claim || r.Reservation != nil || r.Runs[q.RunID].State != "not_started" || r.Runs[q.RunID].Evidence != nil {
		t.Fatalf("busy revoked observation or invented evidence: %+v", r)
	}
	q = f.reserve(claim, "good-run")
	upload := f.batch(claim, lineage.EmptyHead(), "{}\n")
	f.apply(upload) // observed writes remain authorized during startup
	q.Action, q.RequestID, q.SessionAcquired, q.ProcessHandle = "lease.upgrade", "good-upgrade", "yes", "job"
	r = f.apply(q).State
	if r.Lease.Mode != "managed" || r.Lease.Epoch != claim.Epoch+1 {
		t.Fatalf("upgrade: %+v", r.Lease)
	}
	f.apply(q)                          // ACK-loss replay must not create another epoch
	f.reject(upload, lineage.ErrFenced) // even a previously accepted batch
	if f.state().Epoch != claim.Epoch+1 {
		t.Fatal("retry incremented epoch")
	}
}

func TestProtocolReservationCannotUploadAndUnknownCannotActivate(t *testing.T) {
	f := newProtocolFixture(t)
	q := f.q("start.reserve", f.a)
	q.RunID, q.ReservationID, q.ExpectedHead = "run", "res", lineage.EmptyHead()
	f.apply(q)
	if f.state().Lease != nil {
		t.Fatal("reservation became upload authority")
	}
	f.reject(f.batch(lineage.Claim{Runtime: f.a, CopyID: f.ca.ID}, lineage.EmptyHead(), "{}\n"), lineage.ErrFenced)
	failure := q
	failure.Action, failure.RequestID = "start_failed", "unknown"
	failure.Failure = &lineage.StartFailure{Reason: "unknown", ProcessState: "created_alive_or_unknown", SessionAcquired: "unknown"}
	f.apply(failure)
	q.Action, q.RequestID, q.SessionAcquired, q.ProcessHandle = "lease.activate", "activate-unknown", "yes", "job"
	f.reject(q, lineage.ErrConflict)
	if f.state().Reservation == nil || f.state().Runs["run"].State != "stop_unknown" {
		t.Fatal("unknown process released")
	}
}

func TestProtocolLeaseExpiryRecoveryAndOldEvidence(t *testing.T) {
	f := newProtocolFixture(t)
	old := f.managed()
	f.clock.Add(61)
	if f.state().Runs["run-a"].State != "stop_unknown" {
		t.Fatal("expiry invented stop")
	}
	q := f.q("start.reserve", f.b)
	q.RunID, q.ReservationID, q.ExpectedHead = "run-b", "res-b", lineage.EmptyHead()
	f.reject(q, lineage.ErrRecoveryConfirmation)
	admin := lineage.Caller{Principal: "admin", Admin: true, Repos: []string{"*"}}
	q.RecoveryConfirmed = true
	if _, err := f.svc.Apply(context.Background(), admin, q); err != nil {
		t.Fatal(err)
	}
	q.Action, q.RequestID, q.SessionAcquired, q.ProcessHandle = "lease.activate", "activate-b", "yes", "job-b"
	newClaim := f.apply(q).State.Lease.Claim
	zero := uint32(0)
	evidence := f.q("stop.evidence", f.a)
	evidence.RunID, evidence.Claim = "run-a", old
	evidence.Evidence = &lineage.Evidence{ID: "stop-a", RunID: "run-a", EpochAtStop: old.Epoch, InputClosed: true, Supervisor: "windows-job", ActiveProcesses: &zero, FinalHistory: lineage.EmptyHead()}
	result := f.apply(evidence)
	if !result.Archived || result.State.Lease.Claim != newClaim || result.State.MaintenanceDeviceID != "b" || result.State.Runs["run-a"].State != "stopped" {
		t.Fatalf("old proof changed new owner: %+v", result)
	}
}

func TestProtocolNormalStopDoesNotRequireCheckpoint(t *testing.T) {
	f := newProtocolFixture(t)
	claim := f.managed()
	batch := f.batch(claim, lineage.EmptyHead(), "{}\n")
	f.apply(batch)
	zero := uint32(0)
	q := f.q("stop.evidence", f.a)
	q.RunID, q.Claim = "run-a", claim
	q.Evidence = &lineage.Evidence{ID: "stop", RunID: q.RunID, EpochAtStop: claim.Epoch, InputClosed: true, Supervisor: "windows-job", ActiveProcesses: &zero, FinalHistory: lineage.EmptyHead()}
	f.reject(q, lineage.ErrConflict)
	q.Evidence.FinalHistory = batch.ResultingHead
	r := f.apply(q).State
	if r.Lease == nil || r.Lease.Mode != "observed" || r.Recoverable || r.Runs["run-a"].State != "stopped" {
		t.Fatalf("stop: %+v", r)
	}
	release := f.q("observer.release", f.a)
	release.Claim = r.Lease.Claim
	f.apply(release)
	q = f.q("start.reserve", f.b)
	q.RunID, q.ReservationID, q.ExpectedHead = "run-b", "res-b", r.HistoryHead
	f.reject(q, lineage.ErrCheckpointLag)
}

func TestProtocolRuntimeReplacementFencesOldGeneration(t *testing.T) {
	f := newProtocolFixture(t)
	oldClaim := f.managed()
	q := f.q("runtime.register", f.a)
	q.Runtime.ID = "replacement"
	f.reject(q, lineage.ErrForbidden)
	q.Replace = true
	admin := lineage.Caller{Principal: "admin", Admin: true, Repos: []string{"*"}}
	if _, err := f.svc.Apply(context.Background(), admin, q); !errors.Is(err, lineage.ErrForbidden) {
		t.Fatalf("direct replacement bypass: %v", err)
	}
	replacement := lineage.RuntimeReplacement{OldRuntime: f.a, NewRuntime: q.Runtime}
	request := lineage.Request{Version: 1, Action: "runtime.replacement.request", RequestID: "replacement-request", Replacement: &replacement}
	pending, err := f.svc.Apply(context.Background(), actor(f.a), request)
	if err != nil {
		t.Fatal(err)
	}
	replacement.ID = pending.Replacement.ID
	confirm := lineage.Request{Version: 1, Action: "runtime.replacement.confirm", RequestID: "replacement-confirm", Replacement: &replacement}
	result, err := f.svc.Apply(context.Background(), admin, confirm)
	if err != nil || result.Runtime.Generation != 2 {
		t.Fatalf("replacement: %+v %v", result, err)
	}
	f.reject(f.batch(oldClaim, lineage.EmptyHead(), "{}\n"), lineage.ErrFenced)
	if f.state().Runs["run-a"].State != "stop_unknown" {
		t.Fatal("replacement lost stale run")
	}
	zero := uint32(0)
	archive := f.q("archive.stale", f.a)
	archive.RunID = "run-a"
	archive.Evidence = &lineage.Evidence{ID: "late", RunID: "run-a", EpochAtStop: oldClaim.Epoch, Supervisor: "windows-job", InputClosed: true, ActiveProcesses: &zero, FinalHistory: lineage.EmptyHead()}
	f.apply(archive)
}

func TestProtocolScopeCopyIdentityAndRestartPersistence(t *testing.T) {
	f := newProtocolFixture(t)
	q := f.q("copy.register", f.a)
	q.Copy.ID = "alias"
	f.reject(q, lineage.ErrConflict)
	q.Copy = f.cb
	f.reject(q, lineage.ErrConflict)
	claim := f.observe(f.a)
	batch := f.batch(claim, lineage.EmptyHead(), "{}\n")
	f.apply(batch)
	restricted := actor(f.a)
	restricted.Repos = []string{"git:host/other"}
	if _, err := f.svc.Apply(context.Background(), restricted, batch); !errors.Is(err, lineage.ErrForbidden) {
		t.Fatalf("receipt bypassed revoked scope: %v", err)
	}
	path := f.store.Path()
	if err := f.store.Close(); err != nil {
		t.Fatal(err)
	}
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	f.svc = lineage.New(st, lineage.Options{Now: func() time.Time { return time.Unix(f.clock.Load(), 0) }})
	f.apply(batch)
	if f.state().HistoryHead.Records != 1 {
		t.Fatal("reopen lost idempotency")
	}
}

func TestProtocolReconcileDoesNotGrantForPrefixOrDivergence(t *testing.T) {
	f := newProtocolFixture(t)
	claim := f.observe(f.a)
	f.apply(f.batch(claim, lineage.EmptyHead(), "{\"a\":1}\n"))
	q := f.q("reconcile", f.b)
	q.WantLease = true
	if r := f.apply(q); r.Authority != "none" || r.Content != "stale" {
		t.Fatalf("prefix: %+v", r)
	}
	q = f.q("reconcile", f.b)
	q.Lines = []string{"{\"b\":1}\n"}
	q.LocalHead, _ = lineage.Advance(q.Base, q.Lines)
	q.WantLease = true
	if r := f.apply(q); r.Authority != "none" || r.Content != "fork" {
		t.Fatalf("divergence: %+v", r)
	}
	f.clock.Add(61)
	q.RequestID = "expired-divergence"
	if r := f.apply(q); r.Authority != "none" || r.Content != "fork" {
		t.Fatalf("expired divergence: %+v", r)
	}
	if f.state().HistoryHead.Records != 1 {
		t.Fatal("reconcile altered history")
	}
}

func (f *protocolFixture) checkpoint(claim lineage.Claim, head lineage.Head) lineage.Request {
	f.t.Helper()
	digest := strings.Repeat("a", 64)
	_, err := f.store.write.Exec(`INSERT OR IGNORE INTO blob_objects(sha256,size,created_at) VALUES(?,0,'2026-11-03')`, digest)
	if err != nil {
		f.t.Fatal(err)
	}
	_, err = f.store.write.Exec(`INSERT OR IGNORE INTO blob_refs(sha256,repo_key,project,session_key,owner_device_id,kind,created_at) VALUES(?,'git:host/org/repo','repo',?,?,'session-manifest','2026-11-03')`, digest, "device:"+claim.Runtime.DeviceID+":codex:session", claim.Runtime.DeviceID)
	if err != nil {
		f.t.Fatal(err)
	}
	q := f.q("checkpoint.put", claim.Runtime)
	q.Claim = claim
	q.Checkpoint = &lineage.Checkpoint{ID: "checkpoint", NativeCut: lineage.NativeCut{Offset: head.Offset, Records: head.Records, Hash: head.Hash, AdapterVersion: "test-v1"}, CoversThrough: head, Manifest: digest, Recoverability: "partial", CaptureMode: "quiesced", Claim: claim}
	return q
}

func TestProtocolCheckpointsFailClosedAndPinObjects(t *testing.T) {
	f := newProtocolFixture(t)
	claim := f.observe(f.a)
	batch := f.batch(claim, lineage.EmptyHead(), "{}\n")
	f.apply(batch)
	q := f.checkpoint(claim, batch.ResultingHead)
	q.Checkpoint.Recoverability = "verified"
	f.reject(q, lineage.ErrUnsupported) // wire assertion is not proof
	q.Checkpoint.Recoverability = "partial"
	q.Checkpoint.Objects = []string{strings.Repeat("b", 64)}
	f.reject(q, lineage.ErrConflict)
	var pins int
	if err := f.store.read.QueryRow(`SELECT COUNT(*) FROM protocol_object_pins`).Scan(&pins); err != nil {
		t.Fatal(err)
	}
	if pins != 0 || len(f.state().Checkpoints) != 0 {
		t.Fatal("incomplete closure partly committed")
	}
	q.Checkpoint.Objects = nil
	f.apply(q)
	if !f.state().Restorable {
		t.Fatal("partial checkpoint should permit a recovery attempt")
	}
	if _, err := f.store.write.Exec(`DELETE FROM blob_objects WHERE sha256=?`, q.Checkpoint.Manifest); err == nil {
		t.Fatal("GC removed pinned object")
	}
}

func TestProtocolCheckpointLagAndHistoryOnlyFork(t *testing.T) {
	f := newProtocolFixture(t)
	claim := f.observe(f.a)
	batch := f.batch(claim, lineage.EmptyHead(), "{\"n\":1}\n")
	f.apply(batch)
	q := f.checkpoint(claim, batch.ResultingHead)
	f.apply(q)
	f.apply(f.batch(claim, batch.ResultingHead, "{\"n\":2}\n"))
	f.clock.Add(61)
	fork := f.q("fork.create", f.a)
	fork.Base, fork.ForkID, fork.ForkCopyID = batch.ResultingHead, "x1", "fork-copy"
	result := f.apply(fork)
	if result.State.ID != "x1" || result.State.HistoryHead != batch.ResultingHead || result.State.Restorable || result.State.Recoverable || len(result.State.Checkpoints) != 0 {
		t.Fatalf("fork: %+v", result)
	}
	f.apply(fork) // a retired copy does not break receipt replay
	page, err := f.svc.History(context.Background(), actor(f.a), "x1", 0, 128)
	if err != nil || len(page.Lines) != 1 || page.Through != batch.ResultingHead {
		t.Fatalf("fork history: %+v %v", page, err)
	}
	if f.state().HistoryHead.Records != 2 {
		t.Fatal("fork truncated parent")
	}
	bad := f.q("observer.register", f.a)
	bad.WantLease = true
	f.reject(bad, lineage.ErrFenced)
	// Only an explicitly promoted branch can attempt recovery at its exact head.
	if err := f.svc.ResolveBranch(context.Background(), lineage.Caller{Principal: "admin", Admin: true}, "x0", "x1", "promote"); err != nil {
		t.Fatal(err)
	}
	release := f.q("observer.release", f.a)
	release.LineageID, release.Copy, release.Claim = "x1", *result.Copy, result.State.Lease.Claim
	f.apply(release)
	start := f.q("start.reserve", f.a)
	start.LineageID, start.Copy, start.RunID, start.ReservationID, start.ExpectedHead, start.CheckpointID = "x1", *result.Copy, "fork-run", "fork-res", batch.ResultingHead, "checkpoint"
	// A history-only branch has no checkpoint. Its promotion does not create a restore point, so a
	// start that names one is refused as lagging rather than accepted.
	f.reject(start, lineage.ErrCheckpointLag)
}

func TestProtocolVerifiedCheckpointCoverageCannotBeBypassed(t *testing.T) {
	f := newProtocolFixture(t)
	// Test adapter certifies exactly one synthetic JSON stream. This is a wire-shape check, not
	// native resume evidence, so the checkpoint is only proving its coverage rule here.
	f.svc = lineage.New(f.store, lineage.Options{Now: func() time.Time { return time.Unix(f.clock.Load(), 0) }, VerifyCheckpoint: func(_ context.Context, _ lineage.Copy, cp lineage.Checkpoint) error {
		if cp.NativeCut.Records != cp.CoversThrough.Records || cp.NativeCut.Hash != cp.CoversThrough.Hash {
			return lineage.ErrConflict
		}
		return nil
	}})
	claim := f.observe(f.a)
	batch := f.batch(claim, lineage.EmptyHead(), "{}\n")
	f.apply(batch)
	q := f.checkpointWithCode(claim, batch.ResultingHead)
	q.Checkpoint.Recoverability = "verified"
	f.apply(q)
	// Only a real accepted acceptance for this exact checkpoint and target makes it ready.
	seedGateAcceptance(t, f, *q.Checkpoint, f.a, f.ca, "coverage-task")
	f.store.SetRecoveryVerificationEnabled(true)
	if !f.state().Restorable {
		t.Fatal("verified covering checkpoint with accepted evidence unavailable")
	}
	f.apply(f.batch(claim, batch.ResultingHead, "[]\n"))
	if f.state().Recoverable {
		t.Fatal("lagging checkpoint still recoverable")
	}
	release := f.q("observer.release", f.a)
	release.Claim = claim
	f.apply(release)
	start := f.q("start.reserve", f.b)
	start.RunID, start.ReservationID, start.ExpectedHead, start.CheckpointID = "run-b", "res-b", f.state().HistoryHead, "checkpoint"
	f.reject(start, lineage.ErrCheckpointLag)
	if f.state().HistoryHead.Records != 2 {
		t.Fatal("lag rejection discarded records")
	}
}

func TestProtocolRecoveryPolicyOverridesAdministrator(t *testing.T) {
	f := newProtocolFixture(t)
	f.managed()
	f.clock.Add(61)
	f.svc = lineage.New(f.store, lineage.Options{Now: func() time.Time { return time.Unix(f.clock.Load(), 0) }, AllowRecovery: func(string) bool { return false }})
	q := f.q("start.reserve", f.b)
	q.RunID, q.ReservationID, q.ExpectedHead, q.RecoveryConfirmed = "run-b", "res-b", lineage.EmptyHead(), true
	_, err := f.svc.Apply(context.Background(), lineage.Caller{Principal: "admin", Admin: true, Repos: []string{"*"}}, q)
	if !errors.Is(err, lineage.ErrForbidden) {
		t.Fatalf("policy bypass: %v", err)
	}
	// Reject at intent creation too, before a target Runner restores or updates
	// its workspace. The reservation check remains a second transaction fence.
	_, err = f.svc.RequestStart(context.Background(), lineage.Caller{Principal: "admin", Admin: true, Repos: []string{"*"}}, "x0", "b", "policy-blocked-intent", true)
	if !errors.Is(err, lineage.ErrForbidden) {
		t.Fatalf("policy allowed preparation: %v", err)
	}
}

func TestProtocolOldCheckpointArchivesWithoutChangingNewLease(t *testing.T) {
	f := newProtocolFixture(t)
	old := f.observe(f.a)
	batch := f.batch(old, lineage.EmptyHead(), "{}\n")
	f.apply(batch)
	checkpoint := f.checkpoint(old, batch.ResultingHead)
	f.clock.Add(61)
	q := f.q("observer.register", f.a)
	q.Base, q.LocalHead, q.WantLease = batch.ResultingHead, batch.ResultingHead, true
	current := f.apply(q).State.Lease.Claim
	f.apply(f.batch(current, batch.ResultingHead, "[]\n"))
	result := f.apply(checkpoint)
	if !result.Archived || !result.State.Checkpoints["checkpoint"].Archived || result.State.Lease.Claim != current || result.State.HistoryHead.Records != 2 {
		t.Fatalf("old checkpoint changed current lineage: %+v", result)
	}
}

func TestManualCheckpointRequestTargetsLeaseHolderAndExpires(t *testing.T) {
	f := newProtocolFixture(t)
	f.observe(f.a)
	admin := lineage.Caller{Principal: "admin", Admin: true}
	ctx := context.Background()
	got, err := f.svc.RequestCheckpoint(ctx, admin, "x0", "save-1", "")
	if err != nil || got.DeviceID != "a" {
		t.Fatalf("request: %+v %v", got, err)
	}
	again, err := f.svc.RequestCheckpoint(ctx, admin, "x0", "save-1", "")
	if err != nil || again != got {
		t.Fatalf("idempotent retry: %+v %v", again, err)
	}
	if _, err = f.svc.RequestCheckpoint(ctx, admin, "x0", "save-2", ""); !errors.Is(err, lineage.ErrConflict) {
		t.Fatalf("pending request was replaced: %v", err)
	}
	if _, err = f.svc.RequestCheckpoint(ctx, actor(f.a), "x0", "save-3", ""); !errors.Is(err, lineage.ErrForbidden) {
		t.Fatalf("non-admin request accepted: %v", err)
	}
	f.clock.Add(121)
	if s := f.state(); s.CheckpointRequest != nil {
		t.Fatal("stale manual request did not expire")
	}
	if _, err = f.svc.RequestCheckpoint(ctx, admin, "x0", "save-4", ""); err != nil {
		t.Fatalf("expired request blocked a new save: %v", err)
	}
}

func TestCheckpointPutAnswersManualRequest(t *testing.T) {
	f := newProtocolFixture(t)
	claim := f.observe(f.a)
	admin := lineage.Caller{Principal: "admin", Admin: true}
	if _, err := f.svc.RequestCheckpoint(context.Background(), admin, "x0", "save-1", ""); err != nil {
		t.Fatal(err)
	}
	cp := f.checkpoint(claim, f.state().HistoryHead)
	cp.CheckpointRequestID = "save-1"
	f.apply(cp)
	s := f.state()
	if s.CheckpointRequest != nil {
		t.Fatal("answered manual request was not cleared")
	}
	if _, ok := s.Checkpoints[cp.Checkpoint.ID]; !ok {
		t.Fatal("checkpoint was not stored")
	}
}

// testLineageHandoffAgents is the Agent catalogue the protocol fixture injects.
type testLineageHandoffAgents struct{}

func (testLineageHandoffAgents) Supported(agent string) bool {
	return agent == "claude" || agent == "codex"
}

func (testLineageHandoffAgents) InferAgent(id string) string {
	if strings.Contains(id, "claude") {
		return "claude"
	}
	return "codex"
}

func (testLineageHandoffAgents) Display(agent string) string {
	switch agent {
	case "claude":
		return "Claude"
	case "codex":
		return "Codex"
	default:
		return agent
	}
}

func TestCheckpointAheadCannotInventMissingCanonicalPrefix(t *testing.T) {
	f := newProtocolFixture(t)
	claim := f.observe(f.a)
	lines := make([]string, 120)
	for i := range lines {
		lines[i] = "{}\n"
	}
	batch := f.batch(claim, lineage.EmptyHead(), lines...)
	f.apply(batch)
	more := make([]string, 10)
	for i := range more {
		more[i] = "[]\n"
	}
	h130, err := lineage.Advance(batch.ResultingHead, more)
	if err != nil {
		t.Fatal(err)
	}
	q := f.checkpoint(claim, h130)
	f.reject(q, lineage.ErrConflict)
	if f.state().HistoryHead != batch.ResultingHead {
		t.Fatal("C130 invented history 121..130")
	}
	f.apply(f.batch(claim, batch.ResultingHead, more...))
	f.apply(q)
	if s := f.state(); s.HistoryHead != h130 || !s.Restorable {
		t.Fatal("complete prefix did not permit covering checkpoint")
	}
}
