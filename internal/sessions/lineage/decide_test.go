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

func TestDecideCheckpointDiscarded(t *testing.T) {
	rt := Runtime{DeviceID: "A"}
	cp := Checkpoint{ID: "cp", Workspace: &sessions.WorkspaceCheckpoint{}, Recoverability: "deleting", Claim: Claim{Runtime: rt}}
	state := State{Checkpoints: map[string]Checkpoint{"cp": cp}}
	q := Request{Action: "checkpoint.discarded", CheckpointID: "cp", Runtime: rt}
	d, handled, err := DecideCheckpoint(state, q)
	if err != nil || !handled {
		t.Fatalf("discard = handled %v, err %v", handled, err)
	}
	if _, ok := d.State.Checkpoints["cp"]; ok {
		t.Fatal("discarded checkpoint stayed in the next state")
	}
	if _, ok := state.Checkpoints["cp"]; !ok {
		t.Fatal("discard mutated the original state")
	}
	if len(d.Effects) != 1 || d.Effects[0].Unpin == nil || d.Effects[0].Unpin.Checkpoint.ID != "cp" {
		t.Fatalf("discard effects = %+v", d.Effects)
	}

	q.Runtime = Runtime{DeviceID: "B"}
	if _, _, err := DecideCheckpoint(state, q); !errors.Is(err, ErrConflict) {
		t.Fatalf("foreign device = %v", err)
	}
	state.Checkpoints["cp"] = Checkpoint{ID: "cp", Workspace: &sessions.WorkspaceCheckpoint{}, Recoverability: "partial", Claim: Claim{Runtime: rt}}
	q.Runtime = rt
	if _, _, err := DecideCheckpoint(state, q); !errors.Is(err, ErrConflict) {
		t.Fatalf("non-deleting checkpoint = %v", err)
	}
}

func TestDecideCheckpointAudit(t *testing.T) {
	cp := Checkpoint{ID: "cp", Workspace: &sessions.WorkspaceCheckpoint{}, Recoverability: "git_pending", Claim: Claim{Runtime: Runtime{DeviceID: "A"}}}
	state := State{Checkpoints: map[string]Checkpoint{"cp": cp}}
	q := Request{Action: "checkpoint.audit", CheckpointID: "cp", Stage: "verified", Runtime: Runtime{DeviceID: "A"}}
	d, handled, err := DecideCheckpoint(state, q)
	if err != nil || !handled {
		t.Fatalf("audit = handled %v, err %v", handled, err)
	}
	if d.State.Checkpoints["cp"].Recoverability != "partial" {
		t.Fatalf("audit recoverability = %q", d.State.Checkpoints["cp"].Recoverability)
	}
	if len(d.Effects) != 1 || d.Effects[0].Audit == nil || d.Effects[0].Audit.Checkpoint.ID != "cp" {
		t.Fatalf("audit effects = %+v", d.Effects)
	}
	if state.Checkpoints["cp"].Recoverability != "git_pending" {
		t.Fatal("audit mutated the original state")
	}

	q.Stage = "git_unavailable"
	d, _, err = DecideCheckpoint(state, q)
	if err != nil || d.State.Checkpoints["cp"].Recoverability != "git_unavailable" || len(d.Effects) != 0 {
		t.Fatalf("git unavailable = %+v, %v", d, err)
	}
	q.Stage = "other"
	if _, _, err := DecideCheckpoint(state, q); !errors.Is(err, ErrConflict) {
		t.Fatalf("invalid audit stage = %v", err)
	}
}
