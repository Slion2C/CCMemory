package statetest

import (
	"context"
	"testing"

	"agentrepo/internal/agents/claude"
	agentstate "agentrepo/internal/agentstate"
)

// Evidence from one binding must not verify a different package. A probe that
// returns a passing result for an old binding is treated as unproven.
func TestRecoveryEvidenceIsBoundToThePackage(t *testing.T) {
	layout, files := claudeCollected(t)
	stale := &bindingProbe{echo: "previous-manifest", outcome: agentstate.ResumePassed}
	report, err := testStateEngine().InspectRecoveryBound(context.Background(), claude.Agent, layout, files, stale, t.TempDir(), testCWD, "current-manifest")
	if err != nil {
		t.Fatal(err)
	}
	if report.Resume != agentstate.ResumeUnproven || report.Recoverability == agentstate.RecoverabilityVerified || report.Binding != "current-manifest" {
		t.Fatalf("stale evidence must not count: %+v", report)
	}
	if stale.last.Binding != "current-manifest" {
		t.Fatalf("probe must receive the binding, got %q", stale.last.Binding)
	}
}

type bindingProbe struct {
	echo    string
	outcome agentstate.ResumeOutcome
	last    agentstate.ResumeRequest
}

func (p *bindingProbe) Resume(_ context.Context, req agentstate.ResumeRequest) (agentstate.ResumeResult, error) {
	p.last = req
	return agentstate.ResumeResult{Outcome: p.outcome, Binding: p.echo}, nil
}
