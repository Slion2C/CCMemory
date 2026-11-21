package terminal

import (
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agentrepo/internal/agents/claude"
	"agentrepo/internal/sessions"
)

const concurrentSessionID = "22222222-2222-4222-8222-222222222222"

// P1-11: concurrent launches of one native copy must invoke the worker Open hook
// exactly once; the losers are refused by the launch registry instead of driving
// a second worker for the same session.
func TestConcurrentLaunchForOneSessionOpensOneWorker(t *testing.T) {
	dir := t.TempDir()
	home := t.TempDir()
	cwd := t.TempDir()
	m, err := New(dir, claude.Transcript{})
	if err != nil {
		t.Fatal(err)
	}
	// CI images may not have a claude binary on PATH. The test exercises launch
	// coordination, not the Agent executable, so use this test binary as the
	// injected executable and let the Open hook stand in for the worker.
	m.Executables[claude.Agent], err = os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	var opens atomic.Int32
	m.Open = func(string, string) error {
		opens.Add(1)
		return nil
	}
	key := sessions.Key(claude.Agent, concurrentSessionID)

	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := m.Launch(key, claude.Agent, concurrentSessionID, cwd, home)
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	succeeded := 0
	for err := range errs {
		if err == nil {
			succeeded++
			continue
		}
		if _, _, ok := ConflictDetails(err); !ok {
			t.Fatalf("loser returned a non-conflict error: %v", err)
		}
	}
	if succeeded != 1 {
		t.Fatalf("concurrent launches: succeeded=%d, want 1", succeeded)
	}
	if got := opens.Load(); got != 1 {
		t.Fatalf("concurrent launches invoked the Open hook %d times, want 1", got)
	}
}

// P1-11: the per-session open lock blocks a second holder for the same key and
// lets unrelated keys proceed concurrently.
func TestSessionOpenLockIsPerSessionKey(t *testing.T) {
	m, err := New(t.TempDir(), claude.Transcript{})
	if err != nil {
		t.Fatal(err)
	}
	releaseFirst := m.lockSessionOpen("session-a")
	var sameKeyActive atomic.Int32
	var sameKeyPeak atomic.Int32
	entered := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		unlock := m.lockSessionOpen("session-a")
		n := sameKeyActive.Add(1)
		for {
			old := sameKeyPeak.Load()
			if n <= old || sameKeyPeak.CompareAndSwap(old, n) {
				break
			}
		}
		close(entered)
		unlock()
		sameKeyActive.Add(-1)
	}()
	select {
	case <-entered:
		t.Fatal("the same session key was opened twice concurrently")
	case <-time.After(100 * time.Millisecond):
	}
	// An unrelated key must not wait for session-a.
	otherDone := make(chan struct{})
	go func() {
		defer close(otherDone)
		m.lockSessionOpen("session-b")()
	}()
	select {
	case <-otherDone:
	case <-time.After(2 * time.Second):
		t.Fatal("an unrelated session key was serialised behind session-a")
	}
	releaseFirst()
	<-done
	if sameKeyPeak.Load() != 1 {
		t.Fatalf("same-key holders peaked at %d", sameKeyPeak.Load())
	}
}
