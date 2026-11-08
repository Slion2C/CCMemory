package lineage

import (
	"context"
	"sort"
	"time"
)

// CheckpointBranch is a parked divergent upload stream, not a runnable session.
// Promotion keeps the stream and physical copy identities; discard fences them.
type CheckpointBranch struct {
	Status    string    `json:"status"`
	DeviceID  string    `json:"deviceId"`
	CreatedAt time.Time `json:"createdAt"`
}

type CheckpointBranchView struct {
	ID string `json:"id"`
	CheckpointBranch
	Head       Head               `json:"head"`
	Base       Head               `json:"base"`
	Checkpoint *Checkpoint        `json:"checkpoint,omitempty"`
	Progress   *CheckpointRequest `json:"progress,omitempty"`
}

func (s State) HiddenBranch() bool    { return s.Branch != nil && s.Branch.Status != "promoted" }
func (s State) DiscardedBranch() bool { return s.Branch != nil && s.Branch.Status == "discarded" }

func branchViews(states []State, parent string, now time.Time) []CheckpointBranchView {
	var out []CheckpointBranchView
	for _, st := range states {
		if st.Branch == nil || st.Branch.Status != "pending" || !st.Parent.IsFork() || st.Parent.LineageID != parent {
			continue
		}
		v := CheckpointBranchView{ID: st.ID, CheckpointBranch: *st.Branch, Head: st.HistoryHead, Base: st.Parent.Head, Progress: st.CheckpointRequest}
		if v.Progress == nil {
			v.Progress = st.CheckpointSync
		}
		if v.Progress != nil && !now.Before(v.Progress.CreatedAt.Add(checkpointRequestDuration)) {
			v.Progress = nil
		}
		for _, cp := range st.Checkpoints {
			if cp.Archived {
				continue
			}
			if v.Checkpoint == nil || cp.SavedAt.After(v.Checkpoint.SavedAt) || (cp.SavedAt.Equal(v.Checkpoint.SavedAt) && cp.ID < v.Checkpoint.ID) {
				saved := cp
				v.Checkpoint = &saved
			}
		}
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].ID < out[j].ID
		}
		return out[i].CreatedAt.After(out[j].CreatedAt)
	})
	return out
}

// ResolveBranch is an administrator decision scoped to the original session.
// A repeated identical decision is harmless; the opposite decision is refused.
func (s *Service) ResolveBranch(ctx context.Context, caller Caller, parent, id, action string) error {
	if !caller.Admin {
		return ErrForbidden
	}
	if action != "promote" && action != "discard" && action != "checkpoint" {
		return ErrConflict
	}
	return s.store.ProtocolTransaction(ctx, func(tx Transaction) error {
		original, err := tx.State(parent)
		if err != nil {
			return err
		}
		st, err := tx.State(id)
		if err != nil {
			return err
		}
		if !visible(caller, original.RepoKey) || !visible(caller, st.RepoKey) {
			return ErrForbidden
		}
		if st.Branch == nil || !st.Parent.IsFork() || st.Parent.LineageID != parent {
			return ErrConflict
		}
		if action == "promote" && st.Branch.Status == "promoted" || action == "discard" && st.DiscardedBranch() {
			return nil
		}
		if st.Branch.Status != "pending" || live(st) || st.Reservation != nil {
			return ErrConflict
		}
		now := s.now().UTC()
		switch action {
		case "checkpoint":
			if old := st.CheckpointRequest; old != nil && old.Stage != "FAILED" && now.Before(old.CreatedAt.Add(checkpointRequestDuration)) {
				return nil
			}
			st.CheckpointRequest = &CheckpointRequest{ID: newID(), DeviceID: st.Branch.DeviceID, CreatedAt: now}
		case "promote":
			st.Branch.Status = "promoted"
		case "discard":
			rows, err := tx.Listening("")
			if err != nil {
				return err
			}
			copies, err := tx.Copies()
			if err != nil {
				return err
			}
			// Delete Hub history and CAS pins, retaining a small fenced tombstone
			// and unselected bindings so discovery cannot reimport the same file.
			if err = tx.DeleteState(st.ID); err != nil {
				return err
			}
			st.Branch.Status = "discarded"
			st.HistoryHead = EmptyHead()
			st.Lease, st.Reservation, st.CheckpointRequest, st.CheckpointSync = nil, nil, nil, nil
			st.IssuedClaims, st.Checkpoints = map[string]Claim{}, map[string]Checkpoint{}
			st.Recoverable, st.RecoverableCheckpoint, st.Open = false, "", false
			if err = tx.PutState(st); err != nil {
				return err
			}
			for _, c := range copies {
				if c.LineageID == st.ID {
					if err = tx.PutCopy(c); err != nil {
						return err
					}
				}
			}
			for _, row := range rows {
				if row.LineageID == st.ID {
					row.Selected = false
					if err = tx.PutListening(row); err != nil {
						return err
					}
				}
			}
		}
		st.UpdatedAt = now
		return tx.PutState(st)
	})
}
