package lineage

// DecideWorkspace handles workspace and worktree reports that only mutate one
// Run. It returns a new State and never touches the store. handled is false for
// actions that still need the transactional transition path.
//
// The State's Runs map is copied before mutation, so a rejected or partially
// applied decision cannot alter the caller's aggregate.
func DecideWorkspace(state State, q Request) (State, bool, error) {
	switch q.Action {
	case "workspace.aborted":
		next, run, ok := cloneRun(state, q.RunID)
		if !ok || run.Runtime.DeviceID != q.Runtime.DeviceID || run.AbortIntegration != "pending" || (q.Stage != "done" && q.Stage != "failed") {
			return State{}, true, ErrConflict
		}
		run.AbortIntegration = q.Stage
		run.AbortMessage = q.Detail
		next.Runs[q.RunID] = run
		return next, true, nil
	case "workspace.integration":
		next, run, ok := cloneRun(state, q.RunID)
		if !ok || run.Runtime != q.Runtime || run.State != "pending" || q.Integration == nil {
			return State{}, true, ErrConflict
		}
		if len(q.Integration.Message) > 8192 || len(q.Integration.Conflicts) > 10000 {
			return State{}, true, ErrConflict
		}
		run.Integration = q.Integration
		next.Runs[q.RunID] = run
		return next, true, nil
	case "worktree.report":
		next, run, ok := cloneRun(state, q.RunID)
		w := q.Worktree
		if !ok || run.Runtime.DeviceID != q.Runtime.DeviceID || w == nil || len(w.RepositoryPath) > 4096 || len(w.Path) > 4096 || w.Path == "" {
			return State{}, true, ErrConflict
		}
		if run.Worktree == nil {
			if run.State != "pending" || w.Status != "restored" || state.Checkpoints[w.CheckpointID].Workspace == nil {
				return State{}, true, ErrConflict
			}
		} else {
			if run.Worktree.Bound != w.Bound || run.Worktree.RepositoryPath != w.RepositoryPath || run.Worktree.Path != w.Path || run.Worktree.CheckpointID != w.CheckpointID {
				return State{}, true, ErrConflict
			}
			switch w.Status {
			case "restored":
				if run.State != "pending" {
					return State{}, true, ErrConflict
				}
			case "clean", "modified", "blocked", "removed":
			default:
				return State{}, true, ErrConflict
			}
			pendingCleanup := run.Worktree.Status == "cleanup_requested" || run.Worktree.Status == "discard_requested"
			if run.Worktree.Status == "removed" || (w.Status == "removed" && !pendingCleanup) || (pendingCleanup && w.Status != "blocked" && w.Status != "removed") {
				return State{}, true, ErrConflict
			}
		}
		run.Worktree = w
		next.Runs[q.RunID] = run
		return next, true, nil
	}
	return State{}, false, nil
}

func cloneRun(state State, id string) (State, Run, bool) {
	run, ok := state.Runs[id]
	if !ok {
		return state, Run{}, false
	}
	runs := make(map[string]Run, len(state.Runs))
	for k, v := range state.Runs {
		runs[k] = v
	}
	state.Runs = runs
	return state, run, true
}
