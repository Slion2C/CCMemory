package runnerengine

import (
	"agentrepo/internal/sessions/lineage"
	"context"
	"errors"
	"os"
	"testing"
)

// Repeated reads of an unchanged incomplete tail must not flip Complete to true.
func TestIndependentIncompleteTailRemainsIncompleteOnRetry(t *testing.T) {
	ctx := context.Background()
	f := newPersistFixture(t, 3)
	live := f.liveFor(t)
	if err := live.flushCanonical(ctx, "tok", f.rt, f.hub.state, f.copy, f.item, 0); err != nil {
		t.Fatal(err)
	}
	fh, err := os.OpenFile(f.file, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fh.WriteString(`{"type":"user"`); err != nil {
		fh.Close()
		t.Fatal(err)
	}
	fh.Close()
	for i := 0; i < 3; i++ {
		if err := live.flushCanonical(ctx, "tok", f.rt, f.hub.state, f.copy, f.item, 0); !errors.Is(err, lineage.ErrCheckpointLag) {
			t.Fatalf("retry %d: incomplete tail must stay incomplete, got %v", i, err)
		}
	}
}
