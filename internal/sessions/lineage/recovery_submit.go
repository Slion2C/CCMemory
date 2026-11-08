package lineage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"
	"time"
)

// Reason codes for terminal receipts. Each is a fixed string. None echoes an input, a path or an
// error message.
const (
	submitCodeFailed     = "resume-failed"
	submitCodeUnproven   = "resume-unproven"
	submitCodeFactsUnmet = "resume-facts-unmet"
	submitCodePackageErr = "package-verify-failed"
	submitCodePolicy     = "policy-changed"
	submitCodeRuntime    = "runtime-changed"
	submitCodeHead       = "head-changed"
	submitCodePackage    = "package-changed"
)

// submitSnapshot holds what the package callback reads. The first transaction reads it and writes
// nothing.
type submitSnapshot struct {
	state  State
	source Copy
	cp     Checkpoint
}

// SubmitAttestation records a verifier's signed report for an issued task. It returns ErrUnsupported
// unless the service is enabled and VerifyPackage is set. A report that fails authentication, shape,
// verifier or caller checks returns an error and consumes nothing. A signed failed, unproven, or
// incomplete-pass report is stored as a terminal receipt. A signed pass is stored as accepted only
// after VerifyPackage runs outside the writer transaction and the final transaction rechecks every
// binding. Any change found in that recheck stores a rejected receipt instead. A repeat of a stored
// report returns its receipt. A different report for a finished task returns ErrConflict.
func (s *RecoveryService) SubmitAttestation(ctx context.Context, caller Caller, att RecoveryAttestation) (RecoveryTask, error) {
	if !s.serviceEnabled() || s.opts.VerifyPackage == nil {
		return RecoveryTask{}, ErrUnsupported
	}
	if err := att.Report.Validate(); err != nil {
		return RecoveryTask{}, err
	}
	digest, err := ReportSHA256(att.Report)
	if err != nil {
		return RecoveryTask{}, err
	}
	taskID := att.Report.Challenge.TaskID
	received := s.opts.Now().UTC()

	var out RecoveryTask
	var snap *submitSnapshot
	err = s.transaction(ctx, func(tx RecoveryTransaction) error {
		var err error
		out, snap, err = s.submitDecide(tx, caller, att, digest, received)
		return err
	})
	if err != nil || snap == nil {
		return out, err
	}

	pkg, verr := s.verifyRecoveryPackage(ctx, snap.state, snap.source, snap.cp)
	switch {
	case verr == nil:
		err = s.transaction(ctx, func(tx RecoveryTransaction) error {
			var err error
			out, err = s.submitFinal(tx, taskID, digest, att, pkg, received)
			return err
		})
		return out, err
	case ctx.Err() != nil:
		// The check was cut short, not failed. The nonce stays unused, so the caller may retry.
		return RecoveryTask{}, ctx.Err()
	}
	// A failed check is recorded as unproven. Its error text is dropped, so no path reaches the caller.
	err = s.transaction(ctx, func(tx RecoveryTransaction) error {
		task, err := tx.RecoveryTask(taskID)
		if err != nil {
			return err
		}
		if task.State != RecoveryTaskIssued {
			out, err = submitReceipt(task, digest)
			return err
		}
		out, err = s.submitFinish(tx, task, RecoveryTaskUnproven, submitCodePackageErr, digest, "")
		return err
	})
	return out, err
}

// submitDecide is the first transaction. It returns a terminal receipt, or the snapshot the package
// callback needs when the signed report passed.
func (s *RecoveryService) submitDecide(tx RecoveryTransaction, caller Caller, att RecoveryAttestation, digest string, received time.Time) (RecoveryTask, *submitSnapshot, error) {
	task, err := tx.RecoveryTask(att.Report.Challenge.TaskID)
	if err != nil {
		return RecoveryTask{}, nil, err
	}
	state, err := tx.State(task.LineageID)
	if err != nil {
		return RecoveryTask{}, nil, err
	}
	if !submitMayUse(caller, state.RepoKey, task.Challenge.Binding.Target.Runtime.DeviceID) {
		return RecoveryTask{}, nil, ErrForbidden
	}
	key, err := tx.RecoveryTrustKey(task.KeyID)
	if err != nil {
		return RecoveryTask{}, nil, err
	}
	if att.Report.VerifierID != task.VerifierID || key.VerifierID != task.VerifierID {
		return RecoveryTask{}, nil, recoveryErr("attestation verifier differs from the task verifier")
	}
	if task.State != RecoveryTaskIssued {
		// A replay is checked at the issue time, so it still matches after the challenge expires.
		if _, err := att.Verify(task.Challenge, key.PublicKey, task.Challenge.IssuedAt); err != nil {
			return RecoveryTask{}, nil, err
		}
		out, err := submitReceipt(task, digest)
		return out, nil, err
	}
	verdict, err := att.Verify(task.Challenge, key.PublicKey, received)
	if err != nil {
		return RecoveryTask{}, nil, err
	}
	switch {
	case att.Report.Outcome == OutcomeFailed:
		out, err := s.submitFinish(tx, task, RecoveryTaskFailed, submitCodeFailed, digest, "")
		return out, nil, err
	case att.Report.Outcome == OutcomeUnproven:
		out, err := s.submitFinish(tx, task, RecoveryTaskUnproven, submitCodeUnproven, digest, "")
		return out, nil, err
	case !verdict.Passed:
		out, err := s.submitFinish(tx, task, RecoveryTaskUnproven, submitCodeFactsUnmet, digest, "")
		return out, nil, err
	}
	reason, source, cp, err := submitReview(tx, state, task, nil)
	if err != nil {
		return RecoveryTask{}, nil, err
	}
	if reason != "" {
		out, err := s.submitFinish(tx, task, RecoveryTaskRejected, reason, digest, "")
		return out, nil, err
	}
	return task, &submitSnapshot{state: state, source: source, cp: cp}, nil
}

// submitFinal is the second transaction, run after the package callback. It rechecks every binding,
// then stores the acceptance before the task finishes, and pins the objects in the same transaction.
func (s *RecoveryService) submitFinal(tx RecoveryTransaction, taskID, digest string, att RecoveryAttestation, pkg RecoveryPackage, received time.Time) (RecoveryTask, error) {
	task, err := tx.RecoveryTask(taskID)
	if err != nil {
		return RecoveryTask{}, err
	}
	if task.State != RecoveryTaskIssued {
		return submitReceipt(task, digest)
	}
	state, err := tx.State(task.LineageID)
	if err != nil {
		return RecoveryTask{}, err
	}
	reason, _, cp, err := submitReview(tx, state, task, &pkg)
	if err != nil {
		return RecoveryTask{}, err
	}
	if reason != "" {
		return s.submitFinish(tx, task, RecoveryTaskRejected, reason, digest, "")
	}
	acc := submitAcceptance(task, att, digest, received)
	if err := tx.PutRecoveryAcceptance(acc); err != nil {
		return RecoveryTask{}, err
	}
	out, err := s.submitFinish(tx, task, RecoveryTaskAccepted, "", digest, acc.ID)
	if err != nil {
		return RecoveryTask{}, err
	}
	if err := tx.PinRecovery(acc.ID, task.LineageID, submitObjects(cp)); err != nil {
		return RecoveryTask{}, err
	}
	return out, nil
}

// submitReview compares the stored policy, runtime, head and checkpoint with the challenge. It returns
// a fixed reason for the first change it finds, or "" when nothing changed. With a package, it also
// checks the package facts and the ownership of every object by the source copy.
func submitReview(tx RecoveryTransaction, state State, task RecoveryTask, pkg *RecoveryPackage) (string, Copy, Checkpoint, error) {
	b := task.Challenge.Binding
	key, err := tx.RecoveryTrustKey(task.KeyID)
	if err != nil {
		return "", Copy{}, Checkpoint{}, err
	}
	profile, err := tx.RecoveryProfile(task.ProfileID, task.ProfileVersion)
	if err != nil {
		return "", Copy{}, Checkpoint{}, err
	}
	if key.RevokedAt != nil || !profile.Enabled || profile.RevokedAt != nil || profile.RulesVersion != task.Challenge.RulesVersion {
		return submitCodePolicy, Copy{}, Checkpoint{}, nil
	}
	rt, err := tx.Runtime(b.Target.Runtime.DeviceID)
	switch {
	case errors.Is(err, ErrMissing), err == nil && rt != b.Target.Runtime:
		return submitCodeRuntime, Copy{}, Checkpoint{}, nil
	case err != nil:
		return "", Copy{}, Checkpoint{}, err
	}
	cp, ok := state.Checkpoints[task.CheckpointID]
	switch {
	case !ok || cp.Archived || cp.Manifest != b.ManifestSHA256 || !submitSameCode(cp.Code, b.Code):
		return submitCodePackage, Copy{}, Checkpoint{}, nil
	case cp.CoversThrough != b.CoversThrough || cp.NativeCut != b.NativeCut:
		return submitCodeHead, Copy{}, Checkpoint{}, nil
	}
	source, err := tx.Copy(cp.Claim.CopyID)
	if errors.Is(err, ErrMissing) {
		return submitCodePackage, Copy{}, Checkpoint{}, nil
	}
	if err != nil {
		return "", Copy{}, Checkpoint{}, err
	}
	for _, sha := range submitObjects(cp) {
		owned, err := tx.ObjectOwned(state, source, sha, -1, "")
		if err != nil {
			return "", Copy{}, Checkpoint{}, err
		}
		if !owned {
			return submitCodePackage, source, cp, nil
		}
	}
	if pkg != nil && !submitPackageFits(*pkg, profile, b) {
		return submitCodePackage, source, cp, nil
	}
	return "", source, cp, nil
}

// submitPackageFits checks the facts the verifier reported against the profile and the binding.
func submitPackageFits(pkg RecoveryPackage, p RecoveryProfile, b RecoveryBinding) bool {
	return pkg.OriginalSessionID == b.OriginalSessionID &&
		pkg.Agent == b.Agent.Name && pkg.Agent == p.Agent &&
		pkg.SessionScope == p.SessionScope &&
		pkg.SourceAdapterVersion == b.NativeCut.AdapterVersion &&
		slices.Contains(p.SourceAdapterVersions, pkg.SourceAdapterVersion)
}

// submitObjects lists the CAS objects a checkpoint depends on, the same set that Pin covers.
func submitObjects(cp Checkpoint) []string {
	objects := append([]string{cp.Manifest}, cp.Objects...)
	if cp.Code != nil {
		objects = append(objects, cp.Code.ManifestSHA256, cp.Code.BundleSHA256)
	}
	return objects
}

func submitSameCode(a, b *CodeBinding) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// submitMayUse admits a caller with a principal, a grant for the repo, and either administrator
// rights or the task's target device.
func submitMayUse(c Caller, repo, targetDevice string) bool {
	if !allowed(c, repo) {
		return false
	}
	return c.Admin || (c.DeviceID != "" && c.DeviceID == targetDevice)
}

// submitReceipt answers a report for a task that already finished. The stored receipt is returned
// only when it carries the same report digest. Any other case is a conflict.
func submitReceipt(task RecoveryTask, digest string) (RecoveryTask, error) {
	if task.State == RecoveryTaskIssued || task.ReportSHA256 != digest {
		return RecoveryTask{}, ErrConflict
	}
	return task, nil
}

// submitFinish moves an issued task to a terminal state. The compare-and-set runs in the caller's
// transaction, so it must apply, and a failure to apply is a conflict.
func (s *RecoveryService) submitFinish(tx RecoveryTransaction, task RecoveryTask, state, code, digest, acceptanceID string) (RecoveryTask, error) {
	at := s.opts.Now().UTC()
	next := task
	next.State = state
	next.FinishedAt = &at
	next.ReportSHA256 = digest
	next.ErrorCode = code
	next.AcceptanceID = acceptanceID
	ok, err := tx.FinishRecoveryTask(next, RecoveryTaskIssued)
	if err != nil {
		return RecoveryTask{}, err
	}
	if !ok {
		return RecoveryTask{}, ErrConflict
	}
	return next, nil
}

// submitAcceptance builds the acceptance for a signed pass. Its ID comes from the task ID, so a retry
// names the same row.
func submitAcceptance(task RecoveryTask, att RecoveryAttestation, digest string, received time.Time) RecoveryAcceptance {
	sum := sha256.Sum256([]byte("recovery-acceptance\x00" + task.ID))
	return RecoveryAcceptance{
		ID:             "acc-" + hex.EncodeToString(sum[:16]),
		TaskID:         task.ID,
		LineageID:      task.LineageID,
		CheckpointID:   task.CheckpointID,
		VerifierID:     task.VerifierID,
		KeyID:          task.KeyID,
		ProfileID:      task.ProfileID,
		ProfileVersion: task.ProfileVersion,
		ReportSHA256:   digest,
		Attestation:    att,
		AcceptedAt:     received,
	}
}

// Task returns one recovery task with its full challenge. The caller needs a grant for the lineage's
// repo, and must be an administrator or the task's target device.
func (s *RecoveryService) Task(ctx context.Context, caller Caller, id string) (RecoveryTask, error) {
	if !validID(id) {
		return RecoveryTask{}, recoveryErr("recovery identifier is invalid")
	}
	var out RecoveryTask
	err := s.transaction(ctx, func(tx RecoveryTransaction) error {
		task, err := tx.RecoveryTask(id)
		if err != nil {
			return err
		}
		state, err := tx.State(task.LineageID)
		if err != nil {
			return err
		}
		if !submitMayUse(caller, state.RepoKey, task.Challenge.Binding.Target.Runtime.DeviceID) {
			return ErrForbidden
		}
		out = task
		return nil
	})
	return out, err
}

// Tasks lists the tasks of one lineage. An administrator sees every task. Any other caller sees only
// the tasks whose target device is the caller's device. The list carries metadata only, so each
// nonce is removed.
func (s *RecoveryService) Tasks(ctx context.Context, caller Caller, lineageID string) ([]RecoveryTask, error) {
	if !validID(lineageID) {
		return nil, recoveryErr("recovery identifier is invalid")
	}
	var out []RecoveryTask
	err := s.transaction(ctx, func(tx RecoveryTransaction) error {
		state, err := tx.State(lineageID)
		if err != nil {
			return err
		}
		if !allowed(caller, state.RepoKey) {
			return ErrForbidden
		}
		device := ""
		if !caller.Admin {
			if caller.DeviceID == "" {
				return ErrForbidden
			}
			device = caller.DeviceID
		}
		tasks, err := tx.RecoveryTasks(lineageID, device)
		if err != nil {
			return err
		}
		for i := range tasks {
			tasks[i].Challenge.Nonce = nil
		}
		out = tasks
		return nil
	})
	return out, err
}
