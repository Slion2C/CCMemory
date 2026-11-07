package sqlite

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"agentrepo/internal/sessions/lineage"
)

var _ lineage.RecoveryTransaction = (*protocolTx)(nil)

// maxRecoveryPins bounds the objects one acceptance can pin. It matches the bound on Pin.
const maxRecoveryPins = 4096

func invalidRecovery(msg string) error {
	return fmt.Errorf("%w: %s", lineage.ErrRecoveryInvalid, msg)
}

// decodeStrict rejects unknown fields and trailing data. A stored record that does not match this
// build's format fails closed, and nothing guesses at its meaning.
func decodeStrict(raw string, out any) error {
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil {
		return invalidRecovery("stored record does not decode: " + err.Error())
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return invalidRecovery("stored record has trailing data")
	}
	return nil
}

// recoveryRaw returns the stored JSON of one row. A missing row is lineage.ErrMissing.
func (t *protocolTx) recoveryRaw(query string, args ...any) (string, error) {
	var raw string
	err := t.tx.QueryRowContext(t.ctx, query, args...).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return "", lineage.ErrMissing
	}
	return raw, err
}

func (t *protocolTx) recoveryRead(out any, query string, args ...any) error {
	raw, err := t.recoveryRaw(query, args...)
	if err != nil {
		return err
	}
	return decodeStrict(raw, out)
}

// recoveryRows reads every row of a list query before it returns, so the transaction has no open
// cursor when the caller runs its next query.
func recoveryRows[T any](t *protocolTx, query string, args ...any) ([]T, error) {
	rows, err := t.tx.QueryContext(t.ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []T{}
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var v T
		if err := decodeStrict(raw, &v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// conflictOnUnique maps a UNIQUE violation to lineage.ErrConflict. Any other error is returned as it is.
func conflictOnUnique(err error) error {
	if err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed") {
		return lineage.ErrConflict
	}
	return err
}

// putOnce stores a record that cannot change under its key. The lookup, and the insert when the key
// is free, run in the same single-writer transaction, so the check cannot race another write. An
// exact repeat of the stored canonical JSON returns nil. Other content under that key is a conflict.
func (t *protocolTx) putOnce(lookup, canonical string, insert func() error, args ...any) error {
	var stored string
	err := t.tx.QueryRowContext(t.ctx, lookup, args...).Scan(&stored)
	if err == nil {
		if stored == canonical {
			return nil
		}
		return lineage.ErrConflict
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	return insert()
}

// appendRevocation writes one audit row. Storage has no update or delete path for this table.
func (t *protocolTx) appendRevocation(kind, target, version, lineageID string, at time.Time, reason string) error {
	_, err := t.tx.ExecContext(t.ctx, `INSERT INTO protocol_recovery_revocations(kind,target_id,target_version,lineage_id,revoked_at,reason) VALUES(?,?,?,?,?,?)`,
		kind, target, version, lineageID, stamp(at), reason)
	return err
}

func validRevocation(now time.Time, reason string) error {
	if now.IsZero() {
		return invalidRecovery("revocation needs a time")
	}
	if strings.TrimSpace(reason) == "" || len(reason) > 256 || strings.ContainsAny(reason, "\x00\r\n") {
		return invalidRecovery("revocation needs a short reason")
	}
	return nil
}

// RecoveryState returns the lineage as stored. Unlike State, it does not normalize the label.
func (t *protocolTx) RecoveryState(id string) (lineage.State, error) {
	var s lineage.State
	err := t.read(&s, `SELECT state_json FROM protocol_lineages WHERE lineage_id=?`, id)
	return s, err
}

func (t *protocolTx) RecoveryTrustKey(id string) (lineage.RecoveryTrustKey, error) {
	var k lineage.RecoveryTrustKey
	err := t.recoveryRead(&k, `SELECT state_json FROM protocol_recovery_trust_keys WHERE key_id=?`, id)
	return k, err
}

func (t *protocolTx) PutRecoveryTrustKey(key lineage.RecoveryTrustKey) error {
	raw, err := key.Canonical()
	if err != nil {
		return err
	}
	return t.putOnce(`SELECT state_json FROM protocol_recovery_trust_keys WHERE key_id=?`, string(raw), func() error {
		_, err := t.tx.ExecContext(t.ctx, `INSERT INTO protocol_recovery_trust_keys(key_id,verifier_id,public_key,state_json) VALUES(?,?,?,?)`,
			key.ID, key.VerifierID, key.PublicKey, string(raw))
		return conflictOnUnique(err)
	}, key.ID)
}

func (t *protocolTx) RecoveryTrustKeys() ([]lineage.RecoveryTrustKey, error) {
	return recoveryRows[lineage.RecoveryTrustKey](t, `SELECT state_json FROM protocol_recovery_trust_keys ORDER BY key_id`)
}

func (t *protocolTx) RevokeRecoveryTrustKey(id string, now time.Time, reason string) error {
	if err := validRevocation(now, reason); err != nil {
		return err
	}
	raw, err := t.recoveryRaw(`SELECT state_json FROM protocol_recovery_trust_keys WHERE key_id=?`, id)
	if err != nil {
		return err
	}
	var k lineage.RecoveryTrustKey
	if err := decodeStrict(raw, &k); err != nil {
		return err
	}
	if k.RevokedAt != nil {
		return nil
	}
	revoked := now.UTC()
	k.RevokedAt = &revoked
	next, err := k.Canonical()
	if err != nil {
		return err
	}
	res, err := t.tx.ExecContext(t.ctx, `UPDATE protocol_recovery_trust_keys SET state_json=? WHERE key_id=? AND state_json=?`, string(next), id, raw)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return lineage.ErrConflict
	}
	return t.appendRevocation("trust_key", id, "", "", now, reason)
}

func (t *protocolTx) RecoveryProfile(id, version string) (lineage.RecoveryProfile, error) {
	var p lineage.RecoveryProfile
	err := t.recoveryRead(&p, `SELECT state_json FROM protocol_recovery_profiles WHERE profile_id=? AND profile_version=?`, id, version)
	return p, err
}

func (t *protocolTx) PutRecoveryProfile(profile lineage.RecoveryProfile) error {
	raw, err := profile.Canonical()
	if err != nil {
		return err
	}
	return t.putOnce(`SELECT state_json FROM protocol_recovery_profiles WHERE profile_id=? AND profile_version=?`, string(raw), func() error {
		_, err := t.tx.ExecContext(t.ctx, `INSERT INTO protocol_recovery_profiles(profile_id,profile_version,state_json) VALUES(?,?,?)`,
			profile.ID, profile.Version, string(raw))
		return conflictOnUnique(err)
	}, profile.ID, profile.Version)
}

func (t *protocolTx) RecoveryProfiles() ([]lineage.RecoveryProfile, error) {
	return recoveryRows[lineage.RecoveryProfile](t, `SELECT state_json FROM protocol_recovery_profiles ORDER BY profile_id, profile_version`)
}

func (t *protocolTx) RevokeRecoveryProfile(id, version string, now time.Time, reason string) error {
	if err := validRevocation(now, reason); err != nil {
		return err
	}
	raw, err := t.recoveryRaw(`SELECT state_json FROM protocol_recovery_profiles WHERE profile_id=? AND profile_version=?`, id, version)
	if err != nil {
		return err
	}
	var p lineage.RecoveryProfile
	if err := decodeStrict(raw, &p); err != nil {
		return err
	}
	if p.RevokedAt != nil {
		return nil
	}
	revoked := now.UTC()
	p.RevokedAt = &revoked
	next, err := p.Canonical()
	if err != nil {
		return err
	}
	res, err := t.tx.ExecContext(t.ctx, `UPDATE protocol_recovery_profiles SET state_json=? WHERE profile_id=? AND profile_version=? AND state_json=?`, string(next), id, version, raw)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return lineage.ErrConflict
	}
	return t.appendRevocation("profile", id, version, "", now, reason)
}

func (t *protocolTx) RecoveryTask(id string) (lineage.RecoveryTask, error) {
	var task lineage.RecoveryTask
	err := t.recoveryRead(&task, `SELECT state_json FROM protocol_recovery_challenges WHERE task_id=?`, id)
	return task, err
}

// PutRecoveryTask issues a task. The key, profile, lineage and checkpoint must be usable, and the
// challenge must bind them exactly as they are stored.
func (t *protocolTx) PutRecoveryTask(task lineage.RecoveryTask) error {
	raw, err := task.Canonical()
	if err != nil {
		return err
	}
	return t.putOnce(`SELECT state_json FROM protocol_recovery_challenges WHERE task_id=?`, string(raw), func() error {
		if task.State != lineage.RecoveryTaskIssued {
			return fmt.Errorf("%w: a new task must be issued", lineage.ErrConflict)
		}
		if err := t.checkTaskIssuable(task); err != nil {
			return err
		}
		nonce := sha256.Sum256(task.Challenge.Nonce)
		_, err := t.tx.ExecContext(t.ctx, `INSERT INTO protocol_recovery_challenges(task_id,lineage_id,checkpoint_id,target_device_id,key_id,profile_id,profile_version,nonce_sha256,state,state_json) VALUES(?,?,?,?,?,?,?,?,?,?)`,
			task.ID, task.LineageID, task.CheckpointID, task.Challenge.Binding.Target.Runtime.DeviceID, task.KeyID, task.ProfileID, task.ProfileVersion,
			hex.EncodeToString(nonce[:]), lineage.RecoveryTaskIssued, string(raw))
		return conflictOnUnique(err)
	}, task.ID)
}

// checkTaskIssuable refuses a task whose key, profile, lineage or checkpoint is missing, unusable or
// different from what the challenge binds. It also refuses a target device outside the key's scope.
func (t *protocolTx) checkTaskIssuable(task lineage.RecoveryTask) error {
	key, err := t.RecoveryTrustKey(task.KeyID)
	if err != nil {
		return err
	}
	if key.VerifierID != task.VerifierID || key.RevokedAt != nil {
		return fmt.Errorf("%w: trust key is revoked or belongs to another verifier", lineage.ErrConflict)
	}
	profile, err := t.RecoveryProfile(task.ProfileID, task.ProfileVersion)
	if err != nil {
		return err
	}
	if !profile.Enabled || profile.RevokedAt != nil || profile.RulesVersion != task.Challenge.RulesVersion {
		return fmt.Errorf("%w: profile is disabled, revoked or uses other rules", lineage.ErrConflict)
	}
	st, err := t.RecoveryState(task.LineageID)
	if err != nil {
		return err
	}
	cp, ok := st.Checkpoints[task.CheckpointID]
	if !ok {
		return fmt.Errorf("%w: checkpoint", lineage.ErrMissing)
	}
	b := task.Challenge.Binding
	if b.ManifestSHA256 != cp.Manifest || b.NativeCut != cp.NativeCut || b.CoversThrough != cp.CoversThrough || !sameCodeBinding(b.Code, cp.Code) {
		return fmt.Errorf("%w: challenge does not match the stored checkpoint", lineage.ErrConflict)
	}
	if !slices.Contains(key.RepoKeys, st.RepoKey) || !slices.Contains(key.TargetDeviceIDs, b.Target.Runtime.DeviceID) {
		return fmt.Errorf("%w: lineage or target device is outside the trust key scope", lineage.ErrConflict)
	}
	return nil
}

func sameCodeBinding(a, b *lineage.CodeBinding) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// identityOf returns the canonical JSON of the issue-time fields only. A terminal update must
// leave this unchanged.
func identityOf(task lineage.RecoveryTask) (string, error) {
	task.State = lineage.RecoveryTaskIssued
	task.FinishedAt = nil
	task.ReportSHA256 = ""
	task.AcceptanceID = ""
	task.ErrorCode = ""
	raw, err := task.Canonical()
	return string(raw), err
}

// FinishRecoveryTask moves an issued task to a terminal state. It returns (false, nil) when another
// writer already moved the task.
func (t *protocolTx) FinishRecoveryTask(task lineage.RecoveryTask, expectedState string) (bool, error) {
	if expectedState != lineage.RecoveryTaskIssued {
		return false, fmt.Errorf("%w: only issued tasks can finish", lineage.ErrConflict)
	}
	if task.State == lineage.RecoveryTaskIssued {
		return false, invalidRecovery("finish needs a terminal state")
	}
	raw, err := task.Canonical()
	if err != nil {
		return false, err
	}
	stored, err := t.RecoveryTask(task.ID)
	if err != nil {
		return false, err
	}
	if stored.State != expectedState {
		return false, nil
	}
	want, err := identityOf(stored)
	if err != nil {
		return false, err
	}
	got, err := identityOf(task)
	if err != nil {
		return false, err
	}
	if want != got {
		return false, fmt.Errorf("%w: task identity changed", lineage.ErrConflict)
	}
	if task.State == lineage.RecoveryTaskAccepted {
		acc, err := t.RecoveryAcceptance(task.AcceptanceID)
		if err != nil {
			return false, err
		}
		if acc.TaskID != task.ID || acc.ReportSHA256 != task.ReportSHA256 || acc.RevokedAt != nil {
			return false, fmt.Errorf("%w: acceptance does not match the accepted task", lineage.ErrConflict)
		}
	}
	res, err := t.tx.ExecContext(t.ctx, `UPDATE protocol_recovery_challenges SET state=?, state_json=? WHERE task_id=? AND state=?`,
		task.State, string(raw), task.ID, expectedState)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return err == nil && n == 1, err
}

func (t *protocolTx) RecoveryTasks(lineageID, targetDevice string) ([]lineage.RecoveryTask, error) {
	return recoveryRows[lineage.RecoveryTask](t,
		`SELECT state_json FROM protocol_recovery_challenges WHERE lineage_id=? AND (?='' OR target_device_id=?) ORDER BY task_id`,
		lineageID, targetDevice, targetDevice)
}

func (t *protocolTx) RecoveryAcceptance(id string) (lineage.RecoveryAcceptance, error) {
	var a lineage.RecoveryAcceptance
	err := t.recoveryRead(&a, `SELECT state_json FROM protocol_recovery_acceptances WHERE acceptance_id=?`, id)
	return a, err
}

// PutRecoveryAcceptance stores an acceptance only after it authenticates against the task
// challenge and the stored key. The caller's verdict is not trusted.
func (t *protocolTx) PutRecoveryAcceptance(a lineage.RecoveryAcceptance) error {
	raw, err := a.Canonical()
	if err != nil {
		return err
	}
	return t.putOnce(`SELECT state_json FROM protocol_recovery_acceptances WHERE acceptance_id=?`, string(raw), func() error {
		var other string
		err := t.tx.QueryRowContext(t.ctx, `SELECT acceptance_id FROM protocol_recovery_acceptances WHERE task_id=?`, a.TaskID).Scan(&other)
		if err == nil {
			return lineage.ErrConflict
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err := t.authenticateAcceptance(a); err != nil {
			return err
		}
		target := a.Attestation.Report.Challenge.Binding.Target.Runtime.DeviceID
		_, err = t.tx.ExecContext(t.ctx, `INSERT INTO protocol_recovery_acceptances(acceptance_id,task_id,lineage_id,checkpoint_id,target_device_id,state_json) VALUES(?,?,?,?,?,?)`,
			a.ID, a.TaskID, a.LineageID, a.CheckpointID, target, string(raw))
		return conflictOnUnique(err)
	}, a.ID)
}

// authenticateAcceptance runs the attestation check against the stored task, key and profile.
func (t *protocolTx) authenticateAcceptance(a lineage.RecoveryAcceptance) error {
	task, err := t.RecoveryTask(a.TaskID)
	if err != nil {
		return err
	}
	if task.State != lineage.RecoveryTaskIssued {
		return fmt.Errorf("%w: task already finished", lineage.ErrConflict)
	}
	if task.LineageID != a.LineageID || task.CheckpointID != a.CheckpointID || task.VerifierID != a.VerifierID ||
		task.KeyID != a.KeyID || task.ProfileID != a.ProfileID || task.ProfileVersion != a.ProfileVersion {
		return fmt.Errorf("%w: acceptance does not match its task", lineage.ErrConflict)
	}
	key, err := t.RecoveryTrustKey(a.KeyID)
	if err != nil {
		return err
	}
	profile, err := t.RecoveryProfile(a.ProfileID, a.ProfileVersion)
	if err != nil {
		return err
	}
	if key.RevokedAt != nil || !profile.Enabled || profile.RevokedAt != nil {
		return fmt.Errorf("%w: trust key or profile is revoked or disabled", lineage.ErrConflict)
	}
	verdict, err := a.Attestation.Verify(task.Challenge, key.PublicKey, a.AcceptedAt)
	if err != nil {
		return fmt.Errorf("%w: %w", lineage.ErrRecoveryInvalid, err)
	}
	if !verdict.Authentic || !verdict.Passed {
		return invalidRecovery("attestation does not pass: " + strings.Join(verdict.Reasons, "; "))
	}
	return nil
}

func (t *protocolTx) RecoveryAcceptances(lineageID string) ([]lineage.RecoveryAcceptance, error) {
	return recoveryRows[lineage.RecoveryAcceptance](t, `SELECT state_json FROM protocol_recovery_acceptances WHERE lineage_id=? ORDER BY acceptance_id`, lineageID)
}

func (t *protocolTx) RevokeRecoveryAcceptance(id string, now time.Time, reason string) error {
	if err := validRevocation(now, reason); err != nil {
		return err
	}
	raw, err := t.recoveryRaw(`SELECT state_json FROM protocol_recovery_acceptances WHERE acceptance_id=?`, id)
	if err != nil {
		return err
	}
	var a lineage.RecoveryAcceptance
	if err := decodeStrict(raw, &a); err != nil {
		return err
	}
	if a.RevokedAt != nil {
		return nil
	}
	revoked := now.UTC()
	a.RevokedAt = &revoked
	next, err := a.Canonical()
	if err != nil {
		return err
	}
	res, err := t.tx.ExecContext(t.ctx, `UPDATE protocol_recovery_acceptances SET state_json=? WHERE acceptance_id=? AND state_json=?`, string(next), id, raw)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return lineage.ErrConflict
	}
	return t.appendRevocation("acceptance", id, "", a.LineageID, now, reason)
}

// PinRecovery retains the objects an acceptance depends on. Pins are kept after revocation, so
// revoking an acceptance never releases its evidence.
func (t *protocolTx) PinRecovery(acceptanceID, lineageID string, shas []string) error {
	acc, err := t.RecoveryAcceptance(acceptanceID)
	if err != nil {
		return err
	}
	if acc.LineageID != lineageID {
		return fmt.Errorf("%w: acceptance belongs to another lineage", lineage.ErrConflict)
	}
	if len(shas) > maxRecoveryPins {
		return fmt.Errorf("%w: too many recovery pins", lineage.ErrConflict)
	}
	for _, sha := range shas {
		if !lineage.ValidHash(sha) {
			return fmt.Errorf("%w: pin digest is invalid", lineage.ErrConflict)
		}
		var one int
		err := t.tx.QueryRowContext(t.ctx, `SELECT 1 FROM blob_objects WHERE sha256=?`, sha).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: pinned object is missing", lineage.ErrConflict)
		}
		if err != nil {
			return err
		}
		if _, err := t.tx.ExecContext(t.ctx, `INSERT OR IGNORE INTO protocol_recovery_pins(acceptance_id,lineage_id,sha256) VALUES(?,?,?)`, acceptanceID, lineageID, sha); err != nil {
			return err
		}
	}
	return nil
}
