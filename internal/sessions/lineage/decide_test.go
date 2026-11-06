package lineage

import (
	"errors"
	"testing"

	"agentrepo/internal/sessions"
)

func decideFixture() (State, Request) {
	rt := Runtime{DeviceID: "A", ID: "rt"}
	run := Run{ID: "run", Runtime: rt, State: "pending", AbortIntegration: "pending"}
	return State{
		Runs:        map[string]Run{"run": run},
		Checkpoints: map[string]Checkpoint{"cp": {ID: "cp", Workspace: &sessions.WorkspaceCheckpoint{}}},
	}, Request{RunID: "run", Runtime: rt}
}

func TestDecideWorkspaceAbortedMutatesCopyOnly(t *testing.T) {
	state, q := decideFixture()
	q.Action, q.Stage, q.Detail = "workspace.aborted", "done", "cleaned"
	next, handled, err := DecideWorkspace(state, q)
	if err != nil || !handled {
		t.Fatalf("aborted = handled %v, err %v", handled, err)
	}
	if next.Runs["run"].AbortIntegration != "done" || next.Runs["run"].AbortMessage != "cleaned" {
		t.Fatalf("aborted run = %+v", next.Runs["run"])
	}
	if state.Runs["run"].AbortIntegration != "pending" {
		t.Fatal("rejected decision mutated the original state")
	}

	q.Stage = "unknown"
	if _, handled, err := DecideWorkspace(state, q); !handled || !errors.Is(err, ErrConflict) {
		t.Fatalf("invalid stage = handled %v, err %v", handled, err)
	}
	q.Stage = "done"
	q.Runtime = Runtime{DeviceID: "B"}
	if _, _, err := DecideWorkspace(state, q); !errors.Is(err, ErrConflict) {
		t.Fatalf("foreign device = %v", err)
	}
}

func TestDecideWorkspaceIntegration(t *testing.T) {
	state, q := decideFixture()
	q.Action = "workspace.integration"
	q.Integration = &sessions.CodeIntegration{Status: "conflict", Message: "merge", Conflicts: []string{"a"}}
	next, handled, err := DecideWorkspace(state, q)
	if err != nil || !handled || next.Runs["run"].Integration == nil {
		t.Fatalf("integration = handled %v, err %v, run %+v", handled, err, next.Runs["run"])
	}
	q.Integration = &sessions.CodeIntegration{Message: string(make([]byte, 8193))}
	if _, _, err := DecideWorkspace(state, q); !errors.Is(err, ErrConflict) {
		t.Fatalf("oversized integration = %v", err)
	}
}

func TestDecideWorktreeReport(t *testing.T) {
	state, q := decideFixture()
	q.Action = "worktree.report"
	q.Worktree = &RunWorktree{Path: "wt", CheckpointID: "cp", Status: "restored"}
	next, handled, err := DecideWorkspace(state, q)
	if err != nil || !handled || next.Runs["run"].Worktree == nil {
		t.Fatalf("worktree = handled %v, err %v", handled, err)
	}
	if state.Runs["run"].Worktree != nil {
		t.Fatal("worktree decision mutated the original state")
	}

	state2 := next
	q.Worktree = &RunWorktree{Path: "other", CheckpointID: "cp", Status: "clean"}
	if _, _, err := DecideWorkspace(state2, q); !errors.Is(err, ErrConflict) {
		t.Fatalf("changed path = %v", err)
	}
	q.Worktree = &RunWorktree{Path: "wt", CheckpointID: "cp", Status: "clean"}
	if _, handled, err := DecideWorkspace(state2, q); err != nil || !handled {
		t.Fatalf("clean report = handled %v, err %v", handled, err)
	}
}

func TestDecideWorkspaceUnhandled(t *testing.T) {
	state, q := decideFixture()
	q.Action = "workspace.bind"
	if _, handled, err := DecideWorkspace(state, q); handled || err != nil {
		t.Fatalf("bind must remain in transition: handled %v, err %v", handled, err)
	}
}
