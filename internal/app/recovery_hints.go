package app

import "agentrepo/internal/sessions/lineage"

// recoveryPreparationHint consumes an authenticated Hub read model only to
// decide whether to attempt local preparation. JSON cannot reconstruct the
// server's private proof context: reserve/activate MUST recheck exact target
// authority in their own database transaction before any Run is authorized.
func recoveryPreparationHint(state lineage.State, cp lineage.Checkpoint, target lineage.Runtime) bool {
	if !state.Recoverable || state.RecoverableCheckpoint != cp.ID || cp.Archived || cp.Code == nil || cp.CoversThrough != state.HistoryHead {
		return false
	}
	status, ok := state.Recovery[cp.ID]
	if !ok || status.EffectiveRecoverability != "verified" || len(status.EvidenceIDs) == 0 {
		return false
	}
	for _, candidate := range status.Targets {
		if candidate.Runtime == target && candidate.Copy.LineageID == state.ID && candidate.Copy.DeviceID == target.DeviceID && candidate.Copy.ID != "" && len(candidate.EvidenceIDs) > 0 {
			return true
		}
	}
	return false
}
