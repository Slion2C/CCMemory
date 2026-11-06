package lineage

// RecoveryAuthorized permits an attempted restore of an available native package.
// Native resume evidence is optional. The restore path still validates objects,
// code content, compatibility and history coverage before starting the Agent.
func RecoveryAuthorized(cp Checkpoint) bool {
	return !cp.Archived && (cp.Recoverability == "partial" || cp.Recoverability == "verified")
}

// NormalizeLegacyState recalculates restore eligibility for persisted checkpoints,
// including packages previously demoted to partial because no resume probe ran.
func NormalizeLegacyState(state *State) {
	refreshRecoverable(state)
}
