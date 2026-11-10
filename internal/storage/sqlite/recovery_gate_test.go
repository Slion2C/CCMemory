package sqlite

import (
	"agentrepo/internal/execution/projection"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"reflect"
	"strings"
	"testing"
	"time"

	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
)

// These tests drive the real store and core Service with synthetic seeds only. Every acceptance is
// a fully signed attestation stored through the real SQL API; no test runs an Agent, a model, a
// credential or the network.

// seedGateAcceptance stores a trust key, an enabled profile, an issued task and its passing
// acceptance for one checkpoint/target of lineage x0. The task is the only way to make a proof.
func seedGateAcceptance(t *testing.T, f *protocolFixture, cp lineage.Checkpoint, rt lineage.Runtime, targetCopy lineage.Copy, taskID string) lineage.RecoveryAcceptance {
	t.Helper()
	priv := syntheticKey("gate-verifier")
	w := &recoveryWorld{t: t, f: f, priv: priv, pub: priv.Public().(ed25519.PublicKey), manifest: cp.Manifest, agent: digestOf([]byte("agent binary")), cp: cp}
	key := w.key(w.pub)
	key.ID = "gate-key"
	key.CreatedAt = recoveryT0
	profile := w.profile("v1", true)
	profile.ID = "gate-profile"
	profile.SourceAdapterVersions = []string{cp.NativeCut.AdapterVersion}
	profile.AgentBinarySHA256 = w.agent
	profile.CreatedAt = recoveryT0
	w.must(func(tx lineage.RecoveryTransaction) error {
		if err := tx.PutRecoveryTrustKey(key); err != nil {
			return err
		}
		return tx.PutRecoveryProfile(profile)
	})
	binding := lineage.RecoveryBinding{
		LineageID:         "x0",
		CheckpointID:      cp.ID,
		ManifestSHA256:    cp.Manifest,
		NativeCut:         cp.NativeCut,
		CoversThrough:     cp.CoversThrough,
		Code:              cp.Code,
		OriginalSessionID: "codex-session-1",
		Target:            lineage.TargetRuntime{Runtime: rt, Copy: targetCopy, OS: "windows"},
		Agent:             lineage.AgentIdentity{Name: "codex", Version: "1.0.0", BinarySHA256: w.agent},
		TargetCut:         cp.NativeCut,
	}
	nonce := sha256.Sum256([]byte("gate-nonce:" + taskID))
	challenge := lineage.RecoveryChallenge{
		TaskID:       taskID,
		Nonce:        nonce[:],
		IssuedAt:     recoveryT0,
		ExpiresAt:    recoveryT0.Add(time.Hour),
		RulesVersion: profile.RulesVersion,
		UserMarker:   "gate-marker",
		Binding:      binding,
	}
	task := lineage.RecoveryTask{
		ID: taskID, LineageID: "x0", CheckpointID: cp.ID, VerifierID: key.VerifierID,
		KeyID: key.ID, ProfileID: profile.ID, ProfileVersion: profile.Version,
		Challenge: challenge, State: lineage.RecoveryTaskIssued, CreatedAt: recoveryT0,
	}
	w.must(func(tx lineage.RecoveryTransaction) error { return tx.PutRecoveryTask(task) })
	acc := w.acceptance(task, w.attest(task))
	done := finished(task, lineage.RecoveryTaskAccepted, recoveryT0.Add(11*time.Minute))
	done.AcceptanceID, done.ReportSHA256 = acc.ID, acc.ReportSHA256
	w.must(func(tx lineage.RecoveryTransaction) error {
		if err := tx.PutRecoveryAcceptance(acc); err != nil {
			return err
		}
		ok, err := tx.FinishRecoveryTask(done, lineage.RecoveryTaskIssued)
		if err != nil {
			return err
		}
		if !ok {
			t.Fatal("gate task did not finish as accepted")
		}
		return nil
	})
	return acc
}

// checkpointWithCode adds a code binding and the CAS rows Pin needs to a synthetic checkpoint.
func (f *protocolFixture) checkpointWithCode(claim lineage.Claim, head lineage.Head) lineage.Request {
	f.t.Helper()
	q := f.checkpoint(claim, head)
	code := &lineage.CodeBinding{
		SnapshotSHA:    strings.Repeat("c", 40),
		TreeSHA:        strings.Repeat("d", 40),
		ManifestSHA256: digestOf([]byte("gate code manifest")),
		BundleSHA256:   digestOf([]byte("gate code bundle")),
		AdapterVersion: "test-v1",
		ExcludeRules:   "rules-1",
		CheckpointID:   q.Checkpoint.ID,
	}
	q.Checkpoint.Code = code
	f.putObject(code.ManifestSHA256, 12, claim.Runtime.DeviceID, "codex:session", "code-manifest")
	f.putObject(code.BundleSHA256, 13, claim.Runtime.DeviceID, "codex:session", "code-bundle")
	return q
}

type gateWorld struct {
	*recoveryWorld
	cp   lineage.Checkpoint
	head lineage.Head
	acc  lineage.RecoveryAcceptance
}

// newGateWorld builds lineage x0 at one canonical record, with a verified-labelled checkpoint that
// carries a code binding and one accepted target proof for device a / copy-a.
func newGateWorld(t *testing.T) *gateWorld {
	t.Helper()
	w := newRecoveryWorld(t)
	claim := w.f.observe(w.f.a)
	batch := w.f.batch(claim, lineage.EmptyHead(), "{}\n")
	w.f.apply(batch)
	head := batch.ResultingHead
	release := w.f.q("observer.release", w.f.a)
	release.Claim = claim
	w.f.apply(release)

	cp := w.cp
	cp.ID = "cp-1"
	cp.CoversThrough = head
	cp.NativeCut = lineage.NativeCut{Offset: head.Offset, Records: head.Records, Hash: head.Hash, AdapterVersion: "codex-adapter-1"}
	cp.Manifest = w.manifest
	cp.Recoverability = "verified"
	cp.Code = codeBinding()
	cp.Claim = lineage.Claim{CopyID: w.f.ca.ID}
	w.cp = cp
	w.putCheckpoint(cp)
	w.seed()
	task := w.codeTask("task-1", w.f.a, w.f.ca)
	w.must(func(tx lineage.RecoveryTransaction) error { return tx.PutRecoveryTask(task) })
	acc := w.accept(task)
	return &gateWorld{recoveryWorld: w, cp: cp, head: head, acc: acc}
}

func (g *gateWorld) reserveRequest() lineage.Request {
	q := g.f.q("start.reserve", g.f.a)
	q.RunID, q.ReservationID = "gate-run", "gate-res"
	q.ExpectedHead, q.CheckpointID = g.head, g.cp.ID
	return q
}

// A disabled store never reads trusted evidence. The verified label and stale derived booleans
// authorize nothing, the checkpoint bytes stay untouched, and enabling the policy recomputes
// readiness from the stored acceptance.
func TestRecoveryGateDefaultClosedUntilStoreEnabled(t *testing.T) {
	g := newGateWorld(t)
	closed := g.f.state()
	if closed.Recoverable || closed.RecoverableCheckpoint != "" {
		t.Fatalf("disabled store advertised recovery: %v/%q", closed.Recoverable, closed.RecoverableCheckpoint)
	}
	if got := closed.Checkpoints[g.cp.ID]; got.Recoverability != "verified" || got.StoredRecoverability != "" {
		t.Fatalf("disabled read changed the stored checkpoint: %+v", got)
	}
	if hint := closed.Recovery[g.cp.ID]; hint.EffectiveRecoverability != "partial" {
		t.Fatalf("disabled read effective label = %q, want partial", hint.EffectiveRecoverability)
	}
	// A verified label is a restore attempt: the attempt precheck accepts it even while proof is
	// disabled. Proof only controls the displayed READY state, checked below.
	g.f.apply(g.reserveRequest())

	// The history display path resolves from its own read snapshot and is disabled until the
	// store policy is enabled.
	display, ok, err := g.f.store.displayLineage(context.Background(), "a", "codex:session", "git:host/org/repo")
	if err != nil || !ok {
		t.Fatalf("displayLineage before enable: ok=%v err=%v", ok, err)
	}
	if display.Recoverable || display.Recovery[g.cp.ID].EffectiveRecoverability != "partial" {
		t.Fatalf("disabled display lineage: %+v", display)
	}

	g.f.store.SetRecoveryVerificationEnabled(true)
	open := g.f.state()
	if !open.Recoverable || open.RecoverableCheckpoint != g.cp.ID {
		t.Fatalf("enabled store did not derive readiness: %+v", open)
	}
	if got := open.Checkpoints[g.cp.ID]; !reflect.DeepEqual(got, g.cp) {
		t.Fatalf("resolved read changed immutable checkpoint:\n got %+v\nwant %+v", got, g.cp)
	}
	hint := open.Recovery[g.cp.ID]
	if hint.EffectiveRecoverability != "verified" || len(hint.Targets) != 1 ||
		hint.Targets[0].Runtime != g.f.a || hint.Targets[0].Copy != g.f.ca || len(hint.EvidenceIDs) != 1 || hint.EvidenceIDs[0] != g.acc.ID {
		t.Fatalf("typed summary = %+v", hint)
	}
	if r := g.f.state().Reservation; r == nil || r.CopyID != g.f.ca.ID || r.CheckpointID != g.cp.ID {
		t.Fatalf("reservation = %+v", r)
	}
	if _, err := g.f.store.ListExecutions(context.Background()); err != nil {
		t.Fatalf("ListExecutions with resolved proofs: %v", err)
	}
	display, ok, err = g.f.store.displayLineage(context.Background(), "a", "codex:session", "git:host/org/repo")
	if err != nil || !ok || !display.Recoverable {
		t.Fatalf("enabled display lineage: recoverable=%v ok=%v err=%v", display.Recoverable, ok, err)
	}
}

// Proof is exact: accepted evidence backs only the signed runtime and copy. An attempt is a weaker
// permission. The attempt precheck passes for any registered target copy bound to its runtime and
// lineage, so a checkpoint may be tried on another copy or another device. Execution still verifies
// the target, and only a signed target gains proof.
func TestRecoveryGateAuthorizesExactTargetOnly(t *testing.T) {
	t.Run("signed target has proof and an attempt", func(t *testing.T) {
		g := newGateWorld(t)
		g.f.store.SetRecoveryVerificationEnabled(true)
		if !g.f.state().CanRecoverTarget(g.cp, g.f.a, g.f.ca) {
			t.Fatal("signed target lost proof")
		}
		g.f.apply(g.reserveRequest())
		if r := g.f.state().Reservation; r == nil || r.CopyID != g.f.ca.ID {
			t.Fatalf("exact reservation = %+v", r)
		}
	})

	t.Run("another copy on the same device has an attempt but no proof", func(t *testing.T) {
		g := newGateWorld(t)
		g.f.store.SetRecoveryVerificationEnabled(true)
		extra := lineage.Copy{ID: "copy-a2", DeviceID: "a", HomeID: "home-a2", FileInstanceID: "file-a2", NativeKey: "codex:session-2", LineageID: "x0"}
		g.must(func(tx lineage.RecoveryTransaction) error { return tx.PutCopy(extra) })
		if g.f.state().CanRecoverTarget(g.cp, g.f.a, extra) {
			t.Fatal("proof matched another copy")
		}
		otherCopy := g.reserveRequest()
		otherCopy.Copy = extra
		g.f.apply(otherCopy)
		if r := g.f.state().Reservation; r == nil || r.CopyID != extra.ID {
			t.Fatalf("attempt on the registered copy = %+v", r)
		}
	})

	t.Run("source copy restores onto a different device copy as an attempt", func(t *testing.T) {
		g := newGateWorld(t)
		g.f.store.SetRecoveryVerificationEnabled(true)
		g.must(func(tx lineage.RecoveryTransaction) error { return tx.PutCopy(g.f.cb) })
		if g.f.state().CanRecoverTarget(g.cp, g.f.b, g.f.cb) {
			t.Fatal("proof matched another device")
		}
		q := g.reserveRequest()
		q.Runtime, q.Copy = g.f.b, g.f.cb
		g.f.apply(q)
		if r := g.f.state().Reservation; r == nil || r.CopyID != g.f.cb.ID || r.Runtime != g.f.b {
			t.Fatalf("cross-device attempt = %+v", r)
		}
	})

	t.Run("unregistered target copy is refused", func(t *testing.T) {
		g := newGateWorld(t)
		ghost := lineage.Copy{ID: "copy-ghost", DeviceID: "b", HomeID: "home-b", FileInstanceID: "file-ghost", NativeKey: "codex:session", LineageID: "x0"}
		q := g.reserveRequest()
		q.Runtime, q.Copy = g.f.b, ghost
		g.f.reject(q, lineage.ErrMissing)
	})

	t.Run("stale target runtime generation is refused", func(t *testing.T) {
		g := newGateWorld(t)
		q := g.reserveRequest()
		q.Runtime = g.f.a
		q.Runtime.Generation++
		g.f.reject(q, lineage.ErrFenced)
	})
}

// Revocation, head growth, a replaced runtime, a revoked key and a revoked profile all stop
// authorization on the next read. None of them deletes the stored evidence.
func TestRecoveryGateChangesTakeEffectImmediately(t *testing.T) {
	now := recoveryT0.Add(20 * time.Minute)
	cases := []struct {
		name  string
		apply func(g *gateWorld, tx lineage.RecoveryTransaction) error
		check func(t *testing.T, g *gateWorld)
	}{
		{"revoked acceptance", func(g *gateWorld, tx lineage.RecoveryTransaction) error {
			return tx.RevokeRecoveryAcceptance(g.acc.ID, now, "withdrawn")
		}, nil},
		{"revoked trust key", func(_ *gateWorld, tx lineage.RecoveryTransaction) error {
			return tx.RevokeRecoveryTrustKey("verifier-key-1", now, "key-compromised")
		}, nil},
		{"revoked profile", func(_ *gateWorld, tx lineage.RecoveryTransaction) error {
			return tx.RevokeRecoveryProfile("profile-1", "v1", now, "profile-withdrawn")
		}, nil},
		{"replaced runtime", func(g *gateWorld, tx lineage.RecoveryTransaction) error {
			next := g.f.a
			next.Generation++
			return tx.PutRuntime(next)
		}, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			g := newGateWorld(t)
			g.f.store.SetRecoveryVerificationEnabled(true)
			if !g.f.state().Recoverable {
				t.Fatal("setup was not recoverable before the change")
			}
			g.must(func(tx lineage.RecoveryTransaction) error { return c.apply(g, tx) })
			if g.f.state().Recoverable {
				t.Fatal("change did not stop derived readiness")
			}
			if c.name == "replaced runtime" {
				// The store now holds the next generation. The request still names the old one.
				q := g.reserveRequest()
				g.f.reject(q, lineage.ErrFenced)
				return
			}
			// Withdrawn proof does not revoke the attempt precheck: the same checkpoint and target
			// may still be tried, and execution verifies the package before any Agent starts.
			g.f.apply(g.reserveRequest())
		})
	}

	t.Run("head moved", func(t *testing.T) {
		g := newGateWorld(t)
		g.f.store.SetRecoveryVerificationEnabled(true)
		observer := g.f.q("observer.register", g.f.a)
		observer.Base, observer.LocalHead, observer.WantLease = g.head, g.head, true
		lease := g.f.apply(observer).State.Lease.Claim
		g.f.apply(g.f.batch(lease, g.head, "[]\n"))
		advanced := g.f.state()
		if advanced.Recoverable {
			t.Fatal("a checkpoint covering an older head was named recoverable")
		}
		release := g.f.q("observer.release", g.f.a)
		release.Claim = lease
		g.f.apply(release)
		q := g.reserveRequest()
		q.ExpectedHead = advanced.HistoryHead
		g.f.reject(q, lineage.ErrCheckpointLag)
	})

	t.Run("disabled store reads no trust rows", func(t *testing.T) {
		g := newGateWorld(t)
		g.rawExec(`UPDATE protocol_recovery_acceptances SET state_json=? WHERE acceptance_id=?`, `{"id":"broken","surprise":true}`, g.acc.ID)
		if state := g.f.state(); state.Recoverable {
			t.Fatal("disabled store read trust evidence")
		}
		g.f.store.SetRecoveryVerificationEnabled(true)
		err := g.f.store.ProtocolTransaction(context.Background(), func(tx lineage.Transaction) error {
			_, err := tx.State("x0")
			return err
		})
		if err == nil {
			t.Fatal("enabled store ignored a malformed acceptance")
		}
	})

	t.Run("malformed acceptance fails closed", func(t *testing.T) {
		g := newGateWorld(t)
		g.f.store.SetRecoveryVerificationEnabled(true)
		g.rawExec(`UPDATE protocol_recovery_acceptances SET state_json=? WHERE acceptance_id=?`, `{"id":"broken","surprise":true}`, g.acc.ID)
		err := g.f.store.ProtocolTransaction(context.Background(), func(tx lineage.Transaction) error {
			_, err := tx.State("x0")
			return err
		})
		if err == nil {
			t.Fatal("malformed acceptance produced a resolved state")
		}
		// The raw read is unaffected: it is the deliberate no-resolver path.
		g.must(func(tx lineage.RecoveryTransaction) error {
			raw, err := tx.RecoveryState("x0")
			if err != nil {
				return err
			}
			if raw.Checkpoints[g.cp.ID].Recoverability != "verified" {
				t.Fatalf("raw read changed the label: %+v", raw.Checkpoints[g.cp.ID])
			}
			return nil
		})
	})
}

// A read-only inspection store still resolves evidence from the reader pool: no writer is opened,
// and disabling the policy (its default) keeps the display closed.
func TestRecoveryGateReadOnlyDisplayResolves(t *testing.T) {
	g := newGateWorld(t)
	path := g.f.store.Path()
	if err := g.f.store.Close(); err != nil {
		t.Fatal(err)
	}
	ro, err := OpenReadOnly(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ro.Close() })

	closed, ok, err := ro.displayLineage(context.Background(), "a", "codex:session", "git:host/org/repo")
	if err != nil || !ok {
		t.Fatalf("read-only display: ok=%v err=%v", ok, err)
	}
	if closed.Recoverable || closed.Recovery[g.cp.ID].EffectiveRecoverability != "partial" {
		t.Fatalf("read-only store default display: %+v", closed)
	}
	ro.SetRecoveryVerificationEnabled(true)
	open, ok, err := ro.displayLineage(context.Background(), "a", "codex:session", "git:host/org/repo")
	if err != nil || !ok || !open.Recoverable || open.Recovery[g.cp.ID].EffectiveRecoverability != "verified" {
		t.Fatalf("read-only enabled display: recoverable=%v ok=%v err=%v", open.Recoverable, ok, err)
	}
}

// A partial-labelled checkpoint with accepted evidence authorizes only its signed target. The
// evidence, not the label, is the authority, and the derived read-model label is verified while the
// stored claim stays partial.
func TestRecoveryGatePartialLabelAcceptedEvidence(t *testing.T) {
	g := newGateWorld(t)
	cp := g.cp
	cp.Recoverability = "partial"
	g.putCheckpoint(cp)
	g.f.store.SetRecoveryVerificationEnabled(true)

	state := g.f.state()
	if !state.Recoverable || state.RecoverableCheckpoint != cp.ID {
		t.Fatalf("accepted evidence did not authorize the partial checkpoint: %+v", state)
	}
	if got := state.Checkpoints[cp.ID].Recoverability; got != "partial" {
		t.Fatalf("label was rewritten to %q", got)
	}
	hint := state.Recovery[cp.ID]
	if hint.EffectiveRecoverability != "verified" || len(hint.Targets) != 1 || hint.Targets[0].Copy != g.f.ca ||
		len(hint.EvidenceIDs) != 1 || hint.EvidenceIDs[0] != g.acc.ID {
		t.Fatalf("derived summary = %+v", hint)
	}
	g.f.apply(g.reserveRequest())
	if r := g.f.state().Reservation; r == nil || r.CopyID != g.f.ca.ID {
		t.Fatalf("partial checkpoint reservation = %+v", r)
	}
}

// Reading with an enabled resolver and writing the same state back must not rewrite the immutable
// checkpoint identity or persist derived hints. RawRecoveryState stays raw.
func TestRecoveryGateReadAndPutDoesNotRewriteCheckpoint(t *testing.T) {
	g := newGateWorld(t)
	g.f.store.SetRecoveryVerificationEnabled(true)
	g.must(func(tx lineage.RecoveryTransaction) error {
		raw, err := tx.RecoveryState("x0")
		if err != nil {
			return err
		}
		if got := raw.Checkpoints[g.cp.ID]; !reflect.DeepEqual(got, g.cp) {
			t.Fatalf("raw state changed the checkpoint: %+v", got)
		}
		if raw.Recoverable || len(raw.Recovery) != 0 {
			t.Fatalf("raw state carried derived hints: %+v", raw)
		}
		return nil
	})

	before := rawLineageState(t, g.f.store)
	state := g.f.state()
	if !state.Recoverable {
		t.Fatal("setup was not recoverable")
	}
	after := rawLineageState(t, g.f.store)
	if after != before {
		t.Fatalf("read+PutState rewrote the stored row:\nbefore %s\nafter  %s", before, after)
	}
	if got := state.Checkpoints[g.cp.ID]; !reflect.DeepEqual(got, g.cp) {
		t.Fatalf("resolved checkpoint differs from stored: %+v", got)
	}
	if strings.Contains(after, `"storedRecoverability"`) {
		t.Fatal("store wrote provenance into the checkpoint")
	}
	if strings.Contains(after, `"recovery":`) {
		t.Fatal("store persisted the derived recovery map")
	}
}

// A fork may reuse the artifact copy but never the parent's accepted authority. The child starts
// with no proof and no derived readiness until its own fresh challenge is accepted.
func TestRecoveryGateForkChildInheritsNoProof(t *testing.T) {
	g := newGateWorld(t)
	g.f.store.SetRecoveryVerificationEnabled(true)
	g.f.putObject(g.cp.Manifest, 22, "a", "codex:session", "checkpoint-manifest")
	g.f.putObject(g.cp.Code.ManifestSHA256, 12, "a", "codex:session", "code-manifest")
	g.f.putObject(g.cp.Code.BundleSHA256, 13, "a", "codex:session", "code-bundle")

	admin := lineage.Caller{Principal: "admin", Admin: true, Repos: []string{"*"}}
	child, err := g.f.svc.ForkSession(context.Background(), admin, "x0", "child-1", "")
	if err != nil {
		t.Fatal(err)
	}
	if child.State.Recoverable || child.State.RecoverableCheckpoint != "" {
		t.Fatalf("child inherited readiness: %+v", child.State)
	}
	if got := child.State.Checkpoints[g.cp.ID]; !reflect.DeepEqual(got, g.cp) {
		t.Fatalf("child artifact copy changed: %+v", got)
	}
	if hint := child.State.Recovery[g.cp.ID]; hint.EffectiveRecoverability != "partial" || len(hint.Targets) != 0 {
		t.Fatalf("child derived hint = %+v", hint)
	}
	g.must(func(tx lineage.RecoveryTransaction) error {
		acceptances, err := tx.RecoveryAcceptances("child-1")
		if err != nil || len(acceptances) != 0 {
			t.Fatalf("child inherited acceptances: %+v %v", acceptances, err)
		}
		state, err := tx.State("child-1")
		if err != nil {
			return err
		}
		if state.Recoverable {
			t.Fatal("child state was recoverable")
		}
		return nil
	})
}

// The protocol fork path also needs a valid snapshot proof on the parent and clears the child's
// derived context. Without proof the fork is refused.
func TestRecoveryGateServiceForkNeedsSnapshotProof(t *testing.T) {
	g := newGateWorld(t)
	g.f.store.SetRecoveryVerificationEnabled(true)
	cp := g.cp
	cp.Claim = lineage.Claim{LeaseID: "gate-lease", Epoch: 1, Runtime: g.f.a, CopyID: g.f.ca.ID}
	g.putCheckpoint(cp)
	g.f.putObject(cp.Manifest, 22, "a", "codex:session", "checkpoint-manifest")
	g.f.putObject(cp.Code.ManifestSHA256, 12, "a", "codex:session", "code-manifest")
	g.f.putObject(cp.Code.BundleSHA256, 13, "a", "codex:session", "code-bundle")

	fork := g.f.q("fork.create", g.f.a)
	fork.Base, fork.CheckpointID, fork.ForkID, fork.ForkCopyID = g.head, cp.ID, "x1", "fork-copy"
	result := g.f.apply(fork)
	if result.State.ID != "x1" || result.State.Recoverable {
		t.Fatalf("protocol fork child: %+v", result.State)
	}
	if hint := result.State.Recovery[cp.ID]; hint.EffectiveRecoverability != "partial" || len(hint.Targets) != 0 || len(hint.EvidenceIDs) != 0 {
		t.Fatalf("protocol fork child inherited recovery proof: %+v", hint)
	}
	var child lineage.State
	g.must(func(tx lineage.RecoveryTransaction) error {
		var err error
		child, err = tx.State("x1")
		return err
	})
	if child.Recoverable || child.RecoverableCheckpoint != "" {
		t.Fatalf("protocol fork child became recoverable: %+v", child)
	}
	if got := child.Checkpoints[cp.ID]; got.Recoverability != "verified" {
		t.Fatalf("protocol fork rewrote the artifact copy: %+v", got)
	}
	if hint := child.Recovery[cp.ID]; hint.EffectiveRecoverability != "partial" {
		t.Fatalf("protocol fork child effective label = %q", hint.EffectiveRecoverability)
	}

	// With the acceptance revoked, the same parent no longer offers the snapshot.
	g.must(func(tx lineage.RecoveryTransaction) error {
		return tx.RevokeRecoveryAcceptance(g.acc.ID, recoveryT0.Add(20*time.Minute), "withdrawn")
	})
	secondCopy := lineage.Copy{ID: "copy-a3", DeviceID: "a", HomeID: "home-a3", FileInstanceID: "file-a3", NativeKey: "codex:session-3", LineageID: "x0"}
	g.must(func(tx lineage.RecoveryTransaction) error { return tx.PutCopy(secondCopy) })
	again := g.f.q("fork.create", g.f.a)
	again.Copy = secondCopy
	again.Base, again.CheckpointID, again.ForkID, again.ForkCopyID = g.head, cp.ID, "x2", "fork-copy-2"
	g.f.reject(again, lineage.ErrConflict)
}

// Readiness for a handoff is stricter than "a snapshot exists at this head": the source stop
// evidence must be non-legacy and name the authorized checkpoint exactly, and the proof must match
// the handoff target runtime and copy. Any mismatch keeps the handoff out of "ready".
func TestRecoveryGateHandoffRequiresExactCheckpointAndTarget(t *testing.T) {
	g := newGateWorld(t)
	g.f.store.SetRecoveryVerificationEnabled(true)
	zero := uint32(0)
	var state lineage.State
	g.must(func(tx lineage.RecoveryTransaction) error {
		var err error
		state, err = tx.State("x0")
		return err
	})
	if !state.Recoverable {
		t.Fatal("setup state is not resolved")
	}
	makeRuns := func(p *lineage.Evidence) (lineage.Run, lineage.Run) {
		source := lineage.Run{ID: "source", Runtime: g.f.a, CopyID: g.f.ca.ID, Epoch: 3, State: "stopped", Evidence: p}
		target := lineage.Run{ID: "target", Runtime: g.f.a, CopyID: g.f.ca.ID, State: "pending"}
		return source, target
	}
	evidence := &lineage.Evidence{
		ID: "stop-1", RunID: "source", EpochAtStop: 3, Supervisor: "windows-job",
		InputClosed: true, ActiveProcesses: &zero, FinalHistory: g.head, CheckpointID: g.cp.ID,
	}
	source, target := makeRuns(evidence)
	state.Runs = map[string]lineage.Run{source.ID: source, target.ID: target}
	if !projection.HandoffReady(state, "source", target, g.f.ca) {
		t.Fatal("a complete stopped source with accepted target proof was not ready")
	}

	bypass := func(mutate func(*lineage.Evidence, *lineage.State)) bool {
		p := *evidence
		next := state
		runs := map[string]lineage.Run{source.ID: source, target.ID: target}
		mutate(&p, &next)
		source.Evidence = &p
		runs[source.ID] = source
		next.Runs = runs
		return projection.HandoffReady(next, "source", target, g.f.ca)
	}
	if bypass(func(p *lineage.Evidence, _ *lineage.State) { p.CheckpointID = "other-checkpoint" }) {
		t.Fatal("evidence for another checkpoint was ready")
	}
	if bypass(func(_ *lineage.Evidence, s *lineage.State) { s.HistoryHead = lineage.EmptyHead() }) {
		t.Fatal("a checkpoint not covering the current head was ready")
	}
	if bypass(func(p *lineage.Evidence, _ *lineage.State) { p.LegacyCursor = &sessions.HistoryCursor{Offset: 1} }) {
		t.Fatal("legacy cursor evidence was ready")
	}
	if bypass(func(p *lineage.Evidence, _ *lineage.State) { p.ActiveProcesses = nil }) {
		t.Fatal("evidence without a zero process count was ready")
	}
	if bypass(func(p *lineage.Evidence, _ *lineage.State) { p.FinalHistory.Records++ }) {
		t.Fatal("evidence for another final history was ready")
	}
	// The signed evidence names device a / copy-a; handoff to another copy is not ready.
	if projection.HandoffReady(state, "source", target, g.f.cb) {
		t.Fatal("a handoff to an unsigned copy was ready")
	}
	otherTarget := target
	otherTarget.CopyID = "copy-elsewhere"
	if projection.HandoffReady(state, "source", otherTarget, g.f.cb) {
		t.Fatal("a handoff to an unsigned runtime/copy was ready")
	}
}
