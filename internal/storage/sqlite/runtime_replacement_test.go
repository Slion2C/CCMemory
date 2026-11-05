package sqlite

import (
	"agentrepo/internal/sessions/lineage"
	"context"
	"errors"
	"testing"
	"time"
)

func TestRuntimeReplacementChallengeScopeExpiryTupleAndReplay(t *testing.T) {
	f := newProtocolFixture(t)
	claim := f.managed()
	ctx := context.Background()
	admin := lineage.Caller{Principal: "admin", Admin: true, Repos: []string{"*"}}
	next := f.a
	next.ID = "new-runtime"
	tuple := lineage.RuntimeReplacement{OldRuntime: f.a, NewRuntime: next}
	q := lineage.Request{Version: 1, Action: "runtime.replacement.request", RequestID: "request", Replacement: &tuple}
	call := func(c lineage.Caller, q lineage.Request) lineage.Result {
		t.Helper()
		r, e := f.svc.Apply(ctx, c, q)
		if e != nil {
			t.Fatal(e)
		}
		return r
	}
	reject := func(c lineage.Caller, q lineage.Request, want error) {
		t.Helper()
		if _, e := f.svc.Apply(ctx, c, q); !errors.Is(e, want) {
			t.Fatalf("got %v want %v", e, want)
		}
	}
	reject(admin, q, lineage.ErrForbidden)
	reject(actor(f.b), q, lineage.ErrForbidden)
	pending := call(actor(f.a), q).Replacement
	q.RequestID = "request-retry"
	if call(actor(f.a), q).Replacement.ID != pending.ID {
		t.Fatal("tuple retry generated new challenge")
	}
	second := tuple
	second.NewRuntime.ID = "second-runtime"
	q.Replacement = &second
	q.RequestID = "second"
	if call(actor(f.a), q).Replacement.ID == pending.ID {
		t.Fatal("pending candidates overwritten")
	}
	restricted := admin
	restricted.Repos = []string{"git:other"}
	snap, e := f.svc.Snapshot(ctx, restricted)
	if e != nil || len(snap.Replacements) != 0 {
		t.Fatalf("scope leak: %+v %v", snap, e)
	}
	tuple.ID = pending.ID
	confirm := lineage.Request{Version: 1, Action: "runtime.replacement.confirm", RequestID: "confirm", Replacement: &tuple}
	reject(actor(f.a), confirm, lineage.ErrForbidden)
	reject(restricted, confirm, lineage.ErrForbidden)
	bad := tuple
	bad.OldRuntime.ID = "forged"
	confirm.Replacement = &bad
	reject(admin, confirm, lineage.ErrConflict)
	confirm.Replacement = &tuple
	f.clock.Add(121)
	reject(admin, confirm, lineage.ErrConflict)
	// A new challenge is required after expiry; old tokens do not approve a new tuple.
	tuple.ID = ""
	q.Replacement = &tuple
	q.RequestID = "after-expiry"
	pending = call(actor(f.a), q).Replacement
	tuple.ID = pending.ID
	result := call(admin, confirm)
	if result.Runtime.Generation != 2 || result.Replacement.UsedAt == nil {
		t.Fatal("replacement not durable")
	}
	confirm.RequestID = "different-retry"
	if call(admin, confirm).Runtime.Generation != 2 {
		t.Fatal("same challenge incremented twice")
	}
	f.reject(f.batch(claim, lineage.EmptyHead(), "{}\n"), lineage.ErrFenced)
	state := f.state()
	if state.Runs["run-a"].State != "stop_unknown" || state.Runs["run-a"].Evidence != nil || state.Lease != nil {
		t.Fatal("replacement fabricated stop or retained lease")
	}
	// Persisted challenge use and runtime survive service recreation.
	f.svc = lineage.New(f.store, lineage.Options{Now: func() time.Time { return time.Unix(f.clock.Load(), 0) }})
	if call(admin, confirm).Runtime.Generation != 2 {
		t.Fatal("recreated service lost used status")
	}
}
