package lineage

// ResumeEvidence is the four-part proof of a native resume. Each part must be observed
// from a real native resume. Nothing in the Runner or Hub can set them from a label.
type ResumeEvidence struct {
	// SessionID is the original native session ID that the resume continued.
	SessionID string
	// FullHistoryTurns reports that the resumed session still had its complete prior turns.
	FullHistoryTurns bool
	// UniqueUserMarker reports that a unique new user message was appended to the session.
	UniqueUserMarker bool
	// FollowupAssistantTurn reports that the assistant completed a turn after that marker.
	FollowupAssistantTurn bool
}

// Complete reports whether all four parts are present.
func (e ResumeEvidence) Complete() bool {
	return e.SessionID != "" && e.FullHistoryTurns && e.UniqueUserMarker && e.FollowupAssistantTurn
}

// ResumeTierWithProof derives the displayed tier of a checkpoint from an explicit proof context.
// "verified resume" needs accepted evidence for the checkpoint, the exact head, the code binding
// and the complete native evidence. Anything less stays at the tier that is actually proven:
// partial or history-only. The stored label is never authority; an unbacked "verified" label is
// shown as partial because that is its effective display tier.
func ResumeTierWithProof(cp Checkpoint, head Head, ev ResumeEvidence, proofs RecoveryProofSet) string {
	if !proofs.Allows(cp) || cp.Code == nil || cp.CoversThrough != head {
		if proofs.EffectiveRecoverability(cp) == "partial" {
			return "partial"
		}
		return "history-only"
	}
	if !ev.Complete() {
		return "partial"
	}
	return "verified resume"
}

// ResumeTier is the legacy form without a proof context. It never reaches "verified resume",
// because a label alone is not evidence. Production callers use ResumeTierWithProof or the State
// method, which reads the state's resolved opaque context.
func ResumeTier(cp Checkpoint, head Head, ev ResumeEvidence) string {
	return ResumeTierWithProof(cp, head, ev, RecoveryProofSet{})
}

// ResumeTier derives the tier from this state's resolved proof context. A state read from a store
// with verification disabled carries no proofs, so it never reaches "verified resume".
func (s State) ResumeTier(cp Checkpoint, head Head, ev ResumeEvidence) string {
	return ResumeTierWithProof(cp, head, ev, s.recoveryProofs)
}
