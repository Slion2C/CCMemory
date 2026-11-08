package sqlite

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"agentrepo/internal/sessions/lineage"
)

// These tests run the resolver through a real protocol transaction. Every key is a synthetic seed,
// and every acceptance is a fully signed attestation stored by the real storage API. No test runs
// an Agent, a model, a credential or the network.

// codeBinding returns a synthetic code binding for checkpoint cp-1. The resolver requires one.
func codeBinding() *lineage.CodeBinding {
	return &lineage.CodeBinding{
		SnapshotSHA:    strings.Repeat("a", 40),
		TreeSHA:        strings.Repeat("b", 40),
		ManifestSHA256: digestOf([]byte("code manifest")),
		BundleSHA256:   digestOf([]byte("code bundle")),
		AdapterVersion: "git-adapter-1",
		ExcludeRules:   "rules-1",
		CheckpointID:   "cp-1",
	}
}

// codeWorld is the shared recovery world, with checkpoint cp-1 carrying a code binding.
func codeWorld(t *testing.T) *recoveryWorld {
	t.Helper()
	w := newRecoveryWorld(t)
	w.cp.Code = codeBinding()
	w.putCheckpoint(w.cp)
	return w
}

// codeTask issues a task whose signed binding names the code binding of cp-1.
func (w *recoveryWorld) codeTask(id string, rt lineage.Runtime, cp lineage.Copy) lineage.RecoveryTask {
	task := w.task(id, rt, cp)
	task.Challenge.Binding.Code = codeBinding()
	return task
}

// accept stores the passing acceptance for task and finishes the task as accepted, in one
// transaction. This is the only path that makes a task resolvable.
func (w *recoveryWorld) accept(task lineage.RecoveryTask) lineage.RecoveryAcceptance {
	w.t.Helper()
	acc := w.acceptance(task, w.attest(task))
	done := finished(task, lineage.RecoveryTaskAccepted, recoveryT0.Add(11*time.Minute))
	done.AcceptanceID = acc.ID
	done.ReportSHA256 = acc.ReportSHA256
	w.must(func(tx lineage.RecoveryTransaction) error {
		if err := tx.PutRecoveryAcceptance(acc); err != nil {
			return err
		}
		ok, err := tx.FinishRecoveryTask(done, lineage.RecoveryTaskIssued)
		if err != nil {
			return err
		}
		if !ok {
			w.t.Fatal("task did not finish as accepted")
		}
		return nil
	})
	return acc
}

// acceptedWorld returns a world with one issued and accepted task, task-1, for target device a.
func acceptedWorld(t *testing.T) *recoveryWorld {
	t.Helper()
	w := codeWorld(t)
	w.seed()
	task := w.codeTask("task-1", w.f.a, w.f.ca)
	w.must(func(tx lineage.RecoveryTransaction) error { return tx.PutRecoveryTask(task) })
	w.accept(task)
	return w
}

func (w *recoveryWorld) state() lineage.State {
	w.t.Helper()
	var st lineage.State
	w.must(func(tx lineage.RecoveryTransaction) error {
		var err error
		st, err = tx.RecoveryState("x0")
		return err
	})
	return st
}

// resolveErrOf runs ResolveRecoveryProofs on st inside a real transaction and returns its result.
func (w *recoveryWorld) resolveErrOf(st lineage.State, enabled bool, now time.Time) (lineage.RecoveryProofSet, error) {
	var set lineage.RecoveryProofSet
	err := w.run(func(tx lineage.RecoveryTransaction) error {
		var err error
		set, err = lineage.ResolveRecoveryProofs(tx, st, enabled, now)
		return err
	})
	return set, err
}

func (w *recoveryWorld) resolveOf(st lineage.State, enabled bool, now time.Time) lineage.RecoveryProofSet {
	w.t.Helper()
	set, err := w.resolveErrOf(st, enabled, now)
	if err != nil {
		w.t.Fatal(err)
	}
	return set
}

func (w *recoveryWorld) rawExec(query string, args ...any) {
	w.t.Helper()
	if _, err := w.f.store.write.ExecContext(context.Background(), query, args...); err != nil {
		w.t.Fatal(err)
	}
}

// untouchableTx fails the test on any trust-table or protocol read. A disabled resolver must not
// reach them, so the test proves the early return.
type untouchableTx struct {
	lineage.RecoveryTransaction
	t *testing.T
}

func (u untouchableTx) RecoveryAcceptances(string) ([]lineage.RecoveryAcceptance, error) {
	u.t.Fatal("disabled resolver read acceptances")
	return nil, nil
}

func (u untouchableTx) RecoveryTask(string) (lineage.RecoveryTask, error) {
	u.t.Fatal("disabled resolver read a task")
	return lineage.RecoveryTask{}, nil
}

func (u untouchableTx) RecoveryTrustKey(string) (lineage.RecoveryTrustKey, error) {
	u.t.Fatal("disabled resolver read a trust key")
	return lineage.RecoveryTrustKey{}, nil
}

func (u untouchableTx) RecoveryProfile(string, string) (lineage.RecoveryProfile, error) {
	u.t.Fatal("disabled resolver read a profile")
	return lineage.RecoveryProfile{}, nil
}

func (u untouchableTx) Runtime(string) (lineage.Runtime, error) {
	u.t.Fatal("disabled resolver read a runtime")
	return lineage.Runtime{}, nil
}

func (u untouchableTx) Copy(string) (lineage.Copy, error) {
	u.t.Fatal("disabled resolver read a copy")
	return lineage.Copy{}, nil
}

// An accepted partial checkpoint is authorized only by its separate accepted evidence, and the
// derived read-model label becomes verified even though the stored claim stays partial. A verified
// label with no evidence is not authorized and displays as partial.
func TestProofAuthorizesOnlyWithSeparateAcceptedEvidence(t *testing.T) {
	w := acceptedWorld(t)
	now := recoveryT0.Add(time.Hour)
	st := w.state()
	cp := st.Checkpoints["cp-1"]
	set := w.resolveOf(st, true, now)

	if !set.Allows(cp) || !set.AllowsTarget(cp, w.f.a, w.f.ca) {
		t.Fatal("accepted checkpoint is not authorized on its signed target")
	}
	if got := set.EvidenceIDs(cp); len(got) != 1 || got[0] != "acc-task-1" {
		t.Fatalf("evidence ids: %v", got)
	}
	if got := set.EffectiveRecoverability(cp); got != "verified" {
		t.Fatalf("partial claim with accepted evidence derived as %q, want verified", got)
	}

	legacy := cp
	legacy.Recoverability = "verified"
	if got := set.EffectiveRecoverability(legacy); got != "verified" {
		t.Fatalf("verified label with evidence became %q", got)
	}
	history := cp
	history.Recoverability = "history-only"
	// Evidence, not the stored claim, decides the derived label. The immutable claim is untouched.
	if got := set.EffectiveRecoverability(history); got != "verified" {
		t.Fatalf("history-only claim with accepted evidence derived as %q", got)
	}

	// A verified label alone, with no accepted evidence for its identity, grants nothing.
	labelOnly := lineage.Checkpoint{
		ID: "cp-2", Recoverability: "verified", Manifest: cp.Manifest, NativeCut: cp.NativeCut,
		CoversThrough: cp.CoversThrough, Code: cp.Code,
	}
	if set.Allows(labelOnly) || set.AllowsTarget(labelOnly, w.f.a, w.f.ca) {
		t.Fatal("verified label without evidence was authorized")
	}
	if got := set.EffectiveRecoverability(labelOnly); got != "partial" {
		t.Fatalf("unbacked verified label shown as %q", got)
	}
	if set.Allows(lineage.Checkpoint{ID: "cp-2"}) {
		t.Fatal("empty checkpoint authorized")
	}
}

// Target runtime and copy must both match the signed target. A proof for another device, another
// copy descriptor or another generation never applies.
func TestProofNeverBorrowsAcrossTargetOrCopy(t *testing.T) {
	w := acceptedWorld(t)
	set := w.resolveOf(w.state(), true, recoveryT0.Add(time.Hour))
	cp := w.state().Checkpoints["cp-1"]

	otherCopy := w.f.ca
	otherCopy.HomeID = "home-x"
	nextGeneration := w.f.a
	nextGeneration.Generation++
	cases := map[string]bool{
		"other device and its copy": set.AllowsTarget(cp, w.f.b, w.f.cb),
		"signed device, other copy": set.AllowsTarget(cp, w.f.a, w.f.cb),
		"signed copy, other home":   set.AllowsTarget(cp, w.f.a, otherCopy),
		"next generation":           set.AllowsTarget(cp, nextGeneration, w.f.ca),
	}
	for name, got := range cases {
		if got {
			t.Fatalf("%s was authorized", name)
		}
	}
	if !set.AllowsTarget(cp, w.f.a, w.f.ca) {
		t.Fatal("signed target was not authorized")
	}
}

// Two targets for one checkpoint are independent. Revoking one acceptance leaves the other intact.
func TestTwoTargetsStayIndependent(t *testing.T) {
	w := codeWorld(t)
	w.seed()
	taskA := w.codeTask("task-a", w.f.a, w.f.ca)
	taskB := w.codeTask("task-b", w.f.b, w.f.cb)
	w.must(func(tx lineage.RecoveryTransaction) error {
		if err := tx.PutRecoveryTask(taskA); err != nil {
			return err
		}
		return tx.PutRecoveryTask(taskB)
	})
	w.accept(taskA)
	w.accept(taskB)
	now := recoveryT0.Add(time.Hour)

	st := w.state()
	cp := st.Checkpoints["cp-1"]
	set := w.resolveOf(st, true, now)
	if !set.AllowsTarget(cp, w.f.a, w.f.ca) || !set.AllowsTarget(cp, w.f.b, w.f.cb) || len(set.EvidenceIDs(cp)) != 2 {
		t.Fatal("two accepted targets are not both authorized")
	}
	if set.AllowsTarget(cp, w.f.a, w.f.cb) {
		t.Fatal("target a authorized with device b's copy")
	}

	w.must(func(tx lineage.RecoveryTransaction) error {
		return tx.RevokeRecoveryAcceptance("acc-task-a", now, "withdrawn")
	})
	set = w.resolveOf(w.state(), true, now)
	if set.AllowsTarget(cp, w.f.a, w.f.ca) {
		t.Fatal("revoked target a still authorized")
	}
	if !set.AllowsTarget(cp, w.f.b, w.f.cb) || !set.Allows(cp) {
		t.Fatal("revoking target a removed target b")
	}
}

// Each change below stops authorization without deleting the stored acceptance. A later read sees
// the change and returns no proof.
func TestRevocationAndCurrentStateStopAuthorization(t *testing.T) {
	now := recoveryT0.Add(time.Hour)
	cases := []struct {
		name  string
		apply func(w *recoveryWorld, tx lineage.RecoveryTransaction) error
	}{
		{"revoked trust key", func(_ *recoveryWorld, tx lineage.RecoveryTransaction) error {
			return tx.RevokeRecoveryTrustKey("verifier-key-1", now, "key-compromised")
		}},
		{"revoked profile", func(_ *recoveryWorld, tx lineage.RecoveryTransaction) error {
			return tx.RevokeRecoveryProfile("profile-1", "v1", now, "profile-withdrawn")
		}},
		{"revoked acceptance", func(_ *recoveryWorld, tx lineage.RecoveryTransaction) error {
			return tx.RevokeRecoveryAcceptance("acc-task-1", now, "withdrawn")
		}},
		{"runtime generation moved", func(w *recoveryWorld, tx lineage.RecoveryTransaction) error {
			next := w.f.a
			next.Generation++
			return tx.PutRuntime(next)
		}},
		{"copy descriptor moved", func(w *recoveryWorld, tx lineage.RecoveryTransaction) error {
			moved := w.f.ca
			moved.HomeID = "home-moved"
			return tx.PutCopy(moved)
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := acceptedWorld(t)
			before := w.resolveOf(w.state(), true, now)
			if !before.Allows(w.state().Checkpoints["cp-1"]) {
				t.Fatal("setup was not authorized before the change")
			}
			w.must(func(tx lineage.RecoveryTransaction) error { return c.apply(w, tx) })
			st := w.state()
			set := w.resolveOf(st, true, now)
			cp := st.Checkpoints["cp-1"]
			if set.Allows(cp) || set.AllowsTarget(cp, w.f.a, w.f.ca) {
				t.Fatal("change did not stop authorization")
			}
		})
	}
}

// The checkpoint identity is compared field by field. Any change to it, or a missing code binding,
// stops the proof. The stored label is not part of the identity.
func TestCheckpointIdentityMustMatchExactly(t *testing.T) {
	w := acceptedWorld(t)
	now := recoveryT0.Add(time.Hour)
	st := w.state()
	good := st.Checkpoints["cp-1"]
	set := w.resolveOf(st, true, now)
	if !set.Allows(good) {
		t.Fatal("setup was not authorized")
	}

	mutations := map[string]func(*lineage.Checkpoint){
		"checkpoint id":  func(c *lineage.Checkpoint) { c.ID = "cp-9" },
		"manifest":       func(c *lineage.Checkpoint) { c.Manifest = digestOf([]byte("other manifest")) },
		"native cut":     func(c *lineage.Checkpoint) { c.NativeCut.Offset++ },
		"covers through": func(c *lineage.Checkpoint) { c.CoversThrough.Records++ },
		"code snapshot": func(c *lineage.Checkpoint) {
			code := *c.Code
			code.SnapshotSHA = strings.Repeat("c", 40)
			c.Code = &code
		},
		"code removed": func(c *lineage.Checkpoint) { c.Code = nil },
		"archived":     func(c *lineage.Checkpoint) { c.Archived = true },
	}
	for name, mutate := range mutations {
		cp := good
		mutate(&cp)
		if set.Allows(cp) {
			t.Fatalf("%s changed but the proof still applied", name)
		}
	}

	relabeled := good
	relabeled.Recoverability = "history-only"
	if !set.Allows(relabeled) {
		t.Fatal("the stored label changed the identity")
	}

	// The same change in the stored state means the acceptance no longer resolves.
	tampered := w.state()
	cp := tampered.Checkpoints["cp-1"]
	cp.CoversThrough.Records++
	tampered.Checkpoints["cp-1"] = cp
	if w.resolveOf(tampered, true, now).Allows(good) {
		t.Fatal("state with a changed covered head still resolved")
	}
	missingCode := w.state()
	cp = missingCode.Checkpoints["cp-1"]
	cp.Code = nil
	missingCode.Checkpoints["cp-1"] = cp
	if w.resolveOf(missingCode, true, now).Allows(good) {
		t.Fatal("state without a code binding still resolved")
	}
}

// A child lineage with the same artifact, checkpoint ID and parent link inherits nothing.
func TestChildLineageInheritsNothing(t *testing.T) {
	w := acceptedWorld(t)
	now := recoveryT0.Add(time.Hour)
	st := w.state()
	cp := st.Checkpoints["cp-1"]
	child := st
	child.ID = "x-child"
	child.Parent = &lineage.Parent{LineageID: "x0", CheckpointID: "cp-1", Head: cp.CoversThrough}
	set := w.resolveOf(child, true, now)
	if set.Allows(cp) || set.AllowsTarget(cp, w.f.a, w.f.ca) {
		t.Fatal("child lineage inherited the parent's authority")
	}
}

// The attestation is checked at its own accepted time. A later clock does not expire a historical
// acceptance, but a clock before the acceptance does not count it yet.
func TestHistoricalAcceptanceUsesItsOwnWindow(t *testing.T) {
	w := acceptedWorld(t)
	st := w.state()
	cp := st.Checkpoints["cp-1"]
	if !w.resolveOf(st, true, recoveryT0.Add(10*time.Hour)).Allows(cp) {
		t.Fatal("historical acceptance expired with the challenge")
	}
	if w.resolveOf(st, true, recoveryT0.Add(5*time.Minute)).Allows(cp) {
		t.Fatal("acceptance counted before it was made")
	}
}

// A malformed row, a tampered challenge and a missing clock return an error. The resolver never
// returns an empty success for them.
func TestMalformedOrTamperedRowsFailClosed(t *testing.T) {
	now := recoveryT0.Add(time.Hour)

	malformed := acceptedWorld(t)
	malformed.rawExec(`UPDATE protocol_recovery_acceptances SET state_json=? WHERE acceptance_id=?`,
		`{"id":"acc-task-1","surprise":true}`, "acc-task-1")
	if _, err := malformed.resolveErrOf(malformed.state(), true, now); err == nil {
		t.Fatal("malformed acceptance row resolved")
	}

	tampered := acceptedWorld(t)
	tampered.rawExec(`UPDATE protocol_recovery_challenges SET state_json=REPLACE(state_json,'"marker-1"','"marker-2"') WHERE task_id=?`, "task-1")
	if _, err := tampered.resolveErrOf(tampered.state(), true, now); !errors.Is(err, lineage.ErrRecoveryInvalid) {
		t.Fatalf("tampered challenge: %v", err)
	}

	clock := acceptedWorld(t)
	if _, err := clock.resolveErrOf(clock.state(), true, time.Time{}); err == nil {
		t.Fatal("enabled resolver accepted a zero clock")
	}
}

// A disabled resolver returns the empty set without reading any trust table, even when a valid
// acceptance exists.
func TestDisabledResolverReadsNothing(t *testing.T) {
	w := acceptedWorld(t)
	st := w.state()
	cp := st.Checkpoints["cp-1"]
	w.must(func(tx lineage.RecoveryTransaction) error {
		set, err := lineage.ResolveRecoveryProofs(untouchableTx{RecoveryTransaction: tx, t: t}, st, false, recoveryT0.Add(time.Hour))
		if err != nil {
			return err
		}
		if set.Allows(cp) || set.AllowsTarget(cp, w.f.a, w.f.ca) {
			t.Fatal("disabled resolver authorized a checkpoint")
		}
		return nil
	})
}

// Resolution, the effective label and the proof JSON never change the stored lineage or the
// in-memory state. The set has no exported fields, so JSON produces only an empty object.
func TestResolutionLeavesStateAndRowsUnchanged(t *testing.T) {
	w := acceptedWorld(t)
	now := recoveryT0.Add(time.Hour)
	st := w.state()
	stBefore, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	rawBefore := rawLineageState(t, w.f.store)

	set := w.resolveOf(st, true, now)
	_ = set.EffectiveRecoverability(st.Checkpoints["cp-1"])
	_ = set.EvidenceIDs(st.Checkpoints["cp-1"])

	stAfter, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	if string(stBefore) != string(stAfter) {
		t.Fatal("resolution changed the in-memory state")
	}
	if rawLineageState(t, w.f.store) != rawBefore {
		t.Fatal("resolution changed the stored lineage bytes")
	}
	raw, err := json.Marshal(set)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != "{}" {
		t.Fatalf("proof set serialized as %s", raw)
	}
	var forged lineage.RecoveryProofSet
	if err := json.Unmarshal([]byte(`{"entries":[{"acceptanceID":"acc-task-1"}]}`), &forged); err != nil {
		t.Fatal(err)
	}
	if forged.Allows(st.Checkpoints["cp-1"]) {
		t.Fatal("JSON built an authorizing proof set")
	}
}
