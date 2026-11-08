package sqlite

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"agentrepo/internal/sessions/lineage"
)

// Regression for the derived-label bug at the real SQL boundary: a stored partial claim with an
// independently accepted target reads as derived "verified" for display/readiness, keeps its raw
// bytes and claim untouched, and loses the derived status immediately on revocation. The private
// context never survives JSON; the public hint does.
func TestDerivedVerifiedFromPartialRawCheckpointAndRevocation(t *testing.T) {
	g := newGateWorld(t)
	cp := g.cp
	cp.Recoverability = "partial"
	g.putCheckpoint(cp)
	g.f.store.SetRecoveryVerificationEnabled(true)

	before := rawLineageState(t, g.f.store)
	state := g.f.state()
	if !state.Recoverable || state.RecoverableCheckpoint != cp.ID {
		t.Fatalf("accepted evidence did not derive readiness: %+v", state)
	}
	if got := state.Checkpoints[cp.ID].Recoverability; got != "partial" {
		t.Fatalf("raw checkpoint claim was rewritten to %q", got)
	}
	if got := state.EffectiveRecoverability(cp); got != "verified" {
		t.Fatalf("in-process derived label = %q, want verified", got)
	}
	if !state.CanRecover(cp) || !state.CanRecoverTarget(cp, g.f.a, g.f.ca) || !state.CanRecoverRuntime(cp, g.f.a) {
		t.Fatal("in-process state lacks the accepted target authority")
	}
	hint, ok := state.Recovery[cp.ID]
	if !ok || hint.EffectiveRecoverability != "verified" {
		t.Fatalf("derived hint = %+v, present=%v", hint, ok)
	}
	if len(hint.Targets) != 1 || hint.Targets[0].Runtime != g.f.a || hint.Targets[0].Copy != g.f.ca ||
		len(hint.Targets[0].EvidenceIDs) != 1 || hint.Targets[0].EvidenceIDs[0] != g.acc.ID {
		t.Fatalf("derived target = %+v", hint.Targets)
	}
	if len(hint.EvidenceIDs) != 1 || hint.EvidenceIDs[0] != g.acc.ID {
		t.Fatalf("derived evidence ids = %+v", hint.EvidenceIDs)
	}
	if after := rawLineageState(t, g.f.store); after != before {
		t.Fatalf("resolved read rewrote the raw lineage row:\nbefore %s\nafter  %s", before, after)
	}
	if strings.Contains(before, `"storedRecoverability"`) || strings.Contains(before, `"recovery":`) {
		t.Fatalf("store persisted a derived claim: %s", before)
	}

	// Public hints may travel over JSON; the private context must not. A DTO can plan from the
	// hint, while the decoded state cannot authorize and falls back to the stored partial claim.
	raw, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	var decoded lineage.State
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.CanRecover(cp) || decoded.CanRecoverTarget(cp, g.f.a, g.f.ca) || decoded.CanRecoverRuntime(cp, g.f.a) {
		t.Fatal("JSON round trip reconstructed execution authority")
	}
	if got := decoded.Recovery[cp.ID].EffectiveRecoverability; got != "verified" {
		t.Fatalf("planning hint after JSON = %q, want verified", got)
	}
	if got := decoded.EffectiveRecoverability(decoded.Checkpoints[cp.ID]); got != "partial" {
		t.Fatalf("decoded state derived %q without proof, want fail-closed partial", got)
	}

	// Revocation immediately returns the derived label to partial and readiness to false.
	g.must(func(tx lineage.RecoveryTransaction) error {
		return tx.RevokeRecoveryAcceptance(g.acc.ID, recoveryT0.Add(20*time.Minute), "withdrawn")
	})
	revoked := g.f.state()
	if revoked.Recoverable || revoked.RecoverableCheckpoint != "" {
		t.Fatalf("revoked evidence kept readiness: %+v", revoked)
	}
	if got := revoked.Checkpoints[cp.ID].Recoverability; got != "partial" {
		t.Fatalf("revocation rewrote the raw claim to %q", got)
	}
	if got := revoked.EffectiveRecoverability(cp); got != "partial" {
		t.Fatalf("revoked derived label = %q, want partial", got)
	}
	if revoked.CanRecover(cp) || revoked.CanRecoverTarget(cp, g.f.a, g.f.ca) {
		t.Fatal("revoked evidence still authorized the target")
	}
	if hint, ok := revoked.Recovery[cp.ID]; ok && hint.EffectiveRecoverability != "partial" {
		t.Fatalf("revoked hint = %+v", hint)
	}
	if after := rawLineageState(t, g.f.store); after != before {
		t.Fatalf("revocation read rewrote the raw lineage row:\nbefore %s\nafter  %s", before, after)
	}
}
