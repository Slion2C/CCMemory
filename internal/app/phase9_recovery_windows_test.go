//go:build windows

package app

// Phase-9 Windows protocol-flow fixtures.
//
// This file is TEST-ONLY. It is compiled only for the Windows tests in this
// package and has no production counterpart. It completes the two positive
// fake-Agent flows (hub import/offline source switch, and managed handoff
// restore) against a real Hub, real Runners, real SQLite, and the real CAS.
//
// What is real here:
//   - the final checkpoint, its manifest/objects/code binding, and the CAS
//     ownership/pins are produced by the Runner's production capture;
//   - the target package/code bytes are staged with the production
//     agentstate engine, and the exact production VerifyPackage callback is
//     run over the Hub CAS before a challenge is requested;
//   - the trust key and profile are registered and the challenge is issued and
//     answered through the real administrator recovery HTTP routes, so the
//     acceptances are ordinary SQLite rows written by lineage.RecoveryService
//     after Ed25519 verification of a server-issued challenge;
//   - the copy is registered with the Runner's own device token through the
//     existing copy.register protocol action;
//   - the target native bytes are restored with the production engine at the
//     target HOME the production flow will use (the managed home for a handoff
//     target, the managed home for a Hub start) and at an explicit, known CWD,
//     so the signed copy descriptor is the actual copy descriptor.
//
// What is explicitly synthetic:
//   - the Ed25519 key, its verifier id, the profile id/version, the profile
//     AgentVersion and the signing observer are fixture values. They are
//     labelled "phase9-test-*" and never exist in production.
//   - no Claude/Codex CLI, model, login, credential or environment is used.
//     Only the fake Go Agent built by the tests runs.
//   - the four native-resume facts a real verifier would have to observe
//     (original session id, full prior history, exactly one user marker turn,
//     one completed assistant turn after the marker) are fixture assertions in
//     the signed report, not observations of a real resume. The report also
//     carries measured facts (prior canonical head, target native pre-cut,
//     source unchanged, and the absence of a child process failure), but the
//     whole attestation remains synthetic evidence.
//
// The helpers never install a global proof, a test verifier factory, a
// production test hook, or an "accepted" flag. They only drive the public
// production surfaces a real operator and a real verifier would drive.

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"agentrepo/internal/agentcatalog"
	"agentrepo/internal/agents/claude"
	"agentrepo/internal/platform/fileidentity"
	"agentrepo/internal/runner"
	"agentrepo/internal/runnerengine"
	"agentrepo/internal/sessions/lineage"
	"agentrepo/internal/transport/hubclient"
)

const (
	phase9KeyID          = "phase9-test-trust-key"
	phase9VerifierID     = "phase9-test-verifier"
	phase9ProfileID      = "phase9-test-profile"
	phase9ProfileVersion = "v1"
	phase9RulesVersion   = "phase9-test-rules/v1"
	phase9AgentVersion   = "phase9-test-agent"
)

// phase9Observer is the isolated synthetic verifier for these two fixture
// flows. It signs a report that answers the server-issued challenge. It is
// never registered in production and no production code path can create it.
type phase9Observer struct {
	private        ed25519.PrivateKey
	public         ed25519.PublicKey
	keyID          string
	verifierID     string
	profileID      string
	profileVersion string
}

func newPhase9Observer(t *testing.T) *phase9Observer {
	t.Helper()
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate synthetic phase9 verification key: %v", err)
	}
	return &phase9Observer{
		private: private, public: public,
		keyID: phase9KeyID, verifierID: phase9VerifierID,
		profileID: phase9ProfileID, profileVersion: phase9ProfileVersion,
	}
}

// register registers the synthetic trust key and enabled profile through the
// real administrator recovery routes. repoKey and deviceID scope the fixture
// key exactly as the production flow resolves them; adapterVersion is the real
// cp.NativeCut.AdapterVersion, not a guessed format name.
func (o *phase9Observer) register(t *testing.T, addr, cookie, repoKey, deviceID, agent, adapterVersion, agentBinary string) {
	t.Helper()
	rawBinary, err := os.ReadFile(agentBinary)
	if err != nil {
		t.Fatalf("read fake agent binary for the synthetic profile: %v", err)
	}
	keyBody, err := json.Marshal(struct {
		ID              string   `json:"id"`
		VerifierID      string   `json:"verifierId"`
		PublicKey       []byte   `json:"publicKey"`
		RepoKeys        []string `json:"repoKeys"`
		TargetDeviceIDs []string `json:"targetDeviceIds"`
	}{o.keyID, o.verifierID, o.public, []string{repoKey}, []string{deviceID}})
	if err != nil {
		t.Fatal(err)
	}
	status, raw := hubJSON(t, addr, "POST", "/api/hub/protocol/recovery/keys", cookie, string(keyBody))
	if status != 200 {
		t.Fatalf("register synthetic TEST recovery key: HTTP %d %s", status, raw)
	}
	profileBody, err := json.Marshal(struct {
		ID                    string   `json:"id"`
		Version               string   `json:"version"`
		RulesVersion          string   `json:"rulesVersion"`
		Agent                 string   `json:"agent"`
		AgentVersion          string   `json:"agentVersion"`
		AgentBinarySHA256     string   `json:"agentBinarySha256"`
		TargetOS              string   `json:"targetOs"`
		SessionScope          string   `json:"sessionScope"`
		SourceAdapterVersions []string `json:"sourceAdapterVersions"`
		Enabled               bool     `json:"enabled"`
	}{
		ID: o.profileID, Version: o.profileVersion, RulesVersion: phase9RulesVersion,
		Agent: agent, AgentVersion: phase9AgentVersion, AgentBinarySHA256: sha256Hex(rawBinary),
		TargetOS: runtime.GOOS, SessionScope: RecoverySessionScopeTextOnly,
		SourceAdapterVersions: []string{adapterVersion}, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	status, raw = hubJSON(t, addr, "POST", "/api/hub/protocol/recovery/profiles", cookie, string(profileBody))
	if status != 200 {
		t.Fatalf("register synthetic TEST recovery profile: HTTP %d %s", status, raw)
	}
}

// phase9Issue asks the real RecoveryService for a challenge bound to the frozen
// checkpoint and the exact registered target copy.
func (o *phase9Observer) issue(t *testing.T, addr, cookie string, state lineage.State, cp lineage.Checkpoint, target phase9Target) lineage.RecoveryTask {
	t.Helper()
	body, err := json.Marshal(struct {
		LineageID      string                `json:"lineageId"`
		CheckpointID   string                `json:"checkpointId"`
		KeyID          string                `json:"keyId"`
		ProfileID      string                `json:"profileId"`
		ProfileVersion string                `json:"profileVersion"`
		Target         lineage.TargetRuntime `json:"target"`
		TargetCut      lineage.NativeCut     `json:"targetCut"`
		TTLSeconds     int64                 `json:"ttlSeconds"`
	}{
		LineageID: state.ID, CheckpointID: cp.ID, KeyID: o.keyID,
		ProfileID: o.profileID, ProfileVersion: o.profileVersion,
		Target:    lineage.TargetRuntime{Runtime: target.Runtime, Copy: target.Copy, OS: runtime.GOOS},
		TargetCut: target.TargetCut, TTLSeconds: 900,
	})
	if err != nil {
		t.Fatal(err)
	}
	status, raw := hubJSON(t, addr, "POST", "/api/hub/protocol/recovery/challenges", cookie, string(body))
	if status != 200 {
		t.Fatalf("issue recovery challenge over the real service: HTTP %d %s", status, raw)
	}
	var task lineage.RecoveryTask
	if err := json.Unmarshal(raw, &task); err != nil || task.State != lineage.RecoveryTaskIssued || task.ID == "" {
		t.Fatalf("issued recovery task = %+v, %v, %s", task, err, raw)
	}
	b := task.Challenge.Binding
	if b.LineageID != state.ID || b.CheckpointID != cp.ID || b.ManifestSHA256 != cp.Manifest ||
		b.NativeCut != cp.NativeCut || b.CoversThrough != cp.CoversThrough ||
		b.Target.Runtime != target.Runtime || b.Target.Copy != target.Copy || b.TargetCut != target.TargetCut {
		t.Fatalf("server challenge does not bind the frozen checkpoint and staged target: %+v", b)
	}
	t.Logf("phase9 challenge issued at=%s task=%s checkpoint=%s manifest=%s targetCopy=%s targetRuntime=%s",
		time.Now().UTC().Format(time.RFC3339Nano), task.ID, cp.ID, cp.Manifest, target.Copy.ID, target.Runtime.ID)
	return task
}

// phase9SyntheticObservation answers a challenge. The prior head and the target
// pre-cut are the values the production package verifier measured and the
// server bound. SourceUnchanged is the measured frozen-package immutability
// (the production VerifyPackage callback just accepted the package) plus the
// measured source bytes. The four native-resume facts are fixture claims: no
// real CLI was started or observed.
func phase9SyntheticObservation(b lineage.RecoveryBinding, sourceUnchanged bool) lineage.RecoveryObservation {
	return lineage.RecoveryObservation{
		OriginalSessionID:             b.OriginalSessionID, // server-derived identity; true in the fixture package
		FullHistoryPreserved:          true,                // FIXTURE CLAIM: no real resume ran
		PriorHead:                     b.CoversThrough,     // measured by the production verifier / server binding
		UserMarkerTurns:               1,                   // FIXTURE CLAIM: the challenge marker was never typed
		AssistantCompletedAfterMarker: true,                // FIXTURE CLAIM: no real assistant turn ran
		TargetPreCut:                  b.TargetCut,         // measured from the staged target bytes
		SourceUnchanged:               sourceUnchanged,     // measured frozen package and source bytes
		ExitCode:                      0,                   // no child process was started by this verification-only stage
		TimedOut:                      false,
		OutputTruncated:               false,
	}
}

// submit signs and posts the report through the real RecoveryService. The
// production service verifies the Ed25519 signature against the stored key and
// challenge, re-runs the package callback outside the writer transaction, and
// only then stores the acceptance.
func (o *phase9Observer) submit(t *testing.T, addr, cookie string, task lineage.RecoveryTask, observation lineage.RecoveryObservation) lineage.RecoveryTask {
	t.Helper()
	report := lineage.RecoveryReport{
		Version:     lineage.AttestationVersion,
		VerifierID:  o.verifierID,
		Challenge:   task.Challenge,
		Outcome:     lineage.OutcomePassed,
		Observation: observation,
	}
	attestation, err := report.Sign(o.private)
	if err != nil {
		t.Fatalf("sign synthetic phase9 report: %v", err)
	}
	body, err := json.Marshal(attestation)
	if err != nil {
		t.Fatal(err)
	}
	status, raw := hubJSON(t, addr, "POST", "/api/hub/protocol/recovery/tasks/"+task.ID+"/attestation", cookie, string(body))
	if status != 200 {
		t.Fatalf("submit signed recovery attestation: HTTP %d %s", status, raw)
	}
	var done lineage.RecoveryTask
	if err := json.Unmarshal(raw, &done); err != nil || done.State != lineage.RecoveryTaskAccepted || done.AcceptanceID == "" || done.ReportSHA256 == "" {
		t.Fatalf("accepted recovery task = %+v, %v, %s", done, err, raw)
	}
	if done.CheckpointID != task.CheckpointID {
		t.Fatalf("acceptance names checkpoint %q, task chose %q", done.CheckpointID, task.CheckpointID)
	}
	t.Logf("phase9 attestation accepted at=%s task=%s acceptance=%s checkpoint=%s",
		time.Now().UTC().Format(time.RFC3339Nano), done.ID, done.AcceptanceID, done.CheckpointID)
	return done
}

// phase9Target is the exact measurement of one verification-only target stage.
type phase9Target struct {
	Home            string
	CWD             string
	Runtime         lineage.Runtime
	Copy            lineage.Copy
	TargetCut       lineage.NativeCut
	SourceUnchanged bool
}

// phase9RunnerToken waits for the Runner's durable device token. The token is
// used only as the Runner's own credential for the authorized protocol actions
// and session-package reads below.
func phase9RunnerToken(t *testing.T, dataDir string) string {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		id, err := runner.Load(dataDir)
		if err == nil && id.Token != "" {
			return id.Token
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("runner under %s has no durable paired device token", dataDir)
	return ""
}

// phase9Snapshot returns the Runner's own protocol snapshot, including its
// current runtime record and the visible lineage/copy rows.
func phase9Snapshot(t *testing.T, ctx context.Context, hubURL, token string) lineage.Snapshot {
	t.Helper()
	client := &hubclient.ControlClient{HubURL: hubURL}
	deadline := time.Now().Add(30 * time.Second)
	var last error
	for time.Now().Before(deadline) {
		if err := ctx.Err(); err != nil {
			t.Fatalf("protocol snapshot context: %v", err)
		}
		snap, err := client.ProtocolSnapshot(ctx, token)
		if err == nil && snap.Runtime.DeviceID != "" && snap.Runtime.Generation > 0 {
			return snap
		}
		last = err
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("runner protocol snapshot unavailable: %v", last)
	return lineage.Snapshot{}
}

// phase9State returns the named lineage from a Runner snapshot.
func phase9State(t *testing.T, snap lineage.Snapshot, id string) lineage.State {
	t.Helper()
	for _, state := range snap.States {
		if state.ID == id {
			return state
		}
	}
	t.Fatalf("lineage %q missing from runner protocol snapshot", id)
	return lineage.State{}
}

// phase9TransferTargetHome mirrors transferPreparation's production formula for
// a managed target home: <data-dir>/runner/homes/<hex sha256(run id)>/<agent>.
// data-dir is normalized the same way Config normalization does before the
// Runner uses it.
func phase9TransferTargetHome(dataDir, runID, agent string) string {
	if abs, err := filepath.Abs(dataDir); err == nil {
		dataDir = abs
	}
	sum := sha256.Sum256([]byte(runID))
	return filepath.Join(dataDir, "runner", "homes", hex.EncodeToString(sum[:]), agent)
}

// phase9StageRecoveryTarget materializes the frozen package at the exact
// intended production target and registers that actual copy descriptor. It is
// an explicit operator verification-only stage: it never activates a Run and
// never writes an accepted flag.
//
// Ordering: production bytes are staged with the same engine and target the
// production flow will use, the target native pre-cut is measured from those
// bytes, the production code binding verifier and the production recovery
// package callback are run, and only then is the copy registered. Source bytes
// are compared before and after the stage so SourceUnchanged is measured.
func phase9StageRecoveryTarget(t *testing.T, ctx context.Context, hubURL, hubDir, home, cwd, sourcePath, agentBin, token string, snap lineage.Snapshot, state lineage.State, cp lineage.Checkpoint) phase9Target {
	t.Helper()
	var sourceCopy lineage.Copy
	for _, copy := range snap.Copies {
		if copy.ID == cp.Claim.CopyID {
			sourceCopy = copy
		}
	}
	if sourceCopy.ID == "" {
		t.Fatalf("checkpoint %q names source copy %q, which is absent from the snapshot", cp.ID, cp.Claim.CopyID)
	}
	if cp.Code == nil {
		t.Fatalf("final checkpoint %q has no code binding; the production recovery scope requires one", cp.ID)
	}
	sourceBefore, err := os.ReadFile(sourcePath)
	if err != nil {
		t.Fatalf("read source native file before the verification-only stage: %v", err)
	}
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatalf("create intended target HOME: %v", err)
	}
	if info, err := os.Stat(cwd); err != nil || !info.IsDir() {
		t.Fatalf("intended target CWD %q is not a directory: %v", cwd, err)
	}

	scratch := t.TempDir()
	client := &hubclient.BlobClient{HubURL: hubURL, Token: token, DownloadPrefix: "/api/hub/sessions/" + state.ID + "/objects/"}
	manifestPath := filepath.Join(scratch, "manifest.json")
	if err := client.Download(ctx, cp.Manifest, manifestPath); err != nil {
		t.Fatalf("download frozen manifest from the Hub CAS: %v", err)
	}
	rawManifest, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	engine := agentcatalog.Default().StateEngine()
	manifest, err := engine.ReadManifest(rawManifest)
	if err != nil {
		t.Fatalf("read frozen manifest: %v", err)
	}
	target, err := engine.ProbeTargetFor(ctx, manifest.Agent, agentBin, home)
	if err != nil {
		t.Fatalf("probe intended target: %v", err)
	}
	target.CWD = cwd
	staged, err := engine.Stage(ctx, manifest, scratch, client.Download)
	if err != nil {
		t.Fatalf("stage byte-verified package: %v", err)
	}
	plan, err := engine.PlanRestore(manifest, staged, target)
	if err != nil {
		t.Fatalf("plan target restore: %v", err)
	}
	if err := engine.ApplyRestore(ctx, plan); err != nil {
		t.Fatalf("apply target restore: %v", err)
	}
	adapter, ok := engine.For(manifest.Agent)
	if !ok {
		t.Fatalf("no production adapter for %q", manifest.Agent)
	}
	mainDst := ""
	for _, file := range plan.Files {
		if file.Kind == adapter.MainKind() {
			mainDst = file.Dst
		}
	}
	if mainDst == "" {
		t.Fatal("target restore plan has no main transcript")
	}
	file, err := os.Open(mainDst)
	if err != nil {
		t.Fatalf("open staged target transcript: %v", err)
	}
	stats, scanErr := lineage.ReadTranscriptStats(ctx, file, claude.Transcript{})
	closeErr := file.Close()
	if scanErr != nil || closeErr != nil {
		t.Fatalf("measure staged target transcript: %v %v", scanErr, closeErr)
	}
	if !stats.Complete {
		t.Fatal("staged target transcript does not end on a record boundary")
	}
	if stats.Head != cp.CoversThrough {
		t.Fatalf("staged target head %+v does not reproduce the frozen canonical head %+v", stats.Head, cp.CoversThrough)
	}

	canonicalHome, err := filepath.EvalSymlinks(home)
	if err != nil {
		t.Fatalf("resolve intended target HOME: %v", err)
	}
	canonicalHome, err = filepath.Abs(canonicalHome)
	if err != nil {
		t.Fatalf("absolute intended target HOME: %v", err)
	}
	instance, err := fileidentity.ID(mainDst)
	if err != nil {
		t.Fatalf("identify staged target file instance: %v", err)
	}
	copy := lineage.Copy{
		ID:             runner.PhysicalCopyID(snap.Runtime.DeviceID, canonicalHome, instance, sourceCopy.NativeKey),
		DeviceID:       snap.Runtime.DeviceID,
		HomeID:         canonicalHome,
		FileInstanceID: instance,
		NativeKey:      sourceCopy.NativeKey,
		LineageID:      state.ID,
	}

	// Byte-verify the exact production package and code binding against the Hub
	// CAS before any copy is registered or any challenge is requested. The
	// callback used here is the production recovery VerifyPackage callback, not
	// a test replacement.
	if err := verifyCodeBindingContext(ctx, hubDir, cp); err != nil {
		t.Fatalf("production code binding verification failed for %q: %v", cp.ID, err)
	}
	pkg, err := recoveryPackageVerifier(hubDir, agentcatalog.Default())(ctx, state, sourceCopy, cp)
	if err != nil {
		t.Fatalf("production recovery package verification failed for %q: %v", cp.ID, err)
	}
	if pkg.OriginalSessionID != manifest.NativeSessionID || pkg.Agent != manifest.Agent ||
		pkg.SourceAdapterVersion != cp.NativeCut.AdapterVersion || pkg.SessionScope != RecoverySessionScopeTextOnly {
		t.Fatalf("production recovery package facts = %+v, manifest %q", pkg, manifest.NativeSessionID)
	}

	control := &hubclient.ControlClient{HubURL: hubURL}
	result, err := control.ProtocolAction(ctx, token, lineage.Request{
		Version: lineage.Version, Action: "copy.register", RequestID: newRequestID(),
		Runtime: snap.Runtime, LineageID: state.ID, Copy: copy,
	})
	if err != nil {
		t.Fatalf("register the exact staged target copy through the Runner protocol: %v", err)
	}
	if result.Copy == nil || *result.Copy != copy {
		t.Fatalf("registered target copy = %+v, want %+v", result.Copy, copy)
	}

	sourceAfter, err := os.ReadFile(sourcePath)
	if err != nil {
		t.Fatalf("read source native file after the verification-only stage: %v", err)
	}
	if !bytes.Equal(sourceBefore, sourceAfter) {
		t.Fatal("source native bytes changed during the verification-only stage")
	}
	t.Logf("phase9 verified target staged at=%s copy=%s home=%s instance=%s targetCut={offset:%d records:%d hash:%s adapter:%s}",
		time.Now().UTC().Format(time.RFC3339Nano), copy.ID, copy.HomeID, copy.FileInstanceID,
		stats.Cut.Offset, stats.Cut.Records, stats.Cut.Hash, stats.Cut.AdapterVersion)

	return phase9Target{Home: canonicalHome, CWD: plan.Target.CWD, Runtime: snap.Runtime, Copy: copy, TargetCut: stats.Cut, SourceUnchanged: true}
}

// phase9ManagedTargetHome mirrors hub_runner's managed target home for a Hub
// start: <data-dir>/runner/homes/<runnerengine.ManagedDirectoryKey(runID)>/<agent>. The
// protocol source scans these managed homes, so an operator-staged copy there is
// visible to production preparation exactly as a restored copy would be.
func phase9ManagedTargetHome(dataDir, runID, agent string) string {
	if abs, err := filepath.Abs(dataDir); err == nil {
		dataDir = abs
	}
	return filepath.Join(dataDir, "runner", "homes", runnerengine.ManagedDirectoryKey(runID), agent)
}

// phase9WaitRecoverable waits until the production read model names the accepted
// checkpoint for the lineage. A stored label or a client flag can never produce
// this; only the accepted SQLite evidence can.
func phase9WaitRecoverable(t *testing.T, addr, cookie, lineageID string) lineage.SessionView {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	var last []byte
	for time.Now().Before(deadline) {
		_, raw := hubJSON(t, addr, "GET", "/api/hub/sessions", cookie, "")
		last = raw
		var views []lineage.SessionView
		if json.Unmarshal(raw, &views) == nil {
			for _, view := range views {
				if view.State.ID == lineageID && view.State.Recoverable && view.State.RecoverableCheckpoint != "" {
					return view
				}
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("lineage %q never became recoverable from accepted evidence: %s", lineageID, last)
	return lineage.SessionView{}
}

// phase9WaitCandidate waits until the target Runner's own scan reports the
// staged copy under the lineage. Starting a Hub Run before this would make
// production preparation miss the copy and fail the start intent.
func phase9WaitCandidate(t *testing.T, addr, cookie, deviceID, copyID, lineageID string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	var last []byte
	for time.Now().Before(deadline) {
		_, raw := hubJSON(t, addr, "GET", "/api/hub/candidates", cookie, "")
		last = raw
		var inventory lineage.Inventory
		if json.Unmarshal(raw, &inventory) == nil {
			for _, candidate := range inventory.Candidates {
				if candidate.DeviceID == deviceID && candidate.CopyID == copyID && candidate.LineageID == lineageID {
					return
				}
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("target runner never reported staged copy %q for lineage %q: %s", copyID, lineageID, last)
}

// phase9RequestScan asks the target Runner to rescan its native roots (including
// its managed homes) and to report the new inventory. Runner discovery is
// scan-driven, not periodic, so this is the production action that exposes an
// operator-staged copy at a managed target HOME.
func phase9RequestScan(t *testing.T, addr, cookie, deviceID string) {
	t.Helper()
	body, err := json.Marshal(map[string]string{"deviceId": deviceID})
	if err != nil {
		t.Fatal(err)
	}
	status, raw := hubJSON(t, addr, "POST", "/api/hub/scan", cookie, string(body))
	if status != 200 {
		t.Fatalf("request target runner scan: HTTP %d %s", status, raw)
	}
}

// phase9VerifiedPackageTarget asserts the target the accepted proof names is the
// exact registered copy the production flow will use, so a misleading label or
// a different physical path cannot be passed off as this target.
func phase9VerifiedPackageTarget(t *testing.T, view lineage.SessionView, cp lineage.Checkpoint, target phase9Target) {
	t.Helper()
	status, ok := view.State.Recovery[cp.ID]
	if !ok || len(status.EvidenceIDs) == 0 {
		t.Fatalf("accepted evidence missing from the production read model: %+v", status)
	}
	for _, candidate := range status.Targets {
		if candidate.Runtime == target.Runtime && candidate.Copy == target.Copy {
			if len(candidate.EvidenceIDs) == 0 {
				t.Fatalf("signed target carries no evidence ids: %+v", candidate)
			}
			return
		}
	}
	t.Fatalf("production read model targets %+v do not name runtime %+v copy %+v", status.Targets, target.Runtime, target.Copy)
}
