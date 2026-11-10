//go:build runnerintegration && (windows || linux)

package app

import (
	"os/exec"
	"testing"
)

// TestRunnerIntegration builds the real Worker and fake Agents once. Each case
// creates an isolated Hub, two Runner identities, homes and Git workspaces.
// Keep the agreed failure-scenario order here; case files own only behavior.
func TestRunnerIntegration(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Fatal("integration requires Git:", err)
	}
	bins := buildIntegrationBinaries(t)
	cases := []struct {
		name string
		run  func(*testing.T, integrationBinaries)
	}{
		{"pair_and_reconnect", runPairAndReconnect},
		{"import_and_listen", runImportAndListen},
		{"start_input_and_stop", runStartInputAndStop},
		{"natural_exit_and_resume", runNaturalExitAndResume},
		// Agreed scenarios: 1 → 2 → 4 → 6 → 7 → 3 → 8 → 5 → 9.
		{"maintenance_across_reconnect", runMaintenanceAcrossReconnect},
		{"preparation_failure", runPreparationFailures},
		{"stop_tail_ack_loss", runStopTailFailure},
		{"former_owner_fork", runFormerOwnerFork},
		{"checkpoint_boundaries", runCheckpointBoundaries},
		{"activation_ack_loss", runActivationACKLoss},
		{"offline_stop_replay", runOfflineStopReplay},
		{"late_stop_evidence", runLateFirstEvidence},
		{"hub_outage", runHubOutage},
		{"input_crash", runInputCrashBoundaries},
		{"divergence_fork", runDivergenceFork},
		{"cross_agent_handoff", runCrossAgentHandoff},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { tc.run(t, bins) })
	}
}
