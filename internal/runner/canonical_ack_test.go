package runner_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"agentrepo/internal/runner"
	"agentrepo/internal/sessions/lineage"
)

type canonicalAckTransport struct {
	runner.ProtocolTransport
	state lineage.State
}

func (r canonicalAckTransport) ProtocolAction(context.Context, string, lineage.Request) (lineage.Result, error) {
	return lineage.Result{State: &r.state}, nil
}

func TestCanonicalRejectsUnrelatedAckWithoutMovingOrClearing(t *testing.T) {
	for _, kind := range []string{"regressed", "advanced", "wrong-hash", "wrong-lineage"} {
		t.Run(kind, func(t *testing.T) {
			p, rec, id, file := deferredSetup(t)
			defer p.Close()
			appendCapacityRecords(t, file, 3)
			state := snapshotState(t, rec.inner, id)
			scan := readScan(t, file)
			before := state.HistoryHead
			bad := state
			switch kind {
			case "regressed":
				bad.HistoryHead = lineage.EmptyHead()
			case "advanced":
				bad.HistoryHead = scan.Heads[len(scan.Heads)-1]
			case "wrong-hash":
				bad.HistoryHead = scan.Heads[before.Records+1]
				bad.HistoryHead.Hash = strings.Repeat("0", 64)
			case "wrong-lineage":
				bad.ID = "other"
				bad.HistoryHead = scan.Heads[before.Records+1]
			}
			p.Transport = canonicalAckTransport{state: bad}
			acked := false
			hooks := &runner.CanonicalHooks{MaxRequestBytes: 1 << 20, TargetRequestBytes: 1, MaxBatches: 1, Acked: func(lineage.Request) error { acked = true; return nil }}
			err := p.FlushCanonical(context.Background(), "token", state.Lease.Runtime, &state, lineage.Copy{ID: state.Lease.CopyID}, scan, nil, hooks)
			if !errors.Is(err, lineage.ErrConflict) || state.HistoryHead != before || acked {
				t.Fatalf("invalid ACK changed state or cleared task: err=%v head=%+v acked=%v", err, state.HistoryHead, acked)
			}
		})
	}
}

func TestCanonicalAcceptsMaximumRedactedRecordIncludingNewline(t *testing.T) {
	p, rec, id, file := deferredSetup(t)
	defer p.Close()
	state := snapshotState(t, rec.inner, id)
	// This is the maximum JSON payload recordReader accepts, plus its delimiter.
	line := `{"padding":"` + strings.Repeat("x", (512<<10)-len(`{"padding":""}`)) + "\"}\n"
	if len(line) != (512<<10)+1 {
		t.Fatalf("fixture len %d", len(line))
	}
	head, err := lineage.Advance(state.HistoryHead, []string{line})
	if err != nil {
		t.Fatal(err)
	}
	scan := lineage.Transcript{Base: state.HistoryHead, Heads: []lineage.Head{state.HistoryHead, head}, Lines: []string{line}, Complete: true}
	// Avoid unrelated native disk fixture variables: the protocol accepts the
	// exact canonical record, even when it occupies a batch by itself.
	_ = file
	if err := p.FlushCanonical(context.Background(), "token", state.Lease.Runtime, &state, lineage.Copy{ID: state.Lease.CopyID}, scan, nil, &runner.CanonicalHooks{MaxRequestBytes: 1 << 20}); err != nil {
		t.Fatal(err)
	}
	if state.HistoryHead != head {
		t.Fatal("maximum legal record did not advance")
	}
}
