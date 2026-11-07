package lineage

import (
	"bytes"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// A recovery attestation is a trusted verifier's signed observation of one native resume of a
// checkpoint copy. A passing attestation shows that the holder of the trusted private key signed
// this observation for this exact challenge. It does not prove that the verifier, the OS or the
// model was uncompromised: a model can echo the marker, and a compromised OS can feed the verifier
// false observations. An attestation never authorizes a checkpoint. the attempt predicate does not
// read it. The caller owns key trust, outcome policy and single use of each nonce. This package
// keeps no state, so it cannot reject a second use inside the validity window.

const (
	// AttestationVersion is the only report format this package accepts.
	AttestationVersion = "recovery-attestation/v1"
	// OutcomePassed is the only outcome that can yield a passing verdict.
	OutcomePassed   = "passed"
	OutcomeFailed   = "failed"
	OutcomeUnproven = "unproven"

	// attestationDomain separates these signatures from any other Ed25519 use.
	attestationDomain = "agentrepo/lineage/recovery-attestation/v1\x00"
	nonceSize         = 32
)

var (
	ErrAttestationChallenge = errors.New("attestation_challenge_invalid")
	ErrAttestationReport    = errors.New("attestation_report_invalid")
	ErrAttestationKey       = errors.New("attestation_key_invalid")
	ErrAttestationVersion   = errors.New("attestation_version_unrecognized")
	ErrAttestationOutcome   = errors.New("attestation_outcome_unrecognized")
	ErrAttestationMismatch  = errors.New("attestation_challenge_mismatch")
	ErrAttestationWindow    = errors.New("attestation_outside_validity_window")
	ErrAttestationSignature = errors.New("attestation_signature_invalid")
)

// AgentIdentity names the exact native Agent build that ran the resume.
type AgentIdentity struct {
	Name         string `json:"name"`
	Version      string `json:"version"`
	BinarySHA256 string `json:"binarySha256"`
}

// TargetRuntime names where the restored copy was resumed.
type TargetRuntime struct {
	Runtime Runtime `json:"runtime"`
	Copy    Copy    `json:"copy"`
	OS      string  `json:"os"`
}

// RecoveryBinding fixes the checkpoint, the original native session and the target that the
// resume must match.
type RecoveryBinding struct {
	LineageID         string        `json:"lineageId"`
	CheckpointID      string        `json:"checkpointId"`
	ManifestSHA256    string        `json:"manifestSha256"`
	NativeCut         NativeCut     `json:"nativeCut"`
	CoversThrough     Head          `json:"coversThrough"`
	Code              *CodeBinding  `json:"code,omitempty"`
	OriginalSessionID string        `json:"originalSessionId"`
	Target            TargetRuntime `json:"target"`
	Agent             AgentIdentity `json:"agent"`
	// TargetCut is the native cut the restored copy must show after restoration, before the marker turn.
	TargetCut NativeCut `json:"targetCut"`
}

// RecoveryChallenge is issued by the trusted caller. The verifier must answer exactly this challenge.
type RecoveryChallenge struct {
	TaskID       string          `json:"taskId"`
	Nonce        []byte          `json:"nonce"`
	IssuedAt     time.Time       `json:"issuedAt"`
	ExpiresAt    time.Time       `json:"expiresAt"`
	RulesVersion string          `json:"rulesVersion"`
	UserMarker   string          `json:"userMarker"`
	Binding      RecoveryBinding `json:"binding"`
}

// RecoveryObservation is what the verifier saw while it ran the resume.
type RecoveryObservation struct {
	OriginalSessionID             string    `json:"originalSessionId"`
	FullHistoryPreserved          bool      `json:"fullHistoryPreserved"`
	PriorHead                     Head      `json:"priorHead"`
	UserMarkerTurns               int       `json:"userMarkerTurns"`
	AssistantCompletedAfterMarker bool      `json:"assistantCompletedAfterMarker"`
	TargetPreCut                  NativeCut `json:"targetPreCut"`
	SourceUnchanged               bool      `json:"sourceUnchanged"`
	ExitCode                      int       `json:"exitCode"`
	TimedOut                      bool      `json:"timedOut"`
	OutputTruncated               bool      `json:"outputTruncated"`
}

// RecoveryReport is the signed body. Version, VerifierID and Outcome are covered by the signature.
type RecoveryReport struct {
	Version     string              `json:"version"`
	VerifierID  string              `json:"verifierId"`
	Challenge   RecoveryChallenge   `json:"challenge"`
	Outcome     string              `json:"outcome"`
	Observation RecoveryObservation `json:"observation"`
}

// RecoveryAttestation is a report with its Ed25519 signature over the domain-prefixed canonical
// JSON of the report.
type RecoveryAttestation struct {
	Report    RecoveryReport `json:"report"`
	Signature []byte         `json:"signature"`
}

// RecoveryVerdict is the result of a successful authentication. Authentic means the key, version,
// challenge, validity window and signature all passed. Passed also needs the outcome passed and
// every resume fact met. An Authentic verdict that is not Passed is genuine evidence of a failed or
// unproven resume, and Reasons lists what is missing.
type RecoveryVerdict struct {
	Authentic bool
	Passed    bool
	Reasons   []string
}

// NewRecoveryChallenge returns a validated copy of in. The copy owns its nonce and code binding and
// uses UTC times, so later changes to the caller's values do not reach it.
func NewRecoveryChallenge(in RecoveryChallenge) (RecoveryChallenge, error) {
	c := in.normalized()
	if err := c.Validate(); err != nil {
		return RecoveryChallenge{}, err
	}
	return c, nil
}

func (c RecoveryChallenge) normalized() RecoveryChallenge {
	c.Nonce = append([]byte(nil), c.Nonce...)
	c.IssuedAt = c.IssuedAt.UTC()
	c.ExpiresAt = c.ExpiresAt.UTC()
	if c.Binding.Code != nil {
		code := *c.Binding.Code
		c.Binding.Code = &code
	}
	return c
}

// Validate checks every field the attestation binds. A malformed field fails closed with
// ErrAttestationChallenge. Error messages name the field, never its value. Code may be nil: a
// checkpoint without code evidence is valid here. Whether native facts pass is decided by Verify,
// and whether a checkpoint is ready is a separate policy.
func (c RecoveryChallenge) Validate() error {
	switch {
	case !validID(c.TaskID) || !validID(c.RulesVersion) || !validID(c.UserMarker):
		return errChallenge("task, rules version and user marker must be valid identifiers")
	case len(c.Nonce) != nonceSize:
		return errChallenge("nonce must be 32 bytes")
	case c.IssuedAt.IsZero() || !c.ExpiresAt.After(c.IssuedAt):
		return errChallenge("expiry must be after issue time")
	}
	return c.Binding.validate()
}

func (b RecoveryBinding) validate() error {
	switch {
	case !validID(b.LineageID) || !validID(b.CheckpointID) || !validID(b.OriginalSessionID):
		return errChallenge("lineage, checkpoint and original session must be valid identifiers")
	case !ValidHash(b.ManifestSHA256):
		return errChallenge("manifest must be a lowercase SHA-256 hash")
	case !b.CoversThrough.Valid():
		return errChallenge("covered head is invalid")
	// A cut is checked with the same rule as a transcript anchor: it must align with the covered head.
	case !(TranscriptAnchor{Cut: b.NativeCut, Head: b.CoversThrough}).valid():
		return errChallenge("native cut does not align with the covered head")
	case !(TranscriptAnchor{Cut: b.TargetCut, Head: b.CoversThrough}).valid():
		return errChallenge("target cut does not align with the covered head")
	case !validID(b.Agent.Name) || !validID(b.Agent.Version) || !ValidHash(b.Agent.BinarySHA256):
		return errChallenge("agent name, version and binary hash must be valid")
	}
	if err := b.Target.validate(b.LineageID); err != nil {
		return err
	}
	if b.Code != nil {
		return b.Code.validate(b.CheckpointID)
	}
	return nil
}

func (t TargetRuntime) validate(lineageID string) error {
	r, c := t.Runtime, t.Copy
	switch {
	case !validID(r.ID) || !validID(r.DeviceID) || !validID(r.MachineID) || r.Generation <= 0:
		return errChallenge("target runtime needs a device, an id, a machine and a positive generation")
	case !validID(c.ID) || c.DeviceID != r.DeviceID || c.LineageID != lineageID:
		return errChallenge("target copy must belong to the target device and the bound lineage")
	case !optionalID(c.HomeID) || !optionalID(c.FileInstanceID) || !optionalID(c.NativeKey):
		return errChallenge("target copy fields must be valid identifiers when set")
	case !validID(t.OS):
		return errChallenge("target OS must be a valid identifier")
	}
	return nil
}

func (b CodeBinding) validate(checkpointID string) error {
	switch {
	case b.CheckpointID != checkpointID:
		return errChallenge("code binding names another checkpoint")
	case !validGitOID(b.SnapshotSHA) || !validGitOID(b.TreeSHA):
		return errChallenge("code snapshot and tree must be git object ids")
	case b.SourceHEAD != "" && !validGitOID(b.SourceHEAD):
		return errChallenge("code source head must be empty or a git object id")
	case !ValidHash(b.ManifestSHA256) || !ValidHash(b.BundleSHA256):
		return errChallenge("code manifest and bundle must be lowercase SHA-256 hashes")
	case !validID(b.AdapterVersion) || !validID(b.ExcludeRules):
		return errChallenge("code adapter version and exclude rules must be valid identifiers")
	}
	return nil
}

func errChallenge(msg string) error {
	return fmt.Errorf("%w: %s", ErrAttestationChallenge, msg)
}

// optionalID accepts an empty value, which real copies leave unset, or a valid identifier.
func optionalID(s string) bool {
	return s == "" || validID(s)
}

// validGitOID accepts a lowercase git object id: 40 hex characters for SHA-1 or 64 for SHA-256.
func validGitOID(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil && strings.ToLower(s) == s
}

func (r RecoveryReport) normalized() RecoveryReport {
	r.Challenge = r.Challenge.normalized()
	return r
}

// Validate checks the report structure. It does not decide whether the resume passed.
func (r RecoveryReport) Validate() error {
	switch {
	case r.Version != AttestationVersion:
		return fmt.Errorf("%w: %q", ErrAttestationVersion, r.Version)
	case !validID(r.VerifierID):
		return fmt.Errorf("%w: verifier id must be a valid identifier", ErrAttestationReport)
	case r.Outcome != OutcomePassed && r.Outcome != OutcomeFailed && r.Outcome != OutcomeUnproven:
		return fmt.Errorf("%w: %q", ErrAttestationOutcome, r.Outcome)
	}
	return r.Challenge.Validate()
}

// Sign validates the report and signs it with the verifier's private key. It refuses a passed
// outcome that the observation does not support, so a passing attestation never comes from a
// report that already fails a fact.
func (r RecoveryReport) Sign(priv ed25519.PrivateKey) (RecoveryAttestation, error) {
	if len(priv) != ed25519.PrivateKeySize {
		return RecoveryAttestation{}, fmt.Errorf("%w: private key must be %d bytes", ErrAttestationKey, ed25519.PrivateKeySize)
	}
	r = r.normalized()
	if err := r.Validate(); err != nil {
		return RecoveryAttestation{}, err
	}
	if r.Outcome == OutcomePassed {
		if unmet := unmetFacts(r.Challenge, r.Observation); len(unmet) > 0 {
			return RecoveryAttestation{}, fmt.Errorf("%w: passed outcome not supported: %v", ErrAttestationReport, unmet)
		}
	}
	payload, err := signingPayload(r)
	if err != nil {
		return RecoveryAttestation{}, err
	}
	return RecoveryAttestation{Report: r, Signature: ed25519.Sign(priv, payload)}, nil
}

// Verify authenticates the attestation against the challenge the caller issued and the public key
// the caller trusts. The key inside the report is never read. now must fall in [IssuedAt, ExpiresAt).
// An error means the attestation cannot be authenticated. A nil error returns a verdict whose Passed
// field is set only for outcome passed with every resume fact met.
func (a RecoveryAttestation) Verify(expected RecoveryChallenge, trustedKey ed25519.PublicKey, now time.Time) (RecoveryVerdict, error) {
	if len(trustedKey) != ed25519.PublicKeySize {
		return RecoveryVerdict{}, fmt.Errorf("%w: public key must be %d bytes", ErrAttestationKey, ed25519.PublicKeySize)
	}
	if err := expected.Validate(); err != nil {
		return RecoveryVerdict{}, err
	}
	if a.Report.Version != AttestationVersion {
		return RecoveryVerdict{}, fmt.Errorf("%w: %q", ErrAttestationVersion, a.Report.Version)
	}
	got, err := challengeBytes(a.Report.Challenge)
	if err != nil {
		return RecoveryVerdict{}, err
	}
	want, err := challengeBytes(expected)
	if err != nil {
		return RecoveryVerdict{}, err
	}
	if !bytes.Equal(got, want) {
		return RecoveryVerdict{}, fmt.Errorf("%w: report challenge differs from the expected challenge", ErrAttestationMismatch)
	}
	if now.Before(expected.IssuedAt) || !now.Before(expected.ExpiresAt) {
		return RecoveryVerdict{}, fmt.Errorf("%w: now is outside [%s, %s)", ErrAttestationWindow, expected.IssuedAt.Format(time.RFC3339Nano), expected.ExpiresAt.Format(time.RFC3339Nano))
	}
	payload, err := signingPayload(a.Report)
	if err != nil {
		return RecoveryVerdict{}, err
	}
	if len(a.Signature) != ed25519.SignatureSize || !ed25519.Verify(trustedKey, payload, a.Signature) {
		return RecoveryVerdict{}, ErrAttestationSignature
	}
	if err := a.Report.Validate(); err != nil {
		return RecoveryVerdict{}, err
	}
	reasons := unmetFacts(expected, a.Report.Observation)
	if a.Report.Outcome != OutcomePassed {
		reasons = append([]string{"outcome is " + a.Report.Outcome}, reasons...)
	}
	return RecoveryVerdict{Authentic: true, Passed: len(reasons) == 0, Reasons: reasons}, nil
}

// unmetFacts lists each resume fact that the observation does not meet. Passed needs an empty list.
func unmetFacts(c RecoveryChallenge, o RecoveryObservation) []string {
	b := c.Binding
	checks := []struct {
		ok     bool
		reason string
	}{
		{o.OriginalSessionID == b.OriginalSessionID, "original native session differs"},
		{o.FullHistoryPreserved, "prior history was not fully preserved"},
		{o.PriorHead == b.CoversThrough, "prior canonical head differs from the checkpoint head"},
		{o.UserMarkerTurns == 1, "challenge marker was not seen exactly once in a user turn"},
		{o.AssistantCompletedAfterMarker, "no completed assistant turn followed the marker"},
		{o.TargetPreCut == b.TargetCut, "target native cut after restoration differs from expected"},
		{o.SourceUnchanged, "source copy changed"},
		{o.ExitCode == 0, "resume process exited nonzero"},
		{!o.TimedOut, "resume timed out"},
		{!o.OutputTruncated, "output was truncated"},
	}
	var unmet []string
	for _, check := range checks {
		if !check.ok {
			unmet = append(unmet, check.reason)
		}
	}
	return unmet
}

// challengeBytes is the complete canonical form of a challenge. Comparing these bytes covers every
// field, including nonce bytes and UTC instants.
func challengeBytes(c RecoveryChallenge) ([]byte, error) {
	b, err := json.Marshal(c.normalized())
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrAttestationChallenge, err)
	}
	return b, nil
}

// signingPayload is the domain prefix followed by the canonical JSON of the normalized report.
// Struct field order and UTC instants make the bytes deterministic.
func signingPayload(r RecoveryReport) ([]byte, error) {
	body, err := json.Marshal(r.normalized())
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrAttestationReport, err)
	}
	return append([]byte(attestationDomain), body...), nil
}
