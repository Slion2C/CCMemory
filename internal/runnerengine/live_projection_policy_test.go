package runnerengine

import (
	"testing"
	"time"

	"agentrepo/internal/runner/livesync"
)

// Projection has one policy for every lease: a change is due on the next
// observation, whether or not this Runner started the Agent. Waiting for a quiet
// period only made a reader wait longer than the file it came from.
func TestProjectionIsDueOnTheNextObservation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		config livesync.Debounce
	}{
		{"production policy", livesync.ProjectionPolicy()},
		{"unconfigured worker", livesync.Debounce{}},
	} {
		worker := newSchedWorker(t.TempDir(), 1<<20, &schedClock{schedT0})
		worker.projDB = tc.config
		dirty := &sourceTrack{projChanged: schedT0, projDirty: schedT0}
		turn := &liveTurn{now: schedT0.Add(time.Millisecond), tr: dirty}
		if !worker.projectionDue(turn) {
			t.Fatalf("%s: change waited for a quiet period", tc.name)
		}
		// A clean source stays quiet, so the worker never spins on an idle lease.
		clean := &liveTurn{now: schedT0.Add(time.Second), tr: &sourceTrack{}}
		if worker.projectionDue(clean) {
			t.Fatalf("%s: clean source was due", tc.name)
		}
	}
}

// The calmer batching policy stays available and still honours its quiet window,
// so a deployment that wants fewer envelopes can configure it.
func TestBackgroundProjectionPolicyStillBatches(t *testing.T) {
	worker := newSchedWorker(t.TempDir(), 1<<20, &schedClock{schedT0})
	worker.projDB = livesync.NewDebounce(livesync.DefaultProjectionQuiet)
	dirty := &sourceTrack{projChanged: schedT0, projDirty: schedT0}
	if worker.projectionDue(&liveTurn{now: schedT0.Add(time.Second), tr: dirty}) {
		t.Fatal("background policy sent inside its quiet window")
	}
	if !worker.projectionDue(&liveTurn{now: schedT0.Add(6 * time.Second), tr: dirty}) {
		t.Fatal("background policy never became due")
	}
}
