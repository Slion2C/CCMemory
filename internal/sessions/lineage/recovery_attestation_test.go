package lineage

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

var (
	testIssued = time.Date(2026, 11, 6, 5, 0, 0, 0, time.UTC)
	// testNow is inside the fixture's validity window.
	testNow = testIssued.Add(time.Minute)
)

// fixtureHash returns a lowercase SHA-256 hex digest derived from a label.
func fixtureHash(label string) string {
	sum := sha256.Sum256([]byte(label))
	return hex.EncodeToString(sum[:])
}

// fixtureOID returns a 40-character lowercase git object id derived from a label.
func fixtureOID(label string) string {
	return fixtureHash(label)[:40]
}

func testKey(seed byte) (ed25519.PrivateKey, ed25519.PublicKey) {
	priv := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{seed}, ed25519.SeedSize))
	return priv, priv.Public().(ed25519.PublicKey)
}

func testChallengeInput() RecoveryChallenge {
	nonce := sha256.Sum256([]byte("nonce-recovery-1"))
	code := CodeBinding{
		SnapshotSHA: fixtureOID("snapshot"), TreeSHA: fixtureOID("tree"),
		ManifestSHA256: fixtureHash("code-manifest"), BundleSHA256: fixtureHash("code-bundle"),
		SourceHEAD: fixtureOID("source-head"), AdapterVersion: "git-snapshot-v1",
		ExcludeRules: "agentrepo-code-checkpoint/v1: .env*, .agentrepo/, .git", CheckpointID: "cp-8b2e4d6a",
	}
	return RecoveryChallenge{
		TaskID: "task-4c1d9e20", Nonce: nonce[:],
		IssuedAt: testIssued, ExpiresAt: testIssued.Add(10 * time.Minute),
		RulesVersion: "phase9-rules-1", UserMarker: "marker-7f3a9c2e",
		Binding: RecoveryBinding{
			LineageID: "lin-3f9a1c7e", CheckpointID: "cp-8b2e4d6a", ManifestSHA256: fixtureHash("manifest"),
			NativeCut:         NativeCut{Offset: 4096, Records: 6, Hash: fixtureHash("native-cut"), AdapterVersion: "agentrepo-display-v1"},
			CoversThrough:     Head{Offset: 8192, Records: 6, Hash: fixtureHash("covers-through")},
			Code:              &code,
			OriginalSessionID: "5f0c1d2e-8a7b-4c3d-9e1f-2a3b4c5d6e7f",
			Target: TargetRuntime{
				Runtime: Runtime{DeviceID: "device-b7a3c0d1", ID: "runtime-b7a3c0d1-g3", Generation: 3, MachineID: "machine-b7a3c0d1"},
				Copy: Copy{ID: "copy-9e4f0a12", DeviceID: "device-b7a3c0d1", HomeID: "home-c1d2", FileInstanceID: "instance-01",
					NativeKey: "5f0c1d2e-8a7b-4c3d-9e1f-2a3b4c5d6e7f", LineageID: "lin-3f9a1c7e"},
				OS: "windows",
			},
			Agent:     AgentIdentity{Name: "claude", Version: "2.1.0", BinarySHA256: fixtureHash("claude-2.1.0-binary")},
			TargetCut: NativeCut{Offset: 4200, Records: 6, Hash: fixtureHash("target-cut"), AdapterVersion: "agentrepo-display-v1"},
		},
	}
}

func testChallenge(t *testing.T) RecoveryChallenge {
	t.Helper()
	c, err := NewRecoveryChallenge(testChallengeInput())
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func passingObservation(c RecoveryChallenge) RecoveryObservation {
	b := c.Binding
	return RecoveryObservation{
		OriginalSessionID: b.OriginalSessionID, FullHistoryPreserved: true, PriorHead: b.CoversThrough,
		UserMarkerTurns: 1, AssistantCompletedAfterMarker: true, TargetPreCut: b.TargetCut,
		SourceUnchanged: true,
	}
}

// testReport copies the challenge, so later edits to the report do not reach the caller's value.
func testReport(c RecoveryChallenge, outcome string, obs RecoveryObservation) RecoveryReport {
	return RecoveryReport{Version: AttestationVersion, VerifierID: "verifier-1", Challenge: c.normalized(), Outcome: outcome, Observation: obs}
}

func mustSign(t *testing.T, priv ed25519.PrivateKey, r RecoveryReport) RecoveryAttestation {
	t.Helper()
	a, err := r.Sign(priv)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// signRaw signs without the checks in Sign, to model a faulty or hostile verifier.
func signRaw(t *testing.T, priv ed25519.PrivateKey, r RecoveryReport) RecoveryAttestation {
	t.Helper()
	payload, err := signingPayload(r)
	if err != nil {
		t.Fatal(err)
	}
	return RecoveryAttestation{Report: r, Signature: ed25519.Sign(priv, payload)}
}

func withChange(c RecoveryChallenge, mut func(*RecoveryChallenge)) RecoveryChallenge {
	c = c.normalized()
	mut(&c)
	return c
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestPassingAttestationVerifiesAcrossZonesAndJSON(t *testing.T) {
	priv, pub := testKey(1)
	expected := testChallenge(t)
	att := mustSign(t, priv, testReport(expected, OutcomePassed, passingObservation(expected)))

	zone := time.FixedZone("UTC+8", 8*3600)
	local := expected
	local.IssuedAt = expected.IssuedAt.In(zone)
	local.ExpiresAt = expected.ExpiresAt.In(zone)
	if v, err := att.Verify(local, pub, testNow); err != nil || !v.Authentic || !v.Passed || len(v.Reasons) != 0 {
		t.Fatalf("zone-shifted challenge: verdict=%+v err=%v", v, err)
	}

	raw := mustJSON(t, att)
	if !strings.Contains(string(raw), `"signature":"`) {
		t.Fatalf("signature is not a base64 JSON string: %s", raw)
	}
	var back RecoveryAttestation
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	if v, err := back.Verify(expected, pub, testNow); err != nil || !v.Passed {
		t.Fatalf("after JSON round trip: verdict=%+v err=%v", v, err)
	}
}

// challengeMutators change one field each, and together they cover every field of the challenge
// and binding. invalid marks a change that Validate must reject. The agreed case then expects
// ErrAttestationChallenge, and a valid change expects ErrAttestationSignature.
var challengeMutators = []struct {
	name    string
	mut     func(*RecoveryChallenge)
	invalid bool
}{
	{"task id", func(c *RecoveryChallenge) { c.TaskID = "task-9d2e7f10" }, false},
	{"nonce", func(c *RecoveryChallenge) { c.Nonce[0] ^= 0xff }, false},
	{"issued at", func(c *RecoveryChallenge) { c.IssuedAt = c.IssuedAt.Add(-time.Minute) }, false},
	{"expires at", func(c *RecoveryChallenge) { c.ExpiresAt = c.ExpiresAt.Add(time.Minute) }, false},
	{"rules version", func(c *RecoveryChallenge) { c.RulesVersion = "phase9-rules-2" }, false},
	{"user marker", func(c *RecoveryChallenge) { c.UserMarker = "marker-0a9b8c7d" }, false},
	{"lineage id alone", func(c *RecoveryChallenge) { c.Binding.LineageID = "lin-0b1c2d3e" }, true},
	{"lineage id with copy", func(c *RecoveryChallenge) {
		c.Binding.LineageID, c.Binding.Target.Copy.LineageID = "lin-0b1c2d3e", "lin-0b1c2d3e"
	}, false},
	{"checkpoint id", func(c *RecoveryChallenge) {
		c.Binding.CheckpointID, c.Binding.Code.CheckpointID = "cp-1a2b3c4d", "cp-1a2b3c4d"
	}, false},
	{"manifest sha", func(c *RecoveryChallenge) { c.Binding.ManifestSHA256 = fixtureHash("manifest-2") }, false},
	{"native cut offset", func(c *RecoveryChallenge) { c.Binding.NativeCut.Offset = 4097 }, false},
	{"native cut records alone", func(c *RecoveryChallenge) { c.Binding.NativeCut.Records = 5 }, true},
	{"all cut records and covered records", func(c *RecoveryChallenge) {
		c.Binding.CoversThrough.Records, c.Binding.NativeCut.Records, c.Binding.TargetCut.Records = 7, 7, 7
	}, false},
	{"covered records alone", func(c *RecoveryChallenge) { c.Binding.CoversThrough.Records = 7 }, true},
	{"native cut hash", func(c *RecoveryChallenge) { c.Binding.NativeCut.Hash = fixtureHash("native-cut-2") }, false},
	{"native cut adapter", func(c *RecoveryChallenge) { c.Binding.NativeCut.AdapterVersion = "agentrepo-display-v2" }, false},
	{"covered offset", func(c *RecoveryChallenge) { c.Binding.CoversThrough.Offset = 8193 }, false},
	{"covered hash", func(c *RecoveryChallenge) { c.Binding.CoversThrough.Hash = fixtureHash("covers-through-2") }, false},
	{"target cut offset", func(c *RecoveryChallenge) { c.Binding.TargetCut.Offset = 4201 }, false},
	{"target cut records alone", func(c *RecoveryChallenge) { c.Binding.TargetCut.Records = 5 }, true},
	{"target cut hash", func(c *RecoveryChallenge) { c.Binding.TargetCut.Hash = fixtureHash("target-cut-2") }, false},
	{"target cut adapter", func(c *RecoveryChallenge) { c.Binding.TargetCut.AdapterVersion = "agentrepo-display-v2" }, false},
	{"code removed", func(c *RecoveryChallenge) { c.Binding.Code = nil }, false},
	{"code snapshot", func(c *RecoveryChallenge) { c.Binding.Code.SnapshotSHA = fixtureOID("snapshot-2") }, false},
	{"code tree", func(c *RecoveryChallenge) { c.Binding.Code.TreeSHA = fixtureOID("tree-2") }, false},
	{"code manifest", func(c *RecoveryChallenge) { c.Binding.Code.ManifestSHA256 = fixtureHash("code-manifest-2") }, false},
	{"code bundle", func(c *RecoveryChallenge) { c.Binding.Code.BundleSHA256 = fixtureHash("code-bundle-2") }, false},
	{"code source head", func(c *RecoveryChallenge) { c.Binding.Code.SourceHEAD = fixtureOID("source-head-2") }, false},
	{"code adapter", func(c *RecoveryChallenge) { c.Binding.Code.AdapterVersion = "git-snapshot-v2" }, false},
	{"code exclude rules", func(c *RecoveryChallenge) {
		c.Binding.Code.ExcludeRules = "agentrepo-code-checkpoint/v2: .env*, .git"
	}, false},
	{"original session", func(c *RecoveryChallenge) { c.Binding.OriginalSessionID = "6a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d" }, false},
	{"target device alone", func(c *RecoveryChallenge) { c.Binding.Target.Runtime.DeviceID = "device-c3d4e5f6" }, true},
	{"target device with copy", func(c *RecoveryChallenge) {
		c.Binding.Target.Runtime.DeviceID, c.Binding.Target.Copy.DeviceID = "device-c3d4e5f6", "device-c3d4e5f6"
	}, false},
	{"target runtime id", func(c *RecoveryChallenge) { c.Binding.Target.Runtime.ID = "runtime-c3d4e5f6-g4" }, false},
	{"target generation", func(c *RecoveryChallenge) { c.Binding.Target.Runtime.Generation = 4 }, false},
	{"target generation zero", func(c *RecoveryChallenge) { c.Binding.Target.Runtime.Generation = 0 }, true},
	{"target machine", func(c *RecoveryChallenge) { c.Binding.Target.Runtime.MachineID = "machine-c3d4e5f6" }, false},
	{"target copy id", func(c *RecoveryChallenge) { c.Binding.Target.Copy.ID = "copy-1a2b3c4d" }, false},
	{"target copy device alone", func(c *RecoveryChallenge) { c.Binding.Target.Copy.DeviceID = "device-c3d4e5f6" }, true},
	{"target copy home", func(c *RecoveryChallenge) { c.Binding.Target.Copy.HomeID = "home-e5f6" }, false},
	{"target copy file instance", func(c *RecoveryChallenge) { c.Binding.Target.Copy.FileInstanceID = "instance-02" }, false},
	{"target copy native key", func(c *RecoveryChallenge) {
		c.Binding.Target.Copy.NativeKey = "7c8d9e0f-1a2b-4c3d-8e9f-0a1b2c3d4e5f"
	}, false},
	{"target copy lineage alone", func(c *RecoveryChallenge) { c.Binding.Target.Copy.LineageID = "lin-0b1c2d3e" }, true},
	{"target os", func(c *RecoveryChallenge) { c.Binding.Target.OS = "linux" }, false},
	{"agent name", func(c *RecoveryChallenge) { c.Binding.Agent.Name = "codex" }, false},
	{"agent version", func(c *RecoveryChallenge) { c.Binding.Agent.Version = "2.2.0" }, false},
	{"agent binary", func(c *RecoveryChallenge) { c.Binding.Agent.BinarySHA256 = fixtureHash("claude-2.2.0-binary") }, false},
}

func TestEveryChallengeFieldIsBoundAndSigned(t *testing.T) {
	priv, pub := testKey(1)
	expected := testChallenge(t)
	att := mustSign(t, priv, testReport(expected, OutcomePassed, passingObservation(expected)))
	for _, tc := range challengeMutators {
		changed := withChange(expected, tc.mut)
		if err := changed.Validate(); tc.invalid != (err != nil) || (err != nil && !errors.Is(err, ErrAttestationChallenge)) {
			t.Errorf("%s: Validate = %v, want invalid=%v", tc.name, err, tc.invalid)
		}
		// The report alone differs from the expected challenge.
		moved := att
		moved.Report.Challenge = changed
		if _, err := moved.Verify(expected, pub, testNow); !errors.Is(err, ErrAttestationMismatch) {
			t.Errorf("%s: report-only change returned %v", tc.name, err)
		}
		// Report and expected agree on the change. A valid change must reach the signature check.
		// An invalid change must stop at validation.
		want := ErrAttestationSignature
		if tc.invalid {
			want = ErrAttestationChallenge
		}
		agreed := att
		agreed.Report.Challenge = changed
		if _, err := agreed.Verify(changed, pub, testNow); !errors.Is(err, want) {
			t.Errorf("%s: agreed change returned %v, want %v", tc.name, err, want)
		}
	}
}

func TestTamperedOrForgedAttestationIsRejected(t *testing.T) {
	priv, pub := testKey(1)
	_, other := testKey(2)
	expected := testChallenge(t)
	good := mustSign(t, priv, testReport(expected, OutcomePassed, passingObservation(expected)))
	cases := []struct {
		name string
		mut  func(*RecoveryAttestation)
	}{
		{"verifier id", func(a *RecoveryAttestation) { a.Report.VerifierID = "verifier-2" }},
		{"outcome", func(a *RecoveryAttestation) { a.Report.Outcome = OutcomeUnproven }},
		{"observation", func(a *RecoveryAttestation) { a.Report.Observation.ExitCode = 1 }},
		{"signature bit", func(a *RecoveryAttestation) { a.Signature[0] ^= 1 }},
		{"signature truncated", func(a *RecoveryAttestation) { a.Signature = a.Signature[:len(a.Signature)-1] }},
		{"signature missing", func(a *RecoveryAttestation) { a.Signature = nil }},
	}
	for _, tc := range cases {
		a := good
		a.Signature = append([]byte(nil), good.Signature...)
		tc.mut(&a)
		if _, err := a.Verify(expected, pub, testNow); !errors.Is(err, ErrAttestationSignature) {
			t.Errorf("%s: got %v", tc.name, err)
		}
	}
	if _, err := good.Verify(expected, other, testNow); !errors.Is(err, ErrAttestationSignature) {
		t.Errorf("wrong trusted key: got %v", err)
	}
	if _, err := good.Verify(expected, pub[:31], testNow); !errors.Is(err, ErrAttestationKey) {
		t.Errorf("short trusted key: got %v", err)
	}
	if _, err := testReport(expected, OutcomePassed, passingObservation(expected)).Sign(priv[:10]); !errors.Is(err, ErrAttestationKey) {
		t.Errorf("short private key: got %v", err)
	}
}

func TestValidityWindowAndReplayOfAnotherChallenge(t *testing.T) {
	priv, pub := testKey(1)
	expected := testChallenge(t)
	att := mustSign(t, priv, testReport(expected, OutcomePassed, passingObservation(expected)))
	if v, err := att.Verify(expected, pub, expected.IssuedAt); err != nil || !v.Passed {
		t.Fatalf("issue instant should be inside the window: verdict=%+v err=%v", v, err)
	}
	for _, now := range []time.Time{expected.IssuedAt.Add(-time.Nanosecond), expected.ExpiresAt, expected.ExpiresAt.Add(time.Hour)} {
		if _, err := att.Verify(expected, pub, now); !errors.Is(err, ErrAttestationWindow) {
			t.Errorf("now=%s: got %v", now, err)
		}
	}
	// A new challenge with a fresh nonce must not accept the old attestation.
	fresh := withChange(expected, func(c *RecoveryChallenge) { c.Nonce[0] ^= 1 })
	if _, err := att.Verify(fresh, pub, testNow); !errors.Is(err, ErrAttestationMismatch) {
		t.Errorf("replay against a different challenge: got %v", err)
	}
}

func TestEveryResumeFactIsRequiredForPassed(t *testing.T) {
	priv, pub := testKey(1)
	expected := testChallenge(t)
	cases := []struct {
		name string
		mut  func(*RecoveryObservation)
	}{
		{"original session", func(o *RecoveryObservation) { o.OriginalSessionID = "other-session" }},
		{"full history", func(o *RecoveryObservation) { o.FullHistoryPreserved = false }},
		{"prior head", func(o *RecoveryObservation) { o.PriorHead.Hash = fixtureHash("stale-head") }},
		{"marker missing", func(o *RecoveryObservation) { o.UserMarkerTurns = 0 }},
		{"marker duplicated", func(o *RecoveryObservation) { o.UserMarkerTurns = 2 }},
		{"no assistant completion", func(o *RecoveryObservation) { o.AssistantCompletedAfterMarker = false }},
		{"target pre-cut", func(o *RecoveryObservation) { o.TargetPreCut.Hash = fixtureHash("wrong-cut") }},
		{"source changed", func(o *RecoveryObservation) { o.SourceUnchanged = false }},
		{"exit code", func(o *RecoveryObservation) { o.ExitCode = 1 }},
		{"timeout", func(o *RecoveryObservation) { o.TimedOut = true }},
		{"output truncated", func(o *RecoveryObservation) { o.OutputTruncated = true }},
	}
	for _, tc := range cases {
		obs := passingObservation(expected)
		tc.mut(&obs)
		// Sign refuses an unsupported passed outcome, so this report is signed raw. Verify must
		// recompute the facts itself and refuse to pass it.
		att := signRaw(t, priv, testReport(expected, OutcomePassed, obs))
		v, err := att.Verify(expected, pub, testNow)
		if err != nil || !v.Authentic || v.Passed || len(v.Reasons) == 0 {
			t.Errorf("%s: verdict=%+v err=%v", tc.name, v, err)
		}
	}
}

func TestFailedAndUnprovenNeverPass(t *testing.T) {
	priv, pub := testKey(1)
	expected := testChallenge(t)
	for _, outcome := range []string{OutcomeFailed, OutcomeUnproven} {
		att := mustSign(t, priv, testReport(expected, outcome, passingObservation(expected)))
		v, err := att.Verify(expected, pub, testNow)
		if err != nil || !v.Authentic || v.Passed || len(v.Reasons) != 1 {
			t.Errorf("%s: verdict=%+v err=%v", outcome, v, err)
		}
	}
	bad := passingObservation(expected)
	bad.ExitCode = 1
	if _, err := testReport(expected, OutcomePassed, bad).Sign(priv); !errors.Is(err, ErrAttestationReport) {
		t.Errorf("Sign accepted an unsupported passed outcome: %v", err)
	}
	if _, err := testReport(expected, "maybe", passingObservation(expected)).Sign(priv); !errors.Is(err, ErrAttestationOutcome) {
		t.Errorf("Sign accepted an unknown outcome: %v", err)
	}
	wrongVersion := testReport(expected, OutcomePassed, passingObservation(expected))
	wrongVersion.Version = "recovery-attestation/v0"
	if _, err := signRaw(t, priv, wrongVersion).Verify(expected, pub, testNow); !errors.Is(err, ErrAttestationVersion) {
		t.Errorf("unknown version: got %v", err)
	}
	unknown := signRaw(t, priv, testReport(expected, "maybe", passingObservation(expected)))
	if _, err := unknown.Verify(expected, pub, testNow); !errors.Is(err, ErrAttestationOutcome) {
		t.Errorf("unknown outcome on verify: got %v", err)
	}
}

// malformedChallengeMutators each break one rule. Every case must fail the constructor, Sign and
// Verify with ErrAttestationChallenge, and must never produce a passing verdict.
var malformedChallengeMutators = []struct {
	name string
	mut  func(*RecoveryChallenge)
}{
	{"nonce 31 bytes", func(c *RecoveryChallenge) { c.Nonce = c.Nonce[:nonceSize-1] }},
	{"nonce 33 bytes", func(c *RecoveryChallenge) { c.Nonce = append(c.Nonce, 0) }},
	{"nonce nil", func(c *RecoveryChallenge) { c.Nonce = nil }},
	{"task id empty", func(c *RecoveryChallenge) { c.TaskID = "" }},
	{"task id with newline", func(c *RecoveryChallenge) { c.TaskID = "task\n4c1d" }},
	{"task id over 256 bytes", func(c *RecoveryChallenge) { c.TaskID = strings.Repeat("t", 257) }},
	{"rules version empty", func(c *RecoveryChallenge) { c.RulesVersion = "" }},
	{"user marker with carriage return", func(c *RecoveryChallenge) { c.UserMarker = "marker\r7f" }},
	{"user marker empty", func(c *RecoveryChallenge) { c.UserMarker = "" }},
	{"issued time zero", func(c *RecoveryChallenge) { c.IssuedAt = time.Time{} }},
	{"expiry equals issue", func(c *RecoveryChallenge) { c.ExpiresAt = c.IssuedAt }},
	{"expiry before issue", func(c *RecoveryChallenge) { c.ExpiresAt = c.IssuedAt.Add(-time.Second) }},
	{"lineage id with NUL", func(c *RecoveryChallenge) { c.Binding.LineageID = "lin\x00x" }},
	{"checkpoint id empty", func(c *RecoveryChallenge) { c.Binding.CheckpointID = "" }},
	{"original session over 256 bytes", func(c *RecoveryChallenge) { c.Binding.OriginalSessionID = strings.Repeat("s", 257) }},
	{"manifest uppercase hex", func(c *RecoveryChallenge) { c.Binding.ManifestSHA256 = strings.ToUpper(c.Binding.ManifestSHA256) }},
	{"manifest 63 hex", func(c *RecoveryChallenge) { c.Binding.ManifestSHA256 = c.Binding.ManifestSHA256[:63] }},
	{"manifest non-hex", func(c *RecoveryChallenge) { c.Binding.ManifestSHA256 = strings.Repeat("g", 64) }},
	{"covered offset negative", func(c *RecoveryChallenge) { c.Binding.CoversThrough.Offset = -1 }},
	{"covered records negative", func(c *RecoveryChallenge) { c.Binding.CoversThrough.Records = -1 }},
	{"covered hash short", func(c *RecoveryChallenge) { c.Binding.CoversThrough.Hash = "abc" }},
	{"covered zero records with foreign hash", func(c *RecoveryChallenge) {
		c.Binding.CoversThrough = Head{Hash: fixtureHash("foreign")}
	}},
	{"empty head with nonzero native offset", func(c *RecoveryChallenge) {
		c.Binding.CoversThrough = EmptyHead()
		c.Binding.NativeCut = NativeCut{Offset: 5, Records: 0, Hash: EmptyHead().Hash, AdapterVersion: "agentrepo-display-v1"}
		c.Binding.TargetCut = c.Binding.NativeCut
	}},
	{"empty head with foreign native hash", func(c *RecoveryChallenge) {
		c.Binding.CoversThrough = EmptyHead()
		c.Binding.NativeCut = NativeCut{Records: 0, Hash: fixtureHash("foreign"), AdapterVersion: "agentrepo-display-v1"}
		c.Binding.TargetCut = c.Binding.NativeCut
	}},
	{"native cut offset negative", func(c *RecoveryChallenge) { c.Binding.NativeCut.Offset = -1 }},
	{"native cut hash short", func(c *RecoveryChallenge) { c.Binding.NativeCut.Hash = "ABC" }},
	{"native cut adapter empty", func(c *RecoveryChallenge) { c.Binding.NativeCut.AdapterVersion = "" }},
	{"native cut adapter with newline", func(c *RecoveryChallenge) { c.Binding.NativeCut.AdapterVersion = "agentrepo\ndisplay" }},
	{"target cut offset negative", func(c *RecoveryChallenge) { c.Binding.TargetCut.Offset = -5 }},
	{"target cut hash wrong length", func(c *RecoveryChallenge) { c.Binding.TargetCut.Hash = strings.Repeat("0", 63) }},
	{"target cut adapter empty", func(c *RecoveryChallenge) { c.Binding.TargetCut.AdapterVersion = "" }},
	{"agent name empty", func(c *RecoveryChallenge) { c.Binding.Agent.Name = "" }},
	{"agent version empty", func(c *RecoveryChallenge) { c.Binding.Agent.Version = "" }},
	{"agent binary uppercase hex", func(c *RecoveryChallenge) {
		c.Binding.Agent.BinarySHA256 = strings.ToUpper(c.Binding.Agent.BinarySHA256)
	}},
	{"runtime id empty", func(c *RecoveryChallenge) { c.Binding.Target.Runtime.ID = "" }},
	{"runtime device empty", func(c *RecoveryChallenge) { c.Binding.Target.Runtime.DeviceID = "" }},
	{"runtime generation zero", func(c *RecoveryChallenge) { c.Binding.Target.Runtime.Generation = 0 }},
	{"runtime generation negative", func(c *RecoveryChallenge) { c.Binding.Target.Runtime.Generation = -1 }},
	{"runtime machine empty", func(c *RecoveryChallenge) { c.Binding.Target.Runtime.MachineID = "" }},
	{"copy id empty", func(c *RecoveryChallenge) { c.Binding.Target.Copy.ID = "" }},
	{"copy device differs from runtime", func(c *RecoveryChallenge) { c.Binding.Target.Copy.DeviceID = "device-other" }},
	{"copy lineage differs from binding", func(c *RecoveryChallenge) { c.Binding.Target.Copy.LineageID = "lin-other" }},
	{"copy native key with newline", func(c *RecoveryChallenge) { c.Binding.Target.Copy.NativeKey = "a\nb" }},
	{"copy home over 256 bytes", func(c *RecoveryChallenge) { c.Binding.Target.Copy.HomeID = strings.Repeat("h", 257) }},
	{"target os empty", func(c *RecoveryChallenge) { c.Binding.Target.OS = "" }},
	{"code checkpoint differs", func(c *RecoveryChallenge) { c.Binding.Code.CheckpointID = "cp-other" }},
	{"code snapshot 39 hex", func(c *RecoveryChallenge) { c.Binding.Code.SnapshotSHA = c.Binding.Code.SnapshotSHA[:39] }},
	{"code snapshot 65 hex", func(c *RecoveryChallenge) { c.Binding.Code.SnapshotSHA += "a" }},
	{"code tree uppercase", func(c *RecoveryChallenge) { c.Binding.Code.TreeSHA = strings.ToUpper(c.Binding.Code.TreeSHA) }},
	{"code tree non-hex", func(c *RecoveryChallenge) { c.Binding.Code.TreeSHA = strings.Repeat("z", 40) }},
	{"code source head malformed", func(c *RecoveryChallenge) { c.Binding.Code.SourceHEAD = "not-an-oid" }},
	{"code manifest short", func(c *RecoveryChallenge) { c.Binding.Code.ManifestSHA256 = c.Binding.Code.ManifestSHA256[:10] }},
	{"code bundle empty", func(c *RecoveryChallenge) { c.Binding.Code.BundleSHA256 = "" }},
	{"code adapter empty", func(c *RecoveryChallenge) { c.Binding.Code.AdapterVersion = "" }},
	{"code exclude rules empty", func(c *RecoveryChallenge) { c.Binding.Code.ExcludeRules = "" }},
}

func TestMalformedChallengesFailClosed(t *testing.T) {
	priv, pub := testKey(1)
	valid := testChallenge(t)
	att := mustSign(t, priv, testReport(valid, OutcomePassed, passingObservation(valid)))
	for _, tc := range malformedChallengeMutators {
		in := testChallengeInput()
		tc.mut(&in)
		if _, err := NewRecoveryChallenge(in); !errors.Is(err, ErrAttestationChallenge) {
			t.Errorf("%s: constructor returned %v", tc.name, err)
		}
		bad := withChange(valid, tc.mut)
		if _, err := testReport(bad, OutcomePassed, passingObservation(valid)).Sign(priv); !errors.Is(err, ErrAttestationChallenge) {
			t.Errorf("%s: Sign returned %v", tc.name, err)
		}
		if v, err := att.Verify(bad, pub, testNow); !errors.Is(err, ErrAttestationChallenge) || v.Passed {
			t.Errorf("%s: Verify returned verdict=%+v err=%v", tc.name, v, err)
		}
	}
}

func TestMalformedReportFieldsFailClosed(t *testing.T) {
	priv, _ := testKey(1)
	valid := testChallenge(t)
	for _, tc := range []struct {
		name string
		mut  func(*RecoveryReport)
	}{
		{"verifier id with newline", func(r *RecoveryReport) { r.VerifierID = "verifier\n1" }},
		{"verifier id empty", func(r *RecoveryReport) { r.VerifierID = "" }},
		{"version empty", func(r *RecoveryReport) { r.Version = "" }},
	} {
		r := testReport(valid, OutcomePassed, passingObservation(valid))
		tc.mut(&r)
		if _, err := r.Sign(priv); !errors.Is(err, ErrAttestationReport) && !errors.Is(err, ErrAttestationVersion) {
			t.Errorf("%s: Sign returned %v", tc.name, err)
		}
	}
}

func TestOptionalCodeAndCopyFieldsStayOptional(t *testing.T) {
	priv, pub := testKey(1)
	in := testChallengeInput()
	in.Binding.Code = nil
	in.Binding.Target.Copy.HomeID, in.Binding.Target.Copy.FileInstanceID, in.Binding.Target.Copy.NativeKey = "", "", ""
	expected, err := NewRecoveryChallenge(in)
	if err != nil {
		t.Fatalf("code-free challenge rejected: %v", err)
	}
	att := mustSign(t, priv, testReport(expected, OutcomePassed, passingObservation(expected)))
	if v, err := att.Verify(expected, pub, testNow); err != nil || !v.Passed {
		t.Fatalf("code-free passing attestation: verdict=%+v err=%v", v, err)
	}

	// A git object id may use the 64-character SHA-256 width, and source head may stay empty.
	wide := testChallengeInput()
	wide.Binding.Code.SnapshotSHA = fixtureHash("snapshot-sha256")
	wide.Binding.Code.SourceHEAD = ""
	if _, err := NewRecoveryChallenge(wide); err != nil {
		t.Fatalf("64-character git object id rejected: %v", err)
	}
}

func TestConstructorSignAndVerifyDoNotMutateInputs(t *testing.T) {
	priv, pub := testKey(1)
	in := testChallengeInput()
	in.IssuedAt = in.IssuedAt.In(time.FixedZone("UTC+8", 8*3600))
	inBefore := mustJSON(t, in)
	expected, err := NewRecoveryChallenge(in)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(inBefore, mustJSON(t, in)) {
		t.Fatal("constructor mutated its input")
	}
	if expected.IssuedAt.Location() != time.UTC {
		t.Fatal("constructor did not normalize issued time to UTC")
	}
	in.Nonce[0] ^= 0xff
	in.Binding.Code.SnapshotSHA = "changed-by-caller"
	if expected.Nonce[0] == in.Nonce[0] || expected.Binding.Code.SnapshotSHA == "changed-by-caller" {
		t.Fatal("constructed challenge shares memory with the caller")
	}

	report := testReport(expected, OutcomePassed, passingObservation(expected))
	reportBefore := mustJSON(t, report)
	expectedBefore := mustJSON(t, expected)
	att := mustSign(t, priv, report)
	if !bytes.Equal(reportBefore, mustJSON(t, report)) {
		t.Fatal("Sign mutated the report")
	}
	report.Challenge.Binding.Code.SnapshotSHA = fixtureOID("changed-after-sign")
	if v, err := att.Verify(expected, pub, testNow); err != nil || !v.Passed {
		t.Fatalf("attestation changed after caller edit: verdict=%+v err=%v", v, err)
	}
	if !bytes.Equal(expectedBefore, mustJSON(t, expected)) {
		t.Fatal("Verify mutated the expected challenge")
	}
}

func TestSigningPayloadIsDeterministicAndDomainSeparated(t *testing.T) {
	priv, pub := testKey(1)
	expected := testChallenge(t)
	report := testReport(expected, OutcomeFailed, passingObservation(expected))
	first, err := signingPayload(report)
	if err != nil {
		t.Fatal(err)
	}
	zoned := report
	zoned.Challenge.IssuedAt = report.Challenge.IssuedAt.In(time.FixedZone("UTC+8", 8*3600))
	second, err := signingPayload(zoned)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(first, second) || !bytes.HasPrefix(first, []byte(attestationDomain)) {
		t.Fatal("payload is not deterministic across time zones or lacks the domain prefix")
	}
	a1 := mustSign(t, priv, report)
	a2 := mustSign(t, priv, report)
	if !bytes.Equal(mustJSON(t, a1), mustJSON(t, a2)) {
		t.Fatal("identical reports produced different attestation bytes")
	}
	if !ed25519.Verify(pub, first, a1.Signature) {
		t.Fatal("signature does not cover the domain-prefixed payload")
	}
	if ed25519.Verify(pub, first[len(attestationDomain):], a1.Signature) {
		t.Fatal("signature verifies without the domain prefix")
	}
}

func TestPassedAttestationDoesNotAuthorizeCheckpoint(t *testing.T) {
	// No process-global proof hook exists. A signed report alone is still
	// insufficient without the server-resolved State proof context.
	priv, pub := testKey(1)
	expected := testChallenge(t)
	att := mustSign(t, priv, testReport(expected, OutcomePassed, passingObservation(expected)))
	if v, err := att.Verify(expected, pub, testNow); err != nil || !v.Passed {
		t.Fatalf("setup: verdict=%+v err=%v", v, err)
	}
	b := expected.Binding
	cp := Checkpoint{
		ID: b.CheckpointID, NativeCut: b.NativeCut, CoversThrough: b.CoversThrough,
		Manifest: b.ManifestSHA256, Recoverability: "verified", Code: b.Code,
	}
	if (State{}).CanRecover(cp) {
		t.Fatal("a passed attestation authorized a checkpoint")
	}
	ev := ResumeEvidence{SessionID: b.OriginalSessionID, FullHistoryTurns: true, UniqueUserMarker: true, FollowupAssistantTurn: true}
	if tier := ResumeTier(cp, cp.CoversThrough, ev); tier == "verified resume" {
		t.Fatal("a passed attestation raised the checkpoint to verified resume")
	}
}
