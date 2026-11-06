package lineage

import "testing"

// A checkpoint that is verified, exact, and carries a code binding. Only the explicit proof
// context and the native evidence decide whether it becomes "verified resume".
func verifiedCheckpointAtHead(head Head) Checkpoint {
	return testCheckpoint("ckpt-tier", head)
}

func fullResumeEvidence() ResumeEvidence {
	return ResumeEvidence{SessionID: "native-1", FullHistoryTurns: true, UniqueUserMarker: true, FollowupAssistantTurn: true}
}

func provedSet(cp Checkpoint) RecoveryProofSet {
	return proofContextFrom(cp, testRuntime("a", "machine-a", 1), testCopy("a", "copy-a"), "acc-tier")
}

// Without accepted evidence nothing shaped like today's checkpoints may reach "verified resume";
// an unbacked verified label is displayed as partial.
func TestResumeTierWithoutEvidenceNeverReachesVerifiedResume(t *testing.T) {
	head := Head{Offset: 10, Records: 2, Hash: "h"}
	if got := ResumeTierWithProof(verifiedCheckpointAtHead(head), head, ResumeEvidence{}, RecoveryProofSet{}); got == "verified resume" {
		t.Fatalf("no evidence must not yield verified resume: %q", got)
	}
	if got := ResumeTier(verifiedCheckpointAtHead(head), head, fullResumeEvidence()); got == "verified resume" {
		t.Fatalf("legacy label-only form reached verified resume: %q", got)
	}
}

// Each of the four parts is required. Dropping any one keeps the tier below resume.
func TestResumeTierRequiresAllFourEvidenceParts(t *testing.T) {
	head := Head{Offset: 10, Records: 2, Hash: "h"}
	cp := verifiedCheckpointAtHead(head)
	proofs := provedSet(cp)
	if got := ResumeTierWithProof(cp, head, fullResumeEvidence(), proofs); got != "verified resume" {
		t.Fatalf("complete evidence on an exact proved checkpoint should resume: %q", got)
	}
	missing := map[string]ResumeEvidence{
		"session id":         {FullHistoryTurns: true, UniqueUserMarker: true, FollowupAssistantTurn: true},
		"full history":       {SessionID: "native-1", UniqueUserMarker: true, FollowupAssistantTurn: true},
		"unique marker":      {SessionID: "native-1", FullHistoryTurns: true, FollowupAssistantTurn: true},
		"followup assistant": {SessionID: "native-1", FullHistoryTurns: true, UniqueUserMarker: true},
	}
	for name, ev := range missing {
		if got := ResumeTierWithProof(cp, head, ev, proofs); got == "verified resume" {
			t.Fatalf("missing %s must not resume: %q", name, got)
		}
	}
}

// Without a code binding, without proof, or at a stale head, the checkpoint never reaches resume,
// even with complete evidence.
func TestResumeTierNeedsProofBindingAndExactHead(t *testing.T) {
	head := Head{Offset: 10, Records: 2, Hash: "h"}
	full := fullResumeEvidence()
	cp := verifiedCheckpointAtHead(head)
	proofs := provedSet(cp)
	if got := ResumeTierWithProof(cp, head, full, RecoveryProofSet{}); got == "verified resume" {
		t.Fatalf("no proof must not resume: %q", got)
	}
	noCode := cp
	noCode.Code = nil
	if got := ResumeTierWithProof(noCode, head, full, proofs); got == "verified resume" {
		t.Fatalf("no code binding must not resume: %q", got)
	}
	stale := verifiedCheckpointAtHead(Head{Offset: 5, Records: 1, Hash: "old"})
	if got := ResumeTierWithProof(stale, head, full, proofs); got == "verified resume" {
		t.Fatalf("a stale head must not resume: %q", got)
	}
}

// A partial checkpoint stays partial whatever evidence is supplied.
func TestResumeTierPartialStaysPartial(t *testing.T) {
	head := Head{Offset: 10, Records: 2, Hash: "h"}
	cp := Checkpoint{Recoverability: "partial", CoversThrough: head}
	if got := ResumeTierWithProof(cp, head, fullResumeEvidence(), RecoveryProofSet{}); got != "partial" {
		t.Fatalf("partial must stay partial: %q", got)
	}
}
