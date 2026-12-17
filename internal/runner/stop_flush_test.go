package runner_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"testing"

	"agentrepo/internal/agents/claude"
	"agentrepo/internal/runner"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
)

// nativeStoppedHistory reads the whole native file, the way the production
// StoppedHistory closure does for a managed run that was just stopped.
func nativeStoppedHistory(file string) func(context.Context, runner.ProtocolReceipt) (lineage.Transcript, error) {
	return func(ctx context.Context, _ runner.ProtocolReceipt) (lineage.Transcript, error) {
		f, err := os.Open(file)
		if err != nil {
			return lineage.Transcript{}, err
		}
		defer f.Close()
		return lineage.ReadTranscript(ctx, f, claude.Transcript{})
	}
}

// startManagedRun reserves and starts one managed run. The fixture's acquired
// process is a stand-in; the protocol path is the real in-process Hub.
func startManagedRun(t *testing.T, p *runner.ProtocolRunner, rec *recordingTransport, id, run string) {
	t.Helper()
	reserveProtocol(t, rec.inner, id, run)
	p.Acquire = func(context.Context, sessions.RunView) (runner.AcquiredProcess, error) {
		return runner.AcquiredProcess{Process: &protocolProcess{}, Handle: "assumed-native-" + run}, nil
	}
	if err := p.Step(context.Background(), "token"); err != nil {
		t.Fatalf("start managed run: %v", err)
	}
}

// A managed stop downgrades the lease together with the evidence it reports. The
// step path defers record bodies to the live worker, so the stop path itself must
// flush the exact local tail first. The evidence then names the real final head,
// never the old Hub head the deferred tail never reached.
func TestManagedStopFlushesExactFinalTailBeforeEvidence(t *testing.T) {
	p, rec, id, file := deferredSetup(t)
	defer p.Close()
	ctx := context.Background()
	p.StoppedHistory = nativeStoppedHistory(file)
	startManagedRun(t, p, rec, id, "stop-flush")
	rec.actions = nil
	appendToolRecord(t, file)
	if err := rec.inner.service.StopSession(ctx, lineage.Caller{Principal: "admin", Admin: true}, id); err != nil {
		t.Fatal(err)
	}
	if err := p.Step(ctx, "token"); err != nil {
		t.Fatalf("stop step: %v", err)
	}
	s := snapshotState(t, rec.inner, id)
	if got := s.HistoryHead.Records; got != 2 {
		t.Fatalf("canonical head after stop = %d records, want the flushed tail (2)", got)
	}
	run := s.Runs["stop-flush"]
	if run.State != "stopped" || run.Evidence == nil {
		t.Fatalf("stop evidence missing: %+v", run)
	}
	if run.Evidence.FinalHistory != s.HistoryHead || run.Evidence.FinalHistory.Records != 2 {
		t.Fatalf("evidence final history %+v does not cover the final head %+v", run.Evidence.FinalHistory, s.HistoryHead)
	}
	if s.Lease == nil || s.Lease.Mode != "observed" || s.Lease.RunID != "" || s.Lease.Runtime != p.Runtime() {
		t.Fatal("a stopped run did not retain observation on its device")
	}
	if len(rec.bodyBatches()) == 0 {
		t.Fatal("the deferred tail was not flushed on the stop path")
	}
}

// A stop whose flush fails must keep the durable evidence and the lease. The
// next step retries the flush, and only then is the stop acknowledged. Nothing
// names a head the Hub never received.
func TestManagedStopKeepsEvidenceAndLeaseWhenTailFlushFails(t *testing.T) {
	p, rec, id, file := deferredSetup(t)
	defer p.Close()
	ctx := context.Background()
	p.StoppedHistory = nativeStoppedHistory(file)
	startManagedRun(t, p, rec, id, "stop-retry")
	rec.actions = nil
	appendToolRecord(t, file)
	if err := rec.inner.service.StopSession(ctx, lineage.Caller{Principal: "admin", Admin: true}, id); err != nil {
		t.Fatal(err)
	}
	rec.loseNextBatchAck = true
	if err := p.Step(ctx, "token"); err == nil {
		t.Fatal("a lost batch ACK must fail the stop step")
	}
	s := snapshotState(t, rec.inner, id)
	if s.Runs["stop-retry"].State != "stopping" || s.Runs["stop-retry"].Evidence != nil {
		t.Fatalf("stop was reported without the tail: %+v", s.Runs["stop-retry"])
	}
	if s.Lease == nil {
		t.Fatal("a failed stop released the lease")
	}
	receipt, ok := p.Receipt("stop-retry")
	if !ok || receipt.Evidence == nil || receipt.Phase == "acknowledged" {
		t.Fatalf("durable evidence was not kept for retry: %+v", receipt)
	}

	if err := p.Step(ctx, "token"); err != nil {
		t.Fatalf("retry stop: %v", err)
	}
	s = snapshotState(t, rec.inner, id)
	if s.Runs["stop-retry"].State != "stopped" || s.Lease == nil || s.Lease.Mode != "observed" || s.Lease.Runtime != p.Runtime() {
		t.Fatalf("retry did not finish the stop: %+v", s.Runs["stop-retry"])
	}
	if s.Runs["stop-retry"].Evidence == nil || s.Runs["stop-retry"].Evidence.FinalHistory != s.HistoryHead {
		t.Fatal("retry evidence does not name the final head")
	}
	if got := s.HistoryHead.Records; got != 2 {
		t.Fatalf("retry did not flush the tail: head=%d", got)
	}
}

// readNativeTranscript reads every complete native record, the way the
// production StoppedHistory and CapturedHistory closures do.
func readNativeTranscript(t *testing.T, file string) lineage.Transcript {
	t.Helper()
	transcript, err := nativeStoppedHistory(file)(context.Background(), runner.ProtocolReceipt{})
	if err != nil {
		t.Fatal(err)
	}
	if !transcript.Complete || len(transcript.Heads) == 0 {
		t.Fatalf("native transcript is not a complete tail: %+v", transcript)
	}
	return transcript
}

// A stop whose upload cannot reach the local head must be refused. uploadWith
// returns nil without sending when the local file is behind the Hub after the
// common base, and report must not turn that no-op into a final history of the
// old Hub head. The exact head equality is the guard that catches it; without
// it the evidence would claim a head this copy never produced.
//
// ObservationPaused itself cannot trigger this on report: its early return needs
// an observed or nil lease, while report requires state.Lease.RunID == run.ID,
// which only a managed lease carries. The local-behind-base return is the same
// no-op shape and is reachable, so it exercises the same guard.
func TestManagedStopRefusesWhenUploadCannotReachLocalHead(t *testing.T) {
	p, rec, id, file := deferredSetup(t)
	defer p.Close()
	ctx := context.Background()
	p.StoppedHistory = nativeStoppedHistory(file)
	startManagedRun(t, p, rec, id, "stop-behind")
	appendToolRecord(t, file)

	// Put the tool record on the Hub, then drop it from this copy. The Hub head is
	// now ahead of the local file.
	s, err := rec.inner.service.Get(ctx, protocolActor(), id)
	if err != nil {
		t.Fatal(err)
	}
	scan := readNativeTranscript(t, file)
	if err = p.FlushCanonical(ctx, "token", s.Lease.Runtime, &s, lineage.Copy{ID: s.Lease.CopyID}, scan, nil, nil); err != nil {
		t.Fatalf("seed the Hub ahead of the copy: %v", err)
	}
	if s.HistoryHead.Records != 2 {
		t.Fatalf("hub head before truncate = %d records, want 2", s.HistoryHead.Records)
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	cut := bytes.IndexByte(raw, '\n') + 1
	if cut <= 1 {
		t.Fatal("fixture needs a complete first record")
	}
	if err = os.Truncate(file, int64(cut)); err != nil {
		t.Fatal(err)
	}

	if err = rec.inner.service.StopSession(ctx, lineage.Caller{Principal: "admin", Admin: true}, id); err != nil {
		t.Fatal(err)
	}
	if err = p.Step(ctx, "token"); !errors.Is(err, lineage.ErrCheckpointLag) {
		t.Fatalf("stop with a local head behind the Hub = %v, want ErrCheckpointLag", err)
	}
	st := snapshotState(t, rec.inner, id)
	if st.Runs["stop-behind"].State != "stopping" || st.Runs["stop-behind"].Evidence != nil {
		t.Fatalf("stop was reported with a head the copy never had: %+v", st.Runs["stop-behind"])
	}
	if st.Lease == nil {
		t.Fatal("refused stop released the lease")
	}
	receipt, ok := p.Receipt("stop-behind")
	if !ok || receipt.Evidence == nil || receipt.Phase == "acknowledged" {
		t.Fatalf("durable evidence was not kept: %+v", receipt)
	}
}

// A managed stop must also commit its final checkpoint against the flushed head.
// The frozen cut is the only head the evidence may name; without the flush the
// prefix check would reject the checkpoint and the stop bundle would be archived.
func TestManagedStopCommitsFinalCheckpointAfterTailFlush(t *testing.T) {
	p, rec, id, file := deferredSetup(t)
	defer p.Close()
	ctx := context.Background()
	configureProtocolCapture(t, p, rec.inner, p.Source.(protocolSource).item)
	startManagedRun(t, p, rec, id, "stop-checkpoint")
	rec.actions = nil
	appendToolRecord(t, file)
	if err := rec.inner.service.StopSession(ctx, lineage.Caller{Principal: "admin", Admin: true}, id); err != nil {
		t.Fatal(err)
	}
	if err := p.Step(ctx, "token"); err != nil {
		t.Fatalf("stop step: %v", err)
	}
	s := snapshotState(t, rec.inner, id)
	if got := s.HistoryHead.Records; got != 2 {
		t.Fatalf("canonical head after stop = %d records, want the flushed tail (2)", got)
	}
	run := s.Runs["stop-checkpoint"]
	if run.State != "stopped" || run.Evidence == nil {
		t.Fatalf("stop evidence missing: %+v", run)
	}
	if run.Evidence.FinalHistory != s.HistoryHead {
		t.Fatalf("evidence final history %+v does not cover the final head %+v", run.Evidence.FinalHistory, s.HistoryHead)
	}
	cp, ok := s.Checkpoints[run.Evidence.CheckpointID]
	if !ok || cp.CoversThrough != s.HistoryHead {
		t.Fatalf("final checkpoint does not match the final head: %+v (head %+v)", cp, s.HistoryHead)
	}
	native := readNativeTranscript(t, file)
	if cp.NativeCut != native.Cut || cp.CoversThrough != native.Heads[len(native.Heads)-1] {
		t.Fatalf("final checkpoint does not freeze the exact native tail: cp=%+v native=%+v", cp, native)
	}
	assertLabelOnlyCheckpoint(t, s, cp, "quiesced")
	receipt, ok := p.Receipt("stop-checkpoint")
	if !ok || receipt.Evidence == nil || receipt.Evidence.CheckpointID != cp.ID ||
		receipt.Checkpoint == nil || !lineage.SameCheckpointContent(*receipt.Checkpoint, cp) {
		t.Fatalf("checkpoint receipt does not name the exact final package: %+v", receipt)
	}
	if s.Lease == nil || s.Lease.Mode != "observed" || s.Lease.RunID != "" || s.Lease.Runtime != p.Runtime() {
		t.Fatal("a stopped run did not retain observation on its device")
	}
}

// A manual save must still reach its exact cut while the step path defers
// record bodies. Capture runs on a clone that never inherits DeferBodies, so
// the frozen tail goes out on the capture path instead of waiting for the live
// worker.
func TestManualSaveFlushesTailWhileStepDefers(t *testing.T) {
	p, tr, id := protocolSetup(t)
	defer p.Close()
	ctx := context.Background()
	p.DeferBodies = true
	configureProtocolCapture(t, p, tr, p.Source.(protocolSource).item)
	file := sessionFile(t, p)
	appendToolRecord(t, file)
	if _, err := tr.service.RequestCheckpoint(ctx, lineage.Caller{Principal: "admin", Admin: true}, id, "save-deferred", ""); err != nil {
		t.Fatal(err)
	}
	if err := p.Step(ctx, "token"); err != nil {
		t.Fatal(err)
	}
	// Capture runs on the background worker, so the test waits for that pass.
	p.WaitCaptures()
	s, err := tr.service.Get(ctx, protocolActor(), id)
	if err != nil {
		t.Fatal(err)
	}
	if got := s.HistoryHead.Records; got != 2 {
		t.Fatalf("manual save did not flush the tail: head=%d", got)
	}
	cp := onlyCheckpoint(t, s, "manual save")
	if cp.CoversThrough != s.HistoryHead {
		t.Fatalf("checkpoint does not cover head: %+v", cp)
	}
	native := readNativeTranscript(t, file)
	if cp.NativeCut != native.Cut || cp.CoversThrough != native.Heads[len(native.Heads)-1] {
		t.Fatalf("manual checkpoint does not freeze the exact native tail: cp=%+v native=%+v", cp, native)
	}
	assertLabelOnlyCheckpoint(t, s, cp, "live")
	if s.CheckpointRequest != nil {
		t.Fatal("answered manual request was not cleared")
	}
}
