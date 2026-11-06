package sqlite

import (
	"context"
	"testing"

	"agentrepo/internal/sessions/lineage"
)

func TestAutomaticForkInheritsSessionMetadata(t *testing.T) {
	for _, agent := range []string{"claude", "codex"} {
		t.Run(agent, func(t *testing.T) {
			f := newProtocolFixture(t)
			ctx := context.Background()
			if err := f.store.ProtocolTransaction(ctx, func(tx lineage.Transaction) error {
				s, err := tx.State("x0")
				if err != nil {
					return err
				}
				s.Agent, s.Title = agent, "Local conversation"
				return tx.PutState(s)
			}); err != nil {
				t.Fatal(err)
			}
			q := f.q("fork.create", f.a)
			q.ForkID, q.ForkCopyID = "child", "child-copy"
			result := f.apply(q)
			if result.State.Agent != agent || result.State.Title != "Local conversation（分支）" || result.State.UpdatedAt.IsZero() {
				t.Fatalf("fork metadata: agent=%q title=%q updated=%v", result.State.Agent, result.State.Title, result.State.UpdatedAt)
			}
			if err := f.svc.ResolveBranch(ctx, lineage.Caller{Principal: "admin", Admin: true}, "x0", "child", "promote"); err != nil {
				t.Fatal(err)
			}
			view, err := f.svc.Session(ctx, actor(f.a), "child")
			if err != nil {
				t.Fatal(err)
			}
			if view.Agent != agent {
				t.Fatalf("fork displayed as %q, want %q", view.Agent, agent)
			}
		})
	}
}

func TestLegacyForkMetadataRecoveredFromParent(t *testing.T) {
	for _, listing := range []bool{false, true} {
		t.Run(map[bool]string{false: "session", true: "list"}[listing], func(t *testing.T) {
			f := newProtocolFixture(t)
			ctx := context.Background()
			if err := f.store.ProtocolTransaction(ctx, func(tx lineage.Transaction) error {
				parent, err := tx.State("x0")
				if err != nil {
					return err
				}
				parent.Agent, parent.Title = "claude", "Local conversation"
				if err := tx.PutState(parent); err != nil {
					return err
				}
				child := lineage.State{ID: "legacy-child", RepoKey: parent.RepoKey, Parent: &lineage.Parent{LineageID: parent.ID}, HistoryHead: lineage.EmptyHead()}
				return tx.PutState(child)
			}); err != nil {
				t.Fatal(err)
			}
			var view lineage.SessionView
			if listing {
				views, err := f.svc.Sessions(ctx, actor(f.a))
				if err != nil {
					t.Fatal(err)
				}
				for _, v := range views {
					if v.ID == "legacy-child" {
						view = v
					}
				}
			} else {
				var err error
				view, err = f.svc.Session(ctx, actor(f.a), "legacy-child")
				if err != nil {
					t.Fatal(err)
				}
			}
			if view.Agent != "claude" || view.State.Agent != "claude" || view.Title != "Local conversation（分支）" {
				t.Fatalf("legacy fork metadata: agent=%q stateAgent=%q title=%q", view.Agent, view.State.Agent, view.Title)
			}
			if err := f.store.ProtocolTransaction(ctx, func(tx lineage.Transaction) error {
				stored, err := tx.State("legacy-child")
				if err != nil {
					return err
				}
				if stored.Agent != "claude" {
					t.Fatal("repaired agent was not persisted")
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}
