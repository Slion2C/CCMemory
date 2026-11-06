package runnerengine

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"agentrepo/internal/runner/livesync"
)

// Freezing a generation's head sample must not weaken the acknowledged prefix
// proof: even a same-size rewrite still creates a separate generation.
func TestProjectionPrefixRewriteStillStartsNewGeneration(t *testing.T) {
	f := newPersistFixture(t, 1)
	live := f.liveFor(t)
	live.store = newRecordingStore()
	if err := os.MkdirAll(live.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := live.sendProjection(ctx, live.store, "tok", f.hub.state, f.copy, f.item, mustSize(t, f.file)); err != nil {
		t.Fatal(err)
	}
	ps := livesync.ProjectionStore{Dir: live.dir}
	before, err := ps.LoadState(f.hub.state.ID)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(f.file)
	if err != nil {
		t.Fatal(err)
	}
	rewritten := strings.Replace(string(raw), "message 0", "mexsage 0", 1)
	if rewritten == string(raw) {
		t.Fatal("fixture must rewrite an acknowledged byte")
	}
	if err := os.WriteFile(f.file, []byte(rewritten), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := live.sendProjection(ctx, live.store, "tok", f.hub.state, f.copy, f.item, mustSize(t, f.file)); err != nil {
		t.Fatal(err)
	}
	after, err := ps.LoadState(f.hub.state.ID)
	if err != nil {
		t.Fatal(err)
	}
	var batch livesync.ProjectionBatch
	q := f.hub.livePublishes[len(f.hub.livePublishes)-1]
	if err := json.Unmarshal(q.Live.Manifest, &batch); err != nil {
		t.Fatal(err)
	}
	if after.Generation != before.Generation+1 || !batch.Rebase || batch.Start.Offset != 0 || len(batch.Records) != 1 {
		t.Fatalf("acknowledged rewrite must rebase: state=%+v batch=%+v", after, batch)
	}
}

// A short file's sampled head grows on append. A verified acknowledged prefix
// is stronger evidence than that sample: only new records may be sent, even as
// the file grows past 512 bytes or the worker restarts.
func TestSmallProjectionAppendsWithoutRebase(t *testing.T) {
	f := newPersistFixture(t, 1)
	live := f.liveFor(t)
	live.store = newRecordingStore()
	if err := os.MkdirAll(live.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if size := mustSize(t, f.file); size >= 512 {
		t.Fatalf("fixture must start below head sample size, got %d", size)
	}
	ctx := context.Background()
	ps := livesync.ProjectionStore{Dir: live.dir}
	var end livesync.ProjectionHead
	var generation int64
	for round := 0; round < 5; round++ {
		if round > 0 {
			appendRecord(t, f, "new appended text, no rewrite")
		}
		if round == 2 {
			// The sample choice must follow the durable generation, not worker memory.
			live = f.liveFor(t)
			live.store = newRecordingStore()
		}
		if err := live.sendProjection(ctx, live.store, "tok", f.hub.state, f.copy, f.item, mustSize(t, f.file)); err != nil {
			t.Fatalf("round %d: %v", round, err)
		}
		state, err := ps.LoadState(f.hub.state.ID)
		if err != nil {
			t.Fatal(err)
		}
		if round == 0 {
			generation = state.Generation
		} else if state.Generation != generation {
			t.Fatalf("append %d rebased generation %d to %d", round, generation, state.Generation)
		}
		q := f.hub.livePublishes[len(f.hub.livePublishes)-1]
		var batch livesync.ProjectionBatch
		if err := json.Unmarshal(q.Live.Manifest, &batch); err != nil {
			t.Fatal(err)
		}
		if len(batch.Records) != 1 || batch.Start != end || batch.Rebase != (round == 0) {
			t.Fatalf("append %d resent old records: rebase=%t start=%+v expected=%+v records=%d", round, batch.Rebase, batch.Start, end, len(batch.Records))
		}
		if state.Offset != mustSize(t, f.file) {
			t.Fatalf("append %d cursor=%d, file=%d", round, state.Offset, mustSize(t, f.file))
		}
		end = state.ProjectionHead
	}
	if end.Offset <= 512 {
		t.Fatal("fixture must append across the sample boundary")
	}
}
