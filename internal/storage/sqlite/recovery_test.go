package sqlite

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agentrepo/internal/sessions/lineage"
)

// Every key here comes from a fixed synthetic seed. No test runs an Agent, a model, a credential
// or the network.

var recoveryT0 = time.Date(2026, 11, 6, 8, 0, 0, 0, time.UTC)

type recoveryWorld struct {
	t        *testing.T
	f        *protocolFixture
	priv     ed25519.PrivateKey
	pub      ed25519.PublicKey
	manifest string
	agent    string
	cp       lineage.Checkpoint
}

func syntheticKey(label string) ed25519.PrivateKey {
	seed := sha256.Sum256([]byte("phase9-synthetic-" + label))
	return ed25519.NewKeyFromSeed(seed[:])
}

// newRecoveryWorld builds the protocol fixture and one partial checkpoint "cp-1" on lineage "x0".
// Lineage x0 has repo key "git:host/org/repo" and devices a and b.
func newRecoveryWorld(t *testing.T) *recoveryWorld {
	t.Helper()
	f := newProtocolFixture(t)
	priv := syntheticKey("verifier")
	head := lineage.EmptyHead()
	w := &recoveryWorld{
		t:        t,
		f:        f,
		priv:     priv,
		pub:      priv.Public().(ed25519.PublicKey),
		manifest: digestOf([]byte("checkpoint manifest")),
		agent:    digestOf([]byte("agent binary")),
		cp: lineage.Checkpoint{
			ID:             "cp-1",
			NativeCut:      lineage.NativeCut{AdapterVersion: "codex-adapter-1", Hash: head.Hash},
			CoversThrough:  head,
			Manifest:       digestOf([]byte("checkpoint manifest")),
			Recoverability: "partial",
			CaptureMode:    "native",
		},
	}
	w.putCheckpoint(w.cp)
	return w
}

func (w *recoveryWorld) putCheckpoint(cp lineage.Checkpoint) {
	w.t.Helper()
	err := w.f.store.ProtocolTransaction(context.Background(), func(tx lineage.Transaction) error {
		s, err := tx.State("x0")
		if err != nil {
			return err
		}
		s.Checkpoints[cp.ID] = cp
		return tx.PutState(s)
	})
	if err != nil {
		w.t.Fatal(err)
	}
}

// run executes fn in one real ProtocolTransaction. The callback must type-assert the recovery
// extension, which is the path the parent service will use.
func (w *recoveryWorld) run(fn func(tx lineage.RecoveryTransaction) error) error {
	return w.f.store.ProtocolTransaction(context.Background(), func(tx lineage.Transaction) error {
		rtx, ok := tx.(lineage.RecoveryTransaction)
		if !ok {
			return errors.New("protocol transaction lacks the recovery extension")
		}
		return fn(rtx)
	})
}

func (w *recoveryWorld) must(fn func(tx lineage.RecoveryTransaction) error) {
	w.t.Helper()
	if err := w.run(fn); err != nil {
		w.t.Fatal(err)
	}
}

func (w *recoveryWorld) key(pub ed25519.PublicKey) lineage.RecoveryTrustKey {
	return lineage.RecoveryTrustKey{
		ID:              "verifier-key-1",
		VerifierID:      "verifier-1",
		PublicKey:       pub,
		RepoKeys:        []string{"git:host/org/repo"},
		TargetDeviceIDs: []string{"a", "b"},
		CreatedAt:       recoveryT0,
	}
}

func (w *recoveryWorld) profile(version string, enabled bool) lineage.RecoveryProfile {
	return lineage.RecoveryProfile{
		ID:                    "profile-1",
		Version:               version,
		RulesVersion:          "rules-1",
		Agent:                 "codex",
		AgentVersion:          "1.0.0",
		AgentBinarySHA256:     w.agent,
		TargetOS:              "windows",
		SessionScope:          "session",
		SourceAdapterVersions: []string{"codex-adapter-1"},
		Enabled:               enabled,
		CreatedAt:             recoveryT0,
	}
}

// seed stores the trust key and an enabled profile v1, so tasks can be issued.
func (w *recoveryWorld) seed() {
	w.t.Helper()
	w.must(func(tx lineage.RecoveryTransaction) error {
		if err := tx.PutRecoveryTrustKey(w.key(w.pub)); err != nil {
			return err
		}
		return tx.PutRecoveryProfile(w.profile("v1", true))
	})
}

// task builds an issued task for one target. Each id gets its own nonce.
func (w *recoveryWorld) task(id string, rt lineage.Runtime, cp lineage.Copy) lineage.RecoveryTask {
	binding := lineage.RecoveryBinding{
		LineageID:         "x0",
		CheckpointID:      "cp-1",
		ManifestSHA256:    w.manifest,
		NativeCut:         w.cp.NativeCut,
		CoversThrough:     w.cp.CoversThrough,
		OriginalSessionID: "codex-session-1",
		Target:            lineage.TargetRuntime{Runtime: rt, Copy: cp, OS: "windows"},
		Agent:             lineage.AgentIdentity{Name: "codex", Version: "1.0.0", BinarySHA256: w.agent},
		TargetCut:         w.cp.NativeCut,
	}
	nonce := sha256.Sum256([]byte("nonce:" + id))
	challenge := lineage.RecoveryChallenge{
		TaskID:       id,
		Nonce:        nonce[:],
		IssuedAt:     recoveryT0,
		ExpiresAt:    recoveryT0.Add(time.Hour),
		RulesVersion: "rules-1",
		UserMarker:   "marker-1",
		Binding:      binding,
	}
	return lineage.RecoveryTask{
		ID:             id,
		LineageID:      "x0",
		CheckpointID:   "cp-1",
		VerifierID:     "verifier-1",
		KeyID:          "verifier-key-1",
		ProfileID:      "profile-1",
		ProfileVersion: "v1",
		Challenge:      challenge,
		State:          lineage.RecoveryTaskIssued,
		CreatedAt:      recoveryT0,
	}
}

// attest signs a passing report for the task with the synthetic verifier key.
func (w *recoveryWorld) attest(task lineage.RecoveryTask) lineage.RecoveryAttestation {
	w.t.Helper()
	b := task.Challenge.Binding
	report := lineage.RecoveryReport{
		Version:    lineage.AttestationVersion,
		VerifierID: "verifier-1",
		Challenge:  task.Challenge,
		Outcome:    lineage.OutcomePassed,
		Observation: lineage.RecoveryObservation{
			OriginalSessionID:             b.OriginalSessionID,
			FullHistoryPreserved:          true,
			PriorHead:                     b.CoversThrough,
			UserMarkerTurns:               1,
			AssistantCompletedAfterMarker: true,
			TargetPreCut:                  b.TargetCut,
			SourceUnchanged:               true,
		},
	}
	att, err := report.Sign(w.priv)
	if err != nil {
		w.t.Fatal(err)
	}
	return att
}

func (w *recoveryWorld) acceptance(task lineage.RecoveryTask, att lineage.RecoveryAttestation) lineage.RecoveryAcceptance {
	w.t.Helper()
	digest, err := lineage.ReportSHA256(att.Report)
	if err != nil {
		w.t.Fatal(err)
	}
	return lineage.RecoveryAcceptance{
		ID:             "acc-" + task.ID,
		TaskID:         task.ID,
		LineageID:      task.LineageID,
		CheckpointID:   task.CheckpointID,
		VerifierID:     task.VerifierID,
		KeyID:          task.KeyID,
		ProfileID:      task.ProfileID,
		ProfileVersion: task.ProfileVersion,
		ReportSHA256:   digest,
		Attestation:    att,
		AcceptedAt:     recoveryT0.Add(10 * time.Minute),
	}
}

// finished returns the task moved to a terminal state at the given time.
func finished(task lineage.RecoveryTask, state string, at time.Time) lineage.RecoveryTask {
	task.State = state
	task.FinishedAt = &at
	return task
}

func (w *recoveryWorld) count(query string, args ...any) int {
	w.t.Helper()
	var n int
	if err := w.f.store.write.QueryRowContext(context.Background(), query, args...).Scan(&n); err != nil {
		w.t.Fatal(err)
	}
	return n
}

// The extension is reachable from the transaction the parent uses, and the lineage read is raw.
func TestRecoveryExtensionIsReachableFromProtocolTransaction(t *testing.T) {
	w := newRecoveryWorld(t)
	w.must(func(tx lineage.RecoveryTransaction) error {
		s, err := tx.RecoveryState("x0")
		if err != nil || s.ID != "x0" {
			t.Fatalf("raw lineage read: %v %+v", err, s)
		}
		return nil
	})
}

// A finish and its acceptance commit together. If the callback fails after both writes, neither
// survives, so the task stays issued and no acceptance exists.
func TestRecoveryFinishAndAcceptanceRollBackTogether(t *testing.T) {
	w := newRecoveryWorld(t)
	w.seed()
	task := w.task("task-1", w.f.a, w.f.ca)
	w.must(func(tx lineage.RecoveryTransaction) error { return tx.PutRecoveryTask(task) })
	acc := w.acceptance(task, w.attest(task))
	accepted := finished(task, lineage.RecoveryTaskAccepted, recoveryT0.Add(11*time.Minute))
	accepted.ReportSHA256, accepted.AcceptanceID = acc.ReportSHA256, acc.ID

	boom := errors.New("injected failure after both writes")
	err := w.run(func(tx lineage.RecoveryTransaction) error {
		if err := tx.PutRecoveryAcceptance(acc); err != nil {
			return err
		}
		ok, err := tx.FinishRecoveryTask(accepted, lineage.RecoveryTaskIssued)
		if err != nil || !ok {
			t.Fatalf("finish inside the transaction: ok=%v err=%v", ok, err)
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("callback error was not returned: %v", err)
	}
	w.must(func(tx lineage.RecoveryTransaction) error {
		got, err := tx.RecoveryTask(task.ID)
		if err != nil || got.State != lineage.RecoveryTaskIssued {
			t.Fatalf("rolled-back task: state=%q err=%v", got.State, err)
		}
		if _, err := tx.RecoveryAcceptance(acc.ID); !errors.Is(err, lineage.ErrMissing) {
			t.Fatalf("rolled-back acceptance still stored: %v", err)
		}
		return nil
	})

	w.must(func(tx lineage.RecoveryTransaction) error {
		if err := tx.PutRecoveryAcceptance(acc); err != nil {
			return err
		}
		ok, err := tx.FinishRecoveryTask(accepted, lineage.RecoveryTaskIssued)
		if err != nil || !ok {
			t.Fatalf("finish after acceptance: ok=%v err=%v", ok, err)
		}
		return nil
	})
	w.must(func(tx lineage.RecoveryTransaction) error {
		got, _ := tx.RecoveryTask(task.ID)
		if got.State != lineage.RecoveryTaskAccepted || got.AcceptanceID != acc.ID {
			t.Fatalf("committed task: %+v", got)
		}
		return nil
	})
}

// An accepted task needs its own stored acceptance. A finish that names a missing or mismatched
// acceptance is refused and changes nothing.
func TestAcceptedFinishNeedsItsStoredAcceptance(t *testing.T) {
	w := newRecoveryWorld(t)
	w.seed()
	task := w.task("task-1", w.f.a, w.f.ca)
	w.must(func(tx lineage.RecoveryTransaction) error { return tx.PutRecoveryTask(task) })
	acc := w.acceptance(task, w.attest(task))
	accepted := finished(task, lineage.RecoveryTaskAccepted, recoveryT0.Add(11*time.Minute))
	accepted.ReportSHA256, accepted.AcceptanceID = acc.ReportSHA256, acc.ID
	w.must(func(tx lineage.RecoveryTransaction) error {
		if _, err := tx.FinishRecoveryTask(accepted, lineage.RecoveryTaskIssued); !errors.Is(err, lineage.ErrMissing) {
			t.Fatalf("accepted finish without acceptance: %v", err)
		}
		return nil
	})
}

// The first terminal state wins. A second report for the same task does not change it, and the
// original issued task cannot be written again.
func TestSameTaskDifferentTerminalReportConflicts(t *testing.T) {
	w := newRecoveryWorld(t)
	w.seed()
	task := w.task("task-1", w.f.a, w.f.ca)
	w.must(func(tx lineage.RecoveryTransaction) error { return tx.PutRecoveryTask(task) })

	first := finished(task, lineage.RecoveryTaskUnproven, recoveryT0.Add(time.Minute))
	first.ReportSHA256 = digestOf([]byte("report A"))
	first.ErrorCode = "observation-missing"
	w.must(func(tx lineage.RecoveryTransaction) error {
		ok, err := tx.FinishRecoveryTask(first, lineage.RecoveryTaskIssued)
		if err != nil || !ok {
			t.Fatalf("first terminal write: ok=%v err=%v", ok, err)
		}
		return nil
	})

	second := finished(task, lineage.RecoveryTaskFailed, recoveryT0.Add(2*time.Minute))
	second.ReportSHA256 = digestOf([]byte("report B"))
	second.ErrorCode = "resume-failed"
	w.must(func(tx lineage.RecoveryTransaction) error {
		ok, err := tx.FinishRecoveryTask(second, lineage.RecoveryTaskIssued)
		if err != nil || ok {
			t.Fatalf("second terminal write must lose the CAS: ok=%v err=%v", ok, err)
		}
		stored, err := tx.RecoveryTask(task.ID)
		if err != nil || stored.State != lineage.RecoveryTaskUnproven || stored.ReportSHA256 != first.ReportSHA256 {
			t.Fatalf("stored terminal changed: %+v %v", stored, err)
		}
		if err := tx.PutRecoveryTask(second); !errors.Is(err, lineage.ErrConflict) {
			t.Fatalf("terminal task re-put with different content: %v", err)
		}
		if err := tx.PutRecoveryTask(task); !errors.Is(err, lineage.ErrConflict) {
			t.Fatalf("issued task re-put after terminal: %v", err)
		}
		return nil
	})
}

// A nonce is never reissued. This holds for the same task after it is terminal, and for a new
// task that reuses the nonce.
func TestTerminalNonceCannotReset(t *testing.T) {
	w := newRecoveryWorld(t)
	w.seed()
	task := w.task("task-1", w.f.a, w.f.ca)
	w.must(func(tx lineage.RecoveryTransaction) error { return tx.PutRecoveryTask(task) })
	w.must(func(tx lineage.RecoveryTransaction) error {
		expired := finished(task, lineage.RecoveryTaskExpired, recoveryT0.Add(time.Hour))
		expired.ErrorCode = "challenge-expired"
		ok, err := tx.FinishRecoveryTask(expired, lineage.RecoveryTaskIssued)
		if err != nil || !ok {
			t.Fatalf("expire: ok=%v err=%v", ok, err)
		}
		return nil
	})
	w.must(func(tx lineage.RecoveryTransaction) error {
		if err := tx.PutRecoveryTask(task); !errors.Is(err, lineage.ErrConflict) {
			t.Fatalf("expired task reissued: %v", err)
		}
		return nil
	})
}

// Each nonce is unique across all tasks, even when the hashes differ in every other field.
func TestDuplicateNonceRejected(t *testing.T) {
	w := newRecoveryWorld(t)
	w.seed()
	first := w.task("task-1", w.f.a, w.f.ca)
	w.must(func(tx lineage.RecoveryTransaction) error { return tx.PutRecoveryTask(first) })
	reuse := w.task("task-2", w.f.a, w.f.ca)
	reuse.Challenge.Nonce = append([]byte(nil), first.Challenge.Nonce...)
	w.must(func(tx lineage.RecoveryTransaction) error {
		if err := tx.PutRecoveryTask(reuse); !errors.Is(err, lineage.ErrConflict) {
			t.Fatalf("duplicate nonce accepted: %v", err)
		}
		return nil
	})
}

// An exact repeat of a stored task is a no-op. Re-issuing a stored task with any change is refused.
func TestExactRepeatOfTaskIsIdempotent(t *testing.T) {
	w := newRecoveryWorld(t)
	w.seed()
	task := w.task("task-1", w.f.a, w.f.ca)
	w.must(func(tx lineage.RecoveryTransaction) error {
		if err := tx.PutRecoveryTask(task); err != nil {
			return err
		}
		return tx.PutRecoveryTask(task)
	})
	if n := w.count(`SELECT COUNT(*) FROM protocol_recovery_challenges`); n != 1 {
		t.Fatalf("task rows after repeat: %d", n)
	}
}

// A stored row that carries a field this build does not know fails closed on read.
func TestUnknownStoredFieldFailsClosed(t *testing.T) {
	w := newRecoveryWorld(t)
	w.seed()
	task := w.task("task-1", w.f.a, w.f.ca)
	w.must(func(tx lineage.RecoveryTransaction) error { return tx.PutRecoveryTask(task) })
	ctx := context.Background()
	var raw string
	if err := w.f.store.write.QueryRowContext(ctx, `SELECT state_json FROM protocol_recovery_challenges WHERE task_id='task-1'`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	tampered := strings.Replace(raw, "{", `{"unexpectedField":1,`, 1)
	if _, err := w.f.store.write.ExecContext(ctx, `UPDATE protocol_recovery_challenges SET state_json=? WHERE task_id='task-1'`, tampered); err != nil {
		t.Fatal(err)
	}
	w.must(func(tx lineage.RecoveryTransaction) error {
		if _, err := tx.RecoveryTask("task-1"); !errors.Is(err, lineage.ErrRecoveryInvalid) {
			t.Fatalf("unknown field decoded: %v", err)
		}
		return nil
	})
}

// Several acceptances can name one checkpoint when their targets differ. Each task still has at
// most one acceptance.
func TestMultipleTargetAcceptancesForOneCheckpoint(t *testing.T) {
	w := newRecoveryWorld(t)
	w.seed()
	taskA := w.task("task-a", w.f.a, w.f.ca)
	taskB := w.task("task-b", w.f.b, w.f.cb)
	w.must(func(tx lineage.RecoveryTransaction) error {
		if err := tx.PutRecoveryTask(taskA); err != nil {
			return err
		}
		return tx.PutRecoveryTask(taskB)
	})
	accA := w.acceptance(taskA, w.attest(taskA))
	accB := w.acceptance(taskB, w.attest(taskB))
	w.must(func(tx lineage.RecoveryTransaction) error {
		if err := tx.PutRecoveryAcceptance(accA); err != nil {
			return err
		}
		if err := tx.PutRecoveryAcceptance(accB); err != nil {
			return err
		}
		duplicate := accA
		duplicate.ID = "acc-duplicate"
		if err := tx.PutRecoveryAcceptance(duplicate); !errors.Is(err, lineage.ErrConflict) {
			t.Fatalf("second acceptance for one task: %v", err)
		}
		all, err := tx.RecoveryAcceptances("x0")
		if err != nil || len(all) != 2 {
			t.Fatalf("acceptances for checkpoint: %d %v", len(all), err)
		}
		onB, err := tx.RecoveryTasks("x0", "b")
		if err != nil || len(onB) != 1 || onB[0].ID != "task-b" {
			t.Fatalf("tasks filtered by target device: %+v %v", onB, err)
		}
		return nil
	})
}

// Only an attestation that verifies under the stored key and challenge can be stored. A tampered
// signature, another task's challenge, a non-passing outcome, and a revoked key are all refused.
func TestAcceptanceRequiresAuthenticAttestation(t *testing.T) {
	w := newRecoveryWorld(t)
	w.seed()
	task := w.task("task-1", w.f.a, w.f.ca)
	other := w.task("task-2", w.f.a, w.f.ca)
	w.must(func(tx lineage.RecoveryTransaction) error {
		if err := tx.PutRecoveryTask(task); err != nil {
			return err
		}
		return tx.PutRecoveryTask(other)
	})

	tampered := w.acceptance(task, w.attest(task))
	tampered.Attestation.Signature = append([]byte(nil), tampered.Attestation.Signature...)
	tampered.Attestation.Signature[0] ^= 0xff
	w.must(func(tx lineage.RecoveryTransaction) error {
		if err := tx.PutRecoveryAcceptance(tampered); !errors.Is(err, lineage.ErrRecoveryInvalid) {
			t.Fatalf("tampered signature stored: %v", err)
		}
		return nil
	})

	wrongKey := w.acceptance(task, signWith(t, syntheticKey("impostor"), task))
	w.must(func(tx lineage.RecoveryTransaction) error {
		if err := tx.PutRecoveryAcceptance(wrongKey); !errors.Is(err, lineage.ErrRecoveryInvalid) {
			t.Fatalf("attestation from another key stored: %v", err)
		}
		return nil
	})

	crossed := w.acceptance(task, w.attest(other))
	crossed.ID = "acc-crossed"
	w.must(func(tx lineage.RecoveryTransaction) error {
		if err := tx.PutRecoveryAcceptance(crossed); !errors.Is(err, lineage.ErrRecoveryInvalid) {
			t.Fatalf("attestation for another task stored: %v", err)
		}
		return nil
	})

	failedReport := lineage.RecoveryReport{Version: lineage.AttestationVersion, VerifierID: "verifier-1", Challenge: task.Challenge, Outcome: lineage.OutcomeFailed}
	failedAtt, err := failedReport.Sign(w.priv)
	if err != nil {
		t.Fatal(err)
	}
	failed := w.acceptance(task, failedAtt)
	w.must(func(tx lineage.RecoveryTransaction) error {
		if err := tx.PutRecoveryAcceptance(failed); !errors.Is(err, lineage.ErrRecoveryInvalid) {
			t.Fatalf("failed outcome stored as accepted: %v", err)
		}
		return nil
	})

	if err := w.run(func(tx lineage.RecoveryTransaction) error {
		return tx.RevokeRecoveryTrustKey("verifier-key-1", recoveryT0.Add(time.Minute), "key-compromised")
	}); err != nil {
		t.Fatal(err)
	}
	w.must(func(tx lineage.RecoveryTransaction) error {
		if err := tx.PutRecoveryAcceptance(w.acceptance(task, w.attest(task))); !errors.Is(err, lineage.ErrConflict) {
			t.Fatalf("acceptance under a revoked key stored: %v", err)
		}
		return nil
	})
}

func signWith(t *testing.T, priv ed25519.PrivateKey, task lineage.RecoveryTask) lineage.RecoveryAttestation {
	t.Helper()
	b := task.Challenge.Binding
	report := lineage.RecoveryReport{
		Version: lineage.AttestationVersion, VerifierID: "verifier-1", Challenge: task.Challenge, Outcome: lineage.OutcomePassed,
		Observation: lineage.RecoveryObservation{OriginalSessionID: b.OriginalSessionID, FullHistoryPreserved: true, PriorHead: b.CoversThrough,
			UserMarkerTurns: 1, AssistantCompletedAfterMarker: true, TargetPreCut: b.TargetCut, SourceUnchanged: true},
	}
	att, err := report.Sign(priv)
	if err != nil {
		t.Fatal(err)
	}
	return att
}

// A pinned object cannot be deleted. Pins survive revocation, and a pin for another lineage or a
// missing object is refused.
func TestRecoveryPinsBlockObjectDelete(t *testing.T) {
	w := newRecoveryWorld(t)
	w.seed()
	task := w.task("task-1", w.f.a, w.f.ca)
	w.must(func(tx lineage.RecoveryTransaction) error { return tx.PutRecoveryTask(task) })
	acc := w.acceptance(task, w.attest(task))
	w.must(func(tx lineage.RecoveryTransaction) error { return tx.PutRecoveryAcceptance(acc) })

	pinned := digestOf([]byte("recovery pinned object"))
	w.f.putObject(pinned, 22, "a", "codex:session", "checkpoint-manifest")
	w.must(func(tx lineage.RecoveryTransaction) error {
		if err := tx.PinRecovery(acc.ID, "x0", []string{pinned}); err != nil {
			return err
		}
		if err := tx.PinRecovery(acc.ID, "other-lineage", []string{pinned}); !errors.Is(err, lineage.ErrConflict) {
			t.Fatalf("pin for another lineage: %v", err)
		}
		if err := tx.PinRecovery(acc.ID, "x0", []string{digestOf([]byte("never stored"))}); !errors.Is(err, lineage.ErrConflict) {
			t.Fatalf("pin of a missing object: %v", err)
		}
		return nil
	})
	if _, err := w.f.store.write.ExecContext(context.Background(), `DELETE FROM blob_objects WHERE sha256=?`, pinned); err == nil {
		t.Fatal("pinned recovery object was deleted")
	}
	w.must(func(tx lineage.RecoveryTransaction) error {
		return tx.RevokeRecoveryAcceptance(acc.ID, recoveryT0.Add(20*time.Minute), "operator-review")
	})
	if n := w.count(`SELECT COUNT(*) FROM protocol_recovery_pins WHERE acceptance_id=?`, acc.ID); n != 1 {
		t.Fatalf("revocation released the pin: %d", n)
	}
}

// Deleting a lineage removes its recovery tasks, acceptances and pins. The keys and profiles are
// global, so they remain. The revocation audit remains too.
func TestDeleteStateCleansRecoveryEvidence(t *testing.T) {
	w := newRecoveryWorld(t)
	w.seed()
	task := w.task("task-1", w.f.a, w.f.ca)
	w.must(func(tx lineage.RecoveryTransaction) error { return tx.PutRecoveryTask(task) })
	acc := w.acceptance(task, w.attest(task))
	w.must(func(tx lineage.RecoveryTransaction) error { return tx.PutRecoveryAcceptance(acc) })
	pinned := digestOf([]byte("cleanup pinned object"))
	w.f.putObject(pinned, 9, "a", "codex:session", "checkpoint-manifest")
	w.must(func(tx lineage.RecoveryTransaction) error { return tx.PinRecovery(acc.ID, "x0", []string{pinned}) })
	w.must(func(tx lineage.RecoveryTransaction) error {
		return tx.RevokeRecoveryAcceptance(acc.ID, recoveryT0.Add(30*time.Minute), "lineage-deleted")
	})

	w.must(func(tx lineage.RecoveryTransaction) error { return tx.DeleteState("x0") })

	for _, q := range []string{
		`SELECT COUNT(*) FROM protocol_recovery_challenges WHERE lineage_id='x0'`,
		`SELECT COUNT(*) FROM protocol_recovery_acceptances WHERE lineage_id='x0'`,
		`SELECT COUNT(*) FROM protocol_recovery_pins WHERE lineage_id='x0'`,
	} {
		if n := w.count(q); n != 0 {
			t.Fatalf("%s: %d rows remain", q, n)
		}
	}
	if n := w.count(`SELECT COUNT(*) FROM protocol_recovery_trust_keys`); n != 1 {
		t.Fatalf("trust key removed with the lineage: %d", n)
	}
	if n := w.count(`SELECT COUNT(*) FROM protocol_recovery_revocations WHERE kind='acceptance' AND target_id=?`, acc.ID); n != 1 {
		t.Fatalf("audit row for the deleted lineage: %d", n)
	}
	if _, err := w.f.store.write.ExecContext(context.Background(), `DELETE FROM blob_objects WHERE sha256=?`, pinned); err != nil {
		t.Fatalf("object still blocked after the pin was released: %v", err)
	}
}

// A key or profile can be stored once. An exact repeat is accepted. A changed key or public key
// under the same ID is refused. A key whose public key is already stored under another ID is
// refused. A profile changes only through a new version.
func TestTrustKeyAndProfileAreImmutable(t *testing.T) {
	w := newRecoveryWorld(t)
	w.must(func(tx lineage.RecoveryTransaction) error {
		k := w.key(w.pub)
		if err := tx.PutRecoveryTrustKey(k); err != nil {
			t.Fatal(err)
		}
		if err := tx.PutRecoveryTrustKey(k); err != nil {
			t.Fatalf("exact repeat of the key: %v", err)
		}
		swapped := w.key(syntheticKey("rotated").Public().(ed25519.PublicKey))
		if err := tx.PutRecoveryTrustKey(swapped); !errors.Is(err, lineage.ErrConflict) {
			t.Fatalf("public key overwritten under the old ID: %v", err)
		}
		renamed := w.key(w.pub)
		renamed.ID = "verifier-key-renamed"
		if err := tx.PutRecoveryTrustKey(renamed); !errors.Is(err, lineage.ErrConflict) {
			t.Fatalf("same public key registered under a new ID: %v", err)
		}

		p := w.profile("v1", true)
		if err := tx.PutRecoveryProfile(p); err != nil {
			t.Fatal(err)
		}
		if err := tx.PutRecoveryProfile(p); err != nil {
			t.Fatalf("exact repeat of the profile: %v", err)
		}
		changed := w.profile("v1", true)
		changed.RulesVersion = "rules-2"
		if err := tx.PutRecoveryProfile(changed); !errors.Is(err, lineage.ErrConflict) {
			t.Fatalf("profile changed under the same version: %v", err)
		}
		disabled := w.profile("v2", false)
		if err := tx.PutRecoveryProfile(disabled); err != nil {
			t.Fatalf("new version: %v", err)
		}
		got, err := tx.RecoveryProfile("profile-1", "v2")
		if err != nil || got.Enabled {
			t.Fatalf("new version readback: %+v %v", got, err)
		}
		return nil
	})
}

// Revocation sets RevokedAt, appends one audit row, and keeps the evidence. A second revocation
// adds no row, and the original acceptance cannot be stored again.
func TestRevocationIsAuditedAndKeepsEvidence(t *testing.T) {
	w := newRecoveryWorld(t)
	w.seed()
	task := w.task("task-1", w.f.a, w.f.ca)
	w.must(func(tx lineage.RecoveryTransaction) error { return tx.PutRecoveryTask(task) })
	acc := w.acceptance(task, w.attest(task))
	w.must(func(tx lineage.RecoveryTransaction) error { return tx.PutRecoveryAcceptance(acc) })

	at := recoveryT0.Add(20 * time.Minute)
	w.must(func(tx lineage.RecoveryTransaction) error {
		return tx.RevokeRecoveryAcceptance(acc.ID, at, "operator-review")
	})
	w.must(func(tx lineage.RecoveryTransaction) error {
		if err := tx.RevokeRecoveryAcceptance(acc.ID, at.Add(time.Minute), "again"); err != nil {
			t.Fatalf("second revocation: %v", err)
		}
		got, err := tx.RecoveryAcceptance(acc.ID)
		if err != nil || got.RevokedAt == nil || !got.RevokedAt.Equal(at) || got.Attestation.Signature == nil {
			t.Fatalf("revoked acceptance lost its evidence: %+v %v", got, err)
		}
		if err := tx.PutRecoveryAcceptance(acc); !errors.Is(err, lineage.ErrConflict) {
			t.Fatalf("revoked acceptance restored by re-put: %v", err)
		}
		return nil
	})
	if n := w.count(`SELECT COUNT(*) FROM protocol_recovery_revocations WHERE kind='acceptance' AND target_id=?`, acc.ID); n != 1 {
		t.Fatalf("audit rows for one acceptance: %d", n)
	}

	w.must(func(tx lineage.RecoveryTransaction) error {
		return tx.RevokeRecoveryTrustKey("verifier-key-1", at, "rotation")
	})
	if n := w.count(`SELECT COUNT(*) FROM protocol_recovery_revocations WHERE kind='trust_key' AND target_id='verifier-key-1'`); n != 1 {
		t.Fatalf("key revocation audit rows: %d", n)
	}
	w.must(func(tx lineage.RecoveryTransaction) error {
		if err := tx.PutRecoveryTask(w.task("task-2", w.f.a, w.f.ca)); !errors.Is(err, lineage.ErrConflict) {
			t.Fatalf("task issued under a revoked key: %v", err)
		}
		return nil
	})
}

// Issuing a task refuses a checkpoint binding that differs from the stored checkpoint, a target
// device outside the key scope, and a disabled profile or one whose rules differ.
func TestTaskIssueChecksBindingScopeAndProfile(t *testing.T) {
	w := newRecoveryWorld(t)
	w.seed()
	w.must(func(tx lineage.RecoveryTransaction) error {
		mismatch := w.task("task-manifest", w.f.a, w.f.ca)
		mismatch.Challenge.Binding.ManifestSHA256 = digestOf([]byte("not the stored manifest"))
		if err := tx.PutRecoveryTask(mismatch); !errors.Is(err, lineage.ErrConflict) {
			t.Fatalf("binding differs from the checkpoint: %v", err)
		}

		outside := lineage.Runtime{DeviceID: "c", ID: "c-runtime", MachineID: "machine-c", Generation: 1}
		outsideCopy := lineage.Copy{ID: "copy-c", DeviceID: "c", NativeKey: "codex:session", LineageID: "x0"}
		if err := tx.PutRecoveryTask(w.task("task-scope", outside, outsideCopy)); !errors.Is(err, lineage.ErrConflict) {
			t.Fatalf("target device outside the key scope: %v", err)
		}

		if err := tx.PutRecoveryProfile(w.profile("v2", false)); err != nil {
			t.Fatal(err)
		}
		disabled := w.task("task-disabled", w.f.a, w.f.ca)
		disabled.ProfileVersion = "v2"
		if err := tx.PutRecoveryTask(disabled); !errors.Is(err, lineage.ErrConflict) {
			t.Fatalf("disabled profile issued a task: %v", err)
		}

		missingKey := w.task("task-nokey", w.f.a, w.f.ca)
		missingKey.KeyID = "no-such-key"
		if err := tx.PutRecoveryTask(missingKey); !errors.Is(err, lineage.ErrMissing) {
			t.Fatalf("unknown key: %v", err)
		}
		return nil
	})
}

// The 0016 migration is additive. A database at version 15 that holds a legacy "verified" label
// keeps that lineage row byte for byte when it is migrated. A raw read still returns the stored
// label, and a normal read derives the effective partial tier without rewriting the checkpoint.
func TestMigrationKeepsLegacyLineageStateRaw(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v15.db")
	legacy := openSchemaAt(t, path, 15)
	ctx := context.Background()

	head := lineage.EmptyHead()
	state := lineage.State{
		ID:           "x0",
		RepoKey:      "git:host/org/repo",
		HistoryHead:  head,
		IssuedClaims: map[string]lineage.Claim{},
		Runs:         map[string]lineage.Run{},
		Checkpoints: map[string]lineage.Checkpoint{"cp-legacy": {
			ID:             "cp-legacy",
			NativeCut:      lineage.NativeCut{AdapterVersion: "codex-adapter-1", Hash: head.Hash},
			CoversThrough:  head,
			Manifest:       digestOf([]byte("legacy manifest")),
			Recoverability: "verified",
			CaptureMode:    "native",
		}},
	}
	raw, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := legacy.write.ExecContext(ctx, `INSERT INTO protocol_lineages(lineage_id,state_json) VALUES('x0',?)`, string(raw)); err != nil {
		t.Fatal(err)
	}
	before := rawLineageState(t, legacy)
	if before != string(raw) {
		t.Fatal("v15 fixture did not store the lineage bytes it was given")
	}
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("migrate v15 to current: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })

	var tables int
	if err := reopened.write.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='protocol_recovery_trust_keys'`).Scan(&tables); err != nil || tables != 1 {
		t.Fatalf("migration 0016 did not create its tables: %d %v", tables, err)
	}
	if after := rawLineageState(t, reopened); after != before {
		t.Fatal("migration rewrote protocol_lineages.state_json")
	}
	embedded, err := EmbeddedMigrations()
	if err != nil {
		t.Fatal(err)
	}
	if n, err := reopened.migrationCount(ctx); err != nil || n != len(embedded) {
		t.Fatalf("migration records after reopen: %d want %d: %v", n, len(embedded), err)
	}
	if err := reopened.ProtocolTransaction(ctx, func(tx lineage.Transaction) error {
		rtx := tx.(lineage.RecoveryTransaction)
		raw, err := rtx.RecoveryState("x0")
		if err != nil || raw.Checkpoints["cp-legacy"].Recoverability != "verified" {
			t.Fatalf("raw read lost the stored label: %+v %v", raw.Checkpoints["cp-legacy"], err)
		}
		shown, err := tx.State("x0")
		if err != nil {
			t.Fatal(err)
		}
		if got := shown.Checkpoints["cp-legacy"]; got.Recoverability != "verified" || got.StoredRecoverability != "" {
			t.Fatalf("normal read rewrote the stored label: %+v", got)
		}
		if shown.Recoverable {
			t.Fatal("normal read advertised recovery from an unbacked label")
		}
		if hint := shown.Recovery["cp-legacy"]; hint.EffectiveRecoverability != "partial" {
			t.Fatalf("derived effective label = %q, want partial", hint.EffectiveRecoverability)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func rawLineageState(t *testing.T, st *Store) string {
	t.Helper()
	var raw string
	if err := st.write.QueryRowContext(context.Background(), `SELECT state_json FROM protocol_lineages WHERE lineage_id='x0'`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	return raw
}
