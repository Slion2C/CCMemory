package runnerengine

import (
	"testing"

	"agentrepo/internal/live"
	"agentrepo/internal/sessions/lineage"
)

func TestProjectionPendingReplayIsImmediatelyReadyAfterRestart(t *testing.T) {
	clock := &schedClock{schedT0}
	worker := newSchedWorker(t.TempDir(), 1<<20, clock)
	worker.projDB = livesync.NewDebounce(livesync.DefaultProjectionQuiet)
	worker.SetProjectionEnabled(true)
	turn := &liveTurn{s: lineage.State{ID: "A"}, now: schedT0, tr: &sourceTrack{proj: changeTracking{changed: schedT0, dirty: schedT0}}}
	if worker.projectionBacklog(turn) {
		t.Fatal("brand new source bypassed quiet interval")
	}
	if _, err := (livesync.ProjectionStore{Dir: worker.dir}).SavePending(livesync.ProjectionBatch{SourceKey: "A"}); err != nil {
		t.Fatal(err)
	}
	restarted := newSchedWorker(worker.dir, worker.budgetMax, clock)
	restarted.projDB = worker.projDB
	restarted.SetProjectionEnabled(true)
	if !restarted.projectionBacklog(turn) {
		t.Fatal("durable projection waited for a new debounce after restart")
	}
}
