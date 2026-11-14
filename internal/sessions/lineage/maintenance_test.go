package lineage

import "testing"

func TestMaintenanceDeviceReadsLegacyOwnershipWithoutUsingPendingStart(t *testing.T) {
	for _, tc := range []struct {
		name  string
		state State
		want  string
	}{
		{"new lineage", State{}, ""},
		{"initial observer", State{Lease: &Lease{Claim: Claim{Runtime: Runtime{DeviceID: "a"}}}}, "a"},
		{"last activation outranks newer intent", State{CurrentRun: "pending-c", Runs: map[string]Run{
			"stopped-a": {Epoch: 2, Runtime: Runtime{DeviceID: "a"}, State: "stopped"},
			"stopped-b": {Epoch: 4, Runtime: Runtime{DeviceID: "b"}, State: "stopped"},
			"pending-c": {Runtime: Runtime{DeviceID: "c"}, State: "pending"},
		}}, "b"},
		{"old raced observer is not last executor", State{
			Lease: &Lease{Claim: Claim{Runtime: Runtime{DeviceID: "b"}}, Mode: "observed"},
			Runs:  map[string]Run{"stopped-a": {Epoch: 2, Runtime: Runtime{DeviceID: "a"}, State: "stopped"}},
		}, "a"},
		{"persisted owner is authoritative", State{MaintenanceDeviceID: "b", Lease: &Lease{Claim: Claim{Runtime: Runtime{DeviceID: "a"}}}}, "b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.state.MaintenanceDevice(); got != tc.want {
				t.Fatalf("maintenance device = %q, want %q", got, tc.want)
			}
		})
	}
}
