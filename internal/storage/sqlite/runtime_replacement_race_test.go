package sqlite

import (
	"agentrepo/internal/sessions/lineage"
	"context"
	"errors"
	"testing"
)

func TestRuntimeReplacementImpactChangeRequiresFreshChallenge(t *testing.T) {
	f := newProtocolFixture(t)
	f.managed()
	ctx := context.Background()
	next := f.a
	next.ID = "replacement"
	tuple := lineage.RuntimeReplacement{OldRuntime: f.a, NewRuntime: next}
	request := lineage.Request{Version: 1, Action: "runtime.replacement.request", RequestID: "request", Replacement: &tuple}
	pending, err := f.svc.Apply(ctx, actor(f.a), request)
	if err != nil {
		t.Fatal(err)
	}
	if err = f.store.ProtocolTransaction(ctx, func(tx lineage.Transaction) error {
		state, err := tx.State("x0")
		if err != nil {
			return err
		}
		state.Runs["added-run"] = lineage.Run{ID: "added-run", Runtime: f.a, State: "stop_unknown"}
		return tx.PutState(state)
	}); err != nil {
		t.Fatal(err)
	}
	tuple.ID = pending.Replacement.ID
	confirm := lineage.Request{Version: 1, Action: "runtime.replacement.confirm", RequestID: "confirm", Replacement: &tuple}
	admin := lineage.Caller{Principal: "admin", Admin: true, Repos: []string{"*"}}
	if _, err = f.svc.Apply(ctx, admin, confirm); !errors.Is(err, lineage.ErrConflict) {
		t.Fatalf("new impact silently confirmed: %v", err)
	}
	tuple.ID = ""
	fresh, err := f.svc.Apply(ctx, actor(f.a), request)
	if err != nil {
		t.Fatal(err)
	}
	if fresh.Replacement.ID == pending.Replacement.ID || len(fresh.Replacement.Affected[0].RunIDs) != 2 {
		t.Fatal("fresh confirmation not required")
	}
}
