package sqlite

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"agentrepo/internal/sessions/lineage"
)

func handoffAdminCaller() lineage.Caller {
	return lineage.Caller{Principal: "admin-1", Admin: true, Repos: []string{"*"}}
}

func putHandoffSource(t *testing.T, store *Store, ctx context.Context, head lineage.Head) {
	t.Helper()
	err := store.ProtocolTransaction(ctx, func(tx lineage.Transaction) error {
		return tx.PutState(lineage.State{
			ID:           "lin-source",
			RepoKey:      "git:example/repo",
			Title:        "实现交接绑定",
			Agent:        "claude",
			HistoryHead:  head,
			Runs:         map[string]lineage.Run{},
			Checkpoints:  map[string]lineage.Checkpoint{},
			IssuedClaims: map[string]lineage.Claim{},
			Open:         true,
		})
	})
	if err != nil {
		t.Fatal(err)
	}
}

func handoffTargetLines() []string {
	return []string{
		"{\"messages\":[{\"role\":\"user\",\"text\":\"摘要正文\"}]}\n",
		"{\"messages\":[{\"role\":\"assistant\",\"text\":\"已收到\"}]}\n",
	}
}

func TestHandoffTargetCreateAndBindThroughLineageService(t *testing.T) {
	f := newProtocolFixture(t)
	ctx := context.Background()
	sourceHead, err := lineage.Advance(lineage.EmptyHead(), []string{"{\"messages\":[]}\n"})
	if err != nil {
		t.Fatal(err)
	}
	putHandoffSource(t, f.store, ctx, sourceHead)

	target, err := f.svc.CreateHandoffTarget(ctx, handoffAdminCaller(), "lin-source", "lin-target", "codex", sourceHead.Hash)
	if err != nil {
		t.Fatalf("create target: %v", err)
	}
	if target.Parent == nil || target.Parent.Kind != lineage.ParentKindHandoff ||
		target.Parent.CheckpointID != "" || target.Parent.Head != sourceHead {
		t.Fatalf("parent = %+v", target.Parent)
	}
	if target.Agent != "codex" || target.Title != "实现交接绑定（Claude → Codex）" {
		t.Fatalf("target metadata = %+v", target)
	}
	if target.HistoryHead != lineage.EmptyHead() || target.Open || len(target.Checkpoints) != 0 || len(target.Runs) != 0 {
		t.Fatalf("target should be empty and closed: %+v", target)
	}

	// Repeating confirm with the same head is idempotent.
	again, err := f.svc.CreateHandoffTarget(ctx, handoffAdminCaller(), "lin-source", "lin-target", "codex", sourceHead.Hash)
	if err != nil || again.ID != target.ID || again.Parent == nil || again.Parent.Head != target.Parent.Head ||
		again.Title != target.Title || again.Agent != target.Agent || again.HistoryHead != target.HistoryHead {
		t.Fatalf("repeat create = %+v, %v", again, err)
	}

	lines := handoffTargetLines()
	copy, err := f.svc.BindHandoffTarget(ctx, lineage.HandoffTargetBinding{
		TargetLineageID: "lin-target",
		SourceLineageID: "lin-source",
		CopyID:          "copy-target",
		DeviceID:        "dev-target",
		HomeID:          "/home/codex",
		FileInstanceID:  "file-target",
		NativeKey:       "native-target",
		ThreadID:        "thread-target",
		CWD:             "/work/repo",
		NativePath:      "/home/codex/sessions/thread-target.jsonl",
		Lines:           lines,
	})
	if err != nil {
		t.Fatalf("bind: %v", err)
	}
	if copy.ID != "copy-target" || copy.LineageID != "lin-target" {
		t.Fatalf("copy = %+v", copy)
	}
	wantHead, _ := lineage.Advance(lineage.EmptyHead(), lines)
	bound, err := f.svc.Get(ctx, handoffAdminCaller(), "lin-target")
	if err != nil {
		t.Fatalf("get target: %v", err)
	}
	if bound.HistoryHead != wantHead || !bound.Open {
		t.Fatalf("bound state = %+v head %+v", bound, bound.HistoryHead)
	}
	if bound.Lease != nil {
		t.Fatalf("binding left a lease: %+v", bound.Lease)
	}
	if bound.DeviceCopies["dev-target"] != "copy-target" {
		t.Fatalf("device copies = %+v", bound.DeviceCopies)
	}

	err = f.store.ProtocolTransaction(ctx, func(tx lineage.Transaction) error {
		history, err := tx.History("lin-target", 0, 10)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(history, lines) {
			t.Fatalf("history = %#v", history)
		}
		rows, err := tx.Listening("dev-target")
		if err != nil {
			return err
		}
		if len(rows) != 1 || !rows[0].Selected || rows[0].LineageID != "lin-target" || rows[0].CopyID != "copy-target" {
			t.Fatalf("listening = %+v", rows)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	// A repeated bind with the same native key and head does not append twice.
	if _, err := f.svc.BindHandoffTarget(ctx, lineage.HandoffTargetBinding{
		TargetLineageID: "lin-target", SourceLineageID: "lin-source", CopyID: "copy-target",
		DeviceID: "dev-target", HomeID: "/home/codex", FileInstanceID: "file-target",
		NativeKey: "native-target", ThreadID: "thread-target", CWD: "/work/repo",
		NativePath: "/home/codex/sessions/thread-target.jsonl", Lines: lines,
	}); err != nil {
		t.Fatalf("repeat bind: %v", err)
	}
	err = f.store.ProtocolTransaction(ctx, func(tx lineage.Transaction) error {
		rows, err := tx.History("lin-target", 0, 10)
		if err != nil {
			return err
		}
		if len(rows) != len(lines) {
			t.Fatalf("repeat bind appended history: %d", len(rows))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	// The target is not a checkpoint branch of its source.
	view, err := f.svc.Session(ctx, handoffAdminCaller(), "lin-source")
	if err != nil {
		t.Fatal(err)
	}
	if len(view.Branches) != 0 {
		t.Fatalf("handoff target appeared as branch: %+v", view.Branches)
	}
}

func TestHandoffBindRejectsMovedSourceHead(t *testing.T) {
	f := newProtocolFixture(t)
	ctx := context.Background()
	sourceHead, _ := lineage.Advance(lineage.EmptyHead(), []string{"{\"messages\":[]}\n"})
	putHandoffSource(t, f.store, ctx, sourceHead)
	if _, err := f.svc.CreateHandoffTarget(ctx, handoffAdminCaller(), "lin-source", "lin-target", "codex", sourceHead.Hash); err != nil {
		t.Fatal(err)
	}
	moved, _ := lineage.Advance(sourceHead, []string{"{\"messages\":[]}\n"})
	err := f.store.ProtocolTransaction(ctx, func(tx lineage.Transaction) error {
		source, err := tx.State("lin-source")
		if err != nil {
			return err
		}
		source.HistoryHead = moved
		return tx.PutState(source)
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.svc.BindHandoffTarget(ctx, lineage.HandoffTargetBinding{
		TargetLineageID: "lin-target", CopyID: "copy-target", DeviceID: "dev-target",
		HomeID: "/h", FileInstanceID: "f", NativeKey: "n", ThreadID: "t", CWD: "/w",
		Lines: handoffTargetLines(),
	})
	if !errors.Is(err, lineage.ErrConflict) {
		t.Fatalf("err = %v, want ErrConflict", err)
	}
}
