package sqlite

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"agentrepo/internal/sessions/lineage"
)

// Every key and signature here is synthetic. No test runs an Agent, a model, a credential or the
// network. The package callback is a fake that returns fixed facts, or runs a scripted change.

// submitWorld is one real SQLite lineage with an enabled recovery service. Device a holds the
// checkpoint, and the task targets device a.
type submitWorld struct {
	*recoveryWorld
	now       time.Time
	svc       *lineage.RecoveryService
	calls     int
	onPackage func(context.Context, lineage.State, lineage.Copy, lineage.Checkpoint) (lineage.RecoveryPackage, error)
}

var (
	submitAdmin = lineage.Caller{Principal: "admin-1", Admin: true}
	submitDevA  = lineage.Caller{Principal: "device:a", DeviceID: "a", Repos: []string{"git:host/org/repo"}}
	submitDevB  = lineage.Caller{Principal: "device:b", DeviceID: "b", Repos: []string{"git:host/org/repo"}}
)

func newSubmitWorld(t *testing.T) *submitWorld {
	t.Helper()
	rw := newRecoveryWorld(t)
	rw.seed()
	sw := &submitWorld{recoveryWorld: rw, now: recoveryT0.Add(10 * time.Minute)}
	cp := rw.cp
	cp.Claim = lineage.Claim{CopyID: "copy-a"}
	rw.putCheckpoint(cp)
	rw.f.putObject(rw.manifest, 22, "a", "codex:session", "checkpoint-manifest")
	sw.svc = lineage.NewRecoveryService(rw.f.store, sw.options(true))
	return sw
}

func (sw *submitWorld) options(enabled bool) lineage.RecoveryOptions {
	return lineage.RecoveryOptions{
		Enabled: enabled,
		Now:     func() time.Time { return sw.now },
		VerifyPackage: func(ctx context.Context, st lineage.State, src lineage.Copy, cp lineage.Checkpoint) (lineage.RecoveryPackage, error) {
			sw.calls++
			if sw.onPackage != nil {
				return sw.onPackage(ctx, st, src, cp)
			}
			return submitPackage(), nil
		},
	}
}

// submitPackage returns facts that match the profile and the binding of every task in this file.
func submitPackage() lineage.RecoveryPackage {
	return lineage.RecoveryPackage{OriginalSessionID: "codex-session-1", Agent: "codex", SourceAdapterVersion: "codex-adapter-1", SessionScope: "session"}
}

// submitFacts returns the observation of a clean resume for task.
func submitFacts(task lineage.RecoveryTask) lineage.RecoveryObservation {
	b := task.Challenge.Binding
	return lineage.RecoveryObservation{
		OriginalSessionID: b.OriginalSessionID, FullHistoryPreserved: true, PriorHead: b.CoversThrough,
		UserMarkerTurns: 1, AssistantCompletedAfterMarker: true, TargetPreCut: b.TargetCut, SourceUnchanged: true,
	}
}

// issue stores one issued task for device a.
func (sw *submitWorld) issue(id string) lineage.RecoveryTask {
	sw.t.Helper()
	task := sw.task(id, sw.f.a, sw.f.ca)
	sw.must(func(tx lineage.RecoveryTransaction) error { return tx.PutRecoveryTask(task) })
	return task
}

// stored reads one task through a fresh transaction.
func (sw *submitWorld) stored(id string) lineage.RecoveryTask {
	sw.t.Helper()
	var task lineage.RecoveryTask
	sw.must(func(tx lineage.RecoveryTransaction) error {
		var err error
		task, err = tx.RecoveryTask(id)
		return err
	})
	return task
}

// checkpoint reads one stored checkpoint of lineage x0, exactly as stored.
func (sw *submitWorld) checkpoint(id string) lineage.Checkpoint {
	sw.t.Helper()
	var cp lineage.Checkpoint
	sw.must(func(tx lineage.RecoveryTransaction) error {
		st, err := tx.RecoveryState("x0")
		cp = st.Checkpoints[id]
		return err
	})
	return cp
}

// signed signs a report for task with the synthetic verifier key. Sign refuses a pass with unmet
// facts, so those reports come from submitSignUnmet.
func (sw *submitWorld) signed(task lineage.RecoveryTask, outcome string, obs lineage.RecoveryObservation) lineage.RecoveryAttestation {
	sw.t.Helper()
	report := lineage.RecoveryReport{Version: lineage.AttestationVersion, VerifierID: "verifier-1", Challenge: task.Challenge, Outcome: outcome, Observation: obs}
	att, err := report.Sign(sw.priv)
	if err != nil {
		sw.t.Fatal(err)
	}
	return att
}

// submitSignUnmet signs a passing report whose marker count is wrong. It signs the same
// domain-separated payload that the lineage package verifies, because Sign refuses this report.
func (sw *submitWorld) submitSignUnmet(task lineage.RecoveryTask) lineage.RecoveryAttestation {
	sw.t.Helper()
	obs := submitFacts(task)
	obs.UserMarkerTurns = 2
	report := lineage.RecoveryReport{Version: lineage.AttestationVersion, VerifierID: "verifier-1", Challenge: task.Challenge, Outcome: lineage.OutcomePassed, Observation: obs}
	body, err := json.Marshal(report)
	if err != nil {
		sw.t.Fatal(err)
	}
	payload := append([]byte("agentrepo/lineage/recovery-attestation/v1\x00"), body...)
	return lineage.RecoveryAttestation{Report: report, Signature: ed25519.Sign(sw.priv, payload)}
}

// submitPass is a clean signed pass for task.
func (sw *submitWorld) submitPass(task lineage.RecoveryTask) lineage.RecoveryAttestation {
	return sw.signed(task, lineage.OutcomePassed, submitFacts(task))
}

// A passing attestation is accepted, its acceptance is stored at the receive time, its objects are
// pinned, and the lineage row bytes do not change. An exact replay returns the same receipt after
// the challenge expires. A different report for the same task conflicts.
func TestRecoverySubmitPassAcceptsOnceAndReplaysExactly(t *testing.T) {
	sw := newSubmitWorld(t)
	ctx := context.Background()
	task := sw.issue("task-1")
	att := sw.submitPass(task)
	before := rawLineageState(t, sw.f.store)

	got, err := sw.svc.SubmitAttestation(ctx, submitDevA, att)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != lineage.RecoveryTaskAccepted || got.AcceptanceID == "" || got.FinishedAt == nil || !got.FinishedAt.Equal(sw.now) {
		t.Fatalf("accepted receipt: %+v", got)
	}
	var acc lineage.RecoveryAcceptance
	sw.must(func(tx lineage.RecoveryTransaction) error {
		var err error
		acc, err = tx.RecoveryAcceptance(got.AcceptanceID)
		return err
	})
	if !acc.AcceptedAt.Equal(sw.now) || acc.ReportSHA256 != got.ReportSHA256 {
		t.Fatalf("acceptance: %+v", acc)
	}
	if n := sw.count(`SELECT COUNT(*) FROM protocol_recovery_pins WHERE acceptance_id=?`, got.AcceptanceID); n != 1 {
		t.Fatalf("pins for the acceptance: %d", n)
	}
	if after := rawLineageState(t, sw.f.store); after != before {
		t.Fatal("accepting a report rewrote the lineage row")
	}

	sw.now = task.Challenge.ExpiresAt.Add(time.Hour)
	again, err := sw.svc.SubmitAttestation(ctx, submitDevA, att)
	if err != nil || again.State != got.State || again.ReportSHA256 != got.ReportSHA256 || again.AcceptanceID != got.AcceptanceID {
		t.Fatalf("exact replay after expiry: %+v %v", again, err)
	}
	failed := sw.signed(task, lineage.OutcomeFailed, submitFacts(task))
	if _, err := sw.svc.SubmitAttestation(ctx, submitDevA, failed); !errors.Is(err, lineage.ErrConflict) {
		t.Fatalf("different report for an accepted task: %v", err)
	}
	if sw.calls != 1 || sw.stored("task-1").State != lineage.RecoveryTaskAccepted {
		t.Fatalf("callback calls %d, stored state %q", sw.calls, sw.stored("task-1").State)
	}
}

// Disabled service and nil VerifyPackage both return ErrUnsupported before any state changes.
func TestRecoverySubmitIsUnsupportedWhenDisabledOrUnpackaged(t *testing.T) {
	sw := newSubmitWorld(t)
	ctx := context.Background()
	task := sw.issue("task-1")
	att := sw.submitPass(task)

	disabled := lineage.NewRecoveryService(sw.f.store, sw.options(false))
	if _, err := disabled.SubmitAttestation(ctx, submitDevA, att); !errors.Is(err, lineage.ErrUnsupported) {
		t.Fatalf("disabled service: %v", err)
	}
	noPackage := lineage.NewRecoveryService(sw.f.store, lineage.RecoveryOptions{Enabled: true, Now: func() time.Time { return sw.now }})
	if _, err := noPackage.SubmitAttestation(ctx, submitDevA, att); !errors.Is(err, lineage.ErrUnsupported) {
		t.Fatalf("nil VerifyPackage: %v", err)
	}
	if sw.calls != 0 || sw.stored("task-1").State != lineage.RecoveryTaskIssued {
		t.Fatalf("refused submit changed state: calls=%d state=%q", sw.calls, sw.stored("task-1").State)
	}
}

// Failed and unproven reports are terminal receipts. Each one is stored with its digest and a fixed
// code, its exact replay returns the receipt, and a later pass for the same task conflicts.
func TestRecoverySubmitFailedAndUnprovenAreFinalReceipts(t *testing.T) {
	sw := newSubmitWorld(t)
	ctx := context.Background()
	cases := []struct {
		id, outcome, state, code string
	}{
		{"task-failed", lineage.OutcomeFailed, lineage.RecoveryTaskFailed, "resume-failed"},
		{"task-unproven", lineage.OutcomeUnproven, lineage.RecoveryTaskUnproven, "resume-unproven"},
	}
	for _, c := range cases {
		task := sw.issue(c.id)
		att := sw.signed(task, c.outcome, submitFacts(task))
		got, err := sw.svc.SubmitAttestation(ctx, submitDevA, att)
		if err != nil || got.State != c.state || got.ErrorCode != c.code || got.FinishedAt == nil || got.ReportSHA256 == "" || got.AcceptanceID != "" {
			t.Fatalf("%s receipt: %+v %v", c.id, got, err)
		}
		again, err := sw.svc.SubmitAttestation(ctx, submitDevA, att)
		if err != nil || again.State != c.state || again.ReportSHA256 != got.ReportSHA256 {
			t.Fatalf("%s replay: %+v %v", c.id, again, err)
		}
		if _, err := sw.svc.SubmitAttestation(ctx, submitDevA, sw.submitPass(task)); !errors.Is(err, lineage.ErrConflict) {
			t.Fatalf("%s then pass: %v", c.id, err)
		}
	}
	if n := sw.count(`SELECT COUNT(*) FROM protocol_recovery_acceptances`); n != 0 {
		t.Fatalf("terminal failures stored %d acceptances", n)
	}
	if sw.calls != 0 {
		t.Fatalf("failed or unproven reports ran the package check %d times", sw.calls)
	}
}

// A signed pass that misses a resume fact is an unproven receipt, and it does not run the package
// check.
func TestRecoverySubmitSignedPassWithUnmetFactsIsUnproven(t *testing.T) {
	sw := newSubmitWorld(t)
	task := sw.issue("task-1")
	got, err := sw.svc.SubmitAttestation(context.Background(), submitDevA, sw.submitSignUnmet(task))
	if err != nil || got.State != lineage.RecoveryTaskUnproven || got.ErrorCode != "resume-facts-unmet" {
		t.Fatalf("unmet pass: %+v %v", got, err)
	}
	if sw.calls != 0 {
		t.Fatalf("unmet pass ran the package check %d times", sw.calls)
	}
}

// Forged, mismatched or malformed reports return an error and consume no nonce. The same task then
// accepts a valid pass.
func TestRecoverySubmitForgedAndMalformedReportsConsumeNothing(t *testing.T) {
	sw := newSubmitWorld(t)
	ctx := context.Background()
	task := sw.issue("task-1")
	good := sw.submitPass(task)

	tampered := good
	tampered.Signature = append([]byte(nil), good.Signature...)
	tampered.Signature[0] ^= 0xff
	wrongKey := signWith(t, syntheticKey("impostor"), task)
	badVersion := good
	badVersion.Report.Version = "recovery-attestation/v0"
	wrongChallenge := good
	wrongChallenge.Report.Challenge.UserMarker = "marker-other"
	otherVerifier := sw.signed(task, lineage.OutcomePassed, submitFacts(task))
	otherVerifier.Report.VerifierID = "verifier-2"

	cases := []struct {
		name string
		att  lineage.RecoveryAttestation
		want error
	}{
		{"tampered signature", tampered, lineage.ErrAttestationSignature},
		{"signed by another key", wrongKey, lineage.ErrAttestationSignature},
		{"unknown version", badVersion, lineage.ErrAttestationVersion},
		{"challenge differs", wrongChallenge, lineage.ErrAttestationMismatch},
		{"verifier differs from task", otherVerifier, lineage.ErrRecoveryInvalid},
	}
	for _, c := range cases {
		if _, err := sw.svc.SubmitAttestation(ctx, submitDevA, c.att); !errors.Is(err, c.want) {
			t.Fatalf("%s: got %v want %v", c.name, err, c.want)
		}
	}
	if sw.calls != 0 || sw.stored("task-1").State != lineage.RecoveryTaskIssued {
		t.Fatalf("rejected reports consumed the task: calls=%d state=%q", sw.calls, sw.stored("task-1").State)
	}
	if got, err := sw.svc.SubmitAttestation(ctx, submitDevA, good); err != nil || got.State != lineage.RecoveryTaskAccepted {
		t.Fatalf("valid pass after rejections: %+v %v", got, err)
	}
}

// A report is refused before the window opens and before it closes, and every ACL rule applies. A
// refusal here consumes nothing.
func TestRecoverySubmitWindowAndCallerRules(t *testing.T) {
	sw := newSubmitWorld(t)
	ctx := context.Background()
	task := sw.issue("task-1")
	good := sw.submitPass(task)

	sw.now = task.Challenge.ExpiresAt
	if _, err := sw.svc.SubmitAttestation(ctx, submitDevA, good); !errors.Is(err, lineage.ErrAttestationWindow) {
		t.Fatalf("expired on arrival: %v", err)
	}
	sw.now = recoveryT0.Add(10 * time.Minute)

	callers := map[string]lineage.Caller{
		"no repo grant":   {Principal: "device:a", DeviceID: "a"},
		"other device":    submitDevB,
		"no principal":    {DeviceID: "a", Repos: []string{"git:host/org/repo"}},
		"admin no caller": {Admin: true},
	}
	for name, caller := range callers {
		if _, err := sw.svc.SubmitAttestation(ctx, caller, good); !errors.Is(err, lineage.ErrForbidden) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if sw.calls != 0 || sw.stored("task-1").State != lineage.RecoveryTaskIssued {
		t.Fatalf("refused caller consumed the task: calls=%d", sw.calls)
	}
	if got, err := sw.svc.SubmitAttestation(ctx, submitDevA, good); err != nil || got.State != lineage.RecoveryTaskAccepted {
		t.Fatalf("target device after refusals: %+v %v", got, err)
	}
}

// A change after the package check stores a rejected receipt. The task is never accepted and nothing
// is pinned. A change before the check stops the check from running at all.
func TestRecoverySubmitRaceAfterCheckRejectsWithoutAccepting(t *testing.T) {
	revokeKey := func(sw *submitWorld, _ lineage.Checkpoint) {
		sw.must(func(tx lineage.RecoveryTransaction) error {
			return tx.RevokeRecoveryTrustKey("verifier-key-1", sw.now, "rotated")
		})
	}
	revokeProfile := func(sw *submitWorld, _ lineage.Checkpoint) {
		sw.must(func(tx lineage.RecoveryTransaction) error {
			return tx.RevokeRecoveryProfile("profile-1", "v1", sw.now, "retired")
		})
	}
	bumpRuntime := func(sw *submitWorld, _ lineage.Checkpoint) {
		sw.must(func(tx lineage.RecoveryTransaction) error {
			rt := sw.f.a
			rt.Generation++
			return tx.PutRuntime(rt)
		})
	}
	moveHead := func(sw *submitWorld, cp lineage.Checkpoint) {
		cp.CoversThrough = lineage.Head{Offset: 1, Records: 1, Hash: digestOf([]byte("moved"))}
		sw.putCheckpoint(cp)
	}
	archive := func(sw *submitWorld, cp lineage.Checkpoint) {
		cp.Archived = true
		sw.putCheckpoint(cp)
	}
	cases := []struct {
		name   string
		code   string
		before bool
		mutate func(*submitWorld, lineage.Checkpoint)
	}{
		{"key revoked before submit", "policy-changed", true, revokeKey},
		{"key revoked after check", "policy-changed", false, revokeKey},
		{"profile revoked after check", "policy-changed", false, revokeProfile},
		{"runtime generation after check", "runtime-changed", false, bumpRuntime},
		{"head moved after check", "head-changed", false, moveHead},
		{"checkpoint archived after check", "package-changed", false, archive},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sw := newSubmitWorld(t)
			ctx := context.Background()
			task := sw.issue("task-1")
			att := sw.submitPass(task)
			if c.before {
				c.mutate(sw, sw.checkpoint("cp-1"))
			} else {
				sw.onPackage = func(_ context.Context, _ lineage.State, _ lineage.Copy, cp lineage.Checkpoint) (lineage.RecoveryPackage, error) {
					c.mutate(sw, cp)
					return submitPackage(), nil
				}
			}
			got, err := sw.svc.SubmitAttestation(ctx, submitDevA, att)
			if err != nil || got.State != lineage.RecoveryTaskRejected || got.ErrorCode != c.code || got.ReportSHA256 == "" {
				t.Fatalf("receipt: %+v %v", got, err)
			}
			wantCalls := 1
			if c.before {
				wantCalls = 0
			}
			if sw.calls != wantCalls {
				t.Fatalf("package check ran %d times, want %d", sw.calls, wantCalls)
			}
			if n := sw.count(`SELECT COUNT(*) FROM protocol_recovery_acceptances`); n != 0 {
				t.Fatalf("rejected task stored %d acceptances", n)
			}
			if n := sw.count(`SELECT COUNT(*) FROM protocol_recovery_pins`); n != 0 {
				t.Fatalf("rejected task stored %d pins", n)
			}
			again, err := sw.svc.SubmitAttestation(ctx, submitDevA, att)
			if err != nil || again.State != lineage.RecoveryTaskRejected || again.ErrorCode != c.code {
				t.Fatalf("replay of the rejection: %+v %v", again, err)
			}
		})
	}
}

// A callback error becomes an unproven receipt with a fixed code. The raw error text is dropped, and
// the nonce is consumed, so a different report for the task conflicts.
func TestRecoverySubmitCallbackFailureIsUnprovenAndConsumesNonce(t *testing.T) {
	sw := newSubmitWorld(t)
	ctx := context.Background()
	task := sw.issue("task-1")
	att := sw.submitPass(task)
	sw.onPackage = func(context.Context, lineage.State, lineage.Copy, lineage.Checkpoint) (lineage.RecoveryPackage, error) {
		return lineage.RecoveryPackage{}, errors.New(`read E:\secret\wal.db: access denied`)
	}
	got, err := sw.svc.SubmitAttestation(ctx, submitDevA, att)
	if err != nil || got.State != lineage.RecoveryTaskUnproven || got.ErrorCode != "package-verify-failed" {
		t.Fatalf("callback failure: %+v %v", got, err)
	}
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "secret") || strings.Contains(string(raw), "wal.db") {
		t.Fatalf("receipt leaks the callback error: %s", raw)
	}
	failed := sw.signed(task, lineage.OutcomeFailed, submitFacts(task))
	if _, err := sw.svc.SubmitAttestation(ctx, submitDevA, failed); !errors.Is(err, lineage.ErrConflict) {
		t.Fatalf("nonce reused after a callback failure: %v", err)
	}
}

// A cancelled check is not a failure. It returns the context error and leaves the nonce unused, so
// the same report can be submitted again.
func TestRecoverySubmitCancelledCheckDoesNotConsume(t *testing.T) {
	sw := newSubmitWorld(t)
	task := sw.issue("task-1")
	att := sw.submitPass(task)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sw.onPackage = func(context.Context, lineage.State, lineage.Copy, lineage.Checkpoint) (lineage.RecoveryPackage, error) {
		cancel()
		return lineage.RecoveryPackage{}, context.Canceled
	}
	if _, err := sw.svc.SubmitAttestation(ctx, submitDevA, att); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled check: %v", err)
	}
	if sw.stored("task-1").State != lineage.RecoveryTaskIssued {
		t.Fatal("a cancelled check consumed the task")
	}
	sw.onPackage = nil
	if got, err := sw.svc.SubmitAttestation(context.Background(), submitDevA, att); err != nil || got.State != lineage.RecoveryTaskAccepted {
		t.Fatalf("retry after cancellation: %+v %v", got, err)
	}
}

// The package callback runs with no writer transaction open. A write issued inside the callback
// completes, instead of waiting for the submit to finish.
func TestRecoverySubmitCallbackDoesNotHoldTheWriter(t *testing.T) {
	sw := newSubmitWorld(t)
	task := sw.issue("task-1")
	att := sw.submitPass(task)
	sw.onPackage = func(context.Context, lineage.State, lineage.Copy, lineage.Checkpoint) (lineage.RecoveryPackage, error) {
		done := make(chan error, 1)
		go func() {
			other := syntheticKey("other-verifier").Public().(ed25519.PublicKey)
			done <- sw.run(func(tx lineage.RecoveryTransaction) error {
				k := sw.key(other)
				k.ID = "verifier-key-2"
				return tx.PutRecoveryTrustKey(k)
			})
		}()
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("the package callback held the writer")
		}
		return submitPackage(), nil
	}
	if got, err := sw.svc.SubmitAttestation(context.Background(), submitDevA, att); err != nil || got.State != lineage.RecoveryTaskAccepted {
		t.Fatalf("submit around a nested write: %+v %v", got, err)
	}
}

// A failing pin rolls back the acceptance and the finish. The task stays issued and its nonce stays
// unused, so the same pass is accepted once the fault is removed.
func TestRecoverySubmitPinFailureRollsEverythingBack(t *testing.T) {
	sw := newSubmitWorld(t)
	ctx := context.Background()
	task := sw.issue("task-1")
	att := sw.submitPass(task)
	if _, err := sw.f.store.write.ExecContext(ctx, `CREATE TRIGGER submit_refuse_pin BEFORE INSERT ON protocol_recovery_pins BEGIN SELECT RAISE(ABORT, 'pin refused'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := sw.svc.SubmitAttestation(ctx, submitDevA, att); err == nil {
		t.Fatal("a failing pin was reported as success")
	}
	if sw.stored("task-1").State != lineage.RecoveryTaskIssued {
		t.Fatal("a failing pin left the task finished")
	}
	if n := sw.count(`SELECT COUNT(*) FROM protocol_recovery_acceptances`); n != 0 {
		t.Fatalf("a failing pin left %d acceptances", n)
	}
	if _, err := sw.f.store.write.ExecContext(ctx, `DROP TRIGGER submit_refuse_pin`); err != nil {
		t.Fatal(err)
	}
	if got, err := sw.svc.SubmitAttestation(ctx, submitDevA, att); err != nil || got.State != lineage.RecoveryTaskAccepted {
		t.Fatalf("pass after the fault: %+v %v", got, err)
	}
}

// Task reads and task lists follow the same rules. An administrator sees full tasks. A target device
// sees its own tasks, and a list omits the nonce. Other devices, callers without a grant and callers
// without a device see nothing.
func TestRecoverySubmitTaskReadsAreScoped(t *testing.T) {
	sw := newSubmitWorld(t)
	ctx := context.Background()
	sw.issue("task-1")
	noGrant := lineage.Caller{Principal: "device:a", DeviceID: "a"}

	admin, err := sw.svc.Tasks(ctx, submitAdmin, "x0")
	if err != nil || len(admin) != 1 || admin[0].Challenge.Nonce != nil {
		t.Fatalf("admin list: %+v %v", admin, err)
	}
	if dev, err := sw.svc.Tasks(ctx, submitDevA, "x0"); err != nil || len(dev) != 1 {
		t.Fatalf("target device list: %+v %v", dev, err)
	}
	if other, err := sw.svc.Tasks(ctx, submitDevB, "x0"); err != nil || len(other) != 0 {
		t.Fatalf("other device list: %+v %v", other, err)
	}
	if _, err := sw.svc.Tasks(ctx, noGrant, "x0"); !errors.Is(err, lineage.ErrForbidden) {
		t.Fatalf("list without a grant: %v", err)
	}
	if _, err := sw.svc.Tasks(ctx, lineage.Caller{Principal: "device:x", Repos: []string{"*"}}, "x0"); !errors.Is(err, lineage.ErrForbidden) {
		t.Fatalf("list without a device: %v", err)
	}
	full, err := sw.svc.Task(ctx, submitDevA, "task-1")
	if err != nil || len(full.Challenge.Nonce) != 32 {
		t.Fatalf("target device reads its task: %+v %v", full, err)
	}
	if _, err := sw.svc.Task(ctx, submitDevB, "task-1"); !errors.Is(err, lineage.ErrForbidden) {
		t.Fatalf("other device reads the task: %v", err)
	}
	if _, err := sw.svc.Task(ctx, noGrant, "task-1"); !errors.Is(err, lineage.ErrForbidden) {
		t.Fatalf("read without a grant: %v", err)
	}
}
