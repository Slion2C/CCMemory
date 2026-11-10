package execution

import "testing"

func TestRestartRequiresEndedRun(t *testing.T) {
	for _, state := range []string{RunStopped, "not_started", "failed", RunRunning, RunStarting, RunStopping, RunUnknown} {
		t.Run(state, func(t *testing.T) {
			old := RunView{ID: "old", DeviceID: "device", RuntimeID: "runtime", NativeKey: "native", OwnerVersion: 3, State: state, RuntimeGeneration: 1}
			e := ExecutionView{Key: "lineage", CurrentRun: old.ID, OwnerVersion: 3, Runs: map[string]RunView{old.ID: old}, Transfer: &TransferView{Phase: "complete"}}
			next := RunView{ID: "new", DeviceID: "device", RuntimeID: "runtime", NativeKey: "native"}
			err := e.apply(ExecutionRequest{Action: "start", Run: next})
			allowed := state == RunStopped || state == "not_started" || state == "failed"
			if !allowed {
				if err == nil {
					t.Fatal("live or uncertain run allowed restart")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if e.CurrentRun != "new" || e.Runs["new"].OwnerVersion != 4 || e.Transfer != nil || e.Runs["old"] != old {
				t.Fatalf("incorrect restart: %+v", e)
			}
		})
	}
}

func TestRestartDoesNotInterruptTransfer(t *testing.T) {
	e := ExecutionView{CurrentRun: "old", Runs: map[string]RunView{"old": {ID: "old", State: RunStopped}}, Transfer: &TransferView{Phase: "importing"}}
	err := e.apply(ExecutionRequest{Action: "start", Run: RunView{ID: "new", DeviceID: "device", RuntimeID: "runtime", NativeKey: "native"}})
	if err == nil || e.CurrentRun != "old" || e.Transfer == nil {
		t.Fatal("restart interrupted transfer")
	}
}
