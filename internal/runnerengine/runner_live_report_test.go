package runnerengine

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"agentrepo/internal/runner/livesync"
	"agentrepo/internal/sessions/lineage"
)

func TestLiveDiagnosticSeparatesCapacityFromWindowBudget(t *testing.T) {
	for _, tc := range []struct{ message, code string }{
		{ErrLiveBudget.Error(), "budget"},
		{(&livesync.BudgetCapacityError{Requested: 4096, Limit: 1000}).Error(), "budget_capacity"},
		{"budget_request_too_large /private/native-path", "unknown"},
	} {
		got := diagnosticChannel(liveChannelStatus{Pending: "unacknowledged", Error: tc.message})
		if got.ErrorCode != tc.code || got.Pending != "unacknowledged" {
			t.Fatalf("diagnostic %q = %+v, want %s", tc.message, got, tc.code)
		}
	}
}

type diagnosticFake struct {
	calls []lineage.Request
	lose  bool
}

func (f *diagnosticFake) ProtocolSnapshot(context.Context, string) (lineage.Snapshot, error) {
	return lineage.Snapshot{}, nil
}
func (f *diagnosticFake) ProtocolAction(_ context.Context, _ string, q lineage.Request) (lineage.Result, error) {
	f.calls = append(f.calls, q)
	if f.lose {
		f.lose = false
		return lineage.Result{}, errors.New("lost ACK")
	}
	return lineage.Result{Diagnostic: &lineage.LiveStatusRecord{LineageID: q.LineageID, Claim: q.Claim, Report: *q.Diagnostic}}, nil
}
func TestLiveReportOutboxLimitsReplayRestartAndNoPathLeak(t *testing.T) {
	sender := &diagnosticFake{lose: true}
	dir := t.TempDir()
	l := &LiveSync{dir: dir, snapshots: sender}
	claim := lineage.Claim{LeaseID: "lease", Epoch: 1, CopyID: "copy", Runtime: lineage.Runtime{ID: "runtime", DeviceID: "device", Generation: 1}}
	state := lineage.State{ID: "lineage", Lease: &lineage.Lease{Claim: claim}}
	status := liveStatus{Version: 1, Lineage: state.ID, Projection: liveChannelStatus{Pending: "none", Error: "C:/private/token-secret", SourceOffset: 10}, Delta: liveChannelStatus{Pending: "baseline-required", Error: ErrNeedBaseline.Error()}}
	raw, _ := json.Marshal(status)
	if err := os.WriteFile(l.statusPath(state.ID), raw, 0600); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	l.reportDiagnostic(context.Background(), now, "token", state)
	if len(sender.calls) != 1 {
		t.Fatal("no first report")
	}
	l.reportDiagnostic(context.Background(), now.Add(time.Second), "token", state)
	if len(sender.calls) != 1 {
		t.Fatal("state-change/retry bypassed rate limit")
	}
	restarted := &LiveSync{dir: dir, snapshots: sender}
	restarted.reportDiagnostic(context.Background(), now.Add(31*time.Second), "token", state)
	if len(sender.calls) != 2 || sender.calls[0].RequestID != sender.calls[1].RequestID || sender.calls[1].Diagnostic.Sequence != 1 {
		t.Fatal("restart did not replay single pending request")
	}
	wire, _ := json.Marshal(sender.calls[1])
	if len(wire) > lineage.MaxLiveStatusBytes || strings.Contains(string(wire), "private") || strings.Contains(string(wire), "secret") {
		t.Fatal("diagnostic leaked raw error or exceeded cap")
	}
	restarted.reportDiagnostic(context.Background(), now.Add(32*time.Second), "token", state)
	if len(sender.calls) != 2 {
		t.Fatal("successful ACK bypassed interval")
	}
	restarted.reportDiagnostic(context.Background(), now.Add(62*time.Second), "token", state)
	if len(sender.calls) != 3 || sender.calls[2].Diagnostic.Sequence != 2 {
		t.Fatal("next bounded sequence missing")
	}
}
