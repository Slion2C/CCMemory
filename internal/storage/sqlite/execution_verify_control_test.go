package sqlite_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"agentrepo/internal/sessions"
	"agentrepo/internal/storage/sqlite"
)

// VerifyControl is the read-only twin of Control: the Hub terminal hot path
// validates the input lease with it and then writes to the Runner outside
// SQLite. It must accept exactly the request Control accepts, reject stale
// leases, and leave the execution state untouched.
func TestVerifyControlReadOnlyLeaseCheck(t *testing.T) {
	st, err := sqlite.Open(filepath.Join(t.TempDir(), "agentrepo.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()
	executions := sessions.NewExecutions(st)

	r := sessions.RunView{ID: "verify-run", DeviceID: st.DeviceID(), RuntimeID: "rt-verify", NativeKey: "claude:verify"}
	view, err := executions.Apply(ctx, "verify-key", sessions.ExecutionRequest{Action: "start", Run: r})
	if err != nil {
		t.Fatal(err)
	}
	claim := view.Runs[r.ID].Claim(view.Key)
	if view, err = executions.Apply(ctx, "verify-key", sessions.ExecutionRequest{Action: "running", Claim: claim}); err != nil {
		t.Fatal(err)
	}
	// Acquire the single-writer input lease.
	if view, err = executions.Apply(ctx, "verify-key", sessions.ExecutionRequest{Action: "input", Claim: claim, InputHolder: "viewer-1", InputVersion: view.InputVersion}); err != nil {
		t.Fatal(err)
	}
	before := view

	valid := sessions.ExecutionRequest{Claim: claim, InputHolder: "viewer-1", InputVersion: before.InputVersion}
	if err := executions.VerifyControl(ctx, "verify-key", valid); err != nil {
		t.Fatalf("valid control rejected: %v", err)
	}
	stale := valid
	stale.InputVersion--
	if err := executions.VerifyControl(ctx, "verify-key", stale); !errors.Is(err, sessions.ErrExecutionFenced) {
		t.Fatalf("stale input version = %v, want ErrExecutionFenced", err)
	}
	foreign := valid
	foreign.InputHolder = "viewer-2"
	if err := executions.VerifyControl(ctx, "verify-key", foreign); !errors.Is(err, sessions.ErrExecutionFenced) {
		t.Fatalf("foreign input holder = %v, want ErrExecutionFenced", err)
	}
	// A wrong run claim must fence too, even with the right lease.
	fencedClaim := claim
	fencedClaim.RuntimeID = "rt-other"
	fenced := valid
	fenced.Claim = fencedClaim
	if err := executions.VerifyControl(ctx, "verify-key", fenced); !errors.Is(err, sessions.ErrExecutionFenced) {
		t.Fatalf("fenced claim = %v, want ErrExecutionFenced", err)
	}
	if err := executions.VerifyControl(ctx, "", valid); !errors.Is(err, sessions.ErrExecutionConflict) {
		t.Fatalf("empty key = %v, want ErrExecutionConflict", err)
	}
	if err := executions.VerifyControl(ctx, "missing-key", valid); !errors.Is(err, sessions.ErrExecutionMissing) {
		t.Fatalf("missing key = %v, want ErrExecutionMissing", err)
	}
	// The read-only check must not mutate the committed lease.
	after, err := executions.Get(ctx, "verify-key")
	if err != nil {
		t.Fatal(err)
	}
	if after.InputHolder != before.InputHolder || after.InputVersion != before.InputVersion || after.CurrentRun != before.CurrentRun {
		t.Fatalf("VerifyControl mutated the execution view: before %+v after %+v", before, after)
	}
}
