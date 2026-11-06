package sqlite

import (
	"context"
	"testing"

	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
)

func TestHubRecoveryPreservesRetiredCopyAfterFork(t *testing.T) {
	f := newProtocolFixture(t)
	ctx := context.Background()
	if err := f.store.ProtocolTransaction(ctx, func(tx lineage.Transaction) error {
		s, err := tx.State("x0")
		if err != nil {
			return err
		}
		s.Runs["stopped-run"] = lineage.Run{ID: "stopped-run", Runtime: f.a, CopyID: f.ca.ID, State: "stopped", Origin: "hub"}
		s.CurrentRun = "stopped-run"
		return tx.PutState(s)
	}); err != nil {
		t.Fatal(err)
	}
	q := f.q("fork.create", f.a)
	q.ForkID, q.ForkCopyID = "child", "child-copy"
	f.apply(q)
	if err := sessions.NewExecutions(f.store).Recover(ctx, "", ""); err != nil {
		t.Fatal(err)
	}
	if err := f.store.ProtocolTransaction(ctx, func(tx lineage.Transaction) error {
		old, err := tx.Copy(f.ca.ID)
		if err != nil {
			return err
		}
		child, err := tx.Copy("child-copy")
		if err != nil {
			return err
		}
		if old.LineageID != "" || child.LineageID != "child" {
			t.Fatal("restart rebound forked physical files")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
