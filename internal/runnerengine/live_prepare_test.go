package runnerengine

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func preparationContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	t.Cleanup(cancel)
	return ctx
}
func preparationQueue(t *testing.T, ctx context.Context) *livePreparations {
	t.Helper()
	p := newLivePreparations(ctx, nil)
	t.Cleanup(func() { _ = p.close(ctx) })
	return p
}

func TestLivePreparationReturnsWithoutWaitingAndRunsOnce(t *testing.T) {
	ctx := preparationContext(t)
	p := preparationQueue(t, ctx)
	gate := make(chan struct{})
	started := make(chan struct{})
	var calls atomic.Int32
	fn := func(job context.Context) (any, error) {
		calls.Add(1)
		close(started)
		select {
		case <-gate:
			return "prepared", nil
		case <-job.Done():
			return nil, job.Err()
		}
	}
	if _, err := p.get(ctx, "source/canonical", "v1", fn); !errors.Is(err, errUnitYield) {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if _, err := p.get(ctx, "source/canonical", "v1", fn); !errors.Is(err, errUnitYield) {
		t.Fatal("pending job did not yield")
	}
	close(gate)
	if err := p.wait(ctx); err != nil {
		t.Fatal(err)
	}
	value, err := p.get(ctx, "source/canonical", "v1", fn)
	if err != nil || value != "prepared" || calls.Load() != 1 {
		t.Fatalf("job not reused exactly once: %v %v %d", value, err, calls.Load())
	}
}

func TestLivePreparationGenerationReplacementCannotReturnOldResult(t *testing.T) {
	ctx := preparationContext(t)
	p := preparationQueue(t, ctx)
	oldStarted := make(chan struct{})
	old := func(job context.Context) (any, error) { close(oldStarted); <-job.Done(); return "obsolete", nil }
	_, _ = p.get(ctx, "source", "old-fence", old)
	select {
	case <-oldStarted:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	fresh := func(context.Context) (any, error) { return "fresh", nil }
	if _, err := p.get(ctx, "source", "new-fence", fresh); !errors.Is(err, errUnitYield) {
		t.Fatal(err)
	}
	if err := p.wait(ctx); err != nil {
		t.Fatal(err)
	}
	value, err := p.get(ctx, "source", "new-fence", fresh)
	if err != nil || value != "fresh" {
		t.Fatalf("stale result escaped: %v %v", value, err)
	}
}

func TestLivePreparationQueueAndConcurrencyAreBounded(t *testing.T) {
	ctx := preparationContext(t)
	p := preparationQueue(t, ctx)
	var running, maxRunning atomic.Int32
	fn := func(job context.Context) (any, error) {
		n := running.Add(1)
		for {
			old := maxRunning.Load()
			if n <= old || maxRunning.CompareAndSwap(old, n) {
				break
			}
		}
		<-job.Done()
		running.Add(-1)
		return nil, job.Err()
	}
	for i := 0; i < livePreparationLimit+5; i++ {
		key := string(rune('a' + i))
		if _, err := p.get(ctx, key, "version", fn); !errors.Is(err, errUnitYield) {
			t.Fatal(err)
		}
	}
	p.mu.Lock()
	count := len(p.jobs)
	p.mu.Unlock()
	if count != livePreparationLimit {
		t.Fatalf("queue admitted %d jobs", count)
	}
	if err := p.close(ctx); err != nil {
		t.Fatal(err)
	}
	if maxRunning.Load() > livePreparationWorkers {
		t.Fatalf("unbounded preparation concurrency: %d", maxRunning.Load())
	}
}

func TestLivePreparationPanicFailsClosedWithoutKillingQueue(t *testing.T) {
	ctx := preparationContext(t)
	p := preparationQueue(t, ctx)
	panicFn := func(context.Context) (any, error) { panic("not protocol evidence") }
	_, _ = p.get(ctx, "bad", "v", panicFn)
	if err := p.wait(ctx); err != nil {
		t.Fatal(err)
	}
	if value, err := p.get(ctx, "bad", "v", panicFn); value != nil || !errors.Is(err, errLivePreparationPanic) {
		t.Fatalf("panic produced evidence: %v %v", value, err)
	}
	good := func(context.Context) (any, error) { return true, nil }
	_, _ = p.get(ctx, "good", "v", good)
	if err := p.wait(ctx); err != nil {
		t.Fatal(err)
	}
	if value, err := p.get(ctx, "good", "v", good); err != nil || value != true {
		t.Fatalf("queue died after another job failed: %v %v", value, err)
	}
}

func TestLivePreparationShutdownFailureRemainsVisibleAfterDone(t *testing.T) {
	owner, cancel := context.WithCancel(context.Background())
	defer cancel()
	queue := newLivePreparations(context.Background(), nil)
	gate := make(chan struct{})
	started := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(gate) }) }
	t.Cleanup(func() {
		unblock()
		ctx, stop := context.WithTimeout(context.Background(), time.Second)
		defer stop()
		_ = queue.close(ctx)
	})
	_, _ = queue.get(owner, "blocked", "v", func(context.Context) (any, error) { close(started); <-gate; return nil, nil })
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("worker did not start")
	}
	worker := &LiveSync{done: make(chan struct{}), preparations: queue}
	go worker.Run(owner)
	cancel()
	select {
	case <-worker.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown did not preserve its bound")
	}
	if worker.preparationShutdownError() == nil {
		t.Fatal("unjoined preparation looked like clean shutdown to BeforeClose")
	}
	unblock()
}

func TestLivePreparationCompletedOrAbandonedJobsCannotExhaustAdmission(t *testing.T) {
	ctx := preparationContext(t)
	queue := preparationQueue(t, ctx)
	for i := 0; i < livePreparationLimit; i++ {
		key := string(rune('a' + i))
		_, _ = queue.get(ctx, key, "v", func(context.Context) (any, error) { return "unused", nil })
	}
	if err := queue.wait(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := queue.get(ctx, "new-source", "v", func(context.Context) (any, error) { return "new", nil }); !errors.Is(err, errUnitYield) {
		t.Fatal(err)
	}
	if err := queue.wait(ctx); err != nil {
		t.Fatal(err)
	}
	value, err := queue.get(ctx, "new-source", "v", func(context.Context) (any, error) { return "unexpected recompute", nil })
	if err != nil || value != "new" {
		t.Fatalf("unused results blocked a new source: %v %v", value, err)
	}
	queue.mu.Lock()
	for _, job := range queue.jobs {
		job.requested = time.Now().Add(-2 * livePreparationIdleTTL)
	}
	queue.mu.Unlock()
	_, _ = queue.get(ctx, "after-leases-left", "v", func(context.Context) (any, error) { return true, nil })
	queue.mu.Lock()
	count := len(queue.jobs)
	queue.mu.Unlock()
	if count != 1 {
		t.Fatalf("abandoned lease jobs were not pruned: %d", count)
	}
}

func TestLivePreparationCompatibilityPathIsSynchronous(t *testing.T) {
	worker := &LiveSync{}
	value, err := worker.prepare(context.Background(), "source", "v", func(context.Context) (any, error) { return 123, nil })
	if err != nil || value != 123 || worker.preparations != nil {
		t.Fatal("unlimited compatibility path spawned a background queue")
	}
}
