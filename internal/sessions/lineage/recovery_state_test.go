package lineage

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// These tests exercise the opaque proof context without a store. A set is built only inside the
// package, exactly as a resolved set would be, so no JSON or client input can create authority.

func testRuntime(device, machine string, generation int64) Runtime {
	return Runtime{DeviceID: device, ID: device + "-runtime", MachineID: machine, Generation: generation}
}

func testCopy(device, id string) Copy {
	return Copy{ID: id, DeviceID: device, HomeID: "home-" + device, FileInstanceID: "file-" + device, NativeKey: "codex:session", LineageID: "x0"}
}

func testBinding(id string) *CodeBinding {
	return &CodeBinding{
		SnapshotSHA:    strings.Repeat("a", 40),
		TreeSHA:        strings.Repeat("b", 40),
		ManifestSHA256: strings.Repeat("c", 64),
		BundleSHA256:   strings.Repeat("d", 64),
		AdapterVersion: "adapter-1",
		ExcludeRules:   "rules-1",
		CheckpointID:   id,
	}
}

func testCheckpoint(id string, head Head) Checkpoint {
	return Checkpoint{
		ID:             id,
		NativeCut:      NativeCut{Offset: head.Offset, Records: head.Records, Hash: head.Hash, AdapterVersion: "adapter-1"},
		CoversThrough:  head,
		Manifest:       strings.Repeat("e", 64),
		Recoverability: "verified",
		CaptureMode:    "quiesced",
		Code:           testBinding(id),
	}
}

// proofContextFor builds the internal entry a resolved acceptance would produce for cp/target.
func proofContextFor(cp Checkpoint, target Runtime, copy Copy, evidence string) recoveryProof {
	p := recoveryProof{
		acceptanceID:  evidence,
		checkpointID:  cp.ID,
		manifest:      cp.Manifest,
		nativeCut:     cp.NativeCut,
		coversThrough: cp.CoversThrough,
		target:        target,
		targetCopy:    copy,
	}
	if cp.Code != nil {
		p.code = *cp.Code
	}
	return p
}

func proofContextFrom(cp Checkpoint, target Runtime, copy Copy, evidence string) RecoveryProofSet {
	return RecoveryProofSet{entries: []recoveryProof{proofContextFor(cp, target, copy, evidence)}}
}

// A state that never received accepted evidence authorizes nothing, even when it carries a
// verified label and stale derived booleans. The checkpoint keeps its immutable fields, and the
// derived display shows the effective partial tier without rewriting the stored label.
func TestRecoveryDefaultClosedAndImmutableCheckpoint(t *testing.T) {
	head := Head{Offset: 10, Records: 2, Hash: strings.Repeat("1", 64)}
	cp := testCheckpoint("cp-1", head)
	state := State{
		ID:                    "x0",
		HistoryHead:           head,
		Checkpoints:           map[string]Checkpoint{cp.ID: cp},
		Recoverable:           true,
		RecoverableCheckpoint: cp.ID,
	}
	target, copy := testRuntime("a", "machine-a", 1), testCopy("a", "copy-a")

	ApplyRecoveryProofs(&state, RecoveryProofSet{})

	if state.Recoverable || state.RecoverableCheckpoint != "" {
		t.Fatalf("empty proofs kept derived recovery: %v/%q", state.Recoverable, state.RecoverableCheckpoint)
	}
	if state.CanRecover(cp) || state.CanRecoverTarget(cp, target, copy) || state.CanRecoverRuntime(cp, target) {
		t.Fatal("empty proofs authorized a checkpoint")
	}
	if got := state.EffectiveRecoverability(cp); got != "partial" {
		t.Fatalf("effective label = %q, want partial", got)
	}
	stored := state.Checkpoints[cp.ID]
	if !reflect.DeepEqual(stored, cp) {
		t.Fatalf("derivation mutated the checkpoint:\n got %+v\nwant %+v", stored, cp)
	}
	if stored.StoredRecoverability != "" {
		t.Fatalf("derivation wrote provenance: %q", stored.StoredRecoverability)
	}
	hint, ok := state.Recovery[cp.ID]
	if !ok || hint.EffectiveRecoverability != "partial" || len(hint.Targets) != 0 || len(hint.EvidenceIDs) != 0 {
		t.Fatalf("derived hint = %+v, present=%v", hint, ok)
	}

	// A zero-value state (for example a public DTO that was never resolved) denies too.
	var zero State
	if zero.CanRecover(cp) || zero.CanRecoverTarget(cp, target, copy) {
		t.Fatal("zero state authorized a checkpoint")
	}
	if zero.EffectiveRecoverability(cp) != "partial" {
		t.Fatal("zero state did not show an unbacked verified label as partial")
	}
}

// The private proof set is never serialized. A JSON round trip of a resolved state keeps the
// public hints but loses authority, which is exactly what a network DTO needs.
func TestRecoveryProofsAreNotSerializable(t *testing.T) {
	head := Head{Offset: 10, Records: 2, Hash: strings.Repeat("1", 64)}
	cp := testCheckpoint("cp-1", head)
	target, copy := testRuntime("a", "machine-a", 1), testCopy("a", "copy-a")
	state := State{ID: "x0", HistoryHead: head, Checkpoints: map[string]Checkpoint{cp.ID: cp}}
	ApplyRecoveryProofs(&state, proofContextFrom(cp, target, copy, "acc-1"))
	if !state.CanRecoverTarget(cp, target, copy) {
		t.Fatal("setup: explicit proof did not authorize its target")
	}

	raw, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "recoveryProof") || strings.Contains(string(raw), "acceptanceID") {
		t.Fatalf("private proof context leaked into JSON: %s", raw)
	}
	var decoded State
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.CanRecover(cp) || decoded.CanRecoverTarget(cp, target, copy) {
		t.Fatal("JSON round trip restored authority")
	}
	hint, ok := decoded.Recovery[cp.ID]
	if !ok || hint.EffectiveRecoverability != "verified" || len(hint.Targets) != 1 || hint.Targets[0].Runtime != target || hint.Targets[0].Copy != copy {
		t.Fatalf("public hint lost: %+v present=%v", hint, ok)
	}

	// A forged JSON field name cannot create a private entry.
	var forged State
	if err := json.Unmarshal([]byte(`{"recoveryProofs":{"entries":[{"acceptanceID":"forged"}]}}`), &forged); err != nil {
		t.Fatalf("unknown field rejected: %v", err)
	}
	if forged.CanRecover(cp) {
		t.Fatal("JSON forged a proof entry")
	}
}

// Accepted evidence authorizes only the exact signed target. Another copy, runtime, generation or
// device never matches, while generic snapshot readiness still names the checkpoint.
func TestProofAuthorizesOnlyTheExactSignedTarget(t *testing.T) {
	head := Head{Offset: 10, Records: 2, Hash: strings.Repeat("1", 64)}
	cp := testCheckpoint("cp-1", head)
	a, b := testRuntime("a", "machine-a", 1), testRuntime("b", "machine-b", 1)
	ca, cb := testCopy("a", "copy-a"), testCopy("b", "copy-b")
	state := State{ID: "x0", HistoryHead: head, Checkpoints: map[string]Checkpoint{cp.ID: cp}}
	ApplyRecoveryProofs(&state, proofContextFrom(cp, a, ca, "acc-1"))

	if !state.CanRecover(cp) {
		t.Fatal("generic readiness did not see the accepted target")
	}
	if !state.CanRecoverTarget(cp, a, ca) {
		t.Fatal("exact signed target was not authorized")
	}
	otherHome := ca
	otherHome.HomeID = "home-moved"
	nextGeneration := a
	nextGeneration.Generation++
	for name, got := range map[string]bool{
		"signed device, other copy": state.CanRecoverTarget(cp, a, cb),
		"signed copy, changed home": state.CanRecoverTarget(cp, a, otherHome),
		"next runtime generation":   state.CanRecoverTarget(cp, nextGeneration, ca),
		"other device and its copy": state.CanRecoverTarget(cp, b, cb),
		"same copy, other runtime id": func() bool {
			other := a
			other.ID = "a-runtime-2"
			return state.CanRecoverTarget(cp, other, ca)
		}(),
	} {
		if got {
			t.Fatalf("%s was authorized", name)
		}
	}
	if !state.CanRecoverRuntime(cp, a) || state.CanRecoverRuntime(cp, b) || state.CanRecoverRuntime(cp, nextGeneration) {
		t.Fatal("runtime-level readiness did not match the signed runtime exactly")
	}
	if got := state.EffectiveRecoverability(cp); got != "verified" {
		t.Fatalf("effective label with accepted evidence = %q, want verified", got)
	}
	hint := state.Recovery[cp.ID]
	if len(hint.Targets) != 1 || hint.Targets[0].Runtime != a || hint.Targets[0].Copy != ca || len(hint.EvidenceIDs) != 1 || hint.EvidenceIDs[0] != "acc-1" {
		t.Fatalf("typed target summary = %+v", hint)
	}

	// Readiness names a checkpoint only when it covers the current head exactly. The proof remains
	// valid for its checkpoint identity, but the stale head is not advertised as recoverable.
	state.HistoryHead = Head{Offset: head.Offset + 1, Records: head.Records + 1, Hash: strings.Repeat("2", 64)}
	ApplyRecoveryProofs(&state, proofContextFrom(cp, a, ca, "acc-1"))
	if state.Recoverable || state.RecoverableCheckpoint != "" {
		t.Fatal("a stale checkpoint was named recoverable")
	}
	if !state.CanRecoverTarget(cp, a, ca) {
		t.Fatal("head change erased the exact target proof")
	}
}

// Naming is deterministic when several checkpoints qualify: the smallest ID wins, and a checkpoint
// covering another head never outranks an exact match.
func TestApplyRecoveryProofsNamesDeterministically(t *testing.T) {
	head := Head{Offset: 10, Records: 2, Hash: strings.Repeat("1", 64)}
	ahead := Head{Offset: 11, Records: 3, Hash: strings.Repeat("3", 64)}
	a, ca := testRuntime("a", "machine-a", 1), testCopy("a", "copy-a")
	exactB := testCheckpoint("cp-b", head)
	exactA := testCheckpoint("cp-a", head)
	aheadCP := testCheckpoint("cp-0-ahead", ahead)
	state := State{ID: "x0", HistoryHead: head, Checkpoints: map[string]Checkpoint{
		exactB.ID: exactB, exactA.ID: exactA, aheadCP.ID: aheadCP,
	}}
	set := RecoveryProofSet{entries: []recoveryProof{
		proofContextFor(exactB, a, ca, "acc-b"),
		proofContextFor(exactA, a, ca, "acc-a"),
		proofContextFor(aheadCP, a, ca, "acc-ahead"),
	}}
	ApplyRecoveryProofs(&state, set)
	if !state.Recoverable || state.RecoverableCheckpoint != "cp-a" {
		t.Fatalf("recoverable=%v checkpoint=%q, want true/cp-a", state.Recoverable, state.RecoverableCheckpoint)
	}
	if len(state.Recovery["cp-a"].EvidenceIDs) != 1 || state.Recovery["cp-a"].EvidenceIDs[0] != "acc-a" {
		t.Fatalf("evidence summary = %+v", state.Recovery["cp-a"])
	}
}

// State.ResumeTier only reaches "verified resume" through the resolved context. The label alone
// can never do it, and an unbacked verified label displays as partial.
func TestStateResumeTierUsesOpaqueContextOnly(t *testing.T) {
	head := Head{Offset: 10, Records: 2, Hash: strings.Repeat("1", 64)}
	cp := testCheckpoint("cp-1", head)
	full := ResumeEvidence{SessionID: "native-1", FullHistoryTurns: true, UniqueUserMarker: true, FollowupAssistantTurn: true}
	target, copy := testRuntime("a", "machine-a", 1), testCopy("a", "copy-a")

	plain := State{ID: "x0", HistoryHead: head, Checkpoints: map[string]Checkpoint{cp.ID: cp}}
	if got := ResumeTier(cp, head, full); got == "verified resume" {
		t.Fatalf("legacy label-only ResumeTier reached %q", got)
	}
	if got := plain.ResumeTier(cp, head, full); got != "partial" {
		t.Fatalf("unresolved state tier = %q, want partial", got)
	}

	proved := plain
	ApplyRecoveryProofs(&proved, proofContextFrom(cp, target, copy, "acc-1"))
	if got := proved.ResumeTier(cp, head, full); got != "verified resume" {
		t.Fatalf("resolved state tier = %q, want verified resume", got)
	}
	if got := ResumeTierWithProof(cp, head, full, proved.recoveryProofs); got != "verified resume" {
		t.Fatalf("explicit proof tier = %q", got)
	}
	incomplete := full
	incomplete.FollowupAssistantTurn = false
	if got := proved.ResumeTier(cp, head, incomplete); got != "partial" {
		t.Fatalf("incomplete evidence tier = %q", got)
	}
}
