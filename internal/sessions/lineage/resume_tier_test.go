package lineage

import "testing"

// A checkpoint that is verified, exact, and carries a code binding. Only the native
// evidence decides whether it becomes "verified resume".
func verifiedCheckpointAtHead(head Head) Checkpoint {
	return Checkpoint{ID: "ckpt-tier", Recoverability: "verified", CoversThrough: head, Code: &CodeBinding{CheckpointID: "ckpt-tier"}}
}

// Current data has no native evidence. Nothing shaped like today's checkpoints may reach
// "verified resume" through the derivation.
func TestResumeTierWithoutEvidenceNeverReachesVerifiedResume(t *testing.T) {
	head := Head{Offset: 10, Records: 2, Hash: "h"}
	if got := ResumeTier(verifiedCheckpointAtHead(head), head, ResumeEvidence{}); got == "verified resume" {
		t.Fatalf("no evidence must not yield verified resume: %q", got)
	}
}

// Each of the four parts is required. Dropping any one keeps the tier below resume.
func TestResumeTierRequiresAllFourEvidenceParts(t *testing.T) {
	// SYNTHETIC premise: the verified label is treated as proven here, only to test head and evidence selection.
	defer SetRecoveryProofForTest(func(Checkpoint) bool { return true })()
	head := Head{Offset: 10, Records: 2, Hash: "h"}
	full := ResumeEvidence{SessionID: "native-1", FullHistoryTurns: true, UniqueUserMarker: true, FollowupAssistantTurn: true}
	if got := ResumeTier(verifiedCheckpointAtHead(head), head, full); got != "verified resume" {
		t.Fatalf("complete evidence on an exact verified checkpoint should resume: %q", got)
	}
	missing := map[string]ResumeEvidence{
		"session id":         {FullHistoryTurns: true, UniqueUserMarker: true, FollowupAssistantTurn: true},
		"full history":       {SessionID: "native-1", UniqueUserMarker: true, FollowupAssistantTurn: true},
		"unique marker":      {SessionID: "native-1", FullHistoryTurns: true, FollowupAssistantTurn: true},
		"followup assistant": {SessionID: "native-1", FullHistoryTurns: true, UniqueUserMarker: true},
	}
	for name, ev := range missing {
		if got := ResumeTier(verifiedCheckpointAtHead(head), head, ev); got == "verified resume" {
			t.Fatalf("missing %s must not resume: %q", name, got)
		}
	}
}

// Without a code binding or at a stale head, the checkpoint never reaches resume, even
// with complete evidence.
func TestResumeTierNeedsBindingAndExactHead(t *testing.T) {
	head := Head{Offset: 10, Records: 2, Hash: "h"}
	full := ResumeEvidence{SessionID: "native-1", FullHistoryTurns: true, UniqueUserMarker: true, FollowupAssistantTurn: true}
	noCode := verifiedCheckpointAtHead(head)
	noCode.Code = nil
	if got := ResumeTier(noCode, head, full); got == "verified resume" {
		t.Fatalf("no code binding must not resume: %q", got)
	}
	stale := verifiedCheckpointAtHead(Head{Offset: 5, Records: 1, Hash: "old"})
	if got := ResumeTier(stale, head, full); got == "verified resume" {
		t.Fatalf("a stale head must not resume: %q", got)
	}
}

// A partial checkpoint stays partial whatever evidence is supplied.
func TestResumeTierPartialStaysPartial(t *testing.T) {
	head := Head{Offset: 10, Records: 2, Hash: "h"}
	cp := Checkpoint{Recoverability: "partial", CoversThrough: head}
	full := ResumeEvidence{SessionID: "native-1", FullHistoryTurns: true, UniqueUserMarker: true, FollowupAssistantTurn: true}
	if got := ResumeTier(cp, head, full); got != "partial" {
		t.Fatalf("partial must stay partial: %q", got)
	}
}
