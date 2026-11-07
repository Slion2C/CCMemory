package runner_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"agentrepo/internal/runner"
)

// bindFakeProcess models a native process whose tree is still alive. Stop never
// confirms exit, and every call is counted, so a test can prove Bind never stopped it.
type bindFakeProcess struct{ stops atomic.Int32 }

func (p *bindFakeProcess) Pause(context.Context) error { return nil }
func (p *bindFakeProcess) Stop(context.Context) error {
	p.stops.Add(1)
	return errors.New("fake process still owns its tree")
}
func (p *bindFakeProcess) Close() error { return nil }

// TestBindRefusesRemainingProcessEntriesWithoutChangingState covers an owned process
// entry and an entry whose owner is unknown. The refused rebind must not release home
// locks, stop the process, or change the identity or the process table.
func TestBindRefusesRemainingProcessEntriesWithoutChangingState(t *testing.T) {
	cases := []struct {
		name    string
		process runner.ManagedProcess
	}{
		{"owned process", &bindFakeProcess{}},
		{"unknown owner", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newWindowFixture(t, 300)
			var releases atomic.Int32
			runner.SetProcessEntryForTest(f.p, "run-a", tc.process)
			runner.SetHomeLockForTest(f.p, "home-a", func() { releases.Add(1) })
			device, runtimeID := runner.BindIdentityForTest(f.p)
			runtimeBefore := f.p.Runtime()

			err := f.p.Bind("other-device", "runtime-two")
			if !errors.Is(err, runner.ErrRebindBlocked) {
				t.Fatalf("Bind with a remaining process entry: %v, want ErrRebindBlocked", err)
			}
			if n := runner.ProcessEntryCountForTest(f.p); n != 1 {
				t.Fatalf("refused Bind changed the process table to %d entries", n)
			}
			if n := runner.HomeLockCountForTest(f.p); n != 1 {
				t.Fatalf("refused Bind changed the home locks to %d", n)
			}
			if n := releases.Load(); n != 0 {
				t.Fatalf("refused Bind released a home lock %d times", n)
			}
			if fp, ok := tc.process.(*bindFakeProcess); ok && fp.stops.Load() != 0 {
				t.Fatalf("refused Bind stopped a process %d times", fp.stops.Load())
			}
			if d, r := runner.BindIdentityForTest(f.p); d != device || r != runtimeID {
				t.Fatalf("refused Bind changed identity to %s/%s", d, r)
			}
			if f.p.Runtime() != runtimeBefore {
				t.Fatalf("refused Bind changed the runtime to %+v", f.p.Runtime())
			}
		})
	}
}

// TestBindRefusesUnconfirmedShutdownAndKeepsObservations checks that a runner with an
// unconfirmed earlier shutdown is refused. Its held observation must keep running.
func TestBindRefusesUnconfirmedShutdownAndKeepsObservations(t *testing.T) {
	f := newWindowFixture(t, 300)
	f.p.NativeReadAsync = true
	gate := newAsyncGate()
	runner.SetObservationGateForTest(f.p, gate.fn)
	f.step(t)
	asyncWaitUntil(t, "the held read to start", func() bool { return gate.entered.Load() == 1 })
	f.p.ShutdownBlocked = true
	device, runtimeID := runner.BindIdentityForTest(f.p)

	err := f.p.Bind("a", "runtime-two")
	if !errors.Is(err, runner.ErrRebindBlocked) {
		t.Fatalf("Bind after an unconfirmed shutdown: %v, want ErrRebindBlocked", err)
	}
	if d, r := runner.BindIdentityForTest(f.p); d != device || r != runtimeID {
		t.Fatalf("refused Bind changed identity to %s/%s", d, r)
	}
	if n := gate.cancelled.Load(); n != 0 {
		t.Fatalf("refused Bind cancelled %d observation reads", n)
	}
	close(gate.release)
}

// TestBindAcceptsRebindWhenNothingIsActive checks the positive paths: a second Bind
// with no active process, and a Bind after a clean Close.
func TestBindAcceptsRebindWhenNothingIsActive(t *testing.T) {
	f := newWindowFixture(t, 300)
	f.step(t)
	if err := f.p.Bind("a", "runtime-two"); err != nil {
		t.Fatalf("second Bind with nothing active: %v", err)
	}
	if err := f.p.Bind("a", "runtime-three"); err != nil {
		t.Fatalf("third Bind with nothing active: %v", err)
	}
	if err := f.p.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := f.p.Bind("a", "runtime-four"); err != nil {
		t.Fatalf("Bind after a clean Close: %v", err)
	}
	if _, r := runner.BindIdentityForTest(f.p); r != "runtime-four" {
		t.Fatalf("accepted Bind did not update the runtime ID: %s", r)
	}
}
