package runner_test

import (
	"context"
	"errors"
	"testing"

	"agentrepo/internal/runner"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
)

func TestProtocolRunnerNativeBusyPreservesObservedLease(t *testing.T) {
	p, transport, id := protocolSetup(t)
	defer p.Close()
	reserveProtocol(t, transport, id, "busy-native")
	p.Acquire = func(context.Context, sessions.RunView) (runner.AcquiredProcess, error) {
		return runner.AcquiredProcess{}, &runner.AcquisitionError{
			Failure: lineage.StartFailure{Reason: "native_busy", ProcessState: "not_created", SessionAcquired: "never"},
			Err:     errors.New("native writer held"),
		}
	}
	if err := p.Step(context.Background(), "token"); err != nil {
		t.Fatal(err)
	}
	s, err := transport.service.Get(context.Background(), protocolActor(), id)
	if err != nil {
		t.Fatal(err)
	}
	r := s.Runs["busy-native"]
	if r.State != "not_started" || r.Failure == nil || r.Failure.Reason != "native_busy" || r.Evidence != nil || s.Reservation != nil || s.Lease == nil || s.Lease.Mode != "observed" {
		t.Fatalf("busy start left unsafe state: %+v", s)
	}
}
