package runner_test

import (
	"context"
	"testing"
	"time"

	"agentrepo/internal/runner"
	"agentrepo/internal/sessions/lineage"
)

// countingTransport counts snapshot reads and records every protocol write, so a
// test can prove what one Step actually put on the wire.
type countingTransport struct {
	inner     *protocolTransport
	snapshots int
	actions   []lineage.Request
}

func (c *countingTransport) ProtocolAction(ctx context.Context, token string, q lineage.Request) (lineage.Result, error) {
	c.actions = append(c.actions, q)
	return c.inner.ProtocolAction(ctx, token, q)
}

func (c *countingTransport) ProtocolSnapshot(ctx context.Context, token string) (lineage.Snapshot, error) {
	c.snapshots++
	return c.inner.ProtocolSnapshot(ctx, token)
}

func (c *countingTransport) ProtocolHistory(ctx context.Context, token, id string, after int64) (lineage.HistoryPage, error) {
	return c.inner.ProtocolHistory(ctx, token, id, after)
}

func (c *countingTransport) count(action string) int {
	n := 0
	for _, q := range c.actions {
		if q.Action == action {
			n++
		}
	}
	return n
}

// settledLeases returns a runner whose observed lease is already recorded as
// renewed, so the next throttled pass has nothing to renew.
func settledLeases(t *testing.T) (*runner.ProtocolRunner, *countingTransport) {
	t.Helper()
	p, inner, _ := protocolSetup(t)
	counted := &countingTransport{inner: inner}
	p.Transport = counted
	p.HeartbeatInterval = 20 * time.Second
	// One warming pass records the lease's renewal time.
	if err := p.Step(context.Background(), "token"); err != nil {
		t.Fatal(err)
	}
	return p, counted
}

// An idle Step has nothing to send, so it must neither renew the lease nor
// re-read the whole Hub state. This is what keeps control-plane traffic bounded.
func TestIdleStepsNeitherRenewNorReReadState(t *testing.T) {
	p, counted := settledLeases(t)
	defer p.Close()
	for i := 0; i < 3; i++ {
		beforeActions := len(counted.actions)
		beforeSnapshots := counted.snapshots
		if err := p.Step(context.Background(), "token"); err != nil {
			t.Fatal(err)
		}
		if got := counted.snapshots - beforeSnapshots; got != 1 {
			t.Fatalf("idle Step read the snapshot %d times, want 1", got)
		}
		for _, q := range counted.actions[beforeActions:] {
			if q.Action == "observer.heartbeat" || q.Action == "init.heartbeat" {
				t.Fatalf("idle Step renewed authority with %s", q.Action)
			}
		}
	}
}

// Once the renewal period elapses, the next Step renews the lease exactly once
// and refreshes its snapshot because the renewal was a write.
func TestStepRenewsAfterTheInterval(t *testing.T) {
	p, counted := settledLeases(t)
	defer p.Close()
	base := time.Now()
	p.Clock = func() time.Time { return base.Add(21 * time.Second) }
	beforeHeartbeats := counted.count("observer.heartbeat")
	beforeSnapshots := counted.snapshots
	if err := p.Step(context.Background(), "token"); err != nil {
		t.Fatal(err)
	}
	if got := counted.count("observer.heartbeat") - beforeHeartbeats; got != 1 {
		t.Fatalf("a due Step sent %d heartbeats, want 1", got)
	}
	if got := counted.snapshots - beforeSnapshots; got != 2 {
		t.Fatalf("a renewing Step read the snapshot %d times, want 2", got)
	}
}

// Leases are renewed on every pass when the interval is not configured, which is
// the historical behavior direct ProtocolRunner callers rely on.
func TestZeroRenewalIntervalKeepsPerStepHeartbeat(t *testing.T) {
	p, inner, _ := protocolSetup(t)
	defer p.Close()
	counted := &countingTransport{inner: inner}
	p.Transport = counted
	p.HeartbeatInterval = 0
	for i := 0; i < 2; i++ {
		before := counted.count("observer.heartbeat")
		if err := p.Step(context.Background(), "token"); err != nil {
			t.Fatal(err)
		}
		if got := counted.count("observer.heartbeat") - before; got != 1 {
			t.Fatalf("Step sent %d heartbeats, want 1", got)
		}
	}
}

// Preparation receives the snapshot Step already fetched instead of reading the
// whole Hub state again, and only a preparation that writes forces a re-read.
func TestPrepareStepReusesTheStepSnapshot(t *testing.T) {
	p, counted := settledLeases(t)
	defer p.Close()
	var prepared lineage.Snapshot
	p.PrepareStep = func(_ context.Context, _ string, _ *runner.ProtocolRunner, snap lineage.Snapshot) error {
		prepared = snap
		return nil
	}
	beforeSnapshots := counted.snapshots
	if err := p.Step(context.Background(), "token"); err != nil {
		t.Fatal(err)
	}
	if prepared.Runtime.ID == "" || len(prepared.States) == 0 {
		t.Fatal("preparation did not receive the Step snapshot")
	}
	if got := counted.snapshots - beforeSnapshots; got != 1 {
		t.Fatalf("a read-only preparation caused %d snapshot reads, want 1", got)
	}

	// A preparation that sends a protocol write invalidates the snapshot.
	p.PrepareStep = func(ctx context.Context, token string, r *runner.ProtocolRunner, snap lineage.Snapshot) error {
		for _, s := range snap.States {
			if s.Lease == nil {
				continue
			}
			_, err := r.Send(ctx, token, lineage.Request{Action: "observer.heartbeat", Runtime: r.Runtime(), LineageID: s.ID, Copy: lineage.Copy{ID: s.Lease.CopyID}, Claim: s.Lease.Claim})
			return err
		}
		return nil
	}
	beforeSnapshots = counted.snapshots
	if err := p.Step(context.Background(), "token"); err != nil {
		t.Fatal(err)
	}
	if got := counted.snapshots - beforeSnapshots; got < 2 {
		t.Fatalf("a writing preparation caused %d snapshot reads, want a refresh", got)
	}
}
