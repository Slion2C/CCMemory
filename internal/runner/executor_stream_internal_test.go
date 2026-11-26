package runner

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
)

type streamFakeProcess struct{}

func (streamFakeProcess) Pause(context.Context) error { return nil }
func (streamFakeProcess) Stop(context.Context) error  { return nil }
func (streamFakeProcess) Close() error                { return nil }

type streamFakeTransport struct{}

func (streamFakeTransport) Executions(context.Context, string) ([]sessions.ExecutionView, error) {
	return nil, nil
}

func (streamFakeTransport) UpdateExecution(context.Context, string, string, sessions.ExecutionRequest) (sessions.ExecutionView, error) {
	return sessions.ExecutionView{}, nil
}

func newStreamExecutor(t *testing.T) *Executor {
	t.Helper()
	x := &Executor{Dir: t.TempDir(), Transport: streamFakeTransport{}}
	x.Bind("device", "runtime")
	return x
}

func streamTestReceipt() ProtocolReceipt {
	return ProtocolReceipt{
		LineageID: "lineage-a",
		Run:       lineage.Run{ID: "run-1", Runtime: lineage.Runtime{DeviceID: "device", ID: "runtime"}, Epoch: 1},
	}
}

// TestMaintainManagedStartsOneStream proves the legacy Active hook cannot start
// a second relay for the same run, and that ResetStream both cancels and
// unregisters the one relay.
func TestMaintainManagedStartsOneStream(t *testing.T) {
	x := newStreamExecutor(t)
	var calls atomic.Int32
	ctxs := make(chan context.Context, 4)
	x.Stream = func(ctx context.Context, _ string, _ sessions.RunClaim, _ ManagedProcess) error {
		calls.Add(1)
		ctxs <- ctx
		<-ctx.Done()
		return ctx.Err()
	}
	r := streamTestReceipt()
	process := streamFakeProcess{}
	if err := x.MaintainManaged(context.Background(), "token", r, process); err != nil {
		t.Fatal(err)
	}
	streamCtx := <-ctxs
	if err := x.MaintainManaged(context.Background(), "token", r, process); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ctxs:
		t.Fatal("a second terminal relay was started for the same run")
	default:
	}

	x.ResetStream(r.Run.ID)
	if err := <-waitClosed(streamCtx.Done(), 2*time.Second); err != nil {
		t.Fatalf("ResetStream did not cancel the relay: %v", err)
	}
	if err := x.WaitStreams(); err != nil {
		t.Fatal(err)
	}
	x.mu.Lock()
	streams := len(x.streams)
	x.mu.Unlock()
	if streams != 0 {
		t.Fatalf("stream registrations left after reset: %d", streams)
	}
	if calls.Load() != 1 {
		t.Fatalf("terminal relay started %d times, want 1", calls.Load())
	}
}

// TestExecutorLocalStopCancelsAndUnregistersStream pins the leak fix: stopping a
// managed run locally must cancel its terminal relay and drop the map entry.
// Without it the relay context and entry live until Runner shutdown.
func TestExecutorLocalStopCancelsAndUnregistersStream(t *testing.T) {
	x := newStreamExecutor(t)
	streamCtxs := make(chan context.Context, 1)
	x.Stream = func(ctx context.Context, _ string, _ sessions.RunClaim, _ ManagedProcess) error {
		streamCtxs <- ctx
		<-ctx.Done()
		return ctx.Err()
	}
	x.Snapshot = func(context.Context, string, sessions.RunView) (string, error) { return "manifest-digest", nil }
	r := streamTestReceipt()
	process := streamFakeProcess{}
	if err := x.MaintainManaged(context.Background(), "token", r, process); err != nil {
		t.Fatal(err)
	}
	streamCtx := <-streamCtxs

	x.mu.Lock()
	x.processes[r.Run.ID] = process
	x.receipts[r.Run.ID] = runReceipt{
		Claim:     sessions.RunClaim{SessionKey: r.LineageID, RunID: r.Run.ID, DeviceID: r.Run.Runtime.DeviceID, RuntimeID: r.Run.Runtime.ID, OwnerVersion: r.Run.Epoch},
		NativeKey: "native-a", Phase: "running",
	}
	x.mu.Unlock()

	run := sessions.RunView{ID: r.Run.ID, DeviceID: "device", RuntimeID: "runtime", NativeKey: "native-a", State: sessions.RunRunning}
	flush := func(context.Context, string) (sessions.HistoryCursor, error) {
		return sessions.HistoryCursor{}, nil
	}
	x.mu.Lock()
	err := x.stop(context.Background(), "token", sessions.ExecutionView{}, run, flush)
	x.mu.Unlock()
	if err != nil {
		t.Fatalf("local stop: %v", err)
	}
	if err := <-waitClosed(streamCtx.Done(), 2*time.Second); err != nil {
		t.Fatalf("local stop did not cancel the terminal relay: %v", err)
	}
	if err := x.WaitStreams(); err != nil {
		t.Fatal(err)
	}
	x.mu.Lock()
	streams := len(x.streams)
	x.mu.Unlock()
	if streams != 0 {
		t.Fatalf("terminal relay registration leaked after local stop: %d", streams)
	}
}

// TestExecutorStreamTableConcurrentAccess exercises the shared stream table from
// the legacy Active hook and the reset path at the same time. The mutex is what
// makes this legal; the test fails on a panic or a leaked registration.
func TestExecutorStreamTableConcurrentAccess(t *testing.T) {
	x := newStreamExecutor(t)
	x.Stream = func(ctx context.Context, _ string, _ sessions.RunClaim, _ ManagedProcess) error {
		<-ctx.Done()
		return ctx.Err()
	}
	r := streamTestReceipt()
	process := streamFakeProcess{}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				_ = x.MaintainManaged(context.Background(), "token", r, process)
			}
		}()
	}
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				x.ResetStream(r.Run.ID)
			}
		}()
	}
	wg.Wait()
	x.CancelStreams()
	if err := x.WaitStreams(); err != nil {
		t.Fatal(err)
	}
	// WaitStreams timed out unless every relay observed cancellation and removed
	// its own registration.
	x.mu.Lock()
	streams := len(x.streams)
	x.mu.Unlock()
	if streams != 0 {
		t.Fatalf("stream registrations remain after concurrent reset: %d", streams)
	}
}

// waitClosed waits for done to close. It returns nil once closed.
func waitClosed(done <-chan struct{}, timeout time.Duration) <-chan error {
	out := make(chan error, 1)
	go func() {
		select {
		case <-done:
			out <- nil
		case <-time.After(timeout):
			out <- context.DeadlineExceeded
		}
	}()
	return out
}
