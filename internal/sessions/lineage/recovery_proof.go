package lineage

// trustedRecoveryProof decides whether a checkpoint's verified label is backed by trusted native
// resume evidence. Production installs no proof source, so this is nil, and no verified label
// authorizes recovery. The label is stored data from before the verifier refused it, or from a
// caller, and it is not evidence by itself. A code binding is not evidence of a native resume
// either.
var trustedRecoveryProof func(cp Checkpoint) bool

// RecoveryAuthorized reports whether a checkpoint may authorize a recovery decision: start,
// fork, recoverable naming, or execution readiness. It requires the verified label, an
// unarchived checkpoint, and trusted native resume evidence. Partial and history-only
// checkpoints never authorize recovery.
func RecoveryAuthorized(cp Checkpoint) bool {
	return cp.Recoverability == "verified" && !cp.Archived && trustedRecoveryProof != nil && trustedRecoveryProof(cp)
}

// SetRecoveryProofForTest installs a synthetic proof source for tests and returns a function that
// restores the previous one. Production code never calls it. A synthetic proof is not native resume
// evidence.
func SetRecoveryProofForTest(fn func(cp Checkpoint) bool) (restore func()) {
	prev := trustedRecoveryProof
	trustedRecoveryProof = fn
	return func() { trustedRecoveryProof = prev }
}

// NormalizeLegacyState is applied to every state a read returns. A stored verified label that
// RecoveryAuthorized does not back is shown as partial. The stored label stays in
// StoredRecoverability, and the derived recovery fields are recomputed from the shown labels.
// Code, manifests, objects and every other field are left alone, so no native or code data is
// destroyed. A demoted state is persisted only if a later write stores it.
func NormalizeLegacyState(state *State) {
	for id, cp := range state.Checkpoints {
		if cp.Recoverability == "verified" && !RecoveryAuthorized(cp) {
			cp.StoredRecoverability = cp.Recoverability
			cp.Recoverability = "partial"
			state.Checkpoints[id] = cp
		}
	}
	refreshRecoverable(state)
}
