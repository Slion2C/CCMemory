package lineage

import (
	"context"
	"errors"
	"time"

	"agentrepo/internal/handoff"
)

// AgentLookup is the injected Agent catalogue. lineage validates and names
// target Agents through it; the composition root owns which Agents exist, so
// this package never carries a hardcoded list.
type AgentLookup interface {
	Supported(agent string) bool
	Display(agent string) string
	InferAgent(id string) string
}

// HandoffTitleSuffix marks the new lineage as the target side of a handoff.
// The source title is kept so the relationship reads naturally. Unknown Agent
// names fall back to the raw value instead of pretending a known direction.
func HandoffTitleSuffix(sourceAgent, targetAgent string, agents AgentLookup) string {
	return "（" + handoffAgentDisplay(sourceAgent, agents) + " → " + handoffAgentDisplay(targetAgent, agents) + "）"
}

// handoffAgentDisplay is the user-facing name recorded in the title. The
// protocol keeps the raw Agent id; only the title localizes it.
func handoffAgentDisplay(agent string, agents AgentLookup) string {
	if agents != nil {
		if display := agents.Display(agent); display != "" {
			return display
		}
	}
	return agent
}

// validHandoffAgent accepts the Agents the injected catalogue supports.
func validHandoffAgent(agent string, agents AgentLookup) bool {
	return agents != nil && agents.Supported(agent)
}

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
// opens it. expectedSourceHead identifies the frozen source cut: it may be the
// source's current head, a stopped run's final head, or the active lease base.
// The source is allowed to advance after the summary is produced; the target
// still records the cut as its parent.
func DecideHandoffTarget(source State, targetID, targetAgent, expectedSourceHead string, agents AgentLookup, now time.Time) (State, error) {
	if !productID(targetID) || targetID == source.ID {
		return State{}, ErrConflict
	}
	if source.HiddenBranch() {
		return State{}, ErrConflict
	}
	if !validHandoffAgent(targetAgent, agents) || targetAgent == source.Agent {
		return State{}, ErrConflict
	}
	cut, ok := sourceCutHead(source, expectedSourceHead)
	if !ValidHash(expectedSourceHead) || !ok {
		return State{}, ErrConflict
	}
	title, _ := sessionMetadata(source, agents)
	target := State{
		ID:               targetID,
		RepoKey:          source.RepoKey,
		Title:            title + HandoffTitleSuffix(source.Agent, targetAgent, agents),
		Agent:            targetAgent,
		UpdatedAt:        now,
		HistoryHead:      EmptyHead(),
		Runs:             map[string]Run{},
		Checkpoints:      map[string]Checkpoint{},
		IssuedClaims:     map[string]Claim{},
		ProjectID:        source.ProjectID,
		Parent:           &Parent{Kind: ParentKindHandoff, LineageID: source.ID, CheckpointID: "", Head: cut},
		Open:             false,
		DeviceCopies:     map[string]string{},
		DeviceWorkspaces: map[string]string{},
	}
	return target, nil
}

// sourceCutHead resolves a recorded handoff cut hash to the full history head.
// A source may advance after the cut was frozen (the source session stays
// resumable), so the current head is not the only acceptable answer. The
// stopped run evidence and the active lease base both retain the cut head.
func sourceCutHead(source State, expected string) (Head, bool) {
	if source.HistoryHead.Valid() && source.HistoryHead.Hash == expected {
		return source.HistoryHead, true
	}
	for _, run := range source.Runs {
		if run.Evidence != nil && run.Evidence.FinalHistory.Valid() &&
			run.Evidence.FinalHistory.Hash == expected {
			return run.Evidence.FinalHistory, true
		}
	}
	if source.Lease != nil && source.Lease.Base.Valid() && source.Lease.Base.Hash == expected {
		return source.Lease.Base, true
	}
	return Head{}, false
}

// CreateHandoffTarget creates or returns the target lineage for a confirmed
// handoff. A repeated confirm with the same source head is idempotent; a moved
// source head is refused because the summary would no longer describe it.
func (s *Service) CreateHandoffTarget(ctx context.Context, caller Caller, sourceID, targetID, targetAgent, expectedSourceHead string) (State, error) {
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
		// Cross-machine handoff copies the conversation to a new lineage. A
		// connect-only source deliberately kept its content only on the device,
		// so it cannot be migrated.
		if source.ConnectOnly() {
			return ErrTransportPolicy
		}
		existing, err := tx.State(targetID)
		if err == nil {
			if err := validateHandoffParent(source, existing, s.agents); err != nil {
				return err
			}
			if existing.Parent.Head.Hash != expectedSourceHead || existing.Agent != targetAgent {
				return ErrConflict
			}
			out = existing
			return nil
		}
		if !errors.Is(err, ErrMissing) {
			return err
		}
		target, err := DecideHandoffTarget(source, targetID, targetAgent, expectedSourceHead, s.agents, s.now().UTC())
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

// DiscardHandoffTarget removes an empty target lineage a confirmation created but
// never managed to reference from its handoff record. The target must still be
// exactly the unbound handoff child of the recorded source cut and must carry no
// copy, history, run or checkpoint, so a concurrent bind wins instead of being
// discarded. Missing target means an earlier retry already cleaned it up.
func (s *Service) DiscardHandoffTarget(ctx context.Context, caller Caller, sourceLineageID, targetLineageID, expectedSourceHead string) error {
	if !caller.Admin {
		return ErrForbidden
	}
	if !productID(targetLineageID) {
		return ErrConflict
	}
	return s.store.ProtocolTransaction(ctx, func(tx Transaction) error {
		target, err := tx.State(targetLineageID)
		if errors.Is(err, ErrMissing) {
			return nil
		}
		if err != nil {
			return err
		}
		source, err := tx.State(sourceLineageID)
		if errors.Is(err, ErrMissing) {
			return ErrConflict
		}
		if err != nil {
			return err
		}
		if !visible(caller, source.RepoKey) {
			return ErrForbidden
		}
		if source.ConnectOnly() {
			return ErrTransportPolicy
		}
		if err := validateHandoffParent(source, target, s.agents); err != nil {
			return err
		}
		if target.Parent.Head.Hash != expectedSourceHead {
			return ErrConflict
		}
		if target.HistoryHead != EmptyHead() || len(target.DeviceCopies) != 0 ||
			len(target.DeviceWorkspaces) != 0 || target.Open {
			return ErrConflict
		}
		return tx.DeleteState(targetLineageID)
	})
}

// localNativeCopy reports whether the starting runtime has a current local
// native copy for this session. Such a start can resume the copy directly and
// does not need a checkpoint covering HistoryHead. A bare DeviceCopies binding
// is not enough: it may point at a stale copy or a history-only fork. The copy
// must be observed by this Runner, or the lineage must be a handoff target
// whose binding imported exactly this copy's first history window.
func localNativeCopy(state State, runtime Runtime, copyID string) bool {
	if copyID == "" || state.DeviceCopies[runtime.DeviceID] != copyID {
		return false
	}
	if observedStart(state, runtime.DeviceID) {
		return true
	}
	return state.Parent != nil && state.Parent.Kind == ParentKindHandoff
}

// observedStart reports whether the starting device currently observes the
// session's bound copy. An observation is stronger than a stale stop_unknown
// run from an older runtime: the observer holds the current native copy, so a
// workspace checkpoint from that older attempt must not block the upgrade.
func observedStart(state State, device string) bool {
	lease := state.Lease
	return lease != nil && lease.Mode == "observed" &&
		lease.Runtime.DeviceID == device &&
		state.DeviceCopies[device] == lease.CopyID
}

// validateHandoffParent proves an existing target still names a real source
// cut. It is used by both create and bind idempotency. The source may have
// advanced after the cut was frozen, so compare against the recorded cut head,
// not the source's current head.
func validateHandoffParent(source, target State, agents AgentLookup) error {
	if target.Parent == nil || target.Parent.Kind != ParentKindHandoff ||
		target.Parent.LineageID != source.ID || target.Parent.CheckpointID != "" ||
		!target.Parent.Head.Valid() {
		return ErrConflict
	}
	cut, ok := sourceCutHead(source, target.Parent.Head.Hash)
	if !ok || cut != target.Parent.Head {
		return ErrConflict
	}
	if len(target.Checkpoints) != 0 || len(target.Runs) != 0 {
		return ErrConflict
	}
	// The target must name a different, supported Agent. This is the only
	// Agent rule in lineage; request-time validation happens in handoffhub.
	if !validHandoffAgent(target.Agent, agents) || target.Agent == source.Agent || target.RepoKey != source.RepoKey {
		return ErrConflict
	}
	return nil
}

// ValidateHandoffBinding checks everything the target device reported before
// the transaction writes the copy, history and opening state.
func ValidateHandoffBinding(source, target State, agents AgentLookup, in HandoffTargetBinding) (Copy, Head, error) {
	if in.TargetLineageID != target.ID || in.SourceLineageID != "" && in.SourceLineageID != source.ID {
		return Copy{}, Head{}, ErrConflict
	}
	if err := validateHandoffParent(source, target, agents); err != nil {
		return Copy{}, Head{}, err
	}
	if !validID(in.CopyID) || !validID(in.DeviceID) || !validID(in.HomeID) ||
		!validID(in.FileInstanceID) || !validID(in.NativeKey) || !validID(in.ThreadID) {
		return Copy{}, Head{}, ErrConflict
	}
	// A target CWD is a filesystem path, not a 256-byte identity. The Hub accepts
	// up to 4096 bytes at creation, so binding must apply the same path rule
	// instead of rejecting a valid request at the last step.
	if !handoff.ValidPath(in.CWD, handoff.MaxHandoffPathBytes) {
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
		if source.ConnectOnly() {
			return ErrTransportPolicy
		}
		copy, head, err := ValidateHandoffBinding(source, target, s.agents, in)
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
