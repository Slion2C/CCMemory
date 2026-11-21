package runnerengine

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"agentrepo/internal/runner"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
)

// workspaceReceipt builds one receipt whose checkpoint carries a workspace
// binding, so the checkpoint job wrapper owns its publication. Evidence and run
// state are set by the individual test to select the terminal or periodic path.
func workspaceReceipt(id string) runner.ProtocolReceipt {
	return runner.ProtocolReceipt{
		Run:        lineage.Run{ID: "run-jobs", State: "running"},
		Checkpoint: &lineage.Checkpoint{ID: id, Workspace: &sessions.WorkspaceCheckpoint{Commit: "commit-" + id}},
	}
}

func terminalEvidence() *lineage.Evidence {
	return &lineage.Evidence{ID: "stop-run-jobs", RunID: "run-jobs", Supervisor: "fixture"}
}

// A terminal report must upload synchronously: its stop.evidence names the final
// checkpoint, so returning ErrCheckpointUploading would report a stop without it.
func TestCheckpointJobsTerminalPublicationWaitsForUpload(t *testing.T) {
	p := &runner.ProtocolRunner{}
	release := make(chan struct{})
	var calls atomic.Int32
	p.Publish = func(_ context.Context, _ string, r runner.ProtocolReceipt) error {
		calls.Add(1)
		<-release
		r.Checkpoint.Code = &lineage.CodeBinding{CheckpointID: r.Checkpoint.ID}
		r.Checkpoint.Recoverability = "partial"
		return nil
	}
	_, closeJobs := ConfigureCheckpointJobs(context.Background(), p)
	t.Cleanup(closeJobs)

	receipt := workspaceReceipt("cp-terminal")
	receipt.Evidence = terminalEvidence()
	done := make(chan error, 1)
	go func() { done <- p.Publish(context.Background(), "tok", receipt) }()
	select {
	case err := <-done:
		close(release)
		t.Fatalf("terminal publication returned before its upload finished: %v", err)
	case <-time.After(30 * time.Millisecond):
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("terminal publication failed: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("terminal publication transferred %d times", calls.Load())
	}
	if receipt.Checkpoint.Code == nil || receipt.Checkpoint.Code.CheckpointID != "cp-terminal" {
		t.Fatalf("terminal publication did not apply the uploaded code evidence: %+v", receipt.Checkpoint)
	}
	if receipt.Checkpoint.Recoverability != "partial" {
		t.Fatalf("terminal publication dropped recoverability: %+v", receipt.Checkpoint)
	}
}

// A periodic capture stays asynchronous: Step must never wait on a large upload.
func TestCheckpointJobsPeriodicPublicationStaysAsynchronous(t *testing.T) {
	p := &runner.ProtocolRunner{}
	release := make(chan struct{})
	started := make(chan struct{})
	var calls atomic.Int32
	p.Publish = func(_ context.Context, _ string, _ runner.ProtocolReceipt) error {
		calls.Add(1)
		select {
		case <-started:
		default:
			close(started)
		}
		<-release
		return nil
	}
	_, closeJobs := ConfigureCheckpointJobs(context.Background(), p)
	receipt := workspaceReceipt("cp-periodic")
	if err := p.Publish(context.Background(), "tok", receipt); !errors.Is(err, runner.ErrCheckpointUploading) {
		t.Fatalf("a periodic publication must yield, got %v", err)
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("the periodic publication never started")
	}
	close(release)
	closeJobs()
	if calls.Load() != 1 {
		t.Fatalf("periodic publication transferred %d times", calls.Load())
	}
}

// A terminal report for a checkpoint already uploading in the background reuses
// that transfer instead of starting another or returning the uploading sentinel.
func TestCheckpointJobsTerminalPublicationReusesActiveUpload(t *testing.T) {
	p := &runner.ProtocolRunner{}
	release := make(chan struct{})
	started := make(chan struct{})
	var calls atomic.Int32
	p.Publish = func(_ context.Context, _ string, r runner.ProtocolReceipt) error {
		calls.Add(1)
		select {
		case <-started:
		default:
			close(started)
		}
		<-release
		r.Checkpoint.Code = &lineage.CodeBinding{CheckpointID: r.Checkpoint.ID}
		r.Checkpoint.Recoverability = "partial"
		return nil
	}
	_, closeJobs := ConfigureCheckpointJobs(context.Background(), p)
	t.Cleanup(closeJobs)

	first := workspaceReceipt("cp-shared")
	if err := p.Publish(context.Background(), "tok", first); !errors.Is(err, runner.ErrCheckpointUploading) {
		t.Fatalf("the first periodic publication must be asynchronous, got %v", err)
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("the background publication never started")
	}
	terminal := workspaceReceipt("cp-shared")
	terminal.Evidence = terminalEvidence()
	done := make(chan error, 1)
	go func() { done <- p.Publish(context.Background(), "tok", terminal) }()
	select {
	case err := <-done:
		close(release)
		t.Fatalf("terminal publication did not wait for the active upload: %v", err)
	case <-time.After(30 * time.Millisecond):
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("terminal reuse failed: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("the active upload was restarted: %d transfers", calls.Load())
	}
	if terminal.Checkpoint.Code == nil || terminal.Checkpoint.Recoverability != "partial" {
		t.Fatalf("the reused upload result was not applied: %+v", terminal.Checkpoint)
	}
}

// Closing the job set converges maintenance and in-flight uploads, and no new
// background request may start after it returns: that is what keeps
// runtime.release clear of later requests.
func TestCheckpointJobsCloseWaitsAndStartsNoBackground(t *testing.T) {
	p := &runner.ProtocolRunner{}
	release := make(chan struct{})
	started := make(chan struct{})
	var calls atomic.Int32
	p.Publish = func(_ context.Context, _ string, _ runner.ProtocolReceipt) error {
		calls.Add(1)
		select {
		case <-started:
		default:
			close(started)
		}
		<-release
		return nil
	}
	schedule, closeJobs := ConfigureCheckpointJobs(context.Background(), p)
	var maintenanceRuns atomic.Int32
	schedule(func(context.Context) { maintenanceRuns.Add(1) })

	receipt := workspaceReceipt("cp-close")
	if err := p.Publish(context.Background(), "tok", receipt); !errors.Is(err, runner.ErrCheckpointUploading) {
		t.Fatalf("the slow publication must be asynchronous, got %v", err)
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("the slow publication never started")
	}
	closed := make(chan struct{})
	go func() { closeJobs(); close(closed) }()
	select {
	case <-closed:
		close(release)
		t.Fatal("close returned while an upload was still in flight")
	case <-time.After(30 * time.Millisecond):
	}
	close(release)
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("close did not converge after the upload finished")
	}
	// After the converge point neither maintenance nor a periodic publication may
	// start a background worker.
	var lateMaintenance atomic.Int32
	schedule(func(context.Context) { lateMaintenance.Add(1) })
	time.Sleep(20 * time.Millisecond)
	if lateMaintenance.Load() != 0 {
		t.Fatal("maintenance scheduled work after the checkpoint jobs closed")
	}
	// A publication after the converge point runs in the caller's context instead
	// of queueing a request that runtime.release would outrun.
	late := workspaceReceipt("cp-late")
	if err := p.Publish(context.Background(), "tok", late); err != nil {
		t.Fatalf("a post-close publication must run synchronously, got %v", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("a post-close publication spawned %d background transfers", calls.Load()-1)
	}
	closeJobs()
}
