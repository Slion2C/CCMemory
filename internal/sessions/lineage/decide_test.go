package lineage

import (
	"errors"
	"fmt"
	"strings"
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

func initState() State {
	rt := Runtime{DeviceID: "A"}
	run := Run{ID: "run", Runtime: rt, State: "initializing"}
	return State{ID: "lin", RepoKey: "git:repo", Runs: map[string]Run{"run": run}, Reservation: &Reservation{ID: "run", RunID: "run", Runtime: rt}, HistoryHead: EmptyHead()}
}

func TestDecideInitReserveAndConflicts(t *testing.T) {
	state := State{ID: "lin", RepoKey: "git:repo", Runs: map[string]Run{}, HistoryHead: EmptyHead()}
	rt := Runtime{DeviceID: "A"}
	q := Request{Action: "init.reserve", RunID: "run", Runtime: rt}
	in := InitInputs{Caller: Caller{Principal: "a"}, AllowRecovery: func(string) bool { return true }, Now: time.Now()}
	d, handled, err := DecideInit(state, q, in)
	if err != nil || !handled || d.State.Runs["run"].State != "initializing" || d.State.Reservation == nil {
		t.Fatalf("reserve = %+v, %v", d.State, err)
	}
	state.HistoryHead = Head{Offset: 1, Records: 1, Hash: "head"}
	if _, _, err := DecideInit(state, q, in); !errors.Is(err, ErrConflict) {
		t.Fatalf("non-empty history = %v", err)
	}
}

func TestDecideInitStopAndBindCopy(t *testing.T) {
	state := initState()
	rt := Runtime{DeviceID: "A"}
	zero := uint32(0)
	q := Request{Action: "init.stop", RunID: "run", Runtime: rt, Evidence: &Evidence{ID: "e", RunID: "run", Supervisor: "windows-job", InputClosed: true, ActiveProcesses: &zero}}
	in := InitInputs{Now: time.Now(), AllowRecovery: func(string) bool { return true }}
	d, handled, err := DecideInit(state, q, in)
	if err != nil || !handled || d.State.Runs["run"].State != "stopped" || d.State.Reservation != nil {
		t.Fatalf("stop = %+v, %v", d.State, err)
	}

	q = Request{Action: "init.bind_copy", RunID: "run", Runtime: rt}
	c := Copy{ID: "copy", DeviceID: "A", LineageID: "lin", HomeID: "home", FileInstanceID: "file", NativeKey: "native"}
	in = InitInputs{Now: time.Now(), Bound: c, BoundOK: true, Listening: []Listening{{ID: "l", DeviceID: "A", CopyID: "copy"}}}
	d, handled, err = DecideInit(state, q, in)
	if err != nil || !handled || d.State.Runs["run"].State != "starting" || d.State.Runs["run"].CopyID != "copy" || d.State.DeviceCopies["A"] != "copy" {
		t.Fatalf("bind = %+v, %v", d.State, err)
	}
	if len(d.Effects) != 1 || len(d.Effects[0].PutListening) != 1 {
		t.Fatalf("bind effects = %+v", d.Effects)
	}
	if state.Runs["run"].State != "initializing" {
		t.Fatal("bind mutated the original state")
	}
}

func runDecideFixture() (State, Request, Copy) {
	rt := Runtime{DeviceID: "A"}
	claim := Claim{LeaseID: "L", Runtime: rt, CopyID: "copy"}
	c := Copy{ID: "copy", DeviceID: "A", LineageID: "lin"}
	state := State{
		ID: "lin", Runs: map[string]Run{"run": {ID: "run", Runtime: rt, CopyID: "copy", State: "running"}},
		Lease: &Lease{Claim: claim, Mode: "observed"},
	}
	q := Request{RunID: "run", Runtime: rt, Copy: c, Claim: claim}
	return state, q, c
}

func TestDecideRunStopAndObserver(t *testing.T) {
	state, q, c := runDecideFixture()
	q.Action = "run.stop"
	d, handled, err := DecideRun(state, q, c, time.Now())
	if err != nil || !handled || d.State.Runs["run"].State != "stopping" || d.State.InputVersion != state.InputVersion+1 {
		t.Fatalf("stop = %+v, %v", d.State, err)
	}
	if state.Runs["run"].State != "running" {
		t.Fatal("stop mutated the original state")
	}

	q.Action = "observer.heartbeat"
	d, handled, err = DecideRun(state, q, c, time.Now())
	if err != nil || !handled || !d.State.Lease.ExpiresAt.After(state.Lease.ExpiresAt) {
		t.Fatalf("heartbeat = %+v, %v", d.State, err)
	}
	q.Action = "observer.release"
	d, handled, err = DecideRun(state, q, c, time.Now())
	if err != nil || !handled || d.State.Lease != nil {
		t.Fatalf("release = %+v, %v", d.State, err)
	}
}

func TestDecideRunFailAndProgress(t *testing.T) {
	rt := Runtime{DeviceID: "A"}
	state := State{ID: "lin", Runs: map[string]Run{"run": {ID: "run", Runtime: rt, State: "pending"}}}
	q := Request{RunID: "run", Runtime: rt, Failure: &StartFailure{Reason: "preparation_failed", ProcessState: "not_created", SessionAcquired: "never"}}
	q.Action = "run.fail"
	d, handled, err := DecideRun(state, q, Copy{}, time.Now())
	if err != nil || !handled || d.State.Runs["run"].State != "not_started" {
		t.Fatalf("run fail = %+v, %v", d.State, err)
	}

	state, q, c := runDecideFixture()
	q.Action = "checkpoint.progress"
	q.CheckpointID, q.Stage = "cp", "UPLOADING"
	d, handled, err = DecideRun(state, q, c, time.Now())
	if err != nil || !handled || d.State.CheckpointSync == nil || d.State.CheckpointSync.ID != "cp" {
		t.Fatalf("progress = %+v, %v", d.State, err)
	}
}

func TestDecideReserve(t *testing.T) {
	rt := Runtime{DeviceID: "A"}
	c := Copy{ID: "copy", DeviceID: "A", LineageID: "lin"}
	state := State{ID: "lin", RepoKey: "git:repo", Runs: map[string]Run{}, HistoryHead: EmptyHead()}
	q := Request{Action: "start.reserve", RunID: "run", ReservationID: "res", Runtime: rt, Copy: c, ExpectedHead: EmptyHead()}
	in := ReserveInputs{Caller: Caller{Principal: "a"}, AllowRecovery: func(string) bool { return true }, Now: time.Now()}
	d, handled, err := DecideReserve(state, q, in)
	if err != nil || !handled || d.State.Reservation == nil || d.State.Runs["run"].State != "starting" || d.State.CurrentRun != "run" {
		t.Fatalf("reserve = %+v, %v", d.State, err)
	}
	if len(state.Runs) != 0 || state.Reservation != nil {
		t.Fatal("reserve mutated the original state")
	}

	hubState := State{
		ID: "lin", RepoKey: "git:repo", HistoryHead: EmptyHead(),
		Runs: map[string]Run{"run": {ID: "run", Runtime: rt, State: "pending", Origin: "hub"}}, CurrentRun: "run",
	}
	in.Bound, in.BoundOK = c, true
	in.Listening = []Listening{{ID: "l", DeviceID: "A", CopyID: "copy"}}
	d, handled, err = DecideReserve(hubState, q, in)
	if err != nil || !handled || d.State.DeviceCopies["A"] != "copy" || len(d.Effects) != 1 {
		t.Fatalf("hub reserve = %+v, %v", d.State, err)
	}
	q.ExpectedHead = Head{Offset: 1, Records: 1, Hash: "head"}
	if _, _, err := DecideReserve(state, q, in); !errors.Is(err, ErrConflict) {
		t.Fatalf("mismatched head = %v", err)
	}
}

func TestDecideReserveAllowsHandoffTargetWithoutCheckpoint(t *testing.T) {
	rt := Runtime{DeviceID: "A"}
	c := Copy{ID: "copy", DeviceID: "A", LineageID: "lin"}
	head := Head{Offset: 10, Records: 2, Hash: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}
	state := State{
		ID: "lin", RepoKey: "git:repo", HistoryHead: head,
		Parent:       &Parent{Kind: ParentKindHandoff, LineageID: "parent", Head: head},
		Runs:         map[string]Run{"run": {ID: "run", Runtime: rt, State: "pending", Origin: "hub"}},
		CurrentRun:   "run",
		DeviceCopies: map[string]string{"A": "copy"},
	}
	q := Request{Action: "start.reserve", RunID: "run", ReservationID: "res", Runtime: rt, Copy: c, ExpectedHead: head}
	in := ReserveInputs{Caller: Caller{Principal: "a"}, AllowRecovery: func(string) bool { return true }, Now: time.Now(), Bound: c, BoundOK: true}
	d, handled, err := DecideReserve(state, q, in)
	if err != nil || !handled || d.State.Reservation == nil || d.State.Runs["run"].State != "starting" {
		t.Fatalf("handoff reserve = %+v, %v", d.State, err)
	}
}

func TestDecideReserveAllowsObservedStartAcrossStaleStopUnknown(t *testing.T) {
	rt := Runtime{DeviceID: "A", ID: "new-runtime"}
	old := Runtime{DeviceID: "A", ID: "old-runtime"}
	c := Copy{ID: "copy", DeviceID: "A", LineageID: "lin"}
	head := Head{Offset: 10, Records: 2, Hash: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}
	claim := Claim{LeaseID: "lease", Epoch: 1, Runtime: rt, CopyID: c.ID}
	state := State{
		ID: "lin", RepoKey: "git:repo", HistoryHead: head,
		Lease:        &Lease{Claim: claim, Mode: "observed", Base: head},
		DeviceCopies: map[string]string{"A": c.ID},
		Runs: map[string]Run{
			"old": {ID: "old", Runtime: old, State: "stop_unknown"},
			"run": {ID: "run", Runtime: rt, State: "pending", Origin: "hub"},
		},
		CurrentRun:  "run",
		Checkpoints: map[string]Checkpoint{"cp": {ID: "cp", Workspace: &sessions.WorkspaceCheckpoint{}}},
	}
	q := Request{Action: "start.reserve", RunID: "run", ReservationID: "res", Runtime: rt, Copy: c, ExpectedHead: head, Claim: claim, RecoveryConfirmed: true}
	in := ReserveInputs{Caller: Caller{Principal: "a", Admin: true}, AllowRecovery: func(string) bool { return true }, Now: time.Now(), Bound: c, BoundOK: true}
	d, handled, err := DecideReserve(state, q, in)
	if err != nil || !handled || d.State.Reservation == nil || d.State.Reservation.Observed == nil {
		t.Fatalf("observed reserve = %+v, %v", d.State, err)
	}
}

func TestDecideReserveRejectsBoundCopyWithoutObservationAcrossStopUnknown(t *testing.T) {
	rt := Runtime{DeviceID: "A", ID: "new-runtime"}
	old := Runtime{DeviceID: "A", ID: "old-runtime"}
	c := Copy{ID: "copy", DeviceID: "A", LineageID: "lin"}
	head := Head{Offset: 10, Records: 2, Hash: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}
	state := State{
		ID: "lin", RepoKey: "git:repo", HistoryHead: head,
		DeviceCopies: map[string]string{"A": c.ID},
		Runs: map[string]Run{
			"old": {ID: "old", Runtime: old, State: "stop_unknown"},
			"run": {ID: "run", Runtime: rt, State: "pending", Origin: "hub"},
		},
		CurrentRun:  "run",
		Checkpoints: map[string]Checkpoint{"cp": {ID: "cp", Workspace: &sessions.WorkspaceCheckpoint{}}},
	}
	q := Request{Action: "start.reserve", RunID: "run", ReservationID: "res", Runtime: rt, Copy: c, ExpectedHead: head, RecoveryConfirmed: true}
	in := ReserveInputs{Caller: Caller{Principal: "a", Admin: true}, AllowRecovery: func(string) bool { return true }, Now: time.Now(), Bound: c, BoundOK: true}
	if _, _, err := DecideReserve(state, q, in); !errors.Is(err, ErrCheckpointLag) {
		t.Fatalf("unobserved bound copy = %v, want ErrCheckpointLag", err)
	}
}

func TestWorkspaceRecoveryRequiresCoverageConfirmationAndPolicy(t *testing.T) {
	rt := Runtime{DeviceID: "B", ID: "runtime-b", Generation: 1}
	c := Copy{ID: "copy-b", DeviceID: "B", LineageID: "lin"}
	head := EmptyHead()
	head, _ = Advance(head, []string{"{}\n"})
	state := State{ID: "lin", RepoKey: "git:repo", HistoryHead: head, MaintenanceDeviceID: "A",
		Runs:                 map[string]Run{"old": {ID: "old", Runtime: Runtime{DeviceID: "A"}, State: "stop_unknown"}},
		Checkpoints:          map[string]Checkpoint{"cp": {ID: "cp", Recoverability: "partial", CoversThrough: head, Workspace: &sessions.WorkspaceCheckpoint{}}},
		RestorableCheckpoint: "cp", Restorable: true}
	for _, tc := range []struct {
		name                       string
		admin, confirm, allow, lag bool
		want                       error
	}{
		{"confirmed", true, true, true, false, nil},
		{"unconfirmed", true, false, true, false, ErrRecoveryConfirmation},
		{"not_admin", false, true, true, false, ErrRecoveryConfirmation},
		{"policy_forbidden", true, true, false, false, ErrForbidden},
		{"lagging", true, true, true, true, ErrCheckpointLag},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := state
			if tc.lag {
				s.HistoryHead, _ = Advance(head, []string{"[]\n"})
			}
			q := Request{Action: "start.reserve", RunID: "run-b", ReservationID: "reservation", Runtime: rt, Copy: c, ExpectedHead: s.HistoryHead, CheckpointID: "cp", RecoveryConfirmed: tc.confirm}
			d, _, err := DecideReserve(s, q, ReserveInputs{Caller: Caller{Admin: tc.admin}, AllowRecovery: func(string) bool { return tc.allow }, Now: time.Now(), Bound: c, BoundOK: true})
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v want %v", err, tc.want)
			}
			if err == nil && (d.State.MaintenanceDeviceID != "A" || d.State.Lease != nil || d.State.Runs["old"].State != "stop_unknown") {
				t.Fatal("reservation transferred ownership or invented stop evidence")
			}
		})
	}
}

func TestActivationRechecksHeadIncludingOpenFork(t *testing.T) {
	for _, open := range []bool{false, true} {
		t.Run(fmt.Sprintf("open_%t", open), func(t *testing.T) {
			rt := Runtime{DeviceID: "B", ID: "runtime-b", Generation: 1}
			c := Copy{ID: "copy-b", DeviceID: "B", LineageID: "lin"}
			lines := make([]string, 120)
			for i := range lines {
				lines[i] = "{}\n"
			}
			head, _ := Advance(EmptyHead(), lines)
			state := State{ID: "lin", Open: open, HistoryHead: head, MaintenanceDeviceID: "A", IssuedClaims: map[string]Claim{},
				Runs:        map[string]Run{"b": {ID: "b", Runtime: rt, CopyID: c.ID, State: "starting"}},
				Reservation: &Reservation{ID: "res", RunID: "b", Runtime: rt, CopyID: c.ID, ExpectedHead: head, CheckpointID: "cp"},
				Checkpoints: map[string]Checkpoint{"cp": {ID: "cp", Recoverability: "partial", CoversThrough: head}}, RestorableCheckpoint: "cp", Restorable: true}
			state.HistoryHead, _ = Advance(head, []string{"[]\n"})
			q := Request{Action: "lease.activate", Runtime: rt, Copy: c, RunID: "b", ReservationID: "res", SessionAcquired: "yes", ProcessHandle: "native-b"}
			if _, err := activate(&state, q, time.Now()); !errors.Is(err, ErrCheckpointLag) {
				t.Fatalf("H121/C120 activation: %v", err)
			}
			if state.HistoryHead.Records != 121 || state.Lease != nil || state.MaintenanceDeviceID != "A" {
				t.Fatal("rejection mutated history or ownership")
			}
		})
	}
}

func TestActivateHandoffTargetWithoutCheckpoint(t *testing.T) {
	rt := Runtime{DeviceID: "A"}
	c := Copy{ID: "copy", DeviceID: "A", LineageID: "lin"}
	head := Head{Offset: 10, Records: 2, Hash: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}
	state := State{
		ID: "lin", HistoryHead: head,
		Parent:       &Parent{Kind: ParentKindHandoff, LineageID: "parent", Head: head},
		Runs:         map[string]Run{"run": {ID: "run", State: "starting", Runtime: rt, CopyID: c.ID}},
		Reservation:  &Reservation{ID: "res", RunID: "run", Runtime: rt, CopyID: c.ID, ExpectedHead: head},
		DeviceCopies: map[string]string{"A": "copy"},
		IssuedClaims: map[string]Claim{},
	}
	q := Request{Action: "lease.activate", ReservationID: "res", RunID: "run", Runtime: rt, Copy: c, SessionAcquired: "yes", ProcessHandle: "handle"}
	if _, err := activate(&state, q, time.Now()); err != nil {
		t.Fatalf("handoff activate: %v", err)
	}
	if state.Lease == nil || state.Lease.RunID != "run" {
		t.Fatalf("lease = %+v", state.Lease)
	}
}

func TestReserveAndActivateRequireCheckpointWithoutLocalCopy(t *testing.T) {
	rt := Runtime{DeviceID: "A"}
	c := Copy{ID: "copy", DeviceID: "A", LineageID: "lin"}
	head := Head{Offset: 10, Records: 2, Hash: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}
	reserveState := State{
		ID: "lin", RepoKey: "git:repo", HistoryHead: head,
		Runs:       map[string]Run{"run": {ID: "run", Runtime: rt, State: "pending"}},
		CurrentRun: "run",
	}
	q := Request{Action: "start.reserve", RunID: "run", ReservationID: "res", Runtime: rt, Copy: c, ExpectedHead: head}
	in := ReserveInputs{Caller: Caller{Principal: "a"}, AllowRecovery: func(string) bool { return true }, Now: time.Now()}
	if _, _, err := DecideReserve(reserveState, q, in); !errors.Is(err, ErrCheckpointLag) {
		t.Fatalf("reserve without local copy = %v, want ErrCheckpointLag", err)
	}

	activateState := State{
		ID: "lin", HistoryHead: head,
		Runs:         map[string]Run{"run": {ID: "run", State: "starting", Runtime: rt, CopyID: c.ID}},
		Reservation:  &Reservation{ID: "res", RunID: "run", Runtime: rt, CopyID: c.ID, ExpectedHead: head},
		IssuedClaims: map[string]Claim{},
	}
	aq := Request{Action: "lease.activate", ReservationID: "res", RunID: "run", Runtime: rt, Copy: c, SessionAcquired: "yes", ProcessHandle: "handle"}
	if _, err := activate(&activateState, aq, time.Now()); !errors.Is(err, ErrCheckpointLag) {
		t.Fatalf("activate without local copy = %v, want ErrCheckpointLag", err)
	}
}

func TestDecideObserveGrantsObservedLease(t *testing.T) {
	rt := Runtime{DeviceID: "A"}
	c := Copy{ID: "copy", DeviceID: "A", LineageID: "lin"}
	state := State{ID: "lin", HistoryHead: EmptyHead(), Runs: map[string]Run{}}
	q := Request{Action: "observer.register", Runtime: rt, Copy: c, Base: EmptyHead(), LocalHead: EmptyHead(), WantLease: true}
	headAt := func(int64) (Head, error) { return EmptyHead(), nil }
	d, handled, err := DecideObserve(state, q, c, headAt, time.Now())
	if err != nil || !handled || d.Result.Content != "synced" || d.Result.Authority != "claim" || d.State.Lease == nil {
		t.Fatalf("observe = %+v, %v", d, err)
	}
	if state.Lease != nil {
		t.Fatal("observe mutated the original state")
	}
	headAt = func(int64) (Head, error) { return Head{Offset: 5, Records: 1, Hash: "deadbeef"}, nil }
	if _, _, err := DecideObserve(state, q, c, headAt, time.Now()); !errors.Is(err, ErrConflict) {
		t.Fatalf("missing base prefix = %v", err)
	}
}

func TestDecideHistoryBatch(t *testing.T) {
	rt := Runtime{DeviceID: "A"}
	claim := Claim{LeaseID: "L", Runtime: rt, CopyID: "copy"}
	c := Copy{ID: "copy", DeviceID: "A", LineageID: "lin"}
	state := State{ID: "lin", HistoryHead: EmptyHead(), Lease: &Lease{Claim: claim, Mode: "observed"}}
	line := "{\"a\":1}\n"
	head, err := Advance(EmptyHead(), []string{line})
	if err != nil {
		t.Fatal(err)
	}
	q := Request{Action: "history.batch", BatchID: "batch", Runtime: rt, Copy: c, Claim: claim, ExpectedHead: EmptyHead(), ResultingHead: head, Lines: []string{line}}
	d, handled, err := DecideHistoryBatch(state, q, c, nil, time.Now())
	if err != nil || !handled || d.State.HistoryHead != head || len(d.Effects) != 2 {
		t.Fatalf("batch = %+v, %v", d.State, err)
	}
	if d.Effects[0].Append == nil || d.Effects[1].PutReceipt == nil {
		t.Fatalf("batch effects = %+v", d.Effects)
	}

	batchHash := q
	batchHash.RequestID, batchHash.RequestHash = "", ""
	digest := HashRequest(batchHash)
	existing := &Receipt{Hash: digest, Result: Result{Content: "synced"}}
	d, handled, err = DecideHistoryBatch(state, q, c, existing, time.Now())
	if err != nil || !handled || len(d.Effects) != 0 || d.Result.Content != "synced" {
		t.Fatalf("replay = %+v, %v", d, err)
	}
	existing.Hash = "other"
	if _, _, err := DecideHistoryBatch(state, q, c, existing, time.Now()); !errors.Is(err, ErrConflict) {
		t.Fatalf("receipt mismatch = %v", err)
	}
}

func TestDecideStopEvidence(t *testing.T) {
	rt := Runtime{DeviceID: "A"}
	claim := Claim{LeaseID: "L", Runtime: rt, CopyID: "copy"}
	c := Copy{ID: "copy", DeviceID: "A", LineageID: "lin"}
	zero := uint32(0)
	state := State{
		ID: "lin", HistoryHead: EmptyHead(), Lease: &Lease{Claim: claim, RunID: "run", Mode: "managed"},
		Runs: map[string]Run{"run": {ID: "run", Runtime: rt, CopyID: c.ID, State: "running"}},
	}
	q := Request{Action: "stop.evidence", RunID: "run", Runtime: rt, Copy: c, Claim: claim, Evidence: &Evidence{ID: "e", RunID: "run", Supervisor: "windows-job", InputClosed: true, ActiveProcesses: &zero, FinalHistory: EmptyHead()}}
	d, handled, err := DecideStop(state, q)
	if err != nil || !handled || d.State.Lease == nil || d.State.Lease.Mode != "observed" || d.State.Lease.RunID != "" || d.State.Lease.Claim != claim || d.State.MaintenanceDeviceID != "A" || d.State.Runs["run"].State != "stopped" || d.Result.Archived {
		t.Fatalf("stop = %+v, %v", d, err)
	}
	if state.Lease == nil || state.Runs["run"].State != "running" {
		t.Fatal("stop mutated the original state")
	}

	q.Action = "archive.stale"
	q.Evidence.ActiveProcesses = &zero
	if _, _, err := DecideStop(state, q); !errors.Is(err, ErrConflict) {
		t.Fatalf("archive on active run = %v", err)
	}
	q.Action = "stop.evidence"
	q.Evidence.Supervisor = "user"
	if _, _, err := DecideStop(state, q); !errors.Is(err, ErrConflict) {
		t.Fatalf("invalid supervisor = %v", err)
	}
}

func TestDecideCheckpointPut(t *testing.T) {
	rt := Runtime{DeviceID: "A"}
	claim := Claim{LeaseID: "L", Epoch: 1, Runtime: rt, CopyID: "copy"}
	c := Copy{ID: "copy", DeviceID: "A", LineageID: "lin"}
	hash := strings.Repeat("a", 64)
	state := State{
		ID: "lin", HistoryHead: EmptyHead(), Epoch: 1,
		Lease: &Lease{Claim: claim, Mode: "managed"}, Runs: map[string]Run{},
		Checkpoints: map[string]Checkpoint{}, IssuedClaims: map[string]Claim{"L": claim},
	}
	cp := &Checkpoint{ID: "cp", Manifest: hash, Claim: claim, CoversThrough: EmptyHead(), Recoverability: "partial", CaptureMode: "live", NativeCut: NativeCut{Hash: hash, AdapterVersion: "v1"}}
	q := Request{Action: "checkpoint.put", Runtime: rt, Claim: claim, Checkpoint: cp}
	headAt := func(int64) (Head, error) { return EmptyHead(), nil }
	d, handled, err := DecideCheckpointPut(state, q, c, headAt, time.Now())
	if err != nil || !handled || d.State.Checkpoints["cp"].ID != "cp" || len(d.Effects) != 2 {
		t.Fatalf("checkpoint = %+v, %v", d.State, err)
	}
	if d.Effects[0].Verify == nil || d.Effects[1].Pin == nil {
		t.Fatalf("checkpoint effects = %+v", d.Effects)
	}
	if _, ok := state.Checkpoints["cp"]; ok {
		t.Fatal("checkpoint decision mutated the original state")
	}
	q.Checkpoint = &Checkpoint{ID: "cp"}
	if _, _, err := DecideCheckpointPut(state, q, c, headAt, time.Now()); !errors.Is(err, ErrConflict) {
		t.Fatalf("invalid checkpoint = %v", err)
	}
}
