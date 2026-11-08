package lineage

import (
	"context"
	"errors"
	"time"
)

// HandoffTitleSuffix marks the new lineage as the target side of a Claude to
// Codex handoff. The source title is kept so the relationship reads naturally.
const HandoffTitleSuffix = "（Claude → Codex）"

// HandoffTargetBinding is the target device's proof of one created native
// session. Lines are redacted platform history records starting at the genesis
// head; the first record contains the injected user message.
type HandoffTargetBinding struct {
	TargetLineageID string
	SourceLineageID string
	CopyID          string
	DeviceID        string
	HomeID          string
	FileInstanceID  string
	NativeKey       string
	ThreadID        string
	CWD             string
	NativePath      string
	Lines           []string
}

// DecideHandoffTarget builds the empty target lineage at the administrator's
// confirmation. It has no checkpoint, no run and no history yet; binding later
// opens it. expectedSourceHead must equal the source's current chain hash.
func DecideHandoffTarget(source State, targetID, expectedSourceHead string, now time.Time) (State, error) {
	if !productID(targetID) || targetID == source.ID {
		return State{}, ErrConflict
	}
	if source.HiddenBranch() {
		return State{}, ErrConflict
	}
	if !ValidHash(expectedSourceHead) || !source.HistoryHead.Valid() ||
		source.HistoryHead.Hash != expectedSourceHead {
		return State{}, ErrConflict
	}
	title, _ := sessionMetadata(source)
	target := State{
		ID:               targetID,
		RepoKey:          source.RepoKey,
		Title:            title + HandoffTitleSuffix,
		Agent:            "codex",
		UpdatedAt:        now,
		HistoryHead:      EmptyHead(),
		Runs:             map[string]Run{},
		Checkpoints:      map[string]Checkpoint{},
		IssuedClaims:     map[string]Claim{},
		ProjectID:        source.ProjectID,
		Parent:           &Parent{Kind: ParentKindHandoff, LineageID: source.ID, CheckpointID: "", Head: source.HistoryHead},
		Open:             false,
		DeviceCopies:     map[string]string{},
		DeviceWorkspaces: map[string]string{},
	}
	return target, nil
}

// CreateHandoffTarget creates or returns the target lineage for a confirmed
// handoff. A repeated confirm with the same source head is idempotent; a moved
// source head is refused because the summary would no longer describe it.
func (s *Service) CreateHandoffTarget(ctx context.Context, caller Caller, sourceID, targetID, expectedSourceHead string) (State, error) {
	if !caller.Admin {
		return State{}, ErrForbidden
	}
	var out State
	err := s.store.ProtocolTransaction(ctx, func(tx Transaction) error {
		source, err := tx.State(sourceID)
		if err != nil {
			return err
		}
		if !visible(caller, source.RepoKey) {
			return ErrForbidden
		}
		existing, err := tx.State(targetID)
		if err == nil {
			if err := validateHandoffParent(source, existing); err != nil {
				return err
			}
			if existing.Parent.Head.Hash != expectedSourceHead {
				return ErrConflict
			}
			out = existing
			return nil
		}
		if !errors.Is(err, ErrMissing) {
			return err
		}
		target, err := DecideHandoffTarget(source, targetID, expectedSourceHead, s.now().UTC())
		if err != nil {
			return err
		}
		if err := tx.PutState(target); err != nil {
			return err
		}
		out = target
		return nil
	})
	return out, err
}

// validateHandoffParent proves an existing target still names the same source
// cut. It is used by both create and bind idempotency.
func validateHandoffParent(source, target State) error {
	if target.Parent == nil || target.Parent.Kind != ParentKindHandoff ||
		target.Parent.LineageID != source.ID || target.Parent.CheckpointID != "" ||
		target.Parent.Head != source.HistoryHead || !source.HistoryHead.Valid() {
		return ErrConflict
	}
	if len(target.Checkpoints) != 0 || len(target.Runs) != 0 {
		return ErrConflict
	}
	if target.Agent != "codex" || target.RepoKey != source.RepoKey {
		return ErrConflict
	}
	return nil
}

// ValidateHandoffBinding checks everything the target device reported before
// the transaction writes the copy, history and opening state.
func ValidateHandoffBinding(source, target State, in HandoffTargetBinding) (Copy, Head, error) {
	if in.TargetLineageID != target.ID || in.SourceLineageID != "" && in.SourceLineageID != source.ID {
		return Copy{}, Head{}, ErrConflict
	}
	if err := validateHandoffParent(source, target); err != nil {
		return Copy{}, Head{}, err
	}
	if !validID(in.CopyID) || !validID(in.DeviceID) || !validID(in.HomeID) ||
		!validID(in.FileInstanceID) || !validID(in.NativeKey) || !validID(in.ThreadID) ||
		!validID(in.CWD) {
		return Copy{}, Head{}, ErrConflict
	}
	if len(in.Lines) == 0 || len(in.Lines) > 4096 {
		return Copy{}, Head{}, ErrConflict
	}
	head, err := Advance(EmptyHead(), in.Lines)
	if err != nil {
		return Copy{}, Head{}, ErrConflict
	}
	copy := Copy{
		ID:             in.CopyID,
		DeviceID:       in.DeviceID,
		HomeID:         in.HomeID,
		FileInstanceID: in.FileInstanceID,
		NativeKey:      in.NativeKey,
		LineageID:      target.ID,
	}
	return copy, head, nil
}

// BindHandoffTarget binds the target copy, imports the first history window,
// writes HistoryHead and opens the session. A repeated bind with the same
// native key and head returns the existing copy without a second append.
func (s *Service) BindHandoffTarget(ctx context.Context, in HandoffTargetBinding) (Copy, error) {
	var out Copy
	err := s.store.ProtocolTransaction(ctx, func(tx Transaction) error {
		target, err := tx.State(in.TargetLineageID)
		if err != nil {
			return err
		}
		if target.Parent == nil || target.Parent.Kind != ParentKindHandoff {
			return ErrConflict
		}
		source, err := tx.State(target.Parent.LineageID)
		if err != nil {
			return err
		}
		copy, head, err := ValidateHandoffBinding(source, target, in)
		if err != nil {
			return err
		}
		if target.HistoryHead != EmptyHead() {
			if target.HistoryHead != head {
				return ErrConflict
			}
			existing, err := tx.Copy(copy.ID)
			if err != nil || existing != copy {
				return ErrConflict
			}
			if target.DeviceCopies[in.DeviceID] != "" && target.DeviceCopies[in.DeviceID] != copy.ID {
				return ErrConflict
			}
			out = existing
			return nil
		}
		if target.DeviceCopies[in.DeviceID] != "" && target.DeviceCopies[in.DeviceID] != copy.ID {
			return ErrConflict
		}
		if err := tx.PutCopy(copy); err != nil {
			return err
		}
		now := s.now().UTC()
		if err := tx.PutListening(Listening{
			ID:        copy.ID,
			CopyID:    copy.ID,
			DeviceID:  in.DeviceID,
			LineageID: target.ID,
			NativeKey: in.NativeKey,
			RepoKey:   source.RepoKey,
			Title:     target.Title,
			Agent:     target.Agent,
			CWD:       in.CWD,
			Selected:  true,
			Present:   true,
			UpdatedAt: now,
		}); err != nil {
			return err
		}
		// Transaction.Append requires an owning lease and a registered copy.
		// The lease exists only inside this transaction and is cleared before
		// the commit, so it is never observable as execution authority. It does
		// not consume an execution epoch.
		target.Lease = &Lease{
			Claim:     Claim{LeaseID: newID(), Epoch: target.Epoch, Runtime: Runtime{DeviceID: in.DeviceID}, CopyID: copy.ID},
			Mode:      "handoff",
			Base:      EmptyHead(),
			ExpiresAt: now.Add(leaseDuration),
		}
		if err := tx.PutState(target); err != nil {
			return err
		}
		if _, err := tx.Append(target.ID, EmptyHead(), in.Lines); err != nil {
			return err
		}
		target.Lease = nil
		target.HistoryHead = head
		target.Open = true
		if target.DeviceCopies == nil {
			target.DeviceCopies = map[string]string{}
		}
		target.DeviceCopies[in.DeviceID] = copy.ID
		if target.DeviceWorkspaces == nil {
			target.DeviceWorkspaces = map[string]string{}
		}
		target.DeviceWorkspaces[in.DeviceID] = in.CWD
		target.UpdatedAt = now
		if err := tx.PutState(target); err != nil {
			return err
		}
		out = copy
		return nil
	})
	return out, err
}
