package lineage

import (
	"context"
	"crypto/sha256"
	"fmt"
	"time"
)

// WorkspaceBlobKind gives each upload its own ownership row even if two
// checkpoints refer to the same CAS digest.
func WorkspaceBlobKind(id string) string {
	return fmt.Sprintf("workspace-%x", sha256.Sum256([]byte(id)))[:64]
}

// RetryWorkspaceStart reuses only a preparation attempt proven to have created no process.
func (s *Service) RetryWorkspaceStart(ctx context.Context, caller Caller, id, runID string) error {
	if !caller.Admin {
		return ErrForbidden
	}
	return s.store.ProtocolTransaction(ctx, func(tx Transaction) error {
		st, err := tx.State(id)
		if err != nil {
			return err
		}
		r := st.Runs[runID]
		if st.CurrentRun != runID || r.State != "not_started" || r.Failure == nil || r.Failure.ProcessState != "not_created" || r.Failure.Reason != "preparation_failed" || live(st) || st.Reservation != nil || r.RestoreCheckpointID == "" || CheckRestoreCheckpoint(&st, r.RestoreCheckpointID) != nil {
			return ErrConflict
		}
		for _, other := range st.Runs {
			if other.State == "stop_unknown" {
				return ErrConflict
			}
		}
		if r.Worktree != nil && r.Worktree.Status != "restored" && r.Worktree.Status != "clean" && r.Worktree.Status != "modified" {
			return ErrConflict
		}
		rt, err := tx.Runtime(r.Runtime.DeviceID)
		if err != nil {
			return err
		}
		r.Runtime = rt
		r.State = "pending"
		r.Failure = nil
		r.PreparationAttempt++
		st.Runs[runID] = r
		return tx.PutState(st)
	})
}

func (s *Service) RequestWorktreeCleanup(ctx context.Context, caller Caller, id, runID string, discard bool) error {
	if !caller.Admin {
		return ErrForbidden
	}
	return s.store.ProtocolTransaction(ctx, func(tx Transaction) error {
		st, err := tx.State(id)
		if err != nil {
			return err
		}
		r := st.Runs[runID]
		if r.Worktree == nil || r.Worktree.Bound || r.Worktree.Status == "removed" || (r.State != "stopped" && r.State != "not_started" && r.State != "failed") {
			return ErrConflict
		}
		states, err := tx.States()
		if err != nil {
			return err
		}
		for _, bound := range states {
			if bound.DeviceWorkspaces[r.Runtime.DeviceID] == r.Worktree.Path {
				return ErrConflict
			}
		}
		catalog, err := tx.WorkspaceCatalog()
		if err != nil {
			return err
		}
		for _, w := range catalog.Workspaces {
			if w.DeviceID == r.Runtime.DeviceID && pathKey(w.Path) == pathKey(r.Worktree.Path) {
				return ErrConflict
			}
		}
		if discard && r.Worktree.Status != "blocked" {
			return ErrConflict
		}
		r.Worktree.Status = "cleanup_requested"
		if discard {
			r.Worktree.DiscardUntil = s.now().Add(15 * time.Second)
			r.Worktree.Status = "discard_requested"
		}
		st.Runs[runID] = r
		return tx.PutState(st)
	})
}

func (s *Service) DiscardWorkspace(ctx context.Context, caller Caller, id, cpID string) error {
	if !caller.Admin {
		return ErrForbidden
	}
	return s.store.ProtocolTransaction(ctx, func(tx Transaction) error {
		st, err := tx.State(id)
		if err != nil {
			return err
		}
		cp, ok := st.Checkpoints[cpID]
		if !ok || cp.Workspace == nil || cp.Workspace.SourceLineage != id {
			return ErrConflict
		}
		if cp.Recoverability == "deleting" {
			return nil
		}
		if !CanAttemptRestore(cp) || st.RestorableCheckpoint == cpID || st.RecoverableCheckpoint == cpID || st.CanRecover(cp) || live(st) || st.Reservation != nil {
			return ErrConflict
		}
		for _, r := range st.Runs {
			if r.Worktree != nil && r.Worktree.Status != "removed" && r.Worktree.CheckpointID == cpID {
				return ErrConflict
			}
			if r.State == "pending" || r.State == "stop_unknown" || r.Evidence != nil && r.Evidence.CheckpointID == cpID {
				return ErrConflict
			}
		}
		states, err := tx.States()
		if err != nil {
			return err
		}
		for _, other := range states {
			if other.ID != st.ID {
				if _, exists := other.Checkpoints[cpID]; exists {
					return ErrConflict
				}
			}
		}
		cp.Recoverability = "deleting"
		st.Checkpoints[cpID] = cp
		return tx.PutState(st)
	})
}
