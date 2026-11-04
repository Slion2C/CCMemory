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

// ResumeTier derives the displayed tier of a checkpoint. "verified resume" needs the
// verified checkpoint, the exact head, the code binding and the complete native
// evidence. Anything less stays at the tier that is actually proven: partial or
// history-only. No current data can satisfy the evidence part, so no current checkpoint
// reaches "verified resume".
func ResumeTier(cp Checkpoint, head Head, ev ResumeEvidence) string {
	if cp.Recoverability != "verified" || cp.Code == nil || cp.CoversThrough != head {
		if cp.Recoverability == "partial" {
			return "partial"
		}
		return "history-only"
	}
	if !ev.Complete() {
		return "partial"
	}
	return "verified resume"
}
