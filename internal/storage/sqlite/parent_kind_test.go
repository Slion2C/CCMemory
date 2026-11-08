package sqlite

import (
	"context"
	"testing"

	"agentrepo/internal/sessions/lineage"
)

func TestParentKindRoundTripDefaultsLegacyToFork(t *testing.T) {
	cases := []struct {
		name         string
		kind         string
		checkpointID string
		want         string
	}{
		{name: "explicit fork", kind: lineage.ParentKindFork, checkpointID: "cp-1", want: lineage.ParentKindFork},
		{name: "handoff without checkpoint", kind: lineage.ParentKindHandoff, checkpointID: "", want: lineage.ParentKindHandoff},
		{name: "legacy missing kind", kind: "", checkpointID: "cp-1", want: lineage.ParentKindFork},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newProtocolFixture(t)
			ctx := context.Background()
			if err := f.store.ProtocolTransaction(ctx, func(tx lineage.Transaction) error {
				return tx.PutState(lineage.State{
					ID:          "child",
					RepoKey:     "git:host/org/repo",
					Parent:      &lineage.Parent{Kind: tc.kind, LineageID: "x0", CheckpointID: tc.checkpointID},
					HistoryHead: lineage.EmptyHead(),
				})
			}); err != nil {
				t.Fatal(err)
			}
			if err := f.store.ProtocolTransaction(ctx, func(tx lineage.Transaction) error {
				st, err := tx.State("child")
				if err != nil {
					return err
				}
				if st.Parent == nil || st.Parent.Kind != tc.want {
					t.Fatalf("parent kind %+v, want %q", st.Parent, tc.want)
				}
				if st.Parent.CheckpointID != tc.checkpointID {
					t.Fatalf("checkpoint id %q, want %q", st.Parent.CheckpointID, tc.checkpointID)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestForkWritersMarkParentKindFork(t *testing.T) {
	t.Run("fork.create", func(t *testing.T) {
		f := newProtocolFixture(t)
		q := f.q("fork.create", f.a)
		q.ForkID, q.ForkCopyID = "child", "child-copy"
		result := f.apply(q)
		if result.State == nil || result.State.Parent == nil || result.State.Parent.Kind != lineage.ParentKindFork {
			t.Fatalf("fork.create parent: %+v", result.State.Parent)
		}
	})

	t.Run("ForkSession", func(t *testing.T) {
		f := newProtocolFixture(t)
		ctx := context.Background()
		claim := f.observe(f.a)
		batch := f.batch(claim, lineage.EmptyHead(), `{"n":1}`+"\n")
		f.apply(batch)
		f.apply(f.checkpoint(claim, batch.ResultingHead))
		view, err := f.svc.ForkSession(ctx, lineage.Caller{Principal: "admin", Admin: true}, "x0", "child-session", "checkpoint")
		if err != nil {
			t.Fatal(err)
		}
		if view.State.Parent == nil || view.State.Parent.Kind != lineage.ParentKindFork || view.State.Parent.CheckpointID != "checkpoint" {
			t.Fatalf("ForkSession parent: %+v", view.State.Parent)
		}
	})
}
