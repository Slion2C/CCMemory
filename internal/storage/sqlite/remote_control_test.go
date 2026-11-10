package sqlite

import (
	"context"
	"errors"
	"testing"
	"time"

	"agentrepo/internal/sessions/lineage"
)

// A remote-only controller (a phone) pauses content uploads only while it is
// attached. The refusal is transient: the very same batch succeeds afterwards,
// and a control action never needs to wait.
func TestRemoteControlPausesContentButNotControl(t *testing.T) {
	f := newProtocolFixture(t)
	paused := true
	f.svc = lineage.New(f.store, lineage.Options{
		Now:           func() time.Time { return time.Unix(f.clock.Load(), 0) },
		RemoteControl: func(string) bool { return paused },
	})
	claim := f.observe(f.a)
	lines := []string{"{\"messages\":[]}\n"}

	// While the phone is attached, the Hub refuses the content and writes nothing.
	q := f.batch(claim, lineage.EmptyHead(), lines...)
	if _, err := f.svc.Apply(context.Background(), actor(f.a), q); !errors.Is(err, lineage.ErrRemoteControl) {
		t.Fatalf("attached controller: got %v want remote-control refusal", err)
	}
	if f.state().HistoryHead.Records != 0 {
		t.Fatal("a refused upload advanced the history head")
	}

	// Control actions stay available: remote control is the point.
	beat := f.q("observer.heartbeat", f.a)
	beat.Claim = claim
	f.apply(beat)

	// The phone disconnects: the same pending batch now goes through unchanged.
	paused = false
	f.apply(q)
	if f.state().HistoryHead.Records != 1 {
		t.Fatal("upload did not resume after the controller detached")
	}
}

// Without a wired hook the deployment does not track controllers, so nothing is
// ever suppressed.
func TestRemoteControlNilHookSuppressesNothing(t *testing.T) {
	f := newProtocolFixture(t)
	claim := f.observe(f.a)
	f.apply(f.batch(claim, lineage.EmptyHead(), "{\"messages\":[]}\n"))
	if f.state().HistoryHead.Records != 1 {
		t.Fatal("a deployment without controller tracking refused an upload")
	}
}
