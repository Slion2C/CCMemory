package sqlite

import (
	"agentrepo/internal/sessions/lineage"
	"context"
	"errors"
	"testing"
)

func TestDivergenceCreatesCheckpointBranchWithoutAnotherSession(t *testing.T) {
	f := newProtocolFixture(t)
	q := f.q("branch.capture", f.b)
	q.ForkID, q.ForkCopyID = "branch-b", "branch-copy-b"
	result := f.apply(q)
	if result.State == nil || result.Copy == nil {
		t.Fatal("branch did not retain its upload destination")
	}
	views, err := f.svc.Sessions(context.Background(), actor(f.a))
	if err != nil {
		t.Fatal(err)
	}
	if len(views) != 1 || views[0].ID != "x0" {
		t.Fatalf("divergence created visible sessions: %+v", views)
	}
	parent := f.state()
	if parent.HistoryHead != lineage.EmptyHead() {
		t.Fatal("branch changed original history")
	}
	if len(views[0].Branches) != 1 || views[0].Branches[0].DeviceID != "b" || result.State.CheckpointRequest == nil {
		t.Fatal("missing branch capture status")
	}
}

func TestCheckpointBranchDecisionIsScopedIdempotentAndFencesDiscard(t *testing.T) {
	for _, decision := range []string{"promote", "discard"} {
		t.Run(decision, func(t *testing.T) {
			f := newProtocolFixture(t)
			ctx := context.Background()
			admin := lineage.Caller{Principal: "admin", Admin: true}
			q := f.q("branch.capture", f.b)
			q.ForkID, q.ForkCopyID = "branch-b", "branch-copy-b"
			res := f.apply(q)
			claim := res.State.Lease.Claim
			batch := f.batch(claim, lineage.EmptyHead(), `{"type":"user","text":"B diverged"}`+"\n")
			batch.LineageID, batch.Copy = res.State.ID, *res.Copy
			f.apply(batch)
			cp := f.checkpoint(claim, batch.ResultingHead)
			cp.LineageID, cp.Copy = res.State.ID, *res.Copy
			f.apply(cp)
			original, err := f.svc.Session(ctx, admin, "x0")
			if err != nil || len(original.Branches) != 1 || original.Branches[0].Checkpoint == nil || original.Branches[0].Checkpoint.CoversThrough != batch.ResultingHead {
				t.Fatalf("checkpoint branch not visible: %+v %v", original.Branches, err)
			}
			if _, err := f.svc.StartInWorkspace(ctx, admin, "branch-b", "b", "hidden-start", false, "", "", false); !errors.Is(err, lineage.ErrConflict) {
				t.Fatalf("hidden branch started: %v", err)
			}
			if err := f.svc.ResolveBranch(ctx, actor(f.b), "x0", "branch-b", decision); !errors.Is(err, lineage.ErrForbidden) {
				t.Fatalf("device changed decision: %v", err)
			}
			if err := f.svc.ResolveBranch(ctx, admin, "branch-b", "branch-b", decision); !errors.Is(err, lineage.ErrConflict) {
				t.Fatalf("wrong parent: %v", err)
			}
			for i := 0; i < 2; i++ {
				if err := f.svc.ResolveBranch(ctx, admin, "x0", "branch-b", decision); err != nil {
					t.Fatal(err)
				}
			}
			views, err := f.svc.Sessions(ctx, admin)
			if err != nil {
				t.Fatal(err)
			}
			want := 1
			if decision == "promote" {
				want = 2
			}
			if len(views) != want {
				t.Fatalf("sessions after %s: %d", decision, len(views))
			}
			parent, err := f.svc.Session(ctx, admin, "x0")
			if err != nil {
				t.Fatal(err)
			}
			if len(parent.Branches) != 0 || parent.State.HistoryHead != lineage.EmptyHead() {
				t.Fatal("decision changed original stream")
			}
			child, err := f.svc.Get(ctx, admin, "branch-b")
			if err != nil {
				t.Fatal(err)
			}
			if decision == "promote" {
				if child.HiddenBranch() || child.HistoryHead.Records != 1 || child.Lease.Claim != claim {
					t.Fatal("promotion lost captured history or copy authority")
				}
			} else {
				if child.Lease != nil || !child.DiscardedBranch() {
					t.Fatal("discard retained upload authority")
				}
				if err := f.svc.DeleteSession(ctx, admin, child.ID); !errors.Is(err, lineage.ErrConflict) {
					t.Fatalf("generic deletion removed discarded binding: %v", err)
				}
				page, err := f.svc.History(ctx, admin, child.ID, 0, 128)
				if err != nil || len(page.Lines) != 0 || len(child.Checkpoints) != 0 {
					t.Fatal("discard retained branch history or checkpoint")
				}
				late := f.batch(claim, batch.ResultingHead, `{"type":"user","text":"late write"}`+"\n")
				late.LineageID, late.Copy = child.ID, *res.Copy
				f.reject(late, lineage.ErrFenced)
				if err := f.svc.ResolveBranch(ctx, admin, "x0", "branch-b", "promote"); !errors.Is(err, lineage.ErrConflict) {
					t.Fatal("discarded branch was promoted")
				}
			}
		})
	}
}

func TestOfflineCheckpointBranchSaveCanBeRetried(t *testing.T) {
	f := newProtocolFixture(t)
	ctx := context.Background()
	admin := lineage.Caller{Principal: "admin", Admin: true}
	q := f.q("branch.capture", f.b)
	q.ForkID, q.ForkCopyID = "branch-offline", "branch-copy"
	f.apply(q)
	f.clock.Add(121)
	views, err := f.svc.Sessions(ctx, admin)
	if err != nil || len(views) != 1 || len(views[0].Branches) != 1 || views[0].Branches[0].Progress != nil {
		t.Fatal("offline capture remained indefinitely saving")
	}
	if err := f.svc.ResolveBranch(ctx, admin, "x0", q.ForkID, "checkpoint"); err != nil {
		t.Fatal(err)
	}
	view, err := f.svc.Session(ctx, admin, "x0")
	if err != nil || view.Branches[0].Progress == nil {
		t.Fatal("retry was not recorded")
	}
}
