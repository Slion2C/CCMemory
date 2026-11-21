package runner_test

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agentrepo/internal/runner"
	"agentrepo/internal/runnerengine"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
)

// configureWorkspaceCapture adds the immutable workspace binding a real
// quiesced capture carries, so the checkpoint publication goes through the
// checkpoint job wrapper's workspace path.
func configureWorkspaceCapture(t *testing.T, p *runner.ProtocolRunner, tr *protocolTransport, item sessions.Session) *[]string {
	t.Helper()
	modes := configureProtocolCapture(t, p, tr, item)
	capture := p.Capture
	p.Capture = func(ctx context.Context, r runner.ProtocolReceipt, mode string) (lineage.Checkpoint, error) {
		cp, err := capture(ctx, r, mode)
		if err != nil {
			return cp, err
		}
		cp.Workspace = &sessions.WorkspaceCheckpoint{Commit: "commit-" + cp.ID, RepoKey: "git:repo", SourceLineage: r.LineageID}
		return cp, nil
	}
	return modes
}

// blockedWorkspaceUpload makes the checkpoint transfer block until release. It
// counts only workspace publications, which are the ones the job wrapper owns.
func blockedWorkspaceUpload(t *testing.T, p *runner.ProtocolRunner, uploads *atomic.Int32) (started <-chan struct{}, release func()) {
	t.Helper()
	start := make(chan struct{})
	releaseCh := make(chan struct{})
	var once sync.Once
	inner := p.Publish
	p.Publish = func(call context.Context, token string, r runner.ProtocolReceipt) error {
		if r.Checkpoint != nil && r.Checkpoint.Workspace != nil {
			uploads.Add(1)
			once.Do(func() { close(start) })
			<-releaseCh
		}
		return inner(call, token, r)
	}
	return start, func() { close(releaseCh) }
}

// actionsAfter returns the recorded protocol actions after the first action with
// the given name.
func actionsAfter(actions []lineage.Request, name string) []lineage.Request {
	for i := range actions {
		if actions[i].Action == name {
			return actions[i+1:]
		}
	}
	return nil
}

// TestCloseWaitsForWorkspaceCheckpointUploadBeforeRuntimeRelease proves the P0-10
// shutdown contract end to end: the maintenance/upload workers converge in
// BeforeClose, the terminal checkpoint upload completes synchronously, the
// rendered stop.evidence names a stored checkpoint, and runtime.release is the
// last request the Hub sees.
func TestCloseWaitsForWorkspaceCheckpointUploadBeforeRuntimeRelease(t *testing.T) {
	p, rec, id, file := deferredSetup(t)
	ctx := context.Background()
	p.StoppedHistory = nativeStoppedHistory(file)
	configureWorkspaceCapture(t, p, rec.inner, p.Source.(protocolSource).item)
	startManagedRun(t, p, rec, id, "close-checkpoint")

	var uploads atomic.Int32
	started, release := blockedWorkspaceUpload(t, p, &uploads)
	_, closeJobs := runnerengine.ConfigureCheckpointJobs(ctx, p)
	// This is the ordering Engine.Run now uses: BeforeClose converges the
	// maintenance and upload workers before Protocol.Close releases the runtime.
	closeJobs()

	closed := make(chan error, 1)
	go func() { closed <- p.Close() }()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("the final workspace checkpoint upload never started")
	}
	select {
	case err := <-closed:
		release()
		t.Fatalf("Close returned before the final workspace upload finished: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	release()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("Close: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not finish after the upload was released")
	}
	if uploads.Load() != 1 {
		t.Fatalf("the final checkpoint was transferred %d times", uploads.Load())
	}
	s := snapshotState(t, rec.inner, id)
	run := s.Runs["close-checkpoint"]
	if run.State != "stopped" || run.Evidence == nil {
		t.Fatalf("stop evidence missing: %+v", run)
	}
	if run.Evidence.CheckpointID == "" {
		t.Fatal("stop evidence was reported without the final checkpoint ID")
	}
	if cp, ok := s.Checkpoints[run.Evidence.CheckpointID]; !ok || cp.ID != run.Evidence.CheckpointID {
		t.Fatalf("evidence names %q, which is not a stored checkpoint", run.Evidence.CheckpointID)
	}
	// The upload finished before runtime.release; nothing may run behind it.
	if after := actionsAfter(rec.actions, "runtime.release"); len(after) != 0 {
		t.Fatalf("%d protocol requests followed runtime.release: %+v", len(after), after)
	}
	before := len(rec.actions)
	time.Sleep(100 * time.Millisecond)
	if got := len(rec.actions); got != before {
		t.Fatalf("%d background requests ran after runtime.release", got-before)
	}
	if uploads.Load() != 1 {
		t.Fatalf("a background upload resumed after the runtime was released")
	}
}

// TestStopForHandoffWaitsForWorkspaceCheckpointUpload proves the same terminal
// publication rule for a cross-agent handoff cut: the returned stop proof names
// the uploaded final checkpoint.
func TestStopForHandoffWaitsForWorkspaceCheckpointUpload(t *testing.T) {
	p, rec, id, file := deferredSetup(t)
	defer func() { _ = p.Close() }()
	ctx := context.Background()
	p.StoppedHistory = nativeStoppedHistory(file)
	configureWorkspaceCapture(t, p, rec.inner, p.Source.(protocolSource).item)
	startManagedRun(t, p, rec, id, "handoff-checkpoint")

	var uploads atomic.Int32
	started, release := blockedWorkspaceUpload(t, p, &uploads)
	_, closeJobs := runnerengine.ConfigureCheckpointJobs(ctx, p)
	defer closeJobs()

	type stopResult struct {
		stop runner.HandoffStop
		err  error
	}
	done := make(chan stopResult, 1)
	go func() {
		stop, err := p.StopForHandoff(ctx, id)
		done <- stopResult{stop: stop, err: err}
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("the handoff final checkpoint upload never started")
	}
	select {
	case got := <-done:
		release()
		t.Fatalf("StopForHandoff returned before the final upload finished: %+v err=%v", got.stop, got.err)
	case <-time.After(50 * time.Millisecond):
	}
	release()
	var got stopResult
	select {
	case got = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("StopForHandoff did not finish after the upload was released")
	}
	if got.err != nil {
		t.Fatalf("StopForHandoff: %v", got.err)
	}
	if !lineage.ValidHash(got.stop.FinalHistoryHead) {
		t.Fatalf("stop proof has no final history head: %+v", got.stop)
	}
	if uploads.Load() != 1 {
		t.Fatalf("the handoff checkpoint was transferred %d times", uploads.Load())
	}
	receipt, ok := p.Receipt("handoff-checkpoint")
	if !ok || receipt.Evidence == nil || receipt.Evidence.CheckpointID == "" {
		t.Fatalf("handoff stop evidence carries no checkpoint ID: %+v", receipt)
	}
	s := snapshotState(t, rec.inner, id)
	if cp, ok := s.Checkpoints[receipt.Evidence.CheckpointID]; !ok || cp.ID != receipt.Evidence.CheckpointID {
		t.Fatalf("handoff evidence names %q, which is not a stored checkpoint", receipt.Evidence.CheckpointID)
	}
}
