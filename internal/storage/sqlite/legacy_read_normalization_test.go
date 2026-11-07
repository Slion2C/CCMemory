package sqlite

import (
	"context"
	"strings"
	"testing"

	"agentrepo/internal/sessions/lineage"
)

// A legacy verified label is immutable stored data. Reads never demote it or write provenance;
// they show the effective partial tier through the derived summary and authorize nothing.
func TestLegacyVerifiedStaysRawAndDisplaysPartial(t *testing.T) {
	f := newProtocolFixture(t)
	ctx := context.Background()
	if err := f.store.ProtocolTransaction(ctx, func(tx lineage.Transaction) error {
		state, err := tx.State("x0")
		if err != nil {
			return err
		}
		state.Checkpoints["legacy-snap"] = lineage.Checkpoint{ID: "legacy-snap", Recoverability: "verified", CoversThrough: state.HistoryHead}
		return tx.PutState(state)
	}); err != nil {
		t.Fatal(err)
	}
	snap, err := f.svc.Snapshot(ctx, actor(f.a))
	if err != nil {
		t.Fatal(err)
	}
	var state *lineage.State
	for i := range snap.States {
		if snap.States[i].ID == "x0" {
			state = &snap.States[i]
		}
	}
	if state == nil {
		t.Fatal("snapshot lost the lineage")
	}
	if !state.Restorable || state.RestorableCheckpoint != "legacy-snap" {
		t.Fatalf("snapshot lost the legacy checkpoint for recovery attempts: restorable=%v checkpoint=%q", state.Restorable, state.RestorableCheckpoint)
	}
	if state.Recoverable || state.RecoverableCheckpoint != "" {
		t.Fatalf("legacy label without evidence was displayed as proven: recoverable=%v checkpoint=%q", state.Recoverable, state.RecoverableCheckpoint)
	}
	cp := state.Checkpoints["legacy-snap"]
	if cp.Recoverability != "verified" || cp.StoredRecoverability != "" {
		t.Fatalf("read changed the stored label: %q provenance %q", cp.Recoverability, cp.StoredRecoverability)
	}
	if hint := state.Recovery["legacy-snap"]; hint.EffectiveRecoverability != "partial" {
		t.Fatalf("derived display = %q, want partial", hint.EffectiveRecoverability)
	}
}

// Reading a lineage never rewrites the stored checkpoint. The raw row still names the legacy
// label, without a demotion or a derived recovery map.
func TestLegacyVerifiedNeverRewritesStoredRow(t *testing.T) {
	f := newProtocolFixture(t)
	ctx := context.Background()
	if err := f.store.ProtocolTransaction(ctx, func(tx lineage.Transaction) error {
		state, err := tx.State("x0")
		if err != nil {
			return err
		}
		state.Checkpoints["legacy-raw"] = lineage.Checkpoint{ID: "legacy-raw", Recoverability: "verified", CoversThrough: state.HistoryHead}
		return tx.PutState(state)
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Get(ctx, actor(f.a), "x0"); err != nil {
		t.Fatal(err)
	}
	var raw string
	if err := f.store.write.QueryRowContext(ctx, `SELECT state_json FROM protocol_lineages WHERE lineage_id='x0'`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(raw, `"recoverability":"verified"`) {
		t.Fatal("the stored row no longer names the raw legacy label")
	}
	if strings.Contains(raw, `"storedRecoverability"`) {
		t.Fatal("a read wrote provenance into the stored checkpoint")
	}
	if strings.Contains(raw, `"recovery":`) {
		t.Fatal("a read persisted the derived recovery map")
	}
}

// The session directory and single-session view render the same derived display as a snapshot,
// while the raw labels stay untouched.
func TestLegacyVerifiedDerivedInSessionsAndSessionViews(t *testing.T) {
	f := newProtocolFixture(t)
	ctx := context.Background()
	if err := f.store.ProtocolTransaction(ctx, func(tx lineage.Transaction) error {
		state, err := tx.State("x0")
		if err != nil {
			return err
		}
		state.Checkpoints["legacy-dir"] = lineage.Checkpoint{ID: "legacy-dir", Recoverability: "verified", CoversThrough: state.HistoryHead}
		return tx.PutState(state)
	}); err != nil {
		t.Fatal(err)
	}
	views, err := f.svc.Sessions(ctx, actor(f.a))
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, v := range views {
		if v.State.ID != "x0" {
			continue
		}
		found = true
		if !v.State.Restorable || v.State.RestorableCheckpoint != "legacy-dir" {
			t.Fatalf("directory lost the legacy checkpoint for recovery attempts: %+v", v.State)
		}
		if hint := v.State.Recovery["legacy-dir"]; hint.EffectiveRecoverability != "partial" {
			t.Fatalf("directory effective label = %q", hint.EffectiveRecoverability)
		}
	}
	if !found {
		t.Fatal("directory lost the lineage")
	}
	single, err := f.svc.Session(ctx, actor(f.a), "x0")
	if err != nil {
		t.Fatal(err)
	}
	if !single.State.Restorable || single.State.RestorableCheckpoint != "legacy-dir" {
		t.Fatalf("session view lost the legacy checkpoint for recovery attempts: %+v", single.State)
	}
	cp := single.State.Checkpoints["legacy-dir"]
	if cp.Recoverability != "verified" {
		t.Fatalf("session view rewrote the stored tier: %q", cp.Recoverability)
	}
	if hint := single.State.Recovery["legacy-dir"]; hint.EffectiveRecoverability != "partial" {
		t.Fatalf("session view effective label = %q", hint.EffectiveRecoverability)
	}
}
