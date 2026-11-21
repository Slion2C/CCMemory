package sqlite

import (
	"context"
	"fmt"
	"testing"

	"agentrepo/internal/sessions"
)

// startExecution seeds one compatibility execution with a single active Run.
func startExecution(t *testing.T, execs *sessions.Executions, key, device, runtime, native string) string {
	t.Helper()
	runID := "run-" + key
	view, err := execs.Apply(context.Background(), key, sessions.ExecutionRequest{Action: "start", Run: sessions.RunView{ID: runID, DeviceID: device, RuntimeID: runtime, NativeKey: native}})
	if err != nil {
		t.Fatalf("start %s: %v", key, err)
	}
	if got := view.Runs[runID].State; got != sessions.RunStarting {
		t.Fatalf("%s run state = %q, want %q", key, got, sessions.RunStarting)
	}
	return runID
}

func executionState(t *testing.T, execs *sessions.Executions, key, runID string) sessions.RunView {
	t.Helper()
	view, err := execs.Get(context.Background(), key)
	if err != nil {
		t.Fatalf("get %s: %v", key, err)
	}
	run, ok := view.Runs[runID]
	if !ok {
		t.Fatalf("%s lost run %s: %+v", key, runID, view.Runs)
	}
	return run
}

// TestRecoverWritesOnlyChangedExecutions proves the startup recovery pass no
// longer rewrites the whole lineage table: a read-only projection decides which
// executions actually need the recovery transition, and the writer transaction
// count equals the number of changed records.
func TestRecoverWritesOnlyChangedExecutions(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	execs := sessions.NewExecutions(st)

	const idleCount = 24
	idle := make([]string, 0, idleCount)
	for i := 0; i < idleCount; i++ {
		key := fmt.Sprintf("idle-%02d", i)
		if _, err := execs.Apply(ctx, key, sessions.ExecutionRequest{Action: "unknown"}); err != nil {
			t.Fatalf("seed idle %s: %v", key, err)
		}
		idle = append(idle, key)
	}
	// Active executions on the recovery target: these must change.
	runA1 := startExecution(t, execs, "active-a-1", "a", "a-runtime", "native-a-1")
	runA2 := startExecution(t, execs, "active-a-2", "a", "a-runtime", "native-a-2")
	// An active execution of another device is unrelated to Recover("a","").
	runB := startExecution(t, execs, "active-b", "b", "b-runtime", "native-b")

	baseline := map[string]string{}
	for _, key := range idle {
		baseline[key] = lineageRaw(t, st, key)
	}
	baseline["active-b"] = lineageRaw(t, st, "active-b")

	recorder := recordTransactions(t)

	// A device that owns none of these executions must not open a writer
	// transaction at all.
	if err := execs.Recover(ctx, "zzz", ""); err != nil {
		t.Fatalf("recover unknown device: %v", err)
	}
	if writes, active := recorder.snapshot(); writes != 0 || active {
		t.Fatalf("unrelated device opened %d writer transactions (active=%v)", writes, active)
	}

	if err := execs.Recover(ctx, "a", ""); err != nil {
		t.Fatalf("recover device a: %v", err)
	}
	writes, active := recorder.snapshot()
	if writes != 2 || active {
		t.Fatalf("recovery opened %d writer transactions (active=%v), want one per changed record", writes, active)
	}

	for _, tc := range []struct{ key, run string }{{"active-a-1", runA1}, {"active-a-2", runA2}} {
		if got := executionState(t, execs, tc.key, tc.run); got.State != sessions.RunUnknown {
			t.Fatalf("%s run state = %q, want %q", tc.key, got.State, sessions.RunUnknown)
		}
	}
	// The changed executions were transitioned, not released: the Run keeps its
	// identity and the input lock was versioned exactly as before.
	if view, err := execs.Get(ctx, "active-a-1"); err != nil || view.InputVersion == 0 || view.InputHolder != "" {
		t.Fatalf("recovery did not clear the input lock: %+v %v", view, err)
	}
	for _, tc := range []struct{ key, run string }{{"active-b", runB}} {
		if got := executionState(t, execs, tc.key, tc.run); got.State != sessions.RunStarting {
			t.Fatalf("unrelated %s run state = %q, want %q", tc.key, got.State, sessions.RunStarting)
		}
	}
	for key, raw := range baseline {
		if after := lineageRaw(t, st, key); after != raw {
			t.Fatalf("%s state was rewritten without a recovery change", key)
		}
	}

	// A second pass over the now-unknown executions is a no-op: the reducer no
	// longer has a status transition to apply.
	beforeReplay, _ := recorder.snapshot()
	if err := execs.Recover(ctx, "a", ""); err != nil {
		t.Fatalf("recover replay: %v", err)
	}
	if after, _ := recorder.snapshot(); after != beforeReplay {
		t.Fatalf("recovery replay opened %d more writer transactions", after-beforeReplay)
	}

	// Naming the exact runtime that owns the Run is also not a recovery change;
	// only a reconnect of the device or of a different runtime transitions it.
	runSame := startExecution(t, execs, "active-same-runtime", "a", "a-runtime-x", "native-a-x")
	beforeFiltered, _ := recorder.snapshot()
	if err := execs.Recover(ctx, "a", "a-runtime-x"); err != nil {
		t.Fatalf("recover same runtime: %v", err)
	}
	if after, _ := recorder.snapshot(); after != beforeFiltered {
		t.Fatalf("same-runtime recovery opened %d writer transactions", after-beforeFiltered)
	}
	if got := executionState(t, execs, "active-same-runtime", runSame); got.State != sessions.RunStarting {
		t.Fatalf("same-runtime run state = %q, want %q", got.State, sessions.RunStarting)
	}
	if err := execs.Recover(ctx, "a", "another-runtime"); err != nil {
		t.Fatalf("recover changed runtime: %v", err)
	}
	if got := executionState(t, execs, "active-same-runtime", runSame); got.State != sessions.RunUnknown {
		t.Fatalf("changed-runtime run state = %q, want %q", got.State, sessions.RunUnknown)
	}
	if after, _ := recorder.snapshot(); after != beforeFiltered+1 {
		t.Fatalf("changed-runtime recovery opened %d writer transactions, want 1", after-beforeFiltered)
	}
}
