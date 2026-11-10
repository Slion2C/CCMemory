package runnerengine

import (
	"context"
	"testing"
)

func TestCanonicalBoundedTurnsRefreshHead(t *testing.T) {
	f := newPersistFixture(t, 600)
	live := f.liveFor(t)
	stale := f.hub.state
	for i := 0; i < 3; i++ {
		if err := live.flushCanonical(context.Background(), "tok", f.rt, stale, f.copy, f.item, 1); err != nil {
			t.Fatalf("bounded turn %d using unchanged snapshot: %v", i, err)
		}
		want := min(int64((i+1)*256), int64(600))
		if f.hub.state.HistoryHead.Records != want {
			t.Fatalf("turn %d: got %d records, want %d", i, f.hub.state.HistoryHead.Records, want)
		}
		if live.trackOf(stale.ID).canonMore != (i < 2) {
			t.Fatalf("turn %d: incorrect canonical backlog", i)
		}
	}
	if len(f.hub.batchIDs) != 3 {
		t.Fatalf("want one batch each turn, got %v", f.hub.batchIDs)
	}
}

func TestCanonicalBoundedReplayConsumesTurn(t *testing.T) {
	f := newPersistFixture(t, 600)
	live := f.liveFor(t)
	stale := f.hub.state
	f.hub.loseAck = true
	if err := live.flushCanonical(context.Background(), "tok", f.rt, stale, f.copy, f.item, 1); err == nil {
		t.Fatal("want lost ACK")
	}
	restarted := f.liveFor(t)
	if err := restarted.flushCanonical(context.Background(), "tok", f.rt, stale, f.copy, f.item, 1); err != nil {
		t.Fatal(err)
	}
	if len(f.hub.batchIDs) != 2 || f.hub.batchIDs[0] != f.hub.batchIDs[1] || f.hub.state.HistoryHead.Records != 256 {
		t.Fatalf("replay must consume the unit without a new batch: ids=%v head=%+v", f.hub.batchIDs, f.hub.state.HistoryHead)
	}
	if !restarted.trackOf(stale.ID).canonMore {
		t.Fatal("replay lost remaining canonical backlog")
	}
}
