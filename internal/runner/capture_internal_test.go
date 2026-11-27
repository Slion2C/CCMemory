package runner

import (
	"context"
	"errors"
	"testing"
	"time"

	"agentrepo/internal/sessions/lineage"
)

func captureTestRuntime() lineage.Runtime {
	return lineage.Runtime{DeviceID: "device", ID: "runtime", Generation: 1}
}

// newCaptureTestRunner returns a runner that has never been Bind()-ed, which is
// the state that used to leave lastCapture nil. Its Capture hook fails, so
// captureDue takes the failure path that records the attempt time and answers a
// progress update through the transport.
func newCaptureTestRunner(t *testing.T) *ProtocolRunner {
	t.Helper()
	rt := captureTestRuntime()
	return &ProtocolRunner{
		Dir:                t.TempDir(),
		Transport:          shutdownTransport{},
		runtime:            rt,
		device:             rt.DeviceID,
		CheckpointInterval: time.Minute,
		Capture: func(context.Context, ProtocolReceipt, string) (lineage.Checkpoint, error) {
			return lineage.Checkpoint{}, errors.New("capture refused")
		},
		StoppedHistory: func(context.Context, ProtocolReceipt) (lineage.Transcript, error) {
			return lineage.Transcript{}, nil
		},
		CapturedHistory: func(context.Context, ProtocolReceipt) (lineage.Transcript, error) {
			return lineage.Transcript{}, nil
		},
		Publish: func(context.Context, string, ProtocolReceipt) error { return nil },
	}
}

func captureTestSnapshot() lineage.Snapshot {
	rt := captureTestRuntime()
	lease := lineage.Lease{Claim: lineage.Claim{LeaseID: "lease", Epoch: 1, Runtime: rt, CopyID: "copy"}, RunID: "run"}
	return lineage.Snapshot{
		States: []lineage.State{{ID: "lineage-a", Lease: &lease}},
		Copies: []lineage.Copy{{ID: "copy", LineageID: "lineage-a", NativeKey: "native"}},
	}
}

// TestCaptureDueInitializesLastCaptureBeforeWrite pins P2-4: a runner that never
// Bind()-ed has a nil lastCapture map. captureDue reads it legally but must
// initialize it before recording a periodic attempt, or the background worker
// panics on the first capture failure/success.
func TestCaptureDueInitializesLastCaptureBeforeWrite(t *testing.T) {
	p := newCaptureTestRunner(t)
	if p.lastCapture != nil {
		t.Fatal("test precondition: lastCapture must start nil")
	}
	p.captureDue(context.Background(), captureTestSnapshot())
	attempt, ok := p.lastCapture["lineage-a"]
	if !ok || attempt.IsZero() {
		t.Fatalf("periodic capture attempt was not recorded: %+v", p.lastCapture)
	}
	// The first pass is still due immediately: no previous attempt means capture
	// now, which is the historical first-frame semantic.
	if time.Since(attempt) > time.Minute {
		t.Fatalf("recorded attempt time is not now: %v", attempt)
	}
}

// TestCaptureCloneInitializesSharedLastCapture proves captureClone publishes the
// throttle map before the worker can write it, so every clone of a runner that
// never Bind()-ed shares one table instead of each pass starting fresh.
func TestCaptureCloneInitializesSharedLastCapture(t *testing.T) {
	p := newCaptureTestRunner(t)
	clone := p.captureClone("token")
	if clone.lastCapture == nil {
		t.Fatal("capture clone has a nil lastCapture map")
	}
	clone.lastCapture["lineage-a"] = time.Now()
	if _, ok := p.lastCapture["lineage-a"]; !ok {
		t.Fatal("capture clone did not share the runner's throttle map")
	}
}

// TestBindStopsCaptureWorkerAndAllowsRestart pins the symmetric half of Close:
// an accepted rebind stops the worker carrying the old identity, and the runner
// can start a new capture worker afterwards (sync.Once must be reset).
func TestBindStopsCaptureWorkerAndAllowsRestart(t *testing.T) {
	p := newCaptureTestRunner(t)
	p.startCaptureWorker()
	oldDone := p.captureDone
	if oldDone == nil {
		t.Fatal("capture worker did not start")
	}
	if err := p.Bind("device", "runtime-rebound"); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	select {
	case <-oldDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Bind left the previous capture worker running")
	}
	// Scheduling again must start a fresh worker; otherwise a rebind would
	// silently disable periodic capture for the rest of the process.
	p.scheduleCapture("token", lineage.Snapshot{})
	done := make(chan struct{})
	go func() {
		p.WaitCaptures()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("capture worker did not restart after rebind")
	}
	if !p.stopCaptureWorker() {
		t.Fatal("capture worker did not stop")
	}
}

// TestBindKeepsCaptureWorkerWhenRebindRejected proves a rejected Bind never
// touches the running worker: it must stop only after the rebind is accepted.
func TestBindKeepsCaptureWorkerWhenRebindRejected(t *testing.T) {
	p := newCaptureTestRunner(t)
	p.startCaptureWorker()
	defer func() { _ = p.stopCaptureWorker() }()
	p.ShutdownBlocked = true
	if err := p.Bind("device", "runtime-two"); !errors.Is(err, ErrRebindBlocked) {
		t.Fatalf("Bind: %v, want ErrRebindBlocked", err)
	}
	select {
	case <-p.captureDone:
		t.Fatal("rejected Bind stopped the capture worker")
	default:
	}
}
