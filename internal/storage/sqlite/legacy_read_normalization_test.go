package sqlite

import (
	"context"
	"strings"
	"testing"

	"agentrepo/internal/sessions/lineage"
)

// All read paths recompute eligibility for attempts while preserving stored evidence.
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
	if !state.Recoverable || state.RecoverableCheckpoint != "legacy-snap" {
		t.Fatalf("snapshot lost the legacy checkpoint for recovery attempts: recoverable=%v checkpoint=%q", state.Recoverable, state.RecoverableCheckpoint)
	}
	cp := state.Checkpoints["legacy-snap"]
	if cp.Recoverability != "verified" || cp.StoredRecoverability != "" {
		t.Fatalf("snapshot checkpoint = %q stored %q; want stored verified label", cp.Recoverability, cp.StoredRecoverability)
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
	if !strings.Contains(raw, `"recoverability":"verified"`) {
		t.Fatal("stored checkpoint label changed")
	}
	if strings.Contains(raw, `"storedRecoverability"`) {
		t.Fatal("reading the checkpoint introduced a new provenance label")
	}
}

// The session directory and the single-session view render the same normalized state as a
// snapshot. Legacy packages remain available for a recovery attempt.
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
		if !v.State.Recoverable || v.State.RecoverableCheckpoint != "legacy-dir" {
			t.Fatalf("directory lost the legacy checkpoint for recovery attempts: %+v", v.State)
		}
	}
	if !found {
		t.Fatal("directory lost the lineage")
	}
	single, err := f.svc.Session(ctx, actor(f.a), "x0")
	if err != nil {
		t.Fatal(err)
	}
	if !single.State.Recoverable || single.State.RecoverableCheckpoint != "legacy-dir" {
		t.Fatalf("session view lost the legacy checkpoint for recovery attempts: %+v", single.State)
	}
	if got := single.State.Checkpoints["legacy-dir"].Recoverability; got != "verified" {
		t.Fatalf("session view altered the stored evidence label: %q", got)
	}
}
