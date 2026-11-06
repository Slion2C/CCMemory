package lineage

// RecoveryAuthorized is retained only as a fail-closed compatibility query.
// A checkpoint value alone can never carry recovery authority: raw labels and
// code bindings are immutable claims, not accepted native evidence. New code
// must use State.CanRecover or State.CanRecoverTarget on the opaque proof
// context resolved in the storage transaction. No process-global proof hook
// exists, including for tests.
//
// Deprecated: use the explicit, resolved State methods.
func RecoveryAuthorized(Checkpoint) bool { return false }
