package lineage

// CanAttemptRestore reports whether a checkpoint may be tried for a restore or a start. It reads
// only the stored label and the archive flag, so it is an attempt precheck and never proof. A label
// never makes a checkpoint verified or READY. Execution re-verifies the native package, CAS objects,
// code binding, history coverage, stop state, lease, epoch, runtime and copy. Anything that claims
// proof must use State.CanRecover or State.CanRecoverTarget.
func CanAttemptRestore(cp Checkpoint) bool {
	return !cp.Archived && (cp.Recoverability == "partial" || cp.Recoverability == "verified")
}

// NormalizeLegacyState recalculates the derived restore hints of a state loaded from storage.
func NormalizeLegacyState(state *State) {
	refreshRestorable(state)
}

// preferredCheckpoint picks one checkpoint ID from candidates: the latest SavedAt wins, then the
// smallest ID. An empty candidate list returns "". Map iteration order never decides the choice.
func preferredCheckpoint(state *State, candidates []string) string {
	best := ""
	for _, id := range candidates {
		if best == "" {
			best = id
			continue
		}
		cp, old := state.Checkpoints[id], state.Checkpoints[best]
		if cp.SavedAt.After(old.SavedAt) || (cp.SavedAt.Equal(old.SavedAt) && id < best) {
			best = id
		}
	}
	return best
}
