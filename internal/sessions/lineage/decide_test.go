package lineage

import (
	"errors"
	"testing"
	"time"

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

func TestDecideWorkspaceBind(t *testing.T) {
	rt := Runtime{DeviceID: "A"}
	state := State{
		ProjectID: "p",
		Runs: map[string]Run{"run": {
			ID: "run", Runtime: rt, State: "pending", Origin: "hub", WorkspaceMode: "default",
		}},
	}
	catalog := WorkspaceCatalog{Projects: map[string]Project{"p": {ID: "p"}}, Workspaces: map[string]ProjectWorkspace{}}
	q := Request{Action: "workspace.bind", RunID: "run", Runtime: rt, WorkspacePath: `C:\work`}
	d, handled, err := DecideWorkspaceBind(state, q, catalog, time.Now())
	if err != nil || !handled {
		t.Fatalf("bind = handled %v, err %v", handled, err)
	}
	if d.State.DeviceWorkspaces["A"] != `C:\work` || d.State.Runs["run"].WorkspaceID == "" {
		t.Fatalf("bind state = %+v", d.State)
	}
	if len(d.Effects) != 1 || d.Effects[0].PutCatalog == nil {
		t.Fatalf("bind effects = %+v", d.Effects)
	}
	if _, ok := state.DeviceWorkspaces["A"]; ok {
		t.Fatal("bind mutated the original device workspace map")
	}

	q.Runtime = Runtime{DeviceID: "B"}
	if _, _, err := DecideWorkspaceBind(state, q, catalog, time.Now()); !errors.Is(err, ErrConflict) {
		t.Fatalf("foreign runtime = %v", err)
	}
}

func TestDecideLineageCreate(t *testing.T) {
	state := State{ID: "lin", RepoKey: "git:repo"}
	q := Request{Action: "lineage.create", RepoKey: "git:repo"}
	next, handled, err := DecideLineageCreate(state, q)
	if err != nil || !handled || next.ID != "lin" {
		t.Fatalf("create = handled %v, err %v", handled, err)
	}
	q.RepoKey = "git:other"
	if _, _, err := DecideLineageCreate(state, q); !errors.Is(err, ErrConflict) {
		t.Fatalf("mismatched repo = %v", err)
	}
}

func TestDecideCopyRegister(t *testing.T) {
	rt := Runtime{DeviceID: "A"}
	state := State{ID: "lin"}
	c := Copy{ID: "copy", DeviceID: "A", LineageID: "lin", HomeID: "home", FileInstanceID: "file", NativeKey: "native"}
	q := Request{Action: "copy.register", Runtime: rt, Copy: c}
	d, handled, err := DecideCopyRegister(state, q, Copy{}, false)
	if err != nil || !handled || len(d.Effects) != 1 || d.Effects[0].PutCopy == nil {
		t.Fatalf("register = handled %v, err %v, effects %+v", handled, err, d.Effects)
	}
	if d.Effects[0].PutCopy.Copy != c {
		t.Fatalf("registered copy = %+v", d.Effects[0].PutCopy.Copy)
	}
	if _, _, err := DecideCopyRegister(state, q, c, true); err != nil {
		t.Fatalf("identical existing copy = %v", err)
	}
	other := c
	other.HomeID = "other-home"
	if _, _, err := DecideCopyRegister(state, q, other, true); !errors.Is(err, ErrConflict) {
		t.Fatalf("conflicting existing copy = %v", err)
	}
	legacy := Copy{DeviceID: "A", LineageID: "lin", NativeKey: "native"}
	if _, _, err := DecideCopyRegister(state, q, legacy, true); err != nil {
		t.Fatalf("legacy empty copy = %v", err)
	}
	q.Copy.LineageID = "other"
	if _, _, err := DecideCopyRegister(state, q, Copy{}, false); !errors.Is(err, ErrConflict) {
		t.Fatalf("foreign lineage = %v", err)
	}
}
