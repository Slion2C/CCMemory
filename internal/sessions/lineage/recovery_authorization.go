package lineage

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"time"
)

// RecoveryProofSet is the set of checkpoint proofs that the authoritative tables back for one
// lineage. Its entries are unexported, so a caller cannot build a set by hand or decode one from
// JSON. The zero value is the empty set, and it authorizes nothing.
type RecoveryProofSet struct {
	entries []recoveryProof
}

// recoveryProof is one resolved acceptance. It names the exact checkpoint identity that was
// signed and the single target runtime and copy that were resumed. Every field is a copy, so a
// later change to the caller's State cannot reach it.
type recoveryProof struct {
	acceptanceID  string
	checkpointID  string
	manifest      string
	nativeCut     NativeCut
	coversThrough Head
	code          CodeBinding
	target        Runtime
	targetCopy    Copy
}

// ResolveRecoveryProofs returns the proofs that tx backs for state. A disabled call returns the
// empty set without reading anything. A malformed or missing row returns an error, so the caller
// fails closed. A valid acceptance that is revoked, stale or does not match the current state is
// skipped, which means it grants nothing. now is the caller's clock. An acceptance stamped after now
// does not count yet.
func ResolveRecoveryProofs(tx RecoveryTransaction, state State, enabled bool, now time.Time) (RecoveryProofSet, error) {
	if !enabled {
		return RecoveryProofSet{}, nil
	}
	if tx == nil || now.IsZero() {
		return RecoveryProofSet{}, recoveryErr("recovery proofs need a transaction and a current time")
	}
	accs, err := tx.RecoveryAcceptances(state.ID)
	if err != nil {
		return RecoveryProofSet{}, err
	}
	var set RecoveryProofSet
	for _, acc := range accs {
		p, ok, err := resolveProof(tx, state, acc, now)
		if err != nil {
			return RecoveryProofSet{}, err
		}
		if ok {
			set.entries = append(set.entries, p)
		}
	}
	return set, nil
}

// resolveProof checks one stored acceptance against every row it depends on. It returns ok=false
// when the acceptance is valid but does not authorize the checkpoint now.
func resolveProof(tx RecoveryTransaction, state State, acc RecoveryAcceptance, now time.Time) (recoveryProof, bool, error) {
	skip := recoveryProof{}
	if err := acc.Validate(); err != nil {
		return skip, false, err
	}
	if acc.LineageID != state.ID || acc.RevokedAt != nil || acc.AcceptedAt.After(now) {
		return skip, false, nil
	}

	task, err := tx.RecoveryTask(acc.TaskID)
	if err != nil {
		return skip, false, missingIsMalformed(err, "acceptance names a missing task")
	}
	if err := task.Validate(); err != nil {
		return skip, false, err
	}
	if task.State != RecoveryTaskAccepted || task.AcceptanceID != acc.ID || task.ReportSHA256 != acc.ReportSHA256 {
		return skip, false, nil
	}
	if task.LineageID != state.ID || task.CheckpointID != acc.CheckpointID || task.VerifierID != acc.VerifierID ||
		task.KeyID != acc.KeyID || task.ProfileID != acc.ProfileID || task.ProfileVersion != acc.ProfileVersion {
		return skip, false, nil
	}
	b := task.Challenge.Binding

	key, err := tx.RecoveryTrustKey(acc.KeyID)
	if err != nil {
		return skip, false, missingIsMalformed(err, "acceptance names a missing trust key")
	}
	if err := key.Validate(); err != nil {
		return skip, false, err
	}
	if key.RevokedAt != nil || key.ID != acc.KeyID || key.VerifierID != task.VerifierID ||
		!slices.Contains(key.RepoKeys, state.RepoKey) || !slices.Contains(key.TargetDeviceIDs, b.Target.Runtime.DeviceID) {
		return skip, false, nil
	}

	profile, err := tx.RecoveryProfile(acc.ProfileID, acc.ProfileVersion)
	if err != nil {
		return skip, false, missingIsMalformed(err, "acceptance names a missing profile")
	}
	if err := profile.Validate(); err != nil {
		return skip, false, err
	}
	if !profile.Enabled || profile.RevokedAt != nil || profile.ID != acc.ProfileID || profile.Version != acc.ProfileVersion ||
		profile.RulesVersion != task.Challenge.RulesVersion || profile.Agent != b.Agent.Name ||
		profile.AgentVersion != b.Agent.Version || profile.AgentBinarySHA256 != b.Agent.BinarySHA256 ||
		profile.TargetOS != b.Target.OS ||
		!slices.Contains(profile.SourceAdapterVersions, b.NativeCut.AdapterVersion) ||
		!slices.Contains(profile.SourceAdapterVersions, b.TargetCut.AdapterVersion) {
		return skip, false, nil
	}

	// The target must still be the device and generation that was signed. A replaced runtime or a
	// changed copy descriptor therefore stops authorizing without deleting the acceptance.
	currentRuntime, err := tx.Runtime(b.Target.Runtime.DeviceID)
	if errors.Is(err, ErrMissing) {
		return skip, false, nil
	}
	if err != nil {
		return skip, false, err
	}
	if currentRuntime != b.Target.Runtime {
		return skip, false, nil
	}
	currentCopy, err := tx.Copy(b.Target.Copy.ID)
	if errors.Is(err, ErrMissing) {
		return skip, false, nil
	}
	if err != nil {
		return skip, false, err
	}
	if currentCopy != b.Target.Copy {
		return skip, false, nil
	}

	digest, err := ReportSHA256(acc.Attestation.Report)
	if err != nil {
		return skip, false, err
	}
	if digest != task.ReportSHA256 {
		return skip, false, nil
	}
	// The stored attestation is checked against the server challenge and the resolved key, at the
	// time it was accepted. A later clock does not expire a historical acceptance.
	verdict, err := acc.Attestation.Verify(task.Challenge, key.PublicKey, acc.AcceptedAt)
	if err != nil {
		return skip, false, fmt.Errorf("%w: stored attestation %q does not verify: %w", ErrRecoveryInvalid, acc.ID, err)
	}
	if !verdict.Authentic || !verdict.Passed {
		return skip, false, nil
	}

	cp, ok := state.Checkpoints[acc.CheckpointID]
	if !ok || cp.ID != acc.CheckpointID || cp.Archived || cp.Code == nil ||
		cp.Manifest != b.ManifestSHA256 || cp.NativeCut != b.NativeCut || cp.CoversThrough != b.CoversThrough ||
		!sameCodeBinding(cp.Code, b.Code) {
		return skip, false, nil
	}
	return recoveryProof{
		acceptanceID:  acc.ID,
		checkpointID:  cp.ID,
		manifest:      cp.Manifest,
		nativeCut:     cp.NativeCut,
		coversThrough: cp.CoversThrough,
		code:          *cp.Code,
		target:        b.Target.Runtime,
		targetCopy:    b.Target.Copy,
	}, true, nil
}

// missingIsMalformed reports a row that an acceptance names but the store lacks as malformed state.
// Any other read error passes through unchanged.
func missingIsMalformed(err error, msg string) error {
	if errors.Is(err, ErrMissing) {
		return recoveryErr(msg)
	}
	return err
}

// sameCodeBinding compares two code bindings by value. A nil binding matches nothing.
func sameCodeBinding(a, b *CodeBinding) bool {
	return a != nil && b != nil && *a == *b
}

// covers reports whether cp has this proof's exact checkpoint identity. The stored label is not
// part of that identity.
func (p recoveryProof) covers(cp Checkpoint) bool {
	return cp.Code != nil && !cp.Archived && cp.ID == p.checkpointID && cp.Manifest == p.manifest &&
		cp.NativeCut == p.nativeCut && cp.CoversThrough == p.coversThrough && *cp.Code == p.code
}

// Allows reports whether a resolved proof backs cp's exact identity for some current target. It
// does not authorize an arbitrary target or a handoff. Use AllowsTarget for that.
func (s RecoveryProofSet) Allows(cp Checkpoint) bool {
	for _, p := range s.entries {
		if p.covers(cp) {
			return true
		}
	}
	return false
}

// AllowsTarget reports whether cp was verified as resumed on exactly this runtime and this copy
// descriptor. A proof for another device or copy never applies here.
func (s RecoveryProofSet) AllowsTarget(cp Checkpoint, target Runtime, copy Copy) bool {
	for _, p := range s.entries {
		if p.covers(cp) && p.target == target && p.targetCopy == copy {
			return true
		}
	}
	return false
}

// AllowsRuntime reports whether cp was verified as resumed on exactly this runtime with some
// signed, registered copy. The storage start-intent path uses it while the physical copy is still
// being chosen. It never authorizes a copy, so reserve and activate must use AllowsTarget.
func (s RecoveryProofSet) AllowsRuntime(cp Checkpoint, target Runtime) bool {
	for _, p := range s.entries {
		if p.covers(cp) && p.target == target {
			return true
		}
	}
	return false
}

// Targets returns the exact runtime/copy pairs that accepted evidence backs for cp, with the
// acceptance IDs grouped under each target. It is typed display metadata, sorted deterministically,
// and grants nothing.
func (s RecoveryProofSet) Targets(cp Checkpoint) []RecoveryTarget {
	index := map[recoveryTargetKey]int{}
	var out []RecoveryTarget
	for _, p := range s.entries {
		if !p.covers(cp) {
			continue
		}
		key := recoveryTargetKey{runtime: p.target, copy: p.targetCopy}
		if i, ok := index[key]; ok {
			out[i].EvidenceIDs = append(out[i].EvidenceIDs, p.acceptanceID)
			continue
		}
		index[key] = len(out)
		out = append(out, RecoveryTarget{Runtime: p.target, Copy: p.targetCopy, EvidenceIDs: []string{p.acceptanceID}})
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		switch {
		case a.Runtime.DeviceID != b.Runtime.DeviceID:
			return a.Runtime.DeviceID < b.Runtime.DeviceID
		case a.Runtime.ID != b.Runtime.ID:
			return a.Runtime.ID < b.Runtime.ID
		case a.Runtime.Generation != b.Runtime.Generation:
			return a.Runtime.Generation < b.Runtime.Generation
		case a.Runtime.MachineID != b.Runtime.MachineID:
			return a.Runtime.MachineID < b.Runtime.MachineID
		case a.Copy.ID != b.Copy.ID:
			return a.Copy.ID < b.Copy.ID
		case a.Copy.DeviceID != b.Copy.DeviceID:
			return a.Copy.DeviceID < b.Copy.DeviceID
		case a.Copy.HomeID != b.Copy.HomeID:
			return a.Copy.HomeID < b.Copy.HomeID
		case a.Copy.FileInstanceID != b.Copy.FileInstanceID:
			return a.Copy.FileInstanceID < b.Copy.FileInstanceID
		case a.Copy.NativeKey != b.Copy.NativeKey:
			return a.Copy.NativeKey < b.Copy.NativeKey
		default:
			return a.Copy.LineageID < b.Copy.LineageID
		}
	})
	return out
}

// recoveryTargetKey groups entries that name the same exact signed target.
type recoveryTargetKey struct {
	runtime Runtime
	copy    Copy
}

// EvidenceIDs returns the acceptance IDs that back cp, in the order the store returned them. It is
// metadata for audit and display. It grants nothing.
func (s RecoveryProofSet) EvidenceIDs(cp Checkpoint) []string {
	var ids []string
	for _, p := range s.entries {
		if p.covers(cp) {
			ids = append(ids, p.acceptanceID)
		}
	}
	return ids
}

// EffectiveRecoverability derives a read-model label from independent accepted
// evidence, not from the immutable stored claim. A partial package can have a
// verified effective status; a bare verified claim still displays as partial.
// This never changes the checkpoint or any stored JSON.
func (s RecoveryProofSet) EffectiveRecoverability(cp Checkpoint) string {
	if s.Allows(cp) {
		return "verified"
	}
	if cp.Recoverability == "verified" {
		return "partial"
	}
	return cp.Recoverability
}
