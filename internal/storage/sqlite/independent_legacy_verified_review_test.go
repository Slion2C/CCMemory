package sqlite

import (
	"context"
	"testing"

	"agentrepo/internal/sessions/lineage"
)

// Persisted legacy labels have not passed today's trusted resume gate. Reading an old row must not
// advertise it as recovery authority, but it must also not rewrite the immutable checkpoint. The
// effective partial tier is a derived hint.
func TestIndependentLegacyVerifiedDoesNotSurviveRead(t *testing.T) {
	f := newProtocolFixture(t)
	ctx := context.Background()
	err := f.store.ProtocolTransaction(ctx, func(tx lineage.Transaction) error {
		state, err := tx.State("x0")
		if err != nil {
			return err
		}
		state.Checkpoints["legacy-verified"] = lineage.Checkpoint{ID: "legacy-verified", Recoverability: "verified", CoversThrough: state.HistoryHead}
		return tx.PutState(state)
	})
	if err != nil {
		t.Fatal(err)
	}
	state, err := f.svc.Get(ctx, actor(f.a), "x0")
	if err != nil {
		t.Fatal(err)
	}
	if state.Recoverable || state.RecoverableCheckpoint != "" {
		t.Fatalf("legacy unproved label retained recovery authority: recoverable=%v checkpoint=%q", state.Recoverable, state.RecoverableCheckpoint)
	}
	cp := state.Checkpoints["legacy-verified"]
	if cp.Recoverability != "verified" || cp.StoredRecoverability != "" {
		t.Fatalf("read changed the stored checkpoint: %+v", cp)
	}
	if hint := state.Recovery["legacy-verified"]; hint.EffectiveRecoverability != "partial" {
		t.Fatalf("derived effective label = %q, want partial", hint.EffectiveRecoverability)
	}
}
