package runnerengine

import (
	"testing"
	"time"

	"agentrepo/internal/sessions/lineage"
)

// A managed Agent means a reader is watching that conversation, so its
// projection uses the short quiet period; an observation-only lease keeps the
// background policy even if a page happens to be open.
func TestProjectionDebounceFollowsManagedActivity(t *testing.T) {
	clock := &schedClock{schedT0}
	worker := newSchedWorker(t.TempDir(), 1<<20, clock)
	dirty := &sourceTrack{projChanged: schedT0, projDirty: schedT0}

	active := &liveTurn{now: schedT0.Add(1500 * time.Millisecond), tr: dirty, active: true}
	if !worker.projectionDue(active) {
		t.Fatal("active run waited for the background quiet period")
	}

	observed := &liveTurn{now: schedT0.Add(1500 * time.Millisecond), tr: dirty}
	if worker.projectionDue(observed) {
		t.Fatal("observation-only lease used the active window")
	}
	// After the background quiet period it is due, so the calmer policy still
	// uploads rather than dropping the change.
	observed.now = schedT0.Add(6 * time.Second)
	if !worker.projectionDue(observed) {
		t.Fatal("observed lease never became due")
	}
}

// A running or initializing run owns a live process; anything else is
// observation only.
func TestManagedActiveFollowsCurrentRunState(t *testing.T) {
	for _, tc := range []struct {
		state string
		want  bool
	}{{"running", true}, {"initializing", true}, {"pending", false}, {"stopped", false}, {"", false}} {
		state := lineage.State{CurrentRun: "run", Runs: map[string]lineage.Run{"run": {ID: "run", State: tc.state}}}
		if got := managedActive(state); got != tc.want {
			t.Fatalf("state %q active = %v, want %v", tc.state, got, tc.want)
		}
	}
	if managedActive(lineage.State{}) {
		t.Fatal("a lineage without a current run is not active")
	}
}
