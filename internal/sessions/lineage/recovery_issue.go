package lineage

import (
	"context"
	"encoding/hex"
	"io"
	"reflect"
	"time"
)

// RecoveryIssueRequest describes an isolated, already prepared verification
// target. It is not permission to register a normal copy or activate a Run.
type RecoveryIssueRequest struct {
	LineageID      string        `json:"lineageId"`
	CheckpointID   string        `json:"checkpointId"`
	KeyID          string        `json:"keyId"`
	ProfileID      string        `json:"profileId"`
	ProfileVersion string        `json:"profileVersion"`
	Target         TargetRuntime `json:"target"`
	TargetCut      NativeCut     `json:"targetCut"`
	TTL            time.Duration `json:"-"`
}

type recoveryIssueSnapshot struct {
	state      State
	copy       Copy
	checkpoint Checkpoint
	key        RecoveryTrustKey
	profile    RecoveryProfile
}

func issueScopeContains(scope []string, value string) bool {
	for _, entry := range scope {
		if entry == value {
			return true
		}
	}
	return false
}

func issueSnapshot(tx RecoveryTransaction, caller Caller, req RecoveryIssueRequest) (recoveryIssueSnapshot, error) {
	var out recoveryIssueSnapshot
	state, err := tx.RecoveryState(req.LineageID)
	if err != nil {
		return out, err
	}
	if !allowed(caller, state.RepoKey) {
		return out, ErrForbidden
	}
	cp, ok := state.Checkpoints[req.CheckpointID]
	if !ok {
		return out, ErrMissing
	}
	if cp.Archived || cp.Code == nil || cp.CoversThrough != state.HistoryHead {
		return out, ErrCheckpointLag
	}
	copy, err := tx.Copy(cp.Claim.CopyID)
	if err != nil {
		return out, err
	}
	if copy.LineageID != state.ID {
		return out, ErrConflict
	}
	key, err := tx.RecoveryTrustKey(req.KeyID)
	if err != nil {
		return out, err
	}
	profile, err := tx.RecoveryProfile(req.ProfileID, req.ProfileVersion)
	if err != nil {
		return out, err
	}
	if key.RevokedAt != nil || profile.RevokedAt != nil || !profile.Enabled {
		return out, ErrUnsupported
	}
	if !issueScopeContains(key.RepoKeys, state.RepoKey) || !issueScopeContains(key.TargetDeviceIDs, req.Target.Runtime.DeviceID) {
		return out, ErrForbidden
	}
	current, err := tx.Runtime(req.Target.Runtime.DeviceID)
	if err != nil {
		return out, err
	}
	if current != req.Target.Runtime {
		return out, ErrFenced
	}
	if req.Target.OS != profile.TargetOS || req.Target.Copy.DeviceID != current.DeviceID || req.Target.Copy.LineageID != state.ID {
		return out, ErrConflict
	}
	if req.Target.Copy.NativeKey != "" && req.Target.Copy.NativeKey != copy.NativeKey {
		return out, ErrConflict
	}
	versionAllowed := false
	for _, version := range profile.SourceAdapterVersions {
		versionAllowed = versionAllowed || version == cp.NativeCut.AdapterVersion
	}
	if !versionAllowed {
		return out, ErrUnsupported
	}
	// Detach slices and the code pointer before the out-of-transaction callback.
	cp.Objects = append([]string(nil), cp.Objects...)
	code := *cp.Code
	cp.Code = &code
	out = recoveryIssueSnapshot{state: state, copy: copy, checkpoint: cp, key: key, profile: profile}
	return out, nil
}

func issueOwnsPackage(tx RecoveryTransaction, state State, copy Copy, cp Checkpoint) error {
	shas := append([]string{cp.Manifest}, cp.Objects...)
	if cp.Code != nil {
		shas = append(shas, cp.Code.ManifestSHA256, cp.Code.BundleSHA256)
	}
	for _, sha := range shas {
		if !ValidHash(sha) {
			return ErrRecoveryInvalid
		}
		owned, err := tx.ObjectOwned(state, copy, sha, -1, "")
		if err != nil {
			return err
		}
		if !owned {
			return ErrForbidden
		}
	}
	return nil
}

// IssueChallenge generates all nonce/marker fields on the server. Structural
// package verification is deliberately outside SQLite's writer transaction.
func (s *RecoveryService) IssueChallenge(ctx context.Context, caller Caller, req RecoveryIssueRequest) (RecoveryTask, error) {
	if !s.serviceEnabled() || s.opts.VerifyPackage == nil {
		return RecoveryTask{}, ErrUnsupported
	}
	if caller.Principal == "" || !caller.Admin {
		return RecoveryTask{}, ErrForbidden
	}
	if !validID(req.LineageID) || !validID(req.CheckpointID) || !validID(req.KeyID) || !validID(req.ProfileID) || !validID(req.ProfileVersion) {
		return RecoveryTask{}, ErrRecoveryInvalid
	}
	if req.TTL == 0 {
		req.TTL = 15 * time.Minute
	}
	if req.TTL <= 0 || req.TTL > time.Hour {
		return RecoveryTask{}, ErrRecoveryInvalid
	}
	var initial recoveryIssueSnapshot
	if err := s.transaction(ctx, func(tx RecoveryTransaction) error {
		var err error
		initial, err = issueSnapshot(tx, caller, req)
		return err
	}); err != nil {
		return RecoveryTask{}, err
	}
	pkg, err := s.verifyRecoveryPackage(ctx, initial.state, initial.copy, initial.checkpoint)
	if err != nil {
		if ctx.Err() != nil {
			return RecoveryTask{}, ctx.Err()
		}
		return RecoveryTask{}, recoveryErr("package verification failed")
	}
	if pkg.OriginalSessionID == "" || pkg.Agent != initial.profile.Agent || pkg.SourceAdapterVersion != initial.checkpoint.NativeCut.AdapterVersion || pkg.SessionScope != initial.profile.SessionScope {
		return RecoveryTask{}, ErrUnsupported
	}
	if err := ctx.Err(); err != nil {
		return RecoveryTask{}, err
	}
	var random [48]byte
	if _, err := io.ReadFull(s.opts.Random, random[:]); err != nil {
		return RecoveryTask{}, err
	}
	id := "verify-" + hex.EncodeToString(random[32:])
	nonce := append([]byte(nil), random[:32]...)
	marker := "CCMEMORY_VERIFY_" + hex.EncodeToString(nonce)
	var task RecoveryTask
	err = s.transaction(ctx, func(tx RecoveryTransaction) error {
		current, err := issueSnapshot(tx, caller, req)
		if err != nil {
			return err
		}
		if !SameCheckpointContent(current.checkpoint, initial.checkpoint) || current.state.HistoryHead != initial.state.HistoryHead || !reflect.DeepEqual(current.copy, initial.copy) || !reflect.DeepEqual(current.key, initial.key) || !reflect.DeepEqual(current.profile, initial.profile) {
			return ErrConflict
		}
		if err := issueOwnsPackage(tx, current.state, current.copy, current.checkpoint); err != nil {
			return err
		}
		now := s.opts.Now().UTC()
		target := req.Target
		if target.Copy.NativeKey == "" {
			target.Copy.NativeKey = current.copy.NativeKey
		}
		challenge, err := NewRecoveryChallenge(RecoveryChallenge{
			TaskID: id, Nonce: nonce, IssuedAt: now, ExpiresAt: now.Add(req.TTL), RulesVersion: current.profile.RulesVersion, UserMarker: marker,
			Binding: RecoveryBinding{LineageID: current.state.ID, CheckpointID: current.checkpoint.ID, ManifestSHA256: current.checkpoint.Manifest, NativeCut: current.checkpoint.NativeCut, CoversThrough: current.checkpoint.CoversThrough, Code: current.checkpoint.Code, OriginalSessionID: pkg.OriginalSessionID, Target: target, Agent: AgentIdentity{Name: current.profile.Agent, Version: current.profile.AgentVersion, BinarySHA256: current.profile.AgentBinarySHA256}, TargetCut: req.TargetCut},
		})
		if err != nil {
			return err
		}
		task = RecoveryTask{ID: id, LineageID: current.state.ID, CheckpointID: current.checkpoint.ID, VerifierID: current.key.VerifierID, KeyID: current.key.ID, ProfileID: current.profile.ID, ProfileVersion: current.profile.Version, Challenge: challenge, State: RecoveryTaskIssued, CreatedAt: now}
		return tx.PutRecoveryTask(task)
	})
	if err != nil {
		return RecoveryTask{}, err
	}
	return task, nil
}
