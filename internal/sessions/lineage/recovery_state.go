package lineage

// RecoveryStatus is derived display metadata for one checkpoint. It is a hint for the UI and for
// clients planning a recovery, never an authority. The effective label is computed from the
// resolved proof set, so a stored "verified" label that no accepted evidence backs is shown as
// "partial" here while the immutable checkpoint keeps its stored bytes. Targets lists the exact
// runtime/copy pairs that accepted evidence backs; it is empty when the set grants nothing.
type RecoveryStatus struct {
	EffectiveRecoverability string           `json:"effectiveRecoverability"`
	EvidenceIDs             []string         `json:"evidenceIds,omitempty"`
	Targets                 []RecoveryTarget `json:"targets,omitempty"`
}

// RecoveryTarget is one exact target that accepted evidence backs. The runtime and copy are the
// signed values, copied so a later change to the caller's maps cannot reach them. EvidenceIDs are
// audit identifiers, not capabilities.
type RecoveryTarget struct {
	Runtime     Runtime  `json:"runtime"`
	Copy        Copy     `json:"copy"`
	EvidenceIDs []string `json:"evidenceIds,omitempty"`
}

// ApplyRecoveryProofs installs set as the state's private authority context and derives the public
// display hints from it. It never changes a checkpoint: labels, manifests, native cuts and code
// bindings stay exactly as stored. The private set is never serialized, and a State that was not
// passed through this function has no proofs, so it authorizes nothing. Recoverable and
// RecoverableCheckpoint are derived for snapshot readiness: a checkpoint must be unarchived, backed
// by some current target, and cover HistoryHead exactly. The latest SavedAt wins, then the smallest
// ID, so map iteration order never decides the answer. The attempt hints (Restorable and
// RestorableCheckpoint) are re-derived here from the stored labels and never from the proof set.
func ApplyRecoveryProofs(state *State, set RecoveryProofSet) {
	if state == nil {
		return
	}
	state.recoveryProofs = set
	state.Recoverable, state.RecoverableCheckpoint = false, ""
	var exact []string
	for id, cp := range state.Checkpoints {
		if cp.Archived || !set.Allows(cp) || cp.CoversThrough != state.HistoryHead {
			continue
		}
		exact = append(exact, id)
	}
	state.RecoverableCheckpoint = preferredCheckpoint(state, exact)
	state.Recoverable = state.RecoverableCheckpoint != ""
	refreshRestorable(state)

	var hints map[string]RecoveryStatus
	for id, cp := range state.Checkpoints {
		effective := set.EffectiveRecoverability(cp)
		targets := set.Targets(cp)
		evidence := set.EvidenceIDs(cp)
		if effective == cp.Recoverability && len(targets) == 0 && len(evidence) == 0 {
			continue
		}
		if hints == nil {
			hints = map[string]RecoveryStatus{}
		}
		hints[id] = RecoveryStatus{EffectiveRecoverability: effective, EvidenceIDs: evidence, Targets: targets}
	}
	state.Recovery = hints
}

// CanRecover reports that accepted evidence currently backs cp's exact identity on at least one
// registered target. This is generic snapshot readiness: it does not authorize a specific runtime
// or copy. Execution gates must use CanRecoverTarget.
func (s State) CanRecover(cp Checkpoint) bool {
	return s.recoveryProofs.Allows(cp)
}

// CanRecoverTarget reports that accepted evidence backs cp's exact identity on exactly this
// runtime and this copy descriptor. A proof for another device, another copy or another runtime
// generation never matches, so this is the only method an execution gate may use.
func (s State) CanRecoverTarget(cp Checkpoint, target Runtime, copy Copy) bool {
	return s.recoveryProofs.AllowsTarget(cp, target, copy)
}

// CanRecoverRuntime reports that accepted evidence backs cp on this exact runtime with some
// signed, registered copy. It exists for the storage start-intent path, where the physical copy is
// chosen later. It is not execution authority: reserve and activate must use CanRecoverTarget.
func (s State) CanRecoverRuntime(cp Checkpoint, target Runtime) bool {
	return s.recoveryProofs.AllowsRuntime(cp, target)
}

// EffectiveRecoverability returns the label a reader should show for cp. It is derived from the
// same private context as CanRecover. A state that was not resolved shows every unproved verified
// label as partial, because no accepted evidence was installed.
func (s State) EffectiveRecoverability(cp Checkpoint) string {
	return s.recoveryProofs.EffectiveRecoverability(cp)
}
