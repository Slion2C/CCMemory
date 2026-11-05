package sqlite

import (
	"context"
	"strings"
	"testing"

	"agentrepo/internal/sessions/lineage"
)

// A legacy verified label that no trusted proof backs is shown as partial on every read path.
// The stored label is kept as provenance, and the derived recovery fields are recomputed.
func TestLegacyVerifiedNormalizedOnSnapshot(t *testing.T) {
	f := newProtocolFixture(t)
	ctx := context.Background()
	if err := f.store.ProtocolTransaction(ctx, func(tx lineage.Transaction) error {
		state, err := tx.State("x0")
		if err != nil {
			return err
		}
		state.Checkpoints["legacy-snap"] = lineage.Checkpoint{ID: "legacy-snap", Recoverability: "verified", CoversThrough: state.HistoryHead}
		state.Recoverable = true
		state.RecoverableCheckpoint = "legacy-snap"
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
	if state.Recoverable || state.RecoverableCheckpoint != "" {
		t.Fatalf("snapshot advertises recovery from a legacy label: recoverable=%v checkpoint=%q", state.Recoverable, state.RecoverableCheckpoint)
	}
	cp := state.Checkpoints["legacy-snap"]
	if cp.Recoverability != "partial" || cp.StoredRecoverability != "verified" {
		t.Fatalf("snapshot checkpoint = %q stored %q; want partial with verified provenance", cp.Recoverability, cp.StoredRecoverability)
	}
}

// Normalization is persisted only as part of a transaction that already stores state. The original
// label is kept as provenance in the same row.
func TestLegacyNormalizationDoesNotRewriteStoredRow(t *testing.T) {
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
	// A write made in the same transaction may store the demoted label. The original label must
	// still be in the row as provenance, and the demoted label must not be recorded as verified.
	if !strings.Contains(raw, `"storedRecoverability":"verified"`) {
		t.Fatal("the original verified label was lost from the stored row")
	}
	if strings.Contains(raw, `"recoverability":"verified"`) {
		t.Fatal("the stored row still names the unproved label as its effective tier")
	}
}

// The session directory and the single-session view render the same normalized state as a
// snapshot. A legacy label does not appear as recovery authority in either.
func TestLegacyVerifiedNormalizedInSessionsAndSessionViews(t *testing.T) {
	f := newProtocolFixture(t)
	ctx := context.Background()
	if err := f.store.ProtocolTransaction(ctx, func(tx lineage.Transaction) error {
		state, err := tx.State("x0")
		if err != nil {
			return err
		}
		state.Checkpoints["legacy-dir"] = lineage.Checkpoint{ID: "legacy-dir", Recoverability: "verified", CoversThrough: state.HistoryHead}
		state.Recoverable = true
		state.RecoverableCheckpoint = "legacy-dir"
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
		if v.State.Recoverable || v.State.RecoverableCheckpoint != "" {
			t.Fatalf("directory advertises recovery from a legacy label: %+v", v.State)
		}
	}
	if !found {
		t.Fatal("directory lost the lineage")
	}
	single, err := f.svc.Session(ctx, actor(f.a), "x0")
	if err != nil {
		t.Fatal(err)
	}
	if single.State.Recoverable || single.State.RecoverableCheckpoint != "" {
		t.Fatalf("session view advertises recovery from a legacy label: %+v", single.State)
	}
	if got := single.State.Checkpoints["legacy-dir"].Recoverability; got == "verified" {
		t.Fatalf("session view still names the unproved label as its tier: %q", got)
	}
}
