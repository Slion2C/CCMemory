package lineage

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Recovery evidence is stored beside the lineage protocol. The records here are inert data: they
// never authorize a checkpoint. The attempt predicate does not read them. A trusted caller issues a
// task, the verifier answers it, and the caller stores the signed acceptance only after
// authentication. Storage keeps each record exactly as first written, so a stored key, profile,
// challenge or acceptance cannot be rewritten. Revocation is the only change, and it is recorded
// in an append-only audit table.

// ErrRecoveryInvalid reports a recovery record that fails a structural or authenticity check. The
// message names the rejected field and never a nonce, key or signature value.
var ErrRecoveryInvalid = errors.New("recovery_evidence_invalid")

// Task states. Issued is the only state a task can be created in. Every other state is terminal
// and is reached only by FinishRecoveryTask from issued.
const (
	RecoveryTaskIssued   = "issued"
	RecoveryTaskAccepted = "accepted"
	RecoveryTaskFailed   = "failed"
	RecoveryTaskUnproven = "unproven"
	RecoveryTaskRejected = "rejected"
	RecoveryTaskExpired  = "expired"
)

// maxRecoveryListItems bounds every scope and version list in a recovery record.
const maxRecoveryListItems = 256

// RecoveryTrustKey is a public key the caller trusts to sign recovery attestations. RepoKeys and
// TargetDeviceIDs are the scope it may verify. An empty scope authorizes nothing.
type RecoveryTrustKey struct {
	ID              string     `json:"id"`
	VerifierID      string     `json:"verifierId"`
	PublicKey       []byte     `json:"publicKey"`
	RepoKeys        []string   `json:"repoKeys"`
	TargetDeviceIDs []string   `json:"targetDeviceIds"`
	CreatedAt       time.Time  `json:"createdAt"`
	RevokedAt       *time.Time `json:"revokedAt,omitempty"`
}

// RecoveryProfile names the exact Agent build, rules and OS that a verifier must test. Every field
// is fixed per (ID, Version). A change to any field needs a new version. Enabled is part of that
// fixed content. A profile that is disabled or revoked cannot issue new tasks.
type RecoveryProfile struct {
	ID                    string     `json:"id"`
	Version               string     `json:"version"`
	RulesVersion          string     `json:"rulesVersion"`
	Agent                 string     `json:"agent"`
	AgentVersion          string     `json:"agentVersion"`
	AgentBinarySHA256     string     `json:"agentBinarySha256"`
	TargetOS              string     `json:"targetOs"`
	SessionScope          string     `json:"sessionScope"`
	SourceAdapterVersions []string   `json:"sourceAdapterVersions"`
	Enabled               bool       `json:"enabled"`
	CreatedAt             time.Time  `json:"createdAt"`
	RevokedAt             *time.Time `json:"revokedAt,omitempty"`
}

// RecoveryTask is one issued challenge and its final outcome. The challenge is fixed at issue
// time. Only the terminal fields change, and only once. The nonce in Challenge is stored in full,
// and its SHA-256 is unique across all tasks, so a nonce cannot be issued twice.
type RecoveryTask struct {
	ID             string            `json:"id"`
	LineageID      string            `json:"lineageId"`
	CheckpointID   string            `json:"checkpointId"`
	VerifierID     string            `json:"verifierId"`
	KeyID          string            `json:"keyId"`
	ProfileID      string            `json:"profileId"`
	ProfileVersion string            `json:"profileVersion"`
	Challenge      RecoveryChallenge `json:"challenge"`
	State          string            `json:"state"`
	CreatedAt      time.Time         `json:"createdAt"`
	FinishedAt     *time.Time        `json:"finishedAt,omitempty"`
	ReportSHA256   string            `json:"reportSha256,omitempty"`
	AcceptanceID   string            `json:"acceptanceId,omitempty"`
	ErrorCode      string            `json:"errorCode,omitempty"`
}

// RecoveryAcceptance stores an authenticated, passed attestation for one task. Several acceptances
// may name the same checkpoint when each one targets a different device. Each task has at most one
// acceptance. Revocation sets RevokedAt and never deletes the attestation.
type RecoveryAcceptance struct {
	ID             string              `json:"id"`
	TaskID         string              `json:"taskId"`
	LineageID      string              `json:"lineageId"`
	CheckpointID   string              `json:"checkpointId"`
	VerifierID     string              `json:"verifierId"`
	KeyID          string              `json:"keyId"`
	ProfileID      string              `json:"profileId"`
	ProfileVersion string              `json:"profileVersion"`
	ReportSHA256   string              `json:"reportSha256"`
	Attestation    RecoveryAttestation `json:"attestation"`
	AcceptedAt     time.Time           `json:"acceptedAt"`
	RevokedAt      *time.Time          `json:"revokedAt,omitempty"`
}

// RecoveryTransaction is the optional recovery extension of Transaction. protocolTx implements it.
// Callers type-assert inside Store.ProtocolTransaction. A Transaction without it must refuse
// every recovery operation. Writes in one callback commit or roll back together.
//
// Put methods are idempotent only for an exact repeat of what is stored. Any other content under
// the same key returns ErrConflict. Put and Finish methods validate their input and return
// ErrRecoveryInvalid for a structural failure. Missing referenced rows return ErrMissing.
//
// RecoveryState reads the lineage without label normalization, so a stored "verified" label comes
// back as stored. It is the only raw read. Use State for normal reads.
type RecoveryTransaction interface {
	Transaction
	// RecoveryState returns the lineage exactly as stored, with no label normalization.
	RecoveryState(id string) (State, error)

	// RecoveryTrustKey returns a key by ID. PutRecoveryTrustKey refuses a key whose public key is
	// already stored under another ID, so a revoked key cannot return under a new name.
	RecoveryTrustKey(id string) (RecoveryTrustKey, error)
	PutRecoveryTrustKey(key RecoveryTrustKey) error
	RecoveryTrustKeys() ([]RecoveryTrustKey, error)
	// RevokeRecoveryTrustKey sets RevokedAt and appends an audit row. A key that is already
	// revoked is returned unchanged, and no second audit row is written.
	RevokeRecoveryTrustKey(id string, now time.Time, reason string) error

	// RecoveryProfile returns a profile by (ID, Version). Profile content never changes. Use a
	// new version to change any field, including Enabled.
	RecoveryProfile(id, version string) (RecoveryProfile, error)
	PutRecoveryProfile(profile RecoveryProfile) error
	RecoveryProfiles() ([]RecoveryProfile, error)
	// RevokeRecoveryProfile follows the same rules as RevokeRecoveryTrustKey.
	RevokeRecoveryProfile(id, version string, now time.Time, reason string) error

	// RecoveryTask returns a task by ID, including its full challenge.
	RecoveryTask(id string) (RecoveryTask, error)
	// PutRecoveryTask creates an issued task. It refuses an unknown or unusable key or profile,
	// a challenge that does not match the checkpoint it binds, a target device outside the key's
	// scope, and a nonce already in use. An exact repeat of a stored task returns nil.
	PutRecoveryTask(task RecoveryTask) error
	// FinishRecoveryTask moves a task from expectedState to the terminal state in task. It
	// returns (true, nil) when it applies the change. It returns (false, nil) when the stored
	// state is not expectedState. Every identity field must match the stored task. An accepted
	// task needs its acceptance stored first, in the same transaction.
	FinishRecoveryTask(task RecoveryTask, expectedState string) (bool, error)
	// RecoveryTasks returns the tasks of one lineage. An empty targetDevice matches every device.
	RecoveryTasks(lineageID, targetDevice string) ([]RecoveryTask, error)

	// RecoveryAcceptance returns an acceptance by ID.
	RecoveryAcceptance(id string) (RecoveryAcceptance, error)
	// PutRecoveryAcceptance stores an acceptance after authenticating it against the stored task
	// challenge and stored key. A signature, challenge, window or outcome failure is refused,
	// and so is a revoked key or profile. Storage does not trust the caller's verdict.
	PutRecoveryAcceptance(acceptance RecoveryAcceptance) error
	RecoveryAcceptances(lineageID string) ([]RecoveryAcceptance, error)
	// RevokeRecoveryAcceptance follows the same rules as RevokeRecoveryTrustKey.
	RevokeRecoveryAcceptance(id string, now time.Time, reason string) error

	// PinRecovery retains the CAS objects an acceptance depends on. A pin blocks deletion of
	// those objects. The caller must check object ownership before it pins. Storage checks that
	// the acceptance belongs to lineageID and that each object exists.
	PinRecovery(acceptanceID, lineageID string, shas []string) error
}

func recoveryErr(msg string) error {
	return fmt.Errorf("%w: %s", ErrRecoveryInvalid, msg)
}

// ReportSHA256 is the lowercase hex SHA-256 of the domain-prefixed canonical report. These are the
// exact bytes the attestation signature covers, so the digest identifies the signed report.
func ReportSHA256(r RecoveryReport) (string, error) {
	payload, err := signingPayload(r)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:]), nil
}

// Canonical validates the key and returns the canonical JSON that storage keeps.
func (k RecoveryTrustKey) Canonical() ([]byte, error) {
	k = k.normalized()
	if err := k.Validate(); err != nil {
		return nil, err
	}
	return marshalRecovery("trust key", k)
}

// Canonical validates the profile and returns the canonical JSON that storage keeps.
func (p RecoveryProfile) Canonical() ([]byte, error) {
	p = p.normalized()
	if err := p.Validate(); err != nil {
		return nil, err
	}
	return marshalRecovery("profile", p)
}

// Canonical validates the task and returns the canonical JSON that storage keeps.
func (t RecoveryTask) Canonical() ([]byte, error) {
	t = t.normalized()
	if err := t.Validate(); err != nil {
		return nil, err
	}
	return marshalRecovery("task", t)
}

// Canonical validates the acceptance and returns the canonical JSON that storage keeps.
func (a RecoveryAcceptance) Canonical() ([]byte, error) {
	a = a.normalized()
	if err := a.Validate(); err != nil {
		return nil, err
	}
	return marshalRecovery("acceptance", a)
}

func marshalRecovery(kind string, v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, recoveryErr(kind + " cannot be encoded")
	}
	return raw, nil
}

// Validate checks the key's fields and bounds. It does not check whether the key is revoked.
func (k RecoveryTrustKey) Validate() error {
	switch {
	case !validID(k.ID) || !validID(k.VerifierID):
		return recoveryErr("trust key id and verifier id must be valid identifiers")
	case len(k.PublicKey) != ed25519.PublicKeySize:
		return recoveryErr("trust key must be a 32-byte Ed25519 public key")
	case len(k.RepoKeys) > maxRecoveryListItems || len(k.TargetDeviceIDs) > maxRecoveryListItems:
		return recoveryErr("trust key scope is too large")
	case k.CreatedAt.IsZero():
		return recoveryErr("trust key needs a creation time")
	case k.RevokedAt != nil && k.RevokedAt.Before(k.CreatedAt):
		return recoveryErr("trust key revocation precedes its creation")
	}
	for _, id := range k.RepoKeys {
		if !validID(id) {
			return recoveryErr("trust key repo scope holds an invalid identifier")
		}
	}
	for _, id := range k.TargetDeviceIDs {
		if !validID(id) {
			return recoveryErr("trust key target scope holds an invalid identifier")
		}
	}
	return nil
}

// Validate checks the profile's fields and bounds.
func (p RecoveryProfile) Validate() error {
	switch {
	case !validID(p.ID) || !validID(p.Version) || !validID(p.RulesVersion) || !validID(p.Agent) ||
		!validID(p.AgentVersion) || !validID(p.TargetOS) || !validID(p.SessionScope):
		return recoveryErr("profile identity fields must be valid identifiers")
	case !ValidHash(p.AgentBinarySHA256):
		return recoveryErr("profile agent binary must be a lowercase SHA-256 hash")
	case len(p.SourceAdapterVersions) > maxRecoveryListItems:
		return recoveryErr("profile lists too many source adapter versions")
	case p.CreatedAt.IsZero():
		return recoveryErr("profile needs a creation time")
	case p.RevokedAt != nil && p.RevokedAt.Before(p.CreatedAt):
		return recoveryErr("profile revocation precedes its creation")
	}
	for _, v := range p.SourceAdapterVersions {
		if !validID(v) {
			return recoveryErr("profile source adapter version is not a valid identifier")
		}
	}
	return nil
}

// Validate checks the task's identity, its challenge binding and its state. An issued task has no
// terminal fields. An accepted task names its acceptance and report. Other terminal states carry
// an error code and no acceptance.
func (t RecoveryTask) Validate() error {
	switch {
	case !validID(t.ID) || !validID(t.LineageID) || !validID(t.CheckpointID) || !validID(t.VerifierID) ||
		!validID(t.KeyID) || !validID(t.ProfileID) || !validID(t.ProfileVersion):
		return recoveryErr("task identity fields must be valid identifiers")
	case t.Challenge.TaskID != t.ID:
		return recoveryErr("challenge belongs to another task")
	case t.Challenge.Binding.LineageID != t.LineageID || t.Challenge.Binding.CheckpointID != t.CheckpointID:
		return recoveryErr("challenge binds another lineage or checkpoint")
	case t.CreatedAt.IsZero():
		return recoveryErr("task needs a creation time")
	}
	if err := t.Challenge.Validate(); err != nil {
		return fmt.Errorf("%w: %w", ErrRecoveryInvalid, err)
	}
	switch t.State {
	case RecoveryTaskIssued:
		if t.FinishedAt != nil || t.ReportSHA256 != "" || t.AcceptanceID != "" || t.ErrorCode != "" {
			return recoveryErr("issued task carries terminal fields")
		}
	case RecoveryTaskAccepted:
		if t.FinishedAt == nil || t.FinishedAt.Before(t.CreatedAt) {
			return recoveryErr("accepted task needs a finish time after its creation")
		}
		if !validID(t.AcceptanceID) || !ValidHash(t.ReportSHA256) || t.ErrorCode != "" {
			return recoveryErr("accepted task needs an acceptance and a report digest, and no error code")
		}
	case RecoveryTaskFailed, RecoveryTaskUnproven, RecoveryTaskRejected, RecoveryTaskExpired:
		if t.FinishedAt == nil || t.FinishedAt.Before(t.CreatedAt) {
			return recoveryErr("terminal task needs a finish time after its creation")
		}
		if t.AcceptanceID != "" || !validID(t.ErrorCode) {
			return recoveryErr("terminal task needs an error code and no acceptance")
		}
		if t.ReportSHA256 != "" && !ValidHash(t.ReportSHA256) {
			return recoveryErr("task report digest must be a lowercase SHA-256 hash")
		}
	default:
		return recoveryErr("unknown task state")
	}
	return nil
}

// Validate checks the acceptance's identity and the structure of its attestation. It does not
// verify the signature. Storage does that against the stored key and challenge.
func (a RecoveryAcceptance) Validate() error {
	r := a.Attestation.Report
	switch {
	case !validID(a.ID) || !validID(a.TaskID) || !validID(a.LineageID) || !validID(a.CheckpointID) ||
		!validID(a.VerifierID) || !validID(a.KeyID) || !validID(a.ProfileID) || !validID(a.ProfileVersion):
		return recoveryErr("acceptance identity fields must be valid identifiers")
	case a.AcceptedAt.IsZero():
		return recoveryErr("acceptance needs an acceptance time")
	case a.RevokedAt != nil && a.RevokedAt.Before(a.AcceptedAt):
		return recoveryErr("acceptance revocation precedes its acceptance")
	case len(a.Attestation.Signature) != ed25519.SignatureSize:
		return recoveryErr("attestation signature has the wrong length")
	case r.Outcome != OutcomePassed:
		return recoveryErr("only a passed attestation can be accepted")
	case r.VerifierID != a.VerifierID:
		return recoveryErr("attestation verifier differs from the acceptance verifier")
	case r.Challenge.TaskID != a.TaskID:
		return recoveryErr("attestation answers another task")
	case r.Challenge.Binding.LineageID != a.LineageID || r.Challenge.Binding.CheckpointID != a.CheckpointID:
		return recoveryErr("attestation binds another lineage or checkpoint")
	}
	if err := r.Validate(); err != nil {
		return fmt.Errorf("%w: %w", ErrRecoveryInvalid, err)
	}
	digest, err := ReportSHA256(r)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrRecoveryInvalid, err)
	}
	if digest != a.ReportSHA256 {
		return recoveryErr("report digest differs from the attestation report")
	}
	return nil
}

func (k RecoveryTrustKey) normalized() RecoveryTrustKey {
	k.PublicKey = append([]byte(nil), k.PublicKey...)
	k.RepoKeys = copyStrings(k.RepoKeys)
	k.TargetDeviceIDs = copyStrings(k.TargetDeviceIDs)
	k.CreatedAt = k.CreatedAt.UTC()
	k.RevokedAt = utcPtr(k.RevokedAt)
	return k
}

func (p RecoveryProfile) normalized() RecoveryProfile {
	p.SourceAdapterVersions = copyStrings(p.SourceAdapterVersions)
	p.CreatedAt = p.CreatedAt.UTC()
	p.RevokedAt = utcPtr(p.RevokedAt)
	return p
}

func (t RecoveryTask) normalized() RecoveryTask {
	t.Challenge = t.Challenge.normalized()
	t.CreatedAt = t.CreatedAt.UTC()
	t.FinishedAt = utcPtr(t.FinishedAt)
	return t
}

func (a RecoveryAcceptance) normalized() RecoveryAcceptance {
	a.Attestation.Report = a.Attestation.Report.normalized()
	a.Attestation.Signature = append([]byte(nil), a.Attestation.Signature...)
	a.AcceptedAt = a.AcceptedAt.UTC()
	a.RevokedAt = utcPtr(a.RevokedAt)
	return a
}

// copyStrings returns a non-nil copy, so an empty list encodes as [] and never as null.
func copyStrings(in []string) []string {
	out := make([]string, len(in))
	copy(out, in)
	return out
}

func utcPtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}
