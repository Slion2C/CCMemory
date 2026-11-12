package app

import (
	"errors"
	"testing"
	"time"

	"agentrepo/internal/sessions/lineage"
)

// A remote-control refusal is transient: the worker must keep its pending work,
// stay quiet for the channel, and stop preparing uploads until the window passes.
func TestRemoteControlRefusalPausesWithoutDroppingWork(t *testing.T) {
	l := &liveSync{}
	now := time.Unix(1_700_000_000, 0)
	turn := &liveTurn{now: now, tr: &sourceTrack{}}

	got := l.noteRemoteControl(turn, lineage.ErrRemoteControl)
	if !errors.Is(got, errUnitYield) {
		t.Fatalf("refusal surfaced as %v, want a quiet unit yield", got)
	}
	if !turn.remotePaused() {
		t.Fatal("the lineage was not paused after the refusal")
	}
	if !turn.tr.remotePauseUntil.Equal(now.Add(remoteControlPause)) {
		t.Fatalf("pause until %v, want %v", turn.tr.remotePauseUntil, now.Add(remoteControlPause))
	}

	// Other errors keep their normal meaning.
	if l.noteRemoteControl(turn, lineage.ErrFenced) != lineage.ErrFenced {
		t.Fatal("an unrelated error was reclassified")
	}
	if l.noteRemoteControl(turn, nil) != nil {
		t.Fatal("a successful pass became an error")
	}

	// The window expires and uploads become eligible again.
	later := &liveTurn{now: now.Add(remoteControlPause + time.Second), tr: turn.tr}
	if later.remotePaused() {
		t.Fatal("the pause outlived its window")
	}
}

// While paused, no channel reports a backlog, so the worker stops preparing
// payloads the Hub would refuse. Nothing is deleted: the tasks stay on disk.
func TestRemoteControlPauseClearsEveryBacklog(t *testing.T) {
	l := &liveSync{dir: t.TempDir()}
	now := time.Unix(1_700_000_000, 0)
	track := &sourceTrack{remotePauseUntil: now.Add(time.Minute)}
	turn := &liveTurn{now: now, tr: track, s: lineage.State{ID: "lineage-1"}}
	if l.canonicalBacklog(turn) || l.deltaBacklog(turn) || l.projectionBacklog(turn) {
		t.Fatal("a paused lineage still reported upload work")
	}
	// The pause is a live fact only; the pending state itself is untouched.
	later := &liveTurn{now: now.Add(2 * time.Minute), tr: track, s: lineage.State{ID: "lineage-1"}}
	if later.remotePaused() {
		t.Fatal("the pause did not expire")
	}
}
