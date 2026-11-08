package runner_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"agentrepo/internal/runner"
	"agentrepo/internal/sessions/lineage"
)

// asyncGate holds each planning read until release is closed or the read's context
// ends. A read that is released returns onRelease, or nil when it is nil.
type asyncGate struct {
	entered   atomic.Int32
	active    atomic.Int32
	maxActive atomic.Int32
	cancelled atomic.Int32
	release   chan struct{}
	onRelease error
}

func newAsyncGate() *asyncGate { return &asyncGate{release: make(chan struct{})} }

func (g *asyncGate) fn(ctx context.Context, _ string) error {
	g.entered.Add(1)
	n := g.active.Add(1)
	defer g.active.Add(-1)
	for {
		m := g.maxActive.Load()
		if n <= m || g.maxActive.CompareAndSwap(m, n) {
			break
		}
	}
	select {
	case <-g.release:
		return g.onRelease
	case <-ctx.Done():
		g.cancelled.Add(1)
		return ctx.Err()
	}
}

func asyncWaitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func asyncWaitIdle(t *testing.T, p *runner.ProtocolRunner) {
	t.Helper()
	asyncWaitUntil(t, "observation jobs to finish", func() bool { return runner.ObservationInFlightForTest(p) == 0 })
}

// asyncStepWithin runs Step and fails when it does not return promptly. A pending
// native read must never hold Step.
func asyncStepWithin(t *testing.T, f windowFixture) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- f.p.Step(context.Background(), "token") }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Step waited on a pending native read")
	}
}

// asyncCount counts the actions named action in the given slice.
func asyncCount(actions []lineage.Request, action string) int {
	n := 0
	for _, q := range actions {
		if q.Action == action {
			n++
		}
	}
	return n
}

// asyncHasBody reports whether any action carries record bodies.
func asyncHasBody(actions []lineage.Request) bool {
	for _, q := range actions {
		if len(q.Lines) > 0 {
			return true
		}
	}
	return false
}

// TestAsyncObservationAppliesFinishedReadOnALaterStep covers the first tick, which
// only queues the read, and the next tick, which applies the finished window.
func TestAsyncObservationAppliesFinishedReadOnALaterStep(t *testing.T) {
	f := newWindowFixture(t, 600)
	f.p.NativeReadAsync = true
	mark := len(f.rec.actions)
	f.step(t)
	if n := asyncCount(f.rec.actions[mark:], "history.batch") + asyncCount(f.rec.actions[mark:], "observer.register"); n != 0 {
		t.Fatalf("the queueing Step published %d actions before any read finished", n)
	}
	for i := 0; i < 12 && f.state(t).HistoryHead.Records < 600; i++ {
		asyncWaitIdle(t, f.p)
		f.step(t)
	}
	if got := f.state(t).HistoryHead.Records; got != 600 {
		t.Fatalf("async observation reached %d records, want 600", got)
	}
	if forks := forkActions(f.rec.actions); len(forks) != 0 {
		t.Fatalf("plain file forked %d times under async observation", len(forks))
	}
	for _, q := range f.rec.actions {
		if len(q.Lines) > 256 {
			t.Fatalf("%s carried %d lines, above the window limit", q.Action, len(q.Lines))
		}
	}
}

// TestAsyncPendingKeepsOwnedLeaseWithMetadataOnly holds a read while an owned lease
// exists. Steps may heartbeat the lease, but they send no body and acquire no lease,
// and one version runs one read.
func TestAsyncPendingKeepsOwnedLeaseWithMetadataOnly(t *testing.T) {
	f := newWindowFixture(t, 600)
	f.p.NativeReadAsync = true
	f.step(t)
	asyncWaitIdle(t, f.p)
	f.step(t)
	before := f.state(t)
	if before.Lease == nil || before.HistoryHead.Records != 256 {
		t.Fatalf("fixture state lease=%v head=%d, want an owned lease at 256", before.Lease, before.HistoryHead.Records)
	}
	gate := newAsyncGate()
	runner.SetObservationGateForTest(f.p, gate.fn)
	writeWindowFile(t, f.item.File, windowLines("rec", 1, 700))
	mark := len(f.rec.actions)
	for i := 0; i < 3; i++ {
		asyncStepWithin(t, f)
	}
	asyncWaitUntil(t, "the held read to start", func() bool { return gate.entered.Load() == 1 })
	time.Sleep(50 * time.Millisecond)
	if n := gate.entered.Load(); n != 1 {
		t.Fatalf("unchanged version ran %d reads, want 1", n)
	}
	actions := f.rec.actions[mark:]
	if asyncHasBody(actions) {
		t.Fatal("a pending Step sent record bodies")
	}
	if n := asyncCount(actions, "observer.register") + asyncCount(actions, "history.batch"); n != 0 {
		t.Fatalf("a pending Step published %d lease or history actions", n)
	}
	if asyncCount(actions, "observer.heartbeat") == 0 {
		t.Fatal("the owned lease was not heartbeated while the proof was pending")
	}
	after := f.state(t)
	if after.Lease == nil || after.Lease.Claim != before.Lease.Claim || after.HistoryHead != before.HistoryHead {
		t.Fatalf("pending read changed authority: lease %+v head %+v", after.Lease, after.HistoryHead)
	}
	close(gate.release)
	asyncWaitIdle(t, f.p)
	asyncStepWithin(t, f)
	if got := f.state(t).HistoryHead.Records; got != 512 {
		t.Fatalf("released read applied head %d, want 512", got)
	}
}

// TestAsyncPendingFreshCopyAcquiresNoLease holds the first read of a copy that has no
// lease. No lease may be requested before the proof is ready.
func TestAsyncPendingFreshCopyAcquiresNoLease(t *testing.T) {
	f := newWindowFixture(t, 300)
	f.p.NativeReadAsync = true
	gate := newAsyncGate()
	runner.SetObservationGateForTest(f.p, gate.fn)
	mark := len(f.rec.actions)
	asyncStepWithin(t, f)
	asyncWaitUntil(t, "the held read to start", func() bool { return gate.entered.Load() == 1 })
	if s := f.state(t); s.Lease != nil || s.HistoryHead.Records != 0 {
		t.Fatalf("pending read acquired lease=%v head=%d", s.Lease, s.HistoryHead.Records)
	}
	actions := f.rec.actions[mark:]
	if asyncCount(actions, "observer.register") != 0 || asyncHasBody(actions) {
		t.Fatal("pending read requested a lease or sent bodies")
	}
	close(gate.release)
}

// TestAsyncStaleFinishedResultIsNeverApplied lets a read finish, then changes the
// lease before the next Step. The finished result is for the old version and must
// not reach the Hub.
func TestAsyncStaleFinishedResultIsNeverApplied(t *testing.T) {
	f := newWindowFixture(t, 600)
	f.p.NativeReadAsync = true
	f.step(t)
	asyncWaitIdle(t, f.p)
	f.step(t)
	f.step(t)
	asyncWaitIdle(t, f.p)
	f.releaseLease(t)
	gate := newAsyncGate()
	runner.SetObservationGateForTest(f.p, gate.fn)
	mark := len(f.rec.actions)
	asyncStepWithin(t, f)
	asyncWaitUntil(t, "the replacement read to start", func() bool { return gate.entered.Load() == 1 })
	actions := f.rec.actions[mark:]
	if n := asyncCount(actions, "history.batch") + asyncCount(actions, "observer.register"); n != 0 {
		t.Fatalf("stale finished result published %d actions", n)
	}
	if s := f.state(t); s.Lease != nil || s.HistoryHead.Records != 256 {
		t.Fatalf("stale result changed state: lease=%v head=%d", s.Lease, s.HistoryHead.Records)
	}
	close(gate.release)
}

// TestAsyncChangedLeaseCancelsHeldRead cancels a read that is still running when the
// lease claim changes. The cancelled read must not complete into the Hub.
func TestAsyncChangedLeaseCancelsHeldRead(t *testing.T) {
	f := newWindowFixture(t, 600)
	f.p.NativeReadAsync = true
	f.step(t)
	asyncWaitIdle(t, f.p)
	f.step(t)
	gate := newAsyncGate()
	runner.SetObservationGateForTest(f.p, gate.fn)
	f.step(t)
	asyncWaitUntil(t, "the held read to start", func() bool { return gate.entered.Load() == 1 })
	f.releaseLease(t)
	mark := len(f.rec.actions)
	asyncStepWithin(t, f)
	asyncWaitUntil(t, "the old read to be cancelled", func() bool { return gate.cancelled.Load() == 1 })
	if n := asyncCount(f.rec.actions[mark:], "history.batch"); n != 0 {
		t.Fatalf("cancelled read published %d batches", n)
	}
	if got := f.state(t).HistoryHead.Records; got != 256 {
		t.Fatalf("head moved to %d after a cancelled read", got)
	}
	close(gate.release)
}

// TestAsyncCloseAndBindCancelHeldReads checks that Close and Bind cancel a held read
// and that its worker exits before the call returns.
func TestAsyncCloseAndBindCancelHeldReads(t *testing.T) {
	for _, name := range []string{"close", "bind"} {
		t.Run(name, func(t *testing.T) {
			f := newWindowFixture(t, 300)
			f.p.NativeReadAsync = true
			gate := newAsyncGate()
			runner.SetObservationGateForTest(f.p, gate.fn)
			f.step(t)
			asyncWaitUntil(t, "the held read to start", func() bool { return gate.entered.Load() == 1 })
			stopped := runner.ObservationStoppedForTest(f.p)
			if name == "close" {
				if err := f.p.Close(); err != nil {
					t.Fatalf("Close: %v", err)
				}
			} else if err := f.p.Bind("a", "runtime-one"); err != nil {
				t.Fatalf("Bind: %v", err)
			}
			asyncWaitUntil(t, "the held read to observe cancellation", func() bool { return gate.cancelled.Load() == 1 })
			select {
			case <-stopped:
			case <-time.After(5 * time.Second):
				t.Fatal("observation workers outlived the call")
			}
		})
	}
}

// TestAsyncAdmissionLimitsOutstandingJobsAndActiveReads fills the queue. At most 32
// jobs are admitted, and at most 2 reads run at the same time.
func TestAsyncAdmissionLimitsOutstandingJobsAndActiveReads(t *testing.T) {
	f := newWindowFixture(t, 10)
	gate := newAsyncGate()
	gate.onRelease = errors.New("released without a read")
	runner.SetObservationGateForTest(f.p, gate.fn)
	for i := 0; i < 33; i++ {
		ok := runner.AdmitObservationForTest(f.p, fmt.Sprintf("copy-%02d", i))
		if want := i < 32; ok != want {
			t.Fatalf("admit %d = %v, want %v", i, ok, want)
		}
	}
	asyncWaitUntil(t, "two reads to start", func() bool { return gate.entered.Load() >= 2 })
	time.Sleep(50 * time.Millisecond)
	if got := gate.maxActive.Load(); got != 2 {
		t.Fatalf("active reads reached %d, want 2", got)
	}
	if got := runner.ObservationJobsForTest(f.p); got != 32 {
		t.Fatalf("admitted %d jobs, want 32", got)
	}
	close(gate.release)
}

// TestCanResumeLocalPendingReturnsErrObservationPending checks that a pending proof
// is never reported as a mismatch, which would restore the local copy aside.
func TestCanResumeLocalPendingReturnsErrObservationPending(t *testing.T) {
	ctx := context.Background()
	f := newWindowFixture(t, 300)
	f.p.NativeReadAsync = true
	gate := newAsyncGate()
	runner.SetObservationGateForTest(f.p, gate.fn)
	s := lineage.State{ID: windowLineageID, HistoryHead: lineage.EmptyHead()}
	copy := lineage.Copy{ID: "copy-resume"}
	for i := 0; i < 2; i++ {
		ok, err := f.p.CanResumeLocal(ctx, f.item, copy, s)
		if ok || !errors.Is(err, runner.ErrObservationPending) {
			t.Fatalf("pending check %d: ok=%v err=%v, want false and ErrObservationPending", i, ok, err)
		}
	}
	asyncWaitUntil(t, "the held read to start", func() bool { return gate.entered.Load() == 1 })
	close(gate.release)
	asyncWaitIdle(t, f.p)
	ok, err := f.p.CanResumeLocal(ctx, f.item, copy, s)
	if err != nil || !ok {
		t.Fatalf("finished check: ok=%v err=%v, want true and nil", ok, err)
	}
}

// TestAsyncPanicFailsClosedWithoutUpload makes a planning read panic. The Step must
// fail, publish nothing, and not carry the panic text. A later clean read recovers.
func TestAsyncPanicFailsClosedWithoutUpload(t *testing.T) {
	f := newWindowFixture(t, 600)
	f.p.NativeReadAsync = true
	runner.SetObservationGateForTest(f.p, func(context.Context, string) error { panic("native text must not leak") })
	f.step(t)
	asyncWaitIdle(t, f.p)
	mark := len(f.rec.actions)
	err := f.p.Step(context.Background(), "token")
	if !errors.Is(err, runner.ErrObservationWorkerPanic) {
		t.Fatalf("Step after a panicking read: %v, want ErrObservationWorkerPanic", err)
	}
	if strings.Contains(err.Error(), "native text") {
		t.Fatalf("panic text leaked into the error: %v", err)
	}
	if n := asyncCount(f.rec.actions[mark:], "history.batch") + asyncCount(f.rec.actions[mark:], "observer.register"); n != 0 {
		t.Fatalf("panicking read published %d actions", n)
	}
	if got := f.state(t).HistoryHead.Records; got != 0 {
		t.Fatalf("panicking read moved head to %d", got)
	}
	runner.SetObservationGateForTest(f.p, nil)
	f.step(t)
	asyncWaitIdle(t, f.p)
	f.step(t)
	if got := f.state(t).HistoryHead.Records; got != 256 {
		t.Fatalf("recovered observation reached %d records, want 256", got)
	}
}

// TestObserveItemStaysSynchronousWhenAsync checks that ObserveItem reads now, even
// when NativeReadAsync is on. A prepared start must see its copy before it reserves.
func TestObserveItemStaysSynchronousWhenAsync(t *testing.T) {
	f := newWindowFixture(t, 300)
	f.p.NativeReadAsync = true
	gate := newAsyncGate()
	runner.SetObservationGateForTest(f.p, gate.fn)
	// The first Step registers the runtime and the lineage. Its read is held by the
	// gate for the rest of the test, so only a synchronous read can make progress.
	f.step(t)
	asyncWaitUntil(t, "the held read to start", func() bool { return gate.entered.Load() == 1 })
	if err := f.p.ObserveItem(context.Background(), f.item, f.state(t), map[string]lineage.Copy{}); err != nil {
		t.Fatal(err)
	}
	if got := f.state(t).HistoryHead.Records; got != 256 {
		t.Fatalf("ObserveItem published head %d, want one 256-record window while the async read is held", got)
	}
	close(gate.release)
}
