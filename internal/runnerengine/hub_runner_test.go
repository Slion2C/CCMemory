package runnerengine

import (
	"testing"

	"agentrepo/internal/sessions/lineage"
)

func TestCheckStopBeforeWorkspaceBind(t *testing.T) {
	oldRT := lineage.Runtime{DeviceID: "dev-a", ID: "rt-1", Generation: 1, MachineID: "dev-a"}
	newRT := lineage.Runtime{DeviceID: "dev-a", ID: "rt-2", Generation: 2, MachineID: "dev-a"}
	otherRT := lineage.Runtime{DeviceID: "dev-b", ID: "rt-b1", Generation: 1, MachineID: "dev-b"}

	cases := []struct {
		name           string
		prev           lineage.Run
		run            lineage.Run
		observed       bool
		hasLocalResume bool
		wantErr        bool
	}{
		{
			name:    "active previous run blocks bind",
			prev:    lineage.Run{ID: "prev", Runtime: oldRT, State: "running"},
			run:     lineage.Run{ID: "cur", Runtime: newRT, RecoveryConfirmed: true},
			wantErr: true,
		},
		{
			name:    "unconfirmed stop_unknown on older runtime blocks bind",
			prev:    lineage.Run{ID: "prev", Runtime: oldRT, State: "stop_unknown"},
			run:     lineage.Run{ID: "cur", Runtime: newRT, RecoveryConfirmed: false},
			wantErr: true,
		},
		{
			name:    "confirmed cross-device recovery allows bind",
			prev:    lineage.Run{ID: "prev", Runtime: oldRT, State: "stop_unknown"},
			run:     lineage.Run{ID: "cur", Runtime: otherRT, RecoveryConfirmed: true},
			wantErr: false,
		},
		{
			name:    "confirmed same-device recovery on newer runtime allows bind without local copy",
			prev:    lineage.Run{ID: "prev", Runtime: oldRT, State: "stop_unknown"},
			run:     lineage.Run{ID: "cur", Runtime: newRT, RecoveryConfirmed: true},
			wantErr: false,
		},
		{
			name:    "confirmed stop_unknown on same runtime still blocks bind",
			prev:    lineage.Run{ID: "prev", Runtime: newRT, State: "stop_unknown"},
			run:     lineage.Run{ID: "cur", Runtime: newRT, RecoveryConfirmed: true},
			wantErr: true,
		},
		{
			name:           "local resume on newer runtime allows bind",
			prev:           lineage.Run{ID: "prev", Runtime: oldRT, State: "stop_unknown"},
			run:            lineage.Run{ID: "cur", Runtime: newRT, RecoveryConfirmed: false},
			hasLocalResume: true,
			wantErr:        false,
		},
		{
			name:     "observed copy allows bind",
			prev:     lineage.Run{ID: "prev", Runtime: newRT, State: "stop_unknown"},
			run:      lineage.Run{ID: "cur", Runtime: newRT, RecoveryConfirmed: false},
			observed: true,
			wantErr:  false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			state := lineage.State{
				Runs: map[string]lineage.Run{
					tc.prev.ID: tc.prev,
					tc.run.ID:  tc.run,
				},
			}
			err := checkStopBeforeWorkspaceBind(state, tc.run, tc.observed, tc.hasLocalResume)
			if (err != nil) != tc.wantErr {
				t.Fatalf("checkStopBeforeWorkspaceBind() err = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}
