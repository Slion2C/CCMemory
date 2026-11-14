package checkpointengine

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentrepo/internal/agents/claude"
	"agentrepo/internal/agents/codex"
	"agentrepo/internal/agentstate"
)

// Regression: the checkpoint used to be hardcoded "verified". Without a passed
// native resume probe, no captured package may claim verified recoverability.
func TestCaptureWithoutResumeProbeIsNeverVerified(t *testing.T) {
	home := t.TempDir()
	main := filepath.Join(home, "session.jsonl")
	if err := os.WriteFile(main, []byte(`{"type":"user"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	files := []agentstate.SourceFile{{NativePath: main, Logical: "projects/p/session.jsonl", Kind: agentstate.KindTranscript}}
	report, err := agentstate.New(claude.State{}, codex.State{}).InspectRecovery(context.Background(), "claude", agentstate.Layout{Home: home, MainFile: main}, files, nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	got, err := checkpointRecoverability(report)
	if err != nil {
		t.Fatal(err)
	}
	if got != "partial" || report.Resume != agentstate.ResumeUnproven || report.Ready {
		t.Fatalf("recoverability = %q resume=%s ready=%v; want partial, unproven, not ready", got, report.Resume, report.Ready)
	}
}

func TestCheckpointRecoverabilityMapping(t *testing.T) {
	verified := agentstate.DeriveRecovery(agentstate.RecoveryEvidence{
		FileReadable: true,
		Dependencies: []agentstate.Dependency{{Name: "main", Status: agentstate.DependencyVerified}},
		Resume:       agentstate.ResumePassed,
	})
	if got, err := checkpointRecoverability(verified); err != nil || got != "verified" {
		t.Fatalf("passed probe with verified history = %q %v", got, err)
	}
	unproven := agentstate.DeriveRecovery(agentstate.RecoveryEvidence{
		FileReadable: true,
		Dependencies: []agentstate.Dependency{{Name: "main", Status: agentstate.DependencyVerified}},
		Resume:       agentstate.ResumeUnproven,
	})
	if got, err := checkpointRecoverability(unproven); err != nil || got != "partial" {
		t.Fatalf("unproven resume = %q %v, want partial", got, err)
	}
	unreadable := agentstate.DeriveRecovery(agentstate.RecoveryEvidence{FileReadable: false})
	if _, err := checkpointRecoverability(unreadable); err == nil || !strings.Contains(err.Error(), "检查点不可用") {
		t.Fatalf("unavailable package must fail closed, got %v", err)
	}
}
